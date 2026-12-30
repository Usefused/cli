package configfile_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
)

// TestParseRejectsYAMLAndNonTSConfigs verifies Fused v1 fails closed on YAML and non-TypeScript config files.
func TestParseRejectsYAMLAndNonTSConfigs(t *testing.T) {
	yamlDoc := []byte("apiVersion: fused/v1\nkind: workspace\nservices:\n  stripe:\n    versions: [{version: v1}]\n")
	for _, filename := range []string{"workspace.yaml", ".fused/services/stripe.yml", "app.YAML"} {
		t.Run(filename, func(t *testing.T) {
			_, err := configfile.Parse(yamlDoc, filename)
			// Every YAML config extension must fail closed with the actionable TypeScript migration message.
			if err == nil || !strings.Contains(err.Error(), configfile.YAMLNotSupportedMessage) {
				t.Fatalf("Parse(%q) error = %v, want %q", filename, err, configfile.YAMLNotSupportedMessage)
			}
		})
	}
	dir := t.TempDir()
	yamlPath := writeFile(t, dir, ".fused/workspace.yaml", string(yamlDoc))
	// LoadRun with an explicit YAML file must also fail closed rather than falling back to legacy decoding.
	if _, err := configfile.LoadRun(yamlPath); err == nil || !strings.Contains(err.Error(), configfile.YAMLNotSupportedMessage) {
		t.Fatalf("LoadRun(yaml) error = %v", err)
	}
	// Non-TypeScript JSON config files must also be rejected in TypeScript-only Fused v1.
	if _, err := configfile.Parse([]byte(`{"kind":"workspace"}`), "workspace.json"); err == nil || !strings.Contains(err.Error(), "must be TypeScript modules (.ts)") {
		t.Fatalf("Parse(json) error = %v", err)
	}
}

// TestWorkspacePaginationV2IsRejected verifies legacy v2 pagination blocks fail strict TypeScript contract decoding.
func TestWorkspacePaginationV2IsRejected(t *testing.T) {
	legacyModule := `import { service } from "@fused/services";
export default service("google-drive", {
  executionPolicy: {
    public: false,
    pagination: {
      version: 2,
      type: "cursor",
      items_path: "files",
    },
  },
});
`
	_, err := configfile.Parse([]byte(legacyModule), "fused/services/google-drive.ts")
	// Strict JSON contract decoding must reject legacy pagination v2 fields fail-closed.
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("legacy workspace pagination must fail strict decoding, got %v", err)
	}
}

// TestWorkspacePaginationV3RoundTripsWithoutCLIInterpretation verifies composable pagination v3 survives TS lowering intact.
func TestWorkspacePaginationV3RoundTripsWithoutCLIInterpretation(t *testing.T) {
	payload := readContractFixture(t, "pagination", "v3_graphql_templates.json")
	module := fmt.Sprintf(`import { service } from "@fused/services";
export default service("graphql", {
  executionPolicy: {
    pagination: %s,
  },
});
`, payload)
	parsed, err := configfile.Parse([]byte(module), "fused/services/graphql.ts")
	// Valid composable pagination v3 must parse cleanly through TS service lowering.
	if err != nil {
		t.Fatalf("parse pagination v3: %v", err)
	}
	policy := parsed.Workspace.Services["graphql"].ExecutionPolicy.Pagination
	// GraphQL and continuation sections must survive decoding without structural loss.
	if policy == nil || policy.GraphQL == nil || len(policy.Continuation) != 1 {
		t.Fatalf("composable pagination changed: %#v", policy)
	}
	encoded, err := json.Marshal(policy)
	// Marshaling back to wire JSON must succeed so we can compare canonical semantics.
	if err != nil {
		t.Fatal(err)
	}
	assertSemanticPayload(t, encoded, payload)
}

// TestWorkspacePaginationRejectsLegacyFieldsWithoutInventingCompatibility rejects legacy pagination keys fail-closed.
func TestWorkspacePaginationRejectsLegacyFieldsWithoutInventingCompatibility(t *testing.T) {
	legacy := readContractFixture(t, "pagination", "invalid_legacy_shape.json")
	module := fmt.Sprintf(`import { service } from "@fused/services";
export default service("legacy", {
  executionPolicy: {
    pagination: %s,
  },
});
`, legacy)
	_, err := configfile.Parse([]byte(module), "fused/services/legacy.ts")
	// Unknown legacy fields must fail strict decoding rather than being silently ignored.
	if err == nil || !strings.Contains(err.Error(), "request_param") {
		t.Fatalf("legacy pagination fields must be rejected by strict config decoding, got %v", err)
	}
}

