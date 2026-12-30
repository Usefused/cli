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

// TestExecutionGrantClientWorkflow verifies Engine GraphQL grant/approval reads alongside REST grant mutations,
// 201 vs 202 OIDC binding, minting, and control-plane grant catalog fetching.
func TestExecutionGrantClientWorkflow(t *testing.T) {
	grantID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	principalID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	providerID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	bindingID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	serviceID := uuid.MustParse("55555555-5555-4555-8555-555555555555")
	teamID := uuid.MustParse("66666666-6666-4666-8666-666666666666")
	changeReqID := uuid.MustParse("77777777-7777-4777-8777-777777777777")
	tokenID := uuid.MustParse("88888888-8888-4888-8888-888888888888")
	const mintedJWT = "eyJhbGciOiJFZERTQSIsInR5cCI6ImZ1c2VkLWV4ZWMrand0In0.eyJnaWQiOiIxMTExIn0.c2ln"

	bindMode := "created"
	var lastCreateBody map[string]any
	var lastBindBody map[string]any
	var lastDecisionBody map[string]any
	var lastMintBody map[string]any

	// grantJSON builds one complete store.ExecutionGrant wire fixture matching Engine's canonical JSON tags.
	grantJSON := func(rev string, status string) string {
		return `{"id":"` + grantID.String() + `","name":"checkout-backend","principal_id":"` + principalID.String() + `","grant_rev":` + rev + `,"owner_team_id":"` + teamID.String() + `","service_buckets":{"acme-billing":"` + providerID.String() + `"},"webhook_buckets":{},"allowed_operations":["acme-billing:getInvoice"],"version_pins":{},"allowed_events":[],"allowed_transports":["runtime","mcp"],"binding_mode":"dynamic","actor_mode":"optional","default_ttl_sec":600,"max_ttl_sec":900,"cap_ttl_to_subject_exp":true,"allow_static_tokens":false,"allow_developer_mint":true,"can_delegate":false,"approval_status":"` + status + `","scope_digest":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","oidc_bindings":[],"approvals":[],"created_at":"2026-12-29T00:00:00Z","updated_at":"2026-12-29T00:01:00Z"}`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// All control-plane grant endpoints must authenticate with x-api-key and never a bearer token.
		if r.Header.Get("x-api-key") != "fsk_grant_test" || r.Header.Get("Authorization") != "" {
			t.Fatalf("unexpected auth headers on %s %s: %#v", r.Method, r.URL.Path, r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		// Dispatch Engine GraphQL reads and REST /v1/grants mutations strictly using Engine's exact response envelopes.
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/engine/graphql":
			var gqlReq struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			// Decode GraphQL query and variables to verify the exact Engine GraphQL contract.
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				t.Fatalf("decode graphql request: %v", err)
			}
			switch {
			case strings.Contains(gqlReq.Query, "executionGrants"):
				_, _ = w.Write([]byte(`{"data":{"executionGrants":[` + grantJSON("1", "approved") + `]}}`))
			case strings.Contains(gqlReq.Query, "executionGrantApprovals(grant:"):
				// Verify the grant variable carries the exact grant ref.
				if gqlReq.Variables["grant"] != "checkout-backend" {
					t.Fatalf("unexpected executionGrantApprovals variables: %#v", gqlReq.Variables)
				}
				_, _ = w.Write([]byte(`{"data":{"executionGrantApprovals":{"grant_id":"` + grantID.String() + `","grant_name":"checkout-backend","approval_status":"pending_approval","grant_rev":1,"scope_digest":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","approvals":[{"id":"` + bindingID.String() + `","grant_id":"` + grantID.String() + `","service_id":"` + serviceID.String() + `","service_slug":"acme-billing","approving_team_id":"` + teamID.String() + `","approving_team_slug":"team-billing","scope_digest":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","status":"pending","created_at":"2026-12-29T00:00:00Z"}],"pending_change_request":{"id":"` + changeReqID.String() + `","grant_id":"` + grantID.String() + `","base_grant_rev":1,"status":"pending","approvals":[]}}}}`))
			case strings.Contains(gqlReq.Query, "executionGrant(ref:"):
				// Verify the ref variable carries the exact grant ref.
				if gqlReq.Variables["ref"] != "checkout-backend" {
					t.Fatalf("unexpected executionGrant variables: %#v", gqlReq.Variables)
				}
				_, _ = w.Write([]byte(`{"data":{"executionGrant":` + grantJSON("1", "approved") + `}}`))
			default:
				t.Fatalf("unexpected graphql query: %s", gqlReq.Query)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants":
			lastCreateBody = nil
			// Capture creation body to verify exact wire keys.
			if err := json.NewDecoder(r.Body).Decode(&lastCreateBody); err != nil {
				t.Fatalf("decode create grant: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"grant":` + grantJSON("1", "pending_approval") + `}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-backend/revoke":
			_, _ = w.Write([]byte(`{"grant":` + grantJSON("2", "revoked") + `}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/grants/checkout-backend":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-backend/oidc-bindings":
			lastBindBody = nil
			// Capture binding body to verify claim_rules and provider references.
			if err := json.NewDecoder(r.Body).Decode(&lastBindBody); err != nil {
				t.Fatalf("decode bind body: %v", err)
			}
			// Exercise both HTTP 201 {"binding":..., "grant":...} and HTTP 202 staged widening responses.
			if bindMode == "pending" {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"status":"pending_approval","staged":true,"change_request":{"id":"` + changeReqID.String() + `","grant_id":"` + grantID.String() + `","base_grant_rev":1,"status":"pending","approvals":[]},"grant":` + grantJSON("1", "approved") + `}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"binding":{"id":"` + bindingID.String() + `","grant_id":"` + grantID.String() + `","oidc_provider_id":"` + providerID.String() + `","provider_name":"github-actions","name":"gh-prod","claim_rules":[{"claim":"repository_owner_id","op":"eq","value":"12345"}],"actor_end_user_ref_claim":"sub","enabled":true,"created_at":"2026-12-29T00:00:00Z","updated_at":"2026-12-29T00:00:00Z"},"grant":` + grantJSON("2", "approved") + `}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/grants/checkout-backend/oidc-bindings/"+bindingID.String():
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-backend/approvals/acme-billing/approve":
			lastDecisionBody = nil
			// Capture approve decision body.
			if err := json.NewDecoder(r.Body).Decode(&lastDecisionBody); err != nil {
				t.Fatalf("decode approve body: %v", err)
			}
			_, _ = w.Write([]byte(`{"grant":` + grantJSON("2", "approved") + `,"change_request":{"id":"` + changeReqID.String() + `","grant_id":"` + grantID.String() + `","base_grant_rev":1,"status":"applied"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-backend/approvals/acme-billing/reject":
			lastDecisionBody = nil
			// Capture reject decision body.
			if err := json.NewDecoder(r.Body).Decode(&lastDecisionBody); err != nil {
				t.Fatalf("decode reject body: %v", err)
			}
			_, _ = w.Write([]byte(`{"grant":` + grantJSON("2", "rejected") + `}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-backend/approvals/acme-billing/revoke":
			lastDecisionBody = nil
			// Capture revoke decision body.
			if err := json.NewDecoder(r.Body).Decode(&lastDecisionBody); err != nil {
				t.Fatalf("decode revoke body: %v", err)
			}
			_, _ = w.Write([]byte(`{"grant":` + grantJSON("3", "revoked") + `}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-backend/mint":
			lastMintBody = nil
			// Capture mint narrowing body.
			if err := json.NewDecoder(r.Body).Decode(&lastMintBody); err != nil {
				t.Fatalf("decode mint body: %v", err)
			}
			_, _ = w.Write([]byte(`{"access_token":"` + mintedJWT + `","issued_token_type":"urn:fused:params:oauth:token-type:execution_token","token_type":"Bearer","expires_in":300,"expires_at":"2026-12-29T05:05:00Z","scope":"acme-billing:getInvoice","token_id":"` + tokenID.String() + `","grant_id":"` + grantID.String() + `","grant_rev":2,"principal_id":"` + principalID.String() + `","can_delegate":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/grants/checkout-backend/catalog":
			_, _ = w.Write([]byte(`{"schema_version":"1","transports":["runtime"],"operations":[{"operation":"acme-billing:getInvoice","kind":"service"}],"events":[]}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClientWithOptions(server.URL, "fsk_grant_test", ClientOptions{DisableProgress: true})
	ctx := context.Background()

	allowDev := true
	maxTTL := 900
	defaultTTL := 600
	created, err := client.CreateExecutionGrant(ctx, ExecutionGrantCreateRequest{
		Name:               "checkout-backend",
		OwnerTeamID:        "team-billing",
		DefaultBucket:      "prod-billing",
		Allow:              []string{"acme-billing:getInvoice"},
		ActorMode:          "optional",
		DefaultTTLSec:      &defaultTTL,
		MaxTTLSec:          &maxTTL,
		AllowDeveloperMint: &allowDev,
	})
	// Creation must decode the persisted Grant with its approval_status, revision, and allowed_operations.
	if err != nil || created.ID != grantID || created.ApprovalStatus != "pending_approval" || len(created.AllowedOperations) != 1 || created.AllowedOperations[0] != "acme-billing:getInvoice" {
		t.Fatalf("CreateExecutionGrant = %#v, err = %v", created, err)
	}
	// Verify wire keys match Engine's ExecutionGrantWriteRequest contract (slug uses default_bucket, not default_bucket_id).
	if lastCreateBody["owner_team_id"] != "team-billing" || lastCreateBody["default_bucket"] != "prod-billing" || lastCreateBody["allow_developer_mint"] != true {
		t.Fatalf("unexpected create body: %#v", lastCreateBody)
	}
	if _, hasID := lastCreateBody["default_bucket_id"]; hasID {
		t.Fatalf("slug bucket must not populate default_bucket_id: %#v", lastCreateBody)
	}

	// Verify UUID bucket selectors serialize cleanly into default_bucket_id without setting default_bucket.
	bucketUUID := uuid.MustParse("99999999-9999-4999-8999-999999999999")
	if _, err := client.CreateExecutionGrant(ctx, ExecutionGrantCreateRequest{
		Name:            "checkout-backend",
		DefaultBucketID: &bucketUUID,
		Allow:           []string{"acme-billing:getInvoice"},
	}); err != nil || lastCreateBody["default_bucket_id"] != bucketUUID.String() {
		t.Fatalf("UUID bucket create err=%v body=%#v", err, lastCreateBody)
	}
	if _, hasSlug := lastCreateBody["default_bucket"]; hasSlug {
		t.Fatalf("UUID bucket must not populate default_bucket: %#v", lastCreateBody)
	}

	grants, err := client.ListExecutionGrants(ctx)
	// List must unwrap the {"grants":[...]} array.
	if err != nil || len(grants) != 1 || grants[0].ID != grantID {
		t.Fatalf("ListExecutionGrants = %#v, err = %v", grants, err)
	}

	fetched, err := client.GetExecutionGrant(ctx, "checkout-backend")
	// Get must return the grant by name.
	if err != nil || fetched.PrincipalID != principalID {
		t.Fatalf("GetExecutionGrant = %#v, err = %v", fetched, err)
	}

	// 201 Created immediate OIDC binding attachment returning {"binding": ..., "grant": ...}.
	bindCreated, err := client.BindGrantOIDC(ctx, "checkout-backend", GrantOIDCBindingCreateRequest{
		Name:           "gh-prod",
		OIDCProviderID: "github-actions",
		ClaimRules:     []ClaimRule{{Claim: "repository_owner_id", Op: "eq", Value: "12345"}},
	})
	// Immediate 201 bind must return PendingApproval=false and decode both Binding (with provider_name) and updated Grant.
	if err != nil || bindCreated.PendingApproval || bindCreated.Binding == nil || bindCreated.Binding.ID != bindingID || bindCreated.Binding.ProviderName != "github-actions" || bindCreated.Grant == nil || bindCreated.Grant.GrantRev != 2 {
		t.Fatalf("BindGrantOIDC(201) = %#v, err = %v", bindCreated, err)
	}
	// Verify binding payload transmitted oidc_provider_id and claim_rules.
	if lastBindBody["oidc_provider_id"] != "github-actions" {
		t.Fatalf("unexpected bind body: %#v", lastBindBody)
	}

	// 202 Accepted staged widening approval on locked-service Grant.
	bindMode = "pending"
	bindPending, err := client.BindGrantOIDC(ctx, "checkout-backend", GrantOIDCBindingCreateRequest{
		Name:           "gh-staging",
		OIDCProviderID: "github-actions",
		ClaimRules:     []ClaimRule{{Claim: "repository_owner_id", Op: "eq", Value: "12345"}},
	})
	// Staged 202 bind must set PendingApproval=true, Staged=true, and decode ChangeRequest + Grant.
	if err != nil || !bindPending.PendingApproval || !bindPending.Staged || bindPending.Status != "pending_approval" || bindPending.ChangeRequest == nil || bindPending.ChangeRequest.ID != changeReqID || bindPending.Grant == nil {
		t.Fatalf("BindGrantOIDC(202) = %#v, err = %v", bindPending, err)
	}

	// Unbind OIDC binding via DELETE.
	if err := client.UnbindGrantOIDC(ctx, "checkout-backend", bindingID.String()); err != nil {
		t.Fatalf("UnbindGrantOIDC: %v", err)
	}

	// Inspect approvals and pending change request.
	approvals, err := client.GetGrantApprovals(ctx, "checkout-backend")
	// Approvals response must decode grant_id, approval_status, approvals, and pending_change_request.
	if err != nil || approvals.GrantID != grantID || len(approvals.Approvals) != 1 || approvals.PendingChangeRequest == nil || approvals.PendingChangeRequest.ID != changeReqID {
		t.Fatalf("GetGrantApprovals = %#v, err = %v", approvals, err)
	}

	// Approve service gate with reason + change_request_id.
	approved, err := client.ApproveGrantService(ctx, "checkout-backend", "acme-billing", GrantApprovalDecisionRequest{
		Reason:          "reviewed scope",
		ChangeRequestID: changeReqID.String(),
	})
	// Approve must return updated ExecutionGrant with bumped revision.
	if err != nil || approved.ApprovalStatus != "approved" || approved.GrantRev != 2 || lastDecisionBody["change_request_id"] != changeReqID.String() {
		t.Fatalf("ApproveGrantService = %#v, err = %v, body = %#v", approved, err, lastDecisionBody)
	}

	// Reject service gate.
	rejected, err := client.RejectGrantService(ctx, "checkout-backend", "acme-billing", GrantApprovalDecisionRequest{Reason: "too broad"})
	// Reject must return updated ExecutionGrant.
	if err != nil || rejected.ApprovalStatus != "rejected" || lastDecisionBody["reason"] != "too broad" {
		t.Fatalf("RejectGrantService = %#v, err = %v", rejected, err)
	}

	// Revoke service approval (instant kill).
	revokedApproval, err := client.RevokeGrantServiceApproval(ctx, "checkout-backend", "acme-billing", "incident")
	// Revoke approval must return revoked ExecutionGrant with bumped revision.
	if err != nil || revokedApproval.ApprovalStatus != "revoked" || revokedApproval.GrantRev != 3 {
		t.Fatalf("RevokeGrantServiceApproval = %#v, err = %v", revokedApproval, err)
	}

	// Mint short-lived dev JWT via POST /v1/grants/{id}/mint.
	expSec := int64(300)
	minted, err := client.MintGrantToken(ctx, "checkout-backend", GrantMintRequest{
		Allow:      []string{"acme-billing:getInvoice"},
		Transports: []string{"runtime"},
		ExpiresIn:  &expSec,
	})
	// Mint must decode the RFC 8693 response envelope with access_token and lineage metadata.
	if err != nil || minted.AccessToken != mintedJWT || minted.TokenType != "Bearer" || minted.ExpiresIn != 300 || minted.TokenID != tokenID {
		t.Fatalf("MintGrantToken = %#v, err = %v", minted, err)
	}
	// Verify narrowing fields were transmitted in POST /v1/grants/{id}/mint.
	if lastMintBody["expires_in"] != float64(300) {
		t.Fatalf("unexpected mint body: %#v", lastMintBody)
	}

	// Fetch grant-scoped catalog via GET /v1/grants/{id}/catalog.
	catalog, err := client.FetchGrantCatalog(ctx, "checkout-backend")
	// Grant catalog must decode identically to GET /v1/catalog.
	if err != nil || len(catalog.Operations) != 1 || catalog.Operations[0].Operation != "acme-billing:getInvoice" {
		t.Fatalf("FetchGrantCatalog = %#v, err = %v", catalog, err)
	}

	// Revoke entire grant and delete grant.
	revoked, err := client.RevokeExecutionGrant(ctx, "checkout-backend")
	// Revoke must return updated ExecutionGrant with revoked status.
	if err != nil || revoked.ApprovalStatus != "revoked" {
		t.Fatalf("RevokeExecutionGrant = %#v, err = %v", revoked, err)
	}
	// Delete must succeed on 200 OK.
	if err := client.DeleteExecutionGrant(ctx, "checkout-backend"); err != nil {
		t.Fatalf("DeleteExecutionGrant: %v", err)
	}
}

// TestExecutionGrantClientFailsClosed verifies local claim/TTL/path validation and malformed mint/202 rejection.
func TestExecutionGrantClientFailsClosed(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		// Return malformed contract fixtures for negative decoding tests.
		switch r.URL.Path {
		case "/bad-mint/v1/grants/dev/mint":
			_, _ = w.Write([]byte(`{"access_token":"bad\ntoken","token_type":"Bearer","expires_in":300,"token_id":"11111111-1111-4111-8111-111111111111","grant_id":"22222222-2222-4222-8222-222222222222","grant_rev":1,"principal_id":"33333333-3333-4333-8333-333333333333"}`))
		case "/bad-bind202/v1/grants/dev/oidc-bindings":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"pending_approval"}`))
		case "/bad-bind201/v1/grants/dev/oidc-bindings":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"binding":{"id":"11111111-1111-4111-8111-111111111111","oidc_provider_id":"22222222-2222-4222-8222-222222222222","name":"b1"}}`))
		case "/bad-grant-unwrapped/engine/graphql":
			_, _ = w.Write([]byte(`{"data":{"unrelated":true}}`))
		case "/missing-grant/engine/graphql":
			_, _ = w.Write([]byte(`{"data":{"executionGrant":null}}`))
		case "/bad-approvals/engine/graphql":
			_, _ = w.Write([]byte(`{"data":{"executionGrantApprovals":{"grant_id":"11111111-1111-4111-8111-111111111111","approval_status":"approved"}}}`))
		case "/redirect/engine/graphql":
			w.Header().Set("Location", "https://attacker.invalid/steal")
			w.WriteHeader(http.StatusFound)
		case "/reflect-gql/engine/graphql":
			_, _ = w.Write([]byte(`{"errors":[{"message":"denied fsk_key","extensions":{"code":"FORBIDDEN"}}]}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	client := NewClientWithOptions(server.URL, "fsk_key", ClientOptions{DisableProgress: true})
	ctx := context.Background()

	// Invalid claim rules must fail closed locally.
	badRules := []ClaimRule{
		{Op: "eq", Value: "x"}, // missing claim/path
		{Claim: "sub", Path: []string{"a"}, Op: "eq", Value: "x"}, // both claim and path
		{Claim: "sub", Op: "regex", Value: ".*"},                  // forbidden regex op
		{Claim: "sub", Op: "eq", Value: "  "},                     // blank value
		{Claim: "env", Op: "in", Values: nil},                     // empty in list
		{Claim: "sub", Op: "prefix", Value: 123},                  // non-string prefix
	}
	for _, rule := range badRules {
		// Reject each malformed claim predicate before dialing Engine.
		if err := ValidateClaimRule(rule); err == nil {
			t.Fatalf("ValidateClaimRule accepted invalid rule %#v", rule)
		}
	}

	// TTL inversion (default > max) and empty grant scopes must fail locally.
	defTTL := 1200
	maxTTL := 600
	if _, err := client.CreateExecutionGrant(ctx, ExecutionGrantCreateRequest{
		Name:          "dev",
		Allow:         []string{"svc:op"},
		DefaultTTLSec: &defTTL,
		MaxTTLSec:     &maxTTL,
	}); err == nil || !strings.Contains(err.Error(), "default_ttl_sec cannot exceed max_ttl_sec") {
		t.Fatalf("expected TTL inversion error, got %v", err)
	}
	if _, err := client.CreateExecutionGrant(ctx, ExecutionGrantCreateRequest{Name: "empty"}); err == nil {
		t.Fatal("CreateExecutionGrant accepted empty allow/events")
	}

	// Empty claim_rules on BindGrantOIDC must fail closed locally.
	if _, err := client.BindGrantOIDC(ctx, "dev", GrantOIDCBindingCreateRequest{
		Name:           "b1",
		OIDCProviderID: "github",
		ClaimRules:     nil,
	}); err == nil {
		t.Fatal("BindGrantOIDC accepted empty claim_rules")
	}

	// Path traversal and nil UUIDs must fail locally.
	if _, err := client.GetExecutionGrant(ctx, "../tokens"); err == nil {
		t.Fatal("GetExecutionGrant accepted path traversal")
	}
	if _, err := client.FetchGrantCatalog(ctx, uuid.Nil.String()); err == nil {
		t.Fatal("FetchGrantCatalog accepted nil UUID")
	}
	if _, err := client.ApproveGrantService(ctx, "dev", "svc", GrantApprovalDecisionRequest{ChangeRequestID: uuid.Nil.String()}); err == nil {
		t.Fatal("ApproveGrantService accepted nil change_request_id")
	}
	// Confirm local guards made zero HTTP calls.
	if requests != 0 {
		t.Fatalf("local validation made %d unexpected HTTP calls", requests)
	}

	// Malformed minted token (newline in access_token) must fail closed.
	badMint := NewClientWithOptions(server.URL+"/bad-mint", "fsk_key", ClientOptions{DisableProgress: true})
	if _, err := badMint.MintGrantToken(ctx, "dev", GrantMintRequest{}); err == nil {
		t.Fatal("MintGrantToken accepted control-character access_token")
	}

	// Malformed HTTP 202 lacking both change_request and grant must fail closed.
	badBind := NewClientWithOptions(server.URL+"/bad-bind202", "fsk_key", ClientOptions{DisableProgress: true})
	if _, err := badBind.BindGrantOIDC(ctx, "dev", GrantOIDCBindingCreateRequest{
		Name:           "b1",
		OIDCProviderID: "github",
		ClaimRules:     []ClaimRule{{Claim: "sub", Op: "eq", Value: "svc-a"}},
	}); err == nil {
		t.Fatal("BindGrantOIDC accepted empty 202 pending envelope")
	}

	// Malformed approvals response missing approvals array must fail closed.
	badApprovals := NewClientWithOptions(server.URL+"/bad-approvals", "fsk_key", ClientOptions{DisableProgress: true})
	if _, err := badApprovals.GetGrantApprovals(ctx, "dev"); err == nil {
		t.Fatal("GetGrantApprovals accepted response missing approvals array")
	}

	// Unrelated GraphQL data missing executionGrant fails closed as malformed, while explicit null maps to not_found.
	unwrappedGrant := NewClientWithOptions(server.URL+"/bad-grant-unwrapped", "fsk_key", ClientOptions{DisableProgress: true})
	if _, err := unwrappedGrant.GetExecutionGrant(ctx, "dev"); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("expected malformed error for missing executionGrant key, got %v", err)
	}
	missingGrant := NewClientWithOptions(server.URL+"/missing-grant", "fsk_key", ClientOptions{DisableProgress: true})
	if _, err := missingGrant.GetExecutionGrant(ctx, "dev"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not-found error for GraphQL null executionGrant, got %v", err)
	}

	// HTTP 201 bind responses missing the updated grant object must fail closed.
	badBind201 := NewClientWithOptions(server.URL+"/bad-bind201", "fsk_key", ClientOptions{DisableProgress: true})
	if _, err := badBind201.BindGrantOIDC(ctx, "dev", GrantOIDCBindingCreateRequest{
		Name:           "b1",
		OIDCProviderID: "github",
		ClaimRules:     []ClaimRule{{Claim: "sub", Op: "eq", Value: "svc-a"}},
	}); err == nil {
		t.Fatal("BindGrantOIDC accepted 201 response missing grant object")
	}

	// GraphQL reads must reject HTTP redirects fail-closed and scrub reflected x-api-key values from resolver diagnostics.
	redirClient := NewClientWithOptions(server.URL+"/redirect", "fsk_key", ClientOptions{DisableProgress: true})
	if _, err := redirClient.ListExecutionGrants(ctx); err == nil {
		t.Fatal("ListExecutionGrants accepted HTTP redirect")
	}
	reflectClient := NewClientWithOptions(server.URL+"/reflect-gql", "fsk_key", ClientOptions{DisableProgress: true})
	if _, err := reflectClient.GetExecutionGrant(ctx, "dev"); err == nil || strings.Contains(err.Error(), "fsk_key") {
		t.Fatalf("GetExecutionGrant leaked x-api-key in GraphQL error: %v", err)
	}
}

// TestGrantConfigPlanApplyAndUnifiedApprovals verifies POST /grant-config/{plan,apply} (200 & 202) and unified /v1/grants/{id}/approvals/{action} routing.
func TestGrantConfigPlanApplyAndUnifiedApprovals(t *testing.T) {
	grantID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	principalID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	changeReqID := uuid.MustParse("77777777-7777-4777-8777-777777777777")
	const apiKey = "fsk_grant_cfg_secret"

	grantJSON := `{"id":"` + grantID.String() + `","name":"checkout","principal_id":"` + principalID.String() + `","grant_rev":2,"service_buckets":{},"webhook_buckets":{},"allowed_operations":["acme-billing:getInvoice"],"version_pins":{},"allowed_events":[],"allowed_transports":["runtime"],"binding_mode":"dynamic","actor_mode":"none","default_ttl_sec":600,"max_ttl_sec":900,"cap_ttl_to_subject_exp":true,"allow_static_tokens":false,"allow_developer_mint":true,"can_delegate":false,"approval_status":"approved","scope_digest":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","oidc_bindings":[],"approvals":[],"created_at":"2026-12-29T00:00:00Z","updated_at":"2026-12-29T00:01:00Z"}`

	applyMode := "applied"
	var lastPlanBody map[string]any
	var lastApplyBody map[string]any
	var lastUnifiedApprovalPath string
	var lastUnifiedApprovalBody map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Dispatch declarative grant config and unified approval endpoints strictly.
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/grant-config/plan":
			lastPlanBody = nil
			if err := json.NewDecoder(r.Body).Decode(&lastPlanBody); err != nil {
				t.Fatalf("decode grant plan: %v", err)
			}
			_, _ = w.Write([]byte(`{"plan_id":"plan-grant-1","plan_revision":1,"config_key":"grant:checkout","source_hash":"sha256:abc","action":"stage_widening","requires_approval_teams":["team-billing"],"changes":["add allow acme-billing:refundInvoice"],"warnings":["widening requires owning-team approval"]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/grant-config/apply":
			lastApplyBody = nil
			if err := json.NewDecoder(r.Body).Decode(&lastApplyBody); err != nil {
				t.Fatalf("decode grant apply: %v", err)
			}
			// Exercise both HTTP 200 immediate apply and HTTP 202 staged widening approval.
			if applyMode == "staged" {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"status":"pending_approval","staged":true,"change_request":{"id":"` + changeReqID.String() + `","grant_id":"` + grantID.String() + `","base_grant_rev":2,"status":"pending"},"grant":` + grantJSON + `}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"applied","grant":` + grantJSON + `}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/grants/checkout/approvals/"):
			lastUnifiedApprovalPath = r.URL.Path
			lastUnifiedApprovalBody = nil
			if err := json.NewDecoder(r.Body).Decode(&lastUnifiedApprovalBody); err != nil {
				t.Fatalf("decode approval decision: %v", err)
			}
			_, _ = w.Write([]byte(`{"grant":` + grantJSON + `}`))
		case r.URL.Path == "/redirect/grant-config/plan":
			http.Redirect(w, r, "https://attacker.invalid/steal", http.StatusFound)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClientWithOptions(server.URL, apiKey, ClientOptions{DisableProgress: true})
	ctx := context.Background()

	// 1. PlanGrantConfig sends strict {"config_key", "config"} envelope and decodes action, changes, and approving teams.
	planResp, err := client.PlanGrantConfig(ctx, GrantConfigPlanRequest{
		ConfigKey: "grant:checkout",
		Config:    json.RawMessage(`{"apiVersion":"fused/v1","kind":"grant","name":"checkout","allow":["acme-billing:getInvoice"]}`),
	})
	if err != nil || planResp.PlanID != "plan-grant-1" || planResp.PlanRevision != 1 || lastPlanBody["config_key"] != "grant:checkout" {
		t.Fatalf("PlanGrantConfig = %#v, err = %v, body = %#v", planResp, err, lastPlanBody)
	}
	// Verify Engine's top-level grant plan diff fields decode without requiring a nested summary map.
	if planResp.Action != "stage_widening" || len(planResp.RequiresApprovalTeams) != 1 || planResp.RequiresApprovalTeams[0] != "team-billing" || len(planResp.Changes) != 1 || len(planResp.Warnings) != 1 {
		t.Fatalf("PlanGrantConfig diff fields missing: %#v", planResp)
	}

	// 2. ApplyGrantConfig handles 200 OK applied.
	applied, err := client.ApplyGrantConfig(ctx, GrantConfigApplyRequest{
		PlanID:       "plan-grant-1",
		PlanRevision: 1,
		SourceHash:   "sha256:abc",
	})
	if err != nil || applied.Status != "applied" || applied.PendingApproval || applied.Grant == nil || applied.Grant.ID != grantID || lastApplyBody["plan_revision"] != float64(1) {
		t.Fatalf("ApplyGrantConfig(200) = %#v, err = %v", applied, err)
	}

	// 3. ApplyGrantConfig handles 202 Accepted staged widening cleanly.
	applyMode = "staged"
	staged, err := client.ApplyGrantConfig(ctx, GrantConfigApplyRequest{
		PlanID:       "plan-grant-1",
		PlanRevision: 1,
		SourceHash:   "sha256:abc",
	})
	if err != nil || !staged.PendingApproval || !staged.Staged || staged.ChangeRequest == nil || staged.ChangeRequest.ID != changeReqID {
		t.Fatalf("ApplyGrantConfig(202) = %#v, err = %v", staged, err)
	}

	// 4. Unified approval routing: omitting --service or passing --app/--team uses POST /v1/grants/{id}/approvals/{action}.
	if _, err := client.ApproveGrant(ctx, "checkout", GrantApprovalDecisionRequest{App: "billing-ops", Team: "team-billing", Reason: "ok"}); err != nil {
		t.Fatalf("ApproveGrant unified: %v", err)
	}
	if lastUnifiedApprovalPath != "/v1/grants/checkout/approvals/approve" || lastUnifiedApprovalBody["app"] != "billing-ops" || lastUnifiedApprovalBody["team"] != "team-billing" {
		t.Fatalf("unexpected unified approve route/body: %s %#v", lastUnifiedApprovalPath, lastUnifiedApprovalBody)
	}

	// 5. Passing only a plain Service routes directly to the per-service endpoint.
	if _, err := client.RevokeGrantApproval(ctx, "checkout", GrantApprovalDecisionRequest{Service: "acme-billing", Reason: "incident"}); err != nil {
		t.Fatalf("RevokeGrantApproval per-service: %v", err)
	}
	if lastUnifiedApprovalPath != "/v1/grants/checkout/approvals/acme-billing/revoke" {
		t.Fatalf("expected per-service route, got %s", lastUnifiedApprovalPath)
	}

	// 5b. Passing a provider-qualified @provider/slug service ref routes via the unified JSON body instead of a URL path segment.
	if _, err := client.ApproveGrant(ctx, "checkout", GrantApprovalDecisionRequest{Service: "@acme/billing", Reason: "scoped ok"}); err != nil {
		t.Fatalf("ApproveGrant scoped service: %v", err)
	}
	if lastUnifiedApprovalPath != "/v1/grants/checkout/approvals/approve" || lastUnifiedApprovalBody["service"] != "@acme/billing" {
		t.Fatalf("expected unified body route for @provider/slug, got %s %#v", lastUnifiedApprovalPath, lastUnifiedApprovalBody)
	}

	// 5c. Unsafe slash-bearing service refs must still fail closed locally.
	for _, badSvc := range []string{"foo/bar", "../grants", "@acme/a/b", "@/billing", "@acme/", "@acme/.."} {
		// Every non-canonical slash-bearing service reference must be rejected before dialing Engine.
		if _, err := client.ApproveGrant(ctx, "checkout", GrantApprovalDecisionRequest{Service: badSvc}); err == nil {
			t.Fatalf("ApproveGrant accepted unsafe service ref %q", badSvc)
		}
	}

	// 6. Redirect on /grant-config/plan must fail closed without leaking x-api-key.
	redirectClient := NewClientWithOptions(server.URL+"/redirect", apiKey, ClientOptions{DisableProgress: true})
	if _, err := redirectClient.PlanGrantConfig(ctx, GrantConfigPlanRequest{Config: json.RawMessage(`{"kind":"grant"}`)}); err == nil || strings.Contains(err.Error(), apiKey) {
		t.Fatalf("expected secret-free redirect failure, got %v", err)
	}
}

// TestGrantApprovalsDecodesCapabilityAppGates verifies GetGrantApprovals decodes app_family_id/app_slug gates with nil ServiceID.
func TestGrantApprovalsDecodesCapabilityAppGates(t *testing.T) {
	grantID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	gateID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	appFamilyID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	teamID := uuid.MustParse("44444444-4444-4444-8444-444444444444")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Approvals reads must use Engine GraphQL.
		if r.Method != http.MethodPost || r.URL.Path != "/engine/graphql" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"executionGrantApprovals":{"grant_id":"` + grantID.String() + `","approval_status":"pending_approval","approvals":[{"id":"` + gateID.String() + `","grant_id":"` + grantID.String() + `","app_family_id":"` + appFamilyID.String() + `","app_slug":"billing-ops","approving_team_id":"` + teamID.String() + `","approving_team_slug":"team-billing","scope_digest":"abc","status":"pending","created_at":"2026-12-29T00:00:00Z"}]}}}`))
	}))
	defer server.Close()

	client := NewClientWithOptions(server.URL, "fsk_key", ClientOptions{DisableProgress: true})
	resp, err := client.GetGrantApprovals(context.Background(), "checkout")
	// Capability App approval gates must decode cleanly with nil ServiceID and populated AppFamilyID/AppSlug.
	if err != nil || len(resp.Approvals) != 1 {
		t.Fatalf("GetGrantApprovals = %#v, err = %v", resp, err)
	}
	gate := resp.Approvals[0]
	if gate.ServiceID != nil || gate.AppFamilyID == nil || *gate.AppFamilyID != appFamilyID || gate.AppSlug != "billing-ops" {
		t.Fatalf("unexpected Capability App approval gate: %#v", gate)
	}
}
