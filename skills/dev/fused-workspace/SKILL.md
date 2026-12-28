---
name: fused-workspace
description: "Manage Fused workspace services, TypeScript service modules (`fused/services/*.ts`, `defineServiceSource`, `service()`, `fused-cli service init`, `fused-cli sync`), multi-surface OpenAPI + MCP/A2A onboarding, and Registry service lifecycle with fused-cli: enable or remove services/versions, publish visibility, inspect webhook registrations, delete an owned Registry service, or schedule, inspect, change, or cancel its deletion. Use for workspace config, service modules, service allowlists, deprecation, deletion dates, and retained service history. For webhook registration use fused-webhook; for execution policy and connection profiles use fused-config; for credentials use fused-bucket."
---

# Workspace config

Workspace state can be managed entirely in the UI. Local config is optional:
use one aggregate `kind: workspace` document or independently scoped
`type: services` documents under `.fused/services/`. Both are managed by
`fused-cli workspace ...` and can declare enabled services and versions,
deprecation schedules, and credential-free execution/profile policy.

```yaml
apiVersion: fused/v1
kind: workspace
services:
  <service-slug>:
    public: false                 # Registry visibility of the service page itself -- owner-only, see below
    execution_policy: {...}      # default applied to every version below unless it overrides -- see fused-config skill
    versions:
      - version: "v1"
        service_version_id: "..."   # Engine-resolved; written back by plan/sync, not something you set by hand
        public: false                # per-version Registry visibility override -- owner-only
        execution_policy: {...}      # overrides the service-level default for just this version -- see fused-config skill
        connection_profiles: [...]   # raw, Engine-validated, scoped to this version -- see fused-config skill
deprecations:
  - service_id: "..."
    effective_at: "YYYY-MM-DD"
    reason: "..."
```

`versions` is a list of objects, one per enabled version -- not a bare list of
version strings. Each entry's own `public`/`execution_policy`/
`connection_profiles` are scoped to just that version; a version with none of
these overrides is just `{version: "v1"}`. Version identity and all overrides
must be nested in that one entry. Flat version strings and service-level
override lists fail to parse so no policy can be detached from its version.

Workspace YAML has no bucket credential configuration. Select an existing
bucket in each `kind: sdk` or `kind: mcp` file, and store credentials with the
bucket commands in `fused-bucket`. OAuth/OIDC targets may reuse an application
credential pair with the app service's `auth.ref`; the workspace allowlist
does not own that choice.

