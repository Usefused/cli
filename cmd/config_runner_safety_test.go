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

// TestPrintPlanResultIncludesEngineSummary verifies human plan output retains change summary and product permission guidance.
func TestPrintPlanResultIncludesEngineSummary(t *testing.T) {
	planned := []plannedConfig{{
		receipt: planReceipt{ConfigKey: "workspace", PlanID: "plan-1", SourceHash: "sha256:abc"},
		summary: map[string]interface{}{
			"actions": []interface{}{map[string]interface{}{
				"type":       "add_service",
				"service_id": "service-1",
			}},
		},
		requiredPermissions: []api.PermissionRequirement{{
			Permission: "service.manage", ResourceType: "service",
			ResourceID: "11111111-1111-1111-1111-111111111111", DisplayName: "GitHub",
		}, {
			Permission: "bucket.use", ResourceType: "bucket",
			ResourceID: "22222222-2222-2222-2222-222222222222",
		}},
	}}

	var out bytes.Buffer
	// Render human plan output into an isolated buffer for deterministic assertions.
	if err := printPlanResult(planned, false, &out); err != nil {
		t.Fatalf("printPlanResult: %v", err)
	}

	rendered := out.String()
	for _, expected := range []string{
		"Plan summary:", `"type": "add_service"`, `"service_id": "service-1"`,
		"Required permissions:", `Ability to manage service "GitHub"`,
		"Ability to use the selected bucket",
	} {
		// Every reviewed human summary line must remain intact.
		if !strings.Contains(rendered, expected) {
			t.Fatalf("expected %q in plan output:\n%s", expected, rendered)
		}
	}
	// Raw internal permission slugs and resource UUIDs must not leak into normal human plan prose.
	if strings.Contains(rendered, "service.manage") || strings.Contains(rendered, "11111111-1111-1111-1111-111111111111") {
		t.Fatalf("normal plan output leaked advanced permission diagnostics:\n%s", rendered)
	}
}

// TestPrintPlanResultJSONIncludesSummaryAndNotifications preserves exact typed permissions in machine-readable plan results.
func TestPrintPlanResultJSONIncludesSummaryAndNotifications(t *testing.T) {
	planned := []plannedConfig{{
		receipt: planReceipt{
			ConfigKey: "unified_app:billing:1.0.0", PlanID: "plan-1", SourceHash: "sha256:abc",
			EngineURL: "https://engine.example.com", CreatedAt: "2026-08-01T00:00:00Z",
		},
		summary: map[string]interface{}{"create_app": true},
		notifications: api.NotificationInbox{Items: []api.NotificationItem{{
			ID: "note-1", Type: "registry_version_changed", Severity: "breaking",
		}}},
		requiredPermissions: []api.PermissionRequirement{{
			Permission: "app.unified_app.create", ResourceType: "workspace",
			ResourceID: "33333333-3333-3333-3333-333333333333", DisplayName: "workspace",
		}},
	}}

	var out bytes.Buffer
	// Emit structured JSON plan output to check exact machine contract fields.
	if err := printPlanResult(planned, true, &out); err != nil {
		t.Fatalf("printPlanResult: %v", err)
	}
	var decoded []planResultOutput
	// JSON output must decode cleanly without human prose.
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("decode JSON output: %v\n%s", err, out.String())
	}
	// Preserve structured summary map verbatim.
	if len(decoded) != 1 || decoded[0].Summary["create_app"] != true {
		t.Fatalf("expected plan summary in JSON output, got %#v", decoded)
	}
	// Preserve notification inbox items verbatim.
	if len(decoded[0].Notifications.Items) != 1 || decoded[0].Notifications.Items[0].ID != "note-1" {
		t.Fatalf("expected notifications in JSON output, got %#v", decoded[0].Notifications)
	}
	// Preserve typed required permissions for automation callers.
	if len(decoded[0].RequiredPermissions) != 1 || decoded[0].RequiredPermissions[0].Permission != "app.unified_app.create" {
		t.Fatalf("expected required permissions in JSON output, got %#v", decoded[0].RequiredPermissions)
	}
}

