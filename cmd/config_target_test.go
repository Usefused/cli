package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/google/uuid"
)

// TestServiceLifecycleShortNameTargeting verifies `service validate|plan|apply [service-name-or-path]`
// resolves .ts and scoped @org/name service files, ignores legacy .fused/*.yaml files, and plans only the selected service.
func TestServiceLifecycleShortNameTargeting(t *testing.T) {
	dir := t.TempDir()
	// Include legacy YAML files under .fused/ to prove TypeScript-only discovery ignores them completely.
	writeSprintConfig(t, dir, ".fused/workspace.yaml", `
apiVersion: fused/v1
kind: workspace
services:
  legacy-root:
    service_id: "00000000-0000-0000-0000-000000000099"
    versions: [{version: "1.0.0"}]
`)
	writeSprintConfig(t, dir, ".fused/services/legacy-yaml.yaml", `
apiVersion: fused/v1
type: services
services:
  legacy-yaml:
    versions: [{version: "1.0.0"}]
`)
	writeSprintConfig(t, dir, "fused/services/acme-billing.ts", `
import { service } from "@fused/services";
export default service("acme-billing", { version: "1.0.0", from: { engine: "acme-billing" } });
`)
	writeSprintConfig(t, dir, "fused/services/@acme-payments.ts", `
import { service } from "@fused/services";
export default service("@acme/payments", { version: "2.0.0", from: { engine: "@acme/payments" } });
`)
	writeSprintConfig(t, dir, "fused/services/stripe.ts", `
import { service } from "@fused/services";
export default service("stripe", {
  serviceId: "00000000-0000-0000-0000-000000000002",
  version: "2026-07-01",
});
`)

	// 1. Validate by short name for plain and scoped @org/name .ts service files.
	tsVal := runCommandInDirOutput(t, dir, "", []string{"service", "validate", "acme-billing"})
	if !strings.Contains(tsVal, "validated 1 service config(s)") {
		t.Fatalf("service validate acme-billing = %q", tsVal)
	}
	scopedVal := runCommandInDirOutput(t, dir, "", []string{"service", "validate", "@acme/payments"})
	if !strings.Contains(scopedVal, "validated 1 service config(s)") {
		t.Fatalf("service validate @acme/payments = %q", scopedVal)
	}
	stripeVal := runCommandInDirOutput(t, dir, "", []string{"service", "validate", "stripe"})
	if !strings.Contains(stripeVal, "validated 1 service config(s)") {
		t.Fatalf("service validate stripe = %q", stripeVal)
	}

	// 2. No-arg `service validate --json` discovers all 3 TypeScript service files and ignores legacy .fused/*.yaml.
	allJSON := runCommandInDirOutput(t, dir, "", []string{"service", "validate", "--json"})
	var parsedVal map[string]any
	if err := json.Unmarshal([]byte(allJSON), &parsedVal); err != nil {
		t.Fatalf("decode service validate --json %q: %v", allJSON, err)
	}
	if parsedVal["valid"] != true || parsedVal["kind"] != "services" || parsedVal["config_count"] != float64(3) {
		t.Fatalf("unexpected service validate --json: %#v", parsedVal)
	}

	// 3. `service plan acme-billing` + `service apply acme-billing` sends only acme-billing (not stripe or legacy-root).
	var plannedServices []string
	var applied bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			// Allow best-effort production warning check before service apply.
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "environment": "staging"})
		case "/workspace/config/plan":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			cfg := body["config"].(map[string]any)
			svcs := cfg["services"].(map[string]any)
			plannedServices = plannedServices[:0]
			for name := range svcs {
				plannedServices = append(plannedServices, name)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id": "plan-svc-single", "config_key": "workspace", "source_hash": body["source_hash"], "summary": map[string]any{},
			})
		case "/workspace/config/apply":
			applied = true
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "applied"})
		default:
			t.Errorf("unexpected HTTP path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	planOut := runCommandInDirOutput(t, dir, server.URL, []string{"service", "plan", "acme-billing"})
	if !strings.Contains(planOut, "Using config: fused/services/acme-billing.ts") || len(plannedServices) != 1 || plannedServices[0] != "acme-billing" {
		t.Fatalf("single service plan unexpected: services=%v out=%q", plannedServices, planOut)
	}
	applyOut := runCommandInDirOutput(t, dir, server.URL, []string{"service", "apply", "acme-billing"})
	if !applied || !strings.Contains(applyOut, "Successfully applied workspace config") {
		t.Fatalf("single service apply failed: applied=%t out=%q", applied, applyOut)
	}

	// 4. Running `service validate acme-billing` from inside `fused/` still resolves relative to project root.
	nestedVal := runCommandInDirOutput(t, filepath.Join(dir, "fused"), "", []string{"service", "validate", "acme-billing"})
	if !strings.Contains(nestedVal, "validated 1 service config(s)") {
		t.Fatalf("nested service validate = %q", nestedVal)
	}
}

