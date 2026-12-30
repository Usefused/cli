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

// serviceSyncTestFixture holds deterministic Engine/Registry snapshot payloads served by newServiceSyncMockServer.
type serviceSyncTestFixture struct {
	workspaceServices []api.WorkspaceService
	profiles          []api.WorkspaceConnectionProfile
	visibilities      []api.ServiceVisibility
	versionsBySlug    map[string][]api.ServiceVersion
}

// newServiceSyncMockServer serves read-only Engine and Registry endpoints consumed by `fused-cli service sync`.
func newServiceSyncMockServer(t *testing.T, fixture serviceSyncTestFixture) (*httptest.Server, *int) {
	t.Helper()
	planCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Route Engine membership/profile reads, Registry metadata reads, and optional workspace plan round-trip checks.
		switch r.URL.Path {
		case "/engine/graphql":
			body := decodeTestGraphQLBody(t, r)
			switch {
			case strings.Contains(body.Query, "workspaceServicePage"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"workspaceServicePage": map[string]any{
							"total": len(fixture.workspaceServices),
							"data":  fixture.workspaceServices,
						},
					},
				})
			case strings.Contains(body.Query, "workspaceConnectionProfiles"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"workspaceConnectionProfiles": fixture.profiles,
					},
				})
			default:
				t.Errorf("unexpected Engine GraphQL query: %s", body.Query)
				http.Error(w, "unexpected engine query", http.StatusBadRequest)
			}
		case "/graphql":
			body := decodeTestGraphQLBody(t, r)
			switch {
			case strings.Contains(body.Query, "servicesByIds"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"servicesByIds": fixture.visibilities,
					},
				})
			case strings.Contains(body.Query, "serviceVersions"):
				slug, _ := body.Variables["serviceId"].(string)
				versions := fixture.versionsBySlug[slug]
				if versions == nil {
					versions = []api.ServiceVersion{}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"serviceVersions": versions,
					},
				})
			default:
				t.Errorf("unexpected Registry GraphQL query: %s", body.Query)
				http.Error(w, "unexpected registry query", http.StatusBadRequest)
			}
		case "/workspace/config/plan":
			planCalls++
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode plan body: %v", err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":     "plan-roundtrip-1",
				"config_key":  "workspace",
				"source_hash": body["source_hash"],
				"summary":     map[string]any{},
			})
		default:
			t.Errorf("unexpected HTTP request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return server, &planCalls
}

// defaultServiceSyncFixture builds a multi-service fixture with owned Stripe and foreign @github/github services.
func defaultServiceSyncFixture() serviceSyncTestFixture {
	timeout := 30000
	baseURL := "https://api.stripe.com"
	return serviceSyncTestFixture{
		workspaceServices: []api.WorkspaceService{
			{
				ServiceID:        "00000000-0000-4000-8000-000000000101",
				ServiceName:      "Stripe",
				ServiceSlug:      "stripe",
				OwnerTeam:        "team-payments",
				Version:          "2026-09-30.endive",
				ServiceVersionID: "00000000-0000-4000-8000-000000000201",
				EnabledVersions: []api.WorkspaceServiceVersion{
					{Version: "2026-01-01", ServiceVersionID: "00000000-0000-4000-8000-000000000200", Status: "active"},
					{Version: "2026-09-30.endive", ServiceVersionID: "00000000-0000-4000-8000-000000000201", Status: "active"},
				},
			},
			{
				ServiceID:        "00000000-0000-4000-8000-000000000102",
				ServiceName:      "GitHub",
				ServiceSlug:      "@github/github",
				Version:          "2026-03-01",
				ServiceVersionID: "00000000-0000-4000-8000-000000000202",
				EnabledVersions: []api.WorkspaceServiceVersion{
					{Version: "2026-03-01", ServiceVersionID: "00000000-0000-4000-8000-000000000202", Status: "active"},
				},
			},
		},
		profiles: []api.WorkspaceConnectionProfile{
			{
				ServiceID:         "00000000-0000-4000-8000-000000000101",
				ServiceVersionID:  "00000000-0000-4000-8000-000000000201",
				AuthType:          "oauth",
				RegistryProfileID: "00000000-0000-4000-8000-000000000301",
				IsPublic:          true,
				Profile: map[string]any{
					"auth_type": "oauth",
					"auth_name": "StripeOAuth",
				},
			},
		},
		visibilities: []api.ServiceVisibility{
			{
				ServiceID:       "00000000-0000-4000-8000-000000000101",
				Slug:            "stripe",
				IsOwner:         true,
				IsPublic:        true,
				TimeoutMs:       &timeout,
				BaseURLOverride: &baseURL,
			},
			{
				ServiceID: "00000000-0000-4000-8000-000000000102",
				Slug:      "github",
				IsOwner:   false,
				IsPublic:  true,
				Provider:  &api.ServiceProviderIdentity{Handle: "github"},
			},
		},
		versionsBySlug: map[string][]api.ServiceVersion{
			"stripe": {
				{Name: "2026-01-01", IsPublic: false},
				{Name: "2026-09-30.endive", IsPublic: true},
			},
		},
	}
}

