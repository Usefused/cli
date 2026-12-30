package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestUnifiedAppConfigUsesDistinctPlanAndApplyRoutes proves SDK and hosted App requests cannot cross kinds.
func TestUnifiedAppConfigUsesDistinctPlanAndApplyRoutes(t *testing.T) {
	paths := make([]string, 0, 2)
	client := &Client{BaseURL: "https://engine.test", APIKey: "saved-control-key"}
	client.HTTP = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		paths = append(paths, request.URL.Path)
		// Every request keeps the saved management credential on its own route.
		if request.Header.Get("x-api-key") != "saved-control-key" {
			t.Errorf("missing management credential on %s", request.URL.Path)
		}
		body := `{"plan_id":"plan-1","plan_revision":2,"source_hash":"sha256:source","bundle_digest":"sha256:bundle","entries":["refundInvoice"],"actions":[{"type":"create_version","target":"greeting@1.0.0","summary":"Publish greeting@1.0.0"}],"warnings":["draft warning"],"blockers":[]}`
		if request.URL.Path == "/unified-app-config/apply" {
			body = `{"status":"applied","app_family_id":"family-1","app_id":"app-1"}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	planResp, err := client.PlanUnifiedAppConfig(DesiredConfigPlanIntent{ConfigKey: "unified_app:greeting:1.0.0", Config: json.RawMessage(`{"kind":"unified_app"}`)})
	// Plan must succeed and decode Engine's top-level Capability App diff fields cleanly.
	if err != nil {
		t.Fatalf("plan Unified App: %v", err)
	}
	if planResp.BundleDigest != "sha256:bundle" || len(planResp.Entries) != 1 || planResp.Entries[0] != "refundInvoice" || len(planResp.Actions) != 1 || planResp.Actions[0].Type != "create_version" || len(planResp.Warnings) != 1 {
		t.Fatalf("unexpected Capability App plan response fields: %#v", planResp)
	}
	_, err = client.ApplyUnifiedAppConfig("plan-1", "sha256:source")
	// Apply must succeed against the unified-app apply route.
	if err != nil {
		t.Fatalf("apply Unified App: %v", err)
	}
	if len(paths) != 2 || paths[0] != "/unified-app-config/plan" || paths[1] != "/unified-app-config/apply" {
		t.Fatalf("Unified App routes = %#v", paths)
	}
}
