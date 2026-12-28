---
name: fused-config
description: "Use this skill for cross-cutting Fused config: execution policy (rate limits, retries, pagination, a base_url override for a wrong/missing spec URL, event_extraction_path, incoming_webhook_config, and whether it's published to the Registry vs. only enforced locally in this workspace), import overlays that supply reviewed non-secret provider facts missing from a machine-readable source, or connection profiles (auth type, OAuth/OIDC resource discovery, dynamic request bindings) attached to a service version or declared directly in an OpenAPI/Postman spec via x-fused-connect. Trigger on 'execution policy', 'rate limit'/'retry config', 'pagination', 'base_url override', 'import overlay', '--overlay', 'webhook verification'/'incoming_webhook_config', 'local override', 'connection profile', 'resource_discovery', 'binding', '${resource...}', or 'x-fused-connect'. For SDK package or MCP server selection, or bucket/secret storage, read fused-workspace/fused-sdk/fused-mcp/fused-bucket instead."
---

# Cross-cutting runtime config: execution policy & connection profiles

## Imported auth and server routing are provider contract

OpenAPI security requirements are not a workspace credential declaration.
They remain an ordered OR-of-AND operation contract: alternatives are OR,
schemes within one alternative are AND, and an empty alternative allows
anonymous access. Imported Basic auth may declare `basic_password_mode` as
`required`, `optional`, or `empty`; omission defaults to conventional
username-plus-password Basic auth (`required`), while unknown explicit values
fail planning as `invalid_service_auth_contract`, never as missing bucket
credentials. The mode describes credential shape and never supplies a password.
Likewise, `servers[].variables` preserves each
variable's optional default, enum, and required flag. Do not add these fields
to bucket auth material or normalize them in CLI config; Registry validates the
contract and Engine resolves credentials and connection routing at execution.
SDK planning preserves the chosen OR branches and validates bucket metadata for
every scheme in each AND set; a single selector never replaces secondary
credentials such as mTLS certificates or an additional API token.
Provider documents may retain protocol-relative or path-relative servers.
Registry resolves a path-relative server only against the persisted HTTP(S)
document URL; uploaded sources remain unresolved. Engine never guesses an
origin or scheme, so unresolved references need an absolute workspace override
or trusted forced `${resource.base_url}` binding before execution.
OAuth behavior that standard OpenAPI cannot express stays credential-free and
provider-neutral: use only the exact `x-fused-pkce-required`,
`x-fused-scopes-delimiter`, `x-fused-extra-auth-params`,
`x-fused-extra-token-params`, `x-fused-refresh-token-rotates`, and
`x-fused-token-endpoint-auth-method` fields. Registry rejects secret-shaped or
Engine-owned OAuth parameters; read `reference/import-overlays.md` for the
closed policy and `reference/connection-profiles.md` for runtime behavior.
When workspace bucket auth selects a type with several named schemes, carry
both `auth_type` and the exact `auth_name`; never choose the first scheme in
that type. The same identity rule applies to version connection-profile
attachments, to `connect --type ... --auth-name ...`, and to Fused-as-Code
`useService(ref, { auth: { type, name } })` selectors. In TypeScript service
modules (`fused/services/*.ts`), `defineServiceSource(name, { from, auth,
security, headers })` compiles static `auth`, `security`, and static `headers`
into the same Registry ImportOverlay v2 payload during `fused-cli sync` (while
dynamic `${bucket.*}` and `${resource.*}` header templates belong on
`useService()`).

Provider documentation and similarly named vendor extensions are evidence,
not executable policy. During curation, prefer standard OpenAPI security and
server fields, then translate only verified behavior that OpenAPI cannot
express into the exact `x-fused-rate-limit`, `x-fused-retry`,
`x-fused-pagination`, or `x-fused-connect` contract. Registry deliberately
keeps keys such as `x-retry` or `x-provider-pagination` inert so ambiguous
provider metadata cannot silently change Engine behavior.

Keep a structured evidence manifest beside each curated service. For OAuth,
rate-limit, retry, pagination, and routing decisions, retain the official URL,
page heading or source-spec pointer, curated target, documented facts, and the
mapping decision. Mark omitted executable policies explicitly and distinguish
provider limits from Fused-selected safety bounds; a bare link in research
notes is not enough to reproduce or review the configuration.

These concerns cross configuration boundaries: service version list own
execution-policy and credential-free profile attachments; SDK/MCP service
selections own `auth` and `connect.scopes`; imported OpenAPI/Postman contracts
may declare provider connection profiles. Workspace YAML never owns a bucket's
credentials or an app's auth reference.

**For exact flags and subcommand syntax, always run `fused-cli <command>
--help` (or `fused-cli --readme` for the full CLI reference) rather than
guessing** — these files only cover the *shape* of each config domain so you
know which command/field to reach for. Flags drift faster than these files.

## Which reference file to read

Read only the file(s) relevant to the task at hand.