// TestWorkspacePaginationRejectsLegacyMultipleStrategies rejects legacy multi-strategy pagination blocks.
func TestWorkspacePaginationRejectsLegacyMultipleStrategies(t *testing.T) {
	multiple := readContractFixture(t, "pagination", "invalid_multiple_strategies.json")
	module := fmt.Sprintf(`import { service } from "@fused/services";
export default service("mixed", {
  executionPolicy: {
    pagination: %s,
  },
});
`, multiple)
	_, err := configfile.Parse([]byte(module), "fused/services/mixed.ts")
	// Legacy pagination strategy discriminator fields must fail closed.
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("legacy pagination strategies must be rejected, got %v", err)
	}
}

// TestWorkspaceRateLimitV2IsRejected rejects legacy v2 rate-limit payloads on TypeScript service modules.
func TestWorkspaceRateLimitV2IsRejected(t *testing.T) {
	payload := readContractFixture(t, "rate-limit", "v2_mixed.json")
	module := fmt.Sprintf(`import { service } from "@fused/services";
export default service("drive", {
  executionPolicy: {
    rateLimit: %s,
  },
});
`, payload)
	_, err := configfile.Parse([]byte(module), "fused/services/drive.ts")
	// Legacy v2 rate-limit fields must fail strict rate-limit v3 decoding.
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("legacy rate-limit policy must be rejected, got %v", err)
	}
}

// TestWorkspaceQuotaAndRetryV3RoundTripWithoutCLIEnforcement proves v3 rateLimit and retry contracts round-trip intact.
func TestWorkspaceQuotaAndRetryV3RoundTripWithoutCLIEnforcement(t *testing.T) {
	rateLimit := readContractFixture(t, "rate-limit", "v3_dynamic_headers.json")
	retry := readContractFixture(t, "retry", "v3_idempotency_predicates.json")
	module := fmt.Sprintf(`import { service } from "@fused/services";
export default service("api", {
  executionPolicy: {
    rateLimit: %s,
    retry: %s,
  },
});
`, rateLimit, retry)
	parsed, err := configfile.Parse([]byte(module), "fused/services/api.ts")
	// Canonical v3 quota and retry payloads must parse without CLI reinterpretation.
	if err != nil {
		t.Fatalf("parse v3 execution policy: %v", err)
	}
	policy := parsed.Workspace.Services["api"].ExecutionPolicy
	// Both rateLimit and retry blocks must be retained on the lowered execution policy.
	if policy.RateLimit == nil || policy.Retry == nil {
		t.Fatalf("v3 policy missing: %#v", policy)
	}
	encodedRate, err := json.Marshal(policy.RateLimit)
	// RateLimit marshaling must succeed for semantic equivalence verification.
	if err != nil {
		t.Fatal(err)
	}
	encodedRetry, err := json.Marshal(policy.Retry)
	// Retry marshaling must succeed for semantic equivalence verification.
	if err != nil {
		t.Fatal(err)
	}
	assertSemanticPayload(t, encodedRate, rateLimit)
	assertSemanticPayload(t, encodedRetry, retry)
}

// TestWorkspaceSignaturePolicyRoundTripsAsSecretReferenceOnly ensures signature policy references survive TS lowering unchanged.
func TestWorkspaceSignaturePolicyRoundTripsAsSecretReferenceOnly(t *testing.T) {
	signature := readContractFixture(t, "signature", "v1_raw_body_callback_signature.json")
	module := fmt.Sprintf(`import { service } from "@fused/services";
export default service("api", {
  executionPolicy: {
    incomingWebhookConfig: {
      authType: "hmac_signature",
      signaturePolicy: %s,
    },
  },
});
`, signature)
	parsed, err := configfile.Parse([]byte(module), "fused/services/api.ts")
	// Valid structured signature policies must parse cleanly via TS lowering.
	if err != nil {
		t.Fatalf("parse structured signature policy: %v", err)
	}
	policy := parsed.Workspace.Services["api"].ExecutionPolicy.IncomingWebhookConfig.SignaturePolicy
	// Signature rules must survive decoding without losing secret references.
	if policy == nil || len(policy.Rules) != 1 {
		t.Fatalf("structured signature policy missing: %#v", policy)
	}
	encoded, err := json.Marshal(policy)
	// Re-marshaling must match the canonical contract fixture exactly.
	if err != nil {
		t.Fatal(err)
	}
	assertSemanticPayload(t, encoded, signature)
}

// readContractFixture loads one canonical JSON contract fixture from the repository root.
func readContractFixture(t *testing.T, directory, name string) []byte {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join("..", "..", "..", "contract-fixtures", directory, name))
	// Missing fixture files indicate a broken test setup and must fail immediately.
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// assertSemanticPayload verifies two JSON payloads decode to identical structured values.
func assertSemanticPayload(t *testing.T, gotPayload, wantPayload []byte) {
	t.Helper()
	var got, want any
	// Decode actual payload into generic JSON representation.
	if err := json.Unmarshal(gotPayload, &got); err != nil {
		t.Fatal(err)
	}
	// Decode expected payload into generic JSON representation.
	if err := json.Unmarshal(wantPayload, &want); err != nil {
		t.Fatal(err)
	}
	// Compare normalized JSON trees to prove zero semantic drift.
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("policy changed\ngot:  %s\nwant: %s", gotPayload, wantPayload)
	}
}

