package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/spf13/cobra"
)

// TestWorkspacePlanWritesReceiptAndPostsToEngine verifies TypeScript service modules plan via Engine and persist a receipt.
func TestWorkspacePlanWritesReceiptAndPostsToEngine(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/okta.ts", `
import { service } from "@fused/services";

export default service("okta", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  version: "2026-07-01",
});
`)
	var sawPlan bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/workspace/config/plan" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		sawPlan = true
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["config_key"] != "workspace" || body["source_hash"] == "" {
			t.Fatalf("unexpected plan body %#v", body)
		}
		_, _ = w.Write([]byte(`{"plan_id":"plan-workspace","config_key":"workspace","source_hash":"` + body["source_hash"].(string) + `","base_generation":0,"summary":{}}`))
	}))
	defer server.Close()

	runCommandInDir(t, dir, server.URL, []string{"service", "plan", "-f", path})

	if !sawPlan {
		t.Fatal("expected service plan request")
	}
	receipt := readReceipt(t, filepath.Join(dir, ".fused/.state/workspace.plan.json"))
	if receipt.PlanID != "plan-workspace" || receipt.ConfigKey != "workspace" {
		t.Fatalf("unexpected receipt %#v", receipt)
	}
}

// TestWorkspacePlanPreservesConnectionProfileAuthName pins the TypeScript-to-Engine selector transport used for named Registry streams.
func TestWorkspacePlanPreservesConnectionProfileAuthName(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/jira.ts", `
import { service } from "@fused/services";

export default service("jira", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  versions: [
    {
      version: "2026-08-01",
      connectionProfiles: [
        {
          authType: "oauth",
          authName: "jiraOAuth",
          profileId: "00000000-0000-0000-0000-000000000002",
        },
      ],
    },
  ],
});
`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		// The captured Engine request is the public boundary this test protects.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		config := body["config"].(map[string]any)
		services := config["services"].(map[string]any)
		versions := services["jira"].(map[string]any)["versions"].([]any)
		profiles := versions[0].(map[string]any)["connection_profiles"].([]any)
		// Named Registry identity must remain adjacent to auth_type and profile_id.
		if profiles[0].(map[string]any)["auth_name"] != "jiraOAuth" {
			t.Fatalf("connection profile auth_name changed: %#v", profiles)
		}
		_, _ = w.Write([]byte(`{"plan_id":"plan-workspace","config_key":"workspace","source_hash":"` + body["source_hash"].(string) + `","summary":{}}`))
	}))
	defer server.Close()

	runCommandInDir(t, dir, server.URL, []string{"service", "plan", "-f", path})
}

// TestCapabilityAppPlanAndApplyHumanOutput verifies Capability App human apply output uses Engine's unified-app routes.
func TestCapabilityAppPlanAndApplyHumanOutput(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/apps/github-agent.ts", `
import { app } from "@fused/unified-app";
export default app("github-agent", { version: "1.0.0" }, () => ({}));
`)
	var sawPlan bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Admit only unified-app plan and apply endpoints in clean v1.
		switch r.URL.Path {
		case "/unified-app-config/plan":
			sawPlan = true
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			// Config key must follow the canonical unified_app:<name>:<version> identity without top-level source_hash.
			if body["config_key"] != "unified_app:github-agent:1.0.0" {
				t.Fatalf("unexpected config key: %#v", body)
			}
			if _, hasTopHash := body["source_hash"]; hasTopHash {
				t.Fatalf("plan envelope must not include top-level source_hash: %#v", body)
			}
			_, _ = w.Write([]byte(`{"plan_id":"plan-app","plan_revision":1,"config_key":"unified_app:github-agent:1.0.0","source_hash":"sha256:canonical","summary":{}}`))
		case "/unified-app-config/apply":
			_, _ = w.Write([]byte(`{"status":"applied","plan_id":"plan-app","config_key":"unified_app:github-agent:1.0.0","app_family_id":"family-1","app_id":"runtime-1"}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	runCommandInDir(t, dir, server.URL, []string{"app", "plan", "-f", path})
	applyOutput := runCommandInDirOutput(t, dir, server.URL, []string{"app", "apply", "-f", path})
	// Plan must execute against /unified-app-config/plan before apply.
	if !sawPlan {
		t.Fatal("Capability App plan did not execute")
	}
	for _, expected := range []string{
		"Applied Fused App github-agent",
		"App ID: family-1",
		"Version ID: runtime-1",
		"Execution URL: " + server.URL + "/v1/execute",
		"fused-cli grant create",
	} {
		// Human apply output must advertise immutable IDs, /v1/execute, and grant creation guidance.
		if !strings.Contains(applyOutput, expected) {
			t.Fatalf("apply output %q is missing %q", applyOutput, expected)
		}
	}
}

// TestWorkspaceApplyUsesReceiptWithoutReplanning verifies receipts and out-of-band profile env materials share one apply request.
func TestWorkspaceApplyUsesReceiptWithoutReplanning(t *testing.T) {
	t.Setenv("SHOPIFY_API_VERSION", "2026-07")
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/shopify.ts", `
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
            bindings: [
              {
                value: "${env.SHOPIFY_API_VERSION}",
                location: "header",
                name: "X-Shopify-API-Version",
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
	if err != nil {
		t.Fatal(err)
	}
	var sawApply bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			// service apply checks the Engine's environment label before applying.
			_, _ = w.Write([]byte(`{"status":"ok","plane":"engine","environment":"staging"}`))
			return
		}
		if r.URL.Path == "/workspace/config/plan" {
			t.Fatal("apply must not re-plan when a receipt exists")
		}
		if r.URL.Path != "/workspace/config/apply" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		sawApply = true
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["plan_id"] != "plan-workspace" || body["source_hash"] != parsed.SourceHash {
			t.Fatalf("unexpected apply body %#v", body)
		}
		// Retired provider-auth material must remain absent from the apply contract.
		if _, present := body["auth_materials"]; present {
			t.Fatalf("workspace apply retained auth_materials: %#v", body)
		}
		// Out-of-band connection profile env bindings must be handed off at apply time.
		profileMaterials, ok := body["profile_materials"].(map[string]any)
		shopifyMat, _ := profileMaterials["shopify"].(map[string]any)
		bindingVals, _ := shopifyMat["binding_values"].(map[string]any)
		if !ok || bindingVals["SHOPIFY_API_VERSION"] != "2026-07" {
			t.Fatalf("workspace apply profile materials = %#v", body)
		}
		_, _ = w.Write([]byte(`{"status":"applied","plan_id":"plan-workspace"}`))
	}))
	defer server.Close()
	writeReceipt(t, dir, planReceipt{ConfigKey: "workspace", PlanID: "plan-workspace", SourceHash: parsed.SourceHash, EngineURL: server.URL})

	runCommandInDir(t, dir, server.URL, []string{"service", "apply", "-f", path})
	if !sawApply {
		t.Fatal("expected service apply request")
	}
}

// TestScopedPlanIsolatesWorkspaceAndCapabilityApp verifies service plan and app plan target only their own endpoints.
func TestScopedPlanIsolatesWorkspaceAndCapabilityApp(t *testing.T) {
	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/services/okta.ts", `
import { service } from "@fused/services";
export default service("okta", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  version: "2026-07-01",
});
`)
	writeSprintConfig(t, dir, "fused/apps/security.ts", `
import { app } from "@fused/unified-app";
export default app("security", { version: "1.0.0" }, () => ({}));
`)
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		// Admit only workspace and unified-app plan routes.
		switch r.URL.Path {
		case "/workspace/config/plan":
			_, _ = w.Write([]byte(`{"plan_id":"plan-workspace","config_key":"workspace","source_hash":"hash","base_generation":0,"summary":{}}`))
		case "/unified-app-config/plan":
			_, _ = w.Write([]byte(`{"plan_id":"plan-app","config_key":"unified_app:security:1.0.0","source_hash":"hash","base_generation":0,"summary":{}}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	runCommandInDir(t, dir, server.URL, []string{"service", "plan"})
	runCommandInDir(t, dir, server.URL, []string{"app", "plan"})
	// Each scoped plan command must call strictly its own Engine endpoint in sequence.
	if got := strings.Join(paths, ","); got != "/workspace/config/plan,/unified-app-config/plan" {
		t.Fatalf("expected workspace then app plan, got %s", got)
	}
}

