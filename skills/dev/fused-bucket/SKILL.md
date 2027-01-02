---
name: fused-bucket
description: "Manage Fused bucket credentials and user connections with fused-cli, including choosing a Managed service instead of storing your own OAuth application pair. Use for buckets, secrets, values, OAuth connect, managed auth, and connected resources. For auth field shapes and request bindings, read fused-config."
---

# Buckets, secrets, and connections

A bucket is the concrete environment/tenant credential container an Execution
Grant points at. It owns runtime credential material keyed by service, static
values, end-user OAuth/OIDC connections, and bucket-owned inbound webhook
registrations -- services declare what's *enabled*, buckets declare what
credentials and webhook ingress a selected Execution Grant *uses*.

A workspace can have more than one bucket for the same service when an explicit
environment, tenant, or enterprise isolation boundary requires separate
credentials. Bucket read/value commands and workspace connect take bucket names
(or full UUIDs as an automation fallback). Credential setup resolves one exact bucket before collecting values so consent
and app selection cannot silently diverge. `connect` defaults `--bucket` to
`default`; pass it explicitly when using another bucket.

Choose a bucket before writing configuration or credentials:

1. Run `fused-cli bucket list`. Treat the result as buckets visible through
   `bucket.read`; a listed bucket is not necessarily usable.
2. Choose visible `default` as the candidate when it fits the requested work,
   or choose another visible candidate when it fits better. Use `bucket show`
   or `bucket show <bucket> --services` when the name alone is insufficient.
3. Run the intended plan, apply, or connect action with that exact candidate.
   A successful `bucket.use` check permits selection. On denial, stop and report
   the candidate and missing permission; never create a fallback bucket.
4. Create a bucket only when the user explicitly requests it or states an
   enterprise, tenant, or environment isolation requirement, and only with
   workspace `bucket.manage`. Creation does not grant `bucket.use`; run the
   intended action afterward and stop on denial. Never self-grant.

Never create a bucket merely because a guide or copied example names one.

Ownership and access are separate. A team can manage a bucket while a platform
administrator grants everyone bounded use with `fused-cli workspace access
bucket grant <bucket-name>`. That workspace share lets any eligible team
bind the bucket in an Execution Grant, but does not let workspace members
read values, change secrets, or manage connections. Use `workspace access
bucket revoke <bucket-name>` to remove only that global use binding.

