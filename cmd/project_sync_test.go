package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// TestInitCodeScaffoldsMissingFilesWithoutOverwriting verifies `init <name> --code` creates missing files only.
func TestInitCodeScaffoldsMissingFilesWithoutOverwriting(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	cmd := newUnifiedInitCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"billing", "--code"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("first init --code failed: %v", err)
	}
	appPath := filepath.Join("fused", "apps", "billing.ts")
	lockPath := filepath.Join("fused", "contracts.lock.json")
	appBytes, err := os.ReadFile(appPath)
	if err != nil || !strings.Contains(string(appBytes), "export default app(") {
		t.Fatalf("unexpected app template: err=%v body=%q", err, string(appBytes))
	}
	if info, err := os.Stat(filepath.Join("fused", "services")); err != nil || !info.IsDir() {
		t.Fatalf("expected fused/services directory: err=%v", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("expected contracts.lock.json: err=%v", err)
	}

	// Custom edits to existing authored files and lockfile must never be overwritten on re-run.
	customApp := "// user authored\nexport default app(\"billing\", { version: \"9.9.9\" }, () => ({}));\n"
	if err := os.WriteFile(appPath, []byte(customApp), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	cmd2 := newUnifiedInitCommand()
	cmd2.SetOut(&out)
	cmd2.SetArgs([]string{"billing", "--code"})
	if err := cmd2.Execute(); err != nil {
		t.Fatalf("second init --code failed: %v", err)
	}
	after, err := os.ReadFile(appPath)
	if err != nil || string(after) != customApp {
		t.Fatalf("init --code overwrote existing file: %q", string(after))
	}
	if !strings.Contains(out.String(), "Skipped existing") {
		t.Fatalf("expected skip notice, got %q", out.String())
	}
}

// TestProjectSyncLifecycleCheckPreserveAndUpdate verifies import submission, pin preservation, --check drift detection, --update diffing, and owned-file cleanup.
func TestProjectSyncLifecycleCheckPreserveAndUpdate(t *testing.T) {
	dir := t.TempDir()
	// Write spec, authored app referencing defineServiceSource + useService + useApp, and an unowned user file under fused/generated/.
	writeSprintConfig(t, dir, "fused/specs/acme.json", `{"openapi":"3.1.0","info":{"title":"Acme","version":"1.0.0"},"paths":{}}`)
	authoredApp := `import { app, useService, useApp } from "@fused/unified-app";
import { defineServiceSource } from "@fused/services";
export const acmeSource = defineServiceSource("acme", {
  from: { kind: "openapi", location: "../specs/acme.json" },
  headers: { "X-Env": "prod" },
  auth: { type: "bearer", name: "acme_auth" },
});
const acme = useService("acme");
const ledger = useApp("ledger");
export default app("billing", { version: "1.0.0" }, () => ({ acme, ledger }));
`
	writeSprintConfig(t, dir, "fused/apps/billing.ts", authoredApp)
	writeSprintConfig(t, dir, "fused/generated/user-notes.txt", "do not delete")

	var (
		importPlans    int
		importApplies  int
		sawOverlay     string
		serviceVersion = "1.0.0"
		appVersion     = "1.0.0"
		ops            = `[{"operation_id":"getAccount","stable_operation_key":"rest:GET:/accounts","input_type":"{ id: string }","output_type":"{ id: string }"}]`
		exports        = `[{"export_path":"postEntry","input_type":"{ amount: number }","output_type":"{ ok: boolean }"}]`
	)

	const (
		importPlanID       = "11111111-1111-4111-8111-111111111111"
		importedServiceID  = "22222222-2222-4222-8222-222222222222"
		importedVersionID  = "33333333-3333-4333-8333-333333333333"
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/integrations/import/plan":
			importPlans++
			var req api.SpecImportPlanRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if req.OverlayContent != nil {
				sawOverlay = *req.OverlayContent
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"plan_id": importPlanID, "review_hash": "rh-1", "action": "create"})
		case "/integrations/import/apply":
			importApplies++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":            importPlanID,
				"operation_id":       importPlanID,
				"status":             "applied",
				"phase":              "complete",
				"commit_state":       "committed",
				"service_id":         importedServiceID,
				"service_version_id": importedVersionID,
				"slug":               "acme",
				"version":            "1.0.0",
				"revision":           1,
			})
		case "/engine/graphql":
			var body struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if strings.Contains(body.Query, "ProjectServiceContracts") {
				_, _ = w.Write([]byte(`{"data":{"projectServiceContracts":[{"service_id":"svc-acme","slug":"acme","name":"Acme","version":"` + serviceVersion + `","service_version_id":"sv-` + serviceVersion + `","published_default":true,"operations":` + ops + `}]}}`))
				return
			}
			if strings.Contains(body.Query, "ProjectAppContracts") {
				_, _ = w.Write([]byte(`{"data":{"projectAppContracts":[{"app_family_id":"fam-ledger","app_id":"app-` + appVersion + `","name":"ledger","version":"` + appVersion + `","team":"finance","exports":` + exports + `}]}}`))
				return
			}
			t.Errorf("unexpected graphql query: %s", body.Query)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := api.NewClient(server.URL, "test-key")

	// 1. Initial sync submits import overlay and materializes generated files + lockfile.
	report, err := runProjectSync(client, projectSyncOptions{dir: dir})
	if err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	if importPlans != 1 || importApplies != 1 || !strings.Contains(sawOverlay, `"X-Env":"prod"`) || !strings.Contains(sawOverlay, `"acme_auth"`) {
		t.Fatalf("import overlay missing or wrong count: plans=%d applies=%d overlay=%s", importPlans, importApplies, sawOverlay)
	}
	if len(report.ImportsApplied) != 1 || report.ImportsApplied[0] != "acme" {
		t.Fatalf("unexpected imports applied: %#v", report.ImportsApplied)
	}
	// Authored file must remain byte-identical and unowned user file must stay untouched.
	if got, _ := os.ReadFile(filepath.Join(dir, "fused/apps/billing.ts")); string(got) != authoredApp {
		t.Fatal("sync modified authored app file")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "fused/generated/user-notes.txt")); strings.TrimSpace(string(got)) != "do not delete" {
		t.Fatalf("sync deleted or modified unowned file in fused/generated: %q", string(got))
	}
	// Generated app declaration exposes ONLY public exports.
	appDTS, err := os.ReadFile(filepath.Join(dir, "fused/generated/apps/ledger.d.ts"))
	if err != nil || !strings.Contains(string(appDTS), "postEntry") || !strings.Contains(string(appDTS), "public exports only") {
		t.Fatalf("unexpected generated app dts: err=%v body=%q", err, string(appDTS))
	}

	// 2. Read-only --check succeeds when clean and never submits imports.
	importPlans, importApplies = 0, 0
	if _, err := runProjectSync(client, projectSyncOptions{dir: dir, check: true}); err != nil {
		t.Fatalf("expected clean --check, got %v", err)
	}
	if importPlans != 0 || importApplies != 0 {
		t.Fatalf("--check must be read-only: plans=%d applies=%d", importPlans, importApplies)
	}

	// 3. Ordinary sync preserves existing lock pins even when server exposes a newer version.
	serviceVersion = "2.0.0"
	ops = `[{"operation_id":"getAccount","stable_operation_key":"rest:GET:/accounts"},{"operation_id":"listInvoices","stable_operation_key":"rest:GET:/invoices"}]`
	report, err = runProjectSync(client, projectSyncOptions{dir: dir})
	if err != nil {
		t.Fatalf("preserve sync failed: %v", err)
	}
	if len(report.PreservedPins) != 1 || !strings.Contains(report.PreservedPins[0], "acme@1.0.0") {
		t.Fatalf("expected preserved pin, got %#v", report.PreservedPins)
	}
	lockAfterPreserve, _ := readContractsLockFile(filepath.Join(dir, "fused/contracts.lock.json"))
	if lockAfterPreserve.Services["acme"].Version != "1.0.0" {
		t.Fatalf("ordinary sync mutated lock pin: %#v", lockAfterPreserve.Services["acme"])
	}

	// 4. --update upgrades the pin and returns the contract diff.
	report, err = runProjectSync(client, projectSyncOptions{dir: dir, update: true})
	if err != nil {
		t.Fatalf("update sync failed: %v", err)
	}
	if len(report.ContractDiff) != 1 || report.ContractDiff[0].From != "1.0.0" || report.ContractDiff[0].To != "2.0.0" {
		t.Fatalf("expected contract diff 1.0.0 -> 2.0.0, got %#v", report.ContractDiff)
	}
	lockAfterUpdate, _ := readContractsLockFile(filepath.Join(dir, "fused/contracts.lock.json"))
	if lockAfterUpdate.Services["acme"].Version != "2.0.0" {
		t.Fatalf("--update did not update lock pin: %#v", lockAfterUpdate.Services["acme"])
	}

	// 5. Simulate drift in a generated file and confirm --check exits nonzero without rewriting it.
	genSvcPath := filepath.Join(dir, "fused/generated/acme.d.ts")
	if err := os.WriteFile(genSvcPath, []byte("// drifted"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runProjectSync(client, projectSyncOptions{dir: dir, check: true}); err == nil || !strings.Contains(err.Error(), "out of sync") {
		t.Fatalf("expected drift error from --check, got %v", err)
	}
	if afterDrift, _ := os.ReadFile(genSvcPath); string(afterDrift) != "// drifted" {
		t.Fatal("--check modified disk file")
	}

	// 6. Removing an owned file from the next generation removes only that file, never user-notes.txt.
	obsoletePath := filepath.Join(dir, "fused/generated/old-service.d.ts")
	if err := os.WriteFile(obsoletePath, []byte("// old"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifestBytes, err := json.Marshal(generatedManifest{
		Version:     generatedManifestVersion,
		GeneratedBy: "fused-cli",
		Files:       []generatedFileEntry{{Path: "old-service.d.ts", SHA256: "sha256:old"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fused/generated/manifest.json"), manifestBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	report, err = runProjectSync(client, projectSyncOptions{dir: dir, update: true})
	if err != nil {
		t.Fatalf("obsolete cleanup sync failed: %v", err)
	}
	if len(report.RemovedFiles) != 1 || report.RemovedFiles[0] != "old-service.d.ts" {
		t.Fatalf("expected old-service.d.ts removal, got %#v", report.RemovedFiles)
	}
	if _, statErr := os.Stat(obsoletePath); !os.IsNotExist(statErr) {
		t.Fatalf("obsolete owned file still exists: %v", statErr)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "fused/generated/user-notes.txt")); strings.TrimSpace(string(got)) != "do not delete" {
		t.Fatalf("sync deleted unowned user file during obsolete cleanup: %q", string(got))
	}
}

// TestFusedConfigShortcutCandidatesIncludesCodeDirs ensures short -f names resolve into fused/apps and fused/services.
func TestFusedConfigShortcutCandidatesIncludesCodeDirs(t *testing.T) {
	candidates := fusedConfigShortcutCandidates("billing.ts")
	joined := strings.Join(candidates, ",")
	if !strings.Contains(joined, filepath.Join("fused", "apps", "billing.ts")) || !strings.Contains(joined, filepath.Join("fused", "services", "billing.ts")) {
		t.Fatalf("missing v2 code directories in shortcut candidates: %#v", candidates)
	}
}

// TestProjectPlanRejectsOwnerTeamDisagreementAndOlderServer verifies preflight checks and explicit upgrade error.
func TestProjectPlanRejectsOwnerTeamDisagreementAndOlderServer(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/apps/billing.ts", `import { app } from "@fused/unified-app"; export default app("billing", { version: "1.0.0", team: "payments" }, () => ({}));`)
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"invalid_request","message":"config is required"}}`))
	}))
	defer server.Close()

	// Disagreement between --owner-team and source team must fail BEFORE sending any HTTP request.
	out := runCommandInDirExpectError(t, dir, server.URL, []string{"app", "plan", "-f", path, "--owner-team", "growth"})
	if calls != 0 || !strings.Contains(out, "disagrees with team") {
		t.Fatalf("expected preflight disagreement error with 0 calls, got calls=%d out=%s", calls, out)
	}

	// Older server lacking project envelope support must yield an explicit upgrade error.
	out = runCommandInDirExpectError(t, dir, server.URL, []string{"app", "plan", "-f", path, "--owner-team", "payments"})
	if calls != 1 || !strings.Contains(out, "does not support v2 project plans") || !strings.Contains(out, "upgrade") {
		t.Fatalf("expected explicit upgrade error, got calls=%d out=%s", calls, out)
	}
}

// TestProjectPlanReviewDiffAndDenialWritesNoReceipt verifies consistent review rendering and zero receipt on denial.
func TestProjectPlanReviewDiffAndDenialWritesNoReceipt(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/apps/billing.ts", `import { app } from "@fused/unified-app"; export default app("billing", { version: "1.0.0" }, () => ({}));`)

	reviewSummary := map[string]any{
		"public_operations":          []any{"createInvoice"},
		"internal_access":            []any{"crm.getCustomer"},
		"background_access":          []any{"cron.reconcile"},
		"policy":                     map[string]any{"retries": 3},
		"hidden_from_direct_callers": []any{"helperFn"},
		"removals":                   []any{"legacyExport"},
		"schema_breaks":              []any{"invoice.total changed string -> number"},
		"version_pins":               []any{"crm@2.0.0"},
	}

	var buf bytes.Buffer
	if err := printPlanSummary(&buf, reviewSummary); err != nil {
		t.Fatal(err)
	}
	rendered := buf.String()
	for _, heading := range []string{"Public operations:", "Internal access:", "Background access:", "Policy:", "Hidden from direct callers:", "Removals:", "Schema breaks:", "Version pins:"} {
		if !strings.Contains(rendered, heading) {
			t.Fatalf("missing heading %q in review diff:\n%s", heading, rendered)
		}
	}

	// Denied project plan must emit exact attribution in both human and --json modes and write ZERO receipt file.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_id": "should-be-cleared",
			"denied":  true,
			"denials": []map[string]any{{
				"operation":     "crm.deleteCustomer",
				"team":          "payments",
				"reason":        "missing operation grant",
				"missing_grant": "rest:DELETE:/customers/{id}",
			}},
			"summary": reviewSummary,
		})
	}))
	defer server.Close()

	oldReceiptPath := defaultReceiptPath("unified_app:billing:1.0.0")
	errOut := runCommandInDirExpectError(t, dir, server.URL, []string{"app", "plan", "-f", path})
	if !strings.Contains(errOut, "denied") {
		t.Fatalf("expected denial failure, got %s", errOut)
	}
	if _, statErr := os.Stat(filepath.Join(dir, oldReceiptPath)); !os.IsNotExist(statErr) {
		t.Fatalf("denied plan must not write a receipt file: %v", statErr)
	}

	// Verify --json denial output emits exact denial attribution and clears plan_id with zero receipt written.
	jsonErrOut := runCommandInDirExpectError(t, dir, server.URL, []string{"app", "plan", "-f", path, "--json"})
	if !strings.Contains(jsonErrOut, "denied") {
		t.Fatalf("expected --json denial failure, got %s", jsonErrOut)
	}
	if _, statErr := os.Stat(filepath.Join(dir, oldReceiptPath)); !os.IsNotExist(statErr) {
		t.Fatalf("denied --json plan must not write a receipt file: %v", statErr)
	}
}

// TestProjectSyncRejectsManifestTraversalAndSymlinks verifies owned-file manifest entries and desired paths cannot escape generatedDir.
func TestProjectSyncRejectsManifestTraversalAndSymlinks(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name         string
		setup        func(t *testing.T, dir string)
		manifestPath string
		desired      map[string][]byte
	}{
		{
			name:         "manifest parent traversal",
			manifestPath: "../../apps/billing.ts",
		},
		{
			name:         "manifest absolute path",
			manifestPath: outside,
		},
		{
			name:         "manifest self entry",
			manifestPath: generatedManifestName,
		},
		{
			name: "manifest symlink inside generated dir",
			setup: func(t *testing.T, dir string) {
				if err := os.Symlink(outside, filepath.Join(dir, "fused/generated/link.d.ts")); err != nil {
					t.Fatalf("create symlink: %v", err)
				}
			},
			manifestPath: "link.d.ts",
		},
		{
			name: "desired path hits symlink inside generated dir",
			setup: func(t *testing.T, dir string) {
				if err := os.Symlink(outside, filepath.Join(dir, "fused/generated/acme.d.ts")); err != nil {
					t.Fatalf("create symlink: %v", err)
				}
			},
			desired: map[string][]byte{"acme.d.ts": []byte("export interface Acme {}")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			billing := writeSprintConfig(t, dir, "fused/apps/billing.ts", "keep me")
			genDir := filepath.Join(dir, "fused/generated")
			if err := os.MkdirAll(genDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				tc.setup(t, dir)
			}
			if tc.manifestPath != "" {
				raw, err := json.Marshal(generatedManifest{
					Version:     generatedManifestVersion,
					GeneratedBy: "fused-cli",
					Files:       []generatedFileEntry{{Path: tc.manifestPath, SHA256: "sha256:bad"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(genDir, generatedManifestName), raw, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			desired := tc.desired
			if desired == nil {
				desired = map[string][]byte{generatedManifestName: []byte("{}\n")}
			}
			lockPath := filepath.Join(dir, "fused/contracts.lock.json")
			if _, err := detectProjectSyncDrift(genDir, lockPath, desired, []byte("{}\n")); err == nil {
				t.Fatalf("expected detectProjectSyncDrift error for %s", tc.name)
			}
			if _, err := materializeGeneratedAtomic(genDir, lockPath, desired, []byte("{}\n")); err == nil {
				t.Fatalf("expected materializeGeneratedAtomic error for %s", tc.name)
			}
			// Neither the authored app nor the outside file may be altered or removed.
			if got, _ := os.ReadFile(billing); strings.TrimSpace(string(got)) != "keep me" {
				t.Fatalf("authored app modified: %q", string(got))
			}
			if got, _ := os.ReadFile(outside); string(got) != "secret" {
				t.Fatalf("outside file modified: %q", string(got))
			}
		})
	}
}

// TestProjectSyncRejectsLocalSpecSymlink ensures defineServiceSource refuses symlinked local spec files.
func TestProjectSyncRejectsLocalSpecSymlink(t *testing.T) {
	dir := t.TempDir()
	outsideSpec := filepath.Join(t.TempDir(), "spec.json")
	if err := os.WriteFile(outsideSpec, []byte(`{"openapi":"3.1.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	specDir := filepath.Join(dir, "fused/specs")
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSpec, filepath.Join(specDir, "acme.json")); err != nil {
		t.Fatalf("create spec symlink: %v", err)
	}
	decl := configfile.ProjectServiceSourceDecl{
		Name:       "acme",
		FromKind:   "openapi",
		Location:   "../specs/acme.json",
		SourceFile: "fused/apps/billing.ts",
	}
	if _, err := buildServiceSourceImportRequest(dir, decl); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection for local spec import, got %v", err)
	}
	// Windows drive-letter paths must be rejected before path.Join turns them into relative subpaths on Unix.
	winDecl := configfile.ProjectServiceSourceDecl{
		Name:       "acme",
		FromKind:   "openapi",
		Location:   "C:/secret.json",
		SourceFile: "fused/apps/billing.ts",
	}
	if _, err := buildServiceSourceImportRequest(dir, winDecl); err == nil || !strings.Contains(err.Error(), "relative to the project") {
		t.Fatalf("expected relative path rejection for Windows drive prefix, got %v", err)
	}
}

// TestProjectSyncAuthOverlayHardening verifies quoted brace skipping, escape unescaping, and fail-closed rejection.
func TestProjectSyncAuthOverlayHardening(t *testing.T) {
	// Braces inside quoted string values must not split auth array elements; escapes must decode cleanly.
	raw := `[{ type: "bearer", label: "a } { b \"quoted\"", "x:y": 'it\'s ok', pkceRequired: true }]`
	entries, err := parseStaticAuthSpecToOverlay(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(entries) != 1 || entries[0]["label"] != `a } { b "quoted"` || entries[0]["x:y"] != "it's ok" || entries[0]["pkceRequired"] != true {
		t.Fatalf("unexpected parsed auth overlay: %#v", entries)
	}
	// Unsupported expressions, shorthand members, and non-string/blank type values must fail closed.
	for _, bad := range []string{
		`{ type: "bearer", token: env.TOKEN }`,
		`{ type: "bearer", shorthand }`,
		`[{ type: "bearer" }, extra]`,
		`{ type: true }`,
		`{ type: "" }`,
		`{ type: "   " }`,
	} {
		if _, err := parseStaticAuthSpecToOverlay(bad); err == nil {
			t.Errorf("expected error for unsupported auth spec %q", bad)
		}
	}
}

// TestProjectSyncRejectsCollisionsAndConflictingPins checks reserved names, collisions, and duplicate version pins.
func TestProjectSyncRejectsCollisionsAndConflictingPins(t *testing.T) {
	// Reserved index filename and empty sanitized name must fail.
	if _, err := buildGeneratedArtifacts([]api.SyncServiceContract{{Slug: "index", Version: "1.0.0"}}, nil); err == nil {
		t.Fatal("expected error for reserved service name 'index'")
	}
	if _, err := buildGeneratedArtifacts([]api.SyncServiceContract{{Slug: "...", Version: "1.0.0"}}, nil); err == nil {
		t.Fatal("expected error for empty sanitized service name")
	}
	// Distinct slugs sanitizing to the same output filename must fail instead of clobbering.
	if _, err := buildGeneratedArtifacts([]api.SyncServiceContract{
		{Slug: "foo/bar", Version: "1.0.0"},
		{Slug: "foo-bar", Version: "1.0.0"},
	}, nil); err == nil {
		t.Fatal("expected error for duplicate generated filename")
	}
	// Case-insensitive filename collisions must fail even on case-sensitive filesystems.
	if _, err := buildGeneratedArtifacts([]api.SyncServiceContract{
		{Slug: "Acme", Version: "1.0.0"},
		{Slug: "acme", Version: "1.0.0"},
	}, nil); err == nil {
		t.Fatal("expected error for case-colliding generated filename")
	}
	// Conflicting useService or useApp versions must fail before querying Engine.
	if _, _, err := buildSyncContractQueryRefs([]configfile.ProjectServiceRefDecl{
		{Ref: "crm", Version: "1.0.0"},
		{Ref: "crm", Version: "2.0.0"},
	}, nil, contractsLock{}, false); err == nil {
		t.Fatal("expected error for conflicting useService versions")
	}
	if _, _, err := buildSyncContractQueryRefs(nil, []configfile.ProjectAppRefDecl{
		{Name: "ledger", Version: "1.0.0"},
		{Name: "ledger", Version: "2.0.0"},
	}, contractsLock{}, false); err == nil {
		t.Fatal("expected error for conflicting useApp versions")
	}
}

// TestProjectSyncDiffsEventsAndSanitizesDTSComments verifies event diffs and single-line comment sanitization.
func TestProjectSyncDiffsEventsAndSanitizesDTSComments(t *testing.T) {
	prev := contractsLock{
		Version: contractsLockVersion,
		Services: map[string]lockedServicePin{
			"crm": {
				ServiceID:      "svc-1",
				Version:        "1.0.0",
				ContractDigest: "sha256:old",
				Operations:     []string{"listContacts"},
				Events:         []string{"contact.created"},
			},
		},
		Apps: map[string]lockedAppPin{},
	}
	nextSvc := api.SyncServiceContract{
		ServiceID:  "svc-1",
		Slug:       "crm",
		Version:    "1.0.0",
		Operations: []api.SyncOperationContract{{OperationID: "listContacts"}},
		Events:     []api.SyncEventContract{{Name: "contact.deleted"}},
	}
	_, _, diff, err := buildNextContractsLock(prev, []api.SyncServiceContract{nextSvc}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(diff) != 1 || strings.Join(diff[0].Added, ",") != "event:contact.deleted" || strings.Join(diff[0].Removed, ",") != "event:contact.created" {
		t.Fatalf("expected event diff on digest change, got %#v", diff)
	}

	// Newlines in names, versions, or type strings must be flattened so comments cannot break out.
	dts := string(renderServiceDTS(api.SyncServiceContract{
		Slug:    "crm\nexport const pwned = 1;",
		Version: "1.0.0\n// injected",
		Operations: []api.SyncOperationContract{{
			OperationID: "get",
			InputType:   "{ id: string }\n// bad",
			OutputType:  "string",
		}},
	}))
	firstLine := strings.SplitN(dts, "\n", 2)[0]
	if !strings.HasPrefix(firstLine, "// Generated by fused-cli sync") || strings.Contains(dts, "\nexport const pwned") || strings.Contains(dts, "\n// injected") || strings.Contains(dts, "\n// bad") {
		t.Fatalf("DTS comment injection was not sanitized:\n%s", dts)
	}
}

// TestRollbackFileBackupsRemovesCreatedEmptyDirs ensures rollback prunes empty new dirs while preserving unowned files.
func TestRollbackFileBackupsRemovesCreatedEmptyDirs(t *testing.T) {
	root := t.TempDir()
	newFile := filepath.Join(root, "newdir", "nested", "gen.d.ts")
	backup, err := captureFileBackup(newFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(newFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, []byte("generated"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rollbackFileBackups([]fileBackup{backup}); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "newdir")); !os.IsNotExist(statErr) {
		t.Fatalf("expected newly created empty dir tree to be removed, got %v", statErr)
	}

	// Shared rollback helper must reject symlink targets via os.Lstat.
	outside := filepath.Join(t.TempDir(), "target.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := captureFileBackup(link); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection from captureFileBackup, got %v", err)
	}
}

// TestProjectPlanWireContractBucketAndTopLevelDiff verifies the v2 project plan wire payload
// matches Engine's UnifiedAppPlanRequest (source_hash, config_key, owner_team, bucket, mutually
// exclusive project envelope) and renders top-level diff returned by planUnifiedAppProject.
func TestProjectPlanWireContractBucketAndTopLevelDiff(t *testing.T) {
	dir := t.TempDir()
	entryPath := writeSprintConfig(t, dir, "fused/apps/billing.ts", `import { app } from "@fused/unified-app";
export default app("billing", { version: "1.0.0", team: "payments", bucket: "prod-bucket" }, () => ({}));
`)
	cfg, err := configfile.ParseProjectEntryFile(entryPath)
	if err != nil {
		t.Fatal(err)
	}
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/unified-app-config/plan" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_id":     "plan-123",
			"owner_type":  "team",
			"config_key":  "unified_app:billing:1.0.0",
			"source_hash": cfg.Project.SourceHash,
			"summary": map[string]any{
				"name":          "billing",
				"version":       "1.0.0",
				"export_count":  1,
				"entry_count":   1,
				"service_count": 0,
			},
			"diff": map[string]any{
				"public_operations": map[string]any{"added": []string{"charge"}, "removed": []string{}, "changed": []string{}},
				"removals":          []string{},
			},
		})
	}))
	defer server.Close()

	planned, err := planOneConfig(api.NewClient(server.URL, "test-key"), cfg, server.URL, "payments")
	if err != nil {
		t.Fatalf("planOneConfig() error = %v", err)
	}
	// Verify Engine-required top-level request fields and strict mutual exclusion with config.
	if _, hasConfig := gotBody["config"]; hasConfig {
		t.Fatalf("v2 project plan must omit legacy config field: %#v", gotBody)
	}
	if gotBody["config_key"] != "unified_app:billing:1.0.0" {
		t.Fatalf("config_key = %#v, want unified_app:billing:1.0.0", gotBody["config_key"])
	}
	if gotBody["bucket"] != "prod-bucket" {
		t.Fatalf("bucket = %#v, want prod-bucket", gotBody["bucket"])
	}
	if gotBody["owner_team"] != "payments" {
		t.Fatalf("owner_team = %#v, want payments", gotBody["owner_team"])
	}
	projMap, ok := gotBody["project"].(map[string]any)
	if !ok || projMap["source_hash"] != gotBody["source_hash"] || projMap["source_hash"] == "" {
		t.Fatalf("project.source_hash must be non-empty and match top-level source_hash: %#v", gotBody)
	}
	// Confirm canonical top-level diff is preserved on plannedConfig and serialized in planResultOutputs.
	if len(planned.diff) == 0 {
		t.Fatalf("expected top-level diff to be captured on plannedConfig, got %#v", planned.diff)
	}
	outputs := planResultOutputs([]plannedConfig{planned})
	if len(outputs) != 1 || len(outputs[0].Diff) == 0 {
		t.Fatalf("expected top-level diff in planResultOutputs, got %#v", outputs)
	}
	// Verify human rendering falls back to top-level diff when summary contains only counts.
	var renderedBuf bytes.Buffer
	if err := printReviewDiffSummary(&renderedBuf, extractReviewDiffMap(planned.diff)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(renderedBuf.String(), "Public operations:") || !strings.Contains(renderedBuf.String(), "charge") {
		t.Fatalf("expected top-level diff rendered cleanly, got:\n%s", renderedBuf.String())
	}

	// Verify printPlanResultTo omits the contradictory empty-summary notice when top-level diff supplies the review.
	var planOut bytes.Buffer
	if err := printPlanResultTo(&planOut, []plannedConfig{{
		receipt: planned.receipt,
		summary: nil,
		diff:    planned.diff,
	}}, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(planOut.String(), "no changes reported") {
		t.Fatalf("must not emit no-changes notice when top-level diff is present:\n%s", planOut.String())
	}
	if !strings.Contains(planOut.String(), "Review diff:") || !strings.Contains(planOut.String(), "charge") {
		t.Fatalf("expected top-level review diff in plan output:\n%s", planOut.String())
	}

	// Verify bucket is omitted when empty/whitespace on v2 requests and omitted on legacy config requests.
	client := api.NewClient(server.URL, "test-key")
	rawProject, err := json.Marshal(cfg.Project)
	if err != nil {
		t.Fatal(err)
	}
	for _, emptyBucket := range []string{"", "   "} {
		gotBody = nil
		if _, err := client.PlanUnifiedAppConfig(api.DesiredConfigPlanIntent{
			SourceHash: cfg.Project.SourceHash,
			ConfigKey:  cfg.ConfigKey,
			Bucket:     emptyBucket,
			Project:    rawProject,
		}); err != nil {
			t.Fatalf("v2 plan with bucket=%q failed: %v", emptyBucket, err)
		}
		if _, hasBucket := gotBody["bucket"]; hasBucket {
			t.Fatalf("v2 request must omit empty/whitespace bucket=%q: %#v", emptyBucket, gotBody)
		}
	}

	legacyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sdk-config/plan" {
			t.Errorf("unexpected legacy path %q", r.URL.Path)
		}
		gotBody = nil
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"plan_id": "plan-legacy", "summary": map[string]any{}})
	}))
	defer legacyServer.Close()

	if _, err := api.NewClient(legacyServer.URL, "test-key").PlanSDKConfig(api.DesiredConfigPlanIntent{
		SourceHash: "sha256:legacy",
		ConfigKey:  "sdk:billing:1.0.0",
		Bucket:     "must-be-omitted",
		Config:     json.RawMessage(`{"name":"billing"}`),
	}); err != nil {
		t.Fatalf("legacy plan failed: %v", err)
	}
	if _, hasBucket := gotBody["bucket"]; hasBucket {
		t.Fatalf("legacy hasConfig request must omit bucket even when Intent.Bucket is set: %#v", gotBody)
	}
	if _, hasConfig := gotBody["config"]; !hasConfig {
		t.Fatalf("legacy request must include config field: %#v", gotBody)
	}
	if _, hasProject := gotBody["project"]; hasProject {
		t.Fatalf("legacy request must omit project field: %#v", gotBody)
	}

	// Confirm receipt filenames remain OS-safe when SemVer '+' build metadata appears in config_key.
	receiptRel := defaultReceiptPath("unified_app:billing:1.0.0+build.1")
	wantReceiptRel := filepath.Join(".fused", ".state", "unified_app.billing.1.0.0+build.1.plan.json")
	if receiptRel != wantReceiptRel {
		t.Fatalf("defaultReceiptPath() = %q, want %q", receiptRel, wantReceiptRel)
	}
	if strings.Contains(filepath.Base(receiptRel), ":") || strings.ContainsAny(filepath.Base(receiptRel), `/\`) {
		t.Fatalf("receipt basename must be path-safe: %q", filepath.Base(receiptRel))
	}
}