// TestCapabilityAppPlanPrintsNotificationsFromPlanResponse verifies notifications render cleanly during Capability App planning.
func TestCapabilityAppPlanPrintsNotificationsFromPlanResponse(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/apps/security.ts", `
import { app } from "@fused/unified-app";
export default app("security", { version: "1.0.0" }, () => ({}));
`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Capability App plan must post strictly to Engine's unified-app plan endpoint.
		if r.URL.Path != "/unified-app-config/plan" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{
			"plan_id":"plan-app",
			"config_key":"unified_app:security:1.0.0",
			"source_hash":"hash",
			"base_generation":0,
			"summary":{},
			"required_permissions":[{
				"permission":"service.manage",
				"resource_type":"service",
				"resource_id":"00000000-0000-0000-0000-000000000001",
				"display_name":"Okta"
			}],
			"notifications":{
				"items":[{
					"id":"registry:drift-1",
					"source":"registry",
					"type":"endpoint_drift",
					"severity":"breaking",
					"status":"pending",
					"service_id":"00000000-0000-0000-0000-000000000001",
					"message":"Endpoint drift detected for listLogEvents"
				}],
				"warnings":["registry_notifications_unavailable"]
			}
		}`))
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, dir, server.URL, []string{"app", "plan", "-f", path})
	// Notification heading must use the Capability App config key.
	if !strings.Contains(out, "Workspace notifications for unified_app:security:1.0.0") {
		t.Fatalf("expected notification heading, got %q", out)
	}
	// Notification item message must surface to the operator.
	if !strings.Contains(out, "Endpoint drift detected for listLogEvents") {
		t.Fatalf("expected drift notification, got %q", out)
	}
	// Inbox warnings must surface alongside notification items.
	if !strings.Contains(out, "registry_notifications_unavailable") {
		t.Fatalf("expected notification warning, got %q", out)
	}
}

// TestWorkspacePlanPrintsNotificationsFromPlanResponse is
// TestSDKPlanPrintsNotificationsFromPlanResponse's workspace counterpart --
// kind: workspace was previously the one plan response with no
// "notifications" key at all (see plans/plan-service-changelog.md's
// "## Phase 4"); ConfigPlanResponse now decodes it and planOneConfig's
// KindWorkspace case wires it through exactly like KindSDK/KindMCP already
// do, so printNotificationInbox needs no changes of its own to pick it up.
func TestWorkspacePlanPrintsNotificationsFromPlanResponse(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/okta.ts", `
import { service } from "@fused/services";
export default service("okta", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  version: "2026-07-01",
});
`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/workspace/config/plan" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{
			"plan_id":"plan-workspace",
			"config_key":"workspace",
			"source_hash":"hash",
			"base_generation":0,
			"summary":{},
			"required_permissions":[{
				"permission":"service.manage",
				"resource_type":"service",
				"resource_id":"00000000-0000-0000-0000-000000000001",
				"display_name":"Okta"
			}],
			"notifications":{
				"items":[{
					"id":"engine:note-1",
					"source":"engine",
					"type":"registry_version_deprecated",
					"severity":"non-breaking",
					"status":"pending",
					"service_id":"00000000-0000-0000-0000-000000000001",
					"message":"Version 2026-07-01 was deprecated"
				}],
				"warnings":[]
			}
		}`))
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "plan", "-f", path})
	if !strings.Contains(out, "Workspace notifications for workspace") {
		t.Fatalf("expected notification heading, got %q", out)
	}
	if !strings.Contains(out, "Version 2026-07-01 was deprecated") {
		t.Fatalf("expected the registry_version_deprecated notification, got %q", out)
	}
	if !strings.Contains(out, `Ability to manage service "Okta"`) || strings.Contains(out, "service.manage") {
		t.Fatalf("expected required permission preview, got %q", out)
	}
}

// TestCapabilityAppPlanResolvesFusedShortcutAndPrintsConfigPath verifies `-f <name>.ts` resolves `fused/apps/<name>.ts`.
func TestCapabilityAppPlanResolvesFusedShortcutAndPrintsConfigPath(t *testing.T) {
	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/apps/security.ts", `
import { app } from "@fused/unified-app";
export default app("security", { version: "1.0.0" }, () => ({}));
`)
	writeSprintConfig(t, dir, "fused/apps/other.ts", `
import { app } from "@fused/unified-app";
export default app("other", { version: "1.0.0" }, () => ({}));
`)
	var planCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		planCount++
		// Shortcut resolution must post strictly to unified-app plan.
		if r.URL.Path != "/unified-app-config/plan" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		var body map[string]any
		// Reject invalid request payloads immediately.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		// Shortcut selection must target only security.ts, never other.ts.
		if body["config_key"] != "unified_app:security:1.0.0" {
			t.Fatalf("expected shortcut to select security only, got %#v", body["config_key"])
		}
		// Engine /unified-app-config/plan rejects top-level source_hash under DisallowUnknownFields.
		if _, hasSourceHash := body["source_hash"]; hasSourceHash {
			t.Fatalf("unexpected top-level source_hash in unified-app plan payload: %#v", body)
		}
		_, _ = w.Write([]byte(`{"plan_id":"plan-app","plan_revision":1,"config_key":"unified_app:security:1.0.0","source_hash":"engine-canonical-hash","base_generation":0,"summary":{}}`))
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, dir, server.URL, []string{"app", "plan", "-f", "security.ts"})
	// Exactly one Capability App plan request should run.
	if planCount != 1 {
		t.Fatalf("expected one app plan request, got %d", planCount)
	}
	// Resolved conventional path must print before planning.
	if !strings.Contains(out, "Using config: fused/apps/security.ts") {
		t.Fatalf("expected resolved config path in output, got %q", out)
	}
}

// TestCapabilityAppValidateLoadsOnlyUnifiedAppConfigs verifies `app validate` counts TypeScript app modules cleanly.
func TestCapabilityAppValidateLoadsOnlyUnifiedAppConfigs(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/apps/security.ts", `
import { app } from "@fused/unified-app";
export default app("security", { version: "1.0.0" }, () => ({}));
`)
	out := runCommandInDirOutput(t, dir, "", []string{"app", "validate", "-f", path})
	// Summary must report the clean v1 unified_app config count.
	if !strings.Contains(out, "validated 1 unified_app config") {
		t.Fatalf("expected unified_app validation summary, got %q", out)
	}
}

// TestWorkspaceServicesListCallsEngine verifies that workspace services list calls engine.
func TestWorkspaceServicesListCallsEngine(t *testing.T) {
	dir := t.TempDir()
	var sawList bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !writeEngineWorkspaceServices(t, w, r, `[{"service_id":"00000000-0000-0000-0000-000000000001","service_name":"okta","version":"2026-07-01","enabled_versions":[{"version":"2026-07-01"},{"version":"2026-07-02"}]}]`) {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		sawList = true
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "list"})
	if !sawList {
		t.Fatal("expected workspace services request")
	}
	if !strings.Contains(out, "okta") || !strings.Contains(out, "2026-07-01") || !strings.Contains(out, "2026-07-01, 2026-07-02") {
		t.Fatalf("expected service output, got %q", out)
	}
}

// TestWorkspaceServicesListInteractiveCallsEngine verifies that workspace services list interactive calls engine.
func TestWorkspaceServicesListInteractiveCallsEngine(t *testing.T) {
	dir := t.TempDir()
	var sawList bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !writeEngineWorkspaceServices(t, w, r, `[{"service_id":"00000000-0000-0000-0000-000000000001","service_name":"okta","version":"2026-07-01","enabled_versions":[{"version":"2026-07-01"},{"version":"2026-07-02"}]}]`) {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		sawList = true
	}))
	defer server.Close()

	oldInput := workspaceInput
	workspaceInput = strings.NewReader("1\n")
	t.Cleanup(func() { workspaceInput = oldInput })

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "list", "--interactive"})
	if !sawList {
		t.Fatal("expected workspace services request")
	}
	if !strings.Contains(out, "1. okta") || !strings.Contains(out, "Enabled Versions for okta: 2026-07-01, 2026-07-02") {
		t.Fatalf("expected interactive service output, got %q", out)
	}
}

// TestWorkspaceServiceVersionsUsesSlugResolvedServiceID verifies that workspace service versions uses slug resolved service ID.
func TestWorkspaceServiceVersionsUsesSlugResolvedServiceID(t *testing.T) {
	dir := t.TempDir()
	state := &workspaceServiceVersionsSlugState{}
	server := httptest.NewServer(workspaceServiceVersionsSlugHandler(t, state))
	defer server.Close()

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "version", "list", "@acme-inc/github"})
	if !state.sawGraphQL || !state.sawWorkspaceList {
		t.Fatalf("expected graphql and workspace requests, saw graphql=%v workspace=%v", state.sawGraphQL, state.sawWorkspaceList)
	}
	if !strings.Contains(out, "2026-07-01") || !strings.Contains(out, "ver-1") {
		t.Fatalf("expected resolved workspace version output, got %q", out)
	}
	if strings.Contains(out, "ver-other") {
		t.Fatalf("expected service_id match to exclude other service, got %q", out)
	}
}

// TestWorkspaceServiceVersionsRejectsUnapprovedService keeps Registry
// visibility separate from Engine workspace approval.
func TestWorkspaceServiceVersionsRejectsUnapprovedService(t *testing.T) {
	dir := t.TempDir()
	// Serve the bounded membership response while preserving this fixture's command-specific checks.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/graphql":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"service":{"id":"svc-github"}}}`))
		case "/engine/graphql":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"workspaceServicePage":{"data":[{"service_id":"svc-other","service_name":"Other","enabled_versions":[]}],"total":1}}}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	errText := runCommandInDirExpectError(t, dir, server.URL, []string{"service", "version", "list", "@acme-inc/github"})
	if !strings.Contains(errText, "is not enabled in this workspace") {
		t.Fatalf("expected workspace approval rejection, got %q", errText)
	}
}

