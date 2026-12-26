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
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// TestPromptUnifiedAppConfigProducesV2Project verifies describe produces a v2 app(...) module parseable by the project reader.
func TestPromptUnifiedAppConfigProducesV2Project(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join("fused", "apps"), 0o755); err != nil {
		t.Fatal(err)
	}
	request := scaffoldRequest{name: "billing", version: "1.0.0", bucket: "main", services: []scaffoldService{{name: "crm", version: "v1"}}, operations: []scaffoldOperation{{service: "crm", operation: "createCustomer"}}, events: []scaffoldEvent{{service: "crm", event: "customer.created"}}, webhookAttachment: "billing-webhooks"}
	source := `import { app } from "@fused/unified-app"; export default app("billing", { version: "1.0.0" }, () => ({ run: async () => ({}) }));`
	data, err := promptUnifiedAppSource(request, source)
	if err != nil {
		t.Fatal(err)
	}
	entryPath := filepath.Join("fused", "apps", "billing.ts")
	if err := os.WriteFile(entryPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	parsed, err := configfile.ParseFile(entryPath)
	// The v2 project reader must accept the drafted source without evaluating it.
	if err != nil || parsed.Kind != configfile.KindUnifiedApp || parsed.Project == nil || parsed.ProjectMeta.Name != "billing" {
		t.Fatalf("hosted config = %#v, %v", parsed, err)
	}
	// Legacy v1 drafts must be rejected explicitly.
	if _, err := promptUnifiedAppSource(request, `export default buildUnifiedApp({ config: {} });`); err == nil {
		t.Fatal("expected v1 buildUnifiedApp draft rejection")
	}
}

// TestDecodePromptExecutionDraftRequiresReviewableSource rejects ambiguous, v1, and incomplete model output.
func TestDecodePromptExecutionDraftRequiresReviewableSource(t *testing.T) {
	for _, raw := range []string{`{"clarification":"Which account?","source":""}`, `{"source":"const x = 1"}`, `{"source":"export default buildUnifiedApp({})"}`, `not json`} {
		// A failed draft must stop before source or workspace changes.
		if _, err := decodePromptExecutionDraft(raw); err == nil {
			t.Fatalf("accepted draft %q", raw)
		}
	}
	source, err := decodePromptExecutionDraft(`{"clarification":"","source":"export default app(\"demo\", { version: \"1.0.0\" }, () => ({}))"}`)
	if err != nil || !strings.Contains(source, "export default app(") {
		t.Fatalf("source = %q, %v", source, err)
	}
}

// TestPromptExecutionDraftSelectionsPinsRegistryIdentity validates the model receives only selected contracts.
func TestPromptExecutionDraftSelectionsPinsRegistryIdentity(t *testing.T) {
	serviceID := uuid.New().String()
	plan := promptInitPlan{primary: scaffoldRequest{operations: []scaffoldOperation{{service: "crm", operation: "create"}}}, resolved: []sdkInitResolvedService{{target: workspaceServiceAddTarget{slug: "crm", serviceID: serviceID}, version: "v1"}}}
	got, err := promptExecutionDraftSelections(plan)
	if err != nil || len(got) != 1 || got[0] != (api.PromptOperationSelection{Service: "crm", ServiceID: serviceID, Version: "v1", Operation: "create"}) {
		t.Fatalf("draft selections = %#v, %v", got, err)
	}
}

// TestPromptExecutionDraftSelectionsPinsEvents proves webhook input evidence never grants an operation binding.
func TestPromptExecutionDraftSelectionsPinsEvents(t *testing.T) {
	serviceID := uuid.New().String()
	plan := promptInitPlan{primary: scaffoldRequest{events: []scaffoldEvent{{service: "crm", event: "customer.created"}}}, resolved: []sdkInitResolvedService{{target: workspaceServiceAddTarget{slug: "crm", serviceID: serviceID}, version: "v1"}}}
	got, err := promptExecutionDraftSelections(plan)
	// The exact event enters Registry composition even when the app calls no provider operation.
	if err != nil || len(got) != 1 || got[0] != (api.PromptOperationSelection{Service: "crm", ServiceID: serviceID, Version: "v1", Event: "customer.created"}) {
		t.Fatalf("event selections = %#v, %v", got, err)
	}
}

