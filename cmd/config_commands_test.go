package cmd_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/cli/cmd"
)

// TestConfigCommandSurface verifies every canonical v1 command path resolves and renders help cleanly.
func TestConfigCommandSurface(t *testing.T) {
	tests := [][]string{
		{"workspace", "team", "access", "operation", "grant"},
		{"workspace", "team", "access", "operation", "revoke"},
		{"workspace", "team", "access", "operation", "list"},
		{"workspace", "team", "access", "operation", "impact"},
		{"service", "list"},
		{"service", "init"},
		{"service", "validate"},
		{"service", "plan"},
		{"service", "apply"},
		{"service", "sync"},
		{"service", "import", "discover"},
		{"service", "import", "apply"},
		{"service", "import", "status"},
		{"service", "has"},
		{"service", "add"},
		{"service", "version", "list"},
		{"service", "remove"},
		{"service", "version", "add"},
		{"service", "version", "remove"},
		{"service", "show"},
		{"service", "operation", "list"},
		{"service", "webhook", "list"},
		{"app", "init"},
		{"app", "list"},
		{"app", "versions", "list"},
		{"app", "show"},
		{"app", "deactivate"},
		{"app", "plan"},
		{"app", "apply"},
		{"app", "validate"},
		{"app", "sync"},
		{"app", "runtime-client"},
		{"app", "auth-client"},
		{"bucket", "init"},
		{"bucket", "delete"},
		{"bucket", "list"},
		{"bucket", "show"},
		{"bucket", "set"},
		{"bucket", "get"},
		{"bucket", "remove"},
		{"bucket", "secret", "reveal"},
		{"bucket", "secret", "exportable"},
		{"grant", "init"},
		{"grant", "validate"},
		{"grant", "plan"},
		{"grant", "apply"},
		{"grant", "create"},
		{"grant", "list"},
		{"grant", "get"},
		{"grant", "export"},
		{"grant", "delete"},
		{"grant", "revoke"},
		{"grant", "bind-oidc"},
		{"grant", "unbind-oidc"},
		{"grant", "mint"},
		{"grant", "tokens"},
		{"grant", "revoke-token"},
		{"grant", "approvals"},
		{"grant", "approve"},
		{"grant", "reject"},
		{"grant", "revoke-approval"},
		{"grant", "provider", "add"},
		{"grant", "provider", "list"},
		{"grant", "provider", "get"},
		{"grant", "provider", "delete"},
		{"grant", "provider", "test"},
		{"grant", "sync"},
	}

	for _, path := range tests {
		// Each public command path must resolve cleanly in RootCmd and produce help without mutating shared flag state.
		t.Run(strings.Join(path, " "), func(t *testing.T) {
			root := cmd.NewRootCommand()
			target, rest, err := root.Find(path)
			// Unresolved path tokens indicate a missing or renamed canonical command.
			if err != nil || len(rest) != 0 || target == root {
				t.Fatalf("failed to resolve command %v: target=%v rest=%v err=%v", path, target, rest, err)
			}
			target.SetOut(&bytes.Buffer{})
			target.SetErr(&bytes.Buffer{})
			// Clear per-command output overrides after Help() so later tests inherit RootCmd writers.
			t.Cleanup(func() {
				target.SetOut(nil)
				target.SetErr(nil)
			})
			// Render help directly on the target command without mutating global --help flags.
			if err := target.Help(); err != nil {
				t.Fatalf("expected command help to succeed: %v", err)
			}
		})
	}
}

// TestValidateCommandResolvesFile confirms `app validate` accepts a clean v1 TypeScript Fused App module via positional path.
func TestValidateCommandResolvesFile(t *testing.T) {
	dir := t.TempDir()
	path := writeConfigCommandFile(t, dir, "fused/apps/billing.ts", `
import { app, useFunction } from "@fused/unified-app";

export default app("billing", { version: "1.0.0" }, () => {
  const run = useFunction("run", async () => ({ ok: true }));
  return { run };
});
`)

	command := cmd.NewRootCommand()
	out := &bytes.Buffer{}
	command.SetOut(out)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"app", "validate", path})

	// Local validation must succeed without contacting Engine.
	if err := command.Execute(); err != nil {
		t.Fatalf("app validate failed: %v", err)
	}
	// Summary text reports the exact validated config count.
	if !strings.Contains(out.String(), "validated 1 unified_app config") {
		t.Fatalf("expected validation summary, got %q", out.String())
	}
}

// TestPlanCommandDiscoversFusedFolder confirms default fused/services/*.ts discovery plans workspace services and writes its receipt.
func TestPlanCommandDiscoversFusedFolder(t *testing.T) {
	dir := t.TempDir()
	writeConfigCommandFile(t, dir, "fused/services/okta.ts", `
import { service } from "@fused/services";

export default service("okta", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  version: "2026-07-01",
});
`)

	oldwd, err := os.Getwd()
	// Capture the current working directory so Cleanup always restores it.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Switch into the isolated temp workspace so default .fused/ discovery targets the fixture.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Workspace planning must hit the dedicated workspace config plan route.
		if r.URL.Path != "/workspace/config/plan" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"plan_id":"plan-workspace","config_key":"workspace","source_hash":"hash","base_generation":0,"summary":{}}`))
	}))
	defer server.Close()

	command := cmd.NewRootCommand()
	out := &bytes.Buffer{}
	command.SetOut(out)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--engine-url", server.URL, "--key", "fsk_test", "service", "plan"})

	// Default discovery plan must succeed and persist the workspace receipt.
	if err := command.Execute(); err != nil {
		t.Fatalf("service plan failed: %v", err)
	}
	// Receipt presence authorizes subsequent apply runs.
	if _, err := os.Stat(filepath.Join(dir, ".fused/.state/workspace.plan.json")); err != nil {
		t.Fatalf("expected plan receipt: %v", err)
	}
}

// TestJSONPlanStillWritesDefaultReceipt verifies --json mode still persists the standard plan receipt file.
func TestJSONPlanStillWritesDefaultReceipt(t *testing.T) {
	dir := t.TempDir()
	writeConfigCommandFile(t, dir, "fused/services/okta.ts", `
import { service } from "@fused/services";

export default service("okta", {
  serviceId: "00000000-0000-0000-0000-000000000001",
  version: "2026-07-01",
});
`)

	oldwd, err := os.Getwd()
	// Save the active working directory before switching into the fixture temp dir.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Switch into the temp project so relative .fused/ paths resolve locally.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"plan_id":"plan-json","config_key":"workspace","source_hash":"hash","base_generation":0,"summary":{}}`))
	}))
	defer server.Close()

	command := cmd.NewRootCommand()
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--engine-url", server.URL, "--key", "fsk_test", "service", "plan", "--json"})
	// Structured JSON planning must still succeed cleanly.
	if err := command.Execute(); err != nil {
		t.Fatalf("json plan failed: %v", err)
	}
	// Automation callers rely on the default receipt being saved even in --json mode.
	if _, err := os.Stat(filepath.Join(dir, ".fused/.state/workspace.plan.json")); err != nil {
		t.Fatalf("expected json plan receipt: %v", err)
	}
}

// writeConfigCommandFile creates a trimmed fixture file under dir and fails the test on I/O errors.
func writeConfigCommandFile(t *testing.T, dir, rel, body string) string {
	t.Helper()
	path := filepath.Join(dir, rel)
	// Ensure parent directories exist for nested .fused/ fixtures.
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	// Write normalized trailing-newline content so YAML parsers receive deterministic input.
	if err := os.WriteFile(path, []byte(strings.TrimSpace(body)+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}
