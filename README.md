# cf-worker-config

Idempotent reconciler for Cloudflare Worker configuration that sits outside Terraform and wrangler.jsonc. Automates the manual CF dashboard configuration that has no Terraform provider or wrangler CLI support.

## What it does

Manages the gap between Terraform (infra) and wrangler.jsonc (runtime):

- **Repo connection** — connects a GitHub repo to a Worker
- **Build triggers** — production branch, build/deploy commands, preview branches
- **Build variables and secrets** — env vars available during `next build`
- **Runtime secrets** — env vars available to the Worker at request time
- **Post-apply builds** — queues a Workers Build after reconciliation
- **Drift detection** — `plan --fail-on-drift` for scheduled CI checks

## Native Worker Previews with Wrangler

Run from the application repository root. This opt-in mode uses an existing
Workers Builds connection. It reads a dedicated Wrangler JSON or JSONC file
and package.json. It requires no cf-worker-config.json and executes no npm scripts
on the runner. A legacy branch trigger blocks native operations. Migrating it in
Cloudflare is irreversible and must be reviewed separately.

| Environment | Branch | Build and deploy scripts | Preview |
| --- | --- | --- | --- |
| dev | main | `build:cf` and `deploy:cf` | A `previews` object enables `deploy:cf:preview`, which must invoke `wrangler preview` |
| prod | prod | `build:cf:prod` and `deploy:cf:prod` | Omit `previews` |

Node version comes from `.nvmrc`, then `.node-version`, then the leading major
of `engines.node`. The build root is `.` and the include pattern is `*`.

The trusted caller must restrict the repository, environment, ref and checkout
before granting access. Supply `GITHUB_REPOSITORY`, `CLOUDFLARE_ACCOUNT_ID` and
the authorized immutable `CLOUDFLARE_WORKER_TAG` from trusted settings.
Use a scoped `CLOUDFLARE_WORKER_TOKEN` for Worker operations and a distinct
user-owned `CLOUDFLARE_BUILDS_TOKEN` for Builds. The CLI verifies the Worker
identity before calling Builds and checks the connected GitHub repository.
For native Previews, configure the Preview build token in Cloudflare first.
The CLI requires an existing Preview token UUID and leaves token selection to
the operator. It never copies the parent build token into Preview settings.

Only GET requests are retried, at most twice within the client timeout, with
exponential backoff, jitter and support for Retry-After. Writes are sent once.

```bash
cf-worker-config plan --wrangler-config wrangler.dev.jsonc --environment dev --fail-on-drift
cf-worker-config apply --wrangler-config wrangler.dev.jsonc --environment dev
cf-worker-config sync-secrets --wrangler-config wrangler.dev.jsonc --environment dev
cf-worker-config redeploy --wrangler-config wrangler.dev.jsonc --environment dev
```

- `plan` audits build settings, Node version, subdomain flags and declared
  binding metadata for assets, images, R2, Durable Objects, services, KV, D1 and vars.
  Service checks include the entrypoint. KV and D1 checks compare resource IDs when declared in Wrangler.
  It reports individual field changes and redacts remote commands and secret
  values. Only changed fields are patched, preserving unrelated Preview overrides.
