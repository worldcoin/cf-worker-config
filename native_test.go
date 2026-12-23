package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLoadWrangler(t *testing.T) {
	t.Chdir(t.TempDir())
	files := map[string]string{
		"dev.jsonc": `{
   // Preserve URL literals and allow trailing commas.
   "name":"site-dev","account_id":"0123456789abcdef0123456789abcdef",
   "previews":{"vars":{"PREVIEW_AUTH_REQUIRED":true}}, "workers_dev":false, "preview_urls":true,
   "vars":{"URL":"https://example.com/a/*b*/"},
   "durable_objects":{"bindings":[{"name":"QUEUE","class_name":"Queue"},]},
   "build_secrets":["TOKEN"],"secrets":{"required":["KEY"]},
  }`,
		"prod.json":    `{"name":"site-prod","account_id":"0123456789abcdef0123456789abcdef"}`,
		"package.json": `{"engines":{"node":">=22"},"scripts":{"build:cf":"build","deploy:cf":"deploy","deploy:cf:preview":"npx wrangler preview","build:cf:prod":"build","deploy:cf:prod":"deploy"}}`,
		".nvmrc":       "v24.1.0\n",
	}
	for path, data := range files {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	dev, err := loadWrangler("dev.jsonc", "dev", "org/site")
	if err != nil {
		t.Fatal(err)
	}
	if !dev.previewAuthRequired || dev.ProductionBranch != "main" || !dev.Preview.Enabled || dev.Preview.Command != "npm run deploy:cf:preview" || dev.BuildVars["NODE_VERSION"] != "24.1.0" || dev.bindings["QUEUE"].Class != "Queue" || dev.bindings["URL"].Type != "plain_text" || *dev.subdomain.Enabled || !*dev.subdomain.Previews {
		t.Fatal("incorrect dev configuration")
	}
	prod, err := loadWrangler("prod.json", "prod", "org/site")
	if err != nil {
		t.Fatal(err)
	}
	if !*prod.subdomain.Enabled || prod.subdomain.Previews != nil || prod.Preview.Enabled || prod.ProductionBranch != "prod" || prod.DeployCommand != "npm run deploy:cf:prod" {
		t.Fatal("incorrect production configuration")
	}
	if _, err := loadWrangler("dev.jsonc", "prod", "org/site"); err == nil {
		t.Fatal("accepted Preview settings for prod")
	}
	for _, key := range []string{"workers_dev", "preview_urls"} {
		data := strings.TrimSuffix(files["prod.json"], "}") + `,"` + key + `":null}`
		if err := os.WriteFile("invalid.json", []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadWrangler("invalid.json", "prod", "org/site"); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("expected validation error for null %s, got %v", key, err)
		}
	}
	if _, err := loadWrangler("../dev.jsonc", "dev", "org/site"); err == nil {
		t.Fatal("accepted path outside root")
	}
}

func TestNativeFlags(t *testing.T) {
	for _, args := range [][]string{
		{"apply", "--wrangler-config", "dev.jsonc", "--config", defaultConfigPath},
		{"plan", "--environment", "dev", "--worker", "site"},
		{"apply", "--environment", "dev", "--wrangler-config", "dev.jsonc", "--build-branch", "prod"},
	} {
		err := run(args, io.Discard, io.Discard, func(string) string { return "" })
		if err == nil || !strings.Contains(err.Error(), "legacy flags") {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

func TestNativeReconcile(t *testing.T) {
	const (
		worker = `{"id":"abc","name":"site","subdomain":{"enabled":false}}`
		live   = `{"git_repository":{"provider_type":"github","provider_account_name":"org","repo_name":"site","branch":"main"},"production_settings":{"root_directory":".","path_includes":["*"],"build_command":"build","deploy_command":"deploy","environment_variables":{"NODE_VERSION":{"value":"24","is_secret":false},"UNMANAGED":{"is_secret":true}}},"previews_enabled":false}`
	)
	for _, tt := range []struct {
		name, identity, config, command, wantErr string
		wantCalls                                int
	}{
		{"wrong Worker", `{"id":"other","name":"site"}`, live, "apply", "identity", 1},
		{"wrong repo", worker, strings.Replace(live, "org", "other", 1), "apply", "repository", 2},
		{"legacy", worker, strings.Replace(live, `"previews_enabled"`, `"previews_base_config":{"proposed_deploy_command":null},"previews_enabled"`, 1), "apply", "legacy", 2},
		{"no Preview token", worker, live, "apply", "explicit Preview build token", 2},
		{"no changes", worker, live, "apply", "", 2},
		{"audit only", worker, strings.Replace(live, "24", "22", 1), "plan", "drift", 2},
		{"patch", worker, strings.Replace(live, "24", "22", 1), "apply", "", 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var enabled bool
			cfg := &nativeConfig{Worker: Worker{WorkerName: "site", ProviderAccountName: "org", RepoName: "site", ProductionBranch: "main", RootDirectory: ".", PathIncludes: []string{"*"}, BuildCommand: "build", DeployCommand: "deploy", BuildVars: map[string]string{"NODE_VERSION": "24"}}, subdomain: workerDomain{Enabled: &enabled}}
			cfg.Preview.Enabled = tt.name == "no Preview token"
			r := nativeRunner{cfg: cfg, tag: "abc", out: io.Discard, worker: NewClient("worker", "account"), builds: NewClient("builds", "account")}
			var calls int
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				token, method, path, result := "builds", "GET", "/builds/workers/abc", tt.config
				switch calls {
				case 1:
					token, path, result = "worker", "/workers/workers/site", tt.identity
				case 3:
					method, result = "PATCH", "{}"
					if req.Body == nil {
						t.Fatal("missing patch")
					}
					body, err := io.ReadAll(req.Body)
					if err != nil || strings.Contains(string(body), "UNMANAGED") || !strings.Contains(string(body), "NODE_VERSION") {
						t.Fatal("unexpected variable update")
					}
				}
				if calls > tt.wantCalls || req.Method != method || !strings.HasSuffix(req.URL.Path, path) || req.Header.Get("Authorization") != "Bearer "+token {
					t.Fatalf("unexpected request %d: %s %s", calls, req.Method, req.URL.Path)
				}
				return jsonResponse(http.StatusOK, `{"success":true,"result":`+result+"}"), nil
			})
			r.worker.http.Transport = transport
			r.builds.http.Transport = transport
			fail := true
			err := r.execute(context.Background(), tt.command, commandFlags{FailOnDrift: &fail, TriggerBuild: &enabled}, os.Getenv)
			if calls != tt.wantCalls || (tt.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("calls=%d, err=%v", calls, err)
			}
		})
	}
}

func TestNativeSecretsRequireExplicitMapping(t *testing.T) {
	r := nativeRunner{cfg: &nativeConfig{Worker: Worker{RuntimeSecrets: []string{"CLOUDFLARE_BUILDS_TOKEN"}}}}
	err := r.syncSecrets(t.Context(), func(k string) string {
		if k == "CLOUDFLARE_BUILDS_TOKEN" {
			return "sensitive"
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "missing CF_SECRET_") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNativePreviewBuildSecrets(t *testing.T) {
	cfg := &nativeConfig{Worker: Worker{
		BuildVars:    map[string]string{"NODE_VERSION": "24"},
		BuildSecrets: []string{"SHARED", "PARENT_ONLY"}, Preview: Preview{Enabled: true},
	}}
	r := nativeRunner{cfg: cfg, tag: "abc", out: io.Discard, builds: NewClient("builds", "account")}
	var called bool
	r.builds.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		called = true
		if req.Method != "PATCH" || req.URL.Query().Get("patch_existing_previews") != "true" {
			t.Fatal("expected update of existing Previews")
		}
		var patch map[string]buildSettings
		if err := json.NewDecoder(req.Body).Decode(&patch); err != nil {
			t.Fatal(err)
		}
		prod, preview := patch["production_settings"].Variables, patch["previews_base_config"].Variables
		if len(prod) != 2 || len(preview) != 1 {
			t.Fatal("sync should patch only mapped build secrets")
		}
		if prod["SHARED"].Value != "parent" || !prod["PARENT_ONLY"].IsSecret || preview["SHARED"].Value != "preview" || !preview["SHARED"].IsSecret {
			t.Fatal("unexpected secret mapping")
		}
		if _, ok := preview["PARENT_ONLY"]; ok {
			t.Fatal("parent value sent to Preview")
		}
		return jsonResponse(http.StatusBadRequest, `{"success":false,"errors":[{"code":100,"message":"sensitive echo"}]}`), nil
	})
	values := map[string]string{"CF_SECRET_SHARED": "parent", "CF_SECRET_PARENT_ONLY": "private", "CF_PREVIEW_SECRET_SHARED": "preview"}
	err := r.syncSecrets(t.Context(), func(k string) string { return values[k] })
	if !called || !hasErrorCode(err, 100) || !strings.Contains(err.Error(), strconv.Itoa(http.StatusBadRequest)) || strings.Contains(err.Error(), "sensitive") {
		t.Fatal("expected redacted Cloudflare failure")
	}
}

func TestNativePreviewPlan(t *testing.T) {
	enabled := true
	cfg := &nativeConfig{Worker: Worker{ProductionBranch: "main", BuildCommand: "build", DeployCommand: "deploy", BuildVars: map[string]string{"NODE_VERSION": "24"}, Preview: Preview{Enabled: true, Command: "preview", BranchExcludes: []string{"prod"}}}, subdomain: workerDomain{Enabled: &enabled}}
	r := nativeRunner{cfg: cfg, tag: "abc", out: io.Discard, builds: NewClient("builds", "account")}
	r.builds.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("page") != "1" || req.URL.Query().Get("per_page") != strconv.Itoa(previewPageSize) {
			t.Fatalf("unexpected pagination %s", req.URL.RawQuery)
		}
		if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/abc/previews") {
			t.Fatalf("unexpected request %s", req.URL.Path)
		}
		return jsonResponse(http.StatusOK, `{"success":true,"result":[{"preview_id":"skip","branch":"prod","auto_build":true},{"preview_id":"keep","branch":"feature","auto_build":true}]}`), nil
	})
	live := buildsConfig{Enabled: &enabled, Production: &buildSettings{Build: "build", Deploy: "deploy", TokenID: "id", Variables: map[string]BuildEnvVar{"NODE_VERSION": {Value: "24"}}}}
	live.Repo.Branch = "main"
	live.Preview = buildSettings{Build: "build", Deploy: "preview", TokenID: "preview-token", Variables: map[string]BuildEnvVar{"NODE_VERSION": {Value: "22"}}}
	var output strings.Builder
	r.out = &output
	plan, err := r.plan(t.Context(), live, cfg.subdomain)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(plan.patch)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != `{"previews_base_config":{"environment_variables":{"NODE_VERSION":{"value":"24","is_secret":false}}}}` {
		t.Fatalf("unexpected patch %s", body)
	}
	if !strings.Contains(output.String(), `previews_base_config.NODE_VERSION: "22" -> "24"`) {
		t.Fatal(output.String())
	}
	if plan.deploy || len(plan.disable) != 1 || plan.disable[0] != "skip" {
		t.Fatal("wrong Preview change or unnecessary parent deployment")
	}
}