// TestServiceSyncPullsAllEnabledServicesAndRoundTripsThroughPlan proves zero-arg `service sync`
// writes every active service to fused/services/<slug>.ts, installs support types, never deletes
// unrelated local service files, and round-trips cleanly through LoadRun + planWorkspaceConfig.
func TestServiceSyncPullsAllEnabledServicesAndRoundTripsThroughPlan(t *testing.T) {
	dir := t.TempDir()
	// Seed an unrelated local-only service to verify service sync never deletes local files.
	localOnlyPath := writeSprintConfig(t, dir, "fused/services/local-only.ts", `
import { service } from "@fused/services";
export default service("local-only", { version: "1.0.0" });
`)

	fixture := defaultServiceSyncFixture()
	server, planCalls := newServiceSyncMockServer(t, fixture)
	defer server.Close()

	// 1. Run `fused-cli service sync --json` with no positional args to pull all active services.
	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "sync", "--json"})
	var report serviceSyncReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode service sync --json %q: %v", out, err)
	}
	wantAdded := []string{"@github/github", "stripe"}
	wantFiles := []string{"fused/services/github-github.ts", "fused/services/stripe.ts"}
	// Both active services must be reported as added with deterministic sorted file paths.
	if report.Checked || !reflect.DeepEqual(report.Added, wantAdded) || len(report.Updated) != 0 || len(report.Unchanged) != 0 || !reflect.DeepEqual(report.Files, wantFiles) {
		t.Fatalf("unexpected service sync report: %#v", report)
	}

	// 2. Verify support files (services.d.ts and tsconfig.json) were installed alongside synced modules.
	for _, supportRel := range []string{"fused/generated/services.d.ts", "fused/tsconfig.json"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(supportRel))); err != nil {
			t.Fatalf("expected support file %s after service sync: %v", supportRel, err)
		}
	}
	// Verify unrelated local-only module survived untouched.
	if _, err := os.Stat(localOnlyPath); err != nil {
		t.Fatalf("service sync unexpectedly deleted local-only.ts: %v", err)
	}

	// 3. Re-running `service sync --json` must be an idempotent no-op with both services unchanged.
	secondOut := runCommandInDirOutput(t, dir, server.URL, []string{"service", "sync", "--json"})
	var secondReport serviceSyncReport
	if err := json.Unmarshal([]byte(secondOut), &secondReport); err != nil {
		t.Fatalf("decode repeat service sync --json: %v", err)
	}
	if len(secondReport.Added) != 0 || len(secondReport.Updated) != 0 || !reflect.DeepEqual(secondReport.Unchanged, wantAdded) {
		t.Fatalf("repeat service sync should be unchanged, got %#v", secondReport)
	}

	// 4. Round-trip proof: LoadRun discovers all modules and `planWorkspaceConfig` plans cleanly.
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	run, err := configfile.LoadRun("")
	if err != nil {
		t.Fatalf("LoadRun after service sync failed: %v", err)
	}
	// Composed workspace must contain stripe, @github/github, and untouched local-only.
	if len(run.Configs) != 1 || len(run.Configs[0].Workspace.Services) != 3 {
		t.Fatalf("unexpected LoadRun workspace services: %#v", run.Configs)
	}
	stripeSvc := run.Configs[0].Workspace.Services["stripe"]
	if stripeSvc.ServiceID != "00000000-0000-4000-8000-000000000101" ||
		stripeSvc.OwnerTeam == nil || *stripeSvc.OwnerTeam != "team-payments" ||
		stripeSvc.Public == nil || !*stripeSvc.Public ||
		stripeSvc.ExecutionPolicy == nil || stripeSvc.ExecutionPolicy.TimeoutMs == nil || *stripeSvc.ExecutionPolicy.TimeoutMs != 30000 ||
		len(stripeSvc.Versions) != 2 || len(stripeSvc.Versions[1].ConnectionProfiles) != 1 {
		t.Fatalf("synced stripe round-trip lost fields: %#v", stripeSvc)
	}
	if _, err := planWorkspaceConfig(api.NewClient(server.URL, "test-key"), run.Configs[0], server.URL); err != nil {
		t.Fatalf("planWorkspaceConfig failed on synced TS modules: %v", err)
	}
	if *planCalls != 1 {
		t.Fatalf("expected 1 workspace plan call, got %d", *planCalls)
	}
}