type workspaceServiceVersionsSlugState struct {
	sawGraphQL       bool
	sawWorkspaceList bool
}

// workspaceServiceVersionsSlugHandler verifies workspace behavior using the bounded Engine service page contract.
func workspaceServiceVersionsSlugHandler(t *testing.T, state *workspaceServiceVersionsSlugState) http.HandlerFunc {
	t.Helper()
	// Serve the bounded membership response while preserving this fixture's command-specific checks.
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/graphql":
			state.sawGraphQL = true
			assertProviderQualifiedServiceLookupRequest(t, r)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"service":{"id":"svc-github"}}}`))
		case "/engine/graphql":
			state.sawWorkspaceList = true
			body := decodeTestGraphQLBody(t, r)
			// Match the bounded membership read used by catalogue and sync commands.
			if !strings.Contains(body.Query, "workspaceServicePage") {
				t.Fatalf("unexpected engine graphql query: %s", body.Query)
			}
			names, _ := body.Variables["names"].([]interface{})
			if len(names) != 1 || names[0] != "github" {
				t.Fatalf("expected server-filtered workspace lookup, got %#v", body.Variables)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"workspaceServicePage":{"data":[
				{"service_id":"svc-other","service_name":"GitHub","version":"2026-01-01","enabled_versions":[{"version":"2026-01-01","service_version_id":"ver-other"}]},
				{"service_id":"svc-github","service_name":"GitHub REST API","version":"2026-07-01","enabled_versions":[{"version":"2026-07-01","service_version_id":"ver-1","status":"public","enabled_at":"2026-07-16T00:00:00Z"}]}
			],"total":2}}}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}
}

// TestWorkspaceServiceOperationsDefaultsToLatestEnabledVersion verifies that workspace service operations defaults to latest enabled version.
func TestWorkspaceServiceOperationsDefaultsToLatestEnabledVersion(t *testing.T) {
	dir := t.TempDir()
	state := &workspaceOperationsLatestState{}
	server := httptest.NewServer(workspaceOperationsLatestHandler(t, state))
	defer server.Close()

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "operation", "list", "@acme-inc/github"})
	if state.sawVersion != "2026-07-16" {
		t.Fatalf("expected latest enabled version, got %q", state.sawVersion)
	}
	if !strings.Contains(out, "reposListForOrg") || !strings.Contains(out, "issuesListForRepo") || !strings.Contains(out, "NAME") {
		t.Fatalf("expected operation output, got %q", out)
	}
}

type workspaceOperationsLatestState struct {
	sawVersion string
}

func workspaceOperationsLatestHandler(t *testing.T, state *workspaceOperationsLatestState) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/graphql":
			handleWorkspaceOperationsGraphQL(t, w, r, state)
		case "/engine/graphql":
			if !writeEngineWorkspaceServices(t, w, r, `[
				{"service_id":"svc-github","service_name":"GitHub REST API","version":"2026-01-01","enabled_versions":[
					{"version":"2026-01-01","service_version_id":"ver-old","created_at":"2026-01-01T00:00:00Z","enabled_at":"2026-01-02T00:00:00Z"},
					{"version":"2026-07-16","service_version_id":"ver-latest","created_at":"2026-07-16T00:00:00Z","enabled_at":"2026-07-17T00:00:00Z"}
				]}
			]`) {
				t.Fatalf("unexpected engine graphql query")
			}
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}
}

func handleWorkspaceOperationsGraphQL(t *testing.T, w http.ResponseWriter, r *http.Request, state *workspaceOperationsLatestState) {
	t.Helper()
	body := decodeTestGraphQLBody(t, r)
	if strings.Contains(body.Query, "GetServiceInfo") {
		assertProviderQualifiedServiceLookupVariables(t, body.Variables)
		_, _ = w.Write([]byte(`{"data":{"service":{"id":"svc-github"}}}`))
		return
	}
	state.sawVersion, _ = body.Variables["version"].(string)
	if body.Variables["serviceId"] != "svc-github" {
		t.Fatalf("unexpected operation list variables %#v", body.Variables)
	}
	_, _ = w.Write([]byte(`{"data":{"serviceOperations":[{"id":"ep1","name":"reposListForOrg","method":"GET","path":"/orgs/{org}/repos","description":"","service_id":"svc-github"},{"id":"ep2","name":"issuesListForRepo","method":"GET","path":"/repos/{owner}/{repo}/issues","description":"","service_id":"svc-github"}]}}`))
}

type testGraphQLBody struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

// workspaceServicePageFixture keeps dynamic membership fixtures consistent with Engine's bounded response.
func workspaceServicePageFixture(t *testing.T, servicesJSON string) []byte {
	t.Helper()
	var services []json.RawMessage
	// Invalid fixture data must fail where it is authored rather than masquerade as an empty workspace.
	if err := json.Unmarshal([]byte(servicesJSON), &services); err != nil {
		t.Fatalf("decode workspace services fixture: %v", err)
	}
	payload, err := json.Marshal(map[string]any{"data": map[string]any{"workspaceServicePage": map[string]any{"data": services, "total": len(services)}}})
	// Encoding errors invalidate the HTTP fixture and cannot be ignored by a command test.
	if err != nil {
		t.Fatalf("encode workspace service page fixture: %v", err)
	}
	return payload
}

// writeEngineWorkspaceServices verifies workspace behavior using the bounded Engine service page contract.
func writeEngineWorkspaceServices(t *testing.T, w http.ResponseWriter, r *http.Request, servicesJSON string) bool {
	t.Helper()
	if r.URL.Path != "/engine/graphql" {
		return false
	}
	body := decodeTestGraphQLBody(t, r)
	// Match the bounded membership read used by catalogue and sync commands.
	if !strings.Contains(body.Query, "workspaceServicePage") {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(workspaceServicePageFixture(t, servicesJSON))
	return true
}

func assertProviderQualifiedServiceLookupRequest(t *testing.T, r *http.Request) {
	t.Helper()
	body := decodeTestGraphQLBody(t, r)
	if !strings.Contains(body.Query, "GetServiceInfo") {
		t.Fatalf("expected exact service lookup, got %s", body.Query)
	}
	assertProviderQualifiedServiceLookupVariables(t, body.Variables)
}

func decodeTestGraphQLBody(t *testing.T, r *http.Request) testGraphQLBody {
	t.Helper()
	var body testGraphQLBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatalf("decode graphql body: %v", err)
	}
	return body
}

func assertProviderQualifiedServiceLookupVariables(t *testing.T, variables map[string]any) {
	t.Helper()
	if variables["id"] != "github" || variables["provider"] != "acme-inc" {
		t.Fatalf("expected provider-qualified slug split, got %#v", variables)
	}
}

// TestWorkspaceServiceOperationsUsesExplicitEnabledVersion verifies that workspace service operations uses explicit enabled version.
func TestWorkspaceServiceOperationsUsesExplicitEnabledVersion(t *testing.T) {
	dir := t.TempDir()
	var sawVersion string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/graphql":
			var body struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode graphql body: %v", err)
			}
			if strings.Contains(body.Query, "GetServiceInfo") {
				_, _ = w.Write([]byte(`{"data":{"service":{"id":"svc-github"}}}`))
				return
			}
			sawVersion, _ = body.Variables["version"].(string)
			_, _ = w.Write([]byte(`{"data":{"serviceOperations":[{"id":"ep1","name":"reposListForOrg","method":"GET","path":"/orgs/{org}/repos","description":"","service_id":"svc-github"}]}}`))
		case "/engine/graphql":
			if !writeEngineWorkspaceServices(t, w, r, `[{"service_id":"svc-github","service_name":"GitHub REST API","version":"2026-07-16","enabled_versions":[{"version":"2026-01-01","service_version_id":"ver-old"},{"version":"2026-07-16","service_version_id":"ver-latest"}]}]`) {
				t.Fatalf("unexpected engine graphql query")
			}
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	runCommandInDir(t, dir, server.URL, []string{"service", "operation", "list", "github", "--version", "2026-01-01"})
	if sawVersion != "2026-01-01" {
		t.Fatalf("expected explicit version to be used, got %q", sawVersion)
	}
}

// TestWorkspaceServiceOperationsRejectsNonWorkspaceVersion verifies that workspace service operations rejects non workspace version.
func TestWorkspaceServiceOperationsRejectsNonWorkspaceVersion(t *testing.T) {
	dir := t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/graphql":
			_, _ = w.Write([]byte(`{"data":{"service":{"id":"svc-github"}}}`))
		case "/engine/graphql":
			if !writeEngineWorkspaceServices(t, w, r, `[{"service_id":"svc-github","service_name":"GitHub REST API","version":"2026-07-16","enabled_versions":[{"version":"2026-07-16","service_version_id":"ver-latest"}]}]`) {
				t.Fatalf("unexpected engine graphql query")
			}
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	out := runCommandInDirExpectError(t, dir, server.URL, []string{"service", "operation", "list", "github", "--version", "2026-08-01"})
	if !strings.Contains(out, "not enabled in this workspace") {
		t.Fatalf("expected workspace-version rejection, got %q", out)
	}
}

// TestWorkspaceServiceUsesDiscoverableSubcommands verifies that workspace service uses discoverable subcommands.
func TestWorkspaceServiceUsesDiscoverableSubcommands(t *testing.T) {
	for _, name := range []string{"add", "connect", "remove", "deprecate", "operation", "version", "webhook"} {
		if child, _, err := serviceCmd.Find([]string{name}); err != nil || child.Name() != name {
			t.Fatalf("expected %q subcommand, child=%v err=%v", name, child, err)
		}
	}
}

// TestWorkspaceServiceSlugHelpShowsReadableActions verifies that workspace service slug help shows readable actions.
func TestWorkspaceServiceSlugHelpShowsReadableActions(t *testing.T) {
	dir := t.TempDir()
	out := runCommandInDirOutput(t, dir, "", []string{"service", "--help"})
	if !strings.Contains(out, "Available Commands:") || !strings.Contains(out, "operation") || !strings.Contains(out, "version") || !strings.Contains(out, "webhook") || !strings.Contains(out, "add") {
		t.Fatalf("expected service actions in help, got %q", out)
	}
}

// TestWorkspaceHasCallsEngine verifies workspace behavior using the bounded Engine service page contract.
func TestWorkspaceHasCallsEngine(t *testing.T) {
	dir := t.TempDir()
	// Serve the bounded membership response while preserving this fixture's command-specific checks.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/engine/graphql" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		body := decodeTestGraphQLBody(t, r)
		names, _ := body.Variables["names"].([]interface{})
		name := ""
		if len(names) > 0 {
			name, _ = names[0].(string)
		}
		if name == "okta" {
			_, _ = w.Write([]byte(`{"data":{"workspaceServicePage":{"data":[{"service_id":"00000000-0000-0000-0000-000000000001","service_name":"okta","version":"2026-07-01","enabled_versions":[{"version":"2026-07-01"},{"version":"2026-07-02"}]}],"total":1}}}`))
		} else {
			_, _ = w.Write([]byte(`{"data":{"workspaceServicePage":{"data":[],"total":0}}}`))
		}
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "has", "okta"})
	if !strings.Contains(out, "Found service okta (Enabled Versions: 2026-07-01, 2026-07-02)") {
		t.Fatalf("expected has command output for okta, got %q", out)
	}
}

// writeWorkspaceServiceLookupResponse returns a bounded live membership snapshot for force-removal tests.
func writeWorkspaceServiceLookupResponse(t *testing.T, w http.ResponseWriter, serviceID, serviceName string, versions ...string) {
	t.Helper()
	// Tests using this helper must describe at least one active version because the CLI is proving a removal target.
	if len(versions) == 0 {
		t.Fatal("workspace service lookup fixture requires a version")
	}
	enabled := make([]map[string]string, 0, len(versions))
	for _, version := range versions {
		enabled = append(enabled, map[string]string{"version": version, "service_version_id": "version-" + version})
	}
	payload := map[string]any{"data": map[string]any{"workspaceServicePage": map[string]any{"total": 1, "data": []map[string]any{{
		"service_id": serviceID, "service_name": serviceName, "version": versions[0], "enabled_versions": enabled,
	}}}}}
	// Encoding failures make the HTTP fixture unusable and should fail at their source.
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Fatalf("encode workspace service lookup: %v", err)
	}
}

// TestWorkspaceVersionRemoveForceUpdatesPlanActionBeforeApply verifies one exact removal decision precedes apply.
func TestWorkspaceVersionRemoveForceUpdatesPlanActionBeforeApply(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/okta.ts", `
import { service } from "@fused/services";

