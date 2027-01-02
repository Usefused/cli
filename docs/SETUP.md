# CLI setup and operation

This guide covers Fused authentication, configuration precedence, safe
automation, and the operational commands intentionally omitted from the main
README.

<a id="connect-to-an-engine"></a>

## Connect to a Fused deployment

The CLI needs a Fused deployment URL and credential. A small workspace can use its
`FUSED_LICENSE_KEY` as the bootstrap Owner credential. Workspaces with multiple
people should use individually attributable CLI credentials.

```bash
fused-cli --engine-url "http://localhost:8081" login
```

The browser flow creates the resulting `fsk_` key locally; Fused stores
only its hash and binds it to the authenticated subject. Use `--no-browser` to
print the approval URL for an interactive remote session. `login --no-input`
is valid because browser approval does not require terminal input; combine it
with `--no-browser` to print the URL for approval elsewhere. Unattended
automation should use `--key`, `FUSED_API_KEY`, or `FUSED_LICENSE_KEY`.

Inspect or revoke the saved login without revealing its credential:

```bash
fused-cli whoami
fused-cli logout
```

`logout` removes the saved credential and expiry metadata while preserving the
Fused URL. It does not unset credential environment variables.

You can also configure values directly:

```bash
fused-cli config set engine-url http://localhost:8081
fused-cli config set api-key "$FUSED_API_KEY"
fused-cli config list
fused-cli service list
```

If you do not have a Fused deployment yet, use a release from the
[Fused repository](https://github.com/Usefused/engine/releases).

## Configuration precedence

The CLI resolves configuration in this order:

1. Command-line flags: `--key` and `--engine-url`.
2. Saved login/config values.
3. `FUSED_API_KEY`.
4. `FUSED_LICENSE_KEY`.

A saved login wins over ambient credential variables so the attributable user
identity remains active after login.

## Automation-safe execution

Fused requests time out after one minute by default. Reviewed spec imports
(via `service plan` / `service apply`) and `service import apply` requests use a
20-minute default because large contracts can require longer bounded parser and
persistence work. Override either default
with `--timeout`; use `--request-id` for an audit correlation ID. SIGINT and
SIGTERM cancel outstanding requests.

Use `--no-input` in scripts and agent runs. `CI=true` enables the same
non-interactive behaviour and disables release update checks;
`FUSED_NO_UPDATE_CHECK=1` disables only the update check.

Agent-readable commands expose `--json`, including reads, plans, Fused App
init/apply, Execution Grant and OIDC provider commands (`grant init|validate|plan|apply|list|show|mint|approve|reject|revoke|delete|provider|sync`),
`service sync`, `app sync`, `logs`, and per-operation team access commands. Paginated
output contains `items`, `total`, `limit`, and `offset`. A command using `--json`
writes a structured error to stderr on failure and exits non-zero.

## Credentials and buckets

```bash
fused-cli bucket list
fused-cli connect github
```

Use `fused-cli service show --registry <slug> --json` to inspect a service's available
authentication schemes before setting credentials. OAuth/OIDC app
credentials use `fused-cli connect <slug> --bucket <bucket> --type
oauth|oidc --auth-name <scheme>` with one optional
`"client_id=..., client_secret=..."` argument. They remain
separate from connected-user tokens and workspace configuration.

## Teams, people, and shared access

Solo workspaces do not need RBAC setup. Organisation workspaces can inspect and
manage people, ownership, and access with:

```bash
fused-cli workspace team list
fused-cli workspace user list
fused-cli workspace team eligible-owners
fused-cli workspace access bucket grant company-credentials
fused-cli workspace team access operation list --team platform
fused-cli workspace team access operation grant platform billing rest:POST:/v1/charges
```

Workspace services (`fused/services/*.ts`), Fused Apps (`fused/apps/*.ts`),
and Execution Grants (`fused/grants/*.ts`) belong to the authenticated person by
default. Declare team ownership directly in source using `ownerTeam: "<team-slug>"`
(scaffolded via `fused-cli service init <name> --owner-team <team-slug>`,
`fused-cli app init <name> --owner-team <team-slug>`, or `fused-cli grant init
<name> --owner-team <team-slug>`). Any Execution Grant referencing a team-owned service or
Fused App requires approval from an active member of each owning team before
tokens can be minted (`fused-cli grant show <grant> --approvals`, `fused-cli grant approve|reject`, and `fused-cli grant revoke <grant> --approval`).
Workspace-wide use is separate from ownership and does not grant secret,
configuration, or Execution Grant management.

See the [command reference](COMMANDS.md), [config as code](CONFIG_AS_CODE.md),
and the bundled `fused-grant` and `fused-cli` skills for the complete team, user,
bucket, secret, connect, Execution Grant, and access command surface.