// TestServiceSyncScopedArgsAndVersionPin verifies positional `<slug>` and `<slug>@<version>` filtering
// plus fail-closed rejection of inactive services or versions.
func TestServiceSyncScopedArgsAndVersionPin(t *testing.T) {
	dir := t.TempDir()
	fixture := defaultServiceSyncFixture()
	server, _ := newServiceSyncMockServer(t, fixture)
	defer server.Close()

	// 1. Pull only stripe@2026-09-30.endive; github must not be written.
	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "sync", "stripe@2026-09-30.endive", "--json"})
	var report serviceSyncReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode pinned sync report: %v", err)
	}
	if !reflect.DeepEqual(report.Added, []string{"stripe"}) || !reflect.DeepEqual(report.Files, []string{"fused/services/stripe.ts"}) {
		t.Fatalf("unexpected pinned sync report: %#v", report)
	}
	if _, err := os.Stat(filepath.Join(dir, "fused", "services", "github-github.ts")); !os.IsNotExist(err) {
		t.Fatalf("scoped service sync unexpectedly wrote github-github.ts")
	}
	parsed, err := configfile.ParseFile(filepath.Join(dir, "fused", "services", "stripe.ts"))
	if err != nil {
		t.Fatalf("parse pinned stripe.ts: %v", err)
	}
	// Only the explicitly requested version should appear after a pinned sync.
	if versions := parsed.Workspace.Services["stripe"].Versions; len(versions) != 1 || versions[0].Version != "2026-09-30.endive" {
		t.Fatalf("pinned sync wrote unexpected versions: %+v", versions)
	}

	// 2. Syncing stripe@2026-01-01 preserves the already-declared sibling version 2026-09-30.endive.
	runCommandInDir(t, dir, server.URL, []string{"service", "sync", "stripe@2026-01-01"})
	parsedAfterSibling, err := configfile.ParseFile(filepath.Join(dir, "fused", "services", "stripe.ts"))
	if err != nil {
		t.Fatalf("parse sibling-pinned stripe.ts: %v", err)
	}
	if len(parsedAfterSibling.Workspace.Services["stripe"].Versions) != 2 {
		t.Fatalf("sibling version was dropped by pinned sync: %+v", parsedAfterSibling.Workspace.Services["stripe"].Versions)
	}

	// 3. Requesting an inactive service or inactive version fails closed without touching files.
	if msg := runCommandInDirExpectError(t, dir, server.URL, []string{"service", "sync", "nonexistent"}); !strings.Contains(msg, "is not active") {
		t.Fatalf("expected inactive service error, got %q", msg)
	}
	if msg := runCommandInDirExpectError(t, dir, server.URL, []string{"service", "sync", "stripe@9999-01-01"}); !strings.Contains(msg, "is not active") {
		t.Fatalf("expected inactive version error, got %q", msg)
	}
}