A bucket is bound on an Execution Grant (`fused-cli grant init --bucket <bucket>`
and `fused/grants/*.ts`, with optional `serviceBuckets` and `webhookBuckets`
per-service overrides keyed strictly on the base `<service>` slug, never `/mcp`
or `/a2a`; see the `fused-grant` skill); it is not configured inside
`fused/services/*.ts` or inside Fused Apps. Inbound webhook
registrations are also bucket-owned (`bucket.webhooks.subscribe` authorizes a
Grant to subscribe to a bucket's webhook events). A service's OAuth/OIDC
application credential pair is likewise never a workspace field. Use
`fused-cli connect <slug> --bucket <bucket> --type oauth|oidc` directly to store
provider credentials.

## Bucket-scoped MCP catalog sync & first-call OAuth

When an MCP service is registered with `discovery: { skip: true }` (or exposes
different MCP tools per environment, team, or bucket), Engine stores synced MCP
catalogs **per bucket** using that bucket's credentials or an existing end-user
OAuth connection:

- `fused-cli find --grant <name>` and `fused-cli grant|app sync` automatically
  resolve bucket-synced MCP tools as `<service>/mcp:<tool>` (zero cross-surface
  `mcp_` prefixing).
- At runtime, end-user OAuth MCP calls intersect catalog visibility with the
  user's live OAuth permissions. Calling an OAuth service with
  `selector: { endUserRef }` before the user connects automatically returns an
  `ExecutionReceipt` with `status: "action_required"` and
  `actionRequired.authorizeUrl`.

Every command list below may be behind the CLI's actual flags/subcommands --
run `fused-cli <command> --help` (e.g. `fused-cli bucket --help`, `fused-cli bucket show --help`, `fused-cli workspace connection resources --help`) to confirm before
relying on one (see `fused-cli` skill).

## `${bucket...}` reference syntax across contexts

The same `${bucket...}` / `${resource...}` tag shapes are used in distinct
contexts with strict rules:

| Context | Form | Scope | Can merge with surrounding text? |
|---|---|---|---|
| Reusable OAuth/OIDC application pair (`--auth-ref`) | `${bucket.auth.<service>.<authName>}` | Selected `--bucket` | No -- must be the entire `auth-ref` value |
| Fused Managed App (`--auth-ref`) | `${fused.bucket.auth.<service>.<authName>}` | Resolves against Fused's managed-auth broker, not any bucket | No -- must be the entire `auth-ref` value |
| Connection profile `${resource.*}` (`fused-config`) | `${resource.provider_resource_id\|base_url\|metadata.<key>}` | Resolves against the selected connection's resource | No -- must be the entire field value |

A standalone consent command can reuse one complete application pair without
copying its fields by passing `--auth-ref '${bucket.auth.<source-service>.<source-auth-name>}'`.
Both source segments are non-empty and dot-free. Source and destination names
need not match, but Engine requires compatible OAuth/OIDC credential families.
References are one level only: the source must contain credential material
rather than another reference. Rotating the source pair updates every consumer
on its next request.

The Engine alone derives OAuth/OIDC redirect URIs from its canonical public
URL. Credential input and auth references never contain one.

## Managed service or your own provider app

Before asking a user to create an OAuth app or supply a client secret, offer a
**Managed service** where Fused publishes an application for that exact service
and auth scheme. This is an auth choice, not automatic Registry availability or
a replacement for service activation, bucket permissions, consent, or other
required credential schemes. Preserve an explicit choice to use their own app.

A managed service selects a **Fused Managed App** through the reserved reference
`${fused.bucket.auth.<service>.<authName>}`:

```shell
fused-cli service connect slack --bucket default --user-ref user_123 \
  --type oauth --auth-name oauth2 \
  --auth-ref '${fused.bucket.auth.slack.oauth2}'
```

This is explicit-only: it activates *only* when `--auth-ref` names this exact
form. A missing local credential never falls back to it, and a normal
`${bucket.auth...}` reference never resolves against the broker. No local client
pair is required; the application's client secret stays on Fused's broker. The
consumer Engine stores encrypted user tokens and delegates exchange/refresh to
the broker, which processes those tokens transiently.

Check `fused-cli workspace managed-auth status`. Registry announces the broker
and Engine enrolls in the background when available. `ready` permits use;
`enrollment_required` can be repaired with `workspace managed-auth enable`.
`disabled` is a saved opt-out: enable only within the user's requested setup.
`temporarily_unavailable` calls for connectivity/retry diagnosis, not fallback
credentials. Enrollment does not guarantee a provider offering. If Registry
announces no broker, operator configuration is required; do not invent a
consumer broker-URL setting. `workspace managed-auth disable` saves opt-out,
retries remote revocation if needed, and preserves local provider connections.

The current callback is the consumer's canonical public URL plus
`/workspace/connect/callback`; the managed provider app must allow it,
including for self-hosted deployments. There is no implicit managed selection
or `--managed` flag to suggest.

## Bucket commands

```shell
fused-cli bucket list                    # NAME, ID, secret count, value count
fused-cli bucket init <bucket-name>      # creates a bucket directly on Engine
fused-cli bucket delete <bucket-name>
fused-cli bucket show <bucket-name-or-id>                  # summary + created_at
fused-cli bucket show <bucket-name-or-id> --services       # per-service breakdown: secrets/values/OAuth application families/connected-user counts
fused-cli bucket show <bucket-name-or-id> --secrets        # metadata only; never values
fused-cli bucket show <bucket-name-or-id> --values         # non-secret values
fused-cli bucket show <bucket-name-or-id> --connections [--service <service>[@<version>][,<service>[@<version>]...]] [--service ...] [--user <end-user-reference>]
fused-cli bucket set <entry-name>[=<value>] --bucket <bucket-name-or-id> [--type secret|env|cert] # default --type secret; masked prompt when value omitted
```

Don't confuse `bucket show <bucket-name-or-id> --connections` (every end user who has connected
to *any* service through this bucket, and whether their token is
healthy/refreshing/failing) with `workspace connection resources` below (for *one*
already-connected user, which provider tenants their token can reach) --
they're different scopes of the word "connection."

