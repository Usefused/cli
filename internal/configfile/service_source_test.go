package configfile_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
)

// TestParseServiceSource_ValidSpecAndEngineModules verifies single-declaration spec onboarding and `from.engine` extensions.
func TestParseServiceSource_ValidSpecAndEngineModules(t *testing.T) {
	// Spec onboarding module with version, ownerTeam, public, headers, auth, security, cache, and method-shorthand after hooks.
	specSource := `import { service, usePii } from "@fused/services";

// Comments mentioning defineServiceSource("ignored", {}) and useService("ignored") must not trigger removal checks.
export default service("acme-billing", {
  from: { openapi: "../specs/acme-billing.yaml" },
  version: "1.0.0",
  ownerTeam: "team-billing",
  public: false,
  headers: { "X-Api-Version": "2026-01" },
  auth: { bearer: { scheme: "bearer" } },
  security: [["bearer"]],
  cache: { ttl: "5m" },
  after() {
    usePii({
      fields: {
        "$.customer.phoneNumber": true,
      },
    });
    usePii({
      mcpOnly: false,
      service: "presidio@1.0.0:anonymize",
      onFailure: "block",
    });
  },
});
`
	parsed, err := configfile.Parse([]byte(specSource), "fused/services/acme-billing.ts")
	// Valid spec onboarding module must lower into a KindWorkspace (type: services) document.
	if err != nil {
		t.Fatalf("Parse valid spec .ts service failed: %v", err)
	}
	// Verify document kind, discriminator type, and target service presence.
	if parsed.Kind != configfile.KindWorkspace || parsed.Workspace == nil || parsed.Workspace.Type != configfile.KindServices {
		t.Fatalf("unexpected parsed service config: %#v", parsed)
	}
	// Spec-backed services must attach their extracted ServiceSourceDecl onto ParsedConfig.ServiceSources for automatic plan/apply import.
	if len(parsed.ServiceSources) != 1 || parsed.ServiceSources[0].Name != "acme-billing" || parsed.ServiceSources[0].FromKind != "openapi" || parsed.ServiceSources[0].SourceFile != "fused/services/acme-billing.ts" {
		t.Fatalf("unexpected spec ServiceSources: %#v", parsed.ServiceSources)
	}
	svc, ok := parsed.Workspace.Services["acme-billing"]
	// Spec onboarding lowers onto its own slug with explicit version, owner_team, public, and 2 ordered after hooks.
	if !ok || len(svc.Versions) != 1 || svc.Versions[0].Version != "1.0.0" {
		t.Fatalf("unexpected lowered spec service versions: %#v", svc)
	}
	if svc.OwnerTeam == nil || *svc.OwnerTeam != "team-billing" {
		t.Fatalf("OwnerTeam = %v, want team-billing", svc.OwnerTeam)
	}
	if svc.Public == nil || *svc.Public != false {
		t.Fatalf("Public = %v, want false", svc.Public)
	}
	if svc.ExecutionPolicy == nil || len(svc.ExecutionPolicy.AfterHooks) != 2 {
		t.Fatalf("expected 2 after hooks on acme-billing, got %#v", svc.ExecutionPolicy)
	}

	// Verify JSON wire serialization emits owner_team inside services map for Engine /workspace/config/plan.
	raw, err := json.Marshal(parsed.Workspace)
	// Wire serialization must succeed cleanly for Engine transport.
	if err != nil {
		t.Fatalf("marshal workspace: %v", err)
	}
	if !strings.Contains(string(raw), `"owner_team":"team-billing"`) {
		t.Fatalf("marshaled workspace missing owner_team: %s", raw)
	}

	// Engine extension without version pin leaves Versions nil so Engine resolves the latest visible Registry version.
	engineLatest := `import { service, usePii } from "@fused/services";
export default service("stripe", {
  from: { engine: "stripe" },
  ownerTeam: "team-payments",
  after: () => {
    usePii({ fields: { "$.customer.email": true } });
  },
});
`
	parsedEngineLatest, err := configfile.Parse([]byte(engineLatest), "fused/services/stripe.ts")
	// Unpinned engine extension must parse cleanly onto "stripe" with Versions omitted.
	if err != nil {
		t.Fatalf("Parse unpinned engine extension failed: %v", err)
	}
	// Engine extensions do not need spec import and must leave ServiceSources empty.
	if len(parsedEngineLatest.ServiceSources) != 0 {
		t.Fatalf("expected empty ServiceSources for from.engine extension, got %#v", parsedEngineLatest.ServiceSources)
	}
	stripeLatest, ok := parsedEngineLatest.Workspace.Services["stripe"]
	if !ok || len(stripeLatest.Versions) != 0 || stripeLatest.OwnerTeam == nil || *stripeLatest.OwnerTeam != "team-payments" || stripeLatest.ExecutionPolicy == nil || len(stripeLatest.ExecutionPolicy.AfterHooks) != 1 {
		t.Fatalf("unexpected lowered unpinned engine service: %#v", stripeLatest)
	}

	// Custom alias extending a version-pinned Engine service must lower onto the underlying Registry slug and version.
	aliasEngine := `import { service } from "@fused/services";
export default service("payments-stripe", {
  from: { engine: "stripe@2024-06-20" },
  ownerTeam: "team-payments",
  public: true,
});
`
	parsedAlias, err := configfile.Parse([]byte(aliasEngine), "fused/services/payments-stripe.ts")
	// Engine alias extension must lower onto "stripe" rather than emitting the local alias slug.
	if err != nil {
		t.Fatalf("Parse aliased engine extension failed: %v", err)
	}
	if _, hasAlias := parsedAlias.Workspace.Services["payments-stripe"]; hasAlias {
		t.Fatalf("unexpected local alias slug in Workspace.Services: %#v", parsedAlias.Workspace.Services)
	}
	stripePinned, ok := parsedAlias.Workspace.Services["stripe"]
	if !ok || len(stripePinned.Versions) != 1 || stripePinned.Versions[0].Version != "2024-06-20" || stripePinned.Public == nil || !*stripePinned.Public {
		t.Fatalf("unexpected lowered pinned engine alias: %#v", stripePinned)
	}

	// Scoped Engine target `@acme/billing@1.0.0` with matching explicit `version: "1.0.0"` must lower cleanly.
	scopedEngine := `import { service } from "@fused/services";
export default service("internal-billing", {
  from: { engine: "@acme/billing@1.0.0" },
  version: "1.0.0",
  ownerTeam: "team-billing",
});
`
	parsedScoped, err := configfile.Parse([]byte(scopedEngine), "fused/services/internal-billing.ts")
	// Scoped Engine target with matching version must parse onto "@acme/billing" version "1.0.0".
	if err != nil {
		t.Fatalf("Parse scoped engine extension failed: %v", err)
	}
	scopedSvc, ok := parsedScoped.Workspace.Services["@acme/billing"]
	if !ok || len(scopedSvc.Versions) != 1 || scopedSvc.Versions[0].Version != "1.0.0" {
		t.Fatalf("unexpected lowered scoped engine service: %#v", scopedSvc)
	}

	// Engine extension pinning version solely via options.version (when from.engine omits @version) must honor options.version.
	optVersionEngine := `export default service("stripe", {
  from: { engine: "stripe" },
  version: "2024-06-20",
});`
	parsedOptVer, err := configfile.Parse([]byte(optVersionEngine), "fused/services/stripe-ver.ts")
	// Options-level version pin on unversioned from.engine must lower onto Versions.
	if err != nil {
		t.Fatalf("Parse engine extension with options.version failed: %v", err)
	}
	optVerSvc := parsedOptVer.Workspace.Services["stripe"]
	// Verify options.version populated the lowered Versions list when from.engine omitted @version.
	if len(optVerSvc.Versions) != 1 || optVerSvc.Versions[0].Version != "2024-06-20" {
		t.Fatalf("unexpected lowered engine service with options.version: %#v", optVerSvc)
	}
	// Omitting `from` defaults to an Engine-backed service referencing the top-level slug cleanly.
	omittedFrom := `export default service("stripe", {
  version: "2026-09-30.endive",
  ownerTeam: "team-payments",
});`
	parsedOmittedFrom, err := configfile.Parse([]byte(omittedFrom), "fused/services/stripe-omitted.ts")
	// Omitted `from` must lower onto an Engine-backed service entry with zero ServiceSources.
	if err != nil {
		t.Fatalf("Parse service with omitted from failed: %v", err)
	}
	if len(parsedOmittedFrom.ServiceSources) != 0 {
		t.Fatalf("expected empty ServiceSources when from is omitted, got %#v", parsedOmittedFrom.ServiceSources)
	}
	omittedSvc := parsedOmittedFrom.Workspace.Services["stripe"]
	if len(omittedSvc.Versions) != 1 || omittedSvc.Versions[0].Version != "2026-09-30.endive" || omittedSvc.OwnerTeam == nil || *omittedSvc.OwnerTeam != "team-payments" {
		t.Fatalf("unexpected lowered omitted-from service: %#v", omittedSvc)
	}
}