export default service("okta", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  versions: ["2026-07-01", "2026-08-01"],
});
`)
	var paths []string
	var patchedActions []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/workspace/config/plan":
			_, _ = w.Write([]byte(`{
				"plan_id":"plan-workspace",
				"config_key":"workspace",
				"source_hash":"hash",
				"base_generation":1,
				"summary":{"actions":[{
					"id":"update_policy:00000000-0000-0000-0000-000000000999",
					"type":"update_policy",
					"service_id":"00000000-0000-0000-0000-000000000999",
					"version":"2026-07-01",
					"requires_decision":true
				},{
					"id":"disable_service_version:00000000-0000-0000-0000-000000000001:2026-07-01",
					"type":"disable_service_version",
					"service_id":"00000000-0000-0000-0000-000000000001",
					"version":"2026-07-01",
					"requires_decision":true
				}]}
			}`))
		case "/config/plans/plan-workspace/actions":
			if r.Method != http.MethodPatch {
				t.Fatalf("expected PATCH action update, got %s", r.Method)
			}
			var body struct {
				Actions []map[string]any `json:"actions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode actions body: %v", err)
			}
			patchedActions = body.Actions
			_, _ = w.Write([]byte(`{"status":"updated","plan_id":"plan-workspace","revision":2}`))
		case "/workspace/config/apply":
			_, _ = w.Write([]byte(`{"status":"applied","plan_id":"plan-workspace"}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	runCommandInDir(t, dir, server.URL, []string{"service", "version", "remove", "okta", "2026-07-01", "-f", path, "--force"})

	if got := strings.Join(paths, ","); got != "/workspace/config/plan,/config/plans/plan-workspace/actions,/workspace/config/apply" {
		t.Fatalf("unexpected request order %s", got)
	}
	if len(patchedActions) != 2 || patchedActions[1]["decision"] != "force_remove" || patchedActions[0]["decision"] == "force_remove" {
		t.Fatalf("expected force_remove action patch, got %#v", patchedActions)
	}
}

// TestWorkspaceFinalVersionForceStaysWorkspaceLocal verifies final-version removal never claims Registry lifecycle effects.
func TestWorkspaceFinalVersionForceStaysWorkspaceLocal(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/gmail.ts", `
import { service } from "@fused/services";

export default service("gmail", {
  serviceId: "00000000-0000-4000-8000-000000000001",
  version: "v1",
});
`)
	var paths []string
	var plannedTargets []api.WorkspaceRemovalTarget
	var patchedActions []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/engine/graphql":
			// The final-version expansion is safe only after the CLI proves there is no live sibling.
			writeWorkspaceServiceLookupResponse(t, w, "00000000-0000-4000-8000-000000000001", "gmail", "v1")
		case "/workspace/config/plan":
			var body struct {
				RemoveTargets []api.WorkspaceRemovalTarget `json:"remove_targets"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode plan body: %v", err)
			}
			plannedTargets = body.RemoveTargets
			_, _ = w.Write([]byte(`{"plan_id":"plan-workspace","config_key":"workspace","source_hash":"hash","base_generation":0,"summary":{"actions":[{"id":"disable_service_version:00000000-0000-4000-8000-000000000001:v1","type":"disable_service_version","service_id":"00000000-0000-4000-8000-000000000001","version":"v1","explicit_removal":true,"requires_decision":true},{"id":"remove_service:00000000-0000-4000-8000-000000000001","type":"remove_service","service_id":"00000000-0000-4000-8000-000000000001","requires_decision":true}]}}`))
		case "/config/plans/plan-workspace/actions":
			// One replacement must carry every approved blocker so apply never observes a partial review.
			var body struct {
				Actions []map[string]any `json:"actions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode actions body: %v", err)
			}
			patchedActions = body.Actions
			_, _ = w.Write([]byte(`{"status":"updated","plan_id":"plan-workspace","revision":2}`))
		case "/workspace/config/apply":
			_, _ = w.Write([]byte(`{"status":"applied","plan_id":"plan-workspace"}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	oldNoInput := NoInput
	// The unattended flag must not suppress disclosure of either workspace-local consequence.
	t.Cleanup(func() { NoInput = oldNoInput })
	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "version", "remove", "gmail", "v1", "--force", "--no-input"})
	// The complete governed sequence includes one read, one plan, one full decision replacement, and one apply.
	if got := strings.Join(paths, ","); got != "POST /engine/graphql,POST /workspace/config/plan,PATCH /config/plans/plan-workspace/actions,POST /workspace/config/apply" {
		t.Fatalf("unexpected final-version removal sequence %s", got)
	}
	// The explicit request remains exact even though the reviewed plan includes its equivalent whole-service consequence.
	if len(plannedTargets) != 1 || plannedTargets[0].ServiceID != "00000000-0000-4000-8000-000000000001" || plannedTargets[0].Version != "v1" {
		t.Fatalf("unexpected planned targets %#v", plannedTargets)
	}
	// Both blockers must be decided in one PATCH so no partially-authorized plan exists remotely.
	if len(patchedActions) != 2 || patchedActions[0]["decision"] != "force_remove" || patchedActions[1]["decision"] != "force_remove" {
		t.Fatalf("expected both final-removal blockers to be approved, got %#v", patchedActions)
	}
	// The exact version and resulting service-removal effects must both precede the completion message.
	versionEffect := "Plan effect: disable version v1 of service gmail in this workspace."
	serviceEffect := "Plan effect: remove service gmail from this workspace."
	completion := "Deleted version v1 from service gmail"
	if !strings.Contains(out, versionEffect) || !strings.Contains(out, serviceEffect) || strings.Index(out, serviceEffect) > strings.Index(out, completion) || strings.Contains(out, "archive") {
		t.Fatalf("force removal output did not stay workspace-local before completion: %q", out)
	}
	// Removing the final version must delete fused/services/gmail.ts cleanly.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("owned final-version removal left %s on disk: err=%v", path, err)
	}
}