`bucket show --connections --service` accepts comma-separated values or repeated
flags. An unversioned service includes all of its versions; canonical
`<service>@<version>` selects one immutable version. Engine filters and
paginates the union as one result set. Inspect Execution Grants bound to a
bucket with `fused-cli grant list`.

## Permissions and team access

Bucket operations use separate permissions by lifecycle:

- Bucket metadata/list/show needs `bucket.read`; reading values needs
  `bucket.values.read`; secret listings need `credentials.metadata.read`; and
  connection listings need `connection.read`.
- Creating a bucket needs workspace `bucket.manage`. Changing bucket values
  needs `bucket.manage`; changing secrets needs `credentials.manage`.
- OAuth/OIDC application `connect` needs `credentials.manage`.
- Starting a user connect session needs `connection.manage`, `bucket.use`, and
  `service.consume`. Changing or rediscovering connection resources needs
  `connection.manage`.
- Publishing a Registry connection-profile baseline needs `service.manage` and
  `credentials.manage`; setting/resetting a workspace profile needs
  `service.manage`.

Use the narrow team grants for the bucket and service involved:

```shell
fused-cli workspace team access bucket grant <team> <bucket> use|manage
fused-cli workspace team access service grant <team> <service> use|manage
fused-cli workspace access bucket grant <bucket>   # only for intended workspace-wide use
```

Bucket `use` permits selection without secret administration; bucket `manage`
includes value, credential, and connection management. Service `use` supplies
`service.read` and `service.consume`. On denial, stop the blocked action,
preserve any config or connection details already prepared, and tell the user
the missing permission and resource. Never self-grant, switch credentials,
broaden scope, or retry with guessed authority. Do not run access-changing
commands unless explicitly requested and authorised. Read the `fused-cli`
skill's `reference/access-management.md` for the complete role matrix.

## Static secrets and values

```shell
fused-cli --no-input bucket set "webhook_signing=$WEBHOOK_SECRET" --bucket <bucket-name-or-id>
fused-cli bucket show <bucket-name-or-id> --secrets
# Interactive authentication selection and masked value entry:
fused-cli connect <service-slug> --bucket <bucket-name-or-id>
# Automation uses one comma-separated assignment argument:
fused-cli connect <service-slug> "<scheme>=$TOKEN" --type api_key --no-input
fused-cli connect <service-slug> "username=$USERNAME, password=$PASSWORD" --type basic --no-input
# Basic schemes whose metadata declares basic_password_mode=empty:
fused-cli connect <service-slug> "username=$API_KEY, password=" --type basic --no-input
fused-cli connect <service-slug> "cert=$CERT_PEM, key=$KEY_PEM" --type mtls --no-input
fused-cli bucket remove <key-name> --service <service-slug> [--bucket <bucket-name-or-id>]
fused-cli bucket set "<key-name>=<value>" --bucket <bucket-name-or-id> --service <service-slug> --location <location>
fused-cli bucket show <bucket-name-or-id> --values
fused-cli bucket remove <key-name> --bucket <bucket-name-or-id> --service <service-slug> --type value
```

`bucket set` stores a generic, service-independent secret by default (`--type secret`). `--bucket`
selects an existing bucket and defaults to `default`. Use `name=value` for inline
input, including shell-expanded `"name=$VARIABLE"`; a name alone prompts for the value in a terminal.
Pass `--type env` for non-secret environment entries or `--type cert` for public
X.509 PEM certificates or chains across `bucket set`, `bucket get`, and `bucket remove`.
Secret retrieval requires opt-in with `--exportable` and the Engine's
`credentials.reveal` permission (`bucket get` or `bucket secret reveal`).