// TestParseServiceSource_DeclarativeWorkspaceOptions verifies serviceId, versions, executionPolicy (camelCase + snake_case),
// connectionProfiles (with ${env.*} material extraction), and deprecations lowering on TypeScript service(...).
func TestParseServiceSource_DeclarativeWorkspaceOptions(t *testing.T) {
	t.Setenv("STRIPE_ENV_HEADER", "live-2026")
	src := `import { service } from "@fused/services";

export default service("stripe", {
  serviceId: "00000000-0000-4000-8000-000000000001",
  ownerTeam: "team-payments",
  public: true,
  versions: [
    "2026-08-01",
    {
      version: "2026-09-30.endive",
      serviceVersionId: "10000000-0000-4000-8000-000000000001",
      public: false,
      executionPolicy: {
        timeoutMs: 30000,
        baseUrl: "https://api.stripe.com",
      },
      connectionProfiles: [
        {
          authType: "oauth",
          authName: "StripeOAuth",
          public: true,
          profile: {
            authType: "oauth",
            oauth2Flow: "authorizationCode",
            bindings: [
              { value: "${env.STRIPE_ENV_HEADER}", location: "header", name: "X-Stripe-Env", mode: "force" },
            ],
          },
        },
      ],
    },
  ],
  executionPolicy: {
    public: true,
    timeoutMs: 45000,
    serverVariables: {
      accountId: "acct_123",
    },
    eventExtractionPath: "$.type",
    incomingWebhookConfig: {
      authType: "hmac_signature",
      signatureHeader: "Stripe-Signature",
      verificationHeaders: ["Stripe-Signature"],
    },
  },
  deprecations: [
    {
      version: "2026-08-01",
      deletionDate: "2026-12-31",
      replacement: "2026-09-30.endive",
    },
  ],
});
`
	parsed, err := configfile.Parse([]byte(src), "fused/services/stripe.ts")
	// All ported workspace/service options must parse and validate cleanly on TypeScript service(...).
	if err != nil {
		t.Fatalf("Parse declarative TS service failed: %v", err)
	}
	svc := parsed.Workspace.Services["stripe"]
	// Verify immutable serviceId, ownership, visibility, versions, and service-level execution policy.
	if svc.ServiceID != "00000000-0000-4000-8000-000000000001" || svc.Public == nil || !*svc.Public || len(svc.Versions) != 2 {
		t.Fatalf("unexpected lowered service: %#v", svc)
	}
	if svc.Versions[0].Version != "2026-08-01" || svc.Versions[1].Version != "2026-09-30.endive" || svc.Versions[1].ServiceVersionID != "10000000-0000-4000-8000-000000000001" {
		t.Fatalf("unexpected versions: %#v", svc.Versions)
	}
	if svc.Versions[1].Public == nil || *svc.Versions[1].Public != false {
		t.Fatalf("expected version[1].Public=false, got %#v", svc.Versions[1].Public)
	}
	if svc.Versions[1].ExecutionPolicy == nil || svc.Versions[1].ExecutionPolicy.TimeoutMs == nil || *svc.Versions[1].ExecutionPolicy.TimeoutMs != 30000 || svc.Versions[1].ExecutionPolicy.BaseURL == nil || *svc.Versions[1].ExecutionPolicy.BaseURL != "https://api.stripe.com" {
		t.Fatalf("unexpected version[1].ExecutionPolicy: %#v", svc.Versions[1].ExecutionPolicy)
	}
	if svc.ExecutionPolicy == nil || svc.ExecutionPolicy.ServerVariables["accountId"] != "acct_123" || svc.ExecutionPolicy.IncomingWebhookConfig == nil || svc.ExecutionPolicy.IncomingWebhookConfig.SignatureHeader != "Stripe-Signature" {
		t.Fatalf("unexpected service ExecutionPolicy: %#v", svc.ExecutionPolicy)
	}
	// Verify deprecation inherited enclosing serviceId and folded replacement into Reason cleanly.
	if len(parsed.Workspace.Deprecations) != 1 || parsed.Workspace.Deprecations[0].ServiceID != svc.ServiceID || parsed.Workspace.Deprecations[0].EffectiveAt != "2026-12-31" || parsed.Workspace.Deprecations[0].Reason != "Replaced by 2026-09-30.endive" {
		t.Fatalf("unexpected deprecations: %#v", parsed.Workspace.Deprecations)
	}
	// Verify ${env.*} apply-time material extraction resolves STRIPE_ENV_HEADER cleanly.
	materials, err := parsed.WorkspaceProfileMaterials()
	if err != nil {
		t.Fatalf("WorkspaceProfileMaterials failed: %v", err)
	}
	if materials["stripe"].BindingValues["STRIPE_ENV_HEADER"] != "live-2026" {
		t.Fatalf("unexpected profile materials: %#v", materials)
	}
}