// TestPrintForceRemoveWorkspacePlanEffectsRejectsRegistryArchive prevents an older Engine from expanding local removal scope.
func TestPrintForceRemoveWorkspacePlanEffectsRejectsRegistryArchive(t *testing.T) {
	actions := []map[string]any{{"type": "remove_service", "service_id": "svc-gmail", "will_archive": true}}
	err := printForceRemoveWorkspacePlanEffects(io.Discard, actions, "svc-gmail", "gmail")
	// The CLI must stop before apply whenever a plan includes the retired Registry lifecycle consequence.
	if err == nil || !strings.Contains(err.Error(), "Registry archival") {
		t.Fatalf("expected Registry archival rejection, got %v", err)
	}
}

// TestWorkspaceFinalVersionForceRejectsLiveSibling fails before editing when local state would hide a live version.
func TestWorkspaceFinalVersionForceRejectsLiveSibling(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/gmail.ts", `
import { service } from "@fused/services";

export default service("gmail", {
  serviceId: "00000000-0000-4000-8000-000000000001",
  version: "v1",
});
`)
	before, err := os.ReadFile(path)
	// Exact rollback comparison needs the accepted bytes, not a reparsed approximation.
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		// The live snapshot deliberately contains a sibling absent from the stale local document.
		if r.URL.Path == "/engine/graphql" {
			writeWorkspaceServiceLookupResponse(t, w, "00000000-0000-4000-8000-000000000001", "gmail", "v1", "v2")
			return
		}
		t.Fatalf("stale-sibling rejection should not reach %s", r.URL.Path)
	}))
	defer server.Close()

	errText := runCommandInDirExpectError(t, dir, server.URL, []string{"service", "version", "remove", "gmail", "v1", "--force"})
	// The diagnostic should tell the operator to reconcile stale local state.
	if !strings.Contains(errText, "live versions outside requested version v1") {
		t.Fatalf("unexpected sibling error %q", errText)
	}
	// No plan or mutation request may follow a failed live-scope proof.
	if got := strings.Join(paths, ","); got != "POST /engine/graphql" {
		t.Fatalf("sibling rejection performed remote mutations: %s", got)
	}
	after, err := os.ReadFile(path)
	// A pre-edit rejection must preserve the original local document byte-for-byte.
	if err != nil {
		t.Fatal(err)
	}
	// Stale remote state cannot silently rewrite local intent.
	if !bytes.Equal(after, before) {
		t.Fatalf("sibling rejection changed local config:\n%s", after)
	}
}

// TestWorkspaceForceRemovalRejectsUnrelatedPlanWithoutPatch prevents partial approval of a broadened plan.
func TestWorkspaceForceRemovalRejectsUnrelatedPlanWithoutPatch(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/okta.ts", `
import { service } from "@fused/services";

export default service("okta", {
  serviceId: "00000000-0000-4000-8000-000000000001",
  versions: ["v1", "v2"],
});
`)
	before, err := os.ReadFile(path)
	// Exact rollback comparison needs the accepted bytes, not a reparsed approximation.
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		// A malformed or stale plan broadens the exact request with a sibling removal.
		if r.URL.Path == "/workspace/config/plan" {
			_, _ = w.Write([]byte(`{"plan_id":"plan-workspace","source_hash":"hash","summary":{"actions":[{"id":"disable_service_version:00000000-0000-4000-8000-000000000001:v1","type":"disable_service_version","service_id":"00000000-0000-4000-8000-000000000001","version":"v1","requires_decision":true},{"id":"disable_service_version:00000000-0000-4000-8000-000000000001:v2","type":"disable_service_version","service_id":"00000000-0000-4000-8000-000000000001","version":"v2","requires_decision":true}]}}`))
			return
		}
		t.Fatalf("broadened plan must be rejected before %s", r.URL.Path)
	}))
	defer server.Close()

	errText := runCommandInDirExpectError(t, dir, server.URL, []string{"service", "version", "remove", "okta", "v1", "-f", path, "--force"})
	// Broadened receipt scope must produce an actionable review error.
	if !strings.Contains(errText, "unrelated removal") {
		t.Fatalf("unexpected broadened-plan error %q", errText)
	}
	// Full validation must finish before the CLI sends any decision replacement or apply.
	if got := strings.Join(paths, ","); got != "POST /workspace/config/plan" {
		t.Fatalf("broadened plan received a partial decision or apply: %s", got)
	}
	after, err := os.ReadFile(path)
	// Authoritative pre-apply rejection permits restoring the accepted bytes.
	if err != nil {
		t.Fatal(err)
	}
	// Rejected expanded scope must not survive as speculative local state.
	if !bytes.Equal(after, before) {
		t.Fatalf("broadened-plan rejection left speculative config:\n%s", after)
	}
}

// TestWorkspaceForceRemovalRestoresConfigWhenPlanOmitsTarget verifies old Engines fail closed without speculative local drift.
func TestWorkspaceForceRemovalRestoresConfigWhenPlanOmitsTarget(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/gmail.ts", `
import { service } from "@fused/services";

export default service("gmail", {
  serviceId: "00000000-0000-4000-8000-000000000001",
  version: "v1",
});
`)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Final-version scope verification precedes creation of the immutable plan.
		if r.URL.Path == "/engine/graphql" {
			writeWorkspaceServiceLookupResponse(t, w, "00000000-0000-4000-8000-000000000001", "gmail", "v1")
			return
		}
		// An older Engine ignores remove_targets and therefore returns no exact action.
		_, _ = w.Write([]byte(`{"plan_id":"plan-workspace","config_key":"workspace","source_hash":"hash","summary":{"actions":[]}}`))
	}))
	defer server.Close()

	errText := runCommandInDirExpectError(t, dir, server.URL, []string{"service", "version", "remove", "gmail", "v1", "--force"})
	if !strings.Contains(errText, "upgrade Fused") {
		t.Fatalf("unexpected old-Engine error %q", errText)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("old-Engine rejection left speculative config:\n%s", after)
	}
}

// TestWorkspaceForceRemovalRejectsMissingPlanHash verifies removal never infers receipt identity from local state.
func TestWorkspaceForceRemovalRejectsMissingPlanHash(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/gmail.ts", `
import { service } from "@fused/services";

export default service("gmail", {
  serviceId: "00000000-0000-4000-8000-000000000001",
  version: "v1",
});
`)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Final-version scope verification precedes creation of the immutable plan.
		if r.URL.Path == "/engine/graphql" {
			writeWorkspaceServiceLookupResponse(t, w, "00000000-0000-4000-8000-000000000001", "gmail", "v1")
			return
		}
		_, _ = w.Write([]byte(`{"plan_id":"plan-workspace","config_key":"workspace","summary":{"actions":[{"id":"disable_service_version:00000000-0000-4000-8000-000000000001:v1","type":"disable_service_version","service_id":"00000000-0000-4000-8000-000000000001","version":"v1","explicit_removal":true}]}}`))
	}))
	defer server.Close()

	errText := runCommandInDirExpectError(t, dir, server.URL, []string{"service", "version", "remove", "gmail", "v1", "--force"})
	if !strings.Contains(errText, "without source_hash") {
		t.Fatalf("unexpected missing-hash error %q", errText)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("missing-hash rejection left speculative config:\n%s", after)
	}
}

// TestWorkspaceForceRemovalRestoresConfigOnAuthoritativeApplyRejection verifies negative commit proof permits rollback.
func TestWorkspaceForceRemovalRestoresConfigOnAuthoritativeApplyRejection(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/gmail.ts", `
import { service } from "@fused/services";

export default service("gmail", {
  serviceId: "00000000-0000-4000-8000-000000000001",
  version: "v1",
});
`)
	before, _ := os.ReadFile(path)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Final-version scope verification precedes creation of the immutable plan.
		if r.URL.Path == "/engine/graphql" {
			writeWorkspaceServiceLookupResponse(t, w, "00000000-0000-4000-8000-000000000001", "gmail", "v1")
			return
		}
		if r.URL.Path == "/workspace/config/plan" {
			_, _ = w.Write([]byte(`{"plan_id":"plan-workspace","source_hash":"hash","summary":{"actions":[{"id":"disable_service_version:00000000-0000-4000-8000-000000000001:v1","type":"disable_service_version","service_id":"00000000-0000-4000-8000-000000000001","version":"v1","explicit_removal":true}]}}`))
			return
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"plan_stale","message":"plan stale","phase":"apply_admission","commit_state":"not_committed"}}`))
	}))
	defer server.Close()

	runCommandInDirExpectError(t, dir, server.URL, []string{"service", "version", "remove", "gmail", "v1", "--force"})
	after, _ := os.ReadFile(path)
	if !bytes.Equal(after, before) {
		t.Fatalf("authoritative apply rejection left speculative config:\n%s", after)
	}
}