Use `fused-cli connect <service-name>` for provider authentication setup. It
inspects existing metadata and labels every method as configured, missing,
expired, or incomplete. Configured methods are highlighted and selectable for
editing without an extra flag; existing values are never displayed or prefilled.
`--type` and `--auth-name` narrow the selection. Interactive mode always shows
the method selector, including when assignments are supplied;
credential field names never infer an auth family. `--bucket` defaults to
`default`. Use one quoted `"name=value, name=value"` argument and `--no-input` for automation, with exact selectors
when more than one method remains. `--json` returns only status and auth
metadata and never opens a prompt. In automation, explicit assignments set or
replace the selected method; omitting input reuses an already configured method
or fails when credentials are missing. OAuth/OIDC client-pair setup is separate
from end-user consent through `service connect`.

For `connect`, single values use the auth scheme name; pairs use one quoted
`"client_id=value, client_secret=value"`, `"username=value, password=value"`, or
`"cert=value, key=value"` argument. Values preserve embedded `=` and `;`; use
interactive setup for values containing literal commas.

`connect` is an **upsert with no separate apply step** -- unlike
workspace/service/app/grant config, writing a secret takes effect for the *next*
request immediately, there's nothing to `plan`/`apply` afterward. That also
means re-running `connect` with a new value is how you rotate a credential;
there's no versioning or grace period, the old value is simply gone.

In a terminal, the picker always offers every matching scheme, including configured
methods. `--type` selects the public credential family (`api_key`, `oauth`, and
so on); `--auth-name` selects an exact Registry scheme. Automation must narrow
multiple matches rather than choosing an arbitrary method. Basic input
follows the selected scheme's `basic_password_mode`: omission and `required`
need a non-empty password, `optional` permits one to be empty, and `empty`
rejects a non-empty password. The CLI writes the password key even when empty
so a stale older value is replaced. mTLS is always stored as the matching
`<name>_cert`/`<name>_key` pair and is validated before storage.

`--expires-at` is optional and purely advisory metadata (`bucket show <bucket-name-or-id> --secrets` flags an expired one) -- nothing auto-rotates or
blocks requests when a secret passes its expiry.

`bucket set --service <service-slug> --location <location>` stores arbitrary service-scoped non-secret values, including literal binding
values a connection profile references (see `fused-config`).

When a plan returns typed `credential_readiness` reporting missing bucket
credentials (with per-service `bucket_id`/`bucket_name` targets), configure
those exact targets via `fused-cli connect <service> --bucket <bucket>` before
re-running `plan`. Never create a fallback bucket or select a different one.
Browser setup opens the existing bucket and requires the user's normal bucket
permissions; it does not grant access or create a bucket.

Prefer bucket credentials and bucket values over local `_env`/`$VAR` handoffs for anything
committed to source control -- a bucket secret is resolved server-side by
the Engine, not read off the machine running `apply`. This covers static
`auth` credentials, OAuth/OIDC application credentials, and binding literals.
OAuth/OIDC application credentials are an atomic pair with deterministic
Engine-owned storage keys; they are not connected-user tokens.

## Storing a service's OAuth/OIDC application credentials

```shell
fused-cli connect <service-slug> "client_id=$CLIENT_ID, client_secret=$CLIENT_SECRET" --bucket <bucket-name-or-id> --type oauth --auth-name <scheme> --no-input
fused-cli connect <service-slug> --bucket <bucket-name-or-id> --type oidc --auth-name <scheme>
```

The pair is an immediate, atomic admin mutation. The input must contain exactly
`client_id` and `client_secret`; blank, partial, extra, token, and
`redirect_uri` fields are rejected. Engine encrypts both rows independently
under deterministic names owned by one shared helper. It derives the callback
as `<engine.public_url>/workspace/connect/callback`, never from credential
input or an HTTP Host header.

