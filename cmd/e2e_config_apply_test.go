package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestE2ECapabilityAppPlanAndApply covers v1 bucket-free TypeScript Fused App planning, receipt validation, and apply via -f.
func TestE2ECapabilityAppPlanAndApply(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/apps/billing.ts", `
import { app } from "@fused/unified-app";
export default app("billing", { version: "1.0.0" }, () => ({}));
`)

	seen := &e2eAppSeen{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleE2EAppRequest(t, seen, w, r)
	}))
	defer server.Close()

	// 1. Plan Capability App and persist the hash-bound receipt.
	runCommandInDir(t, dir, server.URL, []string{"app", "plan", "-f", path})
	// Plan must run before any receipt can authorize apply.
	if !seen.plan {
		t.Fatal("expected app plan request")
	}

	// 2. Apply Capability App using the verified receipt.
	out := runCommandInDirOutput(t, dir, server.URL, []string{"app", "apply", "-f", path})
	// Apply must commit the reviewed plan without legacy codegen polling or download routes.
	if !seen.apply {
		t.Fatal("expected app apply request")
	}
	// Human apply output must advertise the single /v1/execute route and grant guidance.
	if !strings.Contains(out, server.URL+"/v1/execute") || !strings.Contains(out, "fused-cli grant create") {
		t.Fatalf("unexpected apply output: %q", out)
	}
}

// TestE2EStandaloneTSCapabilityAppPlanAndApply verifies `app init` -> `app plan` -> `app apply` works end-to-end on fused/apps/*.ts.
func TestE2EStandaloneTSCapabilityAppPlanAndApply(t *testing.T) {
	dir := t.TempDir()
	// 1. Scaffold standalone TypeScript Capability App under fused/apps/billing.ts.
	runCommandInDir(t, dir, "http://unused.invalid", []string{"app", "init", "billing"})

	seen := &e2eAppSeen{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleE2EAppRequest(t, seen, w, r)
	}))
	defer server.Close()

	// 2. Plan via default discovery (fused/apps/billing.ts, no .fused/ directory required).
	runCommandInDir(t, dir, server.URL, []string{"app", "plan"})
	// Plan must run against Engine's unified-app endpoint for the discovered .ts app.
	if !seen.plan {
		t.Fatal("expected app plan request for standalone .ts Capability App")
	}

	// 3. Apply via default discovery using the persisted receipt.
	out := runCommandInDirOutput(t, dir, server.URL, []string{"app", "apply"})
	// Apply must commit the planned TypeScript Capability App cleanly.
	if !seen.apply {
		t.Fatal("expected app apply request for standalone .ts Capability App")
	}
	// Human output must advertise the single /v1/execute route and grant creation guidance.
	if !strings.Contains(out, server.URL+"/v1/execute") || !strings.Contains(out, "fused-cli grant create") {
		t.Fatalf("unexpected apply output: %q", out)
	}
}

// e2eAppSeen tracks the exact Engine endpoints reached during the Capability App lifecycle test.
type e2eAppSeen struct {
	plan  bool
	apply bool
}

// handleE2EAppRequest serves the deterministic v1 Capability App plan and apply Engine routes.
func handleE2EAppRequest(t *testing.T, seen *e2eAppSeen, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	// Any legacy SDK generation or download route fails the test immediately.
	switch r.URL.Path {
	case "/unified-app-config/plan":
		seen.plan = true
		writeE2EAppPlanResponse(t, w, r)
	case "/unified-app-config/apply":
		seen.apply = true
		writeE2EAppApplyResponse(t, w, r)
	default:
		t.Fatalf("unexpected path %s", r.URL.Path)
	}
}

// writeE2EAppPlanResponse verifies the strict plan envelope and returns a valid Capability App plan receipt.
func writeE2EAppPlanResponse(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	var body map[string]any
	// Invalid plan requests must fail at the same boundary as the production decoder.
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	_, _ = w.Write([]byte(`{"plan_id":"plan-app-123","plan_revision":1,"config_key":"unified_app:billing:1.0.0","source_hash":"sha256:canonical","base_generation":0,"summary":{}}`))
}

// writeE2EAppApplyResponse validates plan identity before returning immutable Capability App IDs.
func writeE2EAppApplyResponse(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	var body map[string]any
	// Malformed apply requests invalidate the lifecycle fixture.
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	// Apply must consume the exact plan created earlier in this scenario.
	if body["plan_id"] != "plan-app-123" {
		t.Fatalf("unexpected plan id in apply: %v", body["plan_id"])
	}
	_, _ = w.Write([]byte(`{"status":"applied","plan_id":"plan-app-123","app_family_id":"family-app-123","app_id":"app-id-123"}`))
}
