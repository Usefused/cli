package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestAppPlansSendStrictEnvelopeWithOwnerTeamInsideConfig verifies POST /unified-app-config/plan sends strictly
// {"config_key", "config"} (with owner_team inside config and no top-level owner_team or source_hash) and apply sends plan_revision.
func TestAppPlansSendStrictEnvelopeWithOwnerTeamInsideConfig(t *testing.T) {
	const ownerTeamSlug = "platform"
	requests := make([]map[string]any, 0, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		// Reject malformed request bodies before recording wire assertions.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode %s: %v", r.URL.Path, err)
		}
		requests = append(requests, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(appPlanTestResponse(t, r.URL.Path)))
	}))
	defer server.Close()

	client := NewClient(server.URL, "fsk_test")
	intent := DesiredConfigPlanIntent{
		ConfigKey: "unified_app:test:1.0.0",
		Config:    json.RawMessage(`{"apiVersion":"fused/v1","kind":"unified_app","name":"test","version":"1.0.0","owner_team":"` + ownerTeamSlug + `"}`),
	}
	planResp, err := client.PlanUnifiedAppConfig(intent)
	requireAppTestNoError(t, err)
	// Plan response must decode plan_revision cleanly.
	if planResp.PlanRevision != 2 {
		t.Fatalf("PlanRevision = %d, want 2", planResp.PlanRevision)
	}
	_, err = client.ApplyUnifiedAppConfigWithRevision("plan-1", planResp.PlanRevision, "hash")
	requireAppTestNoError(t, err)

	// Plan and apply must each emit exactly one HTTP request.
	if len(requests) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(requests))
	}
	// Plan envelope must strictly match Engine's DisallowUnknownFields capabilityAppPlanRequest (only config_key + config).
	if _, hasTopOwner := requests[0]["owner_team"]; hasTopOwner {
		t.Fatalf("plan request must not send top-level owner_team: %#v", requests[0])
	}
	if _, hasTopHash := requests[0]["source_hash"]; hasTopHash {
		t.Fatalf("plan request must not send top-level source_hash: %#v", requests[0])
	}
	cfgObj, _ := requests[0]["config"].(map[string]any)
	// Owning team must be serialized inside the config document itself.
	if cfgObj["owner_team"] != ownerTeamSlug {
		t.Fatalf("config.owner_team = %#v, want %q", cfgObj["owner_team"], ownerTeamSlug)
	}
	// Apply request must carry plan_id, plan_revision, and source_hash without any owner_team override.
	if requests[1]["plan_revision"] != float64(2) || requests[1]["plan_id"] != "plan-1" || requests[1]["source_hash"] != "hash" {
		t.Fatalf("unexpected apply request: %#v", requests[1])
	}
	if _, hasOwner := requests[1]["owner_team"]; hasOwner {
		t.Fatalf("apply request forged owner override: %#v", requests[1])
	}
}

// TestUnifiedAppConfigTransportErrorsUseAppLabels verifies error wrapping retains Engine diagnostics.
func TestUnifiedAppConfigTransportErrorsUseAppLabels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"app_version_immutable","message":"Version is immutable"}}`))
	}))
	defer server.Close()
	client := NewClient(server.URL, "fsk_test")
	_, planErr := client.PlanUnifiedAppConfig(DesiredConfigPlanIntent{ConfigKey: "unified_app:test:1.0.0", Config: json.RawMessage(`{"kind":"unified_app"}`)})
	// Plan rejections must preserve both HTTP status and Engine error message.
	if planErr == nil || !strings.Contains(planErr.Error(), "plan unified-app config failed (HTTP 409)") || !strings.Contains(planErr.Error(), "Version is immutable") {
		t.Fatalf("plan error=%v", planErr)
	}
	_, applyErr := client.ApplyUnifiedAppConfig("plan-1", "hash")
	// Apply rejections must preserve both HTTP status and Engine error message.
	if applyErr == nil || !strings.Contains(applyErr.Error(), "apply app config failed (HTTP 409)") || !strings.Contains(applyErr.Error(), "Version is immutable") {
		t.Fatalf("apply error=%v", applyErr)
	}
}

// TestApplyUnifiedAppConfigInvalidResponseUsesUnknownCommitState keeps malformed success diagnostics indeterminate.
func TestApplyUnifiedAppConfigInvalidResponseUsesUnknownCommitState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// A truncated document crosses the mutation boundary and must not claim non-commit.
		_, _ = w.Write([]byte(`{"status":`))
	}))
	defer server.Close()
	_, err := NewClient(server.URL, "fsk_test").ApplyUnifiedAppConfig("plan-1", "hash")
	// Decode failures must report an invalid app apply response.
	if err == nil || !strings.Contains(err.Error(), "invalid app apply response") {
		t.Fatalf("invalid response error=%v", err)
	}
}

// appPlanTestResponse returns deterministic mock Engine responses for unified-app plan/apply routes.
func appPlanTestResponse(t *testing.T, path string) string {
	t.Helper()
	responses := map[string]string{
		"/unified-app-config/plan":  `{"plan_id":"plan-1","plan_revision":2,"config_key":"unified_app:test:1.0.0","source_hash":"hash","summary":{}}`,
		"/unified-app-config/apply": `{"status":"applied","app_family_id":"family-1","app_id":"app-1"}`,
	}
	response, ok := responses[path]
	// Reject calls to retired routes fail-closed in test fixtures.
	if !ok {
		t.Fatalf("unexpected path %s", path)
	}
	return response
}

// requireAppTestNoError fails the test immediately on an unexpected client error.
func requireAppTestNoError(t *testing.T, err error) {
	t.Helper()
	// Abort test execution when a happy-path call fails.
	if err != nil {
		t.Fatal(err)
	}
}

// TestAppUpdatePlanCanOmitOwnerForEngineInference confirms omitted owner_team is not serialized.
func TestAppUpdatePlanCanOmitOwnerForEngineInference(t *testing.T) {
	var request map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Decode body so absence of owner_team can be verified explicitly.
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(`{"plan_id":"plan-1","plan_revision":1,"summary":{}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "fsk_test")
	_, err := client.PlanUnifiedAppConfig(DesiredConfigPlanIntent{ConfigKey: "unified_app:existing:1.0.0", Config: json.RawMessage(`{}`)})
	requireAppTestNoError(t, err)
	// Plan envelope must contain only config_key and config without top-level owner_team or source_hash.
	if _, exists := request["owner_team"]; exists {
		t.Fatalf("unexpected top-level owner_team: %#v", request)
	}
	if _, exists := request["source_hash"]; exists {
		t.Fatalf("unexpected top-level source_hash: %#v", request)
	}
}