// TestParseServiceSource_FailClosedCases checks every invalid single-declaration TS service failure and zero-fallback rejection.
func TestParseServiceSource_FailClosedCases(t *testing.T) {
	cases := []struct {
		name   string
		source string
		want   string
	}{
		{name: "empty file", source: "  \n\t ", want: "must not be empty"},
		{name: "missing export default service", source: `export const x = 1;`, want: "expected export default service("},
		{name: "duplicate export default service", source: `export default service("a", { from: { engine: "a" } }); export default service("b", { from: { engine: "b" } });`, want: "multiple export default service"},
		{name: "removed defineServiceSource call", source: `defineServiceSource("stripe", { from: { openapi: "./s.yaml" } }); export default service("stripe", { from: { engine: "stripe" } });`, want: `defineServiceSource(...) has been removed; declare services with export default service("<slug>", { from: ... })`},
		{name: "removed aliased defineServiceSource call", source: `import { defineServiceSource as defSrc, service } from "@fused/services"; defSrc("stripe", { from: { openapi: "./s.yaml" } }); export default service("stripe", { from: { engine: "stripe" } });`, want: `defineServiceSource(...) has been removed`},
		{name: "removed useService call", source: `export function u() { return useService("stripe@1.0.0"); } export default service("stripe", { from: { engine: "stripe" } });`, want: `useService(...) has been removed; extend an existing service with export default service("<slug>", { from: { engine: "<target>" } })`},
		{name: "removed generic useService call", source: `export function u() { return useService<Stripe>("stripe"); } export default service("stripe", { from: { engine: "stripe" } });`, want: `useService(...) has been removed`},
		{name: "removed 3-arg factory callback", source: `export default service("stripe", { from: { engine: "stripe" } }, () => ({}));`, want: "service(...) accepts exactly 2 arguments (name, options); factory callbacks have been removed"},
		{name: "missing second argument", source: `export default service("stripe");`, want: "service(...) accepts exactly 2 arguments (name, options)"},
		{name: "invalid uppercase slug", source: `export default service("Stripe", { from: { engine: "stripe" } });`, want: "invalid Service slug"},
		{name: "auth without spec from", source: `export default service("stripe", { version: "1.0.0", auth: { bearer: true } });`, want: "auth/security cannot be used with from.engine"},
		{name: "version and versions conflict", source: `export default service("stripe", { version: "1.0.0", versions: ["2.0.0"] });`, want: `cannot specify both "version" and "versions"`},
		{name: "from.engine version and versions conflict", source: `export default service("stripe", { from: { engine: "stripe@1.0.0" }, versions: ["1.0.0"] });`, want: `cannot combine from.engine @version with "versions"`},
		{name: "after and executionPolicy.afterHooks conflict", source: `export default service("stripe", { executionPolicy: { afterHooks: [{ kind: "pii", fields: { "$.a": true } }] }, after() { usePii({ fields: { "$.b": true } }); } });`, want: `cannot declare both "after()" and "executionPolicy.afterHooks"`},
		{name: "connectionProfiles without version", source: `export default service("stripe", { connectionProfiles: [{ authType: "oauth", reset: true }] });`, want: `requires "version" or "versions"`},
		{name: "conflicting camel and snake executionPolicy keys", source: `export default service("stripe", { executionPolicy: { timeoutMs: 1000, timeout_ms: 1000 } });`, want: `conflicting fields`},
		{name: "empty version string", source: `export default service("stripe", { from: { engine: "stripe" }, version: "" });`, want: "invalid Service version"},
		{name: "whitespace version string", source: `export default service("stripe", { from: { engine: "stripe" }, version: "1.0 0" });`, want: "invalid Service version"},
		{name: "blank ownerTeam", source: `export default service("stripe", { from: { engine: "stripe" }, ownerTeam: "  " });`, want: "non-empty team slug"},
		{name: "invalid ownerTeam slug", source: `export default service("stripe", { from: { engine: "stripe" }, ownerTeam: "Bad_Team" });`, want: "invalid Service ownerTeam"},
		{name: "non-bool public", source: `export default service("stripe", { from: { engine: "stripe" }, public: "true" });`, want: "must be a static boolean literal"},
		{name: "unknown option", source: `export default service("stripe", { from: { engine: "stripe" }, bucket: "prod" });`, want: `unsupported option "bucket"`},
		{name: "mixed engine and openapi in from", source: `export default service("stripe", { from: { engine: "stripe", openapi: "./s.yaml" } });`, want: "from.engine cannot be combined with other from keys"},
		{name: "explicit kind engine rejected", source: `export default service("stripe", { from: { kind: "engine", location: "stripe" } });`, want: `unsupported service from.kind "engine"`},
		{name: "empty version in from.engine", source: `export default service("stripe", { from: { engine: "stripe@" } });`, want: "empty version after '@'"},
		{name: "empty version in scoped from.engine", source: `export default service("stripe", { from: { engine: "@acme/stripe@" } });`, want: "empty version after '@'"},
		{name: "invalid slug in from.engine", source: `export default service("stripe", { from: { engine: "Stripe@1.0.0" } });`, want: "invalid engine service slug"},
		{name: "auth combined with from.engine", source: `export default service("stripe", { from: { engine: "stripe" }, auth: { bearer: true } });`, want: "auth/security cannot be used with from.engine"},
		{name: "security combined with from.engine", source: `export default service("stripe", { from: { engine: "stripe" }, security: [["bearer"]] });`, want: "auth/security cannot be used with from.engine"},
		{name: "conflicting version and from.engine version", source: `export default service("stripe", { from: { engine: "stripe@2.0.0" }, version: "1.0.0" });`, want: `conflicting version "1.0.0" and from.engine version "2.0.0"`},
	}

	for _, tc := range cases {
		// Every invalid TS service declaration must fail locally before Engine plan.
		t.Run(tc.name, func(t *testing.T) {
			_, err := configfile.Parse([]byte(tc.source), "fused/services/bad.ts")
			// Assert both error presence and expected diagnostic substring for each fail-closed case.
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse(%s) err = %v, want substring %q", tc.name, err, tc.want)
			}
		})
	}
}