// TestWorkspaceRateLimitRejectsLegacyFieldsWithoutCompatibility rejects legacy strategy keys fail-closed.
func TestWorkspaceRateLimitRejectsLegacyFieldsWithoutCompatibility(t *testing.T) {
	payload := readContractFixture(t, "rate-limit", "invalid_legacy.json")
	module := fmt.Sprintf(`import { service } from "@fused/services";
export default service("legacy", {
  executionPolicy: {
    rateLimit: %s,
  },
});
`, payload)
	_, err := configfile.Parse([]byte(module), "fused/services/legacy.ts")
	// Legacy rate-limit fields must be rejected strictly at parse time.
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("legacy rate-limit fields must be rejected, got %v", err)
	}
}

// TestWorkspaceRateLimitLeavesDiscriminatorValidationToEngine keeps Engine responsible for algorithm exclusivity checks.
func TestWorkspaceRateLimitLeavesDiscriminatorValidationToEngine(t *testing.T) {
	payload := []byte(`{"version":3,"policies":[{"name":"conflicting","mode":"enforce","unit":"requests","identity":{"inputs":[{"kind":"service_version"}]},"cost":{"default":1,"rules":[]},"algorithm":"fixed_window","fixed_window":{"limit":100,"duration_ms":60000},"token_bucket":{"capacity":10,"refill_units":1,"refill_interval_ms":1000}}]}`)
	module := fmt.Sprintf(`import { service } from "@fused/services";
export default service("mixed", {
  executionPolicy: {
    rateLimit: %s,
  },
});
`, payload)
	parsed, err := configfile.Parse([]byte(module), "fused/services/mixed.ts")
	// Both branches use canonical v3 field names, so CLI passes discriminator checks through to Engine.
	if err != nil {
		t.Fatalf("CLI must not duplicate Engine discriminator validation: %v", err)
	}
	policy := parsed.Workspace.Services["mixed"].ExecutionPolicy.RateLimit.Policies[0]
	// Neither canonical algorithm branch should be stripped by CLI parsing.
	if policy.FixedWindow == nil || policy.TokenBucket == nil {
		t.Fatalf("CLI normalized known algorithm branches: %#v", policy)
	}
}

// TestLoadRun_SingleServiceFile verifies full serviceId, versions, serviceVersionId, and deprecations lower cleanly.
func TestLoadRun_SingleServiceFile(t *testing.T) {
	path := writeFile(t, t.TempDir(), "fused/services/okta.ts", `
import { service } from "@fused/services";

export default service("okta", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  versions: [
    {
      version: "2026-07-01",
      serviceVersionId: "10000000-0000-0000-0000-000000000001",
    },
    "2026-08-01",
  ],
  deprecations: [
    {
      version: "2026-07-01",
      deletionDate: "2026-10-01",
      reason: "migration",
    },
  ],
});
`)

	run, err := configfile.LoadRun(path)
	// Valid TypeScript service module must lower into a canonical workspace config.
	if err != nil {
		t.Fatalf("LoadRun failed: %v", err)
	}
	assertWorkspaceConfigParsed(t, run.Configs[0])
}

// assertWorkspaceConfigParsed verifies serviceId, versions, serviceVersionId, and deprecations after lowering.
func assertWorkspaceConfigParsed(t *testing.T, cfg *configfile.ParsedConfig) {
	t.Helper()
	// Lowered service module must route through the workspace plan/apply surface.
	if cfg.Kind != configfile.KindWorkspace {
		t.Fatalf("kind: got %q", cfg.Kind)
	}
	// ConfigKey must identify the workspace singleton.
	if cfg.ConfigKey != "workspace" {
		t.Errorf("config key: got %q", cfg.ConfigKey)
	}
	versions := cfg.Workspace.Services["okta"].Versions
	// Both object and string shorthand version entries must preserve declared order.
	if len(versions) != 2 || versions[0].Version != "2026-07-01" || versions[1].Version != "2026-08-01" {
		t.Errorf("versions: got %+v", versions)
	}
	// Immutable service UUID must survive lowering.
	if got := cfg.Workspace.Services["okta"].ServiceID; got != "00000000-0000-0000-0000-000000000001" {
		t.Errorf("service_id: got %q", got)
	}
	// Immutable version UUID must survive lowering on the matching version entry.
	if got := versions[0].ServiceVersionID; got != "10000000-0000-0000-0000-000000000001" {
		t.Errorf("service_version_id not parsed: %+v", versions)
	}
	// Deprecation deletionDate must map onto EffectiveAt and inherit serviceId.
	if got := cfg.Workspace.Deprecations; len(got) != 1 || got[0].EffectiveAt != "2026-10-01" || got[0].ServiceID != "00000000-0000-0000-0000-000000000001" {
		t.Errorf("deprecations not parsed: %+v", got)
	}
}