// TestWorkspaceAddServiceWritesSlugOnlyTS verifies `service add -f` writes a concise slug-only TypeScript module without serviceId.
func TestWorkspaceAddServiceWritesSlugOnlyTS(t *testing.T) {
	resetWorkspaceServiceAddState(t)
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "fused", "services")
	server, registryCalls := newWorkspaceServiceDiscoveryServer(t,
		`[{"service_id":"00000000-0000-4000-8000-000000000001","service_name":"Okta","service_slug":"okta","version":"2026-07-01","enabled_versions":[]}]`,
		`[]`,
	)
	defer server.Close()
	runCommandInDir(t, dir, server.URL, []string{"service", "add", "okta", "-f", servicesDir, "--version", "2026-07-01"})
	if *registryCalls != 0 {
		t.Fatalf("workspace hit should not search Registry, got %d calls", *registryCalls)
	}

	servicePath := filepath.Join(servicesDir, "okta.ts")
	after, err := os.ReadFile(servicePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(after, []byte(`service("okta"`)) || !bytes.Contains(after, []byte("2026-07-01")) {
		t.Fatalf("expected okta service in TypeScript:\n%s", string(after))
	}
	if bytes.Contains(after, []byte("serviceId:")) {
		t.Fatalf("expected slug-only TypeScript without serviceId:\n%s", string(after))
	}
}

