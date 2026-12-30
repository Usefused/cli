package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// TestServiceImportPreparationAttachesMultiSurfaceAndEnforcesSecurity verifies spec-backed service import
// preparation (used by `service plan|apply`) compiles multi-surface attachments onto target_version,
// skips engine extensions, and rejects symlinked specs and invalid OAuth2 PKCE overlays fail-closed.
func TestServiceImportPreparationAttachesMultiSurfaceAndEnforcesSecurity(t *testing.T) {
	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/specs/billing.yaml", "openapi: 3.1.0\ninfo: { title: Billing, version: 1.0.0 }\npaths: {}\n")
	writeSprintConfig(t, dir, "fused/specs/billing-agent.json", `{"name":"Billing Agent","skills":[]}`)
	writeSprintConfig(t, dir, "fused/services/billing.ts", `
import { service, usePii } from "@fused/services";
export default service("acme-billing", {
  from: { a2a: "../specs/billing-agent.json", openapi: "../specs/billing.yaml", mcp: "https://mcp.acme.example" },
  headers: { "X-Api-Version": "2026-01" },
  auth: { bearer: { scheme: "bearer" } },
  cache: { ttl: "5m" },
  ownerTeam: "team-billing",
  after() {
    usePii({ fields: { "$.customer.phone": true } });
  },
});
`)
	writeSprintConfig(t, dir, "fused/services/stripe.ts", `
import { service } from "@fused/services";
export default service("stripe", { from: { engine: "stripe" } });
`)

	files, err := configfile.DiscoverServiceSourceFiles(dir)
	if err != nil {
		t.Fatalf("DiscoverServiceSourceFiles: %v", err)
	}
	sources, err := configfile.ExtractAndValidateServiceSources(files)
	if err != nil {
		t.Fatalf("ExtractAndValidateServiceSources: %v", err)
	}
	// Anchor each SourceFile to its absolute path just as configfile.LoadServiceRun does.
	for i := range sources {
		sources[i].SourceFile = filepath.Join(dir, filepath.FromSlash(sources[i].SourceFile))
	}
	prepared, hashes, err := prepareWorkspaceServiceSourceImports(sources)
	if err != nil {
		t.Fatalf("prepareWorkspaceServiceSourceImports: %v", err)
	}
	// Engine extension (`stripe`) is skipped; only spec-backed `acme-billing` prepares a primary + 2 attachments.
	if len(prepared) != 1 || len(hashes) != 1 || prepared[0].name != "acme-billing" || len(prepared[0].attach) != 2 {
		t.Fatalf("unexpected prepared imports: %+v hashes=%v", prepared, hashes)
	}
	primary, attachA2A, attachMCP := prepared[0].req, prepared[0].attach[0], prepared[0].attach[1]
	if primary.SourceFormat != "openapi" || primary.TargetType != "" || primary.DestinationVersion != "" || primary.OverlayContent == nil {
		t.Fatalf("unexpected primary import: %+v", primary)
	}
	if attachA2A.SourceFormat != "a2a_agent_card" || attachA2A.TargetType != "agent" || attachA2A.OverlayContent != nil || !strings.Contains(attachA2A.SourceContent, "Billing Agent") {
		t.Fatalf("unexpected A2A attachment import: %+v", attachA2A)
	}
	if attachMCP.SourceFormat != "mcp" || attachMCP.TargetType != "mcp" || attachMCP.SourceURL != "https://mcp.acme.example" || attachMCP.OverlayContent != nil {
		t.Fatalf("unexpected MCP attachment import: %+v", attachMCP)
	}

	var planned []api.SpecImportPlanRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			// Allow best-effort production warning check before service apply.
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "environment": "staging"})
		case "/integrations/import/plan":
			var req api.SpecImportPlanRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			planned = append(planned, req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id": "11111111-1111-4111-8111-111111111111", "review_hash": "rh",
				"action": "update_version", "target_version": "1.0.0",
			})
		case "/integrations/import/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id": "11111111-1111-4111-8111-111111111111", "operation_id": "11111111-1111-4111-8111-111111111111",
				"status": "applied", "phase": "complete", "commit_state": "committed",
				"service_id": "22222222-2222-4222-8222-222222222222", "service_version_id": "33333333-3333-4333-8333-333333333333",
				"slug": "acme-billing", "version": "1.0.0", "revision": 1,
			})
		default:
			t.Errorf("unexpected HTTP path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// Attachments require a concrete primary target_version and fail closed when omitted.
	if _, err := submitServiceSourceAttachments(api.NewClient(server.URL, "test-key"), prepared[0], &api.SpecImportPlanResponse{}); err == nil || !strings.Contains(err.Error(), "did not report the primary contract version") {
		t.Fatalf("expected missing target_version error, got %v", err)
	}
	attached, err := submitServiceSourceAttachments(api.NewClient(server.URL, "test-key"), prepared[0], &api.SpecImportPlanResponse{TargetVersion: "1.0.0"})
	// Both A2A (target_type=agent) and MCP (target_type=mcp) attachments must target primary version 1.0.0.
	if err != nil || !reflect.DeepEqual(attached, []string{"acme-billing:agent@1.0.0", "acme-billing:mcp@1.0.0"}) || len(planned) != 2 || planned[0].DestinationVersion != "1.0.0" {
		t.Fatalf("submitServiceSourceAttachments = (%v, %v) planned=%+v", attached, err, planned)
	}

	// Symlinked local contract specs must be rejected fail-closed.
	symDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.yaml")
	if err := os.WriteFile(outside, []byte("openapi: 3.1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(symDir, "fused", "specs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(symDir, "fused", "specs", "link.yaml")); err == nil {
		writeSprintConfig(t, symDir, "fused/services/sym.ts", `import { service } from "@fused/services";
export default service("sym", { from: { openapi: "../specs/link.yaml" } });`)
		symFiles, _ := configfile.DiscoverServiceSourceFiles(symDir)
		symSources, _ := configfile.ExtractAndValidateServiceSources(symFiles)
		symSources[0].SourceFile = filepath.Join(symDir, filepath.FromSlash(symSources[0].SourceFile))
		if _, _, err := prepareWorkspaceServiceSourceImports(symSources); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink rejection, got %v", err)
		}
	}

	// Bad OAuth2 PKCE without authorizationCode flow must fail overlay compilation locally.
	badDir := t.TempDir()
	writeSprintConfig(t, badDir, "fused/specs/api.yaml", "openapi: 3.1.0\n")
	writeSprintConfig(t, badDir, "fused/services/bad-auth.ts", `
import { service } from "@fused/services";
export default service("bad-auth", {
  from: { openapi: "../specs/api.yaml" },
  auth: { oauth2: { pkceRequired: true, flows: { clientCredentials: { tokenUrl: "https://auth.example/token", scopes: {} } } } },
});
`)
	badFiles, _ := configfile.DiscoverServiceSourceFiles(badDir)
	badSources, _ := configfile.ExtractAndValidateServiceSources(badFiles)
	badSources[0].SourceFile = filepath.Join(badDir, filepath.FromSlash(badSources[0].SourceFile))
	if _, _, err := prepareWorkspaceServiceSourceImports(badSources); err == nil || !strings.Contains(err.Error(), "pkce_required requires an authorizationCode flow") {
		t.Fatalf("expected PKCE overlay error, got %v", err)
	}
}