// TestDeployPromptExecutionSendsProjectEnvelopeToEngine verifies v2 drafts plan with a project envelope and apply without rewriting source.
func TestDeployPromptExecutionSendsProjectEnvelopeToEngine(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll(filepath.Join("fused", "apps"), 0o755); err != nil {
		t.Fatal(err)
	}
	appID := uuid.New().String()
	paths := []string{}
	server := newPromptExecutionTestServer(t, appID, &paths)
	defer server.Close()
	client := api.NewClient(server.URL, "fsk_test")
	request := scaffoldRequest{name: "billing", version: "1.0.0", bucket: "main", path: filepath.Join("fused", "apps", "billing.ts"), services: []scaffoldService{{name: "crm", version: "v1"}}, operations: []scaffoldOperation{{service: "crm", operation: "create"}}}
	implementation := "create: async () => ({})"
	source := `import { app } from "@fused/unified-app"; export default app("billing", { version: "1.0.0" }, () => ({ ` + implementation + ` }));`
	plan := promptInitPlan{mode: unifiedInitModeUnified, primary: request, execution: &promptExecutionDraft{source: source}}
	command := &cobra.Command{}
	var output bytes.Buffer
	command.SetOut(&output)
	if err := deployPromptExecution(command, client, plan, false); err != nil {
		t.Fatal(err)
	}
	// Engine receives the project envelope once, then applies without a bundle upload route.
	if strings.Join(paths, ",") != "/unified-app-config/plan,/unified-app-config/apply" || !strings.Contains(output.String(), "Execution token (shown once): once") {
		t.Fatalf("routes=%#v output=%q", paths, output.String())
	}
	// Deploy output advertises the readable family name while keeping the version UUID out of the URL.
	if !strings.Contains(output.String(), server.URL+"/v1/apps/billing/executions") || strings.Contains(output.String(), "/v1/apps/"+appID+"/executions") {
		t.Fatalf("unstable execution URL: %s", output.String())
	}
	sourcePath := filepath.Join("fused", "apps", "billing.ts")
	parsed, err := configfile.ParseFile(sourcePath)
	if err != nil || parsed.Kind != configfile.KindUnifiedApp || parsed.Project == nil {
		t.Fatalf("published config=%#v err=%v", parsed, err)
	}
	// Describe publishes no sibling YAML declaration for a source-owned app.
	if _, err := os.Stat(filepath.Join("fused", "apps", "billing.yaml")); !os.IsNotExist(err) {
		t.Fatalf("unexpected YAML declaration: %v", err)
	}
}

// newPromptExecutionTestServer records the Engine control routes and checks the mutually exclusive project envelope.
func newPromptExecutionTestServer(t *testing.T, appID string, paths *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		*paths = append(*paths, request.URL.Path)
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/unified-app-config/plan":
			assertPromptExecutionPlanCart(t, request)
			_, _ = writer.Write([]byte(`{"plan_id":"plan-1","summary":{}}`))
		case "/unified-app-config/apply":
			_, _ = writer.Write([]byte(`{"status":"applied","plan_id":"plan-1","app_family_id":"family-1","app_id":"` + appID + `","execution_token":"once"}`))
		default:
			t.Errorf("unexpected route %s", request.URL.Path)
		}
	}))
}

// assertPromptExecutionPlanCart ensures v2 plans send project and omit config.
func assertPromptExecutionPlanCart(t *testing.T, request *http.Request) {
	t.Helper()
	var body map[string]json.RawMessage
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		t.Error(err)
	}
	if _, hasConfig := body["config"]; hasConfig {
		t.Errorf("v2 project plan must omit config field: %#v", body)
	}
	var env configfile.ProjectSourceEnvelope
	if err := json.Unmarshal(body["project"], &env); err != nil || env.Version != 2 || len(env.Files) == 0 {
		t.Errorf("invalid project envelope: %#v err=%v", env, err)
	}
}
