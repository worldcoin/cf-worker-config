package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/tailscale/hujson"
)

var (
	cfID              = regexp.MustCompile(`^[0-9a-f]{32}$`)
	workerNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	secretName        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	nodeNumber        = regexp.MustCompile(`^v?([0-9]+(\.[0-9]+){0,2})$`)
	nodeRange         = regexp.MustCompile(`^\s*([~^=]|>=?)?\s*v?([0-9]+)(\.(\d+|[xX*])){0,2}($|[\s|+-])`)
	previewCommand    = regexp.MustCompile(`\bwrangler\s+preview\b`)
)

// Only read the settings owned or audited by this tool. Wrangler owns the full schema.
type wranglerFile struct {
	Name         string            `json:"name"`
	Account      string            `json:"account_id"`
	WorkersDev   json.RawMessage   `json:"workers_dev"`
	PreviewURLs  json.RawMessage   `json:"preview_urls"`
	Route        json.RawMessage   `json:"route"`
	Routes       []json.RawMessage `json:"routes"`
	Previews     json.RawMessage   `json:"previews"`
	BuildSecrets []string          `json:"build_secrets"`
	Secrets      struct {
		Required []string `json:"required"`
	} `json:"secrets"`
	Assets         binding   `json:"assets"`
	Images         binding   `json:"images"`
	Buckets        []binding `json:"r2_buckets"`
	DurableObjects struct {
		Bindings []binding `json:"bindings"`
	} `json:"durable_objects"`
	Services []binding                  `json:"services"`
	KV       []binding                  `json:"kv_namespaces"`
	D1       []binding                  `json:"d1_databases"`
	Vars     map[string]json.RawMessage `json:"vars"`
}

type binding struct {
	ID          string `json:"id"`
	NamespaceID string `json:"namespace_id"`
	DatabaseID  string `json:"database_id"`
	Name        string `json:"name"`
	Binding     string `json:"binding"`
	Type        string `json:"type"`
	Bucket      string `json:"bucket_name"`
	Class       string `json:"class_name"`
	Script      string `json:"script_name"`
	Service     string `json:"service"`
	Entrypoint  string `json:"entrypoint"`
}

// Wrangler uses id for KV. The settings API uses namespace_id for KV
// and accepts both database_id and the older id field for D1.
func (b binding) resourceID() string {
	switch b.Type {
	case "kv_namespace":
		if b.NamespaceID != "" {
			return b.NamespaceID
		}
	case "d1":
		if b.DatabaseID != "" {
			return b.DatabaseID
		}
	default:
		return ""
	}
	return b.ID
}

type nativeConfig struct {
	Worker
	account             string
	subdomain           workerDomain
	bindings            map[string]binding
	previewAuthRequired bool
}

// Only an omitted flag can use the Wrangler default. Explicit null is invalid.
func wranglerBool(name string, raw json.RawMessage) (*bool, error) {
	if raw == nil {
		return nil, nil
	}
	var value *bool
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return nil, fmt.Errorf("%s must be a boolean", name)
	}
	return value, nil
}

