package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// Both Preview endpoints support this page size.
	previewPageSize = 100
	// Bound listing even if Cloudflare keeps returning full pages.
	maxPreviewPages = 20
	// wranglerTimeout applies to each bulk operation.
	wranglerTimeout = 2 * time.Minute

	secretEnvPrefix        = "CF_SECRET_"
	previewSecretEnvPrefix = "CF_PREVIEW_SECRET_" // #nosec G101 -- Environment variable name prefix only.
	wranglerPathEnvVar     = "CF_WRANGLER_PATH"
)

type nativePreview struct {
	ID         string     `json:"id"`
	PreviewID  string     `json:"preview_id"`
	Branch     string     `json:"branch"`
	AutoBuild  *bool      `json:"auto_build"`
	Name       string     `json:"name"`
	DeployedOn *time.Time `json:"deployed_on"`
}

var previewID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func (r *nativeRunner) listPreviews(ctx context.Context, runtime bool) ([]nativePreview, error) {
	c := r.builds
	endpoint := c.cfURL("builds", "workers", r.tag, "previews")
	if runtime {
		c = r.worker
		endpoint = c.cfURL("workers", "workers", r.cfg.WorkerName, "previews")
	}
	var all []nativePreview
	seen := map[string]bool{}
	for page := 1; page <= maxPreviewPages; page++ {
		var items []nativePreview
		query := url.Values{
			"page":     {strconv.Itoa(page)},
			"per_page": {strconv.Itoa(previewPageSize)},
		}
		path := endpoint + "?" + query.Encode()
		if err := nativeRequest(ctx, c, http.MethodGet, path, nil, &items); err != nil {
			return nil, err
		}
		for _, p := range items {
			key := p.PreviewID
			if runtime {
				key = p.Name
				if !previewID.MatchString(p.ID) || key == "" || strings.HasPrefix(key, "-") || strings.ContainsAny(key, "\x00\r\n") {
					return nil, fmt.Errorf("invalid runtime Preview metadata")
				}
			} else if !previewID.MatchString(key) || p.AutoBuild == nil || p.Branch == "" {
				return nil, fmt.Errorf("invalid Builds Preview metadata")
			}
			if seen[key] {
				return nil, fmt.Errorf("duplicate Preview across pages, retry after Preview updates settle")
			}
			seen[key] = true
			all = append(all, p)
		}
		if len(items) < previewPageSize {
			return all, nil
		}
	}
	return nil, fmt.Errorf("Preview listing exceeded %d pages", maxPreviewPages)
}