// compileOverlayJSONFromSource extracts a single service declaration and compiles its canonical ImportOverlay v2 JSON.
func compileOverlayJSONFromSource(t *testing.T, tsSource string) string {
	t.Helper()
	decl, err := configfile.ParseServiceModuleDecl([]byte(tsSource), "fused/services/test.ts")
	// Fail immediately if the test service source fails static extraction.
	if err != nil {
		t.Fatalf("ParseServiceModuleDecl failed: %v\nsource:\n%s", err, tsSource)
	}
	overlay, err := compileServiceSourceImportOverlay(decl)
	// Fail immediately if ImportOverlay v2 compilation fails.
	if err != nil {
		t.Fatalf("compileServiceSourceImportOverlay failed: %v\nsource:\n%s", err, tsSource)
	}
	raw, err := json.Marshal(overlay)
	// Fail immediately if canonical JSON encoding fails.
	if err != nil {
		t.Fatalf("marshal overlay: %v", err)
	}
	return string(raw)
}

// TestCompileServiceSourceImportOverlay_AuthBuildersMatchPlainObjects verifies all 6 auth.* builders (single + multi-scheme array)
// compile into the exact same canonical ImportOverlay v2 JSON as equivalent plain-object declarations.
func TestCompileServiceSourceImportOverlay_AuthBuildersMatchPlainObjects(t *testing.T) {
	pairs := []struct {
		name    string
		builder string
		plain   string
	}{
		{
			name: "bearer zero-arg matches tagged plain object",
			builder: `import { auth, service } from "@fused/services";
export default service("svc", { from: { openapi: "../specs/a.yaml" }, auth: auth.bearer() });`,
			plain: `import { service } from "@fused/services";
export default service("svc", { from: { openapi: "../specs/a.yaml" }, auth: { type: "bearer" } });`,
		},
		{
			name: "bearer named matches keyed plain object",
			builder: `import { auth, service } from "@fused/services";
export default service("svc", { from: { openapi: "../specs/a.yaml" }, auth: auth.bearer({ name: "bearer", bearerFormat: "JWT" }) });`,
			plain: `import { service } from "@fused/services";
export default service("svc", { from: { openapi: "../specs/a.yaml" }, auth: { bearer: { scheme: "bearer", bearerFormat: "JWT" } } });`,
		},
		{
			name: "basic zero-arg and emptyPassword match plain objects",
			builder: `import { auth, service } from "@fused/services";
export default service("svc", { from: { openapi: "../specs/a.yaml" }, auth: auth.basic({ name: "basic", emptyPassword: true }) });`,
			plain: `import { service } from "@fused/services";
export default service("svc", { from: { openapi: "../specs/a.yaml" }, auth: { basic: { emptyPassword: true } } });`,
		},
		{
			name: "apiKey matches keyed plain object",
			builder: `import { auth, service } from "@fused/services";
export default service("svc", { from: { openapi: "../specs/a.yaml" }, auth: auth.apiKey({ name: "apiKey", in: "header", paramName: "X-Api-Key" }) });`,
			plain: `import { service } from "@fused/services";
export default service("svc", { from: { openapi: "../specs/a.yaml" }, auth: { apiKey: { in: "header", paramName: "X-Api-Key" } } });`,
		},
		{
			name: "oauth2 matches keyed plain object",
			builder: `import { auth, service } from "@fused/services";
export default service("svc", {
  from: { openapi: "../specs/a.yaml" },
  auth: auth.oauth2({
    name: "acme_oauth",
    pkceRequired: true,
    scopesDelimiter: "space",
    tokenEndpointAuthMethod: "client_secret_post",
    flows: {
      authorizationCode: {
        authorizationUrl: "https://auth.example.com/authorize",
        tokenUrl: "https://auth.example.com/token",
        scopes: { read: "Read access" },
      },
    },
  }),
});`,
			plain: `import { service } from "@fused/services";
export default service("svc", {
  from: { openapi: "../specs/a.yaml" },
  auth: {
    oauth2: {
      name: "acme_oauth",
      pkceRequired: true,
      scopesDelimiter: "space",
      tokenEndpointAuthMethod: "client_secret_post",
      flows: {
        authorizationCode: {
          authorizationUrl: "https://auth.example.com/authorize",
          tokenUrl: "https://auth.example.com/token",
          scopes: { read: "Read access" },
        },
      },
    },
  },
});`,
		},
		{
			name: "oidc issuerUrl matches keyed plain object",
			builder: `import { auth, service } from "@fused/services";
export default service("svc", {
  from: { openapi: "../specs/a.yaml" },
  auth: auth.oidc({ name: "my_service_oidc", issuerUrl: "https://auth.example.com" }),
});`,
			plain: `import { service } from "@fused/services";
export default service("svc", {
  from: { openapi: "../specs/a.yaml" },
  auth: { oidc: { name: "my_service_oidc", issuerUrl: "https://auth.example.com" } },
});`,
		},
		{
			name: "mtls named via namespace import matches keyed plain object",
			builder: `import * as svc from "@fused/services";
export default svc.service("svc", { from: { openapi: "../specs/a.yaml" }, auth: svc.auth.mtls({ name: "mtls" }) });`,
			plain: `import { service } from "@fused/services";
export default service("svc", { from: { openapi: "../specs/a.yaml" }, auth: { mtls: true } });`,
		},
		{
			name: "multi-scheme builder array matches plain tagged array with explicit security",
			builder: `import { auth as serviceAuth, service } from "@fused/services";
export default service("svc", {
  from: { openapi: "../specs/a.yaml" },
  auth: [
    serviceAuth.oauth2({
      name: "acme_oauth",
      flows: { clientCredentials: { tokenUrl: "https://auth.example.com/token", scopes: { read: "Read" } } },
    }),
    serviceAuth.bearer(),
    serviceAuth.basic(),
    serviceAuth.mtls(),
  ],
  security: [{ acme_oauth: ["read"] }, ["bearer_1"], ["basic_2", "mtls_3"]],
});`,
			plain: `import { service } from "@fused/services";
export default service("svc", {
  from: { openapi: "../specs/a.yaml" },
  auth: [
    {
      type: "oauth2",
      name: "acme_oauth",
      flows: { clientCredentials: { tokenUrl: "https://auth.example.com/token", scopes: { read: "Read" } } },
    },
    { type: "bearer" },
    { type: "basic" },
    { type: "mtls" },
  ],
  security: [{ acme_oauth: ["read"] }, ["bearer_1"], ["basic_2", "mtls_3"]],
});`,
		},
	}

	for _, tc := range pairs {
		// Each builder form must emit byte-for-byte identical ImportOverlay v2 JSON to its plain-object equivalent.
		t.Run(tc.name, func(t *testing.T) {
			gotBuilder := compileOverlayJSONFromSource(t, tc.builder)
			gotPlain := compileOverlayJSONFromSource(t, tc.plain)
			if gotBuilder != gotPlain {
				t.Fatalf("overlay JSON mismatch:\nbuilder: %s\nplain:   %s", gotBuilder, gotPlain)
			}
		})
	}
}

