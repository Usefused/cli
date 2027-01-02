# Fused CLI Command Reference

The full list of commands and flags for `fused-cli`. Start with the main
[README](../README.md), then use the focused guides for
[setup and operation](SETUP.md), [service imports](IMPORTING_SERVICES.md), and
[config as code](CONFIG_AS_CODE.md).

## Built-in clients

These fixed clients materialize locally without an Engine connection or login:

```sh
fused-cli app auth-client --language ts --out ./vendor
fused-cli app runtime-client --out ./vendor
npm install ./vendor/fused-runtime/fused-runtime-0.1.0.tgz
```

`runtime-client` distributes Engine's zero-dependency HTTP `@fused/runtime` package
for TypeScript/JavaScript runtimes (Node 24+, Bun, Deno, edge workers), including
compiled JS and declaration files. It prints the exact install command for its
bundled version. Runtime calls authenticate against Engine's single `POST /v1/execute`
route using short-lived revocable opaque tokens (`fused-tok-...` / `fused-sub-...`) minted from an Execution Grant (`fused-cli grant`,
OIDC workload exchange via `auth: oidc({ grant })`, or `fused-cli grant mint`) or an
opt-in break-glass static token (`fused-cli grant mint --static`). Pair it with
`fused-cli grant sync <name>` to generate typed local catalog definitions for your
Grant's authorized operations with zero static secrets. Engine owns the source and
the CLI embeds a compiled release snapshot with a checksum manifest.

## Global Flags
All commands support the following global flags:

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--key` | | Fused credential (overrides saved login, `FUSED_API_KEY`, and `FUSED_LICENSE_KEY`) | `""` |
| `--engine-url` | | Fused URL (overrides config & `FUSED_ENGINE_URL`) | `""` |
| `--file` | `-f` | Path to a Fused config file (disables `fused/` discovery) | `""` |
| `--no-input` | | Fail with remediation when input is required without prompting; also enabled by `CI=true` | `false` |
| `--timeout` | | Maximum duration for a Fused request; spec imports use `20m0s` unless explicitly set | `1m0s` |
| `--request-id` | | Attach an audit correlation ID to every Fused request | `""` |
| `--readme` | | Print the concise CLI onboarding README and exit | `false` |

All Fused requests have a finite timeout and are cancelled when the CLI
receives SIGINT or SIGTERM. `CI=true` and `FUSED_NO_UPDATE_CHECK=1` disable
release update checks. A command that would prompt fails with remediation when
`--no-input` or `CI=true` is active.

## Structured output for agents

Read-only inspection commands accept `--json` without changing their default
human-readable output. This includes service and workspace discovery,
Fused App inspection, Execution Grant / OIDC provider / approval / static-token
metadata, validation, bucket/secret/value/connect metadata, identity, access, team,
per-operation grant, user, config, and skill listings.

Commands backed by an API page return:

```json
{"items": [], "total": 0, "limit": 20, "offset": 0}
```

Exact-object and non-paged reads return the object or array directly. Sensitive
reads keep the same safe projection as human output: secret values, decrypted
connect credentials, and static token secrets are never returned by list
commands. Plan commands retain their existing `--json` plan-result contract;
`service import apply`, Fused App apply, Execution Grant and OIDC provider commands
(`grant init|validate|plan|apply|list|show|mint|approve|reject|revoke|delete|provider`),
per-operation team access commands, `service sync`, `app sync`, and `grant sync` also provide stable JSON.

When a command using `--json` fails, stdout remains reserved for successful
output and stderr receives one JSON object before the CLI exits non-zero:

```json
{
  "ok": false,
  "error": {
    "code": "bucket_credentials_missing",
    "message": "Provider credentials are not configured.",
    "category": "validation",
    "retryable": false,
    "remediation": "Run the supplied credential command before repeating this call.",
    "details": {
      "bucket_id": "11111111-1111-4111-8111-111111111111",
      "service_id": "22222222-2222-4222-8222-222222222222",
      "service_slug": "stripe",
      "bucket_name": "production",
      "command": "fused-cli connect 'stripe' --bucket 'production' --type 'api_key' --auth-name 'providerKey'"
    },
    "trace_id": "...",
    "http_status": 409,
    "command": "fused-cli grant plan billing"
  }
}
```

Fields unavailable for a particular failure are omitted. Fused errors retain
their safe structured fields through CLI wrapping; untrusted response bodies
are still excluded. Cobra usage failures use `invalid_arguments`; other local
CLI failures use `command_failed` with the original message and a help-oriented
remediation. OTEL records the stable error code and retryability without
recording remote messages or command input.

## `login`

Open the selected Fused's sign-in page and save a subject-scoped CLI
credential after browser approval. The page supports managed Fused Auth and an
existing Fused API key. The generated credential never passes through the
browser and is not printed.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--no-browser` | | Print the sign-in URL without opening a browser | `false` |

## `whoami`

Show the non-secret Fused identity used by the effective credential. The
command follows normal `--key` / saved config / environment resolution and
prints identity, account, workspace, credential source, authentication method,
and expiry when reported.

Pass `--json` for Fused URL, local credential source, and non-secret
identity response as structured fields.

## `logout`

Revoke a Fused-issued managed CLI login and remove its saved local
credential. Logout deliberately uses the saved Fused URL and saved credential,
not `--key` or environment overrides. A failed remote revocation preserves the
local login for retry; an already-inactive login is cleared locally. The saved
`engine-url` remains configured. Manually saved API keys are left unchanged
because they are not managed CLI logins.

## `config`
Manage your local CLI configuration (`set`, `get`, `list`, `reset`). Inherits global flags.

## `skill`

List, inspect, or install the Fused skills bundled with this CLI. Installed
skills teach supported coding agents the relevant discovery, configuration,
credential, and plan/apply workflows.

### `skill list`

List every bundled skill. Pass `--json` for structured name and summary fields.

### `skill print [skill-file]`

Print `SKILL.md` or one referenced skill file. `--skill` defaults to
`fused-cli`; pass `--json` for structured skill, file, and content fields.

### `skill install --for <agent>`

Install all bundled skills into the selected agent's normal skill/rules
directory. Supported agents are `codex`, `claude`, `antigravity`, `cursor`, and
`windsurf`.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--for` | | Target agent or app (required) | `""` |
| `--skill` | | Install one named skill (omit to install all skills) | `""` |
| `--scope` | | `user` or `project`; Cursor and Windsurf support project only | target default |
| `--path` | | Exact destination; requires `--skill` | `""` |

The command writes files only; it does not inject a skill into an already
running agent context. Binary release archives include `skills/<version>/`, and
the official installers preserve it beside the executable. `skill install`
reads that immutable local snapshot first to avoid network drift, and uses
GitHub or embedded skill files when no side-by-side snapshot is present.

## `service init <service-name>`

Scaffold a declarative TypeScript service module at `fused/services/<service-name>.ts` with a single `export default service("<service-name>", { ... })` declaration, and install `@fused/services` types at `fused/generated/services.d.ts` plus `fused/tsconfig.json` when absent. Existing files are never overwritten.

```bash
fused-cli service init acme-billing \
  --openapi fused/specs/acme-billing.yaml \
  --a2a fused/specs/acme-billing-agent.json \
  --auth oauth2 \
  --owner-team team-billing

