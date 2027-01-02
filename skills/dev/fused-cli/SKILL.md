---
name: fused-cli
description: "Set up and operate fused-cli: install or authenticate it, inspect identity, log out, configure Engine access, discover/import Registry services from docs (`service import`), scaffold TypeScript modules (`service init`, `app init`, `grant init`, `service sync`), manage Execution Grants (`grant`), sync catalog types (`grant sync`, `app sync`), manage teams/people/RBAC/per-operation team access/workspace access/personal credentials, declare `ownerTeam`, select a domain skill, start an Engine, or diagnose connection failures. Trigger on 'fused-cli', 'whoami', 'logout', 'engine-url', 'api-key', 'find a service', 'service import', 'service init', 'app init', 'grant init', 'service sync', 'grant', 'sync', 'team access', 'workspace access', 'workspace role', 'add user', 'personal credential', 'ownerTeam', 'owner-team', 'required permissions', 'FUSED_LICENSE_KEY', or no running Engine."
---

# fused-cli

`fused-cli` is the config-as-code interface to a Fused Engine: TypeScript
modules under `fused/{services,apps,grants}/*.ts` (or `-f <path>`) declare
desired state, scoped `plan` previews the diff against the Engine, and scoped
`apply` pushes it.

## Service Modules, Fused Apps, Execution Grants, and Catalog Sync

All three declarative primitives use pure TypeScript under `fused/` and share a
symmetric `<resource> init|validate|plan|apply|sync` command lifecycle:
TypeScript service modules (`fused/services/*.ts`) live under `fused-cli service`,
Fused Apps (`kind: unified_app`, `fused/apps/*.ts`) live under `fused-cli app`,
and Execution Grants (`kind: grant`, `fused/grants/*.ts`) live under
`fused-cli grant`. `service sync` pulls active workspace services from Engine
into `fused/services/<slug>.ts`, while `grant sync` and `app sync` generate
local static catalog type bindings. Retired draft delivery wrappers, YAML
config files, and standalone legacy roots are no longer part of the CLI.

```sh
fused-cli service init acme-billing --openapi fused/specs/acme-billing.yaml --owner-team team-billing
fused-cli service plan acme-billing
fused-cli service apply acme-billing
fused-cli service sync
fused-cli app init customer-brief --owner-team team-crm
fused-cli app plan -f fused/apps/customer-brief.ts
fused-cli app apply -f fused/apps/customer-brief.ts
fused-cli app list
fused-cli app versions list customer-brief
fused-cli app show customer-brief@1.0.0
fused-cli grant init billing-worker --bucket default --allow customer-brief:run
fused-cli grant plan -f fused/grants/billing-worker.ts --json
fused-cli grant apply -f fused/grants/billing-worker.ts --json
fused-cli grant mint billing-worker
fused-cli grant sync billing-worker --language typescript
fused-cli app sync fused/apps/customer-brief.ts
fused-cli app sync --operation acme-billing:getInvoice
fused-cli app runtime-client --out ./vendor
```

Fused Apps are TypeScript files (`fused/apps/<name>.ts`) defining reusable functions compiled by Engine during `app plan` and invoked via Engine's single `POST /v1/execute` and `/mcp` surfaces; credentials and caller access are assigned via Execution Grants. Destructive version actions (`app deactivate`) and exact version inspection (`app show`) require `name@version` or an immutable version ID. Execution Grants declare target buckets (with base-service `serviceBuckets`/`webhookBuckets`/`versionPins`), OIDC trust rules, shared multi-replica quotas (`FUSED_TOKEN_QUOTAS`), and explicit operation/event allowlists (`<service>:<operation>`, `<service>/mcp:<operation>` with zero `mcp_` prefixing, `<service>/a2a:<action>`, `<app>:<function>`, or wildcards `<service>:*`, `<service>/mcp:*`, `<service>/a2a:*`) without storing secrets; see the `fused-grant` skill for OIDC minting of revocable opaque tokens (`fused-tok-...` / `fused-sub-...`), team approvals, and break-glass `--static` tokens.

Service reads default to enabled workspace services: `service list`, `service version list`, and `service operation list`, while top-level interactive `fused-cli find [target-slug]` (including `--grant <name>` to include bucket-synced MCP catalogs) searches across enabled workspace services (primary, `/mcp`, and `/a2a` surfaces) and deployed Fused Apps (humans in a TTY; automation should use `service operation list <service-slug> --search <query> --json` or `app show <app-name@version> --json`). Add `--registry` for catalog reads, for example `service list --registry --search gmail` or `find stripe --registry`. Use `fused-cli logs <execution-id> [--full]` to inspect execution attribution (`bucket_id`, `grant_id`, `token_id`) and payloads omitted from runtime `ExecutionReceipt`s. Use `--search` consistently for list filtering. Use `connect <service-name>` to set up or edit provider authentication (the picker highlights configured methods, `--bucket` defaults to `default`, and one quoted `"name=value, name=value"` argument with `--no-input` supports automation, including shell-expanded values). Manage bucket entries with `bucket set <name>[=<value>]`, `bucket get <name>`, and `bucket remove <name>` using `--bucket` and `--type secret|env|cert` (default `secret`), or pass `--service <slug>` (with `--location` on `set`) for service-scoped values and provider credential deletion. Inspect bucket contents with `bucket show <bucket>` (`--services`, `--connections`, `--secrets`, `--values`), and manage opt-in secret reveal via `bucket secret reveal|exportable`.

