package cmd

import (
	"bytes"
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
		importPlanID      = "11111111-1111-4111-8111-111111111111"
		importedServiceID = "22222222-2222-4222-8222-222222222222"
		importedVersionID = "33333333-3333-4333-8333-333333333333"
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
	// Confirm initial sync applied the plan with default_headers, override_default_headers, and auth_configs intact.
	if importPlans != 1 || importApplies != 1 || !strings.Contains(sawOverlay, `"X-Env":"prod"`) || !strings.Contains(sawOverlay, `"override_default_headers":true`) || !strings.Contains(sawOverlay, `"acme_auth"`) {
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

	// Engine planEntryAccess rows must render as "+ entry → ops" arrows instead of raw JSON blobs.
	var accessBuf bytes.Buffer
	if err := printPlanSummary(&accessBuf, map[string]any{
		"internal_access": []any{
			map[string]any{"entry_id": "refundInvoice", "change": "added", "added_ops": []any{"op_billing_createRefund", "op_billing_getInvoice"}},
			map[string]any{"entry_id": "sync", "change": "changed", "added_ops": []any{"op_a"}, "removed_apps": []any{"dir.lookup"}},
			map[string]any{"entry_id": "legacy", "change": "removed"},
		},
		"hidden_from_direct_callers": []any{"op_billing_createRefund"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"+ refundInvoice → op_billing_createRefund, op_billing_getInvoice",
		"~ sync → +op_a, -app:dir.lookup",
		"- legacy\n",
		"    - op_billing_createRefund\n",
	} {
		if !strings.Contains(accessBuf.String(), line) {
			t.Fatalf("missing %q in rendered internal access:\n%s", line, accessBuf.String())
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
	raw := `[{
		type: "oauth2",
		name: "a } { b \"quoted\"",
		pkceRequired: true,
		flows: {
			authorizationCode: {
				authorizationUrl: "https://auth.example/authorize",
				tokenUrl: "https://auth.example/token",
				scopes: { "x:y": 'it\'s ok } { still' }
			}
		}
	}]`
	configs, reqs, err := lowerStaticAuthPolicyToOverlay(raw, false, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Confirm escaped quotes, embedded braces, and PKCE flag survive lowering intact alongside default OR security.
	if len(configs) != 1 || configs[0].Name != `a } { b "quoted"` || !configs[0].PKCERequired ||
		configs[0].OAuth2Flows["authorizationCode"].Scopes["x:y"] != "it's ok } { still" {
		t.Fatalf("unexpected lowered auth configs: %#v", configs)
	}
	if len(reqs) != 1 || len(reqs[0].Schemes) != 1 || reqs[0].Schemes[0].Scheme != `a } { b "quoted"` {
		t.Fatalf("unexpected default security requirements: %#v", reqs)
	}
	// Unsupported expressions, shorthand members, unknown fields, and non-string/blank type values must fail closed.
	for _, bad := range []string{
		`{ type: "bearer", token: env.TOKEN }`,
		`{ type: "bearer", unknownField: "x" }`,
		`{ type: "bearer", shorthand }`,
		`[{ type: "bearer" }, extra]`,
		`{ type: true }`,
		`{ type: "" }`,
		`{ type: "   " }`,
		`{}`,
		`[]`,
		`{ bearer: false }`,
		`{ bearer: { scheme: "basic" } }`,
		`{ apiKey: { in: "header" } }`,
		`{ oauth2: { flows: {} } }`,
	} {
		if _, _, err := lowerStaticAuthPolicyToOverlay(bad, false, ""); err == nil {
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

// TestCompileServiceSourceAuthAllSixSchemesAndForms verifies canonical lowering of all 6 TypeScript
// AuthDeclaration schemes across keyed-map, single-object, and array forms plus default OR and explicit OR-of-AND security_requirements.
func TestCompileServiceSourceAuthAllSixSchemesAndForms(t *testing.T) {
	// 1. Keyed-map form exercising all 6 schemes and default OR security_requirements.
	keyedDecl := configfile.ProjectServiceSourceDecl{
		Name:       "billing",
		FromKind:   "mcp",
		Location:   "https://mcp.billing.example",
		HasHeaders: true,
		Headers:    map[string]string{"X-Api-Version": "2026-01"},
		HasAuth:    true,
		RawAuthSpec: `{
			bearer: { scheme: "bearer", bearerFormat: "JWT" },
			basic: { emptyPassword: true },
			apiKey: { in: "header", paramName: "X-Vendor-Key" },
			oauth2: {
				pkceRequired: true,
				scopesDelimiter: "comma",
				tokenEndpointAuthMethod: "client_secret_post",
				oauth2MetadataUrl: "https://auth.billing.example/.well-known/oauth-authorization-server",
				flows: {
					authorizationCode: {
						authorizationUrl: "https://auth.billing.example/authorize",
						tokenUrl: "https://auth.billing.example/token",
						refreshUrl: "https://auth.billing.example/refresh",
						scopes: { "invoices:read": "Read invoices", "invoices:write": "Write invoices" }
					},
					clientCredentials: {
						tokenUrl: "https://auth.billing.example/token"
					},
					deviceCode: {
						deviceAuthorizationUrl: "https://auth.billing.example/device",
						tokenUrl: "https://auth.billing.example/token"
					}
				}
			},
			oidc: { issuerUrl: "https://issuer.billing.example/" },
			mtls: true
		}`,
	}
	overlay, err := compileServiceSourceImportOverlay(keyedDecl)
	// Valid keyed map with all 6 schemes must compile without error.
	if err != nil || overlay == nil {
		t.Fatalf("compileServiceSourceImportOverlay(keyed) = (%#v, %v)", overlay, err)
	}
	wantConfigs := []overlayAuthConfig{
		{Name: "bearer", Type: "http", Scheme: "bearer"},
		{Name: "basic", Type: "http", Scheme: "basic", BasicPasswordMode: "empty"},
		{Name: "apiKey", Type: "apiKey", Location: "header", KeyName: "X-Vendor-Key"},
		{
			Name:                    "oauth2",
			Type:                    "oauth2",
			OAuth2MetadataURL:       "https://auth.billing.example/.well-known/oauth-authorization-server",
			PKCERequired:            true,
			ScopesDelimiter:         "comma",
			TokenEndpointAuthMethod: "client_secret_post",
			OAuth2Flows: map[string]overlayOAuth2Flow{
				"authorizationCode": {
					AuthorizationURL: "https://auth.billing.example/authorize",
					TokenURL:         "https://auth.billing.example/token",
					RefreshURL:       "https://auth.billing.example/refresh",
					Scopes:           map[string]string{"invoices:read": "Read invoices", "invoices:write": "Write invoices"},
				},
				"clientCredentials": {
					TokenURL: "https://auth.billing.example/token",
					Scopes:   map[string]string{},
				},
				"deviceAuthorization": {
					DeviceAuthorizationURL: "https://auth.billing.example/device",
					TokenURL:               "https://auth.billing.example/token",
					Scopes:                 map[string]string{},
				},
			},
		},
		{Name: "oidc", Type: "openIdConnect", OpenIDConnectURL: "https://issuer.billing.example/.well-known/openid-configuration"},
		{Name: "mtls", Type: "mutualTLS"},
	}
	if !reflect.DeepEqual(overlay.AuthConfigs, wantConfigs) {
		t.Fatalf("keyed AuthConfigs mismatch:\ngot:  %#v\nwant: %#v", overlay.AuthConfigs, wantConfigs)
	}
	wantDefaultOR := []overlaySecurityAlternative{
		{Schemes: []overlaySecurityRequirement{{Scheme: "bearer", Scopes: []string{}}}},
		{Schemes: []overlaySecurityRequirement{{Scheme: "basic", Scopes: []string{}}}},
		{Schemes: []overlaySecurityRequirement{{Scheme: "apiKey", Scopes: []string{}}}},
		{Schemes: []overlaySecurityRequirement{{Scheme: "oauth2", Scopes: []string{}}}},
		{Schemes: []overlaySecurityRequirement{{Scheme: "oidc", Scopes: []string{}}}},
		{Schemes: []overlaySecurityRequirement{{Scheme: "mtls", Scopes: []string{}}}},
	}
	// Omitted security must default to OR across every declared auth config in author order.
	if !reflect.DeepEqual(overlay.SecurityRequirements, wantDefaultOR) {
		t.Fatalf("default OR SecurityRequirements mismatch:\ngot:  %#v\nwant: %#v", overlay.SecurityRequirements, wantDefaultOR)
	}
	// Inspect marshaled JSON directly to confirm override_default_headers, non-nil `"scopes":{}` on flows, and zero unknown fields like bearer_format.
	rawJSON, err := json.Marshal(overlay)
	// Overlay JSON marshaling must succeed so wire fields can be inspected directly.
	if err != nil {
		t.Fatal(err)
	}
	jsonStr := string(rawJSON)
	// Non-empty defineServiceSource headers must emit override_default_headers: true.
	if !overlay.OverrideDefaultHeaders || !strings.Contains(jsonStr, `"override_default_headers":true`) {
		t.Fatalf("expected override_default_headers:true when headers are declared: %s", jsonStr)
	}
	// Unsupported OpenAPI-only hints such as bearer_format must stay omitted from Registry overlays.
	if strings.Contains(jsonStr, "bearer_format") || strings.Contains(jsonStr, "bearerFormat") {
		t.Fatalf("overlay JSON must omit unsupported bearer_format field: %s", jsonStr)
	}
	// Flows without explicit scopes must still serialize `"scopes":{}` rather than null.
	if !strings.Contains(jsonStr, `"clientCredentials":{"token_url":"https://auth.billing.example/token","scopes":{}}`) {
		t.Fatalf("expected non-nil empty scopes object {} on clientCredentials flow: %s", jsonStr)
	}

	// 2. Single tagged-object form across each of the 6 schemes (including explicit discoveryUrl and http/basic aliases).
	singleCases := []struct {
		name    string
		rawAuth string
		want    overlayAuthConfig
	}{
		{
			name:    "single bearer via http scheme",
			rawAuth: `{ type: "http", scheme: "bearer", name: "httpBearer" }`,
			want:    overlayAuthConfig{Name: "httpBearer", Type: "http", Scheme: "bearer"},
		},
		{
			name:    "single basic",
			rawAuth: `{ type: "basic", emptyPassword: true }`,
			want:    overlayAuthConfig{Name: "basic_0", Type: "http", Scheme: "basic", BasicPasswordMode: "empty"},
		},
		{
			name:    "single apiKey query location",
			rawAuth: `{ type: "api_key", location: "query", keyName: "api_token" }`,
			want:    overlayAuthConfig{Name: "api_key_0", Type: "apiKey", Location: "query", KeyName: "api_token"},
		},
		{
			name:    "single oauth2 implicit and password flows",
			rawAuth: `{ type: "oauth2", name: "legacyOAuth", flows: { implicit: { authorizationUrl: "https://a.example/auth" }, password: { tokenUrl: "https://a.example/token" } } }`,
			want: overlayAuthConfig{
				Name: "legacyOAuth",
				Type: "oauth2",
				OAuth2Flows: map[string]overlayOAuth2Flow{
					"implicit": {AuthorizationURL: "https://a.example/auth", Scopes: map[string]string{}},
					"password": {TokenURL: "https://a.example/token", Scopes: map[string]string{}},
				},
			},
		},
		{
			name:    "single oidc explicit discoveryUrl",
			rawAuth: `{ type: "openIdConnect", name: "sso", discoveryUrl: "https://sso.example/.well-known/openid-configuration" }`,
			want:    overlayAuthConfig{Name: "sso", Type: "openIdConnect", OpenIDConnectURL: "https://sso.example/.well-known/openid-configuration"},
		},
		{
			name:    "single mtls",
			rawAuth: `{ type: "mutualTLS", name: "clientCert" }`,
			want:    overlayAuthConfig{Name: "clientCert", Type: "mutualTLS"},
		},
	}
	for _, tc := range singleCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := compileServiceSourceImportOverlay(configfile.ProjectServiceSourceDecl{
				Name:        "svc",
				FromKind:    "graphql",
				Location:    "./schema.graphql",
				HasAuth:     true,
				RawAuthSpec: tc.rawAuth,
			})
			// Single-object declarations must lower to 1 auth_config and 1 default security_requirements entry.
			if err != nil || got == nil || len(got.AuthConfigs) != 1 {
				t.Fatalf("compileServiceSourceImportOverlay() = (%#v, %v)", got, err)
			}
			if !reflect.DeepEqual(got.AuthConfigs[0], tc.want) {
				t.Fatalf("AuthConfig = %#v, want %#v", got.AuthConfigs[0], tc.want)
			}
			wantSec := []overlaySecurityAlternative{{Schemes: []overlaySecurityRequirement{{Scheme: tc.want.Name, Scopes: []string{}}}}}
			// Omitted security on single-scheme auth must default to a single OR branch for that scheme.
			if !reflect.DeepEqual(got.SecurityRequirements, wantSec) {
				t.Fatalf("SecurityRequirements = %#v, want %#v", got.SecurityRequirements, wantSec)
			}
			singleRaw, marshalErr := json.Marshal(got)
			// Auth-only overlays without declared headers must omit override_default_headers completely.
			if marshalErr != nil || got.OverrideDefaultHeaders || strings.Contains(string(singleRaw), "override_default_headers") {
				t.Fatalf("auth-only overlay must omit override_default_headers: err=%v json=%s", marshalErr, string(singleRaw))
			}
		})
	}

	// 3. Array of tagged objects with explicit OR-of-AND security tuples (both object and string-array forms).
	arrOverlay, err := compileServiceSourceImportOverlay(configfile.ProjectServiceSourceDecl{
		Name:     "payments",
		FromKind: "graphql",
		Location: "./payments.graphql",
		HasAuth:  true,
		RawAuthSpec: `[
			{ type: "oauth2", name: "oauth", flows: { authorizationCode: { authorizationUrl: "https://a.example", tokenUrl: "https://t.example", scopes: { "pay:read": "Read", "pay:write": "Write" } } } },
			{ type: "mtls", name: "cert" },
			{ type: "apiKey", name: "hdrKey", in: "header", paramName: "X-Pay-Key" }
		]`,
		HasSecurity:     true,
		RawSecuritySpec: `[{ oauth: ["pay:read"], cert: [] }, ["hdrKey", "cert"]]`,
	})
	if err != nil || arrOverlay == nil {
		t.Fatalf("array compileServiceSourceImportOverlay() = (%#v, %v)", arrOverlay, err)
	}
	wantExplicitSec := []overlaySecurityAlternative{
		{
			Schemes: []overlaySecurityRequirement{
				{Scheme: "oauth", Scopes: []string{"pay:read"}},
				{Scheme: "cert", Scopes: []string{}},
			},
		},
		{
			Schemes: []overlaySecurityRequirement{
				{Scheme: "hdrKey", Scopes: []string{}},
				{Scheme: "cert", Scopes: []string{}},
			},
		},
	}
	if !reflect.DeepEqual(arrOverlay.SecurityRequirements, wantExplicitSec) {
		t.Fatalf("explicit OR-of-AND SecurityRequirements = %#v, want %#v", arrOverlay.SecurityRequirements, wantExplicitSec)
	}

	// Reject unknown scheme references, duplicate schemes in an AND tuple, duplicate auth names,
	// invalid OAuth2 endpoints/PKCE/metadata URLs/token auth methods, and disallowed security scopes.
	for _, badSec := range []struct {
		rawAuth string
		rawSec  string
	}{
		{`[{ type: "bearer", name: "b" }]`, `[["unknown"]]`},
		{`[{ type: "bearer", name: "b" }]`, `[{ unknown: [] }]`},
		{`[{ type: "bearer", name: "b" }]`, `[["b", "b"]]`},
		{`[{ type: "bearer", name: "dup" }, { type: "mtls", name: "dup" }]`, `[["dup"]]`},
		{`[{ type: "bearer", name: "b" }]`, `[]`},
		{`[{ type: "bearer", name: "b" }]`, `[{ b: ["read"] }]`},
		{`[{ type: "apiKey", name: "k", in: "header", paramName: "X-Key" }]`, `[{ k: ["read"] }]`},
		{`[{ type: "oidc", name: "sso", issuerUrl: "https://sso.example" }]`, `[{ sso: [""] }]`},
		{`[{ type: "oauth2", name: "oa", flows: { clientCredentials: { tokenUrl: "https://a.example/token", scopes: { "read": "Read" } } } }]`, `[{ oa: ["write"] }]`},
		{`[{ type: "oauth2", name: "oa", tokenEndpointAuthMethod: "basic", flows: { clientCredentials: { tokenUrl: "https://a.example/token" } } }]`, `[["oa"]]`},
		{`[{ type: "oauth2", name: "oa", oauth2MetadataUrl: "http://insecure.example/meta", flows: { clientCredentials: { tokenUrl: "https://a.example/token" } } }]`, `[["oa"]]`},
		{`[{ type: "oauth2", name: "oa", oauth2MetadataUrl: "https://user:secret@auth.example/meta", flows: { clientCredentials: { tokenUrl: "https://a.example/token" } } }]`, `[["oa"]]`},
		{`[{ type: "oauth2", name: "oa", flows: { authorizationCode: { tokenUrl: "https://a.example/token" } } }]`, `[["oa"]]`},
		{`[{ type: "oauth2", name: "oa", flows: { clientCredentials: { authorizationUrl: "https://a.example/auth" } } }]`, `[["oa"]]`},
		{`[{ type: "oauth2", name: "oa", flows: { deviceAuthorization: { deviceAuthorizationUrl: "http://a.example/device", tokenUrl: "https://a.example/token" } } }]`, `[["oa"]]`},
		{`[{ type: "oauth2", name: "oa", pkceRequired: true, flows: { clientCredentials: { tokenUrl: "https://a.example/token" } } }]`, `[["oa"]]`},
		{`[{ type: "oauth2", name: "oa", oauth2MetadataUrl: "https://auth.example/.well-known/oauth", flows: { authorizationCode: { tokenUrl: "https://a.example/token" } } }]`, `[["oa"]]`},
		{`[{ type: "oauth2", name: "oa", oauth2MetadataUrl: "https://auth.example/.well-known/oauth", pkceRequired: true, flows: { clientCredentials: { tokenUrl: "https://a.example/token" } } }]`, `[["oa"]]`},
		{`[{ type: "oauth2", name: "oa", oauth2MetadataUrl: "https://auth.example/.well-known/oauth", flows: { clientCredentials: { tokenUrl: "https://a.example/token", scopes: { "read": "Read" } } } }]`, `[{ oa: ["undeclared"] }]`},
	} {
		_, err := compileServiceSourceImportOverlay(configfile.ProjectServiceSourceDecl{
			Name:            "bad",
			FromKind:        "openapi",
			Location:        "./a.yaml",
			HasAuth:         true,
			RawAuthSpec:     badSec.rawAuth,
			HasSecurity:     true,
			RawSecuritySpec: badSec.rawSec,
		})
		if err == nil {
			t.Errorf("expected error for auth=%s security=%s", badSec.rawAuth, badSec.rawSec)
		}
	}

	// Confirm OIDC scopes remain permitted in security_requirements (whereas OAuth2 always enforces flow scope declaration).
	oidcScoped, err := compileServiceSourceImportOverlay(configfile.ProjectServiceSourceDecl{
		Name:            "sso-svc",
		FromKind:        "mcp",
		Location:        "https://mcp.example",
		HasAuth:         true,
		RawAuthSpec:     `{ oidc: { issuerUrl: "https://sso.example" } }`,
		HasSecurity:     true,
		RawSecuritySpec: `[{ oidc: ["openid", "profile"] }]`,
	})
	if err != nil || oidcScoped == nil || len(oidcScoped.SecurityRequirements[0].Schemes[0].Scopes) != 2 {
		t.Fatalf("expected OIDC scopes to succeed, got (%#v, %v)", oidcScoped, err)
	}
}

// TestSyncAttachesMultiSurfaceServiceSourceOntoPrimaryVersion verifies a multi-surface defineServiceSource
// (OpenAPI + A2A Agent Card) imports the OpenAPI contract first, then attaches the Agent Card onto the exact
// version Registry reported, carrying auth/header overlays only on the primary import.
func TestSyncAttachesMultiSurfaceServiceSourceOntoPrimaryVersion(t *testing.T) {
	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/specs/billing.yaml", "openapi: 3.1.0\ninfo: { title: Billing, version: 1.0.0 }\npaths: {}\n")
	writeSprintConfig(t, dir, "fused/specs/billing-agent.json", `{"name":"Billing Agent","skills":[]}`)
	writeSprintConfig(t, dir, "fused/services/billing.ts", `
import { defineServiceSource, service } from "@fused/services";
export const billing = defineServiceSource("acme-billing", {
  from: { a2a: "../specs/billing-agent.json", openapi: "../specs/billing.yaml" },
  headers: { "X-Api-Version": "2026-01" },
});
export default service("billing-managed", { version: "1.0.0" }, () => ({}));
`)
	var planned []api.SpecImportPlanRequest
	targetVersion := "1.0.0"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Only Registry import plan/apply endpoints participate in defineServiceSource submission.
		switch r.URL.Path {
		case "/integrations/import/plan":
			var req api.SpecImportPlanRequest
			// Malformed wire payloads must fail the test immediately.
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			planned = append(planned, req)
			_ = json.NewEncoder(w).Encode(map[string]any{"plan_id": "11111111-1111-4111-8111-111111111111", "review_hash": "rh", "action": "update_version", "target_version": targetVersion})
		case "/integrations/import/apply":
			// Apply responses must prove the committed outcome or the client rejects them.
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

	report, err := runProjectSync(api.NewClient(server.URL, "test-key"), projectSyncOptions{dir: dir})
	if err != nil {
		t.Fatalf("runProjectSync() failed: %v", err)
	}
	// One declaration is reported once even though it produced two Registry imports.
	if !reflect.DeepEqual(report.ImportsApplied, []string{"acme-billing"}) || len(planned) != 2 {
		t.Fatalf("ImportsApplied=%v planned=%d, want one source and two imports", report.ImportsApplied, len(planned))
	}
	primary, attached := planned[0], planned[1]
	// The OpenAPI primary goes first, carries the header overlay, and targets no explicit version.
	if primary.SourceFormat != "openapi" || primary.TargetType != "" || primary.DestinationVersion != "" || primary.OverlayContent == nil {
		t.Fatalf("unexpected primary import: %+v", primary)
	}
	// The Agent Card attaches onto the reported version under the same service identity without an overlay.
	if attached.SourceFormat != "a2a_agent_card" || attached.TargetType != "agent" || attached.DestinationVersion != "1.0.0" ||
		attached.Slug != primary.Slug || attached.Name != "acme-billing" || attached.OverlayContent != nil || !strings.Contains(attached.SourceContent, "Billing Agent") {
		t.Fatalf("unexpected attachment import: %+v", attached)
	}

	// Without a reported primary version, attachment must fail closed rather than guess a destination.
	targetVersion = ""
	planned = nil
	if _, err := runProjectSync(api.NewClient(server.URL, "test-key"), projectSyncOptions{dir: dir}); err == nil || !strings.Contains(err.Error(), "did not report the primary contract version") {
		t.Fatalf("expected missing target_version error, got %v (planned=%d)", err, len(planned))
	}
	// The attachment plan must never be sent when the anchor version is unknown.
	if len(planned) != 1 {
		t.Fatalf("planned %d imports without a primary version, want 1", len(planned))
	}
}

// TestSyncRoutesAllFiveServiceSourceProtocolsAndRejectsInvalidDeclarations verifies end-to-end fused-cli sync
// routing for openapi, mcp, a2a (URL and local Agent Card), googleDiscovery, and graphql (including canonical
// source_format, target_type, compiled overlays, and fail-closed rejection on templated headers / dynamic expressions).
func TestSyncRoutesAllFiveServiceSourceProtocolsAndRejectsInvalidDeclarations(t *testing.T) {
	dir := t.TempDir()
	agentCardJSON := `{"name":"Support Agent","supportedInterfaces":[],"skills":[]}`
	writeSprintConfig(t, dir, "fused/specs/openapi.json", `{"openapi":"3.1.0","info":{"title":"OpenAPI","version":"1.0.0"},"paths":{}}`)
	writeSprintConfig(t, dir, "fused/specs/schema.graphql", `type Query { ping: String }`)
	writeSprintConfig(t, dir, "fused/specs/discovery.json", `{"kind":"discovery#restDescription","name":"drive","version":"v3"}`)
	writeSprintConfig(t, dir, "fused/services/agent-card.json", agentCardJSON)
	writeSprintConfig(t, dir, "fused/services/all.ts", `
import { defineServiceSource, service } from "@fused/services";

export const s1 = defineServiceSource("svc-openapi", {
  from: { openapi: "../specs/openapi.json" },
});
export const s2 = defineServiceSource("svc-mcp", {
  from: { mcp: "https://mcp.example.com/sse" },
  auth: { bearer: { scheme: "bearer" } },
  headers: { "X-Mcp-Version": "2026-01" },
});
export const s3 = defineServiceSource("svc-a2a", {
  from: { kind: "a2a", location: "https://a2a.example.com/.well-known/agent.json" },
  auth: { mtls: true },
  headers: { "X-Agent-Env": "prod" },
});
export const s3Local = defineServiceSource("svc-a2a-local", {
  from: { a2a: "./agent-card.json" },
  auth: { bearer: { scheme: "bearer" } },
  headers: { "X-Agent-Channel": "support" },
});
export const s4 = defineServiceSource("svc-gdisc", {
  from: { googleDiscovery: "../specs/discovery.json" },
});
export const s5 = defineServiceSource("svc-graphql", {
  from: { kind: "graphql", location: "../specs/schema.graphql" },
  auth: { apiKey: { in: "header", paramName: "X-GraphQL-Key" } },
});

export default service("all-sources", { version: "1.0.0" }, () => ({}));
`)

	seenRequests := make(map[string]api.SpecImportPlanRequest)
	seenFormats := make(map[string]string)
	seenTargets := make(map[string]string)
	seenOverlays := make(map[string]importOverlayPayload)
	const planUUID = "11111111-1111-4111-8111-111111111111"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Dispatch only the import plan and apply endpoints used by defineServiceSource submission.
		switch r.URL.Path {
		case "/integrations/import/plan":
			var req api.SpecImportPlanRequest
			// Capture wire decode errors so malformed payloads fail the test immediately.
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			seenRequests[req.Slug] = req
			seenFormats[req.Slug] = req.SourceFormat
			seenTargets[req.Slug] = req.TargetType
			// Unmarshal non-nil overlays to verify schema v2 default_headers and auth payloads survive serialization.
			if req.OverlayContent != nil {
				var parsed importOverlayPayload
				// Reject malformed overlay JSON emitted by sync.
				if err := json.Unmarshal([]byte(*req.OverlayContent), &parsed); err != nil {
					t.Errorf("unmarshal overlay for %s: %v", req.Slug, err)
				}
				seenOverlays[req.Slug] = parsed
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"plan_id": planUUID, "review_hash": "rh", "action": "create"})
		case "/integrations/import/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":            planUUID,
				"operation_id":       planUUID,
				"status":             "applied",
				"phase":              "complete",
				"commit_state":       "committed",
				"service_id":         "22222222-2222-4222-8222-222222222222",
				"service_version_id": "33333333-3333-4333-8333-333333333333",
				"slug":               "svc",
				"version":            "1.0.0",
				"revision":           1,
			})
		default:
			t.Errorf("unexpected HTTP path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := api.NewClient(server.URL, "test-key")
	report, err := runProjectSync(client, projectSyncOptions{dir: dir})
	// All 6 protocol declarations (5 protocols, including both URL and local-file A2A) must plan and apply cleanly through sync.
	if err != nil {
		t.Fatalf("runProjectSync() failed: %v", err)
	}
	// Ensure every declared defineServiceSource entry was applied once.
	if len(report.ImportsApplied) != 6 {
		t.Fatalf("ImportsApplied = %#v, want 6 entries", report.ImportsApplied)
	}
	wantFormats := map[string]string{
		"svc-openapi":   "openapi",
		"svc-mcp":       "mcp",
		"svc-a2a":       "a2a_agent_card",
		"svc-a2a-local": "a2a_agent_card",
		"svc-gdisc":     "google_discovery",
		"svc-graphql":   "graphql",
	}
	// Confirm canonical Registry source_format wire tokens across every protocol.
	if !reflect.DeepEqual(seenFormats, wantFormats) {
		t.Fatalf("seen source_format map = %#v, want %#v", seenFormats, wantFormats)
	}
	wantTargets := map[string]string{
		"svc-openapi":   "",
		"svc-mcp":       "mcp",
		"svc-a2a":       "agent",
		"svc-a2a-local": "agent",
		"svc-gdisc":     "",
		"svc-graphql":   "",
	}
	// Confirm target_type routes MCP live discovery ("mcp") and A2A Agent Cards ("agent") while leaving standard specs omitted.
	if !reflect.DeepEqual(seenTargets, wantTargets) {
		t.Fatalf("seen target_type map = %#v, want %#v", seenTargets, wantTargets)
	}
	// Verify remote MCP and A2A URLs populate source_url without source_content, while local A2A reads source_content.
	if seenRequests["svc-mcp"].SourceURL != "https://mcp.example.com/sse" || seenRequests["svc-mcp"].SourceContent != "" {
		t.Fatalf("unexpected MCP transport fields: %#v", seenRequests["svc-mcp"])
	}
	// Confirm remote A2A URL stays in source_url so Registry fetches the Agent Card.
	if seenRequests["svc-a2a"].SourceURL != "https://a2a.example.com/.well-known/agent.json" || seenRequests["svc-a2a"].SourceContent != "" {
		t.Fatalf("unexpected remote A2A transport fields: %#v", seenRequests["svc-a2a"])
	}
	// Confirm local A2A Agent Card file bytes are sent inline as source_content without source_url.
	if seenRequests["svc-a2a-local"].SourceURL != "" || strings.TrimSpace(seenRequests["svc-a2a-local"].SourceContent) != agentCardJSON {
		t.Fatalf("unexpected local A2A transport fields: %#v", seenRequests["svc-a2a-local"])
	}
	// Verify MCP, A2A (remote & local), and GraphQL overlays include non-empty auth_configs and security_requirements.
	for _, slug := range []string{"svc-mcp", "svc-a2a", "svc-a2a-local", "svc-graphql"} {
		ov, ok := seenOverlays[slug]
		// Every declaration with auth must lower into both auth_configs and default OR security_requirements.
		if !ok || len(ov.AuthConfigs) != 1 || len(ov.SecurityRequirements) != 1 {
			t.Fatalf("overlay for %q missing auth_configs or security_requirements: %#v", slug, ov)
		}
	}
	// Confirm compiled static default_headers and override_default_headers are preserved on MCP and both A2A import requests.
	if seenOverlays["svc-mcp"].DefaultHeaders["X-Mcp-Version"] != "2026-01" || !seenOverlays["svc-mcp"].OverrideDefaultHeaders {
		t.Fatalf("MCP overlay missing X-Mcp-Version header or override_default_headers: %#v", seenOverlays["svc-mcp"])
	}
	// Confirm compiled static default_headers and override_default_headers survive on remote A2A requests.
	if seenOverlays["svc-a2a"].DefaultHeaders["X-Agent-Env"] != "prod" || !seenOverlays["svc-a2a"].OverrideDefaultHeaders {
		t.Fatalf("remote A2A overlay missing X-Agent-Env header or override_default_headers: %#v", seenOverlays["svc-a2a"])
	}
	// Confirm compiled static default_headers and override_default_headers survive on local A2A requests.
	if seenOverlays["svc-a2a-local"].DefaultHeaders["X-Agent-Channel"] != "support" || !seenOverlays["svc-a2a-local"].OverrideDefaultHeaders {
		t.Fatalf("local A2A overlay missing X-Agent-Channel header or override_default_headers: %#v", seenOverlays["svc-a2a-local"])
	}
	// Confirm declarations without headers omit override_default_headers on the wire.
	if seenOverlays["svc-graphql"].OverrideDefaultHeaders || (seenRequests["svc-graphql"].OverlayContent != nil && strings.Contains(*seenRequests["svc-graphql"].OverlayContent, "override_default_headers")) {
		t.Fatalf("headerless GraphQL overlay must omit override_default_headers: overlay=%#v raw=%v", seenOverlays["svc-graphql"], seenRequests["svc-graphql"].OverlayContent)
	}

	// Verify templated ${bucket.*} headers and dynamic expressions fail sync & --check BEFORE any network request.
	for _, badTS := range []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "templated bucket header",
			content: `import { defineServiceSource, service } from "@fused/services";
defineServiceSource("bad", { from: { openapi: "../specs/openapi.json" }, headers: { "X-Tenant": "${bucket.values.id}" } });
export default service("bad", { version: "1.0.0" }, () => ({}));`,
			wantErr: "dynamic templates are only supported on useService()",
		},
		{
			name: "dynamic auth expression",
			content: `import { defineServiceSource, service } from "@fused/services";
const dyn = { bearer: true };
defineServiceSource("bad", { from: { mcp: "https://mcp.example" }, auth: dyn });
export default service("bad", { version: "1.0.0" }, () => ({}));`,
			wantErr: "dynamic or unsupported identifier",
		},
		{
			name: "invalid auth security scopes fail read-only --check too",
			content: `import { defineServiceSource, service } from "@fused/services";
defineServiceSource("bad", {
  from: { mcp: "https://mcp.example" },
  auth: { bearer: { scheme: "bearer" } },
  security: [{ bearer: ["illegal_scope"] }],
});
export default service("bad", { version: "1.0.0" }, () => ({}));`,
			wantErr: "does not accept security scopes",
		},
		{
			name: "escaping local spec path fails read-only --check too",
			content: `import { defineServiceSource, service } from "@fused/services";
defineServiceSource("bad", { from: { openapi: "../../../outside.yaml" } });
export default service("bad", { version: "1.0.0" }, () => ({}));`,
			wantErr: "escapes root",
		},
	} {
		t.Run(badTS.name, func(t *testing.T) {
			badDir := t.TempDir()
			writeSprintConfig(t, badDir, "fused/services/bad.ts", badTS.content)
			calls := 0
			failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer failServer.Close()
			failClient := api.NewClient(failServer.URL, "test-key")
			// Mutating sync must fail locally with the expected diagnostic.
			if _, err := runProjectSync(failClient, projectSyncOptions{dir: badDir}); err == nil || !strings.Contains(err.Error(), badTS.wantErr) {
				t.Fatalf("sync error = %v, want substring %q", err, badTS.wantErr)
			}
			// Read-only --check must enforce the exact same local validation failure.
			if _, err := runProjectSync(failClient, projectSyncOptions{dir: badDir, check: true}); err == nil || !strings.Contains(err.Error(), badTS.wantErr) {
				t.Fatalf("sync --check error = %v, want substring %q", err, badTS.wantErr)
			}
			// Zero network requests may occur when local defineServiceSource validation fails.
			if calls != 0 {
				t.Fatalf("expected 0 HTTP calls on invalid defineServiceSource, got %d", calls)
			}
		})
	}
}

// TestMapServiceSourceFormatAndTargetRouting verifies canonical wire source_format and target_type mapping,
// including canonical Registry aliases ("a2a_agent_card", "google_discovery") and case-insensitive URL detection.
func TestMapServiceSourceFormatAndTargetRouting(t *testing.T) {
	cases := []struct {
		fromKind   string
		wantFormat string
		wantTarget string
		wantErr    bool
	}{
		{fromKind: "openapi", wantFormat: "openapi", wantTarget: ""},
		{fromKind: "mcp", wantFormat: "mcp", wantTarget: "mcp"},
		{fromKind: "a2a", wantFormat: "a2a_agent_card", wantTarget: "agent"},
		{fromKind: "a2a_agent_card", wantFormat: "a2a_agent_card", wantTarget: "agent"},
		{fromKind: "googleDiscovery", wantFormat: "google_discovery", wantTarget: ""},
		{fromKind: "google_discovery", wantFormat: "google_discovery", wantTarget: ""},
		{fromKind: "graphql", wantFormat: "graphql", wantTarget: ""},
		{fromKind: "swagger2", wantFormat: "swagger2", wantTarget: ""},
		{fromKind: "postman", wantFormat: "postman", wantTarget: ""},
		{fromKind: "asyncapi", wantFormat: "asyncapi", wantTarget: ""},
		{fromKind: "", wantErr: true},
		{fromKind: "unknown", wantErr: true},
	}
	for _, tc := range cases {
		gotFormat, gotTarget, err := mapServiceSourceFormat(tc.fromKind)
		// Validate error cases separately from successful format/target mappings.
		if tc.wantErr {
			// Invalid or blank protocol identifiers must fail closed.
			if err == nil {
				t.Errorf("mapServiceSourceFormat(%q) expected error, got (%q, %q)", tc.fromKind, gotFormat, gotTarget)
			}
			continue
		}
		// Supported protocol kinds must map cleanly to canonical Registry tokens without error.
		if err != nil || gotFormat != tc.wantFormat || gotTarget != tc.wantTarget {
			t.Errorf("mapServiceSourceFormat(%q) = (%q, %q, %v), want (%q, %q, nil)", tc.fromKind, gotFormat, gotTarget, err, tc.wantFormat, tc.wantTarget)
		}
	}

	// Verify buildServiceSourceImportRequest accepts canonical a2a_agent_card, uppercase HTTPS URLs via isURL, and preserves overlays.
	req, err := buildServiceSourceImportRequest(t.TempDir(), configfile.ProjectServiceSourceDecl{
		Name:        "support-agent",
		FromKind:    "a2a_agent_card",
		Location:    "HTTPS://agent.example.com/.well-known/agent-card.json",
		HasHeaders:  true,
		Headers:     map[string]string{"X-Agent-Tier": "enterprise"},
		HasAuth:     true,
		RawAuthSpec: `{ bearer: true }`,
	})
	// Canonical wire token and uppercase URL must build a valid agent import request with overlay attached.
	if err != nil {
		t.Fatalf("buildServiceSourceImportRequest(a2a_agent_card) error = %v", err)
	}
	// Confirm source_format, target_type, URL preservation, and non-nil overlay JSON.
	if req.SourceFormat != "a2a_agent_card" || req.TargetType != "agent" || req.SourceURL != "HTTPS://agent.example.com/.well-known/agent-card.json" || req.OverlayContent == nil {
		t.Fatalf("unexpected a2a_agent_card request: %#v", req)
	}
	// Confirm default_headers, override_default_headers, and auth_configs are present inside the serialized overlay.
	if !strings.Contains(*req.OverlayContent, `"X-Agent-Tier":"enterprise"`) || !strings.Contains(*req.OverlayContent, `"override_default_headers":true`) || !strings.Contains(*req.OverlayContent, `"scheme":"bearer"`) {
		t.Fatalf("unexpected a2a_agent_card overlay content: %s", *req.OverlayContent)
	}
}

// TestProjectSyncSkipsApplyOnNoChangePlan verifies Registry's canonical "no_change" action succeeds without calling /integrations/import/apply.
func TestProjectSyncSkipsApplyOnNoChangePlan(t *testing.T) {
	// Exercise shouldApplySpecImportPlan across nil, empty plan_id, no-op actions, and mutating actions.
	decisionCases := []struct {
		name string
		resp *api.SpecImportPlanResponse
		want bool
	}{
		{name: "nil response", resp: nil, want: false},
		{name: "empty plan_id", resp: &api.SpecImportPlanResponse{PlanID: "   ", Action: "create_service"}, want: false},
		{name: "canonical no_change", resp: &api.SpecImportPlanResponse{PlanID: "p-1", Action: "no_change"}, want: false},
		{name: "trimmed no_change", resp: &api.SpecImportPlanResponse{PlanID: "p-1", Action: " no_change "}, want: false},
		{name: "legacy noop", resp: &api.SpecImportPlanResponse{PlanID: "p-1", Action: "noop"}, want: false},
		{name: "legacy unchanged", resp: &api.SpecImportPlanResponse{PlanID: "p-1", Action: "unchanged"}, want: false},
		{name: "create_service", resp: &api.SpecImportPlanResponse{PlanID: "p-1", Action: "create_service"}, want: true},
		{name: "update_version", resp: &api.SpecImportPlanResponse{PlanID: "p-1", Action: "update_version"}, want: true},
	}
	for _, tc := range decisionCases {
		// Verify helper classifies mutating vs no-op import plans accurately.
		if got := shouldApplySpecImportPlan(tc.resp); got != tc.want {
			t.Errorf("shouldApplySpecImportPlan(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/specs/acme.json", `{"openapi":"3.1.0","info":{"title":"Acme","version":"1.0.0"},"paths":{}}`)
	writeSprintConfig(t, dir, "fused/services/acme.ts", `import { defineServiceSource, service } from "@fused/services";
export const acmeSource = defineServiceSource("acme", {
  from: { openapi: "../specs/acme.json" },
});
export default service("acme-svc", { version: "1.0.0" }, () => ({}));
`)

	var (
		planCalls  int
		applyCalls int
	)
	const planUUID = "11111111-1111-4111-8111-111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Route only import plan/apply so an unexpected apply call is caught immediately.
		switch r.URL.Path {
		case "/integrations/import/plan":
			// Return Registry's canonical no_change outcome to verify apply is skipped.
			planCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":     planUUID,
				"review_hash": "rh-no-change",
				"action":      "no_change",
			})
		case "/integrations/import/apply":
			// Any apply request for a no_change plan indicates a regression in shouldApplySpecImportPlan.
			applyCalls++
			t.Errorf("unexpected /integrations/import/apply call for action=no_change")
			w.WriteHeader(http.StatusInternalServerError)
		default:
			// Fail loudly if sync issues unexpected control-plane requests.
			t.Errorf("unexpected HTTP path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := api.NewClient(server.URL, "test-key")
	report, err := runProjectSync(client, projectSyncOptions{dir: dir})
	// Sync must succeed cleanly when Registry returns action "no_change".
	if err != nil {
		t.Fatalf("runProjectSync() with action=no_change failed: %v", err)
	}
	// Confirm exactly one plan request occurred and zero apply requests were sent.
	if planCalls != 1 || applyCalls != 0 {
		t.Fatalf("planCalls=%d applyCalls=%d, want 1 and 0", planCalls, applyCalls)
	}
	// Ensure the source is still reported as processed in sync output.
	if len(report.ImportsApplied) != 1 || report.ImportsApplied[0] != "acme" {
		t.Fatalf("ImportsApplied = %#v, want [acme]", report.ImportsApplied)
	}
}