// TestLoadRun_WorkspaceAllowsSlugOnlyService verifies omitted from and serviceId default to an Engine-backed service.
func TestLoadRun_WorkspaceAllowsSlugOnlyService(t *testing.T) {
	path := writeFile(t, t.TempDir(), "fused/services/okta.ts", `
import { service } from "@fused/services";

export default service("okta", {
  version: "2026-07-01",
});
`)

	run, err := configfile.LoadRun(path)
	// Minimal Engine-backed service module with only slug and version must parse cleanly.
	if err != nil {
		t.Fatalf("LoadRun failed: %v", err)
	}
	// ServiceID remains empty until Engine plan resolves or sync captures it.
	if got := run.Configs[0].Workspace.Services["okta"].ServiceID; got != "" {
		t.Fatalf("expected slug-only service_id to remain empty before Engine plan, got %q", got)
	}
}

// TestWorkspaceExecutionPolicyTimeoutValidation verifies timeoutMs accepts positive integers and rejects zero.
func TestWorkspaceExecutionPolicyTimeoutValidation(t *testing.T) {
	valid := writeFile(t, t.TempDir(), "fused/services/stripe.ts", `
import { service } from "@fused/services";
export default service("stripe", {
  executionPolicy: {
    timeoutMs: 45000,
  },
});
`)
	parsed, err := configfile.ParseFile(valid)
	// Positive timeoutMs must pass validation and preserve exact value.
	if err != nil {
		t.Fatalf("valid timeoutMs: %v", err)
	}
	timeoutMs := parsed.Workspace.Services["stripe"].ExecutionPolicy.TimeoutMs
	// Timeout pointer must hold the configured millisecond value.
	if timeoutMs == nil || *timeoutMs != 45000 {
		t.Fatalf("timeout_ms = %v, want 45000", timeoutMs)
	}

	invalid := writeFile(t, t.TempDir(), "fused/services/stripe.ts", `
import { service } from "@fused/services";
export default service("stripe", {
  executionPolicy: {
    timeoutMs: 0,
  },
});
`)
	// Zero timeoutMs must fail closed during parsing.
	if _, err := configfile.ParseFile(invalid); err == nil || !strings.Contains(err.Error(), "timeout_ms") {
		t.Fatalf("invalid timeout error = %v", err)
	}
}

// TestWorkspaceExecutionPolicyServerVariablesValidation enforces safe serverVariables keys and values.
func TestWorkspaceExecutionPolicyServerVariablesValidation(t *testing.T) {
	valid := writeFile(t, t.TempDir(), "fused/services/confluence.ts", `
import { service } from "@fused/services";
export default service("confluence", {
  executionPolicy: {
    serverVariables: {
      "your-domain": "acme",
      region: "eu1",
    },
  },
});
`)
	parsed, err := configfile.ParseFile(valid)
	// Valid serverVariables map must parse without altering keys or values.
	if err != nil {
		t.Fatalf("valid serverVariables: %v", err)
	}
	variables := parsed.Workspace.Services["confluence"].ExecutionPolicy.ServerVariables
	// Both server variable entries must survive lowering verbatim.
	if !reflect.DeepEqual(variables, map[string]string{"your-domain": "acme", "region": "eu1"}) {
		t.Fatalf("server_variables = %#v", variables)
	}

	invalidCases := []string{
		`"bad name": "acme"`,
		`tenant: "evil/path"`,
	}
	for _, entry := range invalidCases {
		path := writeFile(t, t.TempDir(), "fused/services/confluence.ts", fmt.Sprintf(`
import { service } from "@fused/services";
export default service("confluence", {
  executionPolicy: {
    serverVariables: {
      %s,
    },
  },
});
`, entry))
		// Malformed serverVariables names or path-traversing values must fail closed.
		if _, err := configfile.ParseFile(path); err == nil || !strings.Contains(err.Error(), "server_variables") {
			t.Fatalf("invalid serverVariables %q error = %v", entry, err)
		}
	}
}

