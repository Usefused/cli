package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestOperationGrantGraphQLClient verifies grant, revoke, list, and impact GraphQL client methods against /engine/graphql.
func TestOperationGrantGraphQLClient(t *testing.T) {
	var seenQueries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every operation grant call must target Engine's native /engine/graphql endpoint with x-api-key.
		if r.URL.Path != "/engine/graphql" || r.Header.Get("x-api-key") != "test-key" {
			t.Fatalf("unexpected request %s %s key=%q", r.Method, r.URL.Path, r.Header.Get("x-api-key"))
		}
		var payload struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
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
			// Optional unset filters must be omitted so GraphQL receives null rather than empty strings.
			if _, hasSubject := payload.Variables["subjectId"]; hasSubject {
				t.Fatalf("unset subjectId should be omitted, got %#v", payload.Variables)
			}
			_, _ = w.Write([]byte(`{"data":{"operationGrants":[{"grant_id":"g-1","account_id":"a-1","team_id":"t-1","service_id":"s-1","stable_operation_key":"rest:GET:/v1/items","created_revision":2,"created_by_subject_id":"u-1","created_at":"2026-01-01T00:00:00Z"}]}}`))
		case strings.Contains(payload.Query, "operationGrantImpact"):
			// Reject retired approval_revision selections and require Engine's discriminated target fields.
			if strings.Contains(payload.Query, "approval_revision") {
				t.Fatalf("operationGrantImpact must not select retired approval_revision: %s", payload.Query)
			}
			for _, field := range []string{"target_kind", "target_id", "execution_grant_id", "app_id", "app_family_id"} {
				// Every discriminated target field on Engine's OperationGrantImpact type must be selected.
				if !strings.Contains(payload.Query, field) {
					t.Fatalf("operationGrantImpact query missing field %q: %s", field, payload.Query)
				}
			}
			_, _ = w.Write([]byte(`{"data":{"operationGrantImpact":[{"target_kind":"execution_grant","target_id":"eg-1","execution_grant_id":"eg-1","app_id":null,"app_family_id":null,"canonical_name":"billing-worker","display_name":"billing-worker","kind":"execution_grant","version":"","status":"active","promoted":true,"entry_id":"","operation_id":"op_1","service_id":"s-1","stable_operation_key":"rest:GET:/v1/items"},{"target_kind":"capability_app","target_id":"app-1","execution_grant_id":null,"app_id":"app-1","app_family_id":"fam-1","canonical_name":"billing","display_name":"Billing","kind":"unified_app","version":"1.0.0","status":"active","promoted":true,"entry_id":"list","operation_id":"op_1","service_id":"s-1","stable_operation_key":"rest:GET:/v1/items"}]}}`))
		default:
			t.Fatalf("unexpected query: %s", payload.Query)
		}
	}))
	defer server.Close()

	ctx := context.Background()
	client := NewClient(server.URL, "test-key")
	granted, err := client.GrantOperationAccess(ctx, GrantOperationAccessInput{
		TeamID: "ops", ServiceID: "billing", StableOperationKey: "rest:GET:/v1/items",
	})
	// Confirm grant decoding preserves changed=true and the created grant ID.
	if err != nil || !granted.Changed || granted.Grant.GrantID != "g-1" {
		t.Fatalf("GrantOperationAccess = (%#v, %v)", granted, err)
	}
	listed, err := client.ListOperationGrants(ctx, OperationGrantListFilter{TeamID: "ops", IncludeRevoked: true})
	// Confirm filtered list decoding returns the stubbed grant row.
	if err != nil || len(listed) != 1 || listed[0].GrantID != "g-1" {
		t.Fatalf("ListOperationGrants = (%#v, %v)", listed, err)
	}
	impacts, err := client.PreviewOperationGrantImpact(ctx, "g-1")
	// Confirm impact preview decodes both Execution Grant and Capability App rows with accurate nullable IDs.
	if err != nil || len(impacts) != 2 {
		t.Fatalf("PreviewOperationGrantImpact = (%#v, %v)", impacts, err)
	}
	// Execution Grant rows populate execution_grant_id while keeping app_id and app_family_id nil.
	if impacts[0].TargetKind != "execution_grant" || impacts[0].TargetID != "eg-1" || impacts[0].ExecutionGrantID == nil || *impacts[0].ExecutionGrantID != "eg-1" || impacts[0].AppID != nil || impacts[0].AppFamilyID != nil {
		t.Fatalf("unexpected execution_grant impact row: %#v", impacts[0])
	}
	// Capability App rows populate app_id and app_family_id while keeping execution_grant_id nil.
	if impacts[1].TargetKind != "capability_app" || impacts[1].TargetID != "app-1" || impacts[1].ExecutionGrantID != nil || impacts[1].AppID == nil || *impacts[1].AppID != "app-1" || impacts[1].AppFamilyID == nil || *impacts[1].AppFamilyID != "fam-1" || !impacts[1].Promoted {
		t.Fatalf("unexpected capability_app impact row: %#v", impacts[1])
	}
	revoked, err := client.RevokeOperationAccess(ctx, "g-1")
	// Confirm revoke decoding populates RevokedAt and reports changed=true.
	if err != nil || !revoked.Changed || revoked.Grant.RevokedAt == nil {
		t.Fatalf("RevokeOperationAccess = (%#v, %v)", revoked, err)
	}
	// Ensure each client helper issued exactly one GraphQL request.
	if len(seenQueries) != 4 {
		t.Fatalf("expected 4 GraphQL calls, got %d", len(seenQueries))
	}
}