| Read this file | When the task involves |
|---|---|
| `reference/execution-policies.md` | Rate limits, retries, pagination, a base_url override, Engine-local server-variable bindings, outbound webhook verification, per-version policy overrides, and the local-enforcement-vs-Registry-publish distinction |
| `reference/connection-profiles.md` | Auth type, OAuth/OIDC resource discovery, dynamic request bindings, profile ownership/provenance |
| `reference/openapi-postman.md` | OpenAPI/Postman server fidelity, SDK/MCP server-variable bindings, and declaring connection profiles in the source document |
| `reference/import-overlays.md` | Supplying reviewed, credential-free import facts missing from a machine-readable provider source |

For the service allowlist, SDK/MCP selection, or bucket/secret commands
themselves, read `fused-workspace`, `fused-sdk`, `fused-mcp`, or
`fused-bucket` -- this skill only covers the config that nests inside them.
Pagination v3 is inherited provider/runtime policy: preserve its ordered
request, response, continuation, termination, GraphQL, and limit fields exactly,
and never add it to SDK or MCP config. Engine applies endpoint policy before the
effective version/service fallback and streams successful pages as separate
chunks.
Quota, concurrency, and retry v3 are Engine-owned execution contracts: preserve
ordered dimensions, explicit bucket identities/enforcement modes, response
signals, and retry predicates/bounds exactly. Never add generated-client
coordination or infer a policy from a provider name.
Structured signature policies, post-auth discovery v1, upload workflows, and
catalog composition are likewise Registry-normalized and Engine-executed. Keep
signature inputs ordered and credential-free except for bucket `secret_ref`
references; never resolve a reference, trust inbound forwarding headers for an
exact callback URL, or advance discovery/upload state in CLI code.
For what happens to every *other* workspace (a separate Engine deployment --
Engine is single-workspace-per-deployment, so "other workspace" always means
"someone else's Engine," never a second workspace inside this one) when you
publish one of these with `public: true` (or publish a connection profile
baseline), read `fused-notifications`.

## Where credentials belong

Never put a real credential value inline in a config file being committed to
source control. For a static `auth` credential (token/api_key/basic/mtls),
use a bucket secret (`fused-cli connect <service-slug>` -- see
`fused-bucket`): it's resolved by the Engine itself, so it works the same
whether `apply` runs from a laptop or CI. Binding literal values have the
same bucket-secret path via `fused-cli bucket value`.

When two OAuth/OIDC services can use compatible application credentials in one
bucket, an SDK/MCP target service selects its exact `auth.type` and `auth.name`,
then may set `auth.ref: "${bucket.auth.<source-service>.<source-auth-name>}"`.
This is a complete,
one-level application-pair reference, not field interpolation. Engine resolves
it dynamically so source rotation reaches consumers without copying material.
The source need not be selected by the app, but must be enabled in the workspace
with the pair stored in the selected bucket. Target `connect.scopes` and
connected-user grants remain service-specific. The canonical syntax and
constraints live in `fused-bucket`.

For supported OAuth services, offer **Managed service** setup as an alternative:
`auth.ref: "${fused.bucket.auth.<service>.<authName>}"` selects Fused's published
application without storing its client pair locally. User tokens remain in the
consumer bucket; activation, scopes, consent, and callback requirements still
apply. Use `fused-bucket` for availability and enrollment. A managed reference
does not make private Fused bucket values readable or silently fill missing
credentials. Managed webhook sources use `relay.source`; see `fused-webhook`.

For your own OAuth/OIDC application, `client_id`/`client_secret` pairs follow the
bucket-secret path. Store the pair with `fused-cli connect <service-slug> --bucket
<bucket> --type oauth|oidc --auth-name <scheme>`; omit values for interactive setup or provide one
`"client_id=value, client_secret=value"` argument with `--no-input`. Never
supply a redirect URI. Engine derives the callback from its canonical public
URL and resolves direct or `${bucket.auth.<source>.<authName>}` application
credential families for consent and refresh. Application credentials remain
distinct from each connected user's access, refresh, and ID tokens (see
`reference/connection-profiles.md` and `fused-bucket`).

## Permissions and team access

Follow the lifecycle of the command that owns the config:

- A local workspace execution-policy or profile change needs `service.manage`
  to plan and `workspace.update` plus `service.manage` to apply. Bucket changes
  also need `bucket.manage`; secret material needs `credentials.manage`.
- Publishing a Registry connection-profile baseline needs `service.manage` and
  `credentials.manage`. Publishing owner-only service policy remains owner-only
  even when the caller otherwise has workspace access.
- Importing `x-fused-connect` through OpenAPI/Postman needs `catalogue.import`;
  reading the import session needs `catalogue.read`.
- OAuth/OIDC application `connect` needs `credentials.manage`; starting a
  connect session needs `connection.manage`, `bucket.use`, and
  `service.consume`.

The narrow remediation commands are usually:

```shell
fused-cli workspace team access service grant <team> <service> use|manage
fused-cli workspace team access bucket grant <team> <bucket> use|manage
fused-cli workspace team access workspace set <team> admin   # only for a missing workspace-level permission
```

On denial, stop the blocked action, preserve the config/source and plan, and
tell the user the missing permission and resource. Never self-grant, switch
credentials, broaden scope, or retry with guessed authority. Do not run access
commands unless explicitly requested and authorised. Read the `fused-cli`
skill's `reference/access-management.md` for the full matrix, then use
`fused-workspace` or `fused-bucket` for the owning command's exact workflow.
