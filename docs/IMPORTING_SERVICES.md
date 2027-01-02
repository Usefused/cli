# Importing services

There are two ways to onboard a service into Fused:

1. **Machine-readable specifications** (OpenAPI 3, Swagger 2, Google Discovery,
   AsyncAPI, Postman Collection, GraphQL SDL, A2A Agent Card, or MCP): author a
   TypeScript service module under `fused/services/*.ts` using
   `fused-cli service init`, then review and apply it with `fused-cli service plan`
   and `fused-cli service apply`.
2. **API documentation sites** (no machine-readable spec available): crawl and
   review documentation pages with `fused-cli service import discover`, then
   commit the reviewed plan with `fused-cli service import apply`.

## TypeScript service module onboarding (`service init` + `service plan|apply`)

```bash
fused-cli service init acme-billing \
  --openapi fused/specs/acme-billing.yaml \
  --a2a fused/specs/acme-billing-agent.json \
  --auth oauth2 \
  --owner-team team-billing

fused-cli service validate acme-billing
fused-cli service plan acme-billing
fused-cli service apply acme-billing
```

`service plan` validates local spec paths and compiles static `auth`, `security`,
and `headers` overlays into ImportOverlay v2 JSON without mutating Registry or
Engine. `service apply` imports the primary contract first, attaches declared
`a2a`/`mcp` surfaces onto the exact Registry version returned, and activates the
service in your workspace. For auth-gated or OAuth remote MCP servers and A2A
agents, set `discovery: { skip: true }` in `fused/services/<name>.ts` to
register the endpoint without credentials at definition time (or
`discovery: { secret: "<secret-name>", bucket?: "<bucket>" }` for authenticated
static discovery), then sync bucket-scoped MCP catalogs in Engine. Imported MCP
operations are always addressed as `<service>/mcp:<operation>` (zero `mcp_`
prefixing) and A2A actions as `<service>/a2a:<action>`. See [Config as code](CONFIG_AS_CODE.md) and the
bundled `fused-workspace` skill for `service(...)`, `ownerTeam`, `usePii(...)`,
and `cache`.

## Importing from API documentation (`service import`)

When a provider only exposes HTML documentation pages instead of a specification
file, use `service import discover` to crawl admitted documentation pages,
select exact operations, review optional `x-fused-*` proposals, and produce a
reviewable import plan receipt:

```bash
# Interactive docs crawl: select operations, then review in the browser.
fused-cli service import discover \
  --url https://docs.example.com/api \
  --name "Docs API" \
  --slug docs-api \
  --version 1.0

# Commit the reviewed plan receipt.
fused-cli service import apply
```

In an interactive terminal, `service import discover` shows the operation
selector, opens Fused's browser review when the draft is ready, and waits while
the browser submits the review. Pass `--no-browser` to print the same review URL
and wait without opening it, which is useful over SSH or when the browser is on
another device.

For flag-driven automation, use global `--no-input` (or `CI=true`) and pass
`--all` or repeat `--select METHOD:/path`. Also repeat `--accept-proposal <id>`
for the exact optional enrichments to accept, or pass `--reject-enrichment`.
This path makes decisions through typed CLI actions and neither opens nor waits
for browser review.

On `plan_ready`, `service import discover` stops without mutating Registry and
atomically writes `.fused/.state/import.plan.json` (including with `--json`).
Use `--receipt-out <path>` when several plans must remain available, then apply
with `fused-cli service import apply --receipt <path>`. With no `--receipt`,
`fused-cli service import apply` reads `.fused/.state/import.plan.json`.

Resume an interrupted session with:

```bash
fused-cli service import discover --session <session-id>
```

A `--no-input` resume still needs explicit selection and enrichment flags for
any decisions the session has not passed. Resume reloads Registry's
authoritative snapshot and rejects new service identity, crawl, or worker
inputs.

Pass `--overlay <local-json-file>` to `service import discover` to attach a
local JSON Fused overlay for Registry-owned validation and canonicalization.
Registry returns one combined `review_hash` that authorizes apply. For direct
apply without a receipt file, pass both `--plan-id` and `--review-hash`.

## Timeouts and recovery (`service import status`)

Spec imports (`service plan` / `service apply`) and `service import apply` allow
20 minutes by default for large reviewed contracts. Use `--timeout 30m` when the
deployment needs a larger bound.

If `service import apply` times out or loses its response, its outcome is
unknown because Registry may have committed before the proxy lost the response.
Do not replay the same receipt blindly. Check the durable operation ledger with:

```bash
fused-cli service import status <operation-id>
```

Reapplying the exact `plan_id` and `review_hash` is idempotent and returns the
stored committed result instead of mutating Registry again. Pass `--json` to
`service import apply` when automation needs the validated committed proof,
including operation, service, version, revision, action, and commit state.

Registry publication and workspace activation are two phases of composite apply.
If publication commits but activation fails, the CLI exits non-zero with
`phase=workspace_activation` and `commit_state=committed`. The service already
exists: do not repeat the import. Run the reported
`fused-cli service add ... --service-id ... --version ...` command to activate
that exact immutable version in the workspace.

## Diagnostics, execution compatibility, and identity

Registry applies safe documentation corrections by default and emits structured
diagnostics (`diagnostics[].correction`) distinguishing completed repairs
(`repaired`) from unspecified schemas (`incomplete`). Original source artifacts
remain unchanged; the reviewed adapter version pins the effective contract used
by both plan and apply.

Every imported service version carries an execution-contract envelope
(`contract_version` and `required_capabilities`). Registry publication and
Engine snapshot materialization fail closed if the target Fused deployment
cannot execute the contract.

`--slug` is required and resolves within the caller's Registry account. A
matching slug updates that service; an unknown slug creates it. Importing the
same provider version creates a new internal revision, while a different
provider version creates that version.

See the [command reference](COMMANDS.md), [config as code](CONFIG_AS_CODE.md),
and the bundled `fused-workspace`, `fused-config`, and `fused-grant` skills for
every flag, receipt option, and Grant authorization rule.