There is no `runtime_config` field on a service anymore -- it was
removed with no backward compatibility once `kind: webhook` shipped (a
`workspace.yaml` still containing `runtime_config: {...}` now fails to parse
outright with a "field not found" error; that's the intended hard rejection,
not a bug). Everything that used to live there moved out: webhook
registration is now its own `kind: webhook` config file, spanning one or more
services and attached to whichever SDK should receive delivery
(see `fused-webhook`); `auth`/`connect` moved to
each `kind: sdk` or `kind: mcp` service selection (see `fused-sdk`,
`fused-mcp`, and `fused-bucket`);
`pagination`/`pagination_overrides` moved under `execution_policy.pagination`
(one composable v3 policy per service/version, no workspace per-operation
overrides map; provider-contract endpoint pagination remains the more specific tier); and
`base_url` moved under `execution_policy.base_url` -- an owner override for a
wrong or missing spec-derived base URL, workspace-settable and, with
`execution_policy.public: true`, publishable to every other consumer too
(see `fused-config`'s `reference/execution-policies.md` for both).
`default_headers` is the one field from the old `runtime_config` that
genuinely has **no** owner-editable path today -- it's still
Registry/import-derived only, not settable via `execution_policy` or
anywhere else in workspace.yaml.

`public` is Registry visibility of the service page itself (via
`updateServicePublic`) -- `true` makes it visible to every Registry
consumer, `false` keeps it private to this account. Only the owning account
can set it; it's omitted entirely for a third-party service you don't own.
Don't confuse this with `execution_policy.public`, a different owner-only
toggle that publishes rate limit/retry/pagination/base_url/webhook-verification
settings to the Registry instead -- and unlike this `public`,
`execution_policy` itself always has a real *local* effect in this
workspace regardless of whether `execution_policy.public` is set (see
`fused-config`).
An exact version execution policy wins over the local service default for that
version. Pagination is not copied into SDK/MCP config; Engine resolves it at
dispatch and streams each provider page separately.

For staged publication, use the top-level service `public` value as the
pre-publication gate, not `versions[].public`. Keep the service `public: false`
through private validation. A version with `public: true` cannot expose a
private service, and versions default public, so do not fail private validation
merely because the version is public. Version visibility is an independent
staging control for versions of a public service. After validation, set the
service `public: true` and confirm the intended version is not staged private.

## TypeScript service modules and multi-surface onboarding (Fused-as-Code)

Instead of hand-maintaining YAML or running separate manual imports, you can
onboard provider contracts and publish reusable service defaults in TypeScript
under `fused/services/<name>.ts`:

```sh
# Scaffold a service module (never overwrites an existing file).
# Combine one endpoint contract (--openapi, --graphql, --swagger2, --google-discovery,
# --postman, --asyncapi) with optional --a2a and/or --mcp attachments, or pass --a2a
# or --mcp alone for a standalone agent/MCP service.
fused-cli service init acme-billing \
  --openapi fused/specs/acme-billing.yaml \
  --a2a fused/specs/acme-billing-agent.json \
  --auth oauth2
```

A service module pairs `defineServiceSource(...)` (contract onboarding + static
overlay) with a reusable `use<Name>()` hook and an `export default service(...)`
that publishes shared defaults across repositories:

```ts
import { cache, defineServiceSource, retry, service, timeout, useService } from "@fused/services";

// Multi-surface `from` onboards the OpenAPI contract first (with auth + static headers
// compiled into a Registry ImportOverlay v2) and attaches the A2A Agent Card onto the
// exact version Registry reports during `fused-cli sync`.
export const acmeBillingSource = defineServiceSource("acme-billing", {
  from: { openapi: "../specs/acme-billing.yaml", a2a: "../specs/acme-billing-agent.json" },
  auth: {
    oauth2: {
      name: "acme_oauth",
      pkceRequired: true,
      flows: {
        authorizationCode: {
          authorizationUrl: "https://auth.acme-billing.example/oauth/authorize",
          tokenUrl: "https://auth.acme-billing.example/oauth/token",
          scopes: { "invoices:read": "Read invoices", "invoices:write": "Issue refunds" },
        },
      },
    },
  },
  headers: { "X-Api-Version": "2026-01" },
});

export function useAcmeBilling() {
  const billing = useService("acme-billing@1.0.0", {
    auth: { type: "oauth2", name: "acme_oauth" },
    headers: { "X-Billing-Profile": "managed" },
  });
  billing.getInvoice.use(cache("5m", { stale: "10m", clearedBy: [billing.createRefund] }), retry(3));
  billing.listInvoices.use(retry(2), timeout("15s"));
  return billing;
}

export default service("acme-billing-managed", { version: "1.0.0" }, () => useAcmeBilling());
```

Workflow:
- `fused-cli sync` validates all `defineServiceSource(...)` calls, plans and applies each primary contract + overlay to Registry, attaches any `a2a`/`mcp` surfaces onto the primary contract's reported target version, and materializes `fused/generated/*.d.ts` + `fused/contracts.lock.json`. (If an attachment needs its own distinct headers/overlay, declare it as a separate `defineServiceSource`.)
- Multi-surface `from` admits exactly one endpoint contract plus `a2a` and/or `mcp`; combining two endpoint contracts or pairing `a2a` + `mcp` with no endpoint contract is rejected.
- `defineServiceSource` headers must be static literals; dynamic `${bucket.*}` and `${resource.*}` header bindings belong on `useService(...)`.
- `fused-cli plan -f fused/services/acme-billing.ts --receipt-out acme-billing.service.plan.json` followed by `fused-cli apply -f fused/services/acme-billing.ts --receipt acme-billing.service.plan.json` publishes the reusable service module so other repos can call `useService("acme-billing-managed@1")` and inherit its auth selector, headers, compiled cache/retry/timeout defaults, and `useConnect`/`useWebhook` hooks.
- Standalone zero-op MCP/A2A services carry no SDK endpoints or webhooks; Registry skips SDK generation contract synthesis for them and `fused-cli service refresh-missing-contracts` excludes already-active zero-op snapshots.

## Workspace removal and advisory deprecation

`service remove` changes only workspace membership/configuration. It does not
delete the Registry definition, even for a private service you own. For deletion
across consumers, use the explicit Registry lifecycle commands below.

`deprecations` is a **soft, advisory** signal, not an immediate cutoff:
adding one does not deactivate anything by itself. It records intent (a
target date, a reason) while the service or version stays fully active, so
existing SDK/MCP configs that reference it keep working while consumers
migrate. Actually deactivating it later is a separate step: `service remove <slug>` (whole service) or `service version remove
<slug> <v>` (one version).

Removal itself is blocked by default if any SDK/MCP config in the same
Registry account still references the service or version being removed --
the plan comes back with a blocker requiring an explicit decision rather
than silently breaking those configs. Pass `--force` on the corresponding
remove command to accept that and remove it anyway.
There's no automatic date-triggered cutover from `effective_at` alone --
perform the workspace removal separately when appropriate. Do not describe
`service deprecate --at` or YAML `effective_at` as scheduled Registry deletion.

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
fused-cli workspace init [--service '<service>[@<version>]']
fused-cli workspace init --extend --service '<service>[@<version>]'
fused-cli workspace plan
fused-cli workspace apply
fused-cli service list [--search "<provider or product>"]
fused-cli service init <service-name> [--openapi <spec>] [--a2a <agent-card>] [--mcp <url>] [--auth none|bearer|apiKey|oauth2]
fused-cli service version list <slug>
fused-cli service operation list <slug>
fused-cli service refresh-missing-contracts --limit <n>
fused-cli webhook list --service <slug>   # read-only: lists this service's kind: webhook registrations, see fused-webhook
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

Use the first command to create `.fused/workspace.yaml` without replacing an
existing file. Use `--extend` to add a service or another version; the result
is `extended` or idempotent `unchanged`, and existing service metadata remains
intact. This local authoring step neither activates the service nor creates a
bucket; run `workspace plan` and review its permission-aware result before
apply.

`connect` starts an OAuth/OIDC session for one user against a bucket. Select
the target scheme directly and use `--auth-ref` when standalone consent reuses
another service's registration, or `--auth-ref '${fused.bucket.auth.<service>.<authName>}'`
for a **Managed service** using a Fused Managed App. Check managed-auth status;
Engine normally enrolls when Registry announces a broker. Use explicit enable
for repair or re-enabling a saved opt-out, not as an unconditional prerequisite.
An enabled Registry service does not prove a managed offering exists; verify
the exact scheme and callback support. See `fused-bucket`. This initialization/debug command has no SDK or
MCP identity selector and sends no synthetic app ID. Generated SDK consent uses
the reference pinned in app configuration and attaches only its embedded app ID
as provenance on the bucket-owned connection; the standalone command never
infers one from app identity. The full flow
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

Passing `--file` explicitly selects declarative authoring instead: all resolved
services are merged into that existing `kind: workspace` or `type: services`
file atomically, and Engine state remains unchanged unless `--apply` is also
passed. The command never implicitly targets `.fused/workspace.yaml`. Use
`workspace plan` and `workspace apply` for the reviewable full declarative path.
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
Report the missing permission and resource; do not describe a local YAML edit as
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

`fused-cli workspace sync` is a non-destructive Engine-to-local pull:

- With no scope flag, it refreshes services already declared in
  `.fused/workspace.yaml` and `.fused/services/**/*.yaml`.
- `--file <path>` reads service identities from that file and refreshes only
  those declarations.
- `--service <service>[@<version>]` accepts comma-separated values or repeated
  flags. Omit the version to pull all active versions, or select exact active
  versions without removing unselected local versions. With `--file`, all
  selected services share that file, and declarations in another local file
  transfer with authored policy intact. Without `--file`, each new declaration
  gets its own `.fused/services/<service-slug>.yaml` with `type: services`; a
  stable service-identity suffix disambiguates colliding readable slugs.
- `--all` is the only full import and defaults to `.fused/workspace.yaml`.
- A declaration the Engine no longer reports is retained and surfaced as
  inactive remotely. Sync never removes local declarations and never mutates
  Engine state.
- Local source paths are process-local routing data. Never send them to the
  Engine, Registry, UI, logs, or telemetry.
- `versions` is compared as a set of version names, not an ordered list -- a
  difference in order alone is never reported as a change, and the
  currently-active version always has an entry even if the Engine's
  enabled-list didn't separately include it. Only an already-enabled version
  can carry a per-version override; sync never creates a new `versions`
  entry just to attach one.
- If a service's local YAML key doesn't match its current canonical slug
  (e.g. it was written under an old display name, or the slug changed),
  sync recognizes it's the same `service_id` and rekeys the block to the
  current slug as one update. Each version entry's `execution_policy` and
  `connection_profiles` carry over to the new key intact.
- Sync only touches the fields it owns (`versions` and, within each entry,
  `public`, `execution_policy`, connection profile attachment) -- any other
  local block you've hand-written under a service carries over untouched,
  including across that key-rename case above. Webhook registrations live in
  their own `kind: webhook` files entirely outside this sync (see
  `fused-webhook`), so there's nothing webhook-related for `workspace sync`
  to preserve or touch in the first place.
- Provider auth requirements and server-variable declarations remain on the
  Registry service/operation contract; sync does not copy them into
  `workspace.yaml` or turn them into credentials. Connection-profile snapshots
  remain opaque transport maps, so Engine-defined routing bindings round-trip
  without the CLI normalizing their meaning or inventing a missing default.
- `public` (service-level or per-version) is written only for services you
  own (`true` or `false`, whichever the Registry reports); it's omitted
  entirely for a third-party service, matching that it can't be set for one
  either (see above).
- A version's `execution_policy` round-trips from the Registry only when you
  own the service **and** that version has a published `public: true` policy
  there -- it comes back with the real published values, so a subsequent
  `apply` is a no-op instead of silently wiping that policy. But if your
  local file already has an `execution_policy` block on that version, sync
  leaves it alone unconditionally and never overwrites it with what it
  fetched from the Registry, published or not -- local always wins over
  remote here. This also means: your own local-only `execution_policy`
  declarations for services you don't own or haven't published (see
  `fused-config`) are never touched by sync, since the Engine's local
  override table those feed into (separate from anything this reads) isn't
  something sync queries at all.
- Registry-sourced profile attachments sync back as `profile_id`, while an
  inline credential-free profile remains inline. Sync never projects bucket
  credentials or SDK/MCP auth selections into `workspace.yaml` (see
  `fused-config`).
