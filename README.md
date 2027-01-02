# <img src=".github/readme/cli.svg" width="30" height="30" alt=""> Fused CLI

**Fused - Connect Your APIs Once, Use Everywhere**

Bring internal, partner, and third-party APIs into Fused. Use the CLI to onboard TypeScript service modules, connect services, manage Execution Grants (OIDC workload identity minting and opt-in break-glass static tokens), generate typed local catalog definitions, and deploy Fused Apps.

[Install](#install) · [Get started](#get-started) · [Coding agent setup](#use-with-your-coding-agent) · [Command reference](docs/COMMANDS.md)

## Install

**macOS and Linux**

```bash
curl -fsSL https://raw.githubusercontent.com/Usefused/cli/main/install.sh | bash
```

**Windows PowerShell**

```powershell
irm https://raw.githubusercontent.com/Usefused/cli/main/install.ps1 | iex
```

Run `fused-cli --version` to check your installation. You can also download a [release binary](https://github.com/Usefused/cli/releases) or review the [shell installer](install.sh) and [PowerShell installer](install.ps1).

<a id="connect-to-an-engine"></a>

## Get started

Connect your services once in Fused Engine, declare or create an Execution Grant, and call every authorized operation through one unified HTTP runtime (`POST /v1/execute`) or MCP endpoint (`/mcp`).

### 1. Sign in to your Engine

Use your team’s Engine URL or `http://localhost:8081` for a local deployment. Login opens your browser. Check the active account with `whoami`.

```bash
fused-cli --engine-url https://your-engine.example.com login
fused-cli whoami
```

### 2. Find, enable, and connect your services

Activate existing Registry services and store credentials in a bucket:

```bash
fused-cli service add hubspot stripe
fused-cli connect hubspot
fused-cli connect stripe
```

Choose an authentication method at the prompt. By default, Fused stores credentials in the `default` bucket. Use `--bucket` to select a different one. See [credentials and buckets](docs/SETUP.md#credentials-and-buckets) for named secrets, certificates, and unattended setup.

To onboard your own API contracts and publish reusable defaults (including `ownerTeam`, `retry`, `timeout`, and `cache(ttl, { stale, clearedBy })`), scaffold a TypeScript service module under `fused/services/`:

```bash
fused-cli service init acme-billing --openapi fused/specs/acme-billing.yaml --owner-team team-billing
fused-cli service plan acme-billing
fused-cli service apply acme-billing
```

### 3. Create an Execution Grant, mint tokens, and sync typed definitions

Browse available `<service>:<operation>`, `<service>/mcp:<operation>`, `<service>/a2a:<action>`, and `<app>:<function>` IDs interactively with `fused-cli find` (press `Space` to multi-select and pass `--grant <name>` or `--app <name>` to write selections directly into your TypeScript source and sync `.types`), scaffold a declarative Execution Grant at `fused/grants/<grant-name>.ts`, bind a credential bucket and explicit operation allowlist, and apply it:

```bash
fused-cli find
fused-cli grant init billing-worker \
  --bucket default \
  --allow hubspot:getContact \
  --allow stripe:listInvoices
fused-cli grant plan billing-worker
fused-cli grant apply billing-worker
```

Generate typed local catalog declarations for `@fused/runtime` (TypeScript, Python, or Go) directly from the Grant with zero static secrets, mint a short-lived revocable opaque local dev token `fused-tok-...` (or pass `--static --name <label>` when break-glass static tokens are enabled on the Grant), and inspect execution attribution or permission-gated payloads with `fused-cli logs`:

```bash
fused-cli grant sync billing-worker --language typescript
fused-cli grant mint billing-worker
fused-cli app runtime-client --out ./vendor
fused-cli logs <execution-id> [--full]
```

### 4. Author and deploy a Fused App (optional)

When you want reusable multi-step orchestration hosted inside Fused Engine, scaffold a TypeScript Fused App at `fused/apps/<app-name>.ts` (pass `--owner-team <team-slug>` when a team owns the app and must approve Grants referencing it):

```bash
fused-cli app init customer-brief --owner-team team-crm
fused-cli app plan customer-brief
fused-cli app apply customer-brief
fused-cli app list
fused-cli app show customer-brief@1.0.0
```

Fused Apps never hardcode credentials or buckets—credentials and caller access are assigned via Execution Grants (`fused-cli grant init` / `fused/grants/*.ts`). Authorize callers by granting only the app function (`--allow customer-brief:run`) plus a credential bucket; internal `fused.call(...)` operations remain private to the compiled app. See [Fused Apps](docs/UNIFIED_APPS.md) and [configuration and deployment](docs/CONFIG_AS_CODE.md).

### 5. Team ownership and per-operation access

Declare `ownerTeam` directly in `fused/services/*.ts` (`fused-cli service init --owner-team <team-slug>`), `fused/apps/*.ts` (`fused-cli app init --owner-team <team-slug>`), and `fused/grants/*.ts` (`fused-cli grant init --owner-team <team-slug>`) so owning teams review and approve Grants targeting their resources (`fused-cli grant show <grant> --approvals`, `fused-cli grant approve`, `fused-cli grant reject`, `fused-cli grant revoke <grant> --approval`). For narrow least-privilege delegation to a single provider operation without granting service-wide access, manage Stage 1 per-operation team grants:

```bash
fused-cli workspace team access operation grant platform billing rest:POST:/v1/charges
fused-cli workspace team access operation list --team platform
fused-cli workspace team access operation impact <grant-id>
fused-cli workspace team access operation revoke <grant-id>
```

## Use with your coding agent

Install the Fused skills in your project:

```bash
fused-cli skill install --for codex
```

Supported agents include Codex, Claude Code, Cursor, Windsurf, and Antigravity. Run `fused-cli skill install --help` for installation options.

## Delete or deprecate a Registry service

`service remove` removes a service from your workspace. Registry deletion affects every version and consumer of a service you own. Inspect its lifecycle before deleting it:

```bash
fused-cli service registry lifecycle <service> --json
fused-cli service registry delete <service> --yes
```

To deprecate now and delete later, schedule a date. You can change the deadline by repeating the command or cancel before deletion:

```bash
fused-cli service registry deprecate <service> --delete-at 2027-01-01T00:00:00Z --yes
fused-cli service registry cancel-deletion <service>
```

Registry mutations require ownership and Engine `service.manage` permission. Commands accept an owned slug, `@provider/slug`, or UUID. After deletion, use the UUID to inspect lifecycle history. Consumers reconcile through their Engines when online. The separate `service deprecate --at` command is advisory.

## Documentation and help

| Guide | Use it to |
| --- | --- |
| [Setup](docs/SETUP.md) | Configure sign-in, team access, credentials, or CI. |
| [API imports](docs/IMPORTING_SERVICES.md) | Import specifications or discover APIs from documentation. |
| [Configuration and deployment](docs/CONFIG_AS_CODE.md) | Review, version, and publish workspace services, Fused Apps, and Execution Grants. |
| [Fused Apps](docs/UNIFIED_APPS.md) | Write and deploy hosted TypeScript apps that compose your services. |
| [Command reference](docs/COMMANDS.md) | Look up commands, flags, and automation options. |

Use `fused-cli --help` for commands, `fused-cli <command> --help` for flags, or `fused-cli --readme` to read this guide in your terminal.
