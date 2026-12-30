---
name: fused-grant
description: "Scaffold, create, configure, approve, mint, and export Fused Execution Grants (OIDC workload identity minting and break-glass static tokens) via fused-cli grant init, fused-cli grant, or fused/grants/*.ts. Trigger on 'grant', 'grant init', 'execution token', 'OIDC minting', 'static token', 'grant export', 'grant approve', 'trust.github', 'trust.k8s', 'fused/grants', or 'ownerTeam'."
---

# Execution Grants (`kind: grant`)

An Execution Grant is a durable permission boundary inside Fused Engine that
declares target buckets, explicit operation/event allowlists, transport planes
(`runtime`, `mcp`, `webhooks`), TTL/quota bounds, and OIDC workload trust rules
without storing raw provider secrets. Use `fused-cli grant --help` to confirm
the installed command surface.

## Mental model

- **Zero secrets in Grants**: Grants live safely in Git (`fused/grants/*.ts`)
  and Engine control-plane APIs without embedding bearer secrets or provider
  keys.
- **Short-lived OIDC JWTs by default**: Production workloads exchange verified
  OIDC identity tokens at `POST /v1/tokens/exchange` for short-lived Ed25519
  runtime JWTs. Developers mint local short-lived JWTs with
  `fused-cli grant mint <grant>` when `allowDeveloperMint: true`.
- **Opt-in break-glass static tokens**: Static opaque secrets
  (`fused-cli grant mint <grant> --static --name <label>`) require
  `allowStaticTokens: true` on the Grant and are unconditionally forbidden when
  `actorMode: "required"`.
