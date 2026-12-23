package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	// nativeTimeout bounds the entire operation, including Preview rotations.
	nativeTimeout  = 25 * time.Minute
	nodeVersionKey = "NODE_VERSION"
)

var (
	commitHashPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	errTerminated     = errors.New("terminated by SIGTERM")
)

type workerDomain struct {
	Enabled  *bool `json:"enabled,omitempty"`
	Previews *bool `json:"previews_enabled,omitempty"`
}

type buildSettings struct {
	Root      string                 `json:"root_directory,omitempty"`
	Paths     []string               `json:"path_includes,omitempty"`
	Build     string                 `json:"build_command,omitempty"`
	Deploy    string                 `json:"deploy_command,omitempty"`
	Variables map[string]BuildEnvVar `json:"environment_variables,omitempty"`
	TokenID   string                 `json:"build_token_uuid,omitempty"`
	Proposed  json.RawMessage        `json:"proposed_deploy_command,omitempty"`
}

type buildsConfig struct {
	Repo struct {
		Provider string `json:"provider_type"`
		Owner    string `json:"provider_account_name"`
		Name     string `json:"repo_name"`
		Branch   string `json:"branch"`
	} `json:"git_repository"`
	Production *buildSettings `json:"production_settings"`
	Preview    buildSettings  `json:"previews_base_config"`
	Enabled    *bool          `json:"previews_enabled"`
}

type nativeRunner struct {
	cfg            *nativeConfig
	worker, builds *Client
	tag            string
	out            io.Writer
}

// Cloudflare error bodies may echo submitted secrets. Expose only status, numeric codes and safe causes.
func nativeRequest(ctx context.Context, c *Client, method, endpoint string, body, result any) error {
	var envelope struct {
		Success bool            `json:"success"`
		Result  json.RawMessage `json:"result"`
	}
	if err := c.doJSON(ctx, method, endpoint, body, &envelope); err != nil {
		if api, ok := errors.AsType[*apiError](err); ok {
			safe := &apiError{StatusCode: api.StatusCode}
			for _, detail := range api.Errors {
				if detail.Code != 0 {
					safe.Errors = append(safe.Errors, cfErrorDetail{Code: detail.Code, Message: "Cloudflare API error"})
				}
			}
			return fmt.Errorf("%s %s: %w", method, endpoint, safe)
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%s %s: %w", method, endpoint, ctx.Err())
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s %s: %w", method, endpoint, context.DeadlineExceeded)
		}
		if decode, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
			return fmt.Errorf("%s %s: invalid Cloudflare response field %s", method, endpoint, decode.Field)
		}
		return fmt.Errorf("%s %s failed, check connectivity, credentials and Cloudflare response", method, endpoint)
	}
	if !envelope.Success {
		return fmt.Errorf("%s %s: Cloudflare did not confirm success", method, endpoint)
	}
	if result != nil {
		if string(envelope.Result) == "null" || json.Unmarshal(envelope.Result, result) != nil {
			return fmt.Errorf("%s %s: invalid Cloudflare result", method, endpoint)
		}
	}
	return nil
}

