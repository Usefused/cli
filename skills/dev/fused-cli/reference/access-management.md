# Access management

Use these commands for workspace RBAC and workspace-wide resource sharing. They
call the Engine immediately; they do not edit `fused/` files. Mutations are
idempotent, and the CLI emits an applied-change OTEL audit event only when the
Engine reports that state changed.

## Contents

- [Permission model](#permission-model)
- [Permissions by process](#permissions-by-process)
- [Choose the credential](#choose-the-credential)
- [Discover IDs before mutating](#discover-ids-before-mutating)
- [Manage people and membership](#manage-people-and-membership)
- [Manage team access](#manage-team-access)
- [Share a resource across the workspace](#share-a-resource-across-the-workspace)
- [Choose an owner for services, Fused Apps, and Execution Grants](#choose-an-owner-for-services-fused-apps-and-execution-grants)
- [When permission is denied](#when-permission-is-denied)

## Permission model

Built-in workspace roles are broad defaults:

- Owner has every permission.
- Admin has every operational permission except `account.manage` and
  `billing.manage`.
- Builder has `workspace.read`, `app.<type>.create`, `catalogue.read`,
  `account.read`, `billing.read`, and `notification.update`.
- Viewer has `workspace.read`, `catalogue.read`, `account.read`, and
  `billing.read`.

Resource roles add narrower access:

- Service `use` includes `service.read` and `service.consume`; `manage` also
  includes `service.manage`.
- Bucket `use` includes `bucket.read` and `bucket.use`; `manage` also includes
  `bucket.manage`, `bucket.values.read`, `credentials.metadata.read`,
  `credentials.manage`, `connection.read`, and `connection.manage`.
- Fused App roles are cumulative: `read`, `use`, then `manage` (scoped
  under `app.unified_app.*`).

Workspace service lists and searches are access-filtered. If a service is
absent, do not claim it is disabled until an authorised caller confirms that;
the current caller may simply lack `service.read` for it. Registry search is a
separate discovery surface: it returns owned private services plus visible
public services, requires `catalogue.read`, and does not grant workspace
activation or consumption rights. Registry service list --registry currently returns at
most 20 ranked matches and has no next-page flag.

## Permissions by process

| Process | Required permissions |
|---|---|
| Registry service list --registry | `catalogue.read` |
| Registry import | `catalogue.import`; import-session reads use `catalogue.read` |
| Workspace service list/search | `service.read` for each returned service |
| Workspace service plan | `workspace.read` and `service.manage` for every changed service; `bucket.manage` for bucket changes |
| Workspace service apply | `workspace.update` plus the plan's `service.manage`/`bucket.manage` requirements; credential material can also require `credentials.manage` |
| New Fused App plan | `app.unified_app.create` and `service.read` for referenced services |
| Existing Fused App plan | `app.unified_app.manage` and `service.read` for referenced services |
| Fused App apply | `app.unified_app.create` for new or `app.unified_app.manage` for existing apps, plus `service.consume` for referenced services |
| Fused App inspection (`app list`/`show`/`versions`) | `app.unified_app.read` |
| Execution Grant & static token management (`grant init`/`plan`/`apply`/`mint`/`show`/`revoke`/`delete`) | `token.manage` plus `bucket.use` for bound outbound buckets (and `bucket.webhooks.subscribe` for webhook buckets/events); `token.read` to list/show; approving team membership for `grant approve`/`reject` and `grant revoke --approval`; `access.manage` (`access.read` to inspect) for `grant provider` |
| Fused App deactivate | `app.unified_app.manage` |
| Bucket queries | `bucket.read`; values need `bucket.values.read`; secret metadata needs `credentials.metadata.read`; connections need `connection.read` |
| Bucket/value/secret mutations | Workspace `bucket.manage` to create; `bucket.manage` for values; `credentials.manage` for secrets |
| Connect app registration | `credentials.manage` and `service.consume` |
| Connect session / connection resources | `connection.manage`, `bucket.use`, and `service.consume` for a session; resource mutations use `connection.manage` |
| Registry connection-profile publication | `service.manage` and `credentials.manage` |
| Workspace connection-profile set/reset | `service.manage` |
| Notifications | `workspace.read` to read; `notification.update` to acknowledge or dismiss |
| Per-operation team grants (`workspace team access operation ...`) | `access.read` to list or preview impact; `access.manage` to grant or revoke (team grants also require SSO entitlement) |
| Execution logs & payloads (`fused-cli logs <id> [--full]`) | `audit.read` for metadata, attribution, and Engine vs. Provider latency; `audit.read` + `execution.payload.read` for `--full` raw request/response payloads |
| Access inspection/mutation | `access.read` to inspect; `access.manage` to change; assigning Owner also requires `account.manage` |

Treat plan output as authoritative when it names a more specific resource. A
workspace role and a scoped resource grant are additive; for example,
`service.manage` alone does not supply the `workspace.update` needed to apply a
workspace activation.

## Choose the credential

- For a solo/bootstrap workspace, `FUSED_LICENSE_KEY` can act as the Owner
  credential.
- For attributable human or service access, set the personal key in
  `FUSED_API_KEY`; it takes precedence over `FUSED_LICENSE_KEY`.
- Never place a personal key in command output, config examples, logs, or OTEL.
  `workspace user credential issue` is the one command that prints a raw key, once.

## Discover IDs before mutating

```shell
fused-cli workspace team list --search platform
fused-cli workspace team show <team-slug>
fused-cli workspace user list --search ada@example.com
fused-cli workspace user show <email>
```

List commands query and paginate on the Engine. Use `--limit` and `--offset`;
do not fetch every page just to filter locally.

## Manage people and membership

```shell
fused-cli workspace user create ada@example.com --name "Ada Lovelace"
fused-cli workspace team member add <team-slug> ada@example.com --role member
fused-cli workspace team member add <team-slug> manager@example.com --role manager
fused-cli workspace team member list <team-slug>
fused-cli workspace team member remove <team-slug> ada@example.com

fused-cli workspace user update ada@example.com --name "Ada L."
fused-cli workspace user suspend ada@example.com
fused-cli workspace user reactivate ada@example.com
```

Creating or adding a person does not send an invitation. Issue a personal
credential when they need to authenticate:

```shell
fused-cli workspace user credential issue ada@example.com --name laptop
fused-cli workspace user credential revoke ada@example.com laptop
```

Capture the issued key directly into the intended secret store. It is shown
once and must not be copied into chat, source control, or telemetry.

## Manage team access

```shell
fused-cli workspace team create "Platform" --slug platform
fused-cli workspace team access workspace set platform builder
fused-cli workspace team access workspace clear platform

fused-cli workspace team access service grant platform github use
fused-cli workspace team access service revoke platform github use
fused-cli workspace team access bucket grant platform <bucket> manage
fused-cli workspace team access bucket revoke platform <bucket> manage
fused-cli workspace team access app grant platform <app-id> use
fused-cli workspace team access app revoke platform <app-id> use

# Narrow per-operation grants (one stable operation key without service-wide use):
fused-cli workspace team access operation grant platform billing rest:POST:/v1/charges [--service-version-id <uuid>]
fused-cli workspace team access operation list [--team platform] [--subject <subject-id>] [--service billing] [--operation-key <key>] [--include-revoked]
fused-cli workspace team access operation impact <grant-id>
fused-cli workspace team access operation revoke <grant-id>
```

Use `workspace team access operation impact <grant-id>` before revoking an
operation grant to preview which Execution Grants and deployed Fused App
versions and entries rely on it. Revoking blocks future plan/apply runs; revoke
affected Execution Grants or static tokens, or deactivate affected Fused App
versions, for immediate traffic cutoff.

Use only the canonical values exposed by command help:

- Workspace: `owner`, `admin`, `builder`, `viewer`
- Service/bucket: `use`, `manage`
- Fused App permission scope: `read`, `use`, `manage`
- Membership: `member`, `manager`

Reading teams, users, and bindings requires `access.read`. Creating or changing
teams, users, memberships, credentials, roles, and grants requires
`access.manage`; assigning the workspace Owner role also requires
`account.manage`. Do not run access-changing commands just because they appear
as remediation here. Run them only when the user explicitly asks and the
current identity is authorised.

Before archiving a team, remove or transfer its bindings and owned services,
Fused Apps, and Execution Grants.

## Share a resource across the workspace

Use this only for a bucket or Fused App intended for everyone in the
local workspace. There is no team ID and no selectable access level: workspace
access always means bounded `use`, while the owning person or team keeps
management of configuration, secrets, and Execution Grants.

Generic `workspace team access app` / `workspace access app` mutations require the `APP_ID`
shown by `fused-cli app list`.

```shell
fused-cli workspace access list [--resource bucket|app]
fused-cli workspace access bucket grant <bucket>
fused-cli workspace access bucket revoke <bucket>
fused-cli workspace access app grant <app-id>
fused-cli workspace access app revoke <app-id>
```

A workspace-shared bucket is eligible when any team creates an Execution Grant
or runs a Fused App against that bucket, so a platform team can maintain
one company credential container without granting every application team
`bucket.manage`. A workspace-shared Fused App scope is visible and usable
workspace-wide, but runtime calls still authenticate with an Execution Grant's
minted or static opaque token (`fused-tok-...` / `fused-sub-...`); sharing does not mint or distribute runtime tokens.

Use `workspace team access ...` when only selected teams need the resource or
when a team needs management rights.

## Choose an owner for services, Fused Apps, and Execution Grants

Workspace services (`fused/services/*.ts`), Fused Apps (`fused/apps/*.ts`),
and Execution Grants (`fused/grants/*.ts`) belong to the authenticated person by
default. Declare team ownership directly in source using `ownerTeam: "<team-slug>"`
when a team should own, manage, and approve Grants targeting the resource;
workspace-wide use is a separate binding and never changes the owner:

```shell
fused-cli workspace team eligible-owners
fused-cli workspace team build-access platform --resource service

# Scaffold a team-owned service module:
fused-cli service init acme-billing --openapi fused/specs/acme-billing.yaml --owner-team platform

# Or declare ownerTeam directly in source:
# - fused/services/<name>.ts: export default service("...", { version: "1.0.0", ownerTeam: "platform" }, ...)
# - fused/apps/<name>.ts:     export default app("...", { version: "1.0.0", ownerTeam: "platform" }, ...)
# - fused/grants/<name>.ts:   export default grant("...", { ownerTeam: "platform", ... })
```

Omit `ownerTeam` for personal ownership. Plan output lists required
permissions in human-readable output and as `required_permissions` with
`--json`; inspect those requirements before apply to verify authorization
upfront.

For a team-owned build, verify both ownership eligibility and dependency
access before planning:

```shell
fused-cli workspace team eligible-owners
fused-cli workspace team build-access <team-slug> --resource service
fused-cli workspace team build-access <team-slug> --resource bucket
```

If the intended team is not eligible or lacks dependency access, keep the
requested ownership unchanged and report the team/resource to the user. Never
silently substitute personal ownership or another team.

When a dependency is missing, an authorised administrator can grant the
narrowest matching scope without changing the team's workspace role:

```shell
fused-cli workspace team access service grant <team-slug> <service> use
fused-cli workspace team access bucket grant <team-slug> <bucket> use
fused-cli workspace team access app grant <team-slug> <app-id> read|use|manage
```

## When permission is denied

Stop the blocked action and preserve any config draft, plan output, or receipt
already produced. Tell the user:

1. which action was blocked;
2. the missing permission named by Fused;
3. the service, bucket, app, workspace, or account resource it applies to;
4. the narrowest relevant team/workspace command an authorised administrator
   could use, when one exists.

Never self-grant, switch credentials, broaden a team to Admin/Owner, or retry
with guessed authority. Access changes are a separate user-authorised action;
if no resource-scoped grant exists (for example `workspace.update` or
`notification.update`), say that a suitable workspace role is required.

App permission identifiers scope Fused Apps under `app.unified_app.*` (`create`, `read`, `manage`). OAuth clients must request each concrete scope explicitly; there is no broad wildcard app scope.