func TestPreviewRotation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lookup int
		body   string
		fail   bool
	}{
		{"success", 0, "", false},
		{"deleted", http.StatusNotFound, `{"success":false,"errors":[{"code":10025}]}`, false},
		{"proxy error", http.StatusNotFound, "<html>Not Found</html>", true},
		{"unrelated error", http.StatusNotFound, `{"success":false,"errors":[{"code":10007}]}`, true},
		{"ambiguous error", http.StatusNotFound, `{"success":false,"errors":[{"code":10025},{"code":10007}]}`, true},
		{"still present", http.StatusOK, `{"success":true,"result":{}}`, true},
		{"unable to verify deletion", http.StatusForbidden, `{"success":false,"errors":[{"code":10025}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tool := filepath.Join(dir, "wrangler")
			script := `#!/bin/sh
set -eu
cat >/dev/null
echo "$1 $2 $3" >> "$0.log"
`
			if tc.lookup != 0 {
				script += `if [ "$1 $2" = "preview secret" ]; then exit 1; fi
`
			}
			if err := os.WriteFile(tool, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			cfg := &nativeConfig{previewAuthRequired: true, Worker: Worker{WorkerName: "site", Preview: Preview{Enabled: true}, RuntimeSecrets: []string{"PREVIEW_AUTH_PASSWORD"}}}
			r := nativeRunner{cfg: cfg, tag: "demo", worker: NewClient("worker", "account"), builds: NewClient("builds", "account"), out: io.Discard}
			var listed, checked, patched bool
			r.worker.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != "GET" {
					t.Fatalf("unexpected method %s", req.Method)
				}
				if strings.HasSuffix(req.URL.Path, "/previews") {
					log, err := os.ReadFile(tool + ".log")
					if err != nil || !strings.Contains(string(log), "preview base-config secret") {
						t.Fatal("listed Previews before updating base")
					}
					listed = true
					return jsonResponse(http.StatusOK, `{"success":true,"result":[{"id":"branch-id","name":"feature","deployed_on":"2026-01-01T00:00:00Z"}]}`), nil
				}
				if !strings.HasSuffix(req.URL.Path, "/previews/branch-id") || tc.lookup == 0 {
					t.Fatal("unexpected Preview lookup")
				}
				checked = true
				return jsonResponse(tc.lookup, tc.body), nil
			})
			r.builds.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				patched = true
				return jsonResponse(http.StatusOK, `{"success":true}`), nil
			})
			env := map[string]string{"CF_SECRET_PREVIEW_AUTH_PASSWORD": "parent", "CF_WRANGLER_PATH": tool}
			getenv := func(k string) string { return env[k] }
			if err := r.syncSecrets(t.Context(), getenv); err == nil || !strings.Contains(err.Error(), "CF_PREVIEW_SECRET_PREVIEW_AUTH_PASSWORD") {
				t.Fatal("missing mapping accepted")
			}
			if _, err := os.Stat(tool + ".log"); !os.IsNotExist(err) || patched {
				t.Fatal("write before secret validation")
			}
			env["CF_PREVIEW_SECRET_PREVIEW_AUTH_PASSWORD"] = "preview"
			env["CF_REQUIRED_PREVIEW_SECRETS"] = "OTHER_REQUIRED"
			if err := r.syncSecrets(t.Context(), getenv); err == nil || !strings.Contains(err.Error(), "CF_PREVIEW_SECRET_OTHER_REQUIRED") {
				t.Fatal("missing explicit requirement accepted")
			}
			delete(env, "CF_REQUIRED_PREVIEW_SECRETS")
			err := r.syncSecrets(t.Context(), getenv)
			log, readErr := os.ReadFile(tool + ".log")
			if readErr != nil || !strings.Contains(string(log), "preview secret bulk") || !listed || checked != (tc.lookup != 0) || patched || (err != nil) != tc.fail {
				t.Fatalf("listed=%v checked=%v patched=%v err=%v", listed, checked, patched, err)
			}
		})
	}
}

func TestPreviewRotationBeforeFirstDeployment(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "wrangler")
	const script = `#!/bin/sh
set -eu
cat >/dev/null
case "$1 $2" in
  "preview base-config") echo base ;;
  "preview secret") echo "$5" ;;
  *) exit 1 ;;