func loadWrangler(path, environment, repo string) (*nativeConfig, error) {
	if path == "" || (environment != "dev" && environment != "prod") {
		return nil, fmt.Errorf("--wrangler-config and --environment dev|prod are required together")
	}
	if !filepath.IsLocal(path) || (filepath.Ext(path) != ".json" && filepath.Ext(path) != ".jsonc") {
		return nil, fmt.Errorf("--wrangler-config must be a relative .json or .jsonc path")
	}
	if (environment == "dev" && strings.HasPrefix(filepath.Base(path), "wrangler.prod.")) ||
		(environment == "prod" && strings.HasPrefix(filepath.Base(path), "wrangler.dev.")) {
		return nil, fmt.Errorf("config filename and --environment disagree")
	}
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, fmt.Errorf("GITHUB_REPOSITORY must be owner/repository")
	}
	root, err := os.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if filepath.Ext(path) == ".jsonc" {
		data, err = hujson.Standardize(data)
		if err != nil {
			return nil, fmt.Errorf("invalid JSONC in %s", path)
		}
	}
	var file wranglerFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if !cfID.MatchString(file.Account) || !workerNamePattern.MatchString(file.Name) {
		return nil, fmt.Errorf("invalid account_id or name in %s", path)
	}
	var previews struct {
		Vars struct {
			Auth bool `json:"PREVIEW_AUTH_REQUIRED"`
		} `json:"vars"`
	}
	if file.Previews != nil && (file.Previews[0] != '{' || json.Unmarshal(file.Previews, &previews) != nil) {
		return nil, fmt.Errorf("invalid previews object or PREVIEW_AUTH_REQUIRED flag")
	}
	if environment == "prod" && file.Previews != nil {
		return nil, fmt.Errorf("previews are only supported on dev")
	}
	for _, names := range [][]string{file.BuildSecrets, file.Secrets.Required} {
		seen := make(map[string]bool)
		for _, key := range names {
			if !secretName.MatchString(key) || key == nodeVersionKey || seen[key] {
				return nil, fmt.Errorf("invalid, reserved or duplicate secret name in %s", path)
			}
			seen[key] = true
		}
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
		Engines struct {
			Node string `json:"node"`
		} `json:"engines"`
	}
	data, err = root.ReadFile("package.json")
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &pkg); err != nil {
		return nil, fmt.Errorf("parsing package.json: %w", err)
	}
	node, err := readNodeVersion(root, pkg.Engines.Node)
	if err != nil {
		return nil, err
	}
	branch, suffix := "main", ""
	if environment == "prod" {
		branch, suffix = "prod", ":prod"
	}
	for _, script := range []string{"build:cf" + suffix, "deploy:cf" + suffix} {
		if strings.TrimSpace(pkg.Scripts[script]) == "" {
			return nil, fmt.Errorf("missing package.json script %s", script)
		}
	}
	preview := Preview{Enabled: file.Previews != nil}
	if preview.Enabled {
		if !previewCommand.MatchString(pkg.Scripts["deploy:cf:preview"]) {
			return nil, fmt.Errorf("deploy:cf:preview must invoke wrangler preview")
		}
		preview.Command = "npm run deploy:cf:preview"
		preview.BranchExcludes = []string{"prod", "promote-main-to-prod"}
	}
	workersDev, err := wranglerBool("workers_dev", file.WorkersDev)
	if err != nil {
		return nil, err
	}
	previewURLs, err := wranglerBool("preview_urls", file.PreviewURLs)
	if err != nil {
		return nil, err
	}
	if workersDev == nil {
		enabled := file.Route == nil && len(file.Routes) == 0
		workersDev = &enabled
	}
	cfg := &nativeConfig{
		account: file.Account, previewAuthRequired: previews.Vars.Auth,
		subdomain: workerDomain{Enabled: workersDev, Previews: previewURLs},
		Worker: Worker{
			WorkerName: file.Name, Repo: repo, ProviderAccountName: owner, RepoName: name,
			ProductionBranch: branch, RootDirectory: ".", PathIncludes: []string{"*"},
			BuildCommand: "npm run build:cf" + suffix, DeployCommand: "npm run deploy:cf" + suffix,
			BuildVars: map[string]string{nodeVersionKey: node}, BuildSecrets: file.BuildSecrets, RuntimeSecrets: file.Secrets.Required,
			Preview: preview,
		},
	}
	cfg.bindings, err = file.expectedBindings()
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

func readNodeVersion(root *os.Root, engine string) (string, error) {
	for _, path := range []string{".nvmrc", ".node-version"} {
		data, err := root.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		m := nodeNumber.FindStringSubmatch(strings.TrimSpace(string(data)))
		if m == nil {
			return "", fmt.Errorf("invalid Node version in %s", path)
		}
		return m[1], nil
	}
	if m := nodeRange.FindStringSubmatch(engine); m != nil {
		return m[2], nil
	}
	return "", fmt.Errorf("set a Node version in .nvmrc, .node-version or package.json engines.node")
}

func (f *wranglerFile) expectedBindings() (map[string]binding, error) {
	result := map[string]binding{}
	groups := map[string][]binding{"r2_bucket": f.Buckets, "durable_object_namespace": f.DurableObjects.Bindings, "service": f.Services, "kv_namespace": f.KV, "d1": f.D1}
	if f.Assets.Binding != "" {
		groups["assets"] = []binding{f.Assets}
	}
	if f.Images.Binding != "" {
		groups["images"] = []binding{f.Images}
	}
	for key, value := range f.Vars {
		kind := "json"
		if value[0] == '"' {
			kind = "plain_text"
		}
		groups[kind] = append(groups[kind], binding{Binding: key})
	}
	for kind, items := range groups {
		for _, item := range items {
			key := item.Binding
			if kind == "durable_object_namespace" {
				key = item.Name
			}
			if key == "" || result[key].Type != "" || (kind == "r2_bucket" && item.Bucket == "") || (kind == "service" && item.Service == "") || (kind == "durable_object_namespace" && item.Class == "") {
				return nil, fmt.Errorf("invalid or duplicate %s binding", kind)
			}
			item.Type = kind
			result[key] = item
		}
	}
	return result, nil
}
