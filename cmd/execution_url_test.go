package cmd

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// TestUnifiedAppExecutionURL verifies the single flat-catalog /v1/execute endpoint preserves base paths cleanly.
func TestUnifiedAppExecutionURL(t *testing.T) {
	tests := []struct {
		name      string
		engineURL string
		want      string
	}{
		{name: "bare origin", engineURL: "https://engine.example", want: "https://engine.example/v1/execute"},
		{name: "trailing slash and base path", engineURL: "https://engine.example/base/", want: "https://engine.example/base/v1/execute"},
		{name: "surrounding whitespace", engineURL: "  https://engine.example/api///  ", want: "https://engine.example/api/v1/execute"},
	}
	for _, test := range tests {
		// Each base URL variant must resolve to the single canonical execution route.
		t.Run(test.name, func(t *testing.T) {
			got := unifiedAppExecutionURL(test.engineURL)
			// Duplicate slashes or missing base paths would break copy-pasted runtime URLs.
			if got != test.want {
				t.Fatalf("unifiedAppExecutionURL(%q) = %q, want %q", test.engineURL, got, test.want)
			}
		})
	}
}

// TestUnifiedAppApplyOutputUsesSingleExecutionRoute verifies structured apply receipts retain UUID identity and /v1/execute.
func TestUnifiedAppApplyOutputUsesSingleExecutionRoute(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Capability App apply must hit the unified-app apply endpoint exclusively.
		if r.URL.Path != "/unified-app-config/apply" {
			t.Fatalf("unexpected apply path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"applied","plan_id":"plan-1","app_family_id":"family-1","app_id":"version-id"}`))
	}))
	defer server.Close()

	cfg := &configfile.ParsedConfig{
		Kind:       configfile.KindUnifiedApp,
		ConfigKey:  "unified_app:billing:1.0.0",
		UnifiedApp: &configfile.UnifiedAppConfig{Name: "billing", Version: "1.0.0"},
	}
	result, err := applyExecutionVersion(api.NewClient(server.URL, "test-control-key"), cfg, planReceipt{PlanID: "plan-1", SourceHash: "sha256:abc"})
	// Structured apply responses must preserve immutable IDs alongside the single /v1/execute endpoint.
	if err != nil || result.ExecutionURL != server.URL+"/v1/execute" || result.AppFamilyID != "family-1" || result.AppID != "version-id" {
		t.Fatalf("result=%+v error=%v", result, err)
	}
}
