package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStandaloneAppCommandsAreRejected prevents retired draft entry points from surviving as executable aliases.
func TestStandaloneAppCommandsAreRejected(t *testing.T) {
	for _, name := range []string{"sdk", "mcp", "rest", "api", "unified-app", "webhook", "extend"} {
		// Exercise command execution as well as discovery so removed groups cannot forward to app.
		t.Run(name, func(t *testing.T) {
			output := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", []string{name, "list"})
			// Rejection must happen at command parsing, before any Engine access.
			if !strings.Contains(output, "unknown command") {
				t.Fatalf("expected removed command rejection, got %s", output)
			}
		})
	}
}

// TestCapabilityAppListUsesUnifiedAppKindAndPagination verifies app list sends fixed kind: unified_app and pagination bounds.
func TestCapabilityAppListUsesUnifiedAppKindAndPagination(t *testing.T) {
	calls := 0
	// Inspect the wire request so filtering and pagination stay authoritative on Engine.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		request := decodeGraphQLTestRequest(t, r)
		// Clean v1 app list must never accept legacy delivery-type filters or drop bounds.
		if request.Variables["kind"] != "unified_app" || request.Variables["limit"] != float64(5) || request.Variables["offset"] != float64(10) {
			t.Errorf("unexpected filters: %#v", request.Variables)
		}
		fmt.Fprint(w, `{"data":{"appFamilies":{"total":0,"items":[]}}}`)
	}))
	defer server.Close()

	output := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"app", "list", "--limit", "5", "--offset", "10", "--json"})
	// Expect exactly one Engine catalog call returning a valid JSON envelope.
	if calls != 1 || !json.Valid([]byte(output)) {
		t.Fatalf("calls=%d output=%s", calls, output)
	}
}

// TestCapabilityAppPlanAndApplyUseUnifiedAppRoutes verifies bucket-free TypeScript Fused Apps flow through plan and apply cleanly.
func TestCapabilityAppPlanAndApplyUseUnifiedAppRoutes(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/apps/tools.ts", `
import { app } from "@fused/unified-app";
export default app("tools", { version: "1.0.0" }, () => ({}));
`)
	plans, applies := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only Capability App plan and apply endpoints may be invoked by this lifecycle.
		switch r.URL.Path {
		case "/unified-app-config/plan":
			plans++
			var body map[string]any
			// Decode failures must fail the test rather than returning synthetic hashes.
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":       "plan-unified",
				"plan_revision": 1,
				"config_key":    body["config_key"],
				"source_hash":   "sha256:canonical",
				"summary":       map[string]any{},
			})
		case "/unified-app-config/apply":
			applies++
			fmt.Fprint(w, `{"status":"applied","plan_id":"plan-unified","app_family_id":"family-1","app_id":"version-1"}`)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	planOut := runCommandInDirOutput(t, dir, server.URL, []string{"app", "plan", "-f", path, "--json"})
	// Plan must execute once and emit clean structured JSON.
	if plans != 1 || !json.Valid([]byte(planOut)) {
		t.Fatalf("plans=%d planOut=%s", plans, planOut)
	}

	applyOut := runCommandInDirOutput(t, dir, server.URL, []string{"app", "apply", "-f", path, "--json"})
	var receipt []map[string]any
	// Apply JSON must contain only the structured receipt array without prose.
	if err := json.Unmarshal([]byte(applyOut), &receipt); err != nil {
		t.Fatalf("invalid JSON: %v: %s", err, applyOut)
	}
	// Confirmed apply returns immutable IDs and the single /v1/execute URL without legacy app tokens.
	if applies != 1 || len(receipt) != 1 || receipt[0]["app_family_id"] != "family-1" || receipt[0]["app_id"] != "version-1" || receipt[0]["execution_url"] != server.URL+"/v1/execute" {
		t.Fatalf("applies=%d output=%s", applies, applyOut)
	}
	// Legacy execution_token auto-minting must never reappear in v1 Capability App apply output.
	if _, hasLegacyToken := receipt[0]["execution_token"]; hasLegacyToken {
		t.Fatalf("unexpected legacy execution_token in v1 apply receipt: %s", applyOut)
	}
}

// TestCapabilityAppApplyRejectsRetiredDownloadFlag prevents the removed SDK package download flag from returning.
func TestCapabilityAppApplyRejectsRetiredDownloadFlag(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/apps/tools.ts", `import { app } from "@fused/unified-app";
export default app("tools", { version: "1.0.0" }, () => ({}));
`)
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		http.Error(w, "must not mutate", http.StatusInternalServerError)
	}))
	defer server.Close()

	output := runCommandInDirExpectError(t, dir, server.URL, []string{"app", "apply", "-f", path, "--download"})
	// Flag parsing must fail locally before touching Engine.
	if calls != 0 || !strings.Contains(output, "unknown flag: --download") {
		t.Fatalf("calls=%d error=%s", calls, output)
	}
}