A target service can reuse a compatible source application's pair through
`${bucket.auth.<source-service>.<source-auth-name>}`. Consent start,
callback exchange, managed refresh, and runtime execution readiness all use
the same exact resolver, so rotation reaches every consumer without copying
credentials or redeploying apps.

For a concrete Jira OAuth setup using an official operation slice, see
[reference/jira-oauth.md](reference/jira-oauth.md).

## Starting an OAuth/OIDC connection

```shell
fused-cli service connect <service-slug> --bucket <bucket-name-or-id> --user-ref <end-user-reference> [--type oauth --auth-name <scheme>] [--auth-ref '${bucket.auth.<source-service>.<source-auth-name>}'] [--scope read:x --scope write:y]
```

Omitting `--scope` requests the service's declared scope catalogue. OIDC
subsets must include `openid`. This is the same validation used by the built-in
Fused Auth client (`fused-cli app auth-client`) and Engine's connect-session
endpoint.
Pass `--type` and `--auth-name` together when a service exposes multiple
OAuth/OIDC schemes; otherwise Engine selects the sole compatible scheme.
Pass `--auth-ref` only when this standalone connection should reuse a complete
application pair stored for another enabled service in the same bucket (or
`${fused.bucket.auth.<service>.<authName>}` for a Fused Managed App). The
connected-user grant remains owned by the bucket, and `@fused/runtime` callers
route to it using their Execution Grant and runtime selectors.

The user does not refresh a connected access token through `fused-cli` or
`@fused/runtime`. Engine refreshes eligible OAuth/OIDC connections at startup and
hourly. It schedules from the earlier of access-token or provider-declared
refresh-token expiry, then persists a post-success eligibility boundary so
staggered Engine replicas do not rotate the same new grant again. Refresh uses
the exact service version and named auth scheme captured during consent. A
normal provider call only performs the same refresh as a fallback when the
access token is due or expired and background work did not finish.
Access-token expiry alone is not a reconnect: Engine can rotate it while the
refresh token remains valid. If refresh material is missing, Engine lets a
still-valid access token finish its lifetime; once it expires—or if the refresh
token is expired, revoked, or rejected—the connection becomes
`reconnect_required`. Start the ordinary connect flow again for that same
bucket, service, auth name, and stable user reference. Never interpret an
unexpected provider 401/403 as permission to replay a mutation.

Engine publishes an internal lifecycle event (containing metadata only, never
provider credentials) after a connection completes, a token rotates, a
retryable refresh failure is persisted, or a connection becomes
`reconnect_required`. These events are infrastructure for webhook/event
delivery; they do not require users to poll or manually refresh tokens.

Refresh concurrency is an Engine operator setting, not bucket or workspace
configuration. `engine.connected_auth_refresh_workers` (or
`FUSED_ENGINE_CONNECTED_AUTH_REFRESH_WORKERS`) accepts 1 through 64 workers and
defaults to 4.

## Managing a connected user's resources

One OAuth token can front several provider tenants (sites, shops, portals,
accounts). After a successful connect, Engine discovers or accepts
submitted resources and picks a default automatically when there's exactly
one:

```shell
fused-cli workspace connection resources list <connection-id> --json
fused-cli workspace connection resources set-default <connection-id> <resource-id>
fused-cli workspace connection resources rediscover <connection-id>
```

With several resources and no default set, a call must pass an explicit
`X-Fused-Resource-ID` / `resourceId` or it fails with a structured ambiguity
error. `rediscover` removes resources the provider no longer returns; if the
default disappears, selection falls back to sole/default/explicit rules
rather than routing to a stale tenant. How a selected resource's fields
actually get injected into a request (`${resource.base_url}`,
`${resource.metadata.*}`) is documented in `fused-config`.

## Registry-level connection profile baseline

`fused-cli service connection-profile set <service-ref> --version <v> --auth-type <type> --file <path>`
publishes an immutable, versioned profile at the Registry level
(provider-owner or curator only) -- this is distinct from a workspace's own
bucket credentials and is covered in `fused-config`.