// TestWorkspaceProfileMaterialsResolvesBindingEnvOutOfBand proves plan data keeps env references while apply resolves them locally.
func TestWorkspaceProfileMaterialsResolvesBindingEnvOutOfBand(t *testing.T) {
	t.Setenv("SHOPIFY_API_VERSION", "2026-07")
	t.Setenv("SHOPIFY_REGION", "us-east")
	path := writeFile(t, t.TempDir(), "fused/services/shopify.ts", `
import { service } from "@fused/services";

export default service("shopify", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  versions: [
    {
      version: "2026-07-01",
      connectionProfiles: [
        {
          authType: "oauth",
          profile: {
            authType: "oauth",
            resourceInput: {
              fields: [{ name: "shop", required: true }],
              baseUrlTemplate: "https://{shop}.myshopify.com",
              resourceType: "shop",
              allowedHosts: ["*.myshopify.com"],
            },
            bindings: [
              {
                value: "$SHOPIFY_API_VERSION",
                location: "header",
                name: "X-Shopify-API-Version",
                mode: "force",
              },
              {
                value: "${env.SHOPIFY_REGION}",
                location: "header",
                name: "X-Shopify-Region",
                mode: "force",
              },
            ],
          },
        },
      ],
    },
  ],
});
`)
	parsed, err := configfile.ParseFile(path)
	// Valid TypeScript connection profile with env binding references must parse cleanly.
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
	}
	materials, err := parsed.WorkspaceProfileMaterials()
	// Apply-time material extraction must resolve both $VAR and ${env.VAR} references from environment.
	if err != nil {
		t.Fatalf("WorkspaceProfileMaterials: %v", err)
	}
	// Both resolved binding values must be present for apply handoff.
	if materials["shopify"].BindingValues["SHOPIFY_API_VERSION"] != "2026-07" ||
		materials["shopify"].BindingValues["SHOPIFY_REGION"] != "us-east" {
		t.Fatalf("profile binding env was not handed off: %#v", materials["shopify"])
	}
}

// TestWorkspaceConnectionProfileDetachRequiresExclusiveIntent prevents simultaneous profile replacement and reset.
func TestWorkspaceConnectionProfileDetachRequiresExclusiveIntent(t *testing.T) {
	dir := t.TempDir()
	valid := writeFile(t, dir, "detach.ts", `
import { service } from "@fused/services";
export default service("jira", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  versions: [
    {
      version: "2026-07-01",
      connectionProfiles: [
        { authType: "oauth", reset: true },
      ],
    },
  ],
});
`)
	// Standalone reset intent must be accepted.
	if _, err := configfile.ParseFile(valid); err != nil {
		t.Fatalf("valid profile detach: %v", err)
	}
	conflict := writeFile(t, dir, "detach-conflict.ts", `
import { service } from "@fused/services";
export default service("jira", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  versions: [
    {
      version: "2026-07-01",
      connectionProfiles: [
        {
          authType: "oauth",
          profileId: "00000000-0000-0000-0000-000000000002",
          reset: true,
        },
      ],
    },
  ],
});
`)
	// Combining reset: true with profileId must fail closed.
	if _, err := configfile.ParseFile(conflict); err == nil {
		t.Fatal("profile detach with profileId was accepted")
	}
}