fused-cli service init stripe \
  --engine stripe@2026-08-01 \
  --owner-team team-payments
```

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--openapi` | | OpenAPI 3.x spec path or URL | `""` |
| `--swagger2` | | Swagger 2.0 spec path or URL | `""` |
| `--graphql` | | GraphQL SDL path or URL | `""` |
| `--postman` | | Postman collection path or URL | `""` |
| `--google-discovery` | | Google Discovery document path or URL | `""` |
| `--engine` | | Extend an existing Engine/Registry service (for example `stripe` or `stripe@2026-08-01`); mutually exclusive with contract flags and `--auth` | `""` |
| `--a2a` | | A2A Agent Card path or URL (standalone or attached to an endpoint contract) | `""` |
| `--mcp` | | MCP server URL (standalone or attached to an endpoint contract) | `""` |
| `--auth` | | Starter auth scheme: `none`, `bearer`, `apiKey`, `oauth2`, or `oidc` | `"none"` |
| `--owner-team` | | Owning workspace team slug emitted as `ownerTeam` in `export default service(...)` | `""` |
| `--version` | | Optional explicit version pin emitted as `version` in `export default service(...)` | `""` |

Pass at most one endpoint contract flag (`--openapi`, `--swagger2`, `--graphql`, `--postman`, `--google-discovery`), optionally paired with `--a2a` and/or `--mcp` to attach onto that same service version, or use `--engine` to extend an existing Engine/Registry service.

## `service validate [service-name-or-path]`

Validate declarative TypeScript service configuration files (`fused/services/*.ts`) offline without contacting Engine. Pass a short service name (for example `acme-billing`) or file path to validate one file, or omit the argument to validate all discovered service configs. Supports `--json`.

## `service plan [service-name-or-path]`

Plan declarative TypeScript service configurations under `fused/services/*.ts`, including spec-backed Registry contract imports and workspace service policy. Pass a short service name (for example `acme-billing`) or file path, or omit the argument to plan all discovered service configs. Writes a hash-bound receipt under `.fused/.state/`.

| Flag | Description |
|---|---|
| `--json` | Print a structured plan, summary, notifications, and required permissions |
| `--receipt-out <path>` | Write the plan receipt to a specific path |

## `service apply [service-name-or-path]`

Apply the reviewed plan for one targeted or all discovered TypeScript service configurations under `fused/services/*.ts`, committing spec-backed Registry imports and workspace service policy.

| Flag | Description |
|---|---|
| `--plan-id <id>` | Apply a specific remote plan ID for a single service config |
| `--receipt <path>` | Read a specific plan receipt for a single service config |

## `service sync [service-slug...]`

Pull active workspace services from Engine into declarative TypeScript modules under `fused/services/<slug>.ts` without modifying Engine state or deleting local files.

Omit positional arguments (`fused-cli service sync`) to pull all active workspace services. Pass one or more service slugs or `<slug>@<version>` selectors to pull only those active services (pinning `@<version>` preserves unrelated local sibling versions). When `fused/services/<slug>.ts` already exists, locally authored fields (spec `from`, `auth`, `security`, `headers`, `cache`, `after`, and `deprecations`) are preserved while Engine-owned fields (`serviceId`, `version`/`versions`, `ownerTeam`, `public`, `executionPolicy`, and `connectionProfiles`) are refreshed cleanly. Installs `fused/generated/services.d.ts` and `fused/tsconfig.json` when absent.