// TestAppAndGrantLifecycleShortNameTargeting verifies short-name targeting and directory isolation
// on `app validate|plan|apply [target]` and `grant validate|plan|apply [target]`.
func TestAppAndGrantLifecycleShortNameTargeting(t *testing.T) {
	dir := t.TempDir()
	// Place a deliberately broken file in fused/services/ to prove `app` and `grant` discovery stay isolated.
	writeSprintConfig(t, dir, "fused/services/broken.ts", "this is not valid service syntax !!!")
	writeSprintConfig(t, dir, "fused/apps/billing-ops.ts", `
import { app } from "@fused/unified-app";
export default app("billing-ops", { version: "1.0.0" }, () => ({}));
`)
	writeSprintConfig(t, dir, "fused/apps/other-app.ts", `
import { app } from "@fused/unified-app";
export default app("other-app", { version: "1.0.0" }, () => ({}));
`)
	writeSprintConfig(t, dir, "fused/grants/billing-workload.ts", `
import { grant } from "@fused/runtime";
export default grant("billing-workload", { bucket: "default", allow: ["billing-ops:run"] });
`)
	writeSprintConfig(t, dir, "fused/grants/other-grant.ts", `
import { grant } from "@fused/runtime";
export default grant("other-grant", { bucket: "default", allow: ["other-app:run"] });
`)

	// Discovery on app and grant succeeds without parsing unrelated broken service files.
	if out := runCommandInDirOutput(t, dir, "", []string{"app", "validate"}); !strings.Contains(out, "validated 2 unified_app config(s)") {
		t.Fatalf("app validate discovery = %q", out)
	}
	if out := runCommandInDirOutput(t, dir, "", []string{"grant", "validate"}); !strings.Contains(out, "validated 2 grant config(s)") {
		t.Fatalf("grant validate discovery = %q", out)
	}

	grantID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	principalID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	var appPlannedKeys []string
	var grantPlannedKeys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/unified-app-config/plan":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			key, _ := body["config_key"].(string)
			appPlannedKeys = append(appPlannedKeys, key)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id": "plan-app-1", "plan_revision": 1, "config_key": key, "source_hash": "sha256:app", "summary": map[string]any{},
			})
		case "/unified-app-config/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "applied", "app_family_id": "fam-1", "app_id": "app-1",
			})
		case "/grant-config/plan":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			key, _ := body["config_key"].(string)
			grantPlannedKeys = append(grantPlannedKeys, key)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id": "plan-grant-1", "plan_revision": 1, "config_key": key, "source_hash": "sha256:grant", "action": "create",
			})
		case "/grant-config/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "applied",
				"grant": map[string]any{
					"id": grantID.String(), "name": "billing-workload", "principal_id": principalID.String(), "grant_rev": 1,
				},
			})
		default:
			t.Errorf("unexpected HTTP path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// Short-name app plan + apply targets strictly billing-ops.
	runCommandInDir(t, dir, server.URL, []string{"app", "plan", "billing-ops"})
	runCommandInDir(t, dir, server.URL, []string{"app", "apply", "billing-ops"})
	if len(appPlannedKeys) != 1 || appPlannedKeys[0] != "unified_app:billing-ops:1.0.0" {
		t.Fatalf("app short-name plan keys = %v", appPlannedKeys)
	}

	// Short-name grant plan + apply targets strictly billing-workload.
	runCommandInDir(t, dir, server.URL, []string{"grant", "plan", "billing-workload"})
	runCommandInDir(t, dir, server.URL, []string{"grant", "apply", "billing-workload"})
	if len(grantPlannedKeys) != 1 || grantPlannedKeys[0] != "grant:billing-workload" {
		t.Fatalf("grant short-name plan keys = %v", grantPlannedKeys)
	}
}

