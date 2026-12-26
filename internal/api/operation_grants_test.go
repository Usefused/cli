package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestOperationGrantGraphQLClient verifies grant, revoke, list, and impact GraphQL client methods.
func TestOperationGrantGraphQLClient(t *testing.T) {
	var seenQueries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Query     string                 `json:"query"`
			Variables map[string]interface{} `json:"variables"`
		}
		// Fail immediately if the test client sent malformed GraphQL JSON.
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		seenQueries = append(seenQueries, payload.Query)
		w.Header().Set("Content-Type", "application/json")
		// Route stubbed GraphQL responses strictly by the expected operation name.
		switch {
		case strings.Contains(payload.Query, "grantOperationAccess"):
			_, _ = w.Write([]byte(`{"data":{"grantOperationAccess":{"grant":{"grant_id":"g-1","account_id":"a-1","team_id":"t-1","service_id":"s-1","stable_operation_key":"rest:GET:/v1/items","created_revision":2,"created_by_subject_id":"u-1","created_at":"2026-01-01T00:00:00Z"},"authorization_revision":2,"changed":true}}}`))
		case strings.Contains(payload.Query, "revokeOperationAccess"):
			_, _ = w.Write([]byte(`{"data":{"revokeOperationAccess":{"grant":{"grant_id":"g-1","account_id":"a-1","team_id":"t-1","service_id":"s-1","stable_operation_key":"rest:GET:/v1/items","created_revision":2,"revoked_revision":3,"created_by_subject_id":"u-1","created_at":"2026-01-01T00:00:00Z","revoked_at":"2026-01-02T00:00:00Z"},"authorization_revision":3,"changed":true}}}`))
		case strings.Contains(payload.Query, "operationGrants("):
			_, _ = w.Write([]byte(`{"data":{"operationGrants":[{"grant_id":"g-1","account_id":"a-1","team_id":"t-1","service_id":"s-1","stable_operation_key":"rest:GET:/v1/items","created_revision":2,"created_by_subject_id":"u-1","created_at":"2026-01-01T00:00:00Z"}]}}`))
		case strings.Contains(payload.Query, "operationGrantImpact"):
			_, _ = w.Write([]byte(`{"data":{"operationGrantImpact":[{"app_id":"app-1","app_family_id":"fam-1","canonical_name":"billing","display_name":"Billing","kind":"unified_app","version":"1.0.0","status":"active","promoted":true,"entry_id":"list","operation_id":"op_1","service_id":"s-1","stable_operation_key":"rest:GET:/v1/items","approval_revision":2}]}}`))
		default:
			t.Fatalf("unexpected query: %s", payload.Query)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-key")
	granted, err := client.GrantOperationAccess(GrantOperationAccessInput{
		TeamID: "ops", ServiceID: "billing", StableOperationKey: "rest:GET:/v1/items",
	})
	// Confirm grant decoding preserves changed=true and the created grant ID.
	if err != nil || !granted.Changed || granted.Grant.GrantID != "g-1" {
		t.Fatalf("GrantOperationAccess = (%#v, %v)", granted, err)
	}
	listed, err := client.ListOperationGrants(OperationGrantListFilter{TeamID: "ops", IncludeRevoked: true})
	// Confirm filtered list decoding returns the stubbed grant row.
	if err != nil || len(listed) != 1 || listed[0].GrantID != "g-1" {
		t.Fatalf("ListOperationGrants = (%#v, %v)", listed, err)
	}
	impacts, err := client.PreviewOperationGrantImpact("g-1")
	// Confirm impact preview preserves the promoted flag from Engine.
	if err != nil || len(impacts) != 1 || !impacts[0].Promoted {
		t.Fatalf("PreviewOperationGrantImpact = (%#v, %v)", impacts, err)
	}
	revoked, err := client.RevokeOperationAccess("g-1")
	// Confirm revoke decoding populates RevokedAt and reports changed=true.
	if err != nil || !revoked.Changed || revoked.Grant.RevokedAt == nil {
		t.Fatalf("RevokeOperationAccess = (%#v, %v)", revoked, err)
	}
	// Ensure each client helper issued exactly one GraphQL request.
	if len(seenQueries) != 4 {
		t.Fatalf("expected 4 GraphQL calls, got %d", len(seenQueries))
	}
}
