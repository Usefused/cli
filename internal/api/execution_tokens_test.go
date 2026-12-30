package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestGrantStaticTokensAndRevoke verifies POST /v1/grants/{grant}/tokens, Engine GraphQL executionGrantTokens reads, and DELETE /v1/tokens/{id} wire contracts.
func TestGrantStaticTokensAndRevoke(t *testing.T) {
	tokenID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	grantID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	principalID := uuid.MustParse("33333333-3333-4333-8333-333333333333")

	var issueBody map[string]any
	var revoked bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Control-plane static token routes must authenticate with x-api-key.
		if r.Header.Get("x-api-key") != "fsk_control_test" {
			t.Fatalf("missing x-api-key on %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		// Dispatch REST mutations and Engine GraphQL reads strictly.
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-backend/tokens":
			// Decode raw JSON to verify exact Engine wire keys.
			if err := json.NewDecoder(r.Body).Decode(&issueBody); err != nil {
				t.Fatalf("decode issue body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"` + tokenID.String() + `","name":"break-glass-1","grant_id":"` + grantID.String() + `","principal_id":"` + principalID.String() + `","service_buckets":{},"webhook_buckets":{},"allow":["acme-billing:getInvoice"],"version_pins":{},"events":["github:push"],"transports":["runtime"],"binding_mode":"dynamic","can_delegate":true,"rate_limit_rpm":60,"concurrency_limit":4,"created_at":"2026-12-29T10:00:00Z","token":"fused-tok-static-secret"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/engine/graphql":
			var gqlReq struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			// Verify GraphQL static token query includes grant variable and include_revoked/include_expired flags.
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				t.Fatalf("decode graphql request: %v", err)
			}
			if !strings.Contains(gqlReq.Query, "executionGrantTokens(") ||
				!strings.Contains(gqlReq.Query, "include_revoked: true") ||
				!strings.Contains(gqlReq.Query, "include_expired: true") ||
				gqlReq.Variables["grant"] != "checkout-backend" {
				t.Fatalf("unexpected executionGrantTokens graphql query: %s vars=%#v", gqlReq.Query, gqlReq.Variables)
			}
			_, _ = w.Write([]byte(`{"data":{"executionGrantTokens":[{"id":"` + tokenID.String() + `","name":"break-glass-1","grant_id":"` + grantID.String() + `","grant_rev":2,"service_buckets":{},"webhook_buckets":{},"allowed_operations":["acme-billing:getInvoice"],"version_pins":{},"allowed_events":[],"allowed_transports":["runtime"],"binding_mode":"dynamic","can_delegate":true,"created_at":"2026-12-29T10:00:00Z"}]}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/tokens/"+tokenID.String():
			revoked = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClientWithOptions(server.URL+"/", "fsk_control_test", ClientOptions{DisableProgress: true})
	ctx := context.Background()
	canDelegate := true
	rpm := 60
	conc := 4
	expSec := int64(3600)

	issued, err := client.IssueGrantStaticToken(ctx, "checkout-backend", GrantStaticTokenIssueRequest{
		Name:             "break-glass-1",
		Allow:            []string{"acme-billing:getInvoice"},
		Events:           []string{"github:push"},
		Transports:       []string{"runtime"},
		CanDelegate:      &canDelegate,
		RateLimitRPM:     &rpm,
		ConcurrencyLimit: &conc,
		ExpiresIn:        &expSec,
	})
	// Issuance must return the durable ID and one-time secret token.
	if err != nil || issued.ID != tokenID || issued.Token != "fused-tok-static-secret" || !issued.CanDelegate {
		t.Fatalf("IssueGrantStaticToken = %#v, err = %v", issued, err)
	}
	if issueBody["name"] != "break-glass-1" || issueBody["can_delegate"] != true || issueBody["expires_in"] != float64(3600) {
		t.Fatalf("unexpected static token issue body: %#v", issueBody)
	}

	listed, err := client.ListGrantStaticTokens(ctx, "checkout-backend")
	// Listing must decode the GraphQL executionGrantTokens array with grant_id intact and zero plaintext secret.
	if err != nil || len(listed) != 1 || listed[0].ID != tokenID || listed[0].Token != "" || len(listed[0].Allow) != 1 {
		t.Fatalf("ListGrantStaticTokens = %#v, err = %v", listed, err)
	}

	// Revocation must call DELETE /v1/tokens/{id} and accept 204 No Content.
	if err := client.RevokeExecutionToken(tokenID.String()); err != nil || !revoked {
		t.Fatalf("RevokeExecutionToken err = %v, revoked = %v", err, revoked)
	}
}

// TestExecutionTokenClientFailsClosedAndNeverLeaksSecrets verifies negative security invariants across GraphQL token reads and REST mutations.
func TestExecutionTokenClientFailsClosedAndNeverLeaksSecrets(t *testing.T) {
	const controlSecret = "fsk_control_secret_do_not_leak"
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		// Switch on path prefix so one local server tests redirects, echoing errors, and malformed responses.
		switch r.URL.Path {
		case "/redirect/engine/graphql", "/redirect/v1/grants/dev/tokens":
			http.Redirect(w, r, "https://attacker.invalid/steal", http.StatusTemporaryRedirect)
		case "/echo-control/v1/grants/dev/tokens", "/echo-control/engine/graphql":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"denied","message":"rejected ` + controlSecret + `"}}`))
		case "/bad-list/engine/graphql":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"unrelated":true}}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	client := NewClientWithOptions(server.URL, controlSecret, ClientOptions{DisableProgress: true})
	ctx := context.Background()

	// Invalid IDs and path traversal refs must fail locally without making any HTTP request.
	for _, badID := range []string{"", "not-a-uuid", "../tokens", uuid.Nil.String()} {
		// Reject malformed IDs locally before issuing DELETE.
		if err := client.RevokeExecutionToken(badID); err == nil {
			t.Fatalf("RevokeExecutionToken accepted invalid ID %q", badID)
		}
	}
	// Invalid grant refs and non-positive limits must fail locally before dialing Engine.
	if _, err := client.ListGrantStaticTokens(ctx, "../grants"); err == nil {
		t.Fatal("ListGrantStaticTokens accepted traversal ref")
	}
	zero := int64(0)
	if _, err := client.IssueGrantStaticToken(ctx, "dev", GrantStaticTokenIssueRequest{ExpiresIn: &zero}); err == nil {
		t.Fatal("IssueGrantStaticToken accepted non-positive expires_in")
	}
	// Confirm none of the local validation failures dialed the test server.
	if requests != 0 {
		t.Fatalf("expected 0 HTTP requests for local validation failures, got %d", requests)
	}

	// Redirects must fail closed on both GraphQL token reads and REST static token routes.
	redirectClient := NewClientWithOptions(server.URL+"/redirect", controlSecret, ClientOptions{DisableProgress: true})
	if _, err := redirectClient.ListGrantStaticTokens(ctx, "dev"); err == nil || strings.Contains(err.Error(), controlSecret) {
		t.Fatalf("redirect list static tokens err = %v", err)
	}
	if _, err := redirectClient.IssueGrantStaticToken(ctx, "dev", GrantStaticTokenIssueRequest{Name: "s1"}); err == nil || strings.Contains(err.Error(), controlSecret) {
		t.Fatalf("redirect issue static token err = %v", err)
	}

	// Reflected control-plane secrets must be scrubbed from every structured APIError field.
	echoControlClient := NewClientWithOptions(server.URL+"/echo-control", controlSecret, ClientOptions{DisableProgress: true})
	if _, err := echoControlClient.IssueGrantStaticToken(ctx, "dev", GrantStaticTokenIssueRequest{Name: "s1"}); err == nil || strings.Contains(err.Error(), controlSecret) {
		t.Fatalf("static token error leaked x-api-key: %v", err)
	}
	if _, err := echoControlClient.ListGrantStaticTokens(ctx, "dev"); err == nil || strings.Contains(err.Error(), controlSecret) {
		t.Fatalf("graphql list static token error leaked x-api-key: %v", err)
	}

	// Unrelated GraphQL data payloads missing executionGrantTokens must fail closed.
	badListClient := NewClientWithOptions(server.URL+"/bad-list", controlSecret, ClientOptions{DisableProgress: true})
	if _, err := badListClient.ListGrantStaticTokens(ctx, "dev"); err == nil {
		t.Fatal("ListGrantStaticTokens accepted GraphQL payload missing executionGrantTokens")
	}
}

// TestListGrantStaticTokensDecodesAllSavedConfigFields verifies ExecutionTokenSummary decodes every non-secret saved config field returned by Engine GraphQL.
func TestListGrantStaticTokensDecodesAllSavedConfigFields(t *testing.T) {
	tokenID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	parentID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	grantID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	serviceID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	connID := uuid.MustParse("55555555-5555-4555-8555-555555555555")
	resourceID := uuid.MustParse("66666666-6666-4666-8666-666666666666")
	bucketID := uuid.MustParse("77777777-7777-4777-8777-777777777777")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Enforce the Engine GraphQL static token query path, operation, and include flags.
		if r.Method != http.MethodPost || r.URL.Path != "/engine/graphql" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var gqlReq struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
			t.Fatalf("decode graphql request: %v", err)
		}
		if !strings.Contains(gqlReq.Query, "executionGrantTokens(") ||
			!strings.Contains(gqlReq.Query, "include_revoked: true") ||
			!strings.Contains(gqlReq.Query, "include_expired: true") ||
			gqlReq.Variables["grant"] != "checkout-backend" {
			t.Fatalf("unexpected graphql query/variables: %s %#v", gqlReq.Query, gqlReq.Variables)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"executionGrantTokens":[{` +
			`"id":"` + tokenID.String() + `",` +
			`"name":"break-glass-ops",` +
			`"grant_id":"` + grantID.String() + `",` +
			`"grant_rev":4,` +
			`"parent_token_id":"` + parentID.String() + `",` +
			`"default_bucket_id":"` + bucketID.String() + `",` +
			`"service_buckets":{"acme-billing":"` + bucketID.String() + `"},` +
			`"webhook_buckets":{},` +
			`"allowed_operations":["acme-billing:getInvoice","billing-ops:refund"],` +
			`"allowed_events":["github:push"],` +
			`"allowed_transports":["runtime","mcp"],` +
			`"version_pins":{"acme-billing":"1.0.0"},` +
			`"binding_mode":"fixed",` +
			`"bindings":[{"service_id":"` + serviceID.String() + `","auth_name":"oauth2","auth_connection_id":"` + connID.String() + `","resource_id":"` + resourceID.String() + `"}],` +
			`"can_delegate":true,` +
			`"max_child_ttl_sec":300,` +
			`"rate_limit_rpm":90,` +
			`"concurrency_limit":6,` +
			`"expires_at":"2026-12-30T10:00:00Z",` +
			`"created_at":"2026-12-29T10:00:00Z",` +
			`"last_used_at":"2026-12-29T12:00:00Z",` +
			`"revoked_at":"2026-12-29T13:00:00Z"` +
			`}]}}`))
	}))
	defer server.Close()

	client := NewClientWithOptions(server.URL, "fsk_control_test", ClientOptions{DisableProgress: true})
	tokens, err := client.ListGrantStaticTokens(context.Background(), "checkout-backend")
	// Listing must succeed with the single decoded summary record.
	if err != nil || len(tokens) != 1 {
		t.Fatalf("ListGrantStaticTokens = %#v, err = %v", tokens, err)
	}
	got := tokens[0]
	// Every saved non-secret scope, binding, limit, lineage, and lifecycle timestamp field must decode accurately.
	if got.ID != tokenID ||
		got.Name != "break-glass-ops" ||
		got.GrantID == nil || *got.GrantID != grantID ||
		got.GrantRev == nil || *got.GrantRev != 4 ||
		got.ParentTokenID == nil || *got.ParentTokenID != parentID ||
		got.DefaultBucketID == nil || *got.DefaultBucketID != bucketID ||
		len(got.Allow) != 2 || got.Allow[0] != "acme-billing:getInvoice" || got.Allow[1] != "billing-ops:refund" ||
		len(got.Events) != 1 || got.Events[0] != "github:push" ||
		len(got.Transports) != 2 || got.Transports[0] != "runtime" || got.Transports[1] != "mcp" ||
		got.VersionPins["acme-billing"] != "1.0.0" ||
		got.BindingMode != "fixed" ||
		len(got.Bindings) != 1 || got.Bindings[0].ServiceID != serviceID || got.Bindings[0].AuthConnectionID != connID || got.Bindings[0].ResourceID == nil || *got.Bindings[0].ResourceID != resourceID ||
		!got.CanDelegate ||
		got.MaxChildTTLSec == nil || *got.MaxChildTTLSec != 300 ||
		got.RateLimitRPM == nil || *got.RateLimitRPM != 90 ||
		got.ConcurrencyLimit == nil || *got.ConcurrencyLimit != 6 ||
		got.ExpiresAt == nil || got.LastUsedAt == nil || got.RevokedAt == nil || got.CreatedAt.IsZero() {
		t.Fatalf("incomplete ExecutionTokenSummary decode: %#v", got)
	}
}