esac >> "$0.log"
`
	if err := os.WriteFile(tool, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := &nativeConfig{previewAuthRequired: true, Worker: Worker{WorkerName: "site", Preview: Preview{Enabled: true}}}
	r := nativeRunner{cfg: cfg, worker: NewClient("worker", "account"), builds: NewClient("builds", "account"), out: io.Discard}
	env := map[string]string{"CF_PREVIEW_SECRET_PREVIEW_AUTH_PASSWORD": "updated", "CF_WRANGLER_PATH": tool}

	// The same Preview exists before the base update and deploys before the retry.
	const deployed = `"2026-01-01T00:00:00Z"`
	for _, tc := range []struct {
		name, deployment, wantLog string
		wantFailure               bool
	}{
		{"pending", `,"deployed_on":null`, "base\nlive\n", true},
		{"timestamp omitted", "", "base\nlive\n", true},
		{"retry after deployment", `,"deployed_on":` + deployed, "base\nfeature\nlive\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(tool+".log", nil, 0600); err != nil {
				t.Fatal(err)
			}
			r.worker.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/previews") {
					t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
				}
				return jsonResponse(http.StatusOK, `{"success":true,"result":[
					{"id":"branch-id","name":"feature"`+tc.deployment+`},
					{"id":"live-id","name":"live","deployed_on":`+deployed+`}
				]}`), nil
			})
			err := r.syncSecrets(t.Context(), func(k string) string { return env[k] })
			if tc.wantFailure {
				if err == nil || !strings.Contains(err.Error(), `Preview "feature" has no deployment`) {
					t.Errorf("expected a named rotation failure, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			log, err := os.ReadFile(tool + ".log")
			if err != nil {
				t.Fatal(err)
			}
			if string(log) != tc.wantLog {
				t.Errorf("Wrangler calls = %q, want %q", log, tc.wantLog)
			}
		})
	}
}

func TestRetryReads(t *testing.T) {
	for _, tc := range []struct {
		method string
		status int
		hint   string
		want   int
	}{
		{"GET", http.StatusTooManyRequests, "", 2},
		{"GET", http.StatusServiceUnavailable, "", 2},
		{"GET", http.StatusTooManyRequests, "3600", 1},
		{"GET", http.StatusForbidden, "", 1},
		{"POST", http.StatusServiceUnavailable, "", 1},
		{"PATCH", http.StatusTooManyRequests, "", 1},
	} {
		var calls int
		tr := retryReads{roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			if calls > 1 {
				return jsonResponse(http.StatusOK, ""), nil
			}
			resp := jsonResponse(tc.status, "")
			resp.Header.Set("Retry-After", tc.hint)
			return resp, nil
		})}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		req, err := http.NewRequestWithContext(ctx, tc.method, "https://example.invalid", nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		resp, err := tr.RoundTrip(req)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if calls != tc.want {
			t.Fatalf("%s %d: got %d calls, want %d", tc.method, tc.status, calls, tc.want)
		}
	}
}

func TestSafePlan(t *testing.T) {
	var output strings.Builder
	r := nativeRunner{out: &output}
	p := nativePlan{patch: map[string]any{}}
	r.diffSettings(&p, "production_settings",
		buildSettings{Build: "old sensitive command", Variables: map[string]BuildEnvVar{"NODE_VERSION": {Value: "sensitive", IsSecret: true}}},
		buildSettings{Build: "npm run build:cf", Variables: map[string]BuildEnvVar{"NODE_VERSION": {Value: "24"}}})
	if strings.Contains(output.String(), "sensitive") || !strings.Contains(output.String(), "npm run build:cf") {
		t.Fatal("plan must redact remote commands and secret values")
	}
}

func TestApplyPreviewExclusions(t *testing.T) {
	const other = `{"preview_id":"keep","branch":"feature","auto_build":true}`
	for _, tc := range []struct {
		name                string
		enabled             bool
		previews, wantCalls string
	}{
		{
			name: "existing previews after enabling",
			previews: `[{"preview_id":"excluded","branch":"prod","auto_build":true},
				{"preview_id":"disabled","branch":"promote-main-to-prod","auto_build":false},` + other + `]`,
			wantCalls: "GET abc,PATCH abc,GET abc/previews,PATCH abc/previews/excluded",
		},
		{
			name:      "missing previews when enabling",
			previews:  "[]",
			wantCalls: "GET abc,PATCH abc,GET abc/previews",
		},
		{
			name:      "excluded preview was deleted",
			enabled:   true,
			previews:  "[" + other + "]",
			wantCalls: "GET abc,GET abc/previews",
		},
		{
			name:      "recreated preview gets disabled by its new ID",
			enabled:   true,
			previews:  `[{"preview_id":"new-id","branch":"prod","auto_build":true},` + other + `]`,
			wantCalls: "GET abc,GET abc/previews,PATCH abc/previews/new-id",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &nativeConfig{Worker: Worker{
				WorkerName: "site", ProviderAccountName: "org", RepoName: "site", ProductionBranch: "main",
				BuildCommand: "build", DeployCommand: "deploy", BuildVars: map[string]string{"NODE_VERSION": "24"},
				Preview: Preview{Enabled: true, Command: "preview", BranchExcludes: []string{"prod", "promote-main-to-prod"}},
			}}
			var off bool
			cfg.subdomain.Enabled = &off
			r := nativeRunner{cfg: cfg, tag: "abc", out: io.Discard, worker: NewClient("worker", "account"), builds: NewClient("builds", "account")}
			r.worker.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(http.StatusOK, `{"success":true,"result":{"id":"abc","name":"site","subdomain":{"enabled":false}}}`), nil
			})
			var calls []string
			r.builds.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				path := strings.TrimPrefix(req.URL.Path, "/client/v4/accounts/account/builds/workers/")
				call := req.Method + " " + path
				calls = append(calls, call)
				switch call {
				case "GET abc":
					return jsonResponse(http.StatusOK, `{"success":true,"result":{
    "git_repository":{"provider_type":"github","provider_account_name":"org","repo_name":"site","branch":"main"},
    "production_settings":{"build_command":"build","deploy_command":"deploy","environment_variables":{"NODE_VERSION":{"value":"24"}}},
    "previews_enabled":`+strconv.FormatBool(tc.enabled)+`,
    "previews_base_config":{"build_command":"build","deploy_command":"preview","build_token_uuid":"token-id","environment_variables":{"NODE_VERSION":{"value":"24"}}}
   }}`), nil
				case "GET abc/previews":
					return jsonResponse(http.StatusOK, `{"success":true,"result":`+tc.previews+`}`), nil
				case "PATCH abc", "PATCH abc/previews/excluded", "PATCH abc/previews/new-id":
					var patch map[string]bool
					if err := json.NewDecoder(req.Body).Decode(&patch); err != nil {
						t.Fatal(err)
					}
					key, want := "previews_enabled", true
					if path != "abc" {
						key, want = "auto_build", false
					}
					if got, ok := patch[key]; !ok || got != want || len(patch) != 1 {
						t.Fatalf("unexpected patch %v", patch)
					}
				default:
					t.Fatalf("unexpected call %s", call)
				}
				return jsonResponse(http.StatusOK, `{"success":true}`), nil
			})
			if err := r.execute(t.Context(), "apply", commandFlags{TriggerBuild: &off}, os.Getenv); err != nil {
				t.Fatal(err)
			}
			if strings.Join(calls, ",") != tc.wantCalls {
				t.Fatalf("unexpected call order %v", calls)
			}
		})
	}
}

func TestPlanBindingTargets(t *testing.T) {
	for _, tc := range []struct {
		name, config, actual string
		drift                bool
	}{
		{"service match", `{"services":[{"binding":"API","service":"backend","entrypoint":"User"}]}`, `{"name":"API","type":"service","service":"backend","entrypoint":"User"}`, false},
		{"service mismatch", `{"services":[{"binding":"API","service":"backend","entrypoint":"User"}]}`, `{"name":"API","type":"service","service":"backend","entrypoint":"Admin"}`, true},
		{"service default", `{"services":[{"binding":"API","service":"backend"}]}`, `{"name":"API","type":"service","service":"backend","entrypoint":"Admin"}`, true},
		{"KV match", `{"kv_namespaces":[{"binding":"DATA","id":"kv-a"}]}`, `{"name":"DATA","type":"kv_namespace","namespace_id":"kv-a"}`, false},
		{"KV mismatch", `{"kv_namespaces":[{"binding":"DATA","id":"kv-a"}]}`, `{"name":"DATA","type":"kv_namespace","namespace_id":"kv-b"}`, true},
		{"D1 mismatch", `{"d1_databases":[{"binding":"DATA","database_id":"db-a"}]}`, `{"name":"DATA","type":"d1","database_id":"db-b"}`, true},
		{"D1 legacy ID", `{"d1_databases":[{"binding":"DATA","database_id":"db-a"}]}`, `{"name":"DATA","type":"d1","id":"db-a"}`, false},
		{"D1 managed ID", `{"d1_databases":[{"binding":"DATA"}]}`, `{"name":"DATA","type":"d1","database_id":"db-a"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var file wranglerFile
			if err := json.Unmarshal([]byte(tc.config), &file); err != nil {
				t.Fatal(err)
			}
			bindings, err := file.expectedBindings()
			if err != nil {
				t.Fatal(err)
			}
			var off bool
			cfg := &nativeConfig{bindings: bindings, subdomain: workerDomain{Enabled: &off}}
			r := nativeRunner{cfg: cfg, out: io.Discard, worker: NewClient("worker", "account")}
			r.worker.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(http.StatusOK, `{"success":true,"result":{"bindings":[`+tc.actual+`]}}`), nil
			})
			live := buildsConfig{Enabled: &off, Production: &buildSettings{}}
			plan, err := r.plan(t.Context(), live, cfg.subdomain)
			if err != nil {
				t.Fatal(err)
			}
			if plan.deploy != tc.drift || len(plan.patch) != 0 {
				t.Fatalf("unexpected plan %+v", plan)
			}
		})
	}
}

