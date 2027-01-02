---
name: fused-unified-app
description: "Build, configure, deploy, or call a Fused App (`kind: unified_app`). Use for `useFunction`, `fused.call`, `fused/apps/`, `ownerTeam`, `fused-cli app init`, `fused-cli app`, and authorizing functions via Execution Grants (`fused-cli grant init` / `fused-cli grant` / `fused/grants/*.ts`). For Grant management use fused-grant; for credential setup use fused-bucket."
---

# Fused Apps (`kind: unified_app`)

A Fused App is a TypeScript module hosted inside Fused Engine that defines
reusable functions (`useFunction`) composing workspace operations via
`fused.call(...)`, and runs through Engine's single `POST /v1/execute` and
`/mcp` surfaces. Credentials and caller access are assigned via Execution
Grants. Use `fused-cli app --help` to confirm the installed command surface.

## Create and deploy

Scaffold a starter TypeScript app at `fused/apps/<name>.ts` (pass optional `--owner-team <team-slug>` to emit `ownerTeam` directly in `export default app(...)`):

```sh
fused-cli app init customer-brief --version 1.0.0 --owner-team team-crm --description "Summarize customer account and invoices"
```

Example source (`fused/apps/customer-brief.ts`):

```ts
import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

export default app("customer-brief", { version: "1.0.0" }, () => {
  const summarize = useFunction({
    description: "Find a customer in CRM and return recent invoices.",
    input: z.object({ email: z.string() }),
    output: z.object({ customerId: z.string() }),
    idempotency: "off",
    async execute(input, { fused }) {
      const customer = await fused.call("crm:getCustomer", { email: input.email });
      return { customerId: customer.id };
    },
  });
  return { summarize };
});
```

Discover workspace service operations (primary `<service>:<op>`, MCP `<service>/mcp:<op>`, and A2A `<service>/a2a:<action>`) and deployed Fused App functions interactively (`fused-cli find --app customer-brief [--fn summarize]`, pressing `Space` to multi-select and insert typed calls while syncing `fused/generated/index.d.ts`), or run `fused-cli app sync` directly to regenerate IDE autocomplete types for `@fused/unified-app` (`fused.call(...)`):

```sh
fused-cli find --app customer-brief
fused-cli app sync fused/apps/customer-brief.ts
fused-cli app sync --operation crm:getCustomer --operation github/mcp:get_me --operation dispute-agent/a2a:sendMessage
```

Validate, plan, and apply:

```sh
fused-cli app validate customer-brief
fused-cli app plan customer-brief --json
fused-cli app apply customer-brief --json
```

Engine compiles the TypeScript source during `app plan` and commits the immutable
app version on `app apply`, returning `app_family_id`, `app_id`, and
`execution_url` (`<engine-url>/v1/execute`). Every source change requires a new
immutable SemVer `version`. Set `ownerTeam: "<team-slug>"` in the `app(...)`
options object when a workspace team owns the Fused App and must approve
Execution Grants referencing it (see the `fused-grant` skill). Do not hardcode
buckets, credentials, or delivery wrappers in Fused App source files.

## Authorize and execute (privilege attenuation)

Scaffold, plan, and apply an Execution Grant (`fused-cli grant init` / `fused/grants/*.ts`, with optional OIDC workload trust rules) granting
**only** the Fused App function plus the target credential bucket. Do
**not** grant raw downstream service operations (such as `crm:getCustomer`) to
the caller's Grant—internal `fused.call(...)` invocations stay private to the
compiled Fused App manifest:

```sh
fused-cli grant init brief-caller \
  --bucket default \
  --allow customer-brief:summarize \
  --json
fused-cli grant plan brief-caller --json
fused-cli grant apply brief-caller --json
```

If the Fused App sets `ownerTeam: "<team-slug>"`, an active member of that
team must approve the Grant (`fused-cli grant approve brief-caller --app
customer-brief`) before tokens can be minted. Mint short-lived revocable opaque
tokens (`fused-tok-...`) for local development with
`fused-cli grant mint brief-caller` (or pass `--static --name <label>` only
when break-glass static tokens are explicitly enabled on the Grant).

Generate typed local catalog declarations for `@fused/runtime` directly from the
Grant with zero static tokens, and materialize the zero-dependency HTTP runtime
package:

```sh
fused-cli grant sync brief-caller --language typescript --types-out ./fused/generated/index.d.ts
fused-cli app runtime-client --out ./vendor
```

Use `@fused/runtime` with `auth: oidc({ grant: "brief-caller" })` in production
and `cliDevAuth({ grant: "brief-caller" })` in local dev. `fused.call(...)` returns a discriminated `ExecutionReceipt`
(`status: "completed" | "action_required" | "failed"`) with status, `output`,
`actionRequired`, `executionId`, and `readHandle`; operators inspect Grant/Bucket/Token
attribution, Engine vs. Provider latency, and `execution.payload.read`-gated payloads via
`fused-cli logs <execution-id> [--full]` or the **Activity** / **Grant Analytics** Execution Receipt drawer. See the `fused-grant` skill for
declarative `fused/grants/*.ts`, OIDC provider setup, owning-team approvals,
multi-replica quotas (`FUSED_TOKEN_QUOTAS`), and programmatic agent token
narrowing.

## Inspect and deactivate versions

```sh
fused-cli app list --json
fused-cli app versions list customer-brief --json
fused-cli app show customer-brief@1.0.0 --json
fused-cli app deactivate customer-brief@1.0.0 --json
```

Exact version inspection and deactivation require `name@version` or an immutable
version UUID; floating names are rejected locally.

## Permissions and team access

Creating and applying a Fused App requires `app.unified_app.create` or
`app.unified_app.manage` as appropriate, plus `service.consume` for referenced
services. Reading an app requires `app.unified_app.read`. Check
`fused-cli workspace team eligible-owners`, `workspace team build-access`, and
`workspace team access app` when ownership or access is unclear. Follow
`fused-cli`'s `reference/access-management.md` for the exact resource and
missing permission reported by a denial. Never self-grant access.