// TestValidateReceiptEngineURLRequiresBoundReceipt rejects unbound receipts lacking an engine_url.
func TestValidateReceiptEngineURLRequiresBoundReceipt(t *testing.T) {
	err := validateReceiptEngineURL("", "https://engine.example.com")
	// An empty receipt target must fail closed so receipts cannot drift across workspaces.
	if err == nil || !strings.Contains(err.Error(), "no engine_url") {
		t.Fatalf("expected an unbound-receipt error, got %v", err)
	}
}

// TestValidateReceiptEngineURLRejectsDifferentTarget prevents applying a staging receipt against production.
func TestValidateReceiptEngineURLRejectsDifferentTarget(t *testing.T) {
	err := validateReceiptEngineURL("https://staging.example.com", "https://production.example.com")
	// Distinct Engine origins must be rejected before apply touches the remote API.
	if err == nil || !strings.Contains(err.Error(), "receipt targets") {
		t.Fatalf("expected a target mismatch, got %v", err)
	}
}

// TestValidateReceiptEngineURLNormalizesEquivalentTargets treats host case and trailing slashes as identical.
func TestValidateReceiptEngineURLNormalizesEquivalentTargets(t *testing.T) {
	// Equivalent normalized URLs must be accepted without false-positive replans.
	if err := validateReceiptEngineURL("HTTPS://ENGINE.EXAMPLE.COM/", "https://engine.example.com"); err != nil {
		t.Fatalf("expected equivalent Engine URLs to match: %v", err)
	}
}

