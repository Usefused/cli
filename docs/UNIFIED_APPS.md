# Fused Apps (`kind: unified_app`)

A Fused App is a TypeScript module hosted by Engine that defines reusable functions (`useFunction`) composing your workspace services via `fused.call(...)`. Credentials and caller access are assigned via Execution Grants, and app functions are invoked through the same `POST /v1/execute` and `/mcp` runtime surfaces as any physical service operation.

## 1. Scaffold a Fused App

```bash
fused-cli app init customer-brief --version 1.0.0 --owner-team team-crm --description "Summarize customer account and invoices"
```

This creates `fused/apps/customer-brief.ts`:

```ts
import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

export default app("customer-brief", { version: "1.0.0", ownerTeam: "team-crm" }, () => {
  const summarize = useFunction({
    description: "Find a customer in HubSpot and return recent Stripe invoices.",
    input: z.object({ email: z.string() }),
    output: z.object({ customerId: z.string(), invoiceCount: z.number() }),
    idempotency: "off",
    async execute(input, { fused }) {
      const contact = await fused.call("hubspot:getContact", { email: input.email });
      const invoices = await fused.call("stripe:listInvoices", { customer: contact.id });
      return { customerId: contact.id, invoiceCount: invoices.data.length };
    },
  });
  return { summarize };
});
```

Fused Apps contain no hardcoded credentials, buckets, or delivery wrappers. Omit `ownerTeam` for personal ownership, or set `ownerTeam: "<team-slug>"` so the owning team must approve any Execution Grant referencing the app. To redact or tokenize sensitive fields before responses leave Engine (on `/mcp` or across all transports), attach `after() { usePii(...); }` hooks on your TypeScript service modules (`fused/services/*.ts`; see [Config as code](CONFIG_AS_CODE.md)) or wrap return values with `usePii(...)`. Credential buckets and caller grants are enforced at runtime by the caller's Execution Grant and minted token.

Use `fused-cli find --app customer-brief` (press `Space` to multi-select) to discover workspace REST, MCP, A2A, and App operations and insert typed `fused.call(...)` invocations directly into `fused/apps/customer-brief.ts`, and run `fused-cli app sync customer-brief` to generate `fused/generated/index.d.ts` autocomplete types.

## 2. Plan and deploy

```bash
fused-cli app validate customer-brief
fused-cli app plan customer-brief --json
fused-cli app apply customer-brief --json
```

`app plan` compiles and validates the TypeScript source on Engine and saves a hash-bound receipt under `.fused/.state/`. `app apply` commits the immutable app version and reports its `app_family_id`, `app_id`, and the single runtime `execution_url` (`<engine-url>/v1/execute`). Default directory discovery scans `fused/apps/*.ts`.

## 3. Authorize and execute (privilege attenuation)

Create an Execution Grant authorizing **only** the Fused App function plus the target credential bucket declaratively via `fused-cli grant init` (`fused/grants/*.ts`, with optional OIDC workload trust rules `trust.github`, `trust.k8s`, `trust.gcp`, `trust.oidc`). Do **not** grant raw downstream service operations (`hubspot:getContact`, `stripe:listInvoices`) to the caller's Grant—internal `fused.call(...)` invocations stay private to the compiled app manifest:

```bash
fused-cli grant init brief-caller \
  --bucket default \
  --allow customer-brief:summarize \
  --json
fused-cli grant plan brief-caller --json
fused-cli grant apply brief-caller --json
```

If `customer-brief` declares `ownerTeam: "team-crm"`, an active member of `team-crm` approves the Grant before tokens can be minted:

```bash
fused-cli grant approve brief-caller --app customer-brief --reason "approved caller scope" --json
```

Mint a short-lived revocable opaque local dev token (`fused-tok-...`) directly to stdout (no files written; pass `--static --name <label>` only when break-glass static tokens are explicitly enabled on the Grant) and call the function over HTTP:

```bash
export FUSED_TOKEN="$(fused-cli grant mint brief-caller)"
curl -X POST "$FUSED_ENGINE_URL/v1/execute" \
  -H "Authorization: Bearer $FUSED_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"operation":"customer-brief:summarize","input":{"email":"jane@example.com"}}'
```

Or use `@fused/runtime` with OIDC workload identity (`auth: oidc({ grant })`) and zero-secret catalog type generation via `fused-cli grant sync`:

```bash
fused-cli app runtime-client --out ./vendor
fused-cli grant sync brief-caller --language typescript --types-out ./fused/generated/index.d.ts
```

```ts
import { createFused, oidc } from "@fused/runtime";

const fused = createFused({
  engineUrl: process.env.FUSED_ENGINE_URL!,
  auth: oidc({ grant: "brief-caller" }),
});

const summary = await fused.call("customer-brief:summarize", { email: "jane@example.com" });
if (summary.status === "action_required") {
  console.log("Authorize user:", summary.actionRequired.authorizeUrl);
} else if (summary.status === "completed") {
  console.log(summary.output);
}
```

`fused.call(...)` returns a discriminated `ExecutionReceipt` (`status: "completed" | "action_required" | "failed"`) with execution status, `output`, `actionRequired`, `executionId`, and `readHandle`; operators inspect Grant/Bucket/Token attribution, Engine vs. Provider latency, and `execution.payload.read`-gated payloads via `fused-cli logs <execution-id> [--full]` or the **Activity** / **Grant Analytics** Execution Receipt drawer. Inside a Fused App, call primary service operations as `<service>:<op>`, MCP operations as `<service>/mcp:<op>`, and A2A actions as `<service>/a2a:<action>`.

See the bundled `fused-grant` skill and [Config as code](CONFIG_AS_CODE.md) for declarative `fused/grants/*.ts`, OIDC provider registration, team approvals, multi-replica quotas (`FUSED_TOKEN_QUOTAS`), and programmatic agent token narrowing (`fused.auth.mint` / `fused.tokens.createSubstitute`).

## 4. Inspect and deactivate versions

```bash
fused-cli app list
fused-cli app versions list customer-brief
fused-cli app show customer-brief@1.0.0
fused-cli app deactivate customer-brief@1.0.0
```

Each source change requires a new immutable SemVer `version`. Deactivation permanently disables one exact immutable version (`name@version` or version UUID).
