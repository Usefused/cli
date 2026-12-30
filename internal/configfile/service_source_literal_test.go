package configfile

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestServiceSourceProtocolsEngineAndShorthandExtraction verifies explicit, shorthand, engine, aliased, cache, ownerTeam, public, and function `after` extraction.
func TestServiceSourceProtocolsEngineAndShorthandExtraction(t *testing.T) {
	files := []ServiceSourceFile{
		{
			Path: "fused/services/01-openapi-explicit.ts",
			Content: `
import { service as svc, usePii } from "@fused/services";

export default svc("01-openapi-explicit", {
  from: { kind: "openapi", location: "./specs/openapi.yaml" },
  version: "1.0.0",
  headers: { "X-Api-Version": "2026-01" },
  auth: { bearer: { scheme: "bearer" } },
  security: [["bearer"]],
  cache: { ttl: "5m", stale: "10m" },
  ownerTeam: "team-billing",
  public: false,
  after() {
    usePii({ fields: { "$.customer.email": true } });
  },
});
`,
		},
		{
			Path: "fused/services/02-openapi-short.ts",
			Content: `
import { service } from "@fused/services";
export default service("02-openapi-short", {
  from: { openapi: "./specs/openapi-short.yaml" },
  cache: "5m",
} as const);
`,
		},
		{
			Path: "fused/services/03-mcp-explicit.ts",
			Content: `
export default service("03-mcp-explicit", {
  from: { kind: "mcp", location: "https://mcp.example.com/v1" },
  auth: { bearer: true },
  cache: true,
});
`,
		},
		{
			Path:    "fused/services/04-mcp-short.ts",
			Content: `export default service("04-mcp-short", { from: { mcp: "https://mcp.example.com/short" } });`,
		},
		{
			Path:    "fused/services/05-a2a-explicit.ts",
			Content: `export default service("05-a2a-explicit", { from: { kind: "a2a", location: "https://a2a.example.com/agent.json" } });`,
		},
		{
			Path:    "fused/services/06-a2a-short.ts",
			Content: `export default service("06-a2a-short", { from: { a2a: "https://a2a.example.com/short.json" } });`,
		},
		{
			Path:    "fused/services/07-gdisc-explicit.ts",
			Content: `export default service("07-gdisc-explicit", { from: { kind: "googleDiscovery", location: "./specs/discovery.json" } });`,
		},
		{
			Path:    "fused/services/08-gdisc-short.ts",
			Content: `export default service("08-gdisc-short", { from: { googleDiscovery: "https://discovery.example.com/v1" } });`,
		},
		{
			Path: "fused/services/09-graphql-explicit.ts",
			Content: `export default service("09-graphql-explicit", {
  from: { kind: "graphql", location: "./specs/schema.graphql" },
  auth: { apiKey: { in: "header", paramName: "X-Graph-Key" } },
  cache: 300,
});`,
		},
		{
			Path:    "fused/services/10-graphql-short.ts",
			Content: `export default service("10-graphql-short", { from: { graphql: "https://api.example.com/graphql" } });`,
		},
		{
			Path: "fused/services/11-engine-pinned.ts",
			Content: `import { service, usePii } from "@fused/services";
export default service("11-engine-pinned", {
  from: { engine: "stripe@2024-06-20" },
  ownerTeam: "team-payments",
  headers: { "X-Env": "prod" },
  cache: "1m",
  after: () => usePii({ fields: { "$.card.last4": true } }),
});`,
		},
		{
			Path: "fused/services/12-engine-scoped.ts",
			Content: `export default service("12-engine-scoped", {
  from: { engine: "@acme/billing@2.1.0" },
});`,
		},
	}

	sources, err := ExtractAndValidateServiceSources(files)
	// Valid protocol and engine forms across all single-declaration files must extract without errors.
	if err != nil {
		t.Fatalf("ExtractAndValidateServiceSources() unexpected error: %v", err)
	}
	want := []struct {
		name        string
		kind        string
		loc         string
		hasAuth     bool
		hasSecurity bool
		hasHeaders  bool
		hasCache    bool
		isEngine    bool
		engineSlug  string
		engineVer   string
	}{
		{"01-openapi-explicit", "openapi", "./specs/openapi.yaml", true, true, true, true, false, "", ""},
		{"02-openapi-short", "openapi", "./specs/openapi-short.yaml", false, false, false, true, false, "", ""},
		{"03-mcp-explicit", "mcp", "https://mcp.example.com/v1", true, false, false, true, false, "", ""},
		{"04-mcp-short", "mcp", "https://mcp.example.com/short", false, false, false, false, false, "", ""},
		{"05-a2a-explicit", "a2a", "https://a2a.example.com/agent.json", false, false, false, false, false, "", ""},
		{"06-a2a-short", "a2a", "https://a2a.example.com/short.json", false, false, false, false, false, "", ""},
		{"07-gdisc-explicit", "googleDiscovery", "./specs/discovery.json", false, false, false, false, false, "", ""},
		{"08-gdisc-short", "googleDiscovery", "https://discovery.example.com/v1", false, false, false, false, false, "", ""},
		{"09-graphql-explicit", "graphql", "./specs/schema.graphql", true, false, false, true, false, "", ""},
		{"10-graphql-short", "graphql", "https://api.example.com/graphql", false, false, false, false, false, "", ""},
		{"11-engine-pinned", ServiceSourceKindEngine, "stripe@2024-06-20", false, false, true, true, true, "stripe", "2024-06-20"},
		{"12-engine-scoped", ServiceSourceKindEngine, "@acme/billing@2.1.0", false, false, false, false, true, "@acme/billing", "2.1.0"},
	}
	// Ensure every declared service file was discovered in deterministic sorted order.
	if len(sources) != len(want) {
		t.Fatalf("got %d sources, want %d: %#v", len(sources), len(want), sources)
	}
	for idx, tc := range want {
		got := sources[idx]
		// Verify normalized protocol/engine kind, target slug/version, and optional auth/security/header/cache flags.
		if got.Name != tc.name || got.FromKind != tc.kind || got.Location != tc.loc ||
			got.HasAuth != tc.hasAuth || got.HasSecurity != tc.hasSecurity || got.HasHeaders != tc.hasHeaders || got.HasCache != tc.hasCache ||
			got.IsEngineExtension() != tc.isEngine || got.EngineTargetSlug != tc.engineSlug || got.EngineTargetVersion != tc.engineVer {
			t.Fatalf("sources[%d] = %#v, want %+v", idx, got, tc)
		}
	}
	// Confirm explicit version, security tuple, ownerTeam, public, and after hooks survived extraction on 01-openapi-explicit.
	if sources[0].Version != "1.0.0" || sources[0].RawSecuritySpec != `[["bearer"]]` || sources[0].OwnerTeam == nil || *sources[0].OwnerTeam != "team-billing" || sources[0].Public == nil || *sources[0].Public != false || len(sources[0].AfterHooks) != 1 {
		t.Fatalf("unexpected 01-openapi-explicit metadata: %#v", sources[0])
	}
	// Confirm single-expression arrow `after` hook survived extraction on 11-engine-pinned.
	if len(sources[10].AfterHooks) != 1 || !sources[10].AfterHooks[0].Fields["$.card.last4"] {
		t.Fatalf("unexpected 11-engine-pinned after hooks: %#v", sources[10].AfterHooks)
	}
}