// TestPlanWorkspaceCreateVersionCleansNilSummaryAndReportsPendingActivation verifies that a create_version
// plan strips Engine's nil-only placeholder keys without mutating Engine's map and advertises pending activation.
func TestPlanWorkspaceCreateVersionCleansNilSummaryAndReportsPendingActivation(t *testing.T) {
	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/specs/stripe.yaml", "openapi: 3.1.0\ninfo: { title: Stripe, version: 2026-09-30.endive }\npaths: {}\n")
	writeSprintConfig(t, dir, "fused/services/stripe.ts", `
import { service } from "@fused/services";
export default service("stripe", {
  from: { openapi: "../specs/stripe.yaml" },
});
`)

	sawWorkspacePlan := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Serve Registry spec import plan alongside Engine's nil-placeholder workspace plan summary.
		switch r.URL.Path {
		case "/integrations/import/plan":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":        "11111111-1111-4111-8111-111111111111",
				"review_hash":    "rh-stripe",
				"action":         "create_version",
				"is_new_service": false,
				"slug":           "stripe",
				"target_version": "2026-09-30.endive",
			})
		case "/workspace/config/plan":
			sawWorkspacePlan = true
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":     "plan-ws-stripe",
				"config_key":  "workspace",
				"source_hash": body["source_hash"],
				"summary": map[string]any{
					"actions":            nil,
					"unmanaged_services": nil,
				},
			})
		default:
			t.Errorf("unexpected HTTP path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "plan", "stripe"})
	// Unpinned existing services still execute /workspace/config/plan to surface workspace-wide checks.
	if !sawWorkspacePlan {
		t.Fatal("expected /workspace/config/plan to run for unpinned create_version service")
	}
	// Confusing nil-only placeholder keys must never appear when service_imports is attached.
	if strings.Contains(out, `"actions": null`) || strings.Contains(out, `"unmanaged_services": null`) {
		t.Fatalf("plan output retained misleading null placeholders:\n%s", out)
	}
	// Plan output must advertise the spec import, post-import replan, and pending activation target clearly.
	for _, want := range []string{
		`"service_imports"`,
		`"action": "create_version"`,
		`"workspace_replan_after_import": true`,
		`"pending_workspace_activation"`,
		`"stripe@2026-09-30.endive"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("plan output missing %s:\n%s", want, out)
		}
	}
	receipt := readReceipt(t, filepath.Join(dir, ".fused/.state/workspace.plan.json"))
	// Unpinned create_version plans keep DeferredWorkspacePlan false while recording the spec import receipt.
	if receipt.DeferredWorkspacePlan || len(receipt.ServiceImports) != 1 {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}

	// Verify workspacePlanSummaryWithImports copies Engine's map cleanly and retains non-nil action lists.
	orig := map[string]interface{}{
		"actions":            []interface{}{map[string]interface{}{"type": "update_policy"}},
		"unmanaged_services": nil,
	}
	cleaned := workspacePlanSummaryWithImports(orig, receipt.ServiceImports)
	// Non-nil actions must be preserved while nil unmanaged_services is dropped without mutating orig.
	if _, hasActions := cleaned["actions"]; !hasActions {
		t.Fatalf("expected non-nil actions to be preserved: %#v", cleaned)
	}
	if _, hasUnmanaged := cleaned["unmanaged_services"]; hasUnmanaged {
		t.Fatalf("expected nil unmanaged_services to be omitted: %#v", cleaned)
	}
	if _, mutated := orig["service_imports"]; mutated {
		t.Fatalf("workspacePlanSummaryWithImports mutated caller's original summary map: %#v", orig)
	}
}

// TestPlanWorkspaceCreateVersionWithPinnedVersionDefersUntilApply verifies that explicitly pinning a
// not-yet-created version defers /workspace/config/plan until apply commits the spec import.
func TestPlanWorkspaceCreateVersionWithPinnedVersionDefersUntilApply(t *testing.T) {
	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/specs/stripe.yaml", "openapi: 3.1.0\ninfo: { title: Stripe, version: 2026-09-30.endive }\npaths: {}\n")
	writeSprintConfig(t, dir, "fused/services/stripe.ts", `
import { service } from "@fused/services";
export default service("stripe", {
  version: "2026-09-30.endive",
  from: { openapi: "../specs/stripe.yaml" },
});
`)

	allowWorkspacePlan := false
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Allow best-effort production environment health checks during service apply without distorting mutation order assertions.
		if r.URL.Path == "/health" {
			_, _ = w.Write([]byte(`{"status":"ok","plane":"engine","environment":"staging"}`))
			return
		}
		requests = append(requests, r.URL.Path)
		// Route Registry import and Engine workspace endpoints while forbidding premature workspace plan during plan.
		switch r.URL.Path {
		case "/integrations/import/plan":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":        "22222222-2222-4222-8222-222222222222",
				"review_hash":    "rh-pinned",
				"action":         "create_version",
				"is_new_service": false,
				"slug":           "stripe",
				"target_version": "2026-09-30.endive",
			})
		case "/integrations/import/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":            "22222222-2222-4222-8222-222222222222",
				"operation_id":       "22222222-2222-4222-8222-222222222222",
				"status":             "applied",
				"phase":              "complete",
				"commit_state":       "committed",
				"service_id":         "33333333-3333-4333-8333-333333333333",
				"service_version_id": "44444444-4444-4444-8444-444444444444",
				"slug":               "stripe",
				"version":            "2026-09-30.endive",
				"revision":           1,
			})
		case "/workspace/config/plan":
			// Premature workspace planning before apply would fail version-not-found on the pinned version.
			if !allowWorkspacePlan {
				t.Errorf("unexpected premature /workspace/config/plan before apply")
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":     "plan-ws-after-import",
				"config_key":  "workspace",
				"source_hash": body["source_hash"],
				"summary":     map[string]any{},
			})
		case "/workspace/config/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "applied", "plan_id": "plan-ws-after-import"})
		default:
			t.Errorf("unexpected HTTP path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	planOut := runCommandInDirOutput(t, dir, server.URL, []string{"service", "plan", "stripe"})
	// Plan must stay read-only and defer workspace planning when the pinned version has not been imported yet.
	if got := strings.Join(requests, ","); got != "/integrations/import/plan" {
		t.Fatalf("expected only /integrations/import/plan during plan, got %s", got)
	}
	if !strings.Contains(planOut, `"deferred_workspace_services"`) || !strings.Contains(planOut, `"create_version"`) {
		t.Fatalf("expected deferred summary for pinned create_version, got:\n%s", planOut)
	}
	receipt := readReceipt(t, filepath.Join(dir, ".fused/.state/workspace.plan.json"))
	// Saved receipt must mark DeferredWorkspacePlan true so apply runs post-import workspace planning.
	if !receipt.DeferredWorkspacePlan || !strings.HasPrefix(receipt.PlanID, "deferred:") {
		t.Fatalf("expected deferred receipt, got %+v", receipt)
	}

	// Now allow workspace planning during apply and verify end-to-end phase order and progress output.
	allowWorkspacePlan = true
	requests = nil
	applyOut := runCommandInDirOutput(t, dir, server.URL, []string{"service", "apply", "stripe"})
	wantRequests := "/integrations/import/apply,/workspace/config/plan,/workspace/config/apply"
	// Apply must commit the new version first, then re-plan and apply workspace activation.
	if got := strings.Join(requests, ","); got != wantRequests {
		t.Fatalf("apply request order = %s, want %s", got, wantRequests)
	}
	assertOrderedSubstrings(t, applyOut, []string{
		"Importing service spec stripe (2026-09-30.endive)...",
		"Imported service stripe@2026-09-30.endive.",
		"Planning workspace changes after service import...",
		"Applying workspace configuration...",
		"Successfully applied workspace config",
	})
}

// TestApplyWorkspaceConfigPrintsSpecImportProgressLines verifies every step-by-step progress line,
// empty-version formatting, attachment announcements, and identifier sanitization in applyWorkspaceConfig.
func TestApplyWorkspaceConfigPrintsSpecImportProgressLines(t *testing.T) {
	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/specs/billing.yaml", "openapi: 3.1.0\ninfo: { title: Billing, version: 1.0.0 }\npaths: {}\n")
	writeSprintConfig(t, dir, "fused/specs/billing-agent.json", `{"name":"Billing Agent","skills":[]}`)
	svcPath := writeSprintConfig(t, dir, "fused/services/billing.ts", `
import { service } from "@fused/services";
export default service("acme-billing", {
  from: { openapi: "../specs/billing.yaml", a2a: "../specs/billing-agent.json" },
});
`)

	parsed, err := configfile.ParseFile(svcPath)
	// Fail immediately if the multi-surface service fixture fails to parse.
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	prepared, hashes, err := prepareWorkspaceServiceSourceImports(parsed.ServiceSources)
	// Fail immediately if local spec preparation fails.
	if err != nil {
		t.Fatalf("prepareWorkspaceServiceSourceImports: %v", err)
	}

	primaryPlanID := "11111111-1111-4111-8111-111111111111"
	attachPlanID := "22222222-2222-4222-8222-222222222222"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Serve primary import apply, A2A attachment plan/apply, post-import workspace plan, and workspace apply.
		switch r.URL.Path {
		case "/integrations/import/apply":
			var req api.SpecImportApplyRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":            req.PlanID,
				"operation_id":       req.PlanID,
				"status":             "applied",
				"phase":              "complete",
				"commit_state":       "committed",
				"service_id":         "33333333-3333-4333-8333-333333333333",
				"service_version_id": "44444444-4444-4444-8444-444444444444",
				"slug":               "acme-billing",
				"version":            "1.0.0",
				"revision":           1,
			})
		case "/integrations/import/plan":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id": attachPlanID, "review_hash": "attach-rh", "action": "update_version", "target_version": "1.0.0",
			})
		case "/workspace/config/plan":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id": "plan-ws-2", "config_key": "workspace", "source_hash": parsed.SourceHash, "summary": map[string]any{},
			})
		case "/workspace/config/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "applied", "plan_id": "plan-ws-2",
			})
		default:
			t.Errorf("unexpected HTTP path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	receipt := planReceipt{
		ConfigKey:             "workspace",
		PlanID:                "deferred:" + primaryPlanID,
		SourceHash:            parsed.SourceHash,
		EngineURL:             server.URL,
		DeferredWorkspacePlan: true,
		ServiceImports: []plannedServiceImport{{
			Name:           "acme-billing",
			Slug:           "acme-billing",
			SourceFile:     prepared[0].sourceFile,
			PlanID:         primaryPlanID,
			ReviewHash:     "primary-rh",
			SpecSourceHash: hashes[0],
			Action:         "create_service",
			IsNewService:   true,
			TargetVersion:  "1.0.0",
			ShouldApply:    true,
			HasAttachments: true,
		}},
	}
	var out bytes.Buffer
	err = applyWorkspaceConfig(api.NewClient(server.URL, "test-key"), parsed, receipt, &workspaceApplyPayload{
		serviceImports: prepared,
	}, &out)
	// Multi-surface workspace apply must succeed cleanly and emit every progress step in order.
	if err != nil {
		t.Fatalf("applyWorkspaceConfig failed: %v", err)
	}
	assertOrderedSubstrings(t, out.String(), []string{
		"Importing service spec acme-billing (1.0.0)...",
		"Imported service acme-billing@1.0.0.",
		"Attaching surfaces to acme-billing...",
		"Planning workspace changes after service import...",
		"Applying workspace configuration...",
		"Successfully applied workspace config",
	})

	// Also verify imports without a pre-planned TargetVersion omit empty parentheses before ApplySpecImport
	// and print Registry's committed version afterward.
	unplannedVerPlanID := "55555555-5555-4555-8555-555555555555"
	versionlessServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Return a valid Registry commit proof whose version is resolved at apply time.
		switch r.URL.Path {
		case "/integrations/import/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":            unplannedVerPlanID,
				"operation_id":       unplannedVerPlanID,
				"status":             "applied",
				"phase":              "complete",
				"commit_state":       "committed",
				"service_id":         "33333333-3333-4333-8333-333333333333",
				"service_version_id": "66666666-6666-4666-8666-666666666666",
				"slug":               "acme-billing",
				"version":            "2.0.0",
				"revision":           2,
			})
		case "/workspace/config/plan":
			_ = json.NewEncoder(w).Encode(map[string]any{"plan_id": "plan-ws-3", "source_hash": parsed.SourceHash, "summary": map[string]any{}})
		case "/workspace/config/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "applied", "plan_id": "plan-ws-3"})
		}
	}))
	defer versionlessServer.Close()

	versionlessReceipt := receipt
	versionlessReceipt.ServiceImports = []plannedServiceImport{{
		Name:           "acme-billing",
		Slug:           "acme-billing",
		SourceFile:     prepared[0].sourceFile,
		PlanID:         unplannedVerPlanID,
		ReviewHash:     "primary-rh-2",
		SpecSourceHash: hashes[0],
		Action:         "update_version",
		ShouldApply:    true,
		HasAttachments: false,
	}}
	out.Reset()
	err = applyWorkspaceConfig(api.NewClient(versionlessServer.URL, "test-key"), parsed, versionlessReceipt, &workspaceApplyPayload{
		serviceImports: prepared,
	}, &out)
	// Missing pre-planned targetVersion must omit empty parentheses while still printing Registry's committed version.
	if err != nil {
		t.Fatalf("versionless applyWorkspaceConfig failed: %v", err)
	}
	assertOrderedSubstrings(t, out.String(), []string{
		"Importing service spec acme-billing...",
		"Imported service acme-billing@2.0.0.",
		"Planning workspace changes after service import...",
		"Applying workspace configuration...",
		"Successfully applied workspace config",
	})
}

// assertOrderedSubstrings verifies every expected phrase appears in output in strictly ascending index order.
func assertOrderedSubstrings(t *testing.T, output string, expected []string) {
	t.Helper()
	pos := 0
	for _, want := range expected {
		idx := strings.Index(output[pos:], want)
		// Missing or out-of-order phase lines indicate broken progress sequencing.
		if idx < 0 {
			t.Fatalf("expected %q after offset %d in output:\n%s", want, pos, output)
		}
		pos += idx + len(want)
	}
}

func runCommandInDir(t *testing.T, dir, engineURL string, args []string) {
	t.Helper()
	_ = runCommandInDirOutput(t, dir, engineURL, args)
}

func runCommandInDirOutput(t *testing.T, dir, engineURL string, args []string) string {
	t.Helper()
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	oldEngineURL, oldAPIKey, oldConfigFile := EngineURL, APIKey, ConfigFile
	t.Cleanup(func() {
		EngineURL, APIKey, ConfigFile = oldEngineURL, oldAPIKey, oldConfigFile
	})
	EngineURL = engineURL
	APIKey = "fsk_test"
	ConfigFile = ""

	out := &bytes.Buffer{}
	oldStdout := os.Stdout
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = stdoutWriter
	t.Cleanup(func() { os.Stdout = oldStdout })

	resetHelpFlags(RootCmd)
	RootCmd.SetOut(out)
	RootCmd.SetErr(&bytes.Buffer{})
	RootCmd.SetArgs(args)
	if err := RootCmd.Execute(); err != nil {
		_ = stdoutWriter.Close()
		t.Fatalf("execute %v: %v", args, err)
	}
	_ = stdoutWriter.Close()
	stdoutBytes, err := io.ReadAll(stdoutReader)
	if err != nil {
		t.Fatal(err)
	}
	return out.String() + string(stdoutBytes)
}

func runCommandInDirExpectError(t *testing.T, dir, engineURL string, args []string) string {
	t.Helper()
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	oldEngineURL, oldAPIKey, oldConfigFile := EngineURL, APIKey, ConfigFile
	t.Cleanup(func() {
		EngineURL, APIKey, ConfigFile = oldEngineURL, oldAPIKey, oldConfigFile
	})
	EngineURL = engineURL
	APIKey = "fsk_test"
	ConfigFile = ""

	out := &bytes.Buffer{}
	errOut := &bytes.Buffer{}
	resetHelpFlags(RootCmd)
	RootCmd.SetOut(out)
	RootCmd.SetErr(errOut)
	RootCmd.SetArgs(args)
	err = RootCmd.Execute()
	if err == nil {
		t.Fatalf("expected command %v to fail", args)
	}
	return out.String() + errOut.String() + err.Error()
}

// resetHelpFlags clears reusable boolean flags across the entire command tree
// before each test invocation. Cobra's *cobra.Command values are
// package-level singletons shared by every test in this binary, and pflag
// does not reset a bool flag's value between Parse() calls -- it only sets
// flags that are actually present in the new args. So a test that invokes
// `<cmd> --help` leaves that command's help flag permanently "true" for
// every later test that reaches the same command without passing --help
// again, causing cobra to silently print help instead of running RunE. This
// makes every command execution start from the correct defaults regardless of
// what an earlier test in the same process did.
func resetHelpFlags(cmd *cobra.Command) {
	for _, name := range []string{"help", jsonOutputFlag, "registry"} {
		if flag := cmd.Flags().Lookup(name); flag != nil {
			_ = flag.Value.Set("false")
			flag.Changed = false
		}
	}
	// Reset shared string flags between repeated in-process CLI executions.
	for _, name := range []string{"search", "type"} {
		if flag := cmd.Flags().Lookup(name); flag != nil {
			_ = flag.Value.Set(flag.DefValue)
			flag.Changed = false
		}
	}
	for _, child := range cmd.Commands() {
		resetHelpFlags(child)
	}
}

func writeSprintConfig(t *testing.T, dir, rel, body string) string {
	t.Helper()
	path := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.TrimSpace(body)+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readReceipt(t *testing.T, path string) planReceipt {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var receipt planReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}

func writeReceipt(t *testing.T, dir string, receipt planReceipt) {
	t.Helper()
	path := filepath.Join(dir, ".fused/.state/workspace.plan.json")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(receipt)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
}
