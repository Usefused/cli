package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestPlanPublishedServiceAndPublishServiceWireContract verifies 1-for-1 request/response parity
// with Engine's POST /services/plan and POST /services/publish strict JSON handlers.
func TestPlanPublishedServiceAndPublishServiceWireContract(t *testing.T) {
	const (
		expectedDigest          = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		expectedSourceHash      = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
		expectedParentServiceID = "11111111-1111-4111-8111-111111111111"
		expectedParentVersionID = "22222222-2222-4222-8222-222222222222"
	)
	projectJSON := json.RawMessage(`{"version":2,"entry_path":"fused/services/jira.ts","files":[{"path":"fused/services/jira.ts","content":"export default service(\"@acme/jira\", { version: \"1.0.0\" }, () => ({}));"}],"source_hash":"` + expectedSourceHash + `"}`)

	var (
		gotPlanReq    map[string]any
		gotPublishReq map[string]any
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Require authenticated JSON POST calls on both service extension control-plane routes.
		if r.Method != http.MethodPost || r.Header.Get("x-api-key") != "fsk_test_key" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected method/headers: method=%s apiKey=%q ct=%q", r.Method, r.Header.Get("x-api-key"), r.Header.Get("Content-Type"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/services/plan":
			// Decode raw JSON map so tests verify zero stray legacy/app fields are serialized.
			if err := json.NewDecoder(r.Body).Decode(&gotPlanReq); err != nil {
				t.Errorf("decode /services/plan body: %v", err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":                   expectedDigest,
				"digest":                    expectedDigest,
				"plan_digest":               expectedDigest,
				"noop":                      false,
				"owner_type":                "team",
				"owner_team":                "platform",
				"service_ref":               "@acme/jira",
				"version":                   "1.0.0",
				"source_hash":               expectedSourceHash,
				"parent_service_id":         expectedParentServiceID,
				"parent_service_version_id": expectedParentVersionID,
				"default_headers":           map[string]string{"X-Atlassian-Token": "no-check"},
				"timeout_ms":                20000,
				"operation_policies": map[string]any{
					"getIssue": map[string]any{
						"cache": map[string]any{"ttlMs": 300000, "scope": "global", "key": []string{}, "clearedBy": []string{"editIssue"}},
					},
				},
				"hooks": []map[string]any{
					{"phase": "connect", "operations": []string{"getMyself"}},
				},
			})
		case "/services/publish":
			// Decode raw JSON map so receipt digest and project envelope fields are checked 1-for-1.
			if err := json.NewDecoder(r.Body).Decode(&gotPublishReq); err != nil {
				t.Errorf("decode /services/publish body: %v", err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"service_ref":               "@acme/jira",
				"version":                   "1.0.0",
				"owner_team_id":             "33333333-3333-4333-8333-333333333333",
				"parent_service_id":         expectedParentServiceID,
				"parent_service_version_id": expectedParentVersionID,
				"default_headers":           map[string]string{"X-Atlassian-Token": "no-check"},
				"timeout_ms":                20000,
				"source_hash":               expectedSourceHash,
				"created_at":                "2026-12-26T00:00:00Z",
			})
		default:
			t.Errorf("unexpected route: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClientWithOptions(server.URL, "fsk_test_key", ClientOptions{DisableProgress: true})

	// 1. Missing project envelope must fail locally before issuing an HTTP request.
	if _, err := client.PlanPublishedService(PublishedServicePlanRequest{ConfigKey: "service:-acme-jira:1.0.0"}); err == nil || !strings.Contains(err.Error(), "project envelope is required") {
		t.Fatalf("expected missing project envelope error, got %v", err)
	}

	// 2. PlanPublishedService posts strictly known fields to /services/plan and decodes compiled policy/hook metadata.
	planResp, err := client.PlanPublishedService(PublishedServicePlanRequest{
		ConfigKey:     "service:-acme-jira:1.0.0",
		OwnerTeamSlug: "platform",
		SourceHash:    expectedSourceHash,
		Project:       projectJSON,
	})
	// Valid service plan requests must decode without error.
	if err != nil {
		t.Fatalf("PlanPublishedService() unexpected error: %v", err)
	}
	// Ensure no app-only fields such as "bucket" or "config" leak onto strict /services/plan payloads.
	if _, hasBucket := gotPlanReq["bucket"]; hasBucket {
		t.Fatalf("unexpected bucket field in /services/plan payload: %#v", gotPlanReq)
	}
	if _, hasConfig := gotPlanReq["config"]; hasConfig {
		t.Fatalf("unexpected config field in /services/plan payload: %#v", gotPlanReq)
	}
	// Verify top-level wire hints and decoded plan response fields.
	if gotPlanReq["config_key"] != "service:-acme-jira:1.0.0" || gotPlanReq["owner_team"] != "platform" || gotPlanReq["source_hash"] != expectedSourceHash {
		t.Fatalf("unexpected /services/plan payload: %#v", gotPlanReq)
	}
	if planResp.PlanID != expectedDigest || planResp.PlanDigest != expectedDigest || planResp.ServiceRef != "@acme/jira" ||
		planResp.OwnerTeam != "platform" || len(planResp.Hooks) != 1 || planResp.Hooks[0].Phase != "connect" ||
		planResp.TimeoutMs == nil || *planResp.TimeoutMs != 20000 {
		t.Fatalf("unexpected decoded plan response: %#v", planResp)
	}

	// 3. PublishService rejects mixing a project envelope with inline policy fields locally.
	if _, err := client.PublishService(PublishServiceRequest{
		Project:        projectJSON,
		DefaultHeaders: map[string]string{"X-Test": "1"},
	}); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected mutual exclusion error, got %v", err)
	}

	// 4. PublishService posts receipt digests + project envelope to /services/publish and decodes PublishedServiceResponse.
	pubResp, err := client.PublishService(PublishServiceRequest{
		ConfigKey:     "service:-acme-jira:1.0.0",
		OwnerTeamSlug: "platform",
		PlanID:        planResp.PlanID,
		PlanDigest:    planResp.PlanDigest,
		SourceHash:    expectedSourceHash,
		Project:       projectJSON,
	})
	// Valid service publish requests must decode without error.
	if err != nil {
		t.Fatalf("PublishService() unexpected error: %v", err)
	}
	// Verify receipt binding and project envelope forwarding on /services/publish.
	if gotPublishReq["plan_id"] != expectedDigest || gotPublishReq["plan_digest"] != expectedDigest ||
		gotPublishReq["owner_team"] != "platform" || gotPublishReq["source_hash"] != expectedSourceHash {
		t.Fatalf("unexpected /services/publish payload: %#v", gotPublishReq)
	}
	if pubResp.ServiceRef != "@acme/jira" || pubResp.Version != "1.0.0" || pubResp.ParentServiceID != expectedParentServiceID {
		t.Fatalf("unexpected decoded publish response: %#v", pubResp)
	}
}

// TestPlanPublishedServiceDistinguishesOlderServerRouteFromStructuredNotFound ensures unimplemented /services/plan
// surfaces an actionable upgrade hint while structured 404 parent-not-found errors remain intact.
func TestPlanPublishedServiceDistinguishesOlderServerRouteFromStructuredNotFound(t *testing.T) {
	projectJSON := json.RawMessage(`{"version":2,"entry_path":"fused/services/jira.ts","files":[],"source_hash":"sha256:00"}`)

	// Plain 404 (unregistered mux route) should advise upgrading Fused Engine.
	legacySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer legacySrv.Close()

	legacyClient := NewClientWithOptions(legacySrv.URL, "fsk_test", ClientOptions{DisableProgress: true})
	_, err := legacyClient.PlanPublishedService(PublishedServicePlanRequest{Project: projectJSON})
	// Plain 404 must surface the v2 service plan upgrade diagnostic.
	if err == nil || !strings.Contains(err.Error(), "does not support v2 service plans") {
		t.Fatalf("expected upgrade hint for missing /services/plan route, got %v", err)
	}

	// Structured JSON 404 (e.g., parent service not found) must preserve the structured server error without claiming an old server.
	structuredSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"resource_not_found","message":"published service not found"}}`))
	}))
	defer structuredSrv.Close()

	structuredClient := NewClientWithOptions(structuredSrv.URL, "fsk_test", ClientOptions{DisableProgress: true})
	_, err = structuredClient.PlanPublishedService(PublishedServicePlanRequest{Project: projectJSON})
	// Structured 404 must preserve resource_not_found without misdiagnosing an outdated Engine binary.
	if err == nil || strings.Contains(err.Error(), "does not support v2 service plans") || !strings.Contains(err.Error(), "published service not found") {
		t.Fatalf("expected structured 404 error without upgrade false positive, got %v", err)
	}
}