func TestNativeCommandFlags(t *testing.T) {
	for _, cmd := range []string{"redeploy", "sync-secrets"} {
		t.Run(cmd, func(t *testing.T) {
			var help, usage strings.Builder
			if err := run([]string{cmd, "--help"}, &help, io.Discard, os.Getenv); err != nil {
				t.Fatal(err)
			}
			for _, flag := range []string{"-worker", "-config", "-fail-on-drift"} {
				if strings.Contains(help.String(), "\n  "+flag) {
					t.Fatalf("unexpected flag %s", flag)
				}
			}
			if err := run([]string{cmd}, io.Discard, &usage, os.Getenv); err == nil || usage.String() != help.String() {
				t.Fatal("expected command usage for missing Wrangler flags")
			}
		})
	}
}

func TestRejectWranglerFromCheckout(t *testing.T) {
	checkout := t.TempDir()
	t.Chdir(checkout)
	tool := filepath.Join(checkout, "wrangler")
	if err := os.WriteFile(tool, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "wrangler")
	if err := os.Symlink(tool, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"wrangler", tool, link} {
		if _, err := wranglerExecutable(path); err == nil {
			t.Fatalf("accepted untrusted Wrangler path %q", path)
		}
	}
}

func TestNativeCommitCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := nativeCommit(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled Git command, got %v", err)
	}
}

