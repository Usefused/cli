---
name: fused-workspace
description: "Manage Fused workspace services, TypeScript service modules (fused/services/*.ts, service(), fused-cli service init, fused-cli service sync), multi-surface OpenAPI + A2A/MCP onboarding, and Registry service lifecycle with fused-cli: enable or remove services/versions, publish visibility, delete an owned Registry service, or schedule, inspect, change, or cancel its deletion. Use for workspace config, service modules, service allowlists, deprecation, deletion dates, and retained service history. For Fused Apps use fused-unified-app; for execution policy and connection profiles use fused-config; for credentials use fused-bucket."
---

# Workspace & Service Config (`fused/services/*.ts`)

Workspace state can be managed entirely in the UI. Local config is optional and
pure TypeScript in Fused v1: each service lives in its own module under
`fused/services/<slug>.ts` exporting a single `export default service("<slug>", { ... })`
declaration. Legacy YAML config files are not supported. Every module is
managed by `fused-cli service init|validate|plan|apply|sync` (omit the target
argument on `service plan`/`apply` to compose all `fused/services/*.ts` together) and can
declare enabled versions, team ownership, Registry visibility, deprecation
schedules, spec onboarding, post-call PII hooks, and non-secret execution or
connection-profile policy:

```ts
import { service, usePii } from "@fused/services";

export default service("<service-slug>", {
  serviceId: "...", // Engine-resolved; written back by service sync, not required by hand
  ownerTeam: "team-platform", // Optional owning team that must approve Execution Grants
  public: false, // Registry visibility of the service page itself -- owner-only, see below
  executionPolicy: { /* default applied to every version below unless overridden -- see fused-config */ },
  versions: [
    "v1", // concise shorthand when a version has no overrides
    {
      version: "v2",
      serviceVersionId: "...", // Engine-resolved; written back by service sync
      public: false, // per-version Registry visibility override -- owner-only
      executionPolicy: { /* overrides the service-level default for just this version -- see fused-config */ },
      connectionProfiles: [ /* non-secret, Engine-validated, scoped to this version -- see fused-config */ ],
    },
  ],
  deprecations: [
    {
      version: "v1",
      deletionDate: "YYYY-MM-DD",
      reason: "...",
      replacement: "v2",
    },
  ],
  after() {
    usePii({ fields: { "$.customer.phoneNumber": true } });
  },
});
```

Use `version: "v1"` for a single bare version, or `versions: [...]` for multiple
versions or per-version overrides (`serviceVersionId`, `public`,
`executionPolicy`, `connectionProfiles`). Service-level `connectionProfiles`
also applies as a default across declared versions that omit per-version
profiles. Do not specify both `version` and `versions` on the same service.

Service modules have no bucket credential configuration. Bind an existing bucket
on an Execution Grant (`fused-cli grant init --bucket <bucket>` and `fused/grants/*.ts`; see the `fused-grant`
skill), and store credentials with the bucket commands in `fused-bucket`. Set
`ownerTeam: "<team-slug>"` (or scaffold with `fused-cli service init --owner-team
<team-slug>`) to require owning-team approval on Execution Grants that target
the service.