- **Engine UI and control-plane transport**: Manage Grants, OIDC providers,
  approvals, and static tokens in the Engine UI at `/integrations/grants` (and
  `/integrations/grants/:id` for one Grant's tabs). All control-plane reads
  (`grant list`, `grant get`, `grant tokens`, `grant approvals`, `grant provider
  list|get`) query Engine GraphQL at `/engine/graphql`; only
  `GET /v1/grants/{grant}/catalog` (used by `fused-cli grant sync`) is a REST
  `GET` endpoint. Control-plane mutations use REST `/v1/grants/...` and
  `/v1/oidc-providers/...`.

## Create a Grant (CLI or declarative `.ts`)

### Quick CLI creation

```sh
fused-cli grant create checkout-backend \
  --bucket prod-billing \
  --allow acme-billing:getInvoice \
  --transport runtime,mcp \
  --allow-developer-mint \
  --json
```

Pass `--allow-static-tokens` only when a legacy caller needs break-glass static
tokens.

### Declarative TypeScript (`fused/grants/<name>.ts`)

Scaffold a starter Execution Grant at `fused/grants/<grant-name>.ts` without overwriting existing files (defaults to `--bucket default`, `--allow-developer-mint=true`, and commented `trust.github(...)` / `trust.k8s(...)` examples ready to uncomment):

```sh
fused-cli grant init checkout-backend \
  --bucket prod-billing \
  --allow acme-billing:getInvoice,billing-ops:refundInvoice \
  --owner-team checkout-devs \
  --can-delegate \
  --json
```

Pass `--allow-static-tokens` only when break-glass static tokens are explicitly needed, or `--allow-developer-mint=false` to disable local developer minting.

Import `{ grant, trust } from "@fused/runtime"` and declare OIDC trust with
`trust.github`, `trust.k8s`, `trust.gcp`, or generic `trust.oidc`:

```ts
import { grant, trust } from "@fused/runtime";

export default grant("checkout-backend", {
  bucket: "prod-billing",
  ownerTeam: "checkout-devs",
  allow: [
    "acme-billing:getInvoice",
    "billing-ops:refundInvoice",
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
      name: "custom-okta",
      provider: "okta-workloads",
      claims: { sub: "svc-checkout" },
      claimRules: [
        { claim: "groups", op: "contains", value: "eng-payments" },
      ],
    }),
  ],
});
```

Validate, plan, and apply Grant configs by short name or across `fused/grants/`
(after applying any referenced Services and Fused Apps):

```sh
fused-cli grant validate checkout-backend
fused-cli grant plan checkout-backend --json
fused-cli grant apply checkout-backend --json

# Or omit the target name to process every Grant under fused/grants/:
fused-cli grant validate
fused-cli grant plan --json
fused-cli grant apply --json
```

### Export an existing CLI or UI Grant

Convert any live Grant into declarative TypeScript (`fused/grants/<name>.ts`)
or shell-safely quoted CLI commands (`grant create` + `grant bind-oidc`):

```sh
fused-cli grant export checkout-backend --format ts --out fused/grants/checkout-backend.ts
fused-cli grant export checkout-backend --format cli
```

## OIDC providers and trust bindings

Register and dry-run verify workload or actor OIDC issuers before attaching
trust bindings:

```sh
# Built-in presets for GitHub Actions and Google Cloud:
fused-cli grant provider add github-actions --preset github-actions --json
fused-cli grant provider add gcp --preset gcp --json

# Custom cluster or enterprise IdP:
fused-cli grant provider add k8s-prod \
  --issuer https://oidc.acme.internal \
  --jwks-uri https://oidc.acme.internal/jwks \
  --usage workload \
  --network-policy pinned_ca_private \
  --ca-bundle-file ./cluster-ca.pem \
  --json

# SSRF-safe JWKS verification dry-run:
fused-cli grant provider test k8s-prod --json

# Imperatively bind a provider to an existing Grant:
fused-cli grant bind-oidc checkout-backend \
  --name ci-deploy \
  --provider github-actions \
  --claim repository_owner_id=12345678 \
  --claim repository=acme-corp/checkout-api \
  --json
```

## Team-owned service and Fused App approvals

Declare owning teams directly in `fused/services/*.ts` (`ownerTeam: "team-slug"`)
and `fused/apps/*.ts` (`ownerTeam: "team-slug"`). Any Grant referencing a
team-owned service or Fused App (directly or transitively) requires
approval from an active member of each owning team.

```sh
# Inspect pending approval gates and staged widening change requests:
fused-cli grant approvals checkout-backend --json

# Approve or reject gates owned by your team:
fused-cli grant approve checkout-backend --service acme-billing --reason "reviewed scope" --json
fused-cli grant approve checkout-backend --app billing-ops --json
fused-cli grant approve checkout-backend --team team-billing --change-request <change-request-id> --json
fused-cli grant reject checkout-backend --team team-billing --reason "scope too broad" --json

# Instant-kill withdrawal (bumps grant_rev; terminates minted JWTs, static tokens, and live /mcp or SSE sessions immediately):
fused-cli grant revoke-approval checkout-backend --service acme-billing --reason "incident containment" --json
```

Widening an already-approved Grant returns HTTP `202` (`pending_approval`) and
stages a change request so active workloads keep running without downtime until
all required owning teams approve.

## Minting, reusing static token configs, and catalog sync

```sh
# 1. Local dev short-lived Ed25519 JWT (stdout only, zero files written; --json matches cliDevAuth()):
fused-cli grant mint checkout-backend --json

# 2. Break-glass static token (requires allowStaticTokens: true and actorMode != "required"):
fused-cli grant mint checkout-backend --static --name ci-break-glass --expires-in 24h --json

# 3. Inspect active, expired, & revoked static tokens and copy each token's exact reusable mint command:
fused-cli grant tokens checkout-backend

# 4. Revoke one static token (and cascade any derived substitutes):
fused-cli grant revoke-token <token-id> --json

# 5. Generate typed catalog definitions directly from a Grant with zero static tokens (REST GET /v1/grants/{grant}/catalog):
fused-cli grant sync checkout-backend --language typescript --types-out ./fused/generated/index.d.ts
fused-cli grant sync checkout-backend --language python --types-out ./fused/generated/fused_catalog.pyi
fused-cli grant sync checkout-backend --language go --go-package fusedcatalog --types-out ./fused/generated/fused_catalog_gen.go
```

In human output, both `fused-cli grant mint <grant> --static` and
`fused-cli grant tokens <grant>` print a shell-safely quoted `Reuse command:`
(`fused-cli grant mint '<grant>' --static ...`) for every root static token
(active, expired, or revoked) so you can recreate or rotate a token with the
exact same saved scope and limits without reconstructing flags by hand.

## Runtime SDK usage and task-scoped agent tokens

Use `@fused/runtime` with `oidc({ grant })` so production workloads exchange
ambient OIDC identities automatically (Kubernetes service accounts, GitHub
Actions, GCP metadata, AWS Web Identity) and local development falls back to
`cliDevAuth()`. Mint task-scoped narrowed tokens for an Agent's MCP client
programmatically in your orchestrator (never via CLI):

```ts
import { createFused, oidc } from "@fused/runtime";

const fused = createFused({
  engineUrl: process.env.FUSED_ENGINE_URL!,
  auth: oidc({ grant: "checkout-backend" }),
});

// Direct operation call:
const invoice = await fused.call("acme-billing:getInvoice", { id: "inv_123" });

// Option A (preferred): mint a task-scoped JWT for an Agent's MCP client via OIDC narrowing:
const mcpToken = await fused.auth.mint({
  allow: ["acme-billing:getInvoice"],
  transports: ["mcp"],
  actorToken: endUserIdToken,
  expiresIn: 300,
});

// Option B: derive a depth-1 narrowed substitute from a delegable parent token:
const subToken = await fused.tokens.createSubstitute({
  name: "triage-agent",
  allow: ["acme-billing:getInvoice"],
  transports: ["mcp"],
  expiresIn: 300,
});
```

## Permissions and team access

- Managing Execution Grants, OIDC bindings, and static tokens requires
  `token.manage` plus `bucket.use` for bound outbound buckets (and
  `bucket.webhooks.subscribe` when binding webhook buckets/events).
- Listing or exporting Grants and inspecting static token metadata requires
  `token.read` (or ownership / approving-team membership for Grant visibility).
- Managing workspace OIDC providers or team RBAC requires `access.manage`
  (`access.read` to inspect).
- Approving, rejecting, or revoking team gates on a Grant requires active
  membership in the approving team for that service or Fused App.

If Engine denies a command, stop the blocked action, preserve local Grant files
or plans, report the exact missing permission and resource named by Engine, and
follow `fused-cli`'s `reference/access-management.md` to suggest the narrowest
command for an authorised administrator. Never self-grant permissions, switch
credentials, or widen scopes to work around a denial.