// TestLoadRun_MergesTSServicesAndRejectsDuplicatesAndYAML verifies discovery merges fused/services/*.ts, ignores .fused/ YAML, and rejects duplicates.
func TestLoadRun_MergesTSServicesAndRejectsDuplicatesAndYAML(t *testing.T) {
	dir := t.TempDir()
	writeRawFixture(t, dir, "fused/services/okta.ts", `export default service("okta", { ownerTeam: "security", version: "2026-07-01" });`)
	writeRawFixture(t, dir, "fused/services/jira.ts", `export default service("jira", { ownerTeam: "eng-ops", version: "1.0.0" });`)
	writeRawFixture(t, dir, "fused/services/stripe.ts", `export default service("stripe", { from: { engine: "stripe@2024-06-20" }, ownerTeam: "team-billing", public: false });`)
	writeRawFixture(t, dir, "fused/services/types.d.ts", `export type Ignored = string;`)
	// Legacy .fused/workspace.yaml must never be discovered in TypeScript-only Fused v1.
	writeRawFixture(t, dir, ".fused/workspace.yaml", "apiVersion: fused/v1\nkind: workspace\nservices:\n  legacy:\n    versions: [{version: v1}]\n")

	oldwd, err := os.Getwd()
	// Capture working directory so Cleanup restores it unconditionally.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Switch into the temp project root so LoadRun discovers local TypeScript modules.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	run, err := configfile.LoadRun("")
	// All three TypeScript service modules must merge into one KindWorkspace config while ignoring .fused/workspace.yaml.
	if err != nil {
		t.Fatalf("LoadRun failed: %v", err)
	}
	if len(run.Configs) != 1 || run.Configs[0].Kind != configfile.KindWorkspace {
		t.Fatalf("expected 1 merged workspace config, got %#v", run.Configs)
	}
	services := run.Configs[0].Workspace.Services
	if len(services) != 3 {
		t.Fatalf("expected 3 merged services (excluding legacy YAML), got %d: %#v", len(services), services)
	}
	// Verify every merged service retained its exact owner_team assignment.
	for slug, wantTeam := range map[string]string{"okta": "security", "jira": "eng-ops", "stripe": "team-billing"} {
		svc, ok := services[slug]
		if !ok || svc.OwnerTeam == nil || *svc.OwnerTeam != wantTeam {
			t.Fatalf("service %q owner_team = %#v, want %q", slug, svc.OwnerTeam, wantTeam)
		}
	}

	// Explicitly parsing a YAML config file must fail closed with actionable migration guidance.
	if _, err := configfile.ParseFile(".fused/workspace.yaml"); err == nil || !strings.Contains(err.Error(), configfile.YAMLNotSupportedMessage) {
		t.Fatalf("expected YAML rejection error, got %v", err)
	}

	// Duplicate service slug across two TS files must fail closed.
	writeRawFixture(t, dir, "fused/services/okta-dup.ts", `export default service("okta", { from: { engine: "okta@2026-07-01" } });`)
	if _, err := configfile.LoadRun(""); err == nil || !strings.Contains(err.Error(), `workspace service "okta" is declared in both`) {
		t.Fatalf("expected duplicate service error, got %v", err)
	}
}