There is no `runtime_config` field and no YAML config format in Fused v1.
`pagination` and `baseUrl` live under `executionPolicy` (one composable v3
pagination policy per service/version, with provider-contract endpoint
pagination remaining the more specific tier; `baseUrl` is an override for a
wrong or missing spec-derived base URL, enforced locally and, with
`executionPolicy.public: true`, publishable to every other consumer too -- see
`fused-config`'s `reference/execution-policies.md`). Static default `headers`
can be authored on spec-backed service imports (`from: { openapi: ... },
headers: { ... }`), while existing third-party Registry services keep their
imported header contract rather than exposing a `default_headers` override in
`executionPolicy`.

`public` is Registry visibility of the service page itself (via
`updateServicePublic`) -- `true` makes it visible to every Registry
consumer, `false` keeps it private to this account. Only the owning account
can set it; it's omitted entirely for a third-party service you don't own.
Don't confuse this with `executionPolicy.public`, a different owner-only
toggle that publishes rate limit/retry/pagination/baseUrl/webhook-verification
settings to the Registry instead -- and unlike this `public`,
`executionPolicy` itself always has a real *local* effect in this
workspace regardless of whether `executionPolicy.public` is set (see
`fused-config`).
An exact version execution policy wins over the local service default for that
version. Pagination is not copied into Fused App or Execution Grant config;
Engine resolves it at dispatch and streams each provider page separately.

For staged publication, use the top-level service `public` value as the
pre-publication gate, not `versions[].public`. Keep the service `public: false`
through private validation. A version with `public: true` cannot expose a
private service, and versions default public, so do not fail private validation
merely because the version is public. Version visibility is an independent
staging control for versions of a public service. After validation, set the
service `public: true` and confirm the intended version is not staged private.

## TypeScript service modules and multi-surface onboarding

You can onboard provider contracts or extend existing Engine services in
TypeScript under `fused/services/<name>.ts`:

```shell
# Scaffold a spec-backed service module without overwriting existing files.
# Pass one endpoint contract (--openapi, --swagger2, --graphql, --postman,
# --google-discovery) with optional --a2a and/or --mcp attachments, or pass
# --a2a or --mcp alone. Pass --owner-team to lock service ownership declaratively.
fused-cli service init acme-billing \
  --openapi fused/specs/acme-billing.yaml \
  --a2a fused/specs/acme-billing-agent.json \
  --auth oauth2 \
  --owner-team team-billing

# Or scaffold an extension for an already-registered Engine/Registry service:
fused-cli service init stripe --engine stripe@2026-08-01 --owner-team team-payments

# Validate locally without contacting Engine:
fused-cli service validate acme-billing

# Plan and apply (imports spec-backed contracts and applies workspace policy):
fused-cli service plan acme-billing --json
fused-cli service apply acme-billing
```

- Every service module exports a single `export default service("<slug>", { ... })`
  from `@fused/services`. Spec-backed modules admit multi-surface `from` with at
  most one primary endpoint contract (`openapi`, `swagger2`, `graphql`,
  `postman`, `googleDiscovery`, `asyncapi`) plus optional `a2a` and/or `mcp`
  attachments, static `auth` and `security` tuples (compiled statically into
  ImportOverlay v2), static `headers` (no `${bucket.*}` templates or inline
  secrets), static `cache`, optional `version`/`versions`, `ownerTeam`, `public`,
  `executionPolicy`, `connectionProfiles`, `deprecations`, and `after()` hooks.
- Static `auth` declarations support strongly-typed compile-time `auth.*` builders
  (`auth.bearer()`, `auth.basic()`, `auth.apiKey(...)`, `auth.oauth2(...)`,
  `auth.oidc(...)`, `auth.mtls()`) as a single call or multi-scheme array
  (`auth: [auth.oauth2({ ... }), auth.bearer()]`), alongside plain-object syntax
  (`auth: { oidc: { ... } }`). Both forms compile statically (zero JS executed
  at runtime) into ImportOverlay v2 `auth_configs` (only valid on spec-backed
  modules, never with `from: { engine: ... }` or omitted `from`):

```ts
import { auth, service, usePii } from "@fused/services";

export default service("acme-billing", {
  from: {
    openapi: "../specs/acme-billing.yaml",
    a2a: "../specs/acme-billing-agent.json",
  },
  version: "1.0.0",
  ownerTeam: "team-billing",
  auth: auth.oidc({
    name: "acme_billing_oidc",
    issuerUrl: "https://auth.example.com",
  }),
  headers: { "X-Api-Version": "2026-01" },
  cache: { ttl: "5m", stale: "10m" },
  after() {
    usePii({ fields: { "$.customer.phoneNumber": true } });
  },
});
```

- Post-call PII hooks are declared with function syntax (`after() { usePii(...); }`
  or `after: () => usePii(...)`); array syntax `after: [...]` is rejected.
- `--owner-team <team-slug>` emits `ownerTeam: "<team-slug>"` directly inside
  `export default service(...)` so `fused-cli service plan <service-name>`
  and `fused-cli service apply <service-name>` enforce team ownership.
- `fused-cli service plan` / `fused-cli service apply` import spec-backed
  primary contracts first and attach any `a2a`/`mcp` surfaces onto the exact
  `target_version` Registry reports. `fused-cli service sync` pulls active
  Engine workspace services into `fused/services/<slug>.ts` (separate from
  `fused-cli grant sync` and `fused-cli app sync`, which generate Runtime SDK
  catalog types).
- **Surface-qualified operation IDs**: Primary contracts (OpenAPI, GraphQL,
  Postman, Google Discovery) remain `<service>:<operation>`. Attached or
  standalone MCP operations always use `<service>/mcp:<operation>` (or
  `@<provider>/<slug>/mcp:<operation>`) with zero cross-surface `mcp_`
  prefixing even when OpenAPI shares the same operation name (`github:get_me`
  vs `github/mcp:get_me`). A2A Agent operations always use
  `<service>/a2a:<action>` (`sendMessage`, `getTask`, `cancelTask`).

### 3-layer MCP & A2A onboarding and discovery

1. **Layer 1 — Endpoint-only or authenticated discovery (`discovery`)**:
   Register auth-gated or OAuth remote MCP servers and A2A agents in
   `fused/services/*.ts` without supplying credentials at service-definition
   time using `discovery: { skip: true }`, or reference a bucket discovery
   credential with `discovery: { secret: "<secret-name>", bucket?: "<bucket>", header?: "<header>" }`:
   ```ts
   export default service("github", {
     from: {
       openapi: "../specs/github.yaml",
       mcp: "https://api.githubcopilot.com/mcp/",
     },
     discovery: { skip: true },
   });
   ```
2. **Layer 2 — Bucket-scoped MCP catalog sync**: Different teams or buckets
   exposing different MCP tool sets sync per-bucket MCP catalogs in Engine
   (using bucket secrets or an existing OAuth connection). `fused-cli find
   --grant <name>` and `fused-cli grant|app sync` automatically resolve
   bucket-synced `<service>/mcp:<tool>` operations.
3. **Layer 3 — Runtime OAuth `tools/list` intersection & first-call `actionRequired`**:
   End-user OAuth MCP calls intersect catalog visibility with the user's live
   OAuth permissions. Calling an OAuth service with `selector: { endUserRef }`
   before the user connects automatically returns an `ExecutionReceipt` with
   `status: "action_required"` and `actionRequired.authorizeUrl`.

## Workspace removal and advisory deprecation

`service remove` changes only workspace membership/configuration. It does not
delete the Registry definition, even for a private service you own. For deletion
across consumers, use the explicit Registry lifecycle commands below.

`deprecations` is a **soft, advisory** signal, not an immediate cutoff:
adding one does not deactivate anything by itself. It records intent (a
target date, a reason) while the service or version stays fully active, so
existing Fused Apps and Execution Grants that reference it keep working while consumers
migrate. Actually deactivating it later is a separate step: `service remove <slug>` (whole service) or `service version remove
<slug> <v>` (one version).

Removal itself is blocked by default if any Fused App or Execution Grant in the same
Registry account still references the service or version being removed --
the plan comes back with a blocker requiring an explicit decision rather
than silently breaking those consumers. Pass `--force` on the corresponding
remove command to accept that and remove it anyway.
There's no automatic date-triggered cutover from `deletionDate` / `effectiveAt` alone --
perform the workspace removal separately when appropriate. Do not describe
`service deprecate --at` or `deprecations[].deletionDate` as scheduled Registry deletion.

Overriding the blocker with `--force` also writes a
`workspace_service_removed`/`workspace_version_removed` notification -- a
record that you made that decision, not a new warning. See
`fused-notifications` for what that (and the separate, proactive
`registry_*` notifications a service you depend on can trigger just by
being changed upstream) actually means and where you see it.

## Registry deletion and scheduled deprecation

Use these commands only when the user intends to change the shared Registry
definition. Workspace removal does not implicitly authorize Registry deletion.
Private and public services use the same owner-only lifecycle; every version
and consuming workspace is affected. Existing user authorization is sufficient;
do not ask again solely because the command requires `--yes`.

```shell
# Inspect the pending deadline or confirmed deletion.
fused-cli service registry lifecycle <service> --json

# Irreversibly delete the Registry definition now.
fused-cli service registry delete <service> --yes --json

# Deprecate now and automatically delete at an explicit future instant.
fused-cli service registry deprecate <service> --delete-at 2027-01-01T00:00:00Z --yes --json

# Cancel before the existing deadline; repeating deprecate above changes it.
fused-cli service registry cancel-deletion <service> --json
```

`<service>` accepts an owned slug, `@provider/slug`, or an exact service UUID.
These commands work independently of workspace activation. After deletion,
use the retained UUID to inspect lifecycle state because normal catalogue lookup
no longer resolves deleted definitions. Never substitute a similarly named service.

`--delete-at` requires a future RFC3339 timestamp with a timezone (`Z` or an
explicit offset). The CLI normalizes it to UTC; the Registry validates it again
against its clock. Scheduling is a service-wide deprecation with an actual
automatic cutoff. Changing or cancelling is allowed only before the existing
deadline and cannot restore a deleted service. Independently deprecated versions
remain deprecated after cancelling the service deletion schedule.

Reads require Engine `service.read`; mutations require `service.manage`, and
Registry independently checks service ownership. Slug resolution also needs
catalogue access. An ownership or permission rejection is final for that identity:
do not switch credentials, self-grant permissions, or retry a broader target.

A successful mutation returns a JSON receipt with `ok`, `scope: "registry"`,
`service_id`, `action`, and `delete_at`. It acknowledges the Registry mutation,
not completed reconciliation by every Engine. On a timeout or lost response,
inspect `lifecycle <UUID>` before deciding whether to retry; do not infer failure
or silently replay deletion. Old CLI, Engine, or Registry builds must be upgraded
to support this lifecycle; never substitute advisory deprecation for a missing endpoint.

Confirmed deletion removes full definitions, schemas, documentation, profiles,
policies, and import payloads. Small service/version/operation IDs and names plus
ownership/deletion metadata remain for audit/history. Source files shared with a
live service are retained; unshared files are cleaned asynchronously. Connected
Engines reconcile through their changelog poll. An Engine enforces a deadline it
already received while offline, but waits for Registry confirmation before
permanently purging snapshots so a newer cancellation can still reconcile.

## Commands

This list may be behind the CLI's actual flags/subcommands -- run
`fused-cli workspace <subcommand> --help` to confirm before relying on one
(see `fused-cli` skill).

```shell
fused-cli service init <service-name> [--openapi <spec> | --engine <slug>[@<version>]] [--a2a <agent-card>] [--mcp <url>] [--auth none|bearer|apiKey|oauth2|oidc] [--owner-team <team-slug>] [--version <v>]
fused-cli service validate [service-name-or-path] [--json]
fused-cli service plan [service-name-or-path] [--json] [--receipt-out <path>]
fused-cli service apply [service-name-or-path] [--plan-id <id>] [--receipt <path>]
fused-cli service sync [service-slug...] [--check] [--dir <root>] [--json]
fused-cli service import discover --url <docs-url> --name <name> --slug <slug>
fused-cli service import apply [--receipt <path>] [--json]
fused-cli service import status <operation-id> [--json]
fused-cli service list [--search "<provider or product>"]
fused-cli service version list <slug>
fused-cli service operation list <slug>
fused-cli service add <query-or-slug> [query-or-slug...] [--version <v>] [--no-input] [--apply]
fused-cli service remove <slug> [--force]
fused-cli service deprecate <slug> --at <date> --reason "..."
fused-cli service version add <slug> <v|latest>
fused-cli service version remove <slug> <v> [--force]
fused-cli service version deprecate <slug> <v> --at <date> [--reason "..."]
fused-cli service connect <service-slug> --bucket <bucket-name-or-id> --user-ref <end-user-reference> [--type oauth|oidc --auth-name <scheme>] [--auth-ref '${bucket.auth.<source-service>.<source-auth-name>}'] [--scope ...]
fused-cli workspace managed-auth status   # ready | disabled | enrollment_required | temporarily_unavailable
fused-cli workspace managed-auth enable   # explicitly enroll, repair, or re-enable managed auth
fused-cli workspace managed-auth disable  # persist opt-out and withdraw broker authority; keep local connections
```

Use `service init` to scaffold a new `fused/services/<name>.ts` module without
replacing an existing file, or `service sync` to pull already-active Engine
services into `fused/services/<slug>.ts`. These local authoring steps neither
activate services nor create buckets; run `service plan` (with an optional
service name/path, or omit it to plan all `fused/services/*.ts` modules together)
and review its permission-aware result before apply.

`connect` starts an OAuth/OIDC session for one user against a bucket. Select
the target scheme directly and use `--auth-ref` when standalone consent reuses
another service's registration, or `--auth-ref '${fused.bucket.auth.<service>.<authName>}'`
for a **Managed service** using a Fused Managed App. Check managed-auth status;
Engine normally enrolls when Registry announces a broker. Use explicit enable
for repair or re-enabling a saved opt-out, not as an unconditional prerequisite.
An enabled Registry service does not prove a managed offering exists; verify
the exact scheme and callback support. See `fused-bucket`. This standalone
initialization/debug command stores the resulting connected-user grant on the
selected bucket without impersonating a specific Execution Grant or Fused App;
runtime callers resolve connections through their Execution Grant and
selectors. The full flow
(buckets, secrets, connection resources) is documented in `fused-bucket`.

Use `service add <query-or-slug> [query-or-slug...]` as the single discovery-and-activate
action. It checks the access-filtered workspace first by exact name or slug
(`service.read`) and reuses that result. Only when absent does it call the
Registry's set-based reference resolver (`catalogue.read`), which shares the
lexical ranking and provider-identity policy of `service list --registry --search`. In a
terminal, ambiguous results open selection and every Registry fallback is
confirmed before the selected Registry result is activated. In CI or `--no-input`,
unique or exact results are activated deterministically; ambiguous results fail
until the caller supplies an exact provider-qualified slug or service ID. A permission error is not a miss:
stop instead of falling through, changing credentials, or guessing another
service. Do not require a separate `service list --registry` command first.

For add, a provider-qualified identity must use the complete
`@provider/service-slug` form. Reject a leading `@` with a missing, blank,
whitespace-containing, or nested segment locally before discovery. This is
intentionally narrower than read-only `service list --registry`, where incomplete `@`
text remains a lexical catalogue query.

Multiple references share batched workspace and Registry reads. `--service-id`
remains a single-reference escape hatch;
for multiple exact IDs, pass each UUID as a positional reference. Successful
adds print the canonical service slug and a direct Engine UI URL
whose route uses the stable service ID. Use the URL to inspect the resolved
service. Without `--file`, the command composes Engine's existing scoped
additive service mutation for only the resolved references. It reads no local
workspace file, creates no local config, and cannot remove an unrelated active
service.

Passing `--file` explicitly selects declarative authoring instead: pass a
single `.ts` file path (for one service) or a directory such as
`-f fused/services` (for one or more services) to create or update
`fused/services/<slug>.ts` atomically, and Engine state remains unchanged
unless `--apply` is also passed. Legacy YAML targets are rejected. The command
never implicitly edits local files under `fused/services/` when `--file` is
omitted. Use `service plan` and `service apply` for the reviewable full declarative path.
If a later scoped activation
fails, report the command's committed, failed, and unattempted groups plus its
stable code, failed phase, composite request ID, failed-target commit
possibility, and exact ID-pinned recovery command; do not describe the whole
composite as rolled back. One `--version` applies to every reference, so use
separate commands for different explicit provider versions. Use `service list` for enabled workspace services, or `service list --registry --search <query>` for explicit read-only Registry discovery. Registry reads require `catalogue.read` and do not merge workspace membership. Discovery remains optional before adding a service.

## Permissions and team access

Finding a Registry service does not imply permission to activate it. The add
command's workspace lookup requires `service.read`; only its Registry fallback
requires `catalogue.read`. File-free use and explicit `--file --apply` use call
the scoped additive Engine endpoint for each resolved target. Explicit
`--file` without `--apply` only authors local intent. Planning a declarative draft requires `workspace.read` and `service.manage`
for every changed service; applying it also requires `workspace.update` and the
same `service.manage`. Bucket changes additionally require `bucket.manage`, and
credential material can require `credentials.manage`. Built-in Admin and Owner
workspace roles provide the activation permissions, while Builder and Viewer
do not.

If lookup or Registry fallback reports a permission denial, stop before writing
the config or activating a service. If declarative plan/apply or scoped activation reports a denial,
preserve the local draft and report any already-committed sibling activations.
Report the missing permission and resource; do not describe a local file edit as
successful activation. Never self-grant, switch credentials, broaden
scope, or retry with guessed authority. An authorised administrator can use the
narrow service/bucket grant or, when the missing permission is workspace-level,
assign a suitable workspace role:

```shell
fused-cli workspace team access service grant <team> <service> manage
fused-cli workspace team access bucket grant <team> <bucket> manage
fused-cli workspace team access workspace set <team> admin
```

Do not run those access-changing commands unless the user explicitly asks and
the current identity is authorised. A scoped `service.manage` grant does not by
itself provide the workspace-level `workspace.update` needed to apply
activation. Read the `fused-cli` skill's
`reference/access-management.md` for the complete permission and role matrix.

## Production warning

Applying workspace config can activate declared services, publish shared
policy, and perform separately requested explicit removals. Omission alone is
non-destructive. The CLI warns when the target Engine reports
`environment=production` -- surface that warning to the user before running
`apply`.

## Sync

`fused-cli service sync [service-slug...]` is a non-destructive Engine-to-local
pull into TypeScript modules under `fused/services/<slug>.ts`:

- With no positional arguments (`fused-cli service sync`), it pulls every active
  workspace service from Engine into `fused/services/<slug>.ts`.
- With positional arguments (`fused-cli service sync stripe github` or
  `fused-cli service sync stripe@2026-09-30.endive`), it pulls only those active
  services. Omit `@<version>` to pull all active versions, or pin exact active
  versions while preserving unselected local sibling versions.
- `--check` runs read-only and reports which `fused/services/*.ts` files would
  be added, updated, or unchanged without writing to disk. `--dir <root>`
  selects the project root containing `fused/services/`, and `--json` emits the
  structured report (`added`, `updated`, `unchanged`, `files`, `checked`).
- Local service files absent from Engine are never deleted, and sync never
  mutates Engine state. Sync also ensures `fused/generated/services.d.ts` and
  `fused/tsconfig.json` exist when at least one service is synced.
- New services are written to `fused/services/<slug>.ts`; colliding sanitized
  filenames (for example `@org/stripe` vs `stripe`) receive a stable
  `serviceId` suffix so unrelated files are never overwritten.
- Existing local files are matched first by immutable `serviceId` (so Registry
  slug renames update the existing module in place), then by canonical slug.
- Sync refreshes Engine-owned fields (`serviceId`, `version`/`versions`,
  `ownerTeam`, `public`, `executionPolicy`, and `connectionProfiles`) while
  preserving locally authored fields (spec `from`, `auth`, `security`,
  `headers`, `cache`, `after`, and `deprecations`).
- Local source paths are process-local routing data. Never send them to the
  Engine, Registry, UI, logs, or telemetry.
- Provider auth requirements and server-variable declarations remain on the
  Registry service/operation contract; sync does not copy them into
  `fused/services/*.ts` or turn them into credentials. Connection-profile
  snapshots remain opaque transport maps, so Engine-defined routing bindings
  round-trip without the CLI normalizing their meaning or inventing a missing
  default.
- `public` (service-level or per-version) is written only for services you own
  (`true` or `false`, whichever the Registry reports); it is omitted for
  third-party services.
- Published `executionPolicy` values round-trip from the Registry for owned
  services, while local `serverVariables` and unpublished local
  `executionPolicy` declarations are preserved untouched.
- Registry-sourced profile attachments sync back as `profileId`, while inline
  non-secret profiles remain inline. Sync never projects bucket credentials or
  Execution Grant / Fused App bindings into `fused/services/*.ts` (see
  `fused-config`).
