package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestTeamOperationGrantCommands verifies grant, list, impact, and revoke CLI subcommands including JSON output and flag reset.
func TestTeamOperationGrantCommands(t *testing.T) {
	var lastListVars map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every operation grant CLI command must target Engine's native /engine/graphql endpoint.
		if r.URL.Path != "/engine/graphql" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		var payload struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		// Fail immediately if the CLI sends an undecodable GraphQL payload.
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode graphql payload: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		// Dispatch synthetic Engine responses matching each operation-grant subcommand.
		switch {
		case strings.Contains(payload.Query, "grantOperationAccess"):
			_, _ = w.Write([]byte(`{"data":{"grantOperationAccess":{"grant":{"grant_id":"g-1","account_id":"a-1","team_id":"t-1","service_id":"s-1","stable_operation_key":"rest:POST:/v1/charges","created_revision":2,"created_by_subject_id":"u-1","created_at":"2026-01-01T00:00:00Z"},"authorization_revision":2,"changed":true}}}`))
		case strings.Contains(payload.Query, "operationGrants("):
			lastListVars = payload.Variables
			_, _ = w.Write([]byte(`{"data":{"operationGrants":[{"grant_id":"g-1","account_id":"a-1","team_id":"t-1","service_id":"s-1","stable_operation_key":"rest:POST:/v1/charges","created_revision":2,"created_by_subject_id":"u-1","created_at":"2026-01-01T00:00:00Z"}]}}`))
		case strings.Contains(payload.Query, "operationGrantImpact"):
			// Confirm CLI sends Engine's exact Token-Centric v1 selection set without approval_revision.
			if strings.Contains(payload.Query, "approval_revision") || !strings.Contains(payload.Query, "execution_grant_id") {
				t.Fatalf("unexpected operationGrantImpact query: %s", payload.Query)
			}
			_, _ = w.Write([]byte(`{"data":{"operationGrantImpact":[{"target_kind":"execution_grant","target_id":"eg-1","execution_grant_id":"eg-1","app_id":null,"app_family_id":null,"canonical_name":"billing-worker","display_name":"billing-worker","kind":"execution_grant","version":"","status":"active","promoted":true,"entry_id":"","operation_id":"op_charge","service_id":"s-1","stable_operation_key":"rest:POST:/v1/charges"},{"target_kind":"capability_app","target_id":"app-1","execution_grant_id":null,"app_id":"app-1","app_family_id":"fam-1","canonical_name":"billing","display_name":"Billing","kind":"unified_app","version":"1.0.0","status":"active","promoted":true,"entry_id":"charge","operation_id":"op_charge","service_id":"s-1","stable_operation_key":"rest:POST:/v1/charges"}]}}`))
		case strings.Contains(payload.Query, "revokeOperationAccess"):
			_, _ = w.Write([]byte(`{"data":{"revokeOperationAccess":{"grant":{"grant_id":"g-1","account_id":"a-1","team_id":"t-1","service_id":"s-1","stable_operation_key":"rest:POST:/v1/charges","created_revision":2,"revoked_revision":3,"created_by_subject_id":"u-1","created_at":"2026-01-01T00:00:00Z","revoked_at":"2026-01-02T00:00:00Z"},"authorization_revision":3,"changed":true}}}`))
		default:
			t.Fatalf("unexpected query: %s", payload.Query)
		}
	}))
	defer server.Close()

	workDir := t.TempDir()
	out := runCommandInDirOutput(t, workDir, server.URL, []string{"workspace", "team", "access", "operation", "grant", "ops", "billing", "rest:POST:/v1/charges"})
	// Verify grant confirmation includes the returned grant ID.
	if !strings.Contains(out, "Operation grant created (g-1)") {
		t.Fatalf("unexpected grant output: %q", out)
	}
	out = runCommandInDirOutput(t, workDir, server.URL, []string{"workspace", "team", "access", "operation", "list", "--team", "ops", "--service", "billing"})
	// Verify list output prints both the grant ID and canonical operation key.
	if !strings.Contains(out, "g-1") || !strings.Contains(out, "rest:POST:/v1/charges") {
		t.Fatalf("unexpected list output: %q", out)
	}
	// Run list again without filter flags to verify resetLocalCommandFlags cleared prior --team/--service values.
	out = runCommandInDirOutput(t, workDir, server.URL, []string{"workspace", "team", "access", "operation", "list", "--json"})
	if !strings.Contains(out, `"grant_id": "g-1"`) && !strings.Contains(out, `"grant_id":"g-1"`) {
		t.Fatalf("unexpected list --json output: %q", out)
	}
	// Prior --team and --service flags must not leak across sequential command runs.
	if _, leaked := lastListVars["teamId"]; leaked {
		t.Fatalf("prior --team flag leaked into subsequent list call: %#v", lastListVars)
	}
	if _, leaked := lastListVars["serviceId"]; leaked {
		t.Fatalf("prior --service flag leaked into subsequent list call: %#v", lastListVars)
	}
	out = runCommandInDirOutput(t, workDir, server.URL, []string{"workspace", "team", "access", "operation", "impact", "g-1"})
	// Verify impact output renders both Execution Grant and Capability App rows cleanly.
	for _, want := range []string{"TARGET_KIND", "execution_grant", "billing-worker", "eg-1", "capability_app", "Billing", "app-1", "charge", "rest:POST:/v1/charges"} {
		if !strings.Contains(out, want) {
			t.Fatalf("impact output missing %q:\n%s", want, out)
		}
	}
	out = runCommandInDirOutput(t, workDir, server.URL, []string{"workspace", "team", "access", "operation", "revoke", "g-1"})
	// Verify revoke confirmation prints the revoked grant ID and Token-Centric v1 cutoff guidance.
	if !strings.Contains(out, "Operation grant revoked (g-1)") || !strings.Contains(out, "Execution Grants or tokens") {
		t.Fatalf("unexpected revoke output: %q", out)
	}
}