func runNative(cmd string, flags commandFlags, out io.Writer, getenv func(string) string) error {
	cfg, err := loadWrangler(*flags.WranglerPath, *flags.Environment, getenv("GITHUB_REPOSITORY"))
	if err != nil {
		return err
	}
	if ref := getenv("GITHUB_REF"); cmd != "plan" && ref != "" && ref != "refs/heads/"+cfg.ProductionBranch {
		return fmt.Errorf("expected refs/heads/%s for %s writes", cfg.ProductionBranch, *flags.Environment)
	}
	tag := getenv("CLOUDFLARE_WORKER_TAG")
	if cfg.account != getenv(cloudflareAccountIDEnvVar) || !cfID.MatchString(tag) {
		return fmt.Errorf("expected matching CLOUDFLARE_ACCOUNT_ID and a valid CLOUDFLARE_WORKER_TAG")
	}
	wt, bt := getenv("CLOUDFLARE_WORKER_TOKEN"), getenv("CLOUDFLARE_BUILDS_TOKEN")
	if strings.TrimSpace(wt) == "" || strings.TrimSpace(bt) == "" || wt == bt {
		return fmt.Errorf("distinct CLOUDFLARE_WORKER_TOKEN and CLOUDFLARE_BUILDS_TOKEN required")
	}
	r := nativeRunner{cfg: cfg, tag: tag, out: out, worker: NewClient(wt, cfg.account), builds: NewClient(bt, cfg.account)}
	for _, c := range []*Client{r.worker, r.builds} {
		c.http.Transport = retryReads{http.DefaultTransport}
		c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	ctx, cancel := context.WithTimeout(context.Background(), nativeTimeout)
	defer cancel()
	if cmd != "sync-secrets" {
		return r.execute(ctx, cmd, flags, getenv)
	}
	// Wrangler runs outside the foreground process group. Cancel it on either
	// signal and restore default handling so a second signal can force exit.
	term, stopTerm := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stopTerm()
	interrupt, stopInterrupt := signal.NotifyContext(term, os.Interrupt)
	defer stopInterrupt()
	context.AfterFunc(term, stopTerm)
	context.AfterFunc(interrupt, stopInterrupt)
	err = r.execute(interrupt, cmd, flags, getenv)
	if errors.Is(err, context.Canceled) && errors.Is(term.Err(), context.Canceled) {
		return errTerminated
	}
	return err
}

func withExistingPreviews(endpoint string) string {
	return endpoint + "?" + url.Values{"patch_existing_previews": {"true"}}.Encode()
}

func (r *nativeRunner) execute(ctx context.Context, cmd string, flags commandFlags, getenv func(string) string) error {
	cfg := r.cfg
	var worker struct {
		ID     string       `json:"id"`
		Name   string       `json:"name"`
		Domain workerDomain `json:"subdomain"`
	}
	if err := nativeRequest(ctx, r.worker, http.MethodGet, r.worker.cfURL("workers", "workers", cfg.WorkerName), nil, &worker); err != nil {
		return err
	}
	if worker.ID != r.tag || worker.Name != cfg.WorkerName {
		return fmt.Errorf("worker identity mismatch, refusing Builds access")
	}
	var live buildsConfig
	endpoint := r.builds.cfURL("builds", "workers", r.tag)
	if err := nativeRequest(ctx, r.builds, http.MethodGet, endpoint, nil, &live); err != nil {
		return err
	}
	if live.Repo.Provider != "github" || !strings.EqualFold(live.Repo.Owner, cfg.ProviderAccountName) || !strings.EqualFold(live.Repo.Name, cfg.RepoName) {
		return fmt.Errorf("worker is not verifiably connected to the expected GitHub repository")
	}
	if live.Production == nil || live.Enabled == nil || live.Repo.Branch == "" {
		return fmt.Errorf("incomplete Workers Builds configuration")
	}
	if live.Preview.Proposed != nil {
		return fmt.Errorf("legacy preview trigger detected, migrate explicitly in Cloudflare before using native mode")
	}
	if cfg.Preview.Enabled && strings.TrimSpace(live.Preview.TokenID) == "" {
		return fmt.Errorf("configure an explicit Preview build token in Cloudflare before using native Previews")
	}
	if cmd == "redeploy" || cmd == "sync-secrets" {
		if live.Repo.Branch != cfg.ProductionBranch {
			return fmt.Errorf("unexpected build branch, review plan before continuing")
		}
		commit, err := nativeCommit(ctx)
		if err != nil {
			return err
		}
		if cmd == "sync-secrets" {
			if *live.Enabled != cfg.Preview.Enabled {
				return fmt.Errorf("preview settings differ, apply configuration before syncing secrets")
			}
			if err := r.syncSecrets(ctx, getenv); err != nil {
				return err
			}
		}
		return r.queue(ctx, commit)
	}

	plan, err := r.plan(ctx, live, worker.Domain)
	if err != nil {
		return err
	}
	if len(plan.patch) == 0 && !plan.domain && !plan.deploy && len(plan.disable) == 0 {
		_, _ = fmt.Fprintln(r.out, "No managed configuration changes.")
		return nil
	}
	if cmd == "plan" {
		if *flags.FailOnDrift {
			return fmt.Errorf("configuration drift detected")
		}
		return nil
	}
	var commit string
	if plan.deploy && *flags.TriggerBuild {
		commit, err = nativeCommit(ctx)
		if err != nil {
			return err
		}
	}
	if len(plan.patch) > 0 {
		if plan.patch["previews_base_config"] != nil {
			endpoint = withExistingPreviews(endpoint)
		}
		if err := nativeRequest(ctx, r.builds, http.MethodPatch, endpoint, plan.patch, nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(r.out, "Updated Workers Builds configuration.")
	}
	if cfg.Preview.Enabled && !*live.Enabled {
		// Preview records can become visible only after enabling Builds.
		plan.disable, err = r.excludedPreviewIDs(ctx)
		if err != nil {
			return fmt.Errorf("listing Previews after enabling builds: %w", err)
		}
	}
	for _, id := range plan.disable {
		path := r.builds.cfURL("builds", "workers", r.tag, "previews", id)
		if err := nativeRequest(ctx, r.builds, http.MethodPatch, path, map[string]bool{"auto_build": false}, nil); err != nil {
			return err
		}
	}
	if plan.domain {
		path := r.worker.cfURL("workers", "scripts", cfg.WorkerName, "subdomain")
		if err := nativeRequest(ctx, r.worker, http.MethodPost, path, cfg.subdomain, nil); err != nil {
			return err
		}
	}
	if commit != "" {
		return r.queue(ctx, commit)
	}
	return nil
}

func (r *nativeRunner) excludedPreviewIDs(ctx context.Context) ([]string, error) {
	previews, err := r.listPreviews(ctx, false)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, preview := range previews {
		if *preview.AutoBuild && slices.Contains(r.cfg.Preview.BranchExcludes, preview.Branch) {
			ids = append(ids, preview.PreviewID)
			r.change("previews."+preview.Branch, "auto_build", true, false)
		}
	}
	return ids, nil
}

type nativePlan struct {
	patch          map[string]any
	domain, deploy bool
	disable        []string
}

func (r *nativeRunner) plan(ctx context.Context, live buildsConfig, domain workerDomain) (nativePlan, error) {
	cfg := r.cfg
	p := nativePlan{patch: map[string]any{}}
	if live.Repo.Branch != cfg.ProductionBranch {
		r.change("git_repository", "branch", live.Repo.Branch, cfg.ProductionBranch)
		p.patch["git_repository"] = map[string]string{"branch": cfg.ProductionBranch}
	}
	desired := buildSettings{
		Build: cfg.BuildCommand, Deploy: cfg.DeployCommand,
		Root: cfg.RootDirectory, Paths: cfg.PathIncludes,
		Variables: map[string]BuildEnvVar{nodeVersionKey: {Value: cfg.BuildVars[nodeVersionKey]}},
	}
	r.diffSettings(&p, "production_settings", *live.Production, desired)
	p.deploy = len(p.patch) > 0
	if *live.Enabled != cfg.Preview.Enabled {
		r.change("builds", "previews_enabled", *live.Enabled, cfg.Preview.Enabled)
		p.patch["previews_enabled"] = cfg.Preview.Enabled
	}
	if cfg.Preview.Enabled {
		desired.Deploy = cfg.Preview.Command
		r.diffSettings(&p, "previews_base_config", live.Preview, desired)
		if *live.Enabled {
			var err error
			p.disable, err = r.excludedPreviewIDs(ctx)
			if err != nil {
				return p, err
			}
		}
	}
	if domain.Enabled == nil {
		return p, fmt.Errorf("missing Worker subdomain metadata")
	}
	if *domain.Enabled != *cfg.subdomain.Enabled {
		r.change("subdomain", "enabled", *domain.Enabled, *cfg.subdomain.Enabled)
		p.domain = true
	}
	if cfg.subdomain.Previews != nil && (domain.Previews == nil || *domain.Previews != *cfg.subdomain.Previews) {
		previous := "unset"
		if domain.Previews != nil {
			previous = fmt.Sprint(*domain.Previews)
		}
		r.change("subdomain", "previews_enabled", previous, *cfg.subdomain.Previews)
		p.domain = true
	}
	p.deploy = p.deploy || p.domain
	if len(cfg.bindings) > 0 {
		var settings struct {
			Bindings []binding `json:"bindings"`
		}
		if err := nativeRequest(ctx, r.worker, http.MethodGet, r.worker.cfURL("workers", "scripts", cfg.WorkerName, "settings"), nil, &settings); err != nil {
			return p, err
		}
		if settings.Bindings == nil {
			return p, fmt.Errorf("missing Worker binding metadata")
		}
		actual := map[string]binding{}
		for _, b := range settings.Bindings {
			if b.Name == "" || b.Type == "" {
				return p, fmt.Errorf("invalid Worker binding metadata")
			}
			actual[b.Name] = b
		}
		for _, key := range slices.Sorted(maps.Keys(cfg.bindings)) {
			expected, b := cfg.bindings[key], actual[key]
			if b.Script == cfg.WorkerName && expected.Script == "" {
				b.Script = ""
			}
			// Wrangler can provision resources whose IDs are omitted.
			id := expected.resourceID()
			if (id != "" && id != b.resourceID()) || expected.Type != b.Type || expected.Bucket != b.Bucket ||
				expected.Class != b.Class || expected.Script != b.Script || expected.Service != b.Service ||
				(expected.Type == "service" && expected.Entrypoint != b.Entrypoint) {
				p.deploy = true
				r.change("bindings", fmt.Sprintf("%q", key), bindingSummary(b), bindingSummary(expected))
			}
		}
	}
	return p, nil
}

func bindingSummary(b binding) string {
	switch b.Type {
	case "":
		return "missing"
	case "kv_namespace", "d1":
		return strings.TrimSpace(b.Type + " " + b.resourceID())
	case "r2_bucket":
		return b.Type + " " + b.Bucket
	case "durable_object_namespace":
		return strings.TrimSpace(b.Type + " " + b.Class + " " + b.Script)
	case "service":
		return strings.TrimSpace(b.Type + " " + b.Service + " " + b.Entrypoint)
	default:
		return b.Type
	}
}

func (r *nativeRunner) change(area, key string, before, after any) {
	action := Action{Type: "update", Resource: area, Name: key, Detail: fmt.Sprintf("%q -> %q", fmt.Sprint(before), fmt.Sprint(after))}
	_, _ = fmt.Fprintln(r.out, action)
}

// Preview base patches also affect existing Previews. Preserve per-branch
// overrides on every field that already matches the base.
func (r *nativeRunner) diffSettings(p *nativePlan, area string, live, want buildSettings) {
	patch := map[string]any{}
	add := func(key string, before, after any) {
		patch[key] = after
		r.change(area, key, before, after)
	}
	// Remote commands may contain inline credentials.
	if live.Build != want.Build {
		add("build_command", "redacted", want.Build)
	}
	if live.Deploy != want.Deploy {
		add("deploy_command", "redacted", want.Deploy)
	}
	if live.Root != want.Root {
		add("root_directory", live.Root, want.Root)
	}
	if !slices.Equal(live.Paths, want.Paths) {
		add("path_includes", live.Paths, want.Paths)
	}
	node, ok := live.Variables[nodeVersionKey]
	if node != want.Variables[nodeVersionKey] {
		before := node.Value
		if !ok {
			before = "unset"
		} else if node.IsSecret || !nodeNumber.MatchString(before) {
			before = "redacted"
		}
		r.change(area, nodeVersionKey, before, want.Variables[nodeVersionKey].Value)
		patch["environment_variables"] = want.Variables
	}
	if len(patch) > 0 {
		p.patch[area] = patch
	}
}

func nativeCommit(ctx context.Context) (string, error) {
	commit, err := gitCurrentCommitHash(ctx)
	if err != nil {
		return "", err
	}
	if !commitHashPattern.MatchString(commit) {
		return "", fmt.Errorf("cannot resolve checked-out Git commit")
	}
	return commit, nil
}

func (r *nativeRunner) queue(ctx context.Context, commit string) error {
	var build Build
	body := TriggerBuildParams{Branch: r.cfg.ProductionBranch, CommitHash: commit}
	path := r.builds.cfURL("builds", "workers", r.tag, "builds")
	if err := nativeRequest(ctx, r.builds, http.MethodPost, path, body, &build); err != nil {
		return fmt.Errorf("check build history before retrying: %w", err)
	}
	if build.BuildUUID == "" {
		return fmt.Errorf("missing build UUID, check build history before retrying")
	}
	_, _ = fmt.Fprintf(r.out, "Queued build %q for %s\n", build.BuildUUID, commit)
	return nil
}