// Read only mapped application values. A repository-controlled declaration must
// never select a deployment credential or arbitrary runner environment variable.
func (r *nativeRunner) syncSecrets(ctx context.Context, getenv func(string) string) error {
	cfg := r.cfg
	runtime := map[string]string{}
	preview := map[string]string{}
	for _, name := range cfg.RuntimeSecrets {
		value := getenv(secretEnvPrefix + name)
		if value == "" {
			return fmt.Errorf("missing %s%s", secretEnvPrefix, name)
		}
		runtime[name] = value
		if v := getenv(previewSecretEnvPrefix + name); cfg.Preview.Enabled && v != "" {
			preview[name] = v
		}
	}
	prodVars := map[string]BuildEnvVar{}
	previewVars := map[string]BuildEnvVar{}
	for _, name := range cfg.BuildSecrets {
		value := getenv(secretEnvPrefix + name)
		if value == "" {
			return fmt.Errorf("missing %s%s", secretEnvPrefix, name)
		}
		prodVars[name] = BuildEnvVar{Value: value, IsSecret: true}
		if v := getenv(previewSecretEnvPrefix + name); cfg.Preview.Enabled && v != "" {
			previewVars[name] = BuildEnvVar{Value: v, IsSecret: true}
		}
	}
	if cfg.Preview.Enabled {
		required := strings.Fields(getenv("CF_REQUIRED_PREVIEW_SECRETS"))
		if cfg.previewAuthRequired {
			password := getenv(previewSecretEnvPrefix + "PREVIEW_AUTH_PASSWORD")
			if password == "" {
				return fmt.Errorf("missing %sPREVIEW_AUTH_PASSWORD for protected Previews", previewSecretEnvPrefix)
			}
			preview["PREVIEW_AUTH_PASSWORD"] = password
		}
		for _, name := range required {
			if !secretName.MatchString(name) {
				return fmt.Errorf("invalid name in CF_REQUIRED_PREVIEW_SECRETS")
			}
			if preview[name] != "" || previewVars[name].IsSecret {
				continue
			}
			return fmt.Errorf("missing required Preview mapping %s%s or corresponding Wrangler declaration", previewSecretEnvPrefix, name)
		}
	}
	var path string
	if len(runtime) > 0 || len(preview) > 0 {
		var err error
		path, err = wranglerExecutable(getenv(wranglerPathEnvVar))
		if err != nil {
			return err
		}
	}
	if len(runtime) > 0 {
		if err := r.bulk(ctx, path, runtime, "secret", "bulk"); err != nil {
			return fmt.Errorf("Worker runtime sync: %w", err)
		}
		_, _ = fmt.Fprintln(r.out, "Updated Worker runtime secrets.")
	}
	if len(preview) > 0 {
		if err := r.bulk(ctx, path, preview, "preview", "base-config", "secret", "bulk"); err != nil {
			return fmt.Errorf("Preview base sync: %w", err)
		}
		// A Preview created before the base update inherits the old values.
		previews, err := r.listPreviews(ctx, true)
		if err != nil {
			return fmt.Errorf("listing Previews after base update: %w", err)
		}
		var failures []error
		for _, p := range previews {
			if p.DeployedOn == nil {
				// Wrangler can only patch an existing deployment.
				failures = append(failures, fmt.Errorf(
					"Preview %q has no deployment. Recreate it from the updated base before deploying, or rerun sync-secrets if it has since deployed", p.Name))
				continue
			}
			if err := r.bulk(ctx, path, preview, "preview", "secret", "bulk", "--name", p.Name); err != nil {
				if ctx.Err() != nil {
					return errors.Join(append(failures, ctx.Err())...)
				}
				endpoint := r.worker.cfURL("workers", "workers", cfg.WorkerName, "previews", p.ID)
				lookup := nativeRequest(ctx, r.worker, http.MethodGet, endpoint, nil, nil)
				if api, ok := errors.AsType[*apiError](lookup); ok && api.StatusCode == http.StatusNotFound &&
					len(api.Errors) == 1 && api.Errors[0].Code == cfErrPreviewNotFound {
					_, _ = fmt.Fprintf(r.out, "Skipped deleted Preview %q.\n", p.Name)
					continue
				}
				failures = append(failures, fmt.Errorf("updating Preview %q: %w", p.Name, errors.Join(err, lookup)))
			}
		}
		if len(failures) > 0 {
			return errors.Join(failures...)
		}
		_, _ = fmt.Fprintln(r.out, "Updated Preview base and deployed Preview runtime secrets.")
	}
	if len(prodVars) == 0 {
		return nil
	}
	endpoint := r.builds.cfURL("builds", "workers", r.tag)
	patch := map[string]buildSettings{"production_settings": {Variables: prodVars}}
	if cfg.Preview.Enabled {
		if len(previewVars) > 0 {
			patch["previews_base_config"] = buildSettings{Variables: previewVars}
			endpoint = withExistingPreviews(endpoint)
		}
		_, _ = fmt.Fprintf(r.out, "Preview mappings: %d runtime, %d build. Other values are unchanged.\n", len(preview), len(previewVars))
	}
	return nativeRequest(ctx, r.builds, http.MethodPatch, endpoint, patch, nil)
}

// The workflow pins Wrangler. Reject paths that resolve inside the application.
func wranglerExecutable(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s must be an absolute path to a trusted Wrangler executable", wranglerPathEnvVar)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", wranglerPathEnvVar, err)
	}
	root, err := os.Getwd()
	if err != nil {
		return "", err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolving checkout: %w", err)
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return "", fmt.Errorf("checking Wrangler location: %w", err)
	}
	if filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s must point outside the checkout", wranglerPathEnvVar)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("checking Wrangler executable: %w", err)
	}
	const worldWritable = 0o002
	if !info.Mode().IsRegular() || info.Mode().Perm()&worldWritable != 0 {
		return "", fmt.Errorf("%s must point to a regular file without world write permission", wranglerPathEnvVar)
	}
	return resolved, nil
}

func (r *nativeRunner) bulk(ctx context.Context, path string, values map[string]string, args ...string) (err error) {
	dir, err := os.MkdirTemp("", "cf-worker-config-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	config, err := json.Marshal(map[string]string{"name": r.cfg.WorkerName, "account_id": r.cfg.account})
	if err != nil {
		return err
	}
	file := filepath.Join(dir, "wrangler.json")
	if err := os.WriteFile(file, config, 0600); err != nil {
		return err
	}
	payload, err := json.Marshal(values)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, wranglerTimeout)
	defer cancel()
	cmd := wranglerCommand(ctx, path, append(args, "--config", file)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "CI=true", "WRANGLER_SEND_METRICS=false", "CLOUDFLARE_ACCOUNT_ID=" + r.cfg.account, "CLOUDFLARE_API_TOKEN=" + r.worker.token}
	cmd.Stdin = bytes.NewReader(payload)
	// Do not forward subprocess output: it may contain submitted values.
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("running Wrangler secret bulk: %w", err)
	}
	return nil
}