- `apply` updates managed settings, including existing Previews when changing
  the Preview base. It disables automatic builds on existing Previews for
  `prod` and `promote-main-to-prod`, including on the run that enables Previews.
  If either Preview is missing or was deleted, the [first push](https://developers.cloudflare.com/workers/ci-cd/builds/api-reference/#manage-previews)
  can create it and trigger a build. Automatic builds continue until a later
  `apply` disables them. Keep Preview builds off if those branches must never build.
  Production settings, subdomain or binding drift queues a build unless `--trigger-build=false` is set.
- `sync-secrets` reads `CF_SECRET_<NAME>` only for `build_secrets` and
  `secrets.required`. Supply separate `CF_PREVIEW_SECRET_<NAME>` mappings for
  Preview values. A name declared in both lists is synced to both destinations.
  List required Preview mappings in `CF_REQUIRED_PREVIEW_SECRETS` as space-separated
  names declared in Wrangler. Setting `previews.vars.PREVIEW_AUTH_REQUIRED` to
  true also requires `CF_PREVIEW_SECRET_PREVIEW_AUTH_PASSWORD` for Preview runtime.
  Missing required values stop sync before any writes. Unmapped optional values
  remain unchanged. After updating the base, sync lists deployed Previews and
  rotates their secrets. A failed rotation is skipped only when a lookup of
  that Preview ID returns HTTP 404 with Cloudflare error code `10025`.
  Runtime updates require `CF_WRANGLER_PATH` pointing to an absolute, pinned
  Wrangler executable outside the application checkout. Values go through stdin.
  Sync queues a build after successful updates. Use `apply` to update `NODE_VERSION`.
- `redeploy` queues the checked-out Git commit. Operations can partially succeed.
  Review the build history before retrying. Re-run `plan` after a failed apply
  and use `redeploy` if the configuration already matches but no build was queued.

### Install Wrangler for secret sync

From the CLI checkout, run the following with Node.js 24. Keep this checkout
outside the application repository.

```bash
cd tools/wrangler
npm ci --ignore-scripts --no-audit --no-fund
export CF_WRANGLER_PATH="$PWD/node_modules/.bin/wrangler"
```

Return to the application root to run `sync-secrets`. When upgrading Wrangler,
review and commit both `tools/wrangler/package.json` and its lockfile together.

## Legacy trigger configuration

Create a `cf-worker-config.json` in your repo. This is strict JSON, not JSONC:

```json
{
  "account_id": "ae97c44fcd31b9289a7455120d2698b2",
  "repo": "worldcoin/tfh-website",
  "repo_connection_uuid": "52ef781c-6fdd-4e2a-b868-c501ed11f0da",
  "workers": {
    "tfh-website-dev": {
      "production_branch": "main",
      "root_directory": ".",
      "path_includes": ["*"],
      "build_caching_enabled": true,
      "build_command": "npm run build:cf",
      "deploy_command": "npm run deploy:cf:dev",
      "preview": {
        "enabled": true,
        "command": "npm run deploy:cf:preview",
        "branch_includes": ["*"],
        "branch_excludes": ["main", "prod", "promote-main-to-prod"],
        "build_vars": {
          "NEXT_PUBLIC_APP_ENV": "preview"
        }
      },
      "build_vars": {
        "NODE_VERSION": "22",
        "NEXT_PUBLIC_APP_ENV": "production",
        "NEXT_PUBLIC_METRICS_API_URL": "https://metrics.worldcoin.org",
        "NEXT_PUBLIC_GTM": "GTM-NC5VGCVL"
      },
      "build_secrets": [
        "NEXT_SERVER_HUBSPOT_API_TOKEN",
        "NEXT_SERVER_ASHBY_API_KEY",
        "NEXT_SERVER_IRONCLAD_API_KEY",
        "NEXT_SERVER_IP_HUB_API_KEY",
        "NEXT_PUBLIC_EMAIL_ENCRYPTION_KEY"
      ],
      "runtime_secrets": [
        "NEXT_SERVER_HUBSPOT_API_TOKEN",
        "NEXT_SERVER_ASHBY_API_KEY",
        "NEXT_SERVER_IRONCLAD_API_KEY",
        "NEXT_SERVER_IP_HUB_API_KEY",
        "NEXT_PUBLIC_EMAIL_ENCRYPTION_KEY"
      ]
    }
  }
}
```

Secret **values** are read from environment variables at apply time, not from the config file.

`repo` and `repo_connection_uuid` are top-level because a config file normally
lives in one application repository and the repo connection is shared by all
Workers in that file. Worker-level repo connection fields are intentionally not
part of the JSON config schema.

If `repo_connection_uuid` is not set, the tool creates/ensures a repo connection
from the `repo` value. For private GitHub repositories, set `GITHUB_TOKEN` or
provide top-level `provider_account_id` and `repo_id` explicitly.

If multiple Workers Builds tokens exist, set `build_token_uuid` or `build_token_name`.
The tool will fail instead of choosing an arbitrary token.

Preview branch filters are optional. If `preview.branch_includes` and
`preview.branch_excludes` are omitted, the tool preserves the Cloudflare
dashboard default: include all branches (`["*"]`) and exclude the worker's
`production_branch`. Configure these fields when multiple Workers are connected
to the same repo and each environment needs its own preview branch scope.
Cloudflare supports `*` as the all-branches wildcard and exact branch names;
partial glob patterns such as `promote-*-to-prod` are not supported by the
Workers Builds API.

The config parser uses Go's standard `encoding/json` with unknown fields rejected.
Wrangler JSONC files use the pinned hujson module for comments and trailing commas.

## Legacy authentication

Requires `CLOUDFLARE_API_TOKEN` with:
- `Workers Builds Configuration: Edit`
- `Workers Scripts: Edit`
- `Workers Scripts: Read`

This must be a **user-scoped** token (CF limitation for Builds API).

## Legacy commands

```bash
# Show what would change
cf-worker-config plan --worker tfh-website-dev

# Apply changes
cf-worker-config apply --worker tfh-website-dev

# Apply changes without queueing a Workers Build
cf-worker-config apply --worker tfh-website-dev --trigger-build=false

# Apply and explicitly choose the build ref
cf-worker-config apply --worker tfh-website-dev --build-branch feature/foo --build-commit abc123

# Show current CF state
cf-worker-config status --worker tfh-website-dev

# Sync build vars/secrets only (skip trigger config)
cf-worker-config sync-build-vars --worker tfh-website-dev

# Sync runtime secrets only
cf-worker-config sync-runtime-secrets --worker tfh-website-dev

# Sync runtime secrets and delete runtime secrets not listed in config
cf-worker-config sync-runtime-secrets --worker tfh-website-dev --prune

# Print the repo connection UUID currently used by a worker
CLOUDFLARE_ACCOUNT_ID=ae97c44fcd31b9289a7455120d2698b2 \
  cf-worker-config get-repo-connection --worker tfh-website-dev

# Drift check in CI
cf-worker-config plan --worker tfh-website-dev --fail-on-drift
```

`apply` always syncs declared build vars and refreshes declared build secrets
when their values are present in the environment. Runtime secrets are not
created or refreshed during `apply`; use `sync-runtime-secrets` when
intentionally creating or rotating runtime secrets. Pass `--prune` to
`sync-runtime-secrets` to delete runtime secrets that exist in Cloudflare but
are not listed in `runtime_secrets`.

`get-repo-connection` does not read `cf-worker-config.json`. It reads the
existing Workers Builds triggers directly from Cloudflare and requires
`--account-id` or `CLOUDFLARE_ACCOUNT_ID`.

`apply` queues a Workers Build by default after reconciliation. In GitHub
Actions, the tool uses `GITHUB_HEAD_REF`/`GITHUB_REF_NAME` and the pull request
head SHA from `GITHUB_EVENT_PATH` when available. Locally, it falls back to the
current git branch and commit, then to `production_branch` for the branch. Pass
`--trigger-build=false` to skip this, or use `--build-branch`/`--build-commit`
to override the detected ref.

`plan --fail-on-drift` is not a strict runtime-secret drift check yet. Runtime
secret values are never compared, and the plan only flags declared runtime
secrets that are missing in Cloudflare. Extra runtime secrets that exist in
Cloudflare but are not listed in config are only deleted by
`sync-runtime-secrets --prune`.

`plan` compares typed desired config against typed Cloudflare API responses. That
is intentionally more stable than a raw JSON diff because Cloudflare responses
contain API-only fields, IDs, defaults, and ordering differences.

## How it fits

```
Terraform           → Worker, KV, domains, DNS, WAF, Zero Trust
wrangler.jsonc       → Runtime bindings, compatibility, observability
cf-worker-config     → Workers Builds integration, repo connection, build env/secrets, runtime secrets
Workers Builds       → Auto build/deploy on git push
```

## Project layout

This is a small single-purpose CLI, so the Go code is intentionally flat and uses
one `package main`:

```
main.go              entrypoint
cli.go               command parsing and dispatch
config.go            cf-worker-config.json loading and validation
cloudflare.go        Cloudflare/GitHub HTTP client
reconciler.go        legacy trigger reconciliation
wrangler.go          Wrangler and npm configuration
native.go            native Workers Builds plan, apply and redeploy
native_http.go       bounded retries for native reads
native_secrets.go    Preview listing and secret synchronization
wrangler_process.go  Wrangler process group and cancellation
```

## Build

Use Go 1.27.5 or later and target a Unix-compatible system such as Linux or
macOS. The CLI uses Unix process groups to stop Wrangler and its child
processes together when a secret sync is cancelled.

```bash
go build -o cf-worker-config .
```
