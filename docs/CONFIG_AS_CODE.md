# Config as code

Fused manages declarative TypeScript modules under `fused/` for all three
primitives: Services (`fused/services/*.ts`), Fused Apps (`fused/apps/*.ts`),
and Execution Grants (`fused/grants/*.ts`). Legacy YAML config files are not
supported in Fused v1.

## Create or pull a config

All three primitives share a symmetric `<resource> init|validate|plan|apply|sync`
lifecycle. Use `service init` (or `service sync` to pull active Engine services)
for TypeScript service modules, `app init <app-name>` for Fused Apps, and
`grant init <grant-name>` for Execution Grants:

```bash
fused-cli service init acme-billing --openapi fused/specs/acme-billing.yaml --owner-team team-billing
fused-cli service init stripe --engine stripe@2026-08-01 --owner-team team-payments
fused-cli service sync
fused-cli app init customer-brief --version 1.0.0 --owner-team team-crm --description "Summarize customer records"
fused-cli grant init billing-worker --bucket default --allow acme-billing:getInvoice,customer-brief:run --owner-team checkout-devs
```

Default project discovery scans each primitive's own TypeScript directory:
`service validate|plan|apply` discovers `fused/services/*.ts` (composing all
service modules together when no target is passed),
`app validate|plan|apply` discovers `fused/apps/*.ts`, and
`grant validate|plan|apply` discovers `fused/grants/*.ts`. Pass
a short name or file path directly (for example `fused-cli service plan acme-billing`,
`fused-cli app plan customer-brief`, `fused-cli grant plan billing-worker`)
or `-f <path>` to target a single file. An existing file is never replaced
implicitly during creation.

## TypeScript service modules (`fused/services/*.ts`)

Every service module exports a single `export default service("<slug>", { ... })`
declaration imported from `@fused/services`. Spec-backed modules onboard
provider contracts (`from: { openapi | swagger2 | graphql | postman | googleDiscovery | asyncapi | a2a | mcp }`),
static auth schemes (`auth.bearer()`, `auth.basic()`, `auth.apiKey(...)`,
`auth.oauth2(...)`, `auth.oidc(...)`, `auth.mtls()`), `security` tuples, static
`headers`, response `cache`, and post-call `after() { usePii(...); }` hooks:

```ts
import { auth, service, usePii } from "@fused/services";

export default service("acme-billing", {
  from: {
    openapi: "../specs/acme-billing.yaml",
    a2a: "../specs/acme-billing-agent.json",
  },
  version: "1.0.0",
  ownerTeam: "team-billing",
  public: false,
  auth: auth.bearer(),
  security: [["bearer"]],
  headers: { "X-Api-Version": "2026-01" },
  cache: { ttl: "5m", stale: "10m" },
  after() {
    usePii({
      fields: { "$.customer.phoneNumber": true, "$..ssn": true },
    });
  },
});
```

Validate, plan, and apply the service module (spec-backed contracts are imported
automatically during `service plan` and `service apply`):

```bash
fused-cli service validate acme-billing
fused-cli service plan acme-billing --json
fused-cli service apply acme-billing
```

`ownerTeam` locks team ownership declaratively so any Execution Grant targeting
the service requires owning-team approval. Post-call `after()` hooks accept one
or more `usePii(...)` calls (method shorthand `after() { ... }` or arrow
function `after: () => { ... }`; array syntax is not supported) and stay
workspace-local. For remote auth-gated or OAuth MCP servers and A2A agents, add
`discovery: { skip: true }` to register the endpoint without credentials at
definition time (or `discovery: { secret: "<secret-name>", bucket?: "<bucket>" }`
for authenticated static discovery), then sync per-bucket MCP catalogs in Engine.

To configure an existing Engine/Registry service without uploading a new spec,
omit `from` (or pass `from: { engine: "<slug>[@<version>]" }`) and declare any
combination of `serviceId`, `version` / `versions`, `ownerTeam`, `public`,
`executionPolicy`, `connectionProfiles`, `deprecations`, and `after()` hooks:

```ts
import { service } from "@fused/services";

export default service("stripe", {
  serviceId: "00000000-0000-4000-8000-000000000001",
  ownerTeam: "team-payments",
  public: true,
  versions: [
    "2026-07-09",
    {
      version: "2026-08-01",
      executionPolicy: {
        timeoutMs: 30000,
        baseUrl: "https://api.stripe.com",
      },
      connectionProfiles: [
        {
          authType: "oauth",
          authName: "StripeOAuth",
          profileId: "00000000-0000-4000-8000-000000000301",
        },
      ],
    },
  ],
  deprecations: [
    {
      version: "2026-07-09",
      deletionDate: "2027-01-01",
      replacement: "2026-08-01",
    },
  ],
});
```

## Fused App configuration (`fused/apps/*.ts`)

Fused Apps (`kind: unified_app`) are authored as TypeScript files under
`fused/apps/<name>.ts` whose
`export default app("<slug>", { version: "<semver>", ownerTeam?: "<team-slug>" }, ...)`
header is validated locally and whose TypeScript source is compiled by Engine during
`app plan`:

```ts
import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

export default app("customer-brief", { version: "1.0.0", ownerTeam: "team-crm" }, () => {
  const run = useFunction({
    description: "Fetch customer summary",
    input: z.object({ id: z.string() }),
    output: z.object({ id: z.string() }),
    idempotency: "off",
    async execute(input, { fused }) {
      return fused.call("crm:getCustomer", { id: input.id });
    },
  });
  return { run };
});
```

Validate, plan, and deploy Fused Apps with:

```bash
fused-cli app validate customer-brief
fused-cli app plan customer-brief --json
fused-cli app apply customer-brief --json
```

`app plan` performs the same local validation first before contacting Fused.
The standalone `app validate` command remains available for offline-only checks.
Set `ownerTeam` inside `app(...)` when a workspace team owns the app and must
approve Execution Grants referencing it; omit it for personal ownership.
Credential buckets, OIDC trust bindings, and operation allowlists live in
Execution Grants (`fused/grants/*.ts`), never inside
Fused App source files.

## Execution Grant configuration (`fused/grants/*.ts`)

Scaffold a starter Execution Grant at `fused/grants/<grant-name>.ts` with
`fused-cli grant init <grant-name>` (defaulting to `--bucket default` and
`--allow-developer-mint=true`, with commented `trust.github(...)` / `trust.k8s(...)`
examples ready to uncomment):

```bash
fused-cli grant init checkout-backend \
  --bucket prod-billing \
  --allow acme-billing:getInvoice,customer-brief:run \
  --owner-team checkout-devs \
  --can-delegate
```

Execution Grants (`kind: grant`) declare runtime authority in Git without storing
credentials, using OIDC workload trust rules (`trust.github`, `trust.k8s`,
`trust.gcp`, or generic `trust.oidc`). Primary contracts and Capability Apps use
`<service>:<operation>` / `<app>:<function>`, MCP operations always use
`<service>/mcp:<operation>` (zero cross-surface `mcp_` prefixing), and A2A
actions always use `<service>/a2a:<action>` (`sendMessage`, `getTask`,
`cancelTask`). `<service>:*` narrows monotonically to `<service>/mcp:*` or
`<service>/a2a:*`, while `serviceBuckets`, `webhookBuckets`, and `versionPins`
remain keyed strictly on the base `<service>` slug. `rateLimitRpm` and
`concurrencyLimit` ceilings are shared across `[token, parent, grant]` tiers and
coordinated across Engine replicas via NATS JetStream KV (`FUSED_TOKEN_QUOTAS`):