// TestWorkspaceServiceOwnerTeamClearSentinel verifies ownerTeam: "" parses and marshals explicitly while omitted remains nil.
func TestWorkspaceServiceOwnerTeamClearSentinel(t *testing.T) {
	unlockTS := `export default service("unlock-me", { ownerTeam: "", version: "1.0.0" });`
	parsedUnlock, err := configfile.Parse([]byte(unlockTS), "fused/services/unlock-me.ts")
	// Explicit empty ownerTeam must pass validation so Engine emits ActionClearServiceOwner.
	if err != nil {
		t.Fatalf("Parse service with clear-lock ownerTeam failed: %v", err)
	}
	unlockSvc := parsedUnlock.Workspace.Services["unlock-me"]
	if unlockSvc.OwnerTeam == nil || *unlockSvc.OwnerTeam != "" {
		t.Fatalf("unlock-me owner_team = %#v, want non-nil empty string pointer", unlockSvc.OwnerTeam)
	}
	untouchedTS := `export default service("leave-untouched", { version: "1.0.0" });`
	parsedUntouched, err := configfile.Parse([]byte(untouchedTS), "fused/services/leave-untouched.ts")
	// Omitted ownerTeam must remain nil so Engine leaves existing team ownership intact.
	if err != nil {
		t.Fatalf("Parse service without ownerTeam failed: %v", err)
	}
	untouchedSvc := parsedUntouched.Workspace.Services["leave-untouched"]
	if untouchedSvc.OwnerTeam != nil {
		t.Fatalf("leave-untouched owner_team = %#v, want nil", untouchedSvc.OwnerTeam)
	}
	// JSON serialization must emit "owner_team":"" for unlock-me and omit owner_team for leave-untouched.
	encodedUnlock, err := json.Marshal(parsedUnlock.Workspace)
	if err != nil {
		t.Fatalf("marshal unlock workspace: %v", err)
	}
	var wireUnlock struct {
		Services map[string]map[string]any `json:"services"`
	}
	if err := json.Unmarshal(encodedUnlock, &wireUnlock); err != nil {
		t.Fatalf("unmarshal unlock workspace wire JSON: %v", err)
	}
	val, hasClearKey := wireUnlock.Services["unlock-me"]["owner_team"]
	if !hasClearKey || val != "" {
		t.Fatalf("unlock-me wire owner_team = (%v, %t), want (\"\", true)", val, hasClearKey)
	}
	encodedUntouched, err := json.Marshal(parsedUntouched.Workspace)
	if err != nil {
		t.Fatalf("marshal untouched workspace: %v", err)
	}
	var wireUntouched struct {
		Services map[string]map[string]any `json:"services"`
	}
	if err := json.Unmarshal(encodedUntouched, &wireUntouched); err != nil {
		t.Fatalf("unmarshal untouched workspace wire JSON: %v", err)
	}
	if _, hasUntouchedKey := wireUntouched.Services["leave-untouched"]["owner_team"]; hasUntouchedKey {
		t.Fatalf("leave-untouched unexpectedly serialized owner_team: %#v", wireUntouched.Services["leave-untouched"])
	}

	// Non-empty malformed ownerTeam slugs must still fail closed locally.
	badTS := `export default service("broken", { ownerTeam: "Bad Team", version: "1.0.0" });`
	if _, err := configfile.Parse([]byte(badTS), "fused/services/broken.ts"); err == nil || !strings.Contains(err.Error(), "ownerTeam") {
		t.Fatalf("expected invalid ownerTeam rejection, got %v", err)
	}
}

