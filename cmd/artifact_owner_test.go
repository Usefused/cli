package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestAppPlanOwnerTeamFlowsDeclarativelyInsideConfig verifies ownerTeam is declared in app(..., { ownerTeam })
// and sent strictly inside config (never via removed imperative --owner-team CLI flags or top-level envelope keys).
func TestAppPlanOwnerTeamFlowsDeclarativelyInsideConfig(t *testing.T) {
	planCommand, _, err := appCmd.Find([]string{"plan"})
	// Locate the registered app plan subcommand so flag removal can be verified directly.
	if err != nil || planCommand.Name() != "plan" {
		t.Fatalf("app plan command lookup failed: %v", err)
	}
	applyCommand, _, err := appCmd.Find([]string{"apply"})
	// Locate the registered app apply subcommand to verify ownership cannot be mutated post-plan.
	if err != nil || applyCommand.Name() != "apply" {
		t.Fatalf("app apply command lookup failed: %v", err)
	}
	// Imperative --owner-team flags must not exist on service, app, or grant plan/apply commands.
	for _, cmd := range []*struct {
		name string
		has  bool
	}{
		{"service plan", servicePlanCmd.Flags().Lookup("owner-team") != nil},
		{"service apply", serviceApplyCmd.Flags().Lookup("owner-team") != nil},
		{"app plan", planCommand.Flags().Lookup("owner-team") != nil},
		{"app apply", applyCommand.Flags().Lookup("owner-team") != nil},
		{"grant plan", grantPlanCmd.Flags().Lookup("owner-team") != nil},
		{"grant apply", grantApplyCmd.Flags().Lookup("owner-team") != nil},
	} {
		// Ownership lives declaratively in config source files, never as an imperative CLI override.
		if cmd.has {
			t.Fatalf("%s must not expose removed --owner-team flag", cmd.name)
		}
	}

	const ownerTeamSlug = "platform"
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/apps/owner-test.ts", `
import { app } from "@fused/unified-app";
export default app("owner-test", { version: "1.0.0", ownerTeam: "`+ownerTeamSlug+`" }, () => ({}));
`)
	var request map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Capability App planning must post exclusively to Engine's unified-app plan endpoint.
		if r.URL.Path != "/unified-app-config/plan" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		// Reject malformed request bodies rather than silently skipping assertions.
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(`{"plan_id":"plan-1","plan_revision":1,"config_key":"unified_app:owner-test:1.0.0","source_hash":"sha256:remote","summary":{}}`))
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, dir, server.URL, []string{"app", "plan", "-f", path})
	// Engine's DisallowUnknownFields envelope must never contain top-level owner_team or source_hash.
	if _, hasTopOwner := request["owner_team"]; hasTopOwner {
		t.Fatalf("unexpected top-level owner_team in plan envelope: %#v", request)
	}
	if _, hasTopHash := request["source_hash"]; hasTopHash {
		t.Fatalf("unexpected top-level source_hash in plan envelope: %#v", request)
	}
	cfgObj, _ := request["config"].(map[string]any)
	// Planning must serialize owner_team inside config and print a human plan confirmation.
	if cfgObj["owner_team"] != ownerTeamSlug || !strings.Contains(out, "Plan created") {
		t.Fatalf("request/output = %#v / %q", request, out)
	}
}