```bash
fused-cli service sync
fused-cli service sync stripe github
fused-cli service sync stripe@2026-09-30.endive
fused-cli service sync --check --json
```

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--dir` | | Project root directory containing `fused/services/` | `"."` |
| `--check` | | Report which `fused/services/*.ts` files would be added, updated, or unchanged without writing | `false` |
| `--json` | | Print the sync report as JSON | `false` |

Spec-backed contracts declared in `fused/services/*.ts` are imported automatically by `fused-cli service plan` and `fused-cli service apply`. `fused-cli grant sync` and `fused-cli app sync` handle Runtime SDK static catalog type generation.

## `service list`

List enabled workspace services. Use `--search <query>` to filter. Add `--registry` with a non-empty search to read the Registry catalog directly. Registry results retain reusable provider-qualified slugs and require `catalogue.read`; they do not perform a workspace membership lookup. Both scopes support `--json`.

`service add <query-or-slug>` checks enabled workspace services first and resolves from Registry discovery when absent, so a separate search is optional.

## `service version list --registry <service-slug>`
List Registry versions visible to the current account for a service slug. Supports provider-qualified slugs such as `@provider/slug`.
The command requests only version identity, status, and execution-contract
metadata; it does not download documentation or execution policies.
Pass `--json` to return those bounded summary objects directly.

## `service edit <service-slug> --registry`

Edit the display name or description of a service owned by your account. Requires
Engine `service.manage` permission; Registry also enforces service ownership.
Workspace admin access alone does not let you edit another provider's service.

```shell
fused-cli service edit my-service --name "Customer API" --description "Customer lookup and updates."
fused-cli service edit my-service --description ""
```

Omitted fields stay unchanged. An empty description clears it. The slug, service
ID, and version contracts stay unchanged. Requires a Registry and Engine version
that supports `PATCH /integrations/{id}/details`.

## `service show --registry <service-slug>`
Show the description, base URL, servers, and supported authentication methods
for a service. Pass `--json` for stable machine-readable metadata, including
the reusable provider-qualified slug and complete non-secret auth contract.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--json` | | Print service metadata as JSON | `false` |

## `service operation list --registry <service-slug>`
List or search Registry operations for a service. Passing `--search` uses the server-side endpoint search path and supports pagination.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--search` | | Search query for service operations | `""` |
| `--version` | | Service version for operations | `""` |
| `--limit` | | Maximum rows to read; requires `--search` | `20` |
| `--offset` | | Rows to skip before reading; requires `--search` | `0` |
| `--json` | | Print operation summaries, descriptions, documentation, and security requirements as JSON | `false` |

## `service operation show --registry <service-slug> <operation-name>`

Show one operation grounded in an exact service version. Parameters,
description, documentation, protocol, and ordered security requirements are
returned by default. Request and response contracts are opt-in so large schemas
do not unnecessarily fill an agent's context.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--version` | | Exact service version (required) | `""` |
| `--json` | | Print operation detail as JSON | `false` |
| `--include-request` | | Include the request content contract | `false` |
| `--include-responses` | | Include response contracts | `false` |

## `service webhook list --registry <service-slug>`
List Registry webhook definitions for a service.
Pass `--json` to return webhook definitions directly.

## `connect <service-name>`

Configure authentication for a service in a bucket. `--bucket` accepts a name or
UUID and defaults to `default`. The picker lists every matching method with
`Configured`, `Not configured`, `Expired`, or `Incomplete` status. Configured
methods have a checkmark and an edit label; select one to replace its values.
Status comes from metadata, and existing secret values are never displayed or
prefilled. Cancelling leaves credentials unchanged.

In a terminal, choose an authentication method and enter its fields. Secret
fields are masked. The picker also appears for a sole method or when assignments
are supplied; values never infer or filter the authentication type.
Use `--type` to select an authentication family and
`--auth-name` to select an exact scheme when needed. OAuth/OIDC input is the
application client ID and secret; starting end-user OAuth consent remains
`service connect`.

```shell
fused-cli connect stripe
fused-cli connect stripe --bucket production
fused-cli connect stripe "<auth-name>=$STRIPE_KEY" --type api_key --no-input --json
fused-cli connect gmail "client_id=$CLIENT_ID, client_secret=$CLIENT_SECRET" --type oauth --no-input
```

Supply credentials in one quoted `"name=value, name=value"` argument. Single-value schemes use
the exact auth scheme name; paired families use `client_id`/`client_secret`,
`username`/`password`, or `cert`/`key`. Quote shell variables as `"name=$VARIABLE"`;
the shell resolves them before invocation. Commas separate fields; spaces before
field names are optional. Values retain embedded `=` and `;`. Use interactive
setup for values containing literal commas. `--no-input`,
CI, and JSON output require explicit input when setup is needed and never open
prompts. With multiple matching methods, these modes require `--type` and/or
`--auth-name` to select exactly one method. Explicit assignments set or replace
the selected method. With no assignments, an already configured method returns
its status; missing credentials require input. `--expires-at` accepts an optional RFC3339 expiry. JSON contains only
bucket ID, auth family, scheme name, and `configured` or `saved` status.

## `bucket init <bucket-name>`
Create a new workspace bucket on Engine for storing credentials, secrets, non-secret values, and connections.

## `bucket delete <bucket-name>`
Delete a workspace bucket.

## `bucket list`
List workspace buckets from Fused GraphQL page used by the UI.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--limit` | | Maximum rows to read | `20` |
| `--offset` | | Rows to skip before reading | `0` |
| `--json` | | Print the page as JSON | `false` |

## `bucket show <bucket-name-or-id>`
Show bucket counts and metadata by default, or pass one view flag to inspect bucket contents:

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--services` | | List services represented in the bucket (secret, value, OAuth app, and connected-user counts) | `false` |
| `--connections` | | List connected users in the bucket | `false` |
| `--secrets` | | List secret and credential metadata without reading secret values | `false` |
| `--values` | | List non-secret values stored in the bucket | `false` |
| `--service` | | Service filter for `--connections` as `<service>[@<version>]`; comma-separated or repeatable | `[]` |
| `--user` | | End-user reference filter for `--connections` | `""` |
| `--limit` | | Maximum rows to read (for paginated view flags) | `20` |
| `--offset` | | Rows to skip before reading (for paginated view flags) | `0` |
| `--json` | | Print output as JSON | `false` |

Pass at most one of `--services`, `--connections`, `--secrets`, or `--values`. `--service` and `--user` require `--connections`. To inspect Execution Grants bound to a bucket, use `fused-cli grant list`.

## `bucket set`, `bucket get`, and `bucket remove`

Manage bucket-wide entries (`--type secret|env|cert`, defaulting to `secret`) and service-scoped values or credentials (`--service <service-slug-or-id>`). Use `--bucket <name-or-id>` to select a bucket (omission selects `default`).

- `bucket set <entry-name>[=<value>]...` accepts one or more assignments. The first equals sign separates the name from the value, preserving later equals signs and colons in URLs or tokens. Omitting the value opens a terminal prompt (secret prompts are masked; certificate prompts support multiline PEM). Pass `--service <slug-or-id> --location <env|body|query|header|path>` to set service-scoped non-secret values. Use `fused-cli connect <service-slug>` to set provider authentication credentials.
- `bucket get <entry-name>` retrieves one `secret`, `env`, or `cert` entry and prints its exact value without an added newline (or `{"name", "value"}` with `--json`).
- `bucket remove <entry-name>` deletes a bucket-wide `secret`, `env`, or `cert` entry, or with `--service <slug-or-id>` deletes a provider authentication credential (`--type secret`, default) or service-scoped non-secret value (`--type value`).

```shell
fused-cli bucket set webhook_signing
fused-cli bucket set "webhook_signing=$WEBHOOK_SECRET" --no-input --exportable
fused-cli bucket get webhook_signing
fused-cli bucket remove webhook_signing
fused-cli bucket set REGION=eu API_URL=https://api.example.com --type env
fused-cli bucket get REGION --type env --bucket production
fused-cli bucket remove REGION --type env
fused-cli bucket set "root=$ROOT_CERT" --type cert
fused-cli bucket get root --type cert
fused-cli bucket remove root --type cert
fused-cli bucket set X-Region=eu --bucket production --service github --location header
fused-cli bucket remove X-Region --bucket production --service github --type value
fused-cli bucket remove api_key --bucket production --service github
```

Values may be literal or supplied by shell environment expansion (`"name=$VARIABLE"`). `--no-input`, CI, and JSON writes require explicit assignments. Environment entries may contain an explicitly empty value (`NAME=`). Certificates are public X.509 PEM certificates or chains; private keys are not accepted. Secret `set` additionally supports `--expires-at` and `--exportable`. Secret `get` uses the audited reveal endpoint and requires both export opt-in and `credentials.reveal`; it never changes that policy. Mutations return metadata only.

## `bucket secret reveal` and `bucket secret exportable`

Manage opt-in retrieval policy and reveal exportable API keys or generic secrets by metadata UUID (from `fused-cli bucket show <bucket> --secrets --json`):

```shell
fused-cli bucket secret exportable <bucket-name-or-id> <secret-id> --enabled=true
fused-cli bucket secret reveal <bucket-name-or-id> <secret-id> [--json]
```

## Teams and access

Teams and people belong to the selected workspace. Use `workspace team` and
`workspace user`; these are the only supported identity-management paths.

Commands accept team slugs and user email addresses. Bucket names and workspace
service slugs are accepted at their respective resource boundaries. App access
mutations require the stable `APP_ID` displayed by `app list`. List
operations are paginated by Fused; use `--limit` and `--offset` to page through
results efficiently.

Provider connection and discovered-resource IDs remain opaque IDs because
providers do not guarantee a stable, workspace-unique human name for them.

### `workspace team list`
List active teams. Use `--search <text>` to search names and slugs and
`--include-archived` to include archived teams.

### `workspace team show <team-slug-or-id>`
Show a team and its workspace, service, bucket, and Fused App bindings.

### `workspace team eligible-owners`
List active teams the current caller can select as the owner of a service,
Fused App, or Execution Grant. Supports `--search`, `--limit`, and
`--offset`.

### `workspace team create <team-name>`
Create a team. Optional flags are `--slug` and `--description`.

### `workspace team update <team-slug-or-id>`
Update a team with one or more of `--name`, `--slug`, or `--description`.
Pass an empty `--description` value to clear it.

### `workspace team archive <team-slug-or-id>`
Archive a team after its bindings and owned apps have been removed or
transferred.

### `workspace team member list <team-slug-or-id>`
List team members. Supports `--limit` and `--offset`.

### `workspace team member add <team-slug-or-id> <email>`
Add a person to a team, creating their person record when needed. Use
`--role member` (default) or `--role manager`.

### `workspace team member remove <team-slug-or-id> <user-email-or-id>`
Remove a person from a team.

### `workspace team access workspace set <team-slug-or-id> <role>`
Set the team's workspace role. The canonical roles are `owner`, `admin`,
`builder`, and `viewer`.

### `workspace team access workspace clear <team-slug-or-id>`
Clear the team's workspace role.

### `workspace team access service grant|revoke <team-slug-or-id> <service-slug-or-id> <level>`
Grant or revoke `use` or `manage` access to a service.

### `workspace team access bucket grant|revoke <team-slug-or-id> <bucket-name-or-id> <level>`
Grant or revoke `use` or `manage` access to a bucket.

### `workspace team access app grant|revoke <team-slug-or-id> <app-id> <level>`
Grant or revoke `read`, `use`, or `manage` for a Fused App. The ID is
shown as `APP_ID`, and the grant applies to every version.

### `workspace team access operation grant|revoke|list|impact`
Manage narrow Stage 1 per-operation team grants without granting service-wide `use` access. All subcommands support `--json`.

```bash
fused-cli workspace team access operation grant <team-slug-or-id> <service-slug-or-id> <stable-operation-key> [--service-version-id <uuid>]
fused-cli workspace team access operation list [--team <team>] [--subject <subject-id>] [--service <service>] [--operation-key <key>] [--include-revoked]
fused-cli workspace team access operation impact <grant-id>
fused-cli workspace team access operation revoke <grant-id>
```

Run `impact <grant-id>` before `revoke <grant-id>` to preview which Execution Grants and deployed Fused App versions depend on the operation grant. Revoking blocks future plan/apply runs; revoke affected Execution Grants or static tokens, or deactivate affected Fused App versions, for immediate traffic cutoff.

### `workspace team build-access <team-slug-or-id>`
List services or buckets available to both the current caller and the team.
Use `--resource service|bucket`, with optional `--search`, `--limit`, and
`--offset`.

## People and personal credentials

### `workspace user list`
List active people. Use `--search <text>` to search names and email addresses,
`--include-suspended` to include suspended people, and `--limit`/`--offset` for
pagination.

### `workspace user show <email-or-id>`
Show a person, their team memberships, and non-secret credential metadata.

### `workspace user create <email>`
Add a person without sending an email. `--name <display-name>` is required.

### `workspace user update <email-or-id>`
Update a person with `--email`, `--name`, or both.

### `workspace user suspend <email-or-id>` / `workspace user reactivate <email-or-id>`
Suspend a person and stop their credentials, or reactivate a suspended person.

### `workspace user credential issue <email-or-id>`
Issue a personal credential. `--name` defaults to `personal`. The raw key is
printed once and is never written to config, logs, or OTEL.

### `workspace user credential revoke <email-or-id> <credential-name-or-id>`
Revoke a personal credential.

## `app init <app-name>`

Create a Fused App at `fused/apps/<app-name>.ts` (or the `.ts` path given to `-f`). Creation refuses to overwrite an existing file and enforces Fused's strict lowercase app slug (`^[a-z](?:[a-z0-9-]{0,62}[a-z0-9])?$`), strict SemVer version, and optional lowercase `--owner-team` slug locally.

```bash
fused-cli app init billing-ops
fused-cli app init customer-brief --version 1.0.0 --owner-team team-crm --description "Summarize customer account and invoices"
fused-cli app init customer-brief -f fused/apps/custom.ts --json
```

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--version` | | Initial SemVer version for the Fused App | `"1.0.0"` |
| `--owner-team` | | Optional owning workspace team slug emitted as `ownerTeam` in `export default app(...)` | `""` |
| `--description` | | Optional summary of what the Fused App does | `""` |
| `--json` | | Print the scaffold result as JSON | `false` |

See [Fused Apps](UNIFIED_APPS.md) for authoring `useFunction` and `fused.call(...)`, planning/applying the app, and authorizing callers via Execution Grants (`fused-cli grant init` + `fused-cli grant plan` + `fused-cli grant apply`).

## `app plan [app-name-or-path]`

Plan one or more Fused Apps (`kind: unified_app`). Pass a short app name (for example `customer-brief`), a file path, or `-f <path>` to target one app, or omit the target to discover all apps under `fused/apps/*.ts`. Local validation runs before any Engine request. Declare optional team ownership directly in source (`export default app("<slug>", { version: "<semver>", ownerTeam: "<team-slug>" }, ...)`).

| Flag | Description |
|---|---|
| `--json` | Print a structured plan and permissions |
| `--receipt-out <path>` | Write a plan receipt |

`app plan` validates and compiles Fused App source on Engine and writes a hash-bound receipt under `.fused/.state/`.

## `app apply [app-name-or-path]`

Apply the saved plan for one targeted or all discovered Fused App configurations. `--json` returns structured deployment receipts containing immutable `app_family_id`, `app_id`, and `execution_url` (`<engine-url>/v1/execute`). Receipt and Engine identity checks run before mutation.

| Flag | Description |
|---|---|
| `--plan-id <id>` | Apply a particular plan |
| `--receipt <path>` | Read a saved plan receipt |
| `--json` | Print structured deployment output |

## `app validate [app-name-or-path]`

Validate one targeted or all discovered Fused App (`kind: unified_app`) configuration files offline without contacting Engine. Supports `--json`.

## `find [target-slug]`

Interactively search operations across all enabled workspace services (primary `<service>:<operation>`, MCP `<service>/mcp:<operation>`, and A2A `<service>/a2a:<action>`) and deployed Fused Apps (`<app>:<function>`). Scope to one service or Fused App when `<target-slug>` is supplied, pass `--app <name>` (and optional `--fn <name>`) to insert typed `fused.call(...)` invocations into a Fused App, pass `--grant <name>` to resolve bucket-synced MCP catalogs and add selected operations directly to a Grant's `allow: [...]` list, or pass `--registry` with `<target-slug>` to browse an unactivated Registry service. Type `<target>:`, `<target>/mcp:`, `<target>/a2a:`, or fuzzy text, press Enter to search, `Space` to multi-select when targeting `--app` or `--grant`, `c` to copy an `await fused.call(...)` snippet, and `s` (or `--sync`) to merge TypeScript types into `fused/generated/index.d.ts`.

| Flag | Description | Default |
|---|---|---|
| `--version` | Optional exact service or Fused App version (requires `<target-slug>`) | `""` |
| `--registry` | Search the Registry catalog for `<target-slug>` | `false` |
| `--query`, `-q` | Initial search text to prefill the finder prompt | `""` |
| `--limit` | Maximum results shown per search (1–100) | `10` |
| `--sync` | Merge selected operation TypeScript types into `fused/generated/index.d.ts` on Enter | `false` |
| `--app` | Insert selected operation call(s) with parameters into `fused/apps/<name>.ts` (or path) and sync types | `""` |
| `--fn` | Target `useFunction` name inside `--app` when the app defines multiple functions | `""` |
| `--grant` | Add selected operation(s) to `allow: [...]` in `fused/grants/<name>.ts` (or path) and sync types | `""` |

```sh
fused-cli find
fused-cli find --grant billing-worker
fused-cli find --app billing-ops --fn refundInvoice
fused-cli find billing-ops
fused-cli find stripe --registry
```

## `logs <execution-id>`

Inspect metadata, control-plane attribution (Grant, Bucket, Token, Parent Token, Connection), status, and Engine vs. Provider latency for a single runtime (`POST /v1/execute`) or MCP (`POST /mcp`) execution by UUID. Requires workspace `audit.read`. Pass `--full` to reveal captured request inputs and response outputs (requires both `audit.read` and explicit workspace `execution.payload.read`).

| Flag | Description | Default |
|---|---|---|
| `--full` | Reveal raw captured request input and response output payloads (requires `execution.payload.read`) | `false` |
| `--json` | Output raw JSON (`record` and optional `payload`) | `false` |

```sh
fused-cli logs 550e8400-e29b-41d4-a716-446655440000
fused-cli logs 550e8400-e29b-41d4-a716-446655440000 --full --json
```

## `app list`

List each visible Fused App family once. `--limit` defaults to 20 and `--offset` to 0. `--json` returns `items` and `total`, stable family identity, version count, and latest version metadata.

```sh
fused-cli app list
fused-cli app list --json
```

## `app versions list [app-name-or-id]`

List immutable versions of one Fused App, or all visible versions when the selector is omitted. Supports `--limit`, `--offset`, and `--json`. Human output distinguishes stable app identity (`APP_ID`) from immutable `VERSION_ID`.

## `app show <app-name@version-or-version-id>`

Inspect one exact Fused App version, including its exported `<app>:<function>` entries (with idempotency requirements and JSON schemas in `--json` mode). There is no implicit latest-version selection.

## `app deactivate <app-name@version-or-version-id>`

Permanently deactivate one exact Fused App version. Human-readable references must use `name@version`; a version UUID can identify the version directly. There is no implicit latest version.

## `grant`

Manage Execution Grants (`kind: grant`), OIDC workload identity providers, team-owned service and Fused App approval gates, ephemeral developer opaque token minting (`fused-tok-...`), and opt-in break-glass static tokens. All control-plane reads (`grant list`, `grant show`, `grant show --tokens`, `grant show --approvals`, `grant provider list/show`) query Engine GraphQL (`/engine/graphql`), while only `GET /v1/grants/{grant}/catalog` (used by `fused-cli grant sync`) is a REST `GET` route. All `grant` subcommands accept `--json`.

> **Substitute token minting is SDK-only:** Task-scoped narrowed tokens (`fused-tok-...`) and depth-1 substitute tokens (`fused-sub-...`) are minted programmatically in `@fused/runtime` via `fused.auth.mint(...)` (OIDC narrowing) or `fused.tokens.createSubstitute(...)` (depth-1 substitute from a delegable parent token). There is no CLI substitute command.

### Declarative Grant lifecycle (`grant init|validate|plan|apply`)

Execution Grants and their OIDC workload/actor trust rules (`trust.github`, `trust.k8s`, `trust.gcp`, `trust.oidc`) are managed exclusively as declarative TypeScript modules under `fused/grants/*.ts` (`import { grant } from "@fused/runtime"` or `import { grant, trust } from "@fused/runtime"`):

```sh
fused-cli grant init billing-worker --bucket default --allow acme-billing:getInvoice --owner-team team-billing
fused-cli grant validate [grant-name-or-path] [--json]
fused-cli grant plan [grant-name-or-path] [--receipt-out <path>] [--json]
fused-cli grant apply [grant-name-or-path] [--plan-id <id>] [--receipt <path>] [--json]
```

#### `grant init <grant-name>`

Create an Execution Grant at `fused/grants/<grant-name>.ts` (or the `.ts` path given to `-f`). Creation refuses to overwrite an existing file, validates the rendered TypeScript locally before writing, and includes a commented `trust.github(...)` / `trust.k8s(...)` OIDC workload trust example block.

| Flag | Description | Default |
|---|---|---|
| `--bucket` | Default credential bucket slug or UUID | `"default"` |
| `--allow` | Flat-catalog operations to allow (`<service>:<op>`, `<service>/mcp:<op>`, `<service>/a2a:<action>`, `<app>:<fn>`, or wildcards `<service>:*`, `<service>/mcp:*`, `<service>/a2a:*`; repeatable or comma-separated) | `[]` |
| `--owner-team` | Optional owning workspace team slug emitted as `ownerTeam` | `""` |
| `--allow-static-tokens` | Opt into break-glass static token issuance under this Grant | `false` |
| `--allow-developer-mint` | Allow eligible developers to mint short-lived local dev tokens (`fused-tok-...`) via `fused-cli grant mint` | `true` |
| `--can-delegate` | Allow depth-0 minted tokens to derive depth-1 narrowed substitute tokens | `false` |
| `--json` | Print the scaffold result as JSON | `false` |

### `grant list` / `grant show` / `grant delete`

```sh
fused-cli grant list [--json]
fused-cli grant show <grant-name-or-id> [--json]
fused-cli grant show <grant-name-or-id> --tokens [--json]
fused-cli grant show <grant-name-or-id> --approvals [--json]
fused-cli grant delete <grant-name-or-id> [--json]
```

| Flag (`grant show`) | Description | Default |
|---|---|---|
| `--tokens` | List non-secret metadata for active, expired, and revoked static tokens issued under the Grant (plus a shell-safely quoted `Reuse command:` for each root static token) | `false` |
| `--approvals` | Show per-service and per-app owning-team approval gates and pending staged change requests | `false` |
| `--json` | Print structured JSON output | `false` |

`--tokens` and `--approvals` are mutually exclusive.

### `grant mint <grant-name-or-id>`

Mint a short-lived revocable opaque runtime token (`fused-tok-...`) to stdout (zero files written; `--json` emits the RFC 8693 envelope consumed by `@fused/runtime` `cliDevAuth()`). Pass `--static --name <label>` to issue an opt-in break-glass static token (`fused-tok-...`) when the Grant sets `allowStaticTokens: true` (forbidden when `actorMode: "required"`).

```sh
fused-cli grant mint billing-worker
fused-cli grant mint billing-worker --json
fused-cli grant mint billing-worker --static --name ci-break-glass --expires-in 24h --json
```

| Flag | Description | Default |
|---|---|---|
| `--static` | Issue an opt-in break-glass static token bound to the Grant (requires `allowStaticTokens: true`) | `false` |
| `--name` | Audit label (required with `--static`, optional for short-lived dev tokens) | `""` |
| `--allow` | Narrowed subset of flat-catalog operations (`<service>:*` narrows monotonically to `<service>/mcp:*` or `<service>/a2a:*`) | `[]` |
| `--event` | Narrowed subset of webhook events | `[]` |
| `--transport` | Narrowed subset of transports: `runtime`, `mcp`, `webhooks` | `[]` |
| `--expires-in` | Narrowed lifetime in seconds or duration (for example `300` or `5m`) | `""` |
| `--rate-limit-rpm` | Narrowed per-minute execution rate ceiling (shared across `[token, parent, grant]` tiers via NATS JetStream KV `FUSED_TOKEN_QUOTAS`) | `0` |
| `--concurrency-limit` | Narrowed maximum concurrent executions ceiling (shared across `[token, parent, grant]` tiers via `FUSED_TOKEN_QUOTAS`) | `0` |
| `--can-delegate` | Allow issued static token to derive depth-1 substitute tokens (`--static` only) | `false` |

### `grant approve` / `grant reject`

Decide owning-team approval gates (for team-owned services and Fused Apps) or staged widening change requests:

```sh
fused-cli grant approve billing-worker [--service <slug-or-id>] [--app <slug-or-id>] [--team <team>] [--change-request <uuid>] [--reason <text>] [--json]
fused-cli grant reject billing-worker [--service <slug-or-id>] [--app <slug-or-id>] [--team <team>] [--change-request <uuid>] [--reason <text>] [--json]
```

### `grant revoke`

Revoke an Execution Grant, one break-glass static token (`--token`), or owning-team approval (`--approval`):

```sh
fused-cli grant revoke <grant-name-or-id> [--json]
fused-cli grant revoke --token <token-id> [--json]
fused-cli grant revoke <grant-name-or-id> --approval [--service <slug-or-id>] [--app <slug-or-id>] [--team <team>] [--reason <text>] [--json]
```

| Mode | Effect |
|---|---|
| `grant revoke <grant>` | Bumps `grant_rev` and immediately invalidates all minted `fused-tok`/`fused-sub` tokens, live `/mcp` or SSE sessions, and static tokens under the Grant |
| `grant revoke --token <token-id>` | Revokes one token and cascades revocation to any derived depth-1 `fused-sub-...` substitute tokens |
| `grant revoke <grant> --approval` | Withdraws owning-team approval and immediately kills live minted tokens, static tokens, and active `/mcp` or SSE sessions by bumping `grant_rev` |

### `grant provider add|list|show|delete|test`

Manage trusted external OIDC providers for zero-secret workload/actor token verification:

```sh
fused-cli grant provider add github-actions --preset github-actions --json
fused-cli grant provider add gcp --preset gcp --json
fused-cli grant provider add k8s-prod \
  --issuer https://oidc.acme.internal \
  --jwks-uri https://oidc.acme.internal/jwks \
  --usage workload \
  --network-policy pinned_ca_private \
  --ca-bundle-file ./cluster-ca.pem \
  --json
fused-cli grant provider list [--json]
fused-cli grant provider show <provider-name-or-id> [--json]
fused-cli grant provider test <provider-name-or-id> [--json]
fused-cli grant provider delete <provider-name-or-id> [--json]
```

`grant provider add` flags: `--preset` (`github-actions` or `gcp`), `--issuer` (required unless `--preset`), `--jwks-uri`, `--discovery-uri`, `--usage` (`workload`, `actor`, or `both`), `--audience`, `--alg` (asymmetric JWS algorithms such as `RS256`, `ES256`, `EdDSA`), `--network-policy` (`public_only`, `pinned_ca_private`, or `static_jwks`), `--ca-bundle-file` (required for `pinned_ca_private`), `--static-jwks-file` (required for `static_jwks`). `grant provider test` runs an SSRF-safe JWKS verification dry-run.

## `grant sync [grant-name-or-id]`

Fetch the authorized flat catalog—either directly from an Execution Grant with zero static secrets (passing a positional `<grant-name-or-id>`, authenticating via your CLI login/API key against `GET /v1/grants/{grant}/catalog`) or via a runtime Execution Token (`--token-env` / `--token-stdin`, against `GET /v1/catalog`)—and generate deterministic local static type bindings for `@fused/runtime`.

```sh
fused-cli grant sync billing-worker --language typescript --types-out ./fused/generated/index.d.ts
fused-cli grant sync billing-worker --language python --types-out ./fused/generated/fused_catalog.pyi
fused-cli grant sync billing-worker --language go --go-package fusedcatalog --types-out ./fused/generated/fused_catalog_gen.go
fused-cli grant sync billing-worker --check
```

| Flag | Description | Default |
|---|---|---|
| `--token-env` | Environment variable containing an Execution Token (when grant argument is omitted) | `"FUSED_EXECUTION_TOKEN"` |
| `--token-stdin` | Read an Execution Token from stdin (when grant argument is omitted) | `false` |
| `--language` | Target language: `typescript`, `python`, or `go` | `"typescript"` |
| `--go-package` | Go package name for generated source (valid only with `--language go`) | `"fusedcatalog"` |
| `--types-out` | Output path for generated catalog types (defaults per `--language`) | `"fused/generated/index.d.ts"` |
| `--check` | Verify generated declarations match the live catalog without writing changes | `false` |
| `--json` | Print sync status and counts as JSON | `false` |

Use `--check` in CI to fail if local generated declarations drift from the live catalog.

## `app sync [app-name-or-path]`

Scan one targeted Fused App (for example `billing-ops` or `fused/apps/billing-ops.ts`)—or all Fused Apps under `fused/apps/*.ts` when omitted—extract static `fused.call("<service>:<operation>")` calls, fetch only those operation schemas from enabled workspace services, and generate deterministic local static type bindings.

```sh
fused-cli app sync customer-brief
fused-cli app sync --operation acme-billing:getInvoice --check
```

| Flag | Description | Default |
|---|---|---|
| `--operation` | Additional exact `<service>:<operation>`, `<service>/mcp:<operation>`, or `<service>/a2a:<action>` ID to include from enabled workspace services (repeatable) | `[]` |
| `--language` | Target language: `typescript`, `python`, or `go` | `"typescript"` |
| `--go-package` | Go package name for generated source (valid only with `--language go`) | `"fusedcatalog"` |
| `--types-out` | Output path for generated catalog types (defaults per `--language`) | `"fused/generated/index.d.ts"` |
| `--check` | Verify generated declarations match the live catalog without writing changes | `false` |
| `--json` | Print sync status and counts as JSON | `false` |

## `workspace access list`
List buckets and Fused App permission scopes shared for bounded workspace-wide use.
Fused filters and paginates this collection; the CLI does not load the full
workspace and filter it locally.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--resource` | | Filter by `bucket` or `app` | `""` |
| `--limit` | | Maximum rows to return | `20` |
| `--offset` | | Rows to skip before reading | `0` |

## `workspace access bucket grant <bucket-name-or-id>`
Grant every authenticated workspace member and eligible owning team
bounded use of a bucket. Ownership and secret, value, connection, and bucket
management remain unchanged.

## `workspace access bucket revoke <bucket-name-or-id>`
Remove workspace-wide bucket use. Owner and explicit team bindings remain.

## `workspace access app grant <app-id>`
Grant bounded workspace-wide read/use of a Fused App. Use the
`APP_ID` shown by `app list`. The grant applies to every
version. It does not grant lifecycle or Execution Grant
management and does not replace a runtime token.

## `workspace access app revoke <app-id>`
Remove workspace-wide Fused App use. Owner and explicit team bindings remain.

## `service list`
List services along with their enabled versions.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--search` | `-q` | Filter visible services by name or slug | `""` |
| `--interactive` | `-i` | Interactive service selection | `false` |
| `--json` | | Print visible services as JSON | `false` |

## `service refresh-missing-contracts`
Explicitly refresh a bounded batch of activated service version list --registry whose runtime
contract snapshot is missing or does not retain a valid generation pin. Each
refresh reacquires the exact immutable contract from Registry; it does not
derive a pin locally or move a service to another version. The command reports
the number found, refreshed, and failed.

This is an advanced workspace-maintenance command. It runs only when invoked
and processes at most `--limit` candidates per call.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--limit` | | Maximum missing or unpinned activated service version list --registry to refresh | `100` |

## `service has`
Check if a specific service is available in the workspace and output its enabled versions.
Usage: `fused-cli service has <service-name>`

## `service add <service-query-or-slug> [service-query-or-slug...]`
Resolve enabled workspace services first, then look up missing references in the Registry catalog.
Without `--file`, the command immediately activates only the resolved services
through Fused's scoped additive boundary and does not read, create, or update
local workspace files. It prints each canonical service slug and a direct
Fused UI link backed by its stable service ID.

Find and add a service to the workspace. The command first checks the
access-filtered service list. If there is no exact name or slug match,
it uses the Registry's set-based reference resolver with the same lexical
ranking and provider-identity rules as `service list --registry`. In a terminal, an
ambiguous match opens service selection and every Registry lookup is confirmed
before activation or an explicitly requested file write. In CI or with `--no-input`, a unique or exact match
is added deterministically; ambiguous callers must supply an exact slug or
service ID.

Provider-qualified additions must use the complete `@provider/service-slug`
form. A leading `@` with a missing, blank, whitespace-containing, or nested
segment is rejected locally before discovery. The read-only `service list --registry`
command remains lexical and may accept incomplete `@` text as a search query.

A workspace lookup permission error is not treated as absence and never proceeds
to Registry search. Registry lookup requires `catalogue.read`.
Passing `--file` explicitly opts into local TypeScript config authoring: passing a `.ts` module path (for a single service) or a directory such as `-f fused/services` (for one or more services) atomically creates or updates `fused/services/<slug>.ts` and performs no activation by default. Review it with `service plan` and apply it through the normal declarative workflow, or add `--apply` to author the file and activate only these additions immediately. `service list --registry` remains available for explicit read-only browsing, and is not a prerequisite.
If a later scoped activation fails, the error lists committed, failed, and
unattempted services and prints a stable code, failed phase, composite request
ID, whether the failed target may have committed, and exact ID-pinned recovery
commands. Re-running those commands is safe because the scoped Fused addition
is idempotent.

One `--version` value applies to every positional service reference. Omit it to
let Fused resolve each service's current public version, or run separate add
commands when the services need different explicit versions.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--version` | | Version to enable; omitted resolves latest during plan or scoped activation | `""` |
| `--service-id` | | Exact Registry service UUID to activate and, with `--file`, persist | `""` |
| `--interactive` | `-i` | Explicitly require service selection and Registry confirmation (the terminal default) | `false` |
| `--apply` | | With `--file`, also activate only the services added by this command | `false` |

## `service remove <service-slug>`
Delete a service from your Workspace configuration.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--force` | | Force removal when the generated plan action is applied | `false` |

## `service deprecate <service-slug>`
Deprecate a service in your Workspace configuration.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--at` | | Deprecation effective date in YYYY-MM-DD | `""` |
| `--reason` | | Reason for deprecation | `""` |

## `service version list <service-slug>`
List versions enabled in the workspace for a service slug. Supports provider-qualified slugs such as `@provider/slug`.

## `service operation list <service-slug>`
List or search operationIds available for an enabled service. Pagination is server-side with or without `--search`.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--search` | | Search query for the operations action | `""` |
| `--version` | | Enabled service version; omitted uses the latest enabled version | `""` |
| `--limit` | | Maximum rows to read | `20` |
| `--offset` | | Rows to skip before reading | `0` |

## `service connect <service-slug>`
Start an OAuth/OIDC connection session for an end user.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--bucket` | | Workspace bucket name or full UUID (required) | `""` |
| `--user-ref` | | Stable end-user reference (required) | `""` |
| `--type` | | OAuth/OIDC family; pass with `--auth-name` to select an exact scheme | `""` |
| `--auth-name` | | Exact OAuth/OIDC scheme; pass with `--type` | `""` |
| `--auth-ref` | | Optional source application registration in the exact form `${bucket.auth.<service>.<auth-name>}` | `""` |
| `--resource-input` | | Tenant input as `key=value`; repeatable | |
| `--scope` | | OAuth/OIDC scope; repeatable | |

Standalone consent resolves a reused application registration only from the
explicit `--auth-ref`. This standalone initialization/debug command stores
connected-user tokens in the target bucket; runtime calls resolve connections
through the caller's Execution Grant and runtime selectors.

## `service version add <service-slug> <version>`
Add an allowed version to a service. Inherits global flags.

## `service version remove <service-slug> <version>`
Delete a specific version of a service from your Workspace configuration.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--force` | | Force removal | `false` |

## `service version deprecate <service-slug> <version>`
Deprecate a specific version of a service in your Workspace configuration.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--at` | | Deprecation effective date in YYYY-MM-DD | `""` |
| `--reason` | | Reason for deprecation | `""` |

## `service import discover`
Crawl admitted API documentation pages, review exact discovered operations and optional Fused `x-fused-*` enrichment, then produce a reviewable import plan receipt. This command is for API documentation only and never applies the plan. For static specification files (OpenAPI, Swagger, Postman, GraphQL, AsyncAPI, Google Discovery, A2A, or MCP), use `fused-cli service init`, `service plan`, and `service apply`.

Usage: `fused-cli service import discover (--url <http(s)-docs-url> --name <service-name> --slug <service-slug> | --session <session-id>) [--all | --select METHOD:/path]`

In an interactive terminal, the command shows the operation selector, opens
Fused's browser review when the draft is ready, and waits for that review
to finish. `--no-browser` prints the review URL and waits without opening it.
Global `--no-input` uses only flags and typed actions: pass `--all` or repeat
`--select`, then repeat `--accept-proposal` or pass `--reject-enrichment`.
Non-interactive execution does not open or wait for browser review.

On `plan_ready`, discovery atomically writes
`.fused/.state/import.plan.json`, replacing the previous receipt at that path.
Use `--receipt-out` to retain the plan elsewhere. Applying is always a separate
`fused-cli service import apply` invocation.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--name` | | Service name (required unless resuming) | `""` |
| `--slug` | | Account-scoped service slug to create or update (required unless resuming) | `""` |
| `--url` | | API documentation URL (required unless resuming) | `""` |
| `--session` | | Resume this authoritative discovery session; cannot change start identity or limits | `""` |
| `--version` | | Provider version when it cannot be discovered | `""` |
| `--workers` | | Requested extraction workers; Registry clamps the value | `0` |
| `--max-pages` | | Requested documentation page ceiling; Registry clamps the value | `0` |
| `--max-depth` | | Requested documentation crawl depth; Registry clamps the value | `0` |
| `--all` | | Explicitly select every discovered operation | `false` |
| `--select` | | Exact operation as `METHOD:/path`; repeat for several | `[]` |
| `--accept-proposal` | | Accept one exact enrichment proposal ID; repeat for several | `[]` |
| `--reject-enrichment` | | Reject every optional enrichment proposal | `false` |
| `--overlay` | | Local JSON Fused overlay submitted for reviewed validation | `""` |
| `--receipt-out` | | Write the resulting import-plan receipt to a specific path | `""` |
| `--no-browser` | | Print the browser review URL and wait without opening it | `false` |
| `--cloud` | | Publish publicly to Fused Cloud Registry (explicit opt-in on Hybrid Enterprise Local Registry setups) | `false` |
| `--json` | | Print the final plan-ready snapshot as JSON | `false` |
| `--timeout` | | Maximum discovery session duration | `20m0s` |

## `service import apply`
Commit the reviewed plan produced by `service import discover`. With no flags,
this command reads `.fused/.state/import.plan.json`; pass `--receipt <path>`
when discovery wrote a different receipt. The receipt's combined review hash
authorizes the reviewed result; source and overlay hashes are informational.
Service, provider version, contract rows, immutable internal revision, and plan
completion are written atomically.

Import apply requests use a 20-minute timeout unless the global `--timeout`
flag is explicitly set. A timeout leaves the apply outcome unknown; run the
exact `fused-cli service import status <operation-id>` command reported by the
error. Reapplying the exact plan ID and review hash is idempotent and returns
the stored committed result without mutating Registry again.

Registry publication may commit before Fused workspace activation fails. In
that case the command exits non-zero with the structured code
`import_workspace_activation_failed`, phase `workspace_activation`, commit state
`committed`, the request and operation IDs, and an exact pinned
file-free `service add ...` recovery command. The service is already
published; run that recovery command directly without replaying the import.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--plan-id` | | Apply a specific remote plan ID (requires `--review-hash`) | `""` |
| `--review-hash` | | Combined Registry review hash to pair with `--plan-id` | `""` |
| `--receipt` | | Read a specific discovery receipt (default: most recent local receipt) | `""` |
| `--cloud` | | Target Fused Cloud Registry when applying with `--plan-id` without a local receipt | `false` |
| `--json` | | Print the validated committed apply proof as JSON | `false` |

## `service import status <operation-id>`
Read the durable outcome of a `service import apply` without retrying its
mutation. The immutable plan ID is also the operation ID. Human output reports
status, phase, commit state, and a compact service/version result after a
complete commit; `--json` exposes the complete raw status projection. A pending
row conservatively reports an unknown commit state because another apply may
still hold its lock; run the returned status command again without replaying
apply. Terminal failed or incomplete historical results include a stable code
and a non-looping recovery command.

| Argument | Short | Description | Default |
|----------|-------|-------------|---------|
| `--cloud` | | Read operation status from Fused Cloud Registry | `false` |
| `--json` | | Print the raw operation status as JSON | `false` |

## Plan receipts and required permissions
All declarative plan commands (`service plan`, `app plan`, and `grant plan`) write hash-bound plan receipts under `.fused/.state/` (even with `--json`) and include Fused's required permission checks. Human output prints them under `Required permissions`; `--json` exposes them as `required_permissions` for agents and CI policy checks. Declare team ownership directly in source via `ownerTeam: "<team-slug>"` in `fused/services/*.ts` (`fused-cli service init --owner-team <team-slug>`), `fused/apps/*.ts` (`fused-cli app init --owner-team <team-slug>`), and `fused/grants/*.ts` (`fused-cli grant init --owner-team <team-slug>`).