// TestScopedTargetResolutionFailClosedCases verifies missing targets, ambiguous matches,
// conflicting positional+--file flags, wrong config kinds, directories, and traversal paths fail closed.
func TestScopedTargetResolutionFailClosedCases(t *testing.T) {
	dir := t.TempDir()
	writeSprintConfig(t, dir, ".fused/workspace.yaml", `
apiVersion: fused/v1
kind: workspace
services: {}
`)
	writeSprintConfig(t, dir, "fused/services/dup.ts", `
import { service } from "@fused/services";
export default service("dup", { from: { engine: "dup" } });
`)
	writeSprintConfig(t, dir, ".fused/services/dup.yaml", `
apiVersion: fused/v1
type: services
services:
  dup:
    service_id: "00000000-0000-0000-0000-000000000003"
    versions: [{version: "1.0.0"}]
`)
	writeSprintConfig(t, dir, "fused/apps/billing-ops.ts", `
import { app } from "@fused/unified-app";
export default app("billing-ops", { version: "1.0.0" }, () => ({}));
`)
	writeSprintConfig(t, dir, ".fused/unified_app/billing-ops.yaml", `
apiVersion: fused/v1
kind: unified_app
name: billing-ops
version: "1.0.0"
source: |
  export default {};
`)
	writeSprintConfig(t, dir, "fused/grants/checkout.ts", `
import { grant } from "@fused/runtime";
export default grant("checkout", { bucket: "default", allow: ["dup:ping"] });
`)

	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "missing service short name never falls back to discovery",
			args: []string{"service", "validate", "nonexistent"},
			want: `service config "nonexistent" not found`,
		},
		{
			name: "missing app short name never falls back to discovery",
			args: []string{"app", "validate", "nonexistent"},
			want: `app config "nonexistent" not found`,
		},
		{
			name: "missing grant short name never falls back to discovery",
			args: []string{"grant", "validate", "nonexistent"},
			want: `grant config "nonexistent" not found`,
		},
		{
			name: "YAML workspace file rejected fail-closed by service validate",
			args: []string{"service", "validate", ".fused/workspace.yaml"},
			want: configfile.YAMLNotSupportedMessage,
		},
		{
			name: "YAML service file rejected fail-closed by service validate",
			args: []string{"service", "validate", ".fused/services/dup.yaml"},
			want: configfile.YAMLNotSupportedMessage,
		},
		{
			name: "YAML app file rejected fail-closed by app validate",
			args: []string{"app", "validate", ".fused/unified_app/billing-ops.yaml"},
			want: configfile.YAMLNotSupportedMessage,
		},
		{
			name: "positional target combined with --file on service",
			args: []string{"service", "validate", "dup", "-f", "fused/services/dup.ts"},
			want: "cannot specify both positional target",
		},
		{
			name: "positional target combined with --file on app",
			args: []string{"app", "validate", "billing-ops", "-f", "fused/apps/billing-ops.ts"},
			want: "cannot specify both positional target",
		},
		{
			name: "positional target combined with --file on grant",
			args: []string{"grant", "validate", "checkout", "-f", "fused/grants/checkout.ts"},
			want: "cannot specify both positional target",
		},
		{
			name: "app file rejected by service validate",
			args: []string{"service", "validate", "fused/apps/billing-ops.ts"},
			want: "expected service config",
		},
		{
			name: "grant file rejected by app validate",
			args: []string{"app", "validate", "fused/grants/checkout.ts"},
			want: "expected unified_app config",
		},
		{
			name: "service file rejected by grant validate",
			args: []string{"grant", "validate", "fused/services/dup.ts"},
			want: "expected grant config",
		},
		{
			name: "directory path rejected as target",
			args: []string{"service", "validate", "fused/services"},
			want: "is a directory",
		},
		{
			name: "blank positional target rejected",
			args: []string{"grant", "validate", "   "},
			want: "cannot be empty",
		},
		{
			name: "parent traversal target rejected",
			args: []string{"service", "validate", "../outside"},
			want: `service config "../outside" not found`,
		},
	}

	for _, tc := range cases {
		// Each invalid target selector must fail locally with an actionable error.
		t.Run(tc.name, func(t *testing.T) {
			msg := runCommandInDirExpectError(t, dir, "http://unused.invalid", tc.args)
			if !strings.Contains(msg, tc.want) {
				t.Fatalf("args %v error = %q, want substring %q", tc.args, msg, tc.want)
			}
		})
	}
}