```ts
import { grant, trust } from "@fused/runtime";

export default grant("checkout-backend", {
  bucket: "prod-billing",
  serviceBuckets: {
    github: "github-oauth",
  },
  ownerTeam: "checkout-devs",
  allow: [
    "acme-billing:getInvoice",
    "customer-brief:run",
    "github:get_me",
    "github/mcp:get_me",
    "dispute-agent/a2a:sendMessage",
  ],
  transports: ["runtime", "mcp"],
  actorMode: "optional",
  defaultTtl: "10m",
  maxTtl: "15m",
  allowDeveloperMint: true,
  canDelegate: true,
  rateLimitRpm: 120,
  concurrencyLimit: 8,
  trust: [
    trust.github({
      name: "ci-deploy",
      ownerId: "12345678",
      repo: "acme-corp/checkout-api",
      env: "production",
    }),
    trust.k8s({
      name: "checkout-pod",
      provider: "k8s-prod",
      namespace: "payments",
      serviceAccount: "checkout-worker",
    }),
    trust.gcp({
      name: "gcp-worker",
      email: "checkout@acme.iam.gserviceaccount.com",
    }),
    trust.oidc({
      name: "okta-svc",
      provider: "okta-workloads",
      claims: { sub: "svc-checkout" },
    }),
  ],
});
```

Validate, plan, and apply Grants by short name or across `fused/grants/` with
`fused-cli grant validate|plan|apply` (after applying any Services and Fused
Apps they reference). Generate static catalog types directly
from a Grant without static secrets and connect `@fused/runtime` using
`auth: oidc({ grant })`:

```bash
fused-cli grant validate checkout-backend
fused-cli grant plan checkout-backend --json
fused-cli grant apply checkout-backend --json
fused-cli grant sync checkout-backend --language typescript --types-out ./fused/generated/index.d.ts
```

```ts
import { createFused, oidc } from "@fused/runtime";

const fused = createFused({
  engineUrl: process.env.FUSED_ENGINE_URL!,
  auth: oidc({ grant: "checkout-backend" }),
});
```

For narrow Stage 1 per-operation team permissions instead of service-wide access,
use `fused-cli workspace team access operation {grant,list,impact,revoke}`. See
the bundled `fused-grant` skill for OIDC provider setup, team approvals,
and break-glass static tokens.

## Workspace service composition

Local service files are optional when the UI owns the workspace. Each file under
`fused/services/<slug>.ts` declares one service; default discovery composes
every module under `fused/services/*.ts` into one sparse workspace plan. A
service may be declared in only one local file. Omitting or deleting a local
module does not remove the active service in Engine; explicit service/version
removal remains a separately reviewed operation (`service remove` /
`service version remove`).

Service names are Registry slugs (or `@provider/slug` for foreign services).
Fused resolves slugs and version identities during planning. If both `version`
and `versions` are omitted, Fused resolves the latest public version during
planning and records its exact identity.

Each entry in `versions` can be a concise version string or an object carrying
per-version `serviceVersionId`, `public`, `executionPolicy`, and
`connectionProfiles` overrides. Credentials, including OAuth/OIDC application
`client_id`/`client_secret` pairs, do not belong in service modules; store them
with `fused-cli connect`.

## Plan and apply

Plan and apply each declarative primitive in dependency order (services -> Fused
Apps -> Execution Grants), targeting by short name, file path, or omitting the
target to discover every file in that primitive's directory:

```bash
# Single service or all service modules under fused/services/*.ts:
fused-cli service plan acme-billing --json
fused-cli service apply acme-billing
fused-cli service plan
fused-cli service apply

# Fused Apps (fused/apps/*.ts):
fused-cli app plan customer-brief
fused-cli app apply customer-brief --json

# Execution Grants (fused/grants/*.ts):
fused-cli grant plan checkout-backend --json
fused-cli grant apply checkout-backend --json
```

Plan output contains the complete Fused change summary. A saved receipt is
bound to the exact config content and normalized Fused URL. Apply validates
every selected config before its first remote mutation and rejects stale,
unbound, or cross-Fused receipts.