For external applications that authenticate workspace users into Fused Engine's OAuth 2.0 authorization server (control-plane management APIs), register permanent OAuth clients in the Engine dashboard under **Settings → OAuth Clients**, or call `POST <engine-url>/oauth/register` directly for temporary one-hour clients (`https://` or HTTP loopback redirect URIs; query `GET <engine-url>/.well-known/oauth-authorization-server` for `scopes_supported`). Registration grants no workspace access until a user signs in, approves consent, and completes Authorization Code with PKCE S256. For CLI and script management access, use `fused-cli login` or personal API keys (`fused-cli workspace user credential issue`). This is separate from storing third-party provider OAuth credentials with `fused-cli connect` and from runtime Execution Grants (`fused-cli grant`).

For deleting an owned Registry service, scheduling its deletion, or keeping named
audit history, use `service registry lifecycle|delete|deprecate|cancel-deletion`.
Read the `fused-workspace` skill's Registry deletion section for exact flags,
ownership, confirmation, and propagation semantics. `service remove` remains
workspace-only; `service deprecate --at` remains advisory. Check
`fused-cli service registry --help` before using these commands with an older CLI.

## Standing up an Engine (before you have one to connect to)

Everything below this section assumes an Engine is already running somewhere
reachable. If `fused-cli` is failing with a connection error, or the user
hasn't stood up an Engine yet at all, that's a different problem -- here's
how to actually start one.