// TestServiceSyncSafeMergePreservesLocallyAuthoredFields verifies re-running `service sync` over an existing
// spec-backed `fused/services/stripe.ts` preserves `from`, `auth`, `headers`, `cache`, `after`, and `deprecations`
// while refreshing remote `serviceId`, `versions`, `executionPolicy`, `connectionProfiles`, `ownerTeam`, and `public`.
func TestServiceSyncSafeMergePreservesLocallyAuthoredFields(t *testing.T) {
	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/specs/stripe.yaml", "openapi: 3.1.0\ninfo: { title: Stripe, version: 2026-09-30.endive }\npaths: {}\n")
	stripePath := writeSprintConfig(t, dir, "fused/services/stripe.ts", `
import { auth, service, usePii } from "@fused/services";

export default service("stripe", {
  serviceId: "00000000-0000-4000-8000-000000000101",
  from: { openapi: "../specs/stripe.yaml" },
  version: "2025-01-01",
  ownerTeam: "old-team",
  public: false,
  auth: auth.oidc({
    name: "stripe_oidc",
    issuerUrl: "https://auth.stripe.example",
  }),
  headers: {
    "Stripe-Account": "acct_123",
  },
  cache: { ttl: "5m" },
  executionPolicy: {
    serverVariables: {
      region: "us-east",
    },
  },
  deprecations: [
    {
      version: "2025-01-01",
      deletionDate: "2026-12-01",
      reason: "Upgrade to 2026-09-30.endive",
    },
  ],
  after() {
    usePii({ fields: { "$.customer.email": true } });
  },
});
`)

	fixture := defaultServiceSyncFixture()
	server, _ := newServiceSyncMockServer(t, fixture)
	defer server.Close()

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "sync", "stripe", "--json"})
	var report serviceSyncReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode safe-merge sync JSON: %v", err)
	}
	if !reflect.DeepEqual(report.Updated, []string{"stripe"}) || len(report.Added) != 0 {
		t.Fatalf("expected stripe to be updated, got %#v", report)
	}

	raw, err := os.ReadFile(stripePath)
	if err != nil {
		t.Fatal(err)
	}
	decl, err := configfile.ParseServiceModuleDecl(raw, "fused/services/stripe.ts")
	if err != nil {
		t.Fatalf("ParseServiceModuleDecl after merge failed: %v\n%s", err, raw)
	}
	// Verify every locally authored field survived untouched.
	if decl.FromKind != "openapi" || decl.Location != "../specs/stripe.yaml" {
		t.Fatalf("spec from was lost: kind=%q loc=%q", decl.FromKind, decl.Location)
	}
	if !decl.HasAuth || !strings.Contains(string(raw), "auth.oidc(") {
		t.Fatalf("auth.oidc(...) was lost:\n%s", raw)
	}
	if decl.Headers["Stripe-Account"] != "acct_123" {
		t.Fatalf("headers were lost: %#v", decl.Headers)
	}
	if !decl.HasCache || !strings.Contains(decl.RawCacheSpec, "5m") {
		t.Fatalf("cache was lost: has=%t raw=%q", decl.HasCache, decl.RawCacheSpec)
	}
	if len(decl.AfterHooks) != 1 || !decl.AfterHooks[0].Fields["$.customer.email"] {
		t.Fatalf("after() usePii hook was lost: %#v", decl.AfterHooks)
	}
	if len(decl.Deprecations) != 1 || decl.Deprecations[0].EffectiveAt != "2026-12-01" {
		t.Fatalf("deprecations were lost: %#v", decl.Deprecations)
	}

	// Verify every Engine-owned field was refreshed cleanly from remote snapshot.
	if decl.ServiceID != "00000000-0000-4000-8000-000000000101" {
		t.Fatalf("serviceId was not refreshed: %q", decl.ServiceID)
	}
	if decl.OwnerTeam == nil || *decl.OwnerTeam != "team-payments" {
		t.Fatalf("ownerTeam was not refreshed: %v", decl.OwnerTeam)
	}
	if decl.Public == nil || !*decl.Public {
		t.Fatalf("public was not refreshed: %v", decl.Public)
	}
	if decl.ExecutionPolicy == nil || decl.ExecutionPolicy.TimeoutMs == nil || *decl.ExecutionPolicy.TimeoutMs != 30000 ||
		decl.ExecutionPolicy.ServerVariables["region"] != "us-east" {
		t.Fatalf("executionPolicy merge unexpected: %#v", decl.ExecutionPolicy)
	}
	if len(decl.Versions) != 2 || decl.Versions[1].Version != "2026-09-30.endive" || len(decl.Versions[1].ConnectionProfiles) != 1 {
		t.Fatalf("versions/connectionProfiles were not refreshed: %#v", decl.Versions)
	}
}

// TestServiceSyncCheckAndDirFlagsAreReadOnly verifies `--check --dir <path> --json` reports exact changes without writing any files.
func TestServiceSyncCheckAndDirFlagsAreReadOnly(t *testing.T) {
	workDir := t.TempDir()
	projectDir := filepath.Join(workDir, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := defaultServiceSyncFixture()
	server, _ := newServiceSyncMockServer(t, fixture)
	defer server.Close()

	out := runCommandInDirOutput(t, workDir, server.URL, []string{"service", "sync", "--dir", projectDir, "--check", "--json"})
	var report serviceSyncReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode --check --json output %q: %v", out, err)
	}
	// Check mode must set Checked=true and list all would-be added services and files.
	if !report.Checked || len(report.Added) != 2 || len(report.Files) != 2 {
		t.Fatalf("unexpected --check report: %#v", report)
	}
	// Check mode must not create fused/ or any TypeScript files on disk.
	if _, err := os.Stat(filepath.Join(projectDir, "fused")); !os.IsNotExist(err) {
		t.Fatalf("--check unexpectedly created fused/ directory: %v", err)
	}
}