CLI-managed config files and receipts are replaced atomically. Existing file
permissions are preserved, and structured content is validated before it
replaces the previous file.

## Sync remote state

```bash
# Pull active workspace services from Engine into fused/services/<slug>.ts:
fused-cli service sync
fused-cli service sync stripe github
fused-cli service sync stripe@2026-08-01
fused-cli service sync --check --json

# Generate local static catalog types for Fused Apps or Execution Grants:
fused-cli app sync customer-brief
fused-cli grant sync checkout-backend --language typescript --types-out ./fused/generated/index.d.ts
```

`fused-cli service sync` is a non-destructive Engine-to-local pull. With no
positional arguments it pulls every active workspace service into
`fused/services/<slug>.ts`; passing one or more slugs or `<slug>@<version>`
selectors pulls only those active services (pinning `@<version>` preserves
unselected local sibling versions). Existing files keep locally authored fields
(spec `from`, `auth`, `security`, `headers`, `cache`, `after`, and
`deprecations`) while refreshing Engine-owned fields (`serviceId`,
`version`/`versions`, `ownerTeam`, `public`, `executionPolicy`, and
`connectionProfiles`). Colliding sanitized filenames receive a stable service-ID
suffix, local-only service files absent from Engine are never deleted, and
`--check` previews changes read-only without writing to disk.

`fused-cli app sync` scans static `fused.call("<service>:<operation>")` calls in
`fused/apps/*.ts` and generates targeted catalog types. `fused-cli grant sync`
fetches the authorized flat catalog either directly from an Execution Grant
(passing `<grant-name-or-id>`, zero static tokens, via
`GET /v1/grants/{grant}/catalog`) or via an Execution Token (`--token-env` /
`--token-stdin`, via `GET /v1/catalog`), and generates local TypeScript, Python,
or Go type definitions for `@fused/runtime`.

## Execution policy ownership

Execution policies live inside `export default service("<slug>", { executionPolicy: { ... } })`
(at the service level or on individual entries in `versions`). Engine enforces
pagination, quota, concurrency, and retry policies centrally on every execution
request.

```ts
import { service } from "@fused/services";

export default service("google-drive", {
  executionPolicy: {
    pagination: {
      version: 3,
      request: [
        {
          state: "cursor",
          target: { location: "query", name: "pageToken" },
          value_type: "string",
          apply: "all",
        },
      ],
      response: {
        items: { path: "$.files" },
        values: [
          {
            name: "next_cursor",
            source: { location: "body", path: "$.nextPageToken", value_type: "string" },
          },
        ],
      },
      continuation: [
        { kind: "token", state: "cursor", response_value: "next_cursor" },
      ],
      termination: {
        stop_on_empty_items: true,
        stop_on_missing_values: ["next_cursor"],
        repeated_value: "error",
      },
      limits: {
        max_pages: 100,
        max_items: 10000,
        max_bytes: 16777216,
        max_duration_ms: 120000,
      },
    },
  },
});
```

The policy always affects the local Fused. `executionPolicy.public: true`
also publishes it when the caller owns the service. Version policy overrides
the service-level default, while endpoint policy remains more specific.

Version 3 supports composed token, offset, page, RFC Link, next-URL,
conditional path, derived cursor, and GraphQL pagination strategies. Fused
validates origins, termination, repeated values, and hard limits, then returns
one aggregate document after the provider page loop succeeds. A `@fused/runtime`
caller may only lower the maximum page count for that call. Quota,
concurrency, and retry policies follow the same Fused-owned boundary;
runtime clients make one logical Fused request.

See the bundled `fused-config`, `fused-workspace`, `fused-unified-app`,
`fused-grant`, and `fused-bucket` skills for task-specific guidance,
or use the [command reference](COMMANDS.md) for every plan/apply/sync flag.