// TestWorkspaceConnectionProfileValidatesOAuth2FlowSelection verifies allowed OAuth2 flow choices and authType coupling.
func TestWorkspaceConnectionProfileValidatesOAuth2FlowSelection(t *testing.T) {
	tests := []struct {
		name    string
		auth    string
		flow    string
		wantErr bool
	}{
		{name: "authorization code", auth: "oauth", flow: "authorizationCode"},
		{name: "client credentials", auth: "oauth2", flow: "clientCredentials"},
		{name: "unknown flow", auth: "oauth", flow: "deviceCode", wantErr: true},
		{name: "non oauth", auth: "mtls", flow: "authorizationCode", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeOAuth2FlowWorkspace(t, test.auth, test.flow)
			_, err := configfile.ParseFile(path)
			// Parse result must match the expected flow validation outcome.
			if (err != nil) != test.wantErr {
				t.Fatalf("ParseFile error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

// TestWorkspaceVersionRetainsInlineOAuthProfileWithTimeout proves the live Jira config shape survives TS parsing intact.
func TestWorkspaceVersionRetainsInlineOAuthProfileWithTimeout(t *testing.T) {
	parsed, err := configfile.Parse([]byte(`
import { service } from "@fused/services";

export default service("jira", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  versions: [
    {
      version: "2026-08-01",
      serviceVersionId: "00000000-0000-0000-0000-000000000002",
      executionPolicy: { timeoutMs: 60000 },
      connectionProfiles: [
        {
          authType: "oauth",
          profile: {
            authType: "oauth",
            authName: "JiraOAuth",
            oauth2Flow: "authorizationCode",
            resourceDiscovery: {
              version: 1,
              stage: "post_auth",
              operationId: "getAccessibleResources",
              server: "api",
              idPath: "$[*].id",
              namePath: "$[*].name",
              scopesPath: "$[*].scopes",
              baseUrlTemplate: "https://api.atlassian.com/ex/jira/{id}",
              resourceType: "jira_site",
              autoRun: "after_oauth_callback",
              lifecycle: "authoritative",
              allowedHosts: ["api.atlassian.com"],
            },
            bindings: [
              {
                value: "${resource.base_url}",
                location: "base_url",
                mode: "force",
                operations: ["listProjects", "listCreateIssueTypes", "getCreateFieldMetadata", "createIssue"],
              },
            ],
          },
        },
      ],
    },
  ],
});
`), "fused/services/jira.ts")
	// Valid raw profile entries must survive TS parsing without Engine-owned reinterpretation.
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	version := parsed.Workspace.Services["jira"].Versions[0]
	assertJiraVersionPolicyFixture(t, version.ExecutionPolicy)
	profile := decodeJiraProfileFixture(t, version.ConnectionProfiles)
	// Lowered Jira profile must match the exact expected snake_case wire contract.
	if !reflect.DeepEqual(profile, expectedJiraProfileFixture()) {
		t.Fatalf("inline Jira profile changed: %#v", profile)
	}
}

// TestWorkspaceConnectionProfileRetainsOuterAuthName proves outer authName survives TS parsing alongside nested profile identity.
func TestWorkspaceConnectionProfileRetainsOuterAuthName(t *testing.T) {
	parsed, err := configfile.Parse([]byte(`
import { service } from "@fused/services";

export default service("jira", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  versions: [
    {
      version: "2026-08-01",
      connectionProfiles: [
        {
          authType: "oauth",
          authName: "JiraOAuth",
          profile: {
            authType: "oauth",
            authName: "JiraOAuth",
          },
        },
      ],
    },
  ],
});
`), "fused/services/jira.ts")
	// Valid outer authName selector must parse cleanly.
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	entry := parsed.Workspace.Services["jira"].Versions[0].ConnectionProfiles[0]
	// The outer selector is separate from the nested runtime profile identity.
	if entry["auth_name"] != "JiraOAuth" {
		t.Fatalf("outer auth_name changed during parsing: %#v", entry)
	}
	payload, err := json.Marshal(parsed.Workspace)
	// Plan marshaling must carry the same selector to Engine unchanged.
	if err != nil || !strings.Contains(string(payload), `"auth_name":"JiraOAuth"`) {
		t.Fatalf("outer auth_name changed during JSON transport: payload=%s err=%v", payload, err)
	}
}

type jiraProfileFixture struct {
	AuthType          string                       `json:"auth_type"`
	AuthName          string                       `json:"auth_name"`
	OAuth2Flow        string                       `json:"oauth2_flow"`
	ResourceDiscovery jiraResourceDiscoveryFixture `json:"resource_discovery"`
	Bindings          []jiraBindingFixture         `json:"bindings"`
}

type jiraResourceDiscoveryFixture struct {
	Version         int      `json:"version"`
	Stage           string   `json:"stage"`
	OperationID     string   `json:"operation_id"`
	Server          string   `json:"server"`
	IDPath          string   `json:"id_path"`
	NamePath        string   `json:"name_path"`
	ScopesPath      string   `json:"scopes_path"`
	BaseURLTemplate string   `json:"base_url_template"`
	ResourceType    string   `json:"resource_type"`
	AutoRun         string   `json:"auto_run"`
	Lifecycle       string   `json:"lifecycle"`
	AllowedHosts    []string `json:"allowed_hosts"`
}

type jiraBindingFixture struct {
	Value      string   `json:"value"`
	Location   string   `json:"location"`
	Mode       string   `json:"mode"`
	Operations []string `json:"operations"`
}

// assertJiraVersionPolicyFixture requires only the intended local timeout.
func assertJiraVersionPolicyFixture(t *testing.T, policy *configfile.ExecutionPolicy) {
	t.Helper()
	// Timeout must survive lowering without defaulting or altering value.
	if policy == nil || policy.TimeoutMs == nil || *policy.TimeoutMs != 60000 {
		t.Fatalf("timeout-only version policy was not retained: %#v", policy)
	}
	// Unspecified retry fields must remain nil.
	if policy.Retry != nil || policy.RetryConfig != nil {
		t.Fatalf("unexpected retry policy: %#v", policy)
	}
}

// decodeJiraProfileFixture extracts the exact inline profile from lowered CLI config data.
func decodeJiraProfileFixture(t *testing.T, intents []map[string]interface{}) jiraProfileFixture {
	t.Helper()
	// Exactly one oauth profile intent must be present.
	if len(intents) != 1 || intents[0]["auth_type"] != "oauth" {
		t.Fatalf("inline OAuth profile intent was not retained: %#v", intents)
	}
	encoded, err := json.Marshal(intents[0]["profile"])
	// Re-encoding nested profile map must succeed for typed comparison.
	if err != nil {
		t.Fatal(err)
	}
	var profile jiraProfileFixture
	// Decoding into the typed contract verifies exact wire key names.
	if err := json.Unmarshal(encoded, &profile); err != nil {
		t.Fatal(err)
	}
	return profile
}

// expectedJiraProfileFixture returns the tenant-neutral routing contract expected by Engine.
func expectedJiraProfileFixture() jiraProfileFixture {
	return jiraProfileFixture{
		AuthType: "oauth", AuthName: "JiraOAuth", OAuth2Flow: "authorizationCode",
		ResourceDiscovery: jiraResourceDiscoveryFixture{
			Version: 1, Stage: "post_auth", OperationID: "getAccessibleResources", Server: "api",
			IDPath: "$[*].id", NamePath: "$[*].name", ScopesPath: "$[*].scopes",
			BaseURLTemplate: "https://api.atlassian.com/ex/jira/{id}", ResourceType: "jira_site",
			AutoRun: "after_oauth_callback", Lifecycle: "authoritative", AllowedHosts: []string{"api.atlassian.com"},
		},
		Bindings: []jiraBindingFixture{{
			Value: "${resource.base_url}", Location: "base_url", Mode: "force",
			Operations: []string{"listProjects", "listCreateIssueTypes", "getCreateFieldMetadata", "createIssue"},
		}},
	}
}

// writeOAuth2FlowWorkspace creates a TypeScript service fixture testing a single authType/oauth2Flow pair.
func writeOAuth2FlowWorkspace(t *testing.T, authType, flow string) string {
	t.Helper()
	return writeFile(t, t.TempDir(), "fused/services/example.ts", fmt.Sprintf(`
import { service } from "@fused/services";
export default service("example", {
  versions: [
    {
      version: "v1",
      connectionProfiles: [
        {
          authType: %q,
          profile: {
            authType: %q,
            oauth2Flow: %q,
          },
        },
      ],
    },
  ],
});
`, authType, authType, flow))
}

// TestLoadRun_DiscoversTypeScriptFoldersInOrder verifies services precede apps and grants, while ignoring legacy YAML files.
func TestLoadRun_DiscoversTypeScriptFoldersInOrder(t *testing.T) {
	dir := t.TempDir()
	writeServiceModule(t, dir, "fused/services/okta.ts", "okta")
	writeAppModule(t, dir, "fused/apps/security.ts", "security", "1.0.0")
	writeGrantModule(t, dir, "fused/grants/ci.ts", "ci-runner")
	// Legacy YAML files under .fused/ must be ignored completely by default discovery.
	writeFile(t, dir, ".fused/workspace.yaml", "apiVersion: fused/v1\nkind: workspace\nservices:\n  legacy:\n    versions: [{version: v1}]\n")

	oldwd, err := os.Getwd()
	// Capture current directory so cleanup restores process state reliably.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Enter fixture directory to test default TypeScript discovery.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	run, err := configfile.LoadRun("")
	// Services, apps, and grants must all be discovered cleanly without reading legacy YAML.
	if err != nil {
		t.Fatalf("LoadRun failed: %v", err)
	}
	// Discovery must yield workspace, then app, then grant in deterministic dependency order.
	if len(run.Configs) != 3 {
		t.Fatalf("expected 3 configs, got %d", len(run.Configs))
	}
	// Ordering guarantees services plan before apps, and apps plan before grants.
	if run.Configs[0].Kind != configfile.KindWorkspace ||
		run.Configs[1].Kind != configfile.KindUnifiedApp ||
		run.Configs[2].Kind != configfile.KindGrant {
		t.Fatalf("unexpected kind order: %q, %q, %q", run.Configs[0].Kind, run.Configs[1].Kind, run.Configs[2].Kind)
	}
	// Legacy YAML service must never leak into the discovered workspace config.
	if _, leaked := run.Configs[0].Workspace.Services["legacy"]; leaked {
		t.Fatalf("legacy .fused/workspace.yaml leaked into discovery: %#v", run.Configs[0].Workspace.Services)
	}
}

// TestLoadRun_RejectsDuplicateConfigIdentities prevents two app modules from declaring the same name and version.
func TestLoadRun_RejectsDuplicateConfigIdentities(t *testing.T) {
	dir := t.TempDir()
	writeAppModule(t, dir, "fused/apps/one.ts", "security", "1.0.0")
	writeAppModule(t, dir, "fused/apps/two.ts", "security", "1.0.0")

	oldwd, err := os.Getwd()
	// Capture current directory so cleanup restores process state reliably.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Enter fixture directory to exercise duplicate identity rejection.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	_, err = configfile.LoadRun("")
	// Duplicate immutable identities must fail closed before planning.
	if err == nil || !strings.Contains(err.Error(), "duplicate config identity") {
		t.Fatalf("expected duplicate config identity error, got %v", err)
	}
}

// TestLoadRun_DiscoversMultipleUnifiedAppVersions verifies distinct immutable app versions coexist cleanly.
func TestLoadRun_DiscoversMultipleUnifiedAppVersions(t *testing.T) {
	dir := t.TempDir()
	writeAppModule(t, dir, "fused/apps/security-v1.ts", "security", "1.0.0")
	writeAppModule(t, dir, "fused/apps/security-v2.ts", "security", "2.0.0")

	oldwd, err := os.Getwd()
	// Capture current directory so cleanup restores process state reliably.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Enter fixture directory to verify multi-version discovery.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	run, err := configfile.LoadRun("")
	// Distinct versions of the same app family must both load cleanly.
	if err != nil {
		t.Fatalf("LoadRun failed: %v", err)
	}
	// Expect exactly two versioned app configs in deterministic order.
	if len(run.Configs) != 2 || run.Configs[0].ConfigKey != "unified_app:security:1.0.0" || run.Configs[1].ConfigKey != "unified_app:security:2.0.0" {
		t.Fatalf("unexpected discovered configs: %#v", run.Configs)
	}
}

// TestLoadRunComposesServiceModules proves default discovery merges multiple fused/services/*.ts files into one workspace config.
func TestLoadRunComposesServiceModules(t *testing.T) {
	dir := t.TempDir()
	writeServiceModule(t, dir, "fused/services/stripe.ts", "stripe")
	writeServiceModule(t, dir, "fused/services/payments/github.ts", "github")
	oldWorkingDir, err := os.Getwd()
	// Capture working directory so cleanup restores process state.
	if err != nil {
		t.Fatal(err)
	}
	// LoadRun discovers relative to the current working directory.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWorkingDir) })

	run, err := configfile.LoadRun("")
	// Composing non-overlapping service modules must succeed.
	if err != nil {
		t.Fatalf("LoadRun() error = %v", err)
	}
	// All service modules collapse into one composed workspace request.
	if len(run.Configs) != 1 || run.Configs[0].Workspace == nil {
		t.Fatalf("expected one composed workspace config, got %#v", run.Configs)
	}
	// Both services must appear in the composed workspace map.
	if len(run.Configs[0].Workspace.Services) != 2 {
		t.Fatalf("expected both service modules, got %#v", run.Configs[0].Workspace.Services)
	}
	// Composed workspace path identifies fused/services as the canonical source root.
	if run.Configs[0].Path != filepath.Join("fused", "services") {
		t.Fatalf("composed path = %q", run.Configs[0].Path)
	}
}

// TestLoadRunRejectsDuplicateServiceModules prevents two TypeScript service modules from declaring the same slug.
func TestLoadRunRejectsDuplicateServiceModules(t *testing.T) {
	dir := t.TempDir()
	writeServiceModule(t, dir, "fused/services/stripe.ts", "stripe")
	writeServiceModule(t, dir, "fused/services/payments.ts", "stripe")
	oldWorkingDir, err := os.Getwd()
	// Capture working directory so cleanup restores process state.
	if err != nil {
		t.Fatal(err)
	}
	// Enter fixture root so default discovery scans both files.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWorkingDir) })

	_, err = configfile.LoadRun("")
	// Duplicate service declarations across TS modules must fail closed.
	if err == nil || !strings.Contains(err.Error(), "declared in both") {
		t.Fatalf("duplicate service module error = %v", err)
	}
}

// writeServiceModule writes a minimal valid TypeScript service module under dir/rel.
func writeServiceModule(t *testing.T, dir, rel, slug string) {
	t.Helper()
	writeFile(t, dir, rel, fmt.Sprintf(`
import { service } from "@fused/services";

export default service(%q, {
  version: "v1",
});
`, slug))
}

// writeAppModule writes a minimal valid TypeScript Fused App module under dir/rel.
func writeAppModule(t *testing.T, dir, rel, name, version string) {
	t.Helper()
	writeFile(t, dir, rel, fmt.Sprintf(`
import { app, useFunction } from "@fused/app";

export default app(%q, { version: %q }, () => {
  const audit = useFunction("audit", async () => ({ ok: true }));
  return { audit };
});
`, name, version))
}

// writeGrantModule writes a minimal valid TypeScript Execution Grant module under dir/rel.
func writeGrantModule(t *testing.T, dir, rel, name string) {
	t.Helper()
	writeFile(t, dir, rel, fmt.Sprintf(`
import { grant } from "@fused/runtime";

export default grant(%q, {
  bucket: "prod",
  allow: ["security:audit"],
  allowStaticTokens: true,
});
`, name))
}

// writeFile creates any missing parent directories and writes trimmed test fixture contents.
func writeFile(t *testing.T, dir, rel, body string) string {
	t.Helper()
	path := filepath.Join(dir, rel)
	// Ensure fixture parent folders exist before writing.
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	// Persist the fixture with standard test permissions.
	if err := os.WriteFile(path, []byte(strings.TrimSpace(body)+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}