// TestOperationGrantGraphQLBlocksRedirectsAndScrubsCredentials verifies fail-closed redirect blocking and API-key scrubbing.
func TestOperationGrantGraphQLBlocksRedirectsAndScrubsCredentials(t *testing.T) {
	const secretKey = "fsk_live_super_secret_operation_grant_key"
	redirectHits := 0
	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits++
		http.Redirect(w, r, "https://attacker.invalid/steal", http.StatusFound)
	}))
	defer redirectServer.Close()

	client := NewClient(redirectServer.URL, secretKey)
	_, err := client.ListOperationGrants(context.Background(), OperationGrantListFilter{TeamID: "ops"})
	// 3xx redirects must fail closed without following and must never leak the API key.
	if err == nil || redirectHits != 1 || strings.Contains(err.Error(), secretKey) {
		t.Fatalf("redirect test err=%v hits=%d (must fail closed without leaking key)", err, redirectHits)
	}

	reflectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errors":[{"message":"denied for credential ` + secretKey + `"}]}`))
	}))
	defer reflectServer.Close()

	reflectClient := NewClient(reflectServer.URL, secretKey)
	_, err = reflectClient.RevokeOperationAccess(context.Background(), "g-1")
	// GraphQL errors reflecting the control key must be scrubbed before reaching callers.
	if err == nil || strings.Contains(err.Error(), secretKey) {
		t.Fatalf("expected scrubbed GraphQL error, got %v", err)
	}

	// Local validation must reject missing principal/grant IDs before contacting the network.
	if _, err := reflectClient.GrantOperationAccess(context.Background(), GrantOperationAccessInput{ServiceID: "s", StableOperationKey: "k"}); err == nil {
		t.Fatal("expected GrantOperationAccess without team or subject to fail locally")
	}
	if _, err := reflectClient.PreviewOperationGrantImpact(context.Background(), "  "); err == nil {
		t.Fatal("expected PreviewOperationGrantImpact with blank ID to fail locally")
	}
	if _, err := reflectClient.RevokeOperationAccess(context.Background(), ""); err == nil {
		t.Fatal("expected RevokeOperationAccess with blank ID to fail locally")
	}
}
