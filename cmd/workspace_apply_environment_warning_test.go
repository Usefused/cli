package cmd

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
)

// TestWorkspaceApply_WarnsWhenEngineIsProduction verifies `service apply` warns when /health echoes environment=production.
func TestWorkspaceApply_WarnsWhenEngineIsProduction(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/okta.ts", `
import { service } from "@fused/services";

export default service("okta", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  version: "2026-07-01",
});
`)
	parsed, err := configfile.ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok","plane":"engine","environment":"production"}`))
		case "/workspace/config/apply":
			_, _ = w.Write([]byte(`{"status":"applied","plan_id":"plan-workspace"}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	writeReceipt(t, dir, planReceipt{ConfigKey: "workspace", PlanID: "plan-workspace", SourceHash: parsed.SourceHash, EngineURL: server.URL})

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "apply", "-f", path})

	// Production Engine label must trigger an operator warning before apply proceeds.
	if !strings.Contains(out, "production") {
		t.Fatalf("expected a production warning in output, got %q", out)
	}
}

// TestWorkspaceApply_NoWarningWhenEngineIsNotProduction confirms non-production Engines do not emit the production warning.
func TestWorkspaceApply_NoWarningWhenEngineIsNotProduction(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/okta.ts", `
import { service } from "@fused/services";

export default service("okta", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  version: "2026-07-01",
});
`)
	parsed, err := configfile.ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok","plane":"engine","environment":"staging"}`))
		case "/workspace/config/apply":
			_, _ = w.Write([]byte(`{"status":"applied","plan_id":"plan-workspace"}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	writeReceipt(t, dir, planReceipt{ConfigKey: "workspace", PlanID: "plan-workspace", SourceHash: parsed.SourceHash, EngineURL: server.URL})

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "apply", "-f", path})

	// Staging Engines must not trigger the production-specific warning.
	if strings.Contains(out, "production") {
		t.Fatalf("expected no production warning for a staging engine, got %q", out)
	}
}

// TestWorkspaceApply_HealthCheckFailureDoesNotBlockApply proves /health failure fails open and never blocks apply.
func TestWorkspaceApply_HealthCheckFailureDoesNotBlockApply(t *testing.T) {
	dir := t.TempDir()
	path := writeSprintConfig(t, dir, "fused/services/okta.ts", `
import { service } from "@fused/services";

export default service("okta", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  version: "2026-07-01",
});
`)
	parsed, err := configfile.ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var sawApply bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusNotFound)
		case "/workspace/config/apply":
			sawApply = true
			_, _ = w.Write([]byte(`{"status":"applied","plan_id":"plan-workspace"}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	writeReceipt(t, dir, planReceipt{ConfigKey: "workspace", PlanID: "plan-workspace", SourceHash: parsed.SourceHash, EngineURL: server.URL})

	runCommandInDir(t, dir, server.URL, []string{"service", "apply", "-f", path})

	// Advisory health-check failures must never block a reviewed apply.
	if !sawApply {
		t.Fatal("expected apply to proceed even when the health check fails")
	}
}
