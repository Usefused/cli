# Bucket-scoped Jira OAuth

Use one visible bucket consistently for Jira OAuth application credentials,
user connections, and Execution Grants. `bucket list`
does not prove `bucket.use`; stop on denial and never create or select another
bucket. This example uses `default`:

```shell
fused-cli bucket list
fused-cli connect jira "client_id=$CLIENT_ID, client_secret=$CLIENT_SECRET" --bucket default --type oauth --auth-name OAuth2 --no-input
```

Configure the Engine canonical public URL separately. Engine appends
`/workspace/connect/callback`; never supply a redirect URI as credential input.

## Ingest the official contract

Fetch Jira's official OpenAPI document from
`https://developer.atlassian.com/cloud/jira/platform/swagger-v3.v3.json`.
Do not hand-author replacements for the Jira operations. The full document is
currently too broad for a focused service import, so derive a reviewed slice that:

- retains the exact official path items for `searchProjects`,
  `getCreateIssueMetaIssueTypes`, `getCreateIssueMetaIssueTypeId`, and
  `createIssue`;
- copies their deterministic transitive local `#/components/...` closure and
  every named security alternative they retain;
- strips passive `x-*`, `example`, and `examples` fields before adding any
  executable Fused metadata;
- fails on missing/non-local references or when the provider source already
  owns a field the derivation would add;
- adds the named `https://api.atlassian.com` server and the real
  `GET /oauth/token/accessible-resources` operation; and
- adds `offline_access`, the reviewed OAuth transport extensions, and one root
  `x-fused-connect` profile with operation-scoped `${resource.base_url}`
  binding.

Keep tenant/cloud IDs out of the derived document. The connection profile uses
`getAccessibleResources`, `base_url_template:
https://api.atlassian.com/ex/jira/{id}`, and binds only the four retained Jira
operations. Use `auth_name: OAuth2`, matching the official security scheme.
Declare `x-fused-token-request-media-type: application/json`,
`x-fused-token-endpoint-auth-method: client_secret_post`, and
`x-fused-pkce-required: false`; JSON exchange requires Engine capability
`auth.oauth2.token_request_media.v1`.

Keep `offline_access` in the consent request. Engine uses that rotating Jira
refresh grant in its managed startup/hourly refresh pool, and a normal runtime
request also refreshes on demand if the access token is due before background work finishes. Jira access-token expiry
does not require another browser login while the refresh grant remains valid.
When Atlassian rejects or expires the refresh grant, Engine marks the exact
connection `reconnect_required`; repeat consent for the same stable user
reference and selected bucket directly.

## Attach the provider profile

Reference the imported provider profile by exact auth identity in `fused/services/jira.ts` (do not
copy its body inline). Keep the timeout on the immutable Jira
version and do not add retry policy:

```ts
import { service } from "@fused/services";

export default service("jira", {
  serviceId: "<jira-service-id>",
  versions: [
    {
      version: "<official-jira-version>",
      serviceVersionId: "<jira-service-version-id>",
      executionPolicy: {
        timeoutMs: 60000,
      },
      connectionProfiles: [
        {
          authType: "oauth",
          authName: "OAuth2",
        },
      ],
    },
  ],
});
```

Plan/apply should expose `profile_provenance: provider` and a separate
`create_bucket_binding` for `target_location: base_url` with
`binding_source: ${resource.base_url}`. Post-apply, verify a non-null Registry
profile ID, `provenance: provider`, no workspace override, and `is_public:
false`; that last field is workspace publication state, not Registry
visibility.

## Authorize and execute

Scaffold, plan, and apply an Execution Grant (`fused/grants/jira-notifications.ts`,
with optional OIDC workload trust rules; see the `fused-grant` skill) scoped to the
`default` bucket and the exact Jira operations needed, then sync types directly
from the Grant and mint a short-lived local dev token (`fused-tok-...`):

```shell
fused-cli grant init jira-notifications --bucket default \
  --allow jira:searchProjects,jira:getCreateIssueMetaIssueTypes,jira:getCreateIssueMetaIssueTypeId,jira:createIssue \
  --json
fused-cli grant plan jira-notifications --json
fused-cli grant apply jira-notifications --json
fused-cli grant sync jira-notifications --language typescript
fused-cli grant mint jira-notifications
```

After consent, select only an opaque Engine resource UUID. Discover visible
projects, then issue types for the selected project, then required field
metadata; do not fan out across projects. Pass the chosen project key and issue
type ID as runtime input to `@fused/runtime` (`createFused({ engineUrl, auth: oidc({ grant: "jira-notifications" }) })`)
and route Jira with the exact `selector` option on `fused.call(...)`:

```typescript
const receipt = await fused.call(
  "jira:createIssue",
  {
    fields: {
      project: { key: selectedProjectKey },
      issuetype: { id: selectedIssueTypeId },
      summary: "Notification test issue",
    },
  },
  {
    selector: {
      endUserRef: "user-42",
      authType: "oauth",
      authName: "OAuth2",
      resourceId: selectedResource.id,
    },
  },
);
```

For an authorization-only diagnostic, start consent via `fused-cli service
connect jira` or the built-in Fused Auth client (`fused-cli app auth-client`).
Verify zero unintended executions, then revoke the Execution Grant
(`fused-cli grant revoke jira-notifications`) and remove any test connection or
credentials. Local cleanup does not revoke the external Atlassian grant;
successful mutation tests also leave their Jira issue at the explicitly approved
destination.