// TestPlanAndApplyServiceModuleWithAuthBuilders verifies `fused-cli service plan <name>` and
// `fused-cli service apply <name>` compile `auth.*(...)` into canonical ImportOverlay v2 JSON end-to-end.
func TestPlanAndApplyServiceModuleWithAuthBuilders(t *testing.T) {
	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/specs/my-service.yaml", "openapi: 3.1.0\ninfo: { title: My Service, version: 1.0.0 }\npaths: {}\n")
	writeSprintConfig(t, dir, "fused/services/my-service.ts", `
import { auth, service } from "@fused/services";

export default service("my-service", {
  from: { openapi: "../specs/my-service.yaml" },
  ownerTeam: "team-platform",
  auth: auth.oidc({
    name: "my_service_oidc",
    issuerUrl: "https://auth.example.com",
  }),
});
`)

	var capturedOverlay string
	var importApplied bool
	var workspaceApplied bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Handle Registry import plan/apply and Engine workspace plan/apply for a single TS service module.
		switch r.URL.Path {
		case "/health":
			// Allow best-effort production warning check before service apply.
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "environment": "staging"})
		case "/integrations/import/plan":
			var req api.SpecImportPlanRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if req.OverlayContent != nil {
				capturedOverlay = *req.OverlayContent
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id": "11111111-1111-4111-8111-111111111111", "review_hash": "rh-oidc",
				"action": "create_service", "is_new_service": true, "slug": "my-service", "target_version": "1.0.0",
			})
		case "/integrations/import/apply":
			importApplied = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id": "11111111-1111-4111-8111-111111111111", "operation_id": "11111111-1111-4111-8111-111111111111",
				"status": "applied", "phase": "complete", "commit_state": "committed",
				"service_id": "22222222-2222-4222-8222-222222222222", "service_version_id": "33333333-3333-4333-8333-333333333333",
				"slug": "my-service", "version": "1.0.0", "revision": 1,
			})
		case "/workspace/config/plan":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id": "plan-ws-oidc", "config_key": "workspace", "source_hash": body["source_hash"], "summary": map[string]any{},
			})
		case "/workspace/config/apply":
			workspaceApplied = true
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "applied"})
		default:
			t.Errorf("unexpected HTTP path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	planOut := runCommandInDirOutput(t, dir, server.URL, []string{"service", "plan", "my-service"})
	// Plan must succeed cleanly and emit the canonical OIDC ImportOverlay v2 payload.
	if !strings.Contains(planOut, "my-service") {
		t.Fatalf("unexpected plan output:\n%s", planOut)
	}
	wantOverlay := `{"schema_version":2,"auth_configs":[{"name":"my_service_oidc","type":"openIdConnect","open_id_connect_url":"https://auth.example.com/.well-known/openid-configuration"}],"security_requirements":[{"schemes":[{"scheme":"my_service_oidc","scopes":[]}]}]}`
	if capturedOverlay != wantOverlay {
		t.Fatalf("captured overlay = %s, want %s", capturedOverlay, wantOverlay)
	}

	runCommandInDir(t, dir, server.URL, []string{"service", "apply", "my-service"})
	// Apply must commit both the Registry spec import and the deferred workspace config plan.
	if !importApplied || !workspaceApplied {
		t.Fatalf("expected importApplied=true workspaceApplied=true, got importApplied=%t workspaceApplied=%t", importApplied, workspaceApplied)
	}
}