// TestParseServiceSource_AuthBuildersAndPlainObjectBackwardsCompatibility verifies `Parse` lowers both
// `auth.*(...)` builders (single + multi-scheme array) and plain-object `auth` declarations onto ServiceSources.
func TestParseServiceSource_AuthBuildersAndPlainObjectBackwardsCompatibility(t *testing.T) {
	oidcBuilderSource := `import { auth, service } from "@fused/services";

export default service("my-oidc-service", {
  from: { openapi: "../specs/my-service.yaml" },
  auth: auth.oidc({
    name: "my_service_oidc",
    issuerUrl: "https://auth.example.com",
  }),
});
`
	parsedOidc, err := configfile.Parse([]byte(oidcBuilderSource), "fused/services/my-oidc-service.ts")
	// Single auth.oidc(...) builder module must parse cleanly and populate canonical RawAuthSpec on ServiceSources.
	if err != nil {
		t.Fatalf("Parse auth.oidc service failed: %v", err)
	}
	if len(parsedOidc.ServiceSources) != 1 || !parsedOidc.ServiceSources[0].HasAuth {
		t.Fatalf("unexpected ServiceSources for auth.oidc: %#v", parsedOidc.ServiceSources)
	}
	wantOidcRaw := `{"type":"oidc","name":"my_service_oidc","issuerUrl":"https://auth.example.com"}`
	if parsedOidc.ServiceSources[0].RawAuthSpec != wantOidcRaw {
		t.Fatalf("RawAuthSpec = %s, want %s", parsedOidc.ServiceSources[0].RawAuthSpec, wantOidcRaw)
	}

	multiBuilderSource := `import { auth as serviceAuth, service } from "@fused/services";

export default service("multi-auth-service", {
  from: { openapi: "../specs/multi.yaml" },
  auth: [
    serviceAuth.oauth2({
      name: "primary_oauth",
      flows: { clientCredentials: { tokenUrl: "https://auth.example.com/token", scopes: {} } },
    }),
    serviceAuth.bearer(),
  ],
});
`
	parsedMulti, err := configfile.Parse([]byte(multiBuilderSource), "fused/services/multi-auth-service.ts")
	// Multi-scheme builder array with aliased auth import must parse cleanly.
	if err != nil {
		t.Fatalf("Parse multi-scheme auth builder service failed: %v", err)
	}
	if len(parsedMulti.ServiceSources) != 1 || !parsedMulti.ServiceSources[0].HasAuth || !strings.HasPrefix(parsedMulti.ServiceSources[0].RawAuthSpec, `[{"type":"oauth2",`) {
		t.Fatalf("unexpected multi-scheme ServiceSources: %#v", parsedMulti.ServiceSources)
	}

	plainOidcSource := `import { service } from "@fused/services";

export default service("plain-oidc-service", {
  from: { openapi: "../specs/plain.yaml" },
  auth: {
    oidc: {
      name: "my_service_oidc",
      issuerUrl: "https://auth.example.com",
    },
  },
});
`
	parsedPlain, err := configfile.Parse([]byte(plainOidcSource), "fused/services/plain-oidc-service.ts")
	// Plain-object auth syntax must continue working unchanged.
	if err != nil {
		t.Fatalf("Parse plain-object oidc service failed: %v", err)
	}
	if len(parsedPlain.ServiceSources) != 1 || !parsedPlain.ServiceSources[0].HasAuth {
		t.Fatalf("unexpected plain-object ServiceSources: %#v", parsedPlain.ServiceSources)
	}
}