func TestNativeRedeploy(t *testing.T) {
	head := initTestCheckout(t)
	const (
		account = "0123456789abcdef0123456789abcdef"
		tag     = "abcdef0123456789abcdef0123456789"
	)
	for path, data := range map[string]string{
		"site.json":    `{"name":"site","account_id":"` + account + `"}`,
		"package.json": `{"engines":{"node":">=22"},"scripts":{"build:cf":"build","deploy:cf":"deploy"}}`,
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{
		"GITHUB_REPOSITORY": "org/site", "GITHUB_REF": "refs/heads/main",
		cloudflareAccountIDEnvVar: account, "CLOUDFLARE_WORKER_TAG": tag,
		"CLOUDFLARE_WORKER_TOKEN": "worker", "CLOUDFLARE_BUILDS_TOKEN": "builds",
	}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, tc := range []struct {
		name, wantErr string
	}{
		{"success", ""},
		{"missing UUID", "missing build UUID"},
		{"timeout", "check build history"},
		{"unavailable", "HTTP 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts int
			http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.Method + " " + req.URL.Path {
				case "GET /client/v4/accounts/" + account + "/workers/workers/site":
					return jsonResponse(http.StatusOK, `{"success":true,"result":{"id":"`+tag+`","name":"site"}}`), nil
				case "GET /client/v4/accounts/" + account + "/builds/workers/" + tag:
					return jsonResponse(http.StatusOK, `{"success":true,"result":{"git_repository":{"provider_type":"github","provider_account_name":"org","repo_name":"site","branch":"main"},"production_settings":{},"previews_enabled":false}}`), nil
				case "POST /client/v4/accounts/" + account + "/builds/workers/" + tag + "/builds":
					posts++
					var body TriggerBuildParams
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Branch != "main" || body.CommitHash != head || req.Header.Get("Authorization") != "Bearer builds" {
						t.Fatal("unexpected build request")
					}
					switch tc.name {
					case "timeout":
						return nil, context.DeadlineExceeded
					case "unavailable":
						return jsonResponse(http.StatusServiceUnavailable, "sensitive echo"), nil
					case "missing UUID":
						return jsonResponse(http.StatusOK, `{"success":true,"result":{}}`), nil
					}
					return jsonResponse(http.StatusOK, `{"success":true,"result":{"build_uuid":"queued-id"}}`), nil
				}
				t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
				return nil, nil
			})
			var out strings.Builder
			err := run([]string{"redeploy", "--wrangler-config", "site.json", "--environment", "dev"}, &out, io.Discard, func(k string) string { return env[k] })
			if posts != 1 {
				t.Fatalf("got %d build requests, want one", posts)
			}
			if tc.wantErr == "" {
				if err != nil || !strings.Contains(out.String(), "queued-id") {
					t.Fatalf("expected queued build, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "sensitive") {
				t.Fatalf("expected redacted error containing %q", tc.wantErr)
			}
			if tc.name == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("lost deadline error")
			}
		})
	}
}