// TestServiceSourceExtractsMultiSurfaceAttachments verifies multi-surface `from` yields one primary endpoint
// contract plus kind-sorted a2a/mcp attachments, and that key order alone never creates a conflict across files.
func TestServiceSourceExtractsMultiSurfaceAttachments(t *testing.T) {
	files := []ServiceSourceFile{
		{
			Path: "fused/services/billing-a.ts",
			Content: `import { service } from "@fused/services";
export default service("acme-billing", { from: { openapi: "../specs/billing.yaml", mcp: "https://mcp.acme.example", a2a: "../specs/agent.json" } });
`,
		},
		{
			Path: "fused/services/billing-b.ts",
			Content: `import { service } from "@fused/services";
export default service("acme-billing", { from: { a2a: "../specs/agent.json", openapi: "../specs/billing.yaml", mcp: "https://mcp.acme.example" } });
`,
		},
	}
	sources, err := ExtractAndValidateServiceSources(files)
	// Semantically identical multi-surface declarations across files must deduplicate cleanly.
	if err != nil {
		t.Fatalf("ExtractAndValidateServiceSources: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("got %d sources, want 1: %+v", len(sources), sources)
	}
	want := []ServiceSourceSurface{{Kind: "a2a", Location: "../specs/agent.json"}, {Kind: "mcp", Location: "https://mcp.acme.example"}}
	// Primary must be openapi and attachments must be deterministically sorted (a2a before mcp).
	if sources[0].FromKind != "openapi" || sources[0].Location != "../specs/billing.yaml" || !reflect.DeepEqual(sources[0].Attach, want) {
		t.Fatalf("unexpected multi-surface declaration: %+v", sources[0])
	}
	// Directly constructed declarations with an attachable primary are rejected by validation.
	badAttachPrimary := ServiceSourceDecl{Name: "acme-x", FromKind: "a2a", Location: "./a.json", Attach: []ServiceSourceSurface{{Kind: "mcp", Location: "https://m"}}}
	if err := ValidateServiceSourceDecl(badAttachPrimary); err == nil || !strings.Contains(err.Error(), "exactly one endpoint contract") {
		t.Fatalf("ValidateServiceSourceDecl(a2a primary with attachment) err = %v", err)
	}
	// Directly constructed engine extensions with attachments, auth, or version conflicts must fail closed.
	badEngineAttach := ServiceSourceDecl{Name: "stripe", FromKind: ServiceSourceKindEngine, Location: "stripe", Attach: []ServiceSourceSurface{{Kind: "a2a", Location: "./a.json"}}}
	if err := ValidateServiceSourceDecl(badEngineAttach); err == nil || !strings.Contains(err.Error(), "from.engine cannot include multi-surface attachments") {
		t.Fatalf("ValidateServiceSourceDecl(engine with attachment) err = %v", err)
	}
	badEngineAuth := ServiceSourceDecl{Name: "stripe", FromKind: ServiceSourceKindEngine, Location: "stripe", HasAuth: true, RawAuthSpec: "{ bearer: true }"}
	if err := ValidateServiceSourceDecl(badEngineAuth); err == nil || !strings.Contains(err.Error(), "auth/security cannot be used with from.engine") {
		t.Fatalf("ValidateServiceSourceDecl(engine with auth) err = %v", err)
	}
	badEngineVersionConflict := ServiceSourceDecl{Name: "stripe", FromKind: ServiceSourceKindEngine, Location: "stripe@2.0.0", Version: "1.0.0"}
	if err := ValidateServiceSourceDecl(badEngineVersionConflict); err == nil || !strings.Contains(err.Error(), `conflicting version "1.0.0" and from.engine version "2.0.0"`) {
		t.Fatalf("ValidateServiceSourceDecl(engine version conflict) err = %v", err)
	}
}

// TestServiceSourceRejectsRemovedAPIsTemplatedHeadersAndDynamicExpressions ensures static extraction fails closed
// on removed APIs, 3-arg factories, array `after`, templated/smuggling/secret headers, dynamic expressions, bad cache, and bad protocols.
func TestServiceSourceRejectsRemovedAPIsTemplatedHeadersAndDynamicExpressions(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "removed defineServiceSource",
			content: `import { defineServiceSource, service } from "@fused/services"; defineServiceSource("acme", { from: { openapi: "./a.yaml" } }); export default service("acme", { from: { engine: "acme" } });`,
			wantErr: `defineServiceSource(...) has been removed; declare services with export default service("<slug>", { from: ... })`,
		},
		{
			name:    "removed useService",
			content: `import { service, useService } from "@fused/services"; const s = useService("acme"); export default service("acme", { from: { engine: "acme" } });`,
			wantErr: `useService(...) has been removed; extend an existing service with export default service("<slug>", { from: { engine: "<target>" } })`,
		},
		{
			name:    "removed 3rd factory arg",
			content: `export default service("acme", { from: { openapi: "./a.yaml" } }, () => ({}));`,
			wantErr: "service(...) accepts exactly 2 arguments (name, options); factory callbacks have been removed",
		},
		{
			name:    "missing export default service",
			content: `export const x = 42;`,
			wantErr: "expected export default service(",
		},
		{
			name:    "multiple export default service calls",
			content: `export default service("a", { from: { engine: "a" } }); export default service("b", { from: { engine: "b" } });`,
			wantErr: "multiple export default service",
		},
		{
			name:    "array after syntax rejected",
			content: `export default service("acme", { from: { openapi: "./a.yaml" }, after: [usePii({ fields: { "$.a": true } })] });`,
			wantErr: "after must be a function (for example after() { usePii(...); }); array syntax is not supported",
		},
		{
			name:    "bucket values template header",
			content: `export default service("acme", { from: { openapi: "./a.yaml" }, headers: { "X-Tenant": "${bucket.values.tenant}" } });`,
			wantErr: "dynamic ${...} templates are not allowed",
		},
		{
			name:    "resource template header",
			content: `export default service("acme", { from: { mcp: "https://mcp.example" }, headers: { "X-Region": "${resource.region}" } });`,
			wantErr: "dynamic ${...} templates are not allowed",
		},
		{
			name:    "protected authorization header",
			content: `export default service("acme", { from: { openapi: "./a.yaml" }, headers: { "Authorization": "custom" } });`,
			wantErr: "protected or auth-smuggling header",
		},
		{
			name:    "smuggling x-api-key header",
			content: `export default service("acme", { from: { openapi: "./a.yaml" }, headers: { "X-Api-Key": "custom" } });`,
			wantErr: "protected or auth-smuggling header",
		},
		{
			name:    "inline secret literal header",
			content: `export default service("acme", { from: { openapi: "./a.yaml" }, headers: { "X-Vendor": "sk_live_1234567890abcdef" } });`,
			wantErr: "inline secret literal",
		},
		{
			name:    "dynamic source name variable",
			content: `const svcName = "acme"; export default service(svcName, { from: { openapi: "./a.yaml" } });`,
			wantErr: "static slug string literal",
		},
		{
			name:    "dynamic options variable",
			content: `const opts = { from: { openapi: "./a.yaml" } }; export default service("acme", opts);`,
			wantErr: "static object literal",
		},
		{
			name:    "dynamic from location expression",
			content: `export default service("acme", { from: { openapi: process.env.SPEC_URL } });`,
			wantErr: "dynamic or unsupported identifier",
		},
		{
			name:    "template interpolation in header",
			content: "const env = 'prod'; export default service('acme', { from: { openapi: './a.yaml' }, headers: { 'X-Env': `${env}` } });",
			wantErr: "template literal interpolation",
		},
		{
			name:    "dynamic auth call expression",
			content: `export default service("acme", { from: { openapi: "./a.yaml" }, auth: getAuth() });`,
			wantErr: "dynamic or unsupported identifier",
		},
		{
			name:    "security without auth",
			content: `export default service("acme", { from: { openapi: "./a.yaml" }, security: [["bearer"]] });`,
			wantErr: "security requires an auth declaration",
		},
		{
			name:    "empty cache object",
			content: `export default service("acme", { from: { openapi: "./a.yaml" }, cache: {} });`,
			wantErr: "cache object must not be empty",
		},
		{
			name:    "negative cache ttl",
			content: `export default service("acme", { from: { openapi: "./a.yaml" }, cache: -5 });`,
			wantErr: "positive number",
		},
		{
			name:    "invalid ownerTeam",
			content: `export default service("acme", { from: { openapi: "./a.yaml" }, ownerTeam: "Bad_Team" });`,
			wantErr: "ownerTeam",
		},
		{
			name:    "ambiguous multiple endpoint contracts",
			content: `export default service("acme", { from: { openapi: "./a.yaml", graphql: "./schema.graphql" } });`,
			wantErr: "exactly one endpoint contract",
		},
		{
			name:    "attachments without endpoint contract",
			content: `export default service("acme", { from: { a2a: "./agent.json", mcp: "https://mcp.example" } });`,
			wantErr: "exactly one endpoint contract",
		},
		{
			name:    "mixed engine and spec in from",
			content: `export default service("acme", { from: { engine: "stripe", openapi: "./a.yaml" } });`,
			wantErr: "from.engine cannot be combined with other from keys",
		},
		{
			name:    "engine with auth rejected",
			content: `export default service("acme", { from: { engine: "stripe" }, auth: { bearer: true } });`,
			wantErr: "auth/security cannot be used with from.engine",
		},
		{
			name:    "conflicting version and engine version",
			content: `export default service("acme", { from: { engine: "stripe@2.0.0" }, version: "1.0.0" });`,
			wantErr: `conflicting version "1.0.0" and from.engine version "2.0.0"`,
		},
		{
			name:    "unsupported option fails closed",
			content: `export default service("acme", { from: { openapi: "./a.yaml" }, unknownOpt: true });`,
			wantErr: `unsupported option "unknownOpt"`,
		},
	}

	for _, tc := range cases {
		// Every invalid or dynamic declaration must fail closed with the expected reason substring.
		t.Run(tc.name, func(t *testing.T) {
			files := []ServiceSourceFile{{
				Path:    "fused/services/bad.ts",
				Content: tc.content,
			}}
			_, err := ExtractAndValidateServiceSources(files)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// TestServiceSourceCrossDirDeduplicationConflictsAndParseConsistency verifies cross-directory fingerprint equivalence
// for both spec paths and `from.engine`, version conflict detection, and Parse parity.
func TestServiceSourceCrossDirDeduplicationConflictsAndParseConsistency(t *testing.T) {
	sameTargetFiles := []ServiceSourceFile{
		{
			Path: "fused/services/billing.ts",
			Content: `import { service } from "@fused/services";
export default service("acme", {
  from: { openapi: "../specs/acme.yaml", a2a: "../specs/agent.json" },
  version: "1.0.0",
  headers: { "X-Env": "prod", "X-Region": "eu" },
  auth: { bearer: { scheme: "bearer" } },
  security: [["bearer"]],
  cache: { ttl: "5m" },
});`,
		},
		{
			Path: "fused/services/sub/nested.ts",
			Content: `import { service } from "@fused/services";
export default service("acme", {
  from: { a2a: "../../specs/agent.json", openapi: "../../specs/acme.yaml" },
  version: '1.0.0',
  headers: { "X-Region": 'eu', "X-Env": 'prod' },
  auth: { bearer: { scheme: 'bearer' } },
  security: [['bearer']],
  cache: { ttl: '5m' },
});`,
		},
	}
	deduped, err := ExtractAndValidateServiceSources(sameTargetFiles)
	// Semantically identical spec definitions resolving to the same spec paths must deduplicate to 1 entry.
	if err != nil || len(deduped) != 1 {
		t.Fatalf("expected clean cross-directory spec deduplication, got len=%d err=%v", len(deduped), err)
	}

	// Cross-directory identical `from: { engine: "stripe" }` declarations must deduplicate (never path-joined against sourceFile).
	sameEngineFiles := []ServiceSourceFile{
		{Path: "fused/services/stripe.ts", Content: `export default service("stripe", { from: { engine: "stripe@2024-06-20" } });`},
		{Path: "fused/services/sub/stripe.ts", Content: `export default service("stripe", { from: { engine: "stripe@2024-06-20" } });`},
	}
	dedupedEngine, err := ExtractAndValidateServiceSources(sameEngineFiles)
	if err != nil || len(dedupedEngine) != 1 {
		t.Fatalf("expected clean cross-directory engine deduplication, got len=%d err=%v", len(dedupedEngine), err)
	}

	// Differing `version` fields on the same service name across two files must report a conflict.
	conflictingVersionFiles := []ServiceSourceFile{
		{Path: "fused/services/acme-a.ts", Content: `export default service("acme", { from: { openapi: "../specs/acme.yaml" }, version: "1.0.0" });`},
		{Path: "fused/services/acme-b.ts", Content: `export default service("acme", { from: { openapi: "../specs/acme.yaml" }, version: "2.0.0" });`},
	}
	if _, err := ExtractAndValidateServiceSources(conflictingVersionFiles); err == nil || !strings.Contains(err.Error(), `conflicting service definition for "acme"`) {
		t.Fatalf("expected conflicting version definition error, got %v", err)
	}

	// Parse must also reject invalid multi-surface `from` and smuggling headers on fused/services/*.ts.
	badMulti := `export default service("acme", { from: { a2a: "./a.json", mcp: "https://mcp.example" } });`
	if _, err := Parse([]byte(badMulti), "fused/services/acme.ts"); err == nil || !strings.Contains(err.Error(), "exactly one endpoint contract") {
		t.Fatalf("Parse() should reject a2a+mcp without endpoint contract, got %v", err)
	}
	badHeader := `export default service("acme", { from: { openapi: "./a.yaml" }, headers: { "Authorization": "Bearer secret12345" } });`
	if _, err := Parse([]byte(badHeader), "fused/services/acme.ts"); err == nil || !strings.Contains(err.Error(), "protected or auth-smuggling header") {
		t.Fatalf("Parse() should reject smuggling header, got %v", err)
	}
}

// TestResolveProjectRootAndSymlinkRejection verifies root step-up from fused/services and symlink rejection.
func TestResolveProjectRootAndSymlinkRejection(t *testing.T) {
	root := t.TempDir()
	servicesDir := filepath.Join(root, "fused", "services")
	// Create nested fused/services directory structure for step-up verification.
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveProjectRoot(servicesDir)
	// Resolving inside <root>/fused/services must step up to <root>.
	if err != nil || got != root {
		t.Fatalf("ResolveProjectRoot(%s) = (%q, %v), want %q", servicesDir, got, err, root)
	}
	outside := filepath.Join(t.TempDir(), "escape.yaml")
	if err := os.WriteFile(outside, []byte("openapi: 3.1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(root, "fused", "escape.yaml")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// Symlinks inside project root must fail closed.
	if _, err := ValidatedRelPathWithinRoot(root, "fused/escape.yaml"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}
}

// TestServiceSourceAuthBuildersExtractionAndDeduplication verifies all 6 auth.* builders, multi-scheme arrays,
// aliased/namespace imports, canonical lowering, and cross-file deduplication equivalence with plain objects.
func TestServiceSourceAuthBuildersExtractionAndDeduplication(t *testing.T) {
	files := []ServiceSourceFile{
		{
			Path: "fused/services/01-bearer.ts",
			Content: `import { auth, service } from "@fused/services";
export default service("01-bearer", {
  from: { openapi: "../specs/a.yaml" },
  auth: auth.bearer(),
});`,
		},
		{
			Path: "fused/services/02-basic.ts",
			Content: `import { auth, service } from "@fused/services";
export default service("02-basic", {
  from: { openapi: "../specs/a.yaml" },
  auth: auth.basic({ name: "my_basic", emptyPassword: true }),
});`,
		},
		{
			Path: "fused/services/03-apikey.ts",
			Content: `import { auth, service } from "@fused/services";
export default service("03-apikey", {
  from: { openapi: "../specs/a.yaml" },
  auth: auth.apiKey({ name: "my_key", in: "header", paramName: "X-Custom-Key" }),
});`,
		},
		{
			Path: "fused/services/04-oauth2.ts",
			Content: `import { auth, service } from "@fused/services";
export default service("04-oauth2", {
  from: { openapi: "../specs/a.yaml" },
  auth: auth.oauth2({
    name: "my_oauth",
    pkceRequired: true,
    flows: {
      authorizationCode: {
        authorizationUrl: "https://auth.example.com/authorize",
        tokenUrl: "https://auth.example.com/token",
        scopes: { read: "Read" },
      },
    },
  }),
});`,
		},
		{
			Path: "fused/services/05-oidc-alias.ts",
			Content: `import { auth as serviceAuth, service } from "@fused/services";
export default service("05-oidc-alias", {
  from: { openapi: "../specs/a.yaml" },
  auth: serviceAuth.oidc({
    name: "my_service_oidc",
    issuerUrl: "https://auth.example.com",
  }),
});`,
		},
		{
			Path: "fused/services/06-mtls-ns.ts",
			Content: `import * as svc from "@fused/services";
export default svc.service("06-mtls-ns", {
  from: { openapi: "../specs/a.yaml" },
  auth: svc.auth.mtls(),
});`,
		},
		{
			Path: "fused/services/07-multi-array.ts",
			Content: `import { auth, service } from "@fused/services";
export default service("07-multi-array", {
  from: { openapi: "../specs/a.yaml" },
  auth: [
    auth.oauth2({
      name: "primary_oauth",
      flows: { clientCredentials: { tokenUrl: "https://auth.example.com/token", scopes: {} } },
    }),
    auth.bearer(),
    auth.basic(),
    auth.mtls(),
  ] as const,
});`,
		},
		{
			Path: "fused/services/08-plain-oidc.ts",
			Content: `import { service } from "@fused/services";
export default service("08-plain-oidc", {
  from: { openapi: "../specs/a.yaml" },
  auth: { oidc: { name: "plain_oidc", issuerUrl: "https://auth.example.com" } },
});`,
		},
	}

	sources, err := ExtractAndValidateServiceSources(files)
	// Every valid builder, alias, namespace, array, and plain-object declaration must extract cleanly.
	if err != nil {
		t.Fatalf("ExtractAndValidateServiceSources() unexpected error: %v", err)
	}
	if len(sources) != len(files) {
		t.Fatalf("got %d sources, want %d", len(sources), len(files))
	}
	wantRaw := map[string]string{
		"01-bearer":     `{"type":"bearer"}`,
		"02-basic":      `{"type":"basic","name":"my_basic","emptyPassword":true}`,
		"03-apikey":     `{"type":"apiKey","name":"my_key","in":"header","paramName":"X-Custom-Key"}`,
		"05-oidc-alias": `{"type":"oidc","name":"my_service_oidc","issuerUrl":"https://auth.example.com"}`,
		"06-mtls-ns":    `{"type":"mtls"}`,
		"08-plain-oidc": `{"oidc":{"name":"plain_oidc","issuerUrl":"https://auth.example.com"}}`,
	}
	for _, src := range sources {
		// Every fixture must record HasAuth and match its exact canonical lowered auth literal.
		if !src.HasAuth {
			t.Fatalf("service %q missing HasAuth", src.Name)
		}
		if expected, ok := wantRaw[src.Name]; ok && src.RawAuthSpec != expected {
			t.Fatalf("service %q RawAuthSpec = %s, want %s", src.Name, src.RawAuthSpec, expected)
		}
	}
	// Multi-scheme array must lower every builder call in author order into a valid static TS array literal.
	if !strings.HasPrefix(sources[6].RawAuthSpec, `[{"type":"oauth2","name":"primary_oauth",`) ||
		!strings.HasSuffix(sources[6].RawAuthSpec, `,{"type":"bearer"},{"type":"basic"},{"type":"mtls"}]`) {
		t.Fatalf("unexpected 07-multi-array RawAuthSpec: %s", sources[6].RawAuthSpec)
	}

	// Cross-file deduplication must treat direct, aliased, namespace, and equivalent tagged-object forms identically.
	equivFiles := []ServiceSourceFile{
		{
			Path: "fused/services/oidc-a.ts",
			Content: `import { auth, service } from "@fused/services";
export default service("dup-oidc", {
  from: { openapi: "../specs/a.yaml" },
  auth: auth.oidc({ name: "my_oidc", issuerUrl: "https://auth.example.com" }),
});`,
		},
		{
			Path: "fused/services/oidc-b.ts",
			Content: `import { auth as sa, service } from "@fused/services";
export default service("dup-oidc", {
  from: { openapi: "../specs/a.yaml" },
  auth: sa.oidc({ name: 'my_oidc', issuerUrl: 'https://auth.example.com' }),
});`,
		},
		{
			Path: "fused/services/oidc-c.ts",
			Content: `import * as svc from "@fused/services";
export default svc.service("dup-oidc", {
  from: { openapi: "../specs/a.yaml" },
  auth: svc.auth.oidc({ name: "my_oidc", issuerUrl: "https://auth.example.com" }),
});`,
		},
		{
			Path: "fused/services/oidc-d.ts",
			Content: `import { service } from "@fused/services";
export default service("dup-oidc", {
  from: { openapi: "../specs/a.yaml" },
  auth: { type: "oidc", name: "my_oidc", issuerUrl: "https://auth.example.com" },
});`,
		},
	}
	deduped, err := ExtractAndValidateServiceSources(equivFiles)
	// Equivalent auth declarations across files must deduplicate cleanly to a single source.
	if err != nil || len(deduped) != 1 {
		t.Fatalf("expected 1 deduplicated source across equivalent auth forms, got len=%d err=%v", len(deduped), err)
	}
}

// TestServiceSourceAuthBuildersFailClosed verifies every unauthorized, unknown, spread, multi-arg,
// missing-options, type-only import, and contradictory-type auth builder expression fails closed.
func TestServiceSourceAuthBuildersFailClosed(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "unimported auth identifier",
			content: `import { service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.bearer() });`,
			wantErr: `dynamic or unsupported identifier "auth"`,
		},
		{
			name:    "auth imported from non-fused package",
			content: `import { service } from "@fused/services"; import { auth } from "./local-auth"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.bearer() });`,
			wantErr: `dynamic or unsupported identifier "auth"`,
		},
		{
			name:    "auth aliased away under different local name",
			content: `import { auth as serviceAuth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.bearer() });`,
			wantErr: `dynamic or unsupported identifier "auth"`,
		},
		{
			name:    "import-level type-only auth import rejected",
			content: `import type { auth } from "@fused/services"; import { service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.bearer() });`,
			wantErr: `dynamic or unsupported identifier "auth"`,
		},
		{
			name:    "specifier-level type-only auth import rejected",
			content: `import { type auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.bearer() });`,
			wantErr: `dynamic or unsupported identifier "auth"`,
		},
		{
			name:    "type-only namespace import rejected",
			content: `import type * as svc from "@fused/services"; import { service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: svc.auth.bearer() });`,
			wantErr: `dynamic or unsupported identifier "svc"`,
		},
		{
			name:    "namespace import from non-fused package rejected",
			content: `import * as svc from "./other"; import { service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: svc.auth.bearer() });`,
			wantErr: `dynamic or unsupported identifier "svc"`,
		},
		{
			name:    "spoofed import inside string literal cannot authorize auth builder",
			content: `import { service } from "@fused/services"; const fake = 'import { auth } from "@fused/services"'; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.bearer() });`,
			wantErr: `dynamic or unsupported identifier "auth"`,
		},
		{
			name:    "wrong namespace member rejected",
			content: `import * as svc from "@fused/services"; export default svc.service("a", { from: { openapi: "./a.yaml" }, auth: svc.other.bearer() });`,
			wantErr: `unsupported member "other"`,
		},
		{
			name:    "unknown auth builder method",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.digest() });`,
			wantErr: `unsupported auth builder "digest"`,
		},
		{
			name:    "missing options on auth.apiKey()",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.apiKey() });`,
			wantErr: `auth.apiKey() requires an options object literal`,
		},
		{
			name:    "missing options on auth.oauth2()",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.oauth2() });`,
			wantErr: `auth.oauth2() requires an options object literal`,
		},
		{
			name:    "missing options on auth.oidc()",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.oidc() });`,
			wantErr: `auth.oidc() requires an options object literal`,
		},
		{
			name:    "auth.oidc missing discovery or issuer URL",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.oidc({ name: "my_oidc" }) });`,
			wantErr: `auth.oidc() requires one of openIdConnectUrl`,
		},
		{
			name:    "contradictory type field in builder arg",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.oidc({ type: "oauth2", issuerUrl: "https://auth.example.com" }) });`,
			wantErr: `auth.oidc() cannot override type`,
		},
		{
			name:    "non-string contradictory type field in bearer builder arg",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.bearer({ type: true }) });`,
			wantErr: `auth.bearer() cannot override type`,
		},
		{
			name:    "extra argument to auth builder",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.bearer({ name: "b" }, { extra: true }) });`,
			wantErr: `accepts at most 1 options object argument`,
		},
		{
			name:    "spread argument to auth builder",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.oidc(...opts) });`,
			wantErr: `spread arguments are not supported`,
		},
		{
			name:    "spread property inside builder options object",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.oidc({ ...base, issuerUrl: "https://auth.example.com" }) });`,
			wantErr: `spread properties are not supported`,
		},
		{
			name:    "spread element inside auth array",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: [auth.bearer(), ...more] });`,
			wantErr: `spread elements are not supported`,
		},
		{
			name:    "non-object argument to auth builder",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.bearer("token") });`,
			wantErr: `argument must be a static options object literal`,
		},
		{
			name:    "bare uncalled builder reference",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: auth.bearer });`,
			wantErr: `expected '(' after auth.bearer`,
		},
		{
			name:    "auth builder used outside auth field",
			content: `import { auth, service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, headers: auth.bearer() });`,
			wantErr: `dynamic or unsupported identifier "auth"`,
		},
		{
			name:    "empty auth array",
			content: `import { service } from "@fused/services"; export default service("a", { from: { openapi: "./a.yaml" }, auth: [] });`,
			wantErr: `auth declaration requires at least one scheme`,
		},
		{
			name:    "auth builder combined with from.engine",
			content: `import { auth, service } from "@fused/services"; export default service("stripe", { from: { engine: "stripe" }, auth: auth.bearer() });`,
			wantErr: `auth/security cannot be used with from.engine`,
		},
	}

	for _, tc := range cases {
		// Every malformed, unimported, or dynamic auth builder form must fail closed locally.
		t.Run(tc.name, func(t *testing.T) {
			_, err := ExtractAndValidateServiceSources([]ServiceSourceFile{{
				Path:    "fused/services/bad-auth.ts",
				Content: tc.content,
			}})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