// TestPrepareConfigAppliesChecksEveryReceiptBeforeExecution verifies all-or-nothing local preflight across workspace and Capability App configs.
func TestPrepareConfigAppliesChecksEveryReceiptBeforeExecution(t *testing.T) {
	dir := t.TempDir()
	oldwd, err := os.Getwd()
	// Capture the original working directory so Cleanup restores it reliably.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Switch into the temp project so relative receipt paths resolve locally.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	workspacePath := writeSprintConfig(t, dir, "fused/services/okta.ts", `
import { service } from "@fused/services";
export default service("okta", { version: "v1" });
`)
	appPath := writeSprintConfig(t, dir, "fused/apps/billing.ts", `
import { app } from "@fused/unified-app";
export default app("billing", { version: "1.0.0" }, () => ({}));
`)
	workspace, err := configfile.ParseFile(workspacePath)
	// Fail immediately if the workspace fixture fails to parse.
	if err != nil {
		t.Fatal(err)
	}
	appCfg, err := configfile.ParseFile(appPath)
	// Fail immediately if the Capability App fixture fails to parse.
	if err != nil {
		t.Fatal(err)
	}
	engineURL := "https://engine.example.com"
	writeTestPlanReceipt(t, dir, workspace, workspace.SourceHash, engineURL)
	writeTestPlanReceipt(t, dir, appCfg, "sha256:stale", engineURL)

	prepared, err := prepareConfigApplies([]*configfile.ParsedConfig{workspace, appCfg}, applyOptions{}, engineURL)
	// A stale hash on any config must abort batch preparation before mutating earlier valid configs.
	if err == nil || !strings.Contains(err.Error(), "config changed since plan") {
		t.Fatalf("expected the later stale receipt to fail preflight, got prepared=%#v err=%v", prepared, err)
	}
	// Never return a partial batch on preflight failure.
	if prepared != nil {
		t.Fatalf("preflight must not return a partially prepared apply: %#v", prepared)
	}
}

// TestMultiConfigApplyPreflightsAllReceiptsBeforeRemoteMutation verifies stale receipts block all network calls in multi-app `app apply`.
func TestMultiConfigApplyPreflightsAllReceiptsBeforeRemoteMutation(t *testing.T) {
	dir := t.TempDir()
	firstAppPath := writeSprintConfig(t, dir, "fused/apps/alpha.ts", `
import { app } from "@fused/unified-app";
export default app("alpha", { version: "1.0.0" }, () => ({}));
`)
	secondAppPath := writeSprintConfig(t, dir, "fused/apps/billing.ts", `
import { app } from "@fused/unified-app";
export default app("billing", { version: "1.0.0" }, () => ({}));
`)
	firstApp, err := configfile.ParseFile(firstAppPath)
	// Fail immediately on fixture parse error.
	if err != nil {
		t.Fatal(err)
	}
	secondApp, err := configfile.ParseFile(secondAppPath)
	// Fail immediately on fixture parse error.
	if err != nil {
		t.Fatal(err)
	}
	var requestCount int
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requestCount++
	}))
	defer server.Close()
	writeTestPlanReceipt(t, dir, firstApp, firstApp.SourceHash, server.URL)
	writeTestPlanReceipt(t, dir, secondApp, "sha256:stale", server.URL)

	out := runCommandInDirExpectError(t, dir, server.URL, []string{"app", "apply"})
	// Stale receipt error must be surfaced directly.
	if !strings.Contains(out, "config changed since plan") {
		t.Fatalf("expected stale receipt error, got %q", out)
	}
	// Zero remote requests proves preflight stopped before any mutation began.
	if requestCount != 0 {
		t.Fatalf("preflight failure must happen before remote mutation; got %d request(s)", requestCount)
	}
}

// TestApplyRejectsReceiptForDifferentEngineBeforeRemoteMutation ensures cross-Engine receipt replay is blocked locally.
func TestApplyRejectsReceiptForDifferentEngineBeforeRemoteMutation(t *testing.T) {
	dir := t.TempDir()
	appPath := writeSprintConfig(t, dir, "fused/apps/billing.ts", `
import { app } from "@fused/unified-app";
export default app("billing", { version: "1.0.0" }, () => ({}));
`)
	appCfg, err := configfile.ParseFile(appPath)
	// Fail immediately on fixture parse error.
	if err != nil {
		t.Fatal(err)
	}
	var requestCount int
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requestCount++
	}))
	defer server.Close()
	receiptPath := filepath.Join(dir, defaultReceiptPath(appCfg.ConfigKey))
	// Bind the receipt to a different Engine origin to trigger cross-workspace rejection.
	if err := writePlanReceiptFile(receiptPath, planReceipt{
		ConfigKey: appCfg.ConfigKey, PlanID: "plan-app", SourceHash: appCfg.SourceHash,
		EngineURL: "https://different-engine.example.com",
	}); err != nil {
		t.Fatal(err)
	}

	out := runCommandInDirExpectError(t, dir, server.URL, []string{"app", "apply", "-f", appPath})
	// Cross-Engine mismatch must be reported clearly.
	if !strings.Contains(out, "receipt targets") {
		t.Fatalf("expected target mismatch, got %q", out)
	}
	// Zero network calls proves rejection occurred locally before mutation.
	if requestCount != 0 {
		t.Fatalf("target mismatch must happen before remote mutation; got %d request(s)", requestCount)
	}
}

// writeTestPlanReceipt persists one receipt file under dir for preflight and replay tests.
func writeTestPlanReceipt(t *testing.T, dir string, cfg *configfile.ParsedConfig, sourceHash, engineURL string) {
	t.Helper()
	receipt := planReceipt{
		ConfigKey: cfg.ConfigKey, PlanID: "plan-" + strings.ReplaceAll(cfg.ConfigKey, ":", "-"),
		SourceHash: sourceHash, EngineURL: engineURL,
	}
	path := filepath.Join(dir, defaultReceiptPath(cfg.ConfigKey))
	// Propagate receipt setup errors immediately.
	if err := writePlanReceiptFile(path, receipt); err != nil {
		t.Fatal(err)
	}
}