Prerequisites are **PostgreSQL 16+** and a `FUSED_LICENSE_KEY` issued by
Fused -- get the key from the dashboard/account team at
[usefused.com](https://usefused.com) if you don't have one. Engine accepts one
standard Postgres DSN and creates or upgrades its own tables through it during
startup.

```shell
# Native binary. `latest/download` always resolves to the newest release; swap
# it for `download/<tag>` when a build must be repeatable.
OS=$(uname -s)
ARCH=$(uname -m | sed 's/aarch64/arm64/')
ARCHIVE="fused_${OS}_${ARCH}.tar.gz"
BASE="https://github.com/Usefused/engine/releases/latest/download"

curl -LO "${BASE}/${ARCHIVE}"
curl -LO "${BASE}/checksums.txt"
sha256sum --check --ignore-missing checksums.txt
tar -xzf "${ARCHIVE}"
mv fused-engine /usr/local/bin/

export FUSED_DATABASE_URL="postgres://fused:password@localhost:5432/fused?sslmode=disable"
export FUSED_LICENSE_KEY="<license key from the Fused dashboard>"
fused-engine start
```

Or via Docker. Two variants are published: `ghcr.io/usefused/engine:latest`
carries the embedded Admin UI, and `ghcr.io/usefused/engine:headless` is the
API/runtime without it. Both are moving tags; every release also publishes
`:<tag>` and `:<tag>-headless`, and production should pin one.

```shell
docker pull ghcr.io/usefused/engine:latest
docker run \
  -e FUSED_LICENSE_KEY="<license key>" \
  -e FUSED_DATABASE_URL="postgres://..." \
  -e FUSED_ENCRYPTION_KEY="$(openssl rand -base64 32)" \
  -p 8081:8081 \
  ghcr.io/usefused/engine:latest
```

All three environment variables are required -- a container given only the
license key will not come up. `FUSED_ENCRYPTION_KEY` is the 32-byte AES key
protecting every at-rest secret; the value committed in `engine.yaml.example`
is publicly known and must never be used outside local throwaway dev. A
`ghcr.io` pull failing with `unauthorized` means the package isn't public yet
-- `docker login ghcr.io` with a token carrying `read:packages`.

Defaults: HTTP API + Admin UI + runtime (`POST /v1/execute`, `/mcp`, `/engine/graphql`) on `:8081`, plus an
embedded NATS server on `:4222` when no external `NATS_URL` is set (external
NATS is required to horizontally replicate Engine). Override ports via
`--port`/`--webhook-port` flags, environment variables, or
`engine.yaml` (`--config` flag, default path `engine.yaml`) -- flags win over
env vars win over the config file. The license key itself resolves
`--license-key`, then `FUSED_LICENSE_KEY` in a local `.env`, then
`engine.license_key` in `engine.yaml`, then an inherited `FUSED_LICENSE_KEY`
process variable; `FUSED_API_KEY` is never a license source. The Engine
refuses to boot without a valid key and has no offline mode that bypasses the
Registry handshake.

Once it's up, point `fused-cli` at it (see "First-time setup" below), and
check `curl http://<engine-host>:8081/health` if you need to confirm it's
actually reachable.

## First-time setup

Every command that talks to an Engine needs two things. The Engine URL resolves
as flag -> environment -> local config -> error. The credential resolves as
flag -> saved login/local config -> `FUSED_API_KEY` -> `FUSED_LICENSE_KEY` ->
error.

- Engine URL: `--engine-url` flag, `FUSED_ENGINE_URL` env var, or
  `fused-cli config set engine-url <url>`
- Credential: `--key` flag, a credential saved by `fused-cli login` or
  `fused-cli config set api-key <key>`, `FUSED_API_KEY` personal/service
  fallback, or `FUSED_LICENSE_KEY` bootstrap Owner fallback.

```shell
fused-cli --engine-url https://engine.example.com login
fused-cli whoami
fused-cli logout
fused-cli config get engine-url
fused-cli config list
fused-cli config reset      # deletes the local config file entirely
```

`login` normally opens the selected Engine's sign-in page. Choose managed Fused
Auth (email, social, or enterprise SSO) or enter an existing Engine API key in
that page. The CLI locally generates the resulting `fsk_` credential, while the
Engine stores only its hash and binds it to the authenticated Engine subject;
the browser never receives the generated credential. Use `--no-browser` to
print the URL for a remote/headless session. `login --no-input` is valid because
browser approval needs no terminal prompt; combine it with `--no-browser` to
approve from another device. Unattended automation should continue using
`--key` or `FUSED_API_KEY`; do not leave a login poll waiting for human approval
in CI.

The local config stores `engine-url`, `api-key`, non-settable provenance
metadata, and expiry metadata for Engine-issued managed CLI credentials. A saved key
takes precedence over ambient credential variables; use `--key` for an
intentional one-command override.

Use `whoami` to inspect the effective credential selected by that precedence.
Agents must use `whoami --json` before a production mutation when more than one
of saved login, `FUSED_API_KEY`, or `FUSED_LICENSE_KEY` may be present; branch
on `local_credential_source` and the returned Engine identity instead of
guessing from the shell environment.
It prints only non-secret identity, account/workspace, source, authentication
method, and expiry data. Use `logout` to revoke the saved managed CLI login and
clear its local key/expiry metadata. Logout intentionally ignores `--key` and
credential environment overrides: revocation must target the saved credential
at its saved Engine. It preserves `engine-url`, retains local state when remote
revocation fails so the user can retry, and warns when `FUSED_API_KEY` or
`FUSED_LICENSE_KEY` will continue authenticating future commands. A manually
saved API key has no managed-login provenance and is left unchanged.

## Global flags

- `--key` / `--engine-url` -- override config/env for one invocation
- `-f, --file <path>` -- point at a specific config file, disabling `fused/`
  directory discovery
- `--no-input` -- fail with remediation rather than opening a prompt;
  `CI=true` enables this automatically. Browser login is allowed because it
  polls an explicit approval URL without reading terminal input.
- `--timeout <duration>` -- bound Engine requests (default `1m`; spec imports
  and `service import apply` use `20m` unless this flag is set explicitly)
- `--request-id <request-id>` -- attach a non-secret audit correlation ID to every
  Engine request
- `--readme` -- print the full CLI reference and exit
- `--version`

SIGINT/SIGTERM cancel outstanding Engine requests. `CI=true` also disables the
release update check; set `FUSED_NO_UPDATE_CHECK=1` when only the update check
should be disabled. In non-interactive mode, replace prompt-oriented options
with explicit inputs (for example, use `service import discover --select METHOD:/path`
and an explicit enrichment decision instead of opening selectors).

## Command surface drifts faster than these skills -- verify with `--help`

Every command list in this skill and its six domain skills
(`fused-workspace`, `fused-unified-app`, `fused-grant`, `fused-bucket`,
`fused-config`, `fused-notifications`) reflects the subcommands/flags that existed when that
file was last updated -- not a live source of truth. Before running any
subcommand you haven't just confirmed, run `fused-cli <command> --help` (e.g.
`fused-cli service --help`, `fused-cli grant --help`) to see its actual
current flags and any subcommands these files don't list yet. `fused-cli
--readme` dumps the full reference for every command at once, useful when
you need the whole surface rather than one subcommand. Treat a command list
in any of these skills as a starting point for what's likely available, not
the final word on exact syntax.

Command grammar is action-first after each resource group because every action
is a real Cobra subcommand. For example, use `grant init <grant-name>`,
`grant show <grant-name>`, `grant mint <grant-name>`, `grant revoke <grant-name>`, `service add <service-slug>`, and
`app deactivate <app-name@version>`. Running a group without an
action or passing an unexpected positional argument is an error; use the
group's `--help` output to choose the exact subcommand.

## Structured output for agents

Use `--json` whenever the confirmed command help exposes it. This includes
read/list/show/validate commands, plan commands, `service import apply`, `app init`, `app apply`,
`app deactivate`, `service sync`, `grant init|validate|plan|apply|list|show|mint|approve|reject|revoke|delete|provider`,
`workspace team access operation grant|list|impact|revoke`, `app sync`, and `grant sync`. Do not
scrape IDs, minted or static tokens, receipt fields, retry timing, or execution results
from human output. A command without `--json` must be treated as a human-only
mutation unless its domain skill documents a stable alternative.

`fused-cli skill install` installs from the immutable `skills/<version>/`
snapshot shipped beside a release binary when available. This is intentionally
the first source so agent instructions work offline and stay aligned with the
installed CLI; network and embedded copies support older or source-built
installations.

## Permissions and team access

Use `workspace team` and `workspace user` for RBAC (including narrow Stage 1
per-operation team grants under `workspace team access operation
grant|list|impact|revoke`), and `workspace access` when a specific bucket
or Fused App scope should be usable by everyone in the local workspace.
The access commands use the shared Engine `app` resource. Generic app-access
commands require the stable `APP_ID` shown by `app list`. These are immediate
access-management commands, not config-file fields. Read
[reference/access-management.md](reference/access-management.md) before
changing membership, roles, resource access, personal credentials, or resource
ownership. Prefer human names/slugs for resource commands and use the
displayed `APP_ID` for generic app access. Use `workspace team
eligible-owners` before declaring `ownerTeam` on a service module
(`fused/services/*.ts`), Fused App (`fused/apps/*.ts`), or Execution Grant
(`fused/grants/*.ts`).

Permission-sensitive CLI flows must follow the denial protocol in that
reference: stop the blocked action, preserve drafts and plans, tell the user
the missing permission and resource, and name the narrowest relevant access
command for an authorised administrator. Never self-grant, switch credentials,
broaden a role, or retry with guessed authority. Reading access state requires
`access.read`; changing it requires `access.manage`, and assigning Owner also
requires `account.manage`.

## Declarative project layout (`fused/`)

All declarative Fused configs are TypeScript modules under `fused/`:

- `fused/services/<name>.ts` — `export default service("<slug>", { from?, serviceId?, version?, versions?, ownerTeam?, public?, auth?, security?, headers?, cache?, executionPolicy?, connectionProfiles?, deprecations?, after()? })`
- `fused/apps/<name>.ts` — `export default app("<slug>", { version, ownerTeam? }, ...)` with `useFunction(...)`
- `fused/grants/<name>.ts` — `export default grant("<name>", { bucket, ownerTeam?, allow, trust, ... })`

Legacy YAML config files are not supported in Fused v1. Each declarative
primitive owns symmetric `<resource> init|validate|plan|apply|sync`
commands with an optional positional short name or file path (omit the argument
to discover every file in that primitive's directory): `service
validate|plan|apply [service-name-or-path]` manage `fused/services/*.ts`
(omitting the target composes all `fused/services/*.ts` together),
`app validate|plan|apply [app-name-or-path]` manage Fused Apps
(`kind: unified_app`), and `grant validate|plan|apply [grant-name-or-path]`
manage Execution Grants (`kind: grant`). Apply in dependency order:
services -> Fused Apps -> Execution Grants.

## Start a service module, Fused App, or Execution Grant

Use `service init` (or `service sync` to pull active workspace services from
Engine) for TypeScript service modules, `app init <app-name>` for a Fused App,
and `grant init <grant-name>` for an Execution Grant:

```shell
fused-cli service init <service-name> --openapi fused/specs/<name>.yaml --owner-team <team-slug>
fused-cli service init <service-name> --engine <slug>[@<version>] --owner-team <team-slug>
fused-cli service sync [service-slug...]
fused-cli app init <app-name> --version 1.0.0 --owner-team <team-slug> --description '<summary>'
fused-cli grant init <grant-name> --bucket default --allow <service>:<operation> --owner-team <team-slug>
```

For explicit legacy maintenance, `fused-cli service refresh-missing-contracts --limit <n>` refreshes a bounded batch of activated
versions whose runtime snapshot is missing or unpinned. It never runs as an
implicit workspace-wide fallback. Preserve its Registry-issued generation pin
exactly and report partial failures instead of widening or replaying the batch.

## How plan/apply staleness is caught

`plan` prints the Engine's complete plan summary and, with `--json`, includes
that summary and any notifications alongside the receipt fields. It hashes
the config file's content locally and sends that hash (not just a plan ID) to
the Engine, then writes a local receipt at
`.fused/.state/<config-key>.plan.json` (`config_key`, `plan_id`, that same
`source_hash`, and the normalized `engine_url`).

`apply` with no `--plan-id` preflights every selected config before applying
the first one. It rejects a receipt when its config hash changed, when it has
no `engine_url`, or when it targets a different Engine. Re-run `plan` against
the intended Engine to replace an invalid receipt; there is no legacy bypass
for an unbound or cross-Engine receipt. The all-config preflight prevents a
bad later receipt from being discovered only after an earlier config was
already applied. Passing an explicit `--plan-id` uses the current config hash
and active Engine directly, so use it only when the plan ID was captured from
that exact config and target. Each successfully applied resource also emits a
secret-safe OTEL audit event; a partial multi-config apply therefore retains
evidence for the resources that changed before a later failure. CLI-managed
config and receipt writes use validated same-directory atomic replacement and
preserve an existing file's permission mode.

`app apply --json` returns the confirmed deployment receipt array containing
`config_key`, `plan_id`, `status`, `app_family_id`, `app_id`, and the single
`execution_url` (`<engine-url>/v1/execute`). Authorize callers separately with an
Execution Grant (`fused-cli grant init` + `fused-cli grant plan` + `fused-cli grant apply`,
then `fused-cli grant mint` or OIDC workload exchange).

An active apply lease returns `plan_apply_in_progress` with HTTP `Retry-After`,
`error.details.retry_after_seconds`, and
`error.details.apply_lease_expires_at`. Respect that bounded delay; do not poll
aggressively or treat the 409 as a permanent lock. A changed revision instead
requires a new plan.

## Importing a provider API

Registry search and import are separate permissions: `service list --registry --search`
requires `catalogue.read`; creating or updating a service with `service plan` /
`service apply` (for static specs) or `service import discover` / `service import apply`
(for API documentation) requires `catalogue.import`; reading an import
session requires `catalogue.read`. A visible Registry result does not grant
`service.manage`, `service.consume`, or workspace activation. If import is
denied, preserve the source and plan, report the missing permission/resource,
and follow [reference/access-management.md](reference/access-management.md);
do not try another credential or grant access automatically.

For agent-readable discovery, pass `--json` to read-only inspection commands.
Start with `service list --json`; use `service show --registry --json` and
`service operation list --registry --json` when Registry-wide discovery is needed. Paginated
reads return `items`, `total`, `limit`, and `offset`. Operation lists remain a
deliberately bounded summary. Fetch one exact contract with `service operation
show <slug> <operation-name> --version <version> --json`, opting into request
and response bodies only when needed.

For a command using `--json`, treat a non-zero exit as a structured failure and
decode stderr as `{ "ok": false, "error": { ... } }`. Branch on `error.code`
and `error.retryable`; show `error.remediation` to the user and retain
`error.trace_id` for support. Engine errors may also include bounded reviewed
fields such as `error.details.server_detail`, dependency stage/status, or
apply-lease timing. Render those fields because this CLI talks to the user's
dedicated Engine, but never copy them into OTEL, analytics, or durable receipts.
Arbitrary proxy bodies and credential-shaped strings remain hidden.
Do not retry when `retryable` is false and do not parse the human error string
to recover fields already present in the object.

Import apply failures additionally carry the slim recovery contract
`code`, `phase`, `operation_id`, `commit_state`, and `recovery` inside
`error`. `commit_state` is `not_committed`, `committed`, or `unknown`; run the
exact `recovery` command instead of inferring safety from the HTTP status.
If Registry publication commits but Engine workspace activation fails, apply
returns `import_workspace_activation_failed` with `phase=workspace_activation`
and `commit_state=committed`. Treat the import as published, run the pinned
file-free `service add ... --service-id ... --version ...` recovery,
and never replay the import merely because the composite command exited non-zero.
Engine authentication, authorization, and preflight-audit failures on import
routes use the same shape before Registry is reached. Authentication recovers
with `fused-cli login`; permission denial points an authorized workspace owner
to `fused-cli workspace team access workspace set --help` instead of implying that
`whoami` can grant access. Transport timeout text never includes the raw Engine
URL; use the wrapped error only for local logs.

For static machine-readable specifications (OpenAPI 3, Swagger 2, Google
Discovery, AsyncAPI, Postman Collection, GraphQL SDL, A2A Agent Card, or MCP),
scaffold a TypeScript module with `fused-cli service init` and onboard it
through `fused-cli service plan` and `fused-cli service apply`. For API
documentation sites where no spec file exists, use `fused-cli service import
discover` and `fused-cli service import apply`.

Treat a successful `service import apply` as the completion signal for the contract
mutation. Allow endpoint semantic-search ranking to catch up asynchronously:
background enrichment retries transient failures, and a periodic repair sweep
recovers interrupted work. Do not re-run discovery/apply or wait/poll merely for
that optional enrichment.

`service import apply --json` returns the complete receipt-bound committed proof after
the client validates its operation, service, version, revision, action, and
commit state. Failures continue to use the shared structured error envelope on
stderr, including the import recovery contract when commit state is not a clean
success.

Large reviewed contracts receive a 20-minute import request budget by
default; an explicit global `--timeout` overrides it. Treat timeout, connection
reset, EOF, malformed/truncated 2xx, and an incomplete or identity-mismatched
success proof as non-retryable `import_apply_outcome_unknown`: the Registry
transaction may have committed even though the CLI never received an authoritative
response. A success proof must match the receipt operation and report
`applied`/`complete`/`committed` with complete service and version identities.
Run `fused-cli service import status <operation-id>` using the plan ID from the receipt;
this is a read-only recovery command and never replays the mutation. A repeated
`service import apply` with the exact same plan ID and review hash is also idempotent:
after commit it returns the atomically stored service/version result, while a
different review hash remains rejected. Do not create a fresh plan merely to
recover a lost response.

A `pending` status uses `commit_state=unknown` because a concurrent apply may
hold the plan lock while its writes are still invisible. It carries in-progress
poll guidance rather than a terminal `recovery` command; wait and read status
again without replaying apply. Terminal `failed` or
`IMPORT_RESULT_UNAVAILABLE` status includes a stable code and a non-looping
planning recovery command. A complete committed status alone prints the stored
service/version result.

Read import diagnostics by stable `code`, `disposition`, source format/version,
and JSON pointer. `captured` means the source meaning survived, `diagnosed`
means it was preserved or bounded but is not fully executable, and
`strict_error` means strict import must stop. Keep provenance as evidence; do
not infer execution support from human message text.

When a reviewed overlay supplies a provider fact absent from the source, keep
its non-secret research and acceptance evidence under the sibling FusedImport
repository's `acceptance/openapi-execution-contract/` area. Fused's
`contract-fixtures/` tree is reserved for provider-neutral executable contracts,
so future imports cannot quietly make production tests depend on one provider.
Record the source URL, stable section/anchor or quote summary, retrieval date,
reasoning, target contract field, and disposition. Do not claim a provider
baseline when its source specification is not checked in; record that absence
explicitly, and never place credentials, response bodies, or copied secrets in
the evidence folder.

Service versions and runtime snapshots carry `contract_version` plus
`required_capabilities`. The CLI is a transport mirror, not the compatibility
authority: never remove, default, or locally reinterpret these fields. An
unknown additive documentation field is harmless, but an unknown required
capability must remain visible so Registry/Engine can reject execution with
`execution_capability_required`. Re-importing or stripping the field is not a
remediation; use an Engine version that declares support or publish a contract
whose execution semantics are actually implemented.

Use `service version list --registry` for bounded browsing and target resolution. Its GraphQL
selection contains only version identity, status, and the execution envelope;
do not add documentation, authentication, or policy objects to that list path.
Full version contracts belong only to workflows that actually round-trip them,
such as service synchronization, and their Registry reads must remain
set-based rather than issuing one singular resolver per service.

A 2xx apply through Engine also activates the exact imported version in that
workspace and persists the Registry slug used by later workspace services,
Fused Apps, and Execution Grants. If the
client receives a proxy timeout or other non-2xx response, do not infer
activation merely because Registry search can already see the committed row;
verify with `service list -q <slug>` and use the normal workspace
plan/apply flow to activate it.

```shell
# Static spec onboarding: author fused/services/<slug>.ts and plan/apply it.
fused-cli service init billing-api --openapi ./openapi.yaml
fused-cli service plan billing-api
fused-cli service apply billing-api

# Read-only recovery after a timeout or lost `service import apply` response.
# The plan ID is also the stable operation ID.
fused-cli service import status <operation-id>
```

`--overlay` on `service import discover` accepts a local JSON file only (for
static specs, declare `auth`, `security`, and `headers` in `fused/services/*.ts`).
The CLI transports overlay bytes unchanged; never parse, normalize, merge, or
hash the overlay in the CLI or an agent wrapper. Registry is the sole owner of
overlay validation and canonicalization. It returns source and overlay hashes
for audit information and an opaque combined `review_hash` that authorizes apply.
Registry also returns an informational `source_bundle_hash` covering the exact
root, overlay, ordered captured dependencies, source format, and adapter version.
Apply replays that immutable bundle without fetching the provider again, so a
Registry restart or changed/unavailable source between discovery and apply does
not change what was reviewed. Missing or corrupt bundle data fails closed; never
substitute a new download or treat `source_bundle_hash` as an apply credential.
Engine receives only the canonical Fused snapshot and never reads the import
bundle. The local receipt stores the review identity without storing the
overlay path or content, and apply uses only `plan_id` plus `review_hash`
without rereading either input. For a direct apply, pass `--plan-id` with
`--review-hash`; a source hash is not an apply credential. Re-discover when a
receipt lacks `review_hash`.

Set `--target all|endpoints|webhooks` explicitly when the user's requested
contract scope is known; it defaults to `endpoints`. The plan persists that choice,
so apply uses the reviewed scope without another selection step. Never infer
`webhooks` merely because the source is AsyncAPI: use the user's intended
runtime contract. Re-importing one target on an existing provider version is
non-destructive to the other target: `endpoints` replaces endpoint rows and
endpoint/shared execution config while retaining webhook rows and verification
policy; `webhooks` replaces webhook rows and webhook policy while retaining
endpoint rows, authentication, routing, connection profiles, and core execution
policy. Use `all` only when one reviewed artifact authoritatively contains both.

For a webhook-only fragment whose `info.version` identifies the source artifact
rather than the destination service version, pass `--destination-version` with
`--target webhooks`. The destination must be an exact existing version of the
owned service; Registry rejects creation and cross-scope use. `--version` keeps
its existing meaning as a fallback when the source itself has no version. The
CLI sends these values separately, records only whether a destination was
present in OTEL, and rejects a successful response that does not echo the exact
destination so an older server cannot silently ignore the new field. The
destination must already use Registry's current execution-contract version;
partial attachment never relabels a retained older endpoint contract. Apply
preserves the destination's endpoint provenance, visibility/lifecycle status,
and endpoint surface, then rederives required capabilities from the final
retained-plus-webhook contract state.

Use service-level `public` as the pre-publication gate. Keep the owned service
`public: false` through private workspace validation; do not require its
version to be private, because versions default public and version-level
`public: true` cannot expose a private service. After validation passes, set
the service `public: true` and independently confirm the intended version is
not staged private. Never substitute version visibility for the service gate.

Supported spec inputs are OpenAPI 3.0/3.1, Swagger 2.0, Google Discovery REST
Descriptions, AsyncAPI, Postman Collection, GraphQL SDL, and
introspectable GraphQL endpoints. Swagger 2 is converted through the shared
OpenAPI adapter. Google Discovery is mapped natively into the same canonical
endpoint contract: nested resources, JSON request/response schemas, Google
OAuth scopes, API-key shape, and pageToken/nextPageToken pagination are
preserved. Adapter v2 also publishes `access_type=offline`, `prompt=consent`,
and `refresh_token_required=true` as non-secret OAuth policy. A consumer
of a public Gmail or Drive service receives that durable-consent behavior
automatically; keep it out of workspace/service config and application code, which declare only
scopes and routing selectors. A receipt pinned to `google-discovery/v1` must be
discarded and planned again because apply cannot acquire v2 semantics after
review. Re-import an existing v1-backed service with the same slug and provider
version to publish a corrected internal revision, then reconnect existing
delegated users once against that revision. Reserved resource-name path
expansion preserves embedded `/` characters while escaping unsafe segment
characters. Media upload/download and resumable or multipart-related workflows
remain explicit plan diagnostics until their distinct wire protocols are
reviewed; do not treat those warnings as ordinary JSON upload support. Do not
pre-convert either format in the CLI or infer provider-specific fixes. Registry
reports the authoritative `source_format`, which apply re-detects and must match
before mutation. For static specs (local or remote URL), declare `from: { ... }`
in `fused/services/<slug>.ts` and run `service plan` / `service apply`. When
starting from HTML API documentation pages, use `service import discover`, which
crawls documentation pages and produces a reviewable receipt for
`service import apply`.

For OpenAPI imports, path-level parameters are inherited by each operation and
an operation-level declaration of the same `(name, in)` pair wins.
HTTP `HEAD` operations are imported as first-class endpoints with their
parameters, security requirements, and stable operation identity preserved.
The same applies to `CONNECT`, `OPTIONS`, and `TRACE`. Effective server
selection follows operation, path, then root precedence, while path, query,
header, cookie, and whole-query parameters retain schema/content and
location/style-aware serialization metadata.
Request content retains every declared media representation in source order,
including exact vendor `+json`, form, multipart, text, XML, and binary media
types. When the source declares several executable representations without a
default, Registry selects one deterministically (`application/json`, vendor
`+json`, form, multipart, then schema-backed raw), emits
`multiple_request_media_types`, and persists that exact choice as
`default_media_type`. A reviewed import overlay can override the choice. Use
`--strict` when this inference must block publication instead. The alternatives
and complete Encoding Objects remain in the runtime contract.
Binary raw payloads and binary multipart parts cross the Fused boundary as
strict base64 strings and are decoded immediately before the provider request.
Raw bodies use the declared `body` payload argument; ambiguous extra body
arguments are rejected. There is no fallback that guesses JSON when request
content is absent or declares an unknown serialization.

One provider operation with a wire shape the runtime cannot reproduce is
omitted rather than weakening the whole imported service or publishing a
bodyless operation. Its `unsupported_oas_feature` diagnostic names the exact
operation and remains visible in plan `--json` diagnostics. Executable and unknown `x-fused-*` extensions always remain exact and
strict. Very large sets of inert provider `x-*` metadata may be represented in
the plan by a deterministic count/hash summary so passive documentation does
not block otherwise executable operations.

Each imported schema carries canonical raw JSON, dialect, SHA-256 content hash,
one Registry-derived runtime projection, and bounded projection diagnostics.
Unions, composition, null, constraints, and all four `additionalProperties`
states stay exact in raw even when the compatibility projection is narrower.
`fused-cli grant sync`, `fused-cli app sync`, and runtime clients consume the projection and never reinterpret raw schema.
Responses retain exact/default/range status keys, descriptions, headers, every
media representation, examples, and links.

Imported authentication and routing metadata also remains provider-owned.
Operation security requirements are an ordered OR-of-AND structure: each
`security_requirements` entry is an alternative, while every named scheme
inside that entry must be satisfied together. An empty alternative explicitly
allows anonymous access. `service operation list --registry` renders that order instead of
collapsing it to one guessed auth method. `service show --registry` exposes imported
server variables and a Basic scheme's `basic_password_mode` (`required`,
`optional`, or `empty`); these describe the provider contract and never carry
credentials. A missing server-variable default stays missing in CLI transport
rather than being filled locally.

OAuth2 schemes retain every named flow, refresh URL, and scope description;
legacy singular flow fields exist only when the source declared exactly one.
OAuth1 and HTTP challenge behavior is an explicit generic runtime strategy,
never a provider-name fallback. Ordered security alternatives may bind one
scheme to an exact declared server (for example an mTLS endpoint), while an
empty alternative remains anonymous. Workspace profiles choose `oauth2_flow`;
CLI never accepts tokens, signing keys, or challenge responses in that selector.

OpenAPI callbacks and 3.1 top-level webhooks retain their complete inbound
operation contracts, including callback parent/runtime expression. Links and
namespaced `x-*` values retain source provenance for review, but remain inert;
unknown `x-fused-*` execution keys are diagnosed and strict imports reject them.
Normalized tags, summaries, external docs, contact, license, and examples are
documentation metadata only and cannot select CLI or runtime execution behavior.

Phase 7 imports may carry structured inbound signature policies, post-auth
resource discovery, media-upload workflows, and reject-on-collision catalog
composition. Review these as non-secret execution contracts: signing
material appears only as a bucket `secret_ref`. CLI transports the normalized
shape but never resolves the reference, trusts inbound routing headers as the
callback URL, advances upload/discovery state, or composes specs; those actions
belong to the version-compatible Engine.

OpenAPI 3.2 preserves exact `QUERY` and custom method tokens, named servers,
`in: querystring` content, device-authorization metadata, response summaries,
tag hierarchy, and sequential or positional media encodings. Tag hierarchy is
documentation-only; CLI transports the other canonical fields but never
serializes a whole query string, frames a provider stream, or
interprets multipart positions. Registry resolves reusable media types; gated
`$self`, XML execution, external URI security names, and discriminator fallback
features must remain diagnostics rather than local approximations.
Device Authorization is not an executable flow: public admission must reject
it even when the source metadata was retained for a precise diagnostic.

Registry returns concise structured diagnostics when source information
cannot be represented exactly. Correct the source or explicit service config
metadata rather than silencing a diagnostic by guessing provider behavior.

Postman and other sources may omit a provider version. Supply the provider's
actual version explicitly in `fused/services/<slug>.ts` (`version: "<version>"`)
or via `--version <version>` on `service import discover`. If it is omitted,
Registry returns the structured `import_version_required` validation error;
human output includes the remediation and `--json` preserves its
code/category/retryable fields. The CLI must not prompt, invent a default,
write a receipt, apply, or retry implicitly.

Use `service import discover` when starting from an API documentation site with
no machine-readable specification file. Registry crawls a bounded same-site
documentation frontier, shows exact operation and optional `x-fused-*`
decisions, then stops at the ordinary import-plan boundary. In an interactive
terminal, operation selection happens in the CLI, then the command opens the
Engine's browser review and waits for the user to finish it:

```shell
# Default: select operations, then review in the browser.
fused-cli service import discover --url https://docs.example.com/api \
  --name "Docs API" --slug docs-api --version 1.0

# Remote shell: print the review URL and wait without opening it.
fused-cli service import discover --url https://docs.example.com/api --no-browser \
  --name "Docs API" --slug docs-api --version 1.0

# Automation: make every decision with flags and do not use browser review.
fused-cli --no-input service import discover --url https://docs.example.com/api \
  --name "Docs API" --slug docs-api --version 1.0 \
  --select GET:/users --reject-enrichment

fused-cli service import apply
```

There is no implicit all-selection or service creation. Automation must pass
global `--no-input` (or set `CI=true`), choose `--all` or exact `--select`
flags, and accept offered proposal IDs with repeated `--accept-proposal` or
reject all optional enrichment with `--reject-enrichment`. This path sends
typed actions without opening or waiting for browser review. `--no-browser` is
different: it remains an interactive review, prints the URL instead of opening
it, and waits for the browser decision.

At `plan_ready`, `service import discover` atomically writes
`.fused/.state/import.plan.json`. That single default file is the most recent
discovery plan, so the next command that writes that path replaces it. Use
`--receipt-out <path>` to retain another plan; that path is also atomically
replaced when it already exists. Apply the chosen file with `fused-cli service
import apply --receipt <path>`. With no `--receipt`, the separate `fused-cli
service import apply` command consumes the default receipt. Discovery itself
does not mutate Registry.

Resume interactively with `fused-cli service import discover --session <session-id>`.
The session ID cannot be combined with service identity, source, worker, or
crawl flags. A `--no-input` resume still needs flags for each pending decision.

## End-to-end: wiring up an OAuth service from zero

Enable the service first:

```ts
// fused/services/jira.ts
import { service } from "@fused/services";

export default service("jira", {
  version: "2026-07-01",
});
```

```shell
fused-cli service plan jira
fused-cli service apply jira
```

Then run `fused-cli bucket list`. Treat its results as visible through
`bucket.read`, not proven usable, and choose visible `default` or another
visible candidate. Run connect with that exact candidate; on `bucket.use`
denial, stop and report it instead of creating a fallback. Create only for an
explicit user request or stated enterprise, tenant, or environment isolation
requirement with workspace `bucket.manage`; creation does not grant
`bucket.use`, and self-granting is forbidden. Store the OAuth application pair
under the selected bucket, which will hold resulting connected-user tokens as
distinct records. The pair is an immediate secret mutation, not a
`fused/services/*.ts` field. This ordinary example uses `default`:

```shell
fused-cli bucket list
fused-cli connect jira "client_id=$CLIENT_ID, client_secret=$CLIENT_SECRET" --bucket default --type oauth --auth-name oauth2 --no-input
```

(Omit the assignment argument and `--no-input` for interactive setup.) Always provide
the complete pair atomically. Do not provide a redirect URI; Engine derives it
from its validated canonical public URL.

The `profile` block is omitted above because Registry has exactly one public
match for this version/auth_type -- see `fused-config` for when you'd need to
add one explicitly.

Start one user's OAuth session (see `fused-bucket`):

```shell
fused-cli service connect jira --bucket default \
  --user-ref user_123 \
  --scope read:jira-work --scope write:jira-work --scope offline_access
```

For a standalone target that reuses another enabled service's application
registration, pass the independent selector
`--auth-ref '${bucket.auth.<source-service>.<source-auth-name>}'`, or
`--auth-ref '${fused.bucket.auth.<service>.<authName>}'` to use a Fused Managed
App as a **Managed service** alternative to the user's own OAuth app. Check
`workspace managed-auth status`; Engine enrolls automatically when Registry
announces a broker, while explicit enable repairs enrollment or reverses opt-out.
Availability is per service/auth scheme and callback deployment, not implied by
Registry visibility. Offer this choice before asking for a client secret; see
`fused-bucket` for the complete flow. Connected-user grants stay owned by the
bucket, and runtime calls resolve them through the caller's Execution Grant and
selectors.

If that user has more than one Jira site, confirm/set which one is default
(see `fused-bucket`):

```shell
fused-cli workspace connection resources list <connection-id> --json
fused-cli workspace connection resources set-default <connection-id> <resource-id>
```

Scaffold, plan, and apply an Execution Grant against that bucket, sync typed definitions
with zero static tokens, and mint a short-lived local dev token (`fused-tok-...`, or use
`auth: oidc({ grant: "jira-worker" })` in `@fused/runtime`):

```shell
fused-cli grant init jira-worker --bucket default \
  --allow jira:getIssue,jira:createIssue --json
fused-cli grant plan jira-worker --json
fused-cli grant apply jira-worker --json
fused-cli grant sync jira-worker --language typescript
fused-cli grant mint jira-worker
fused-cli app runtime-client --out ./vendor
```

Call operations through `@fused/runtime` or `POST /v1/execute` using only the
minted Execution Grant token and Fused selectors, never raw provider tokens or site URLs.

## Which skill to read next

| Skill | Covers |
|---|---|
| `fused-workspace` | Workspace services, visibility, advisory deprecation, and owner-only Registry deletion or deletion dates |
| `fused-unified-app` | Building and deploying Fused Apps (`kind: unified_app`) with `useFunction` and `fused.call` |
| `fused-grant` | Execution Grants (`fused/grants/*.ts`, `fused-cli grant`), OIDC workload identity minting, owning-team service/app approvals, and break-glass static tokens |
| `fused-bucket` | Credential containers: secrets, static values, registering a service's OAuth/OIDC app, starting an OAuth connect session, managing a connected user's resources |
| `fused-config` | Cross-cutting config owned by no single concept above: execution policy (rate limits/retries/pagination/outbound webhook verification, local-workspace-effect vs. Registry-publish), connection profiles (auth + dynamic request routing), and the OpenAPI/Postman `x-fused-connect` equivalent |
| `fused-notifications` | Reading, not authoring: what a `plan`/`apply` notification block means, `registry_*` vs. `workspace_*` types, severity, and how/where one gets marked read or dismissed (UI only, not `fused-cli`) |

Read only the skill(s) relevant to the task at hand -- don't load all six
for a single-domain question.
