package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestTeamOperationGrantCommands verifies grant, list, impact, and revoke CLI subcommands.
func TestTeamOperationGrantCommands(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Query string `json:"query"`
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
			_, _ = w.Write([]byte(`{"data":{"operationGrants":[{"grant_id":"g-1","account_id":"a-1","team_id":"t-1","service_id":"s-1","stable_operation_key":"rest:POST:/v1/charges","created_revision":2,"created_by_subject_id":"u-1","created_at":"2026-01-01T00:00:00Z"}]}}`))
		case strings.Contains(payload.Query, "operationGrantImpact"):
			_, _ = w.Write([]byte(`{"data":{"operationGrantImpact":[{"app_id":"app-1","app_family_id":"fam-1","canonical_name":"billing","display_name":"Billing","kind":"unified_app","version":"1.0.0","status":"active","promoted":true,"entry_id":"charge","operation_id":"op_charge","service_id":"s-1","stable_operation_key":"rest:POST:/v1/charges","approval_revision":2}]}}`))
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
	out = runCommandInDirOutput(t, workDir, server.URL, []string{"workspace", "team", "access", "operation", "list", "--team", "ops"})
	// Verify list output prints both the grant ID and canonical operation key.
	if !strings.Contains(out, "g-1") || !strings.Contains(out, "rest:POST:/v1/charges") {
		t.Fatalf("unexpected list output: %q", out)
	}
	out = runCommandInDirOutput(t, workDir, server.URL, []string{"workspace", "team", "access", "operation", "impact", "g-1"})
	// Verify impact output includes affected app and entry labels.
	if !strings.Contains(out, "Billing") || !strings.Contains(out, "charge") {
		t.Fatalf("unexpected impact output: %q", out)
	}
	out = runCommandInDirOutput(t, workDir, server.URL, []string{"workspace", "team", "access", "operation", "revoke", "g-1"})
	// Verify revoke confirmation prints the revoked grant ID.
	if !strings.Contains(out, "Operation grant revoked (g-1)") {
		t.Fatalf("unexpected revoke output: %q", out)
	}
}
