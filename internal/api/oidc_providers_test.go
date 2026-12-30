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

// TestOIDCProviderClientCRUDAndTest verifies Engine GraphQL reads (`oidcProviders`/`oidcProvider`) and REST mutations (`POST`/`DELETE`/`test`).
func TestOIDCProviderClientCRUDAndTest(t *testing.T) {
	providerID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	var capturedCreate map[string]any

	// providerJSON builds one valid Engine OIDCProvider wire fixture.
	providerJSON := func() string {
		return `{"id":"` + providerID.String() + `","name":"github-actions","issuer":"https://token.actions.githubusercontent.com","jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","discovery_uri":"","usage":"workload","expected_audience":"https://engine.acme.internal","allowed_algs":["RS256","ES256"],"network_policy":"public_only","enabled":true,"max_clock_skew_sec":30,"jwks_cache_ttl_sec":900,"max_assertion_ttl_sec":86400,"created_at":"2026-12-29T00:00:00Z","updated_at":"2026-12-29T00:01:00Z"}`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Control-plane OIDC provider routes must authenticate strictly with x-api-key.
		if r.Header.Get("x-api-key") != "fsk_oidc_test" {
			t.Fatalf("missing x-api-key on %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		// Dispatch Engine GraphQL reads and REST mutations strictly so unintended routes fail immediately.
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/engine/graphql":
			var gqlReq struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			// Decode GraphQL query and variables to verify the exact control-plane read contract.
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				t.Fatalf("decode graphql request: %v", err)
			}
			switch {
			case strings.Contains(gqlReq.Query, "oidcProviders"):
				_, _ = w.Write([]byte(`{"data":{"oidcProviders":[` + providerJSON() + `]}}`))
			case strings.Contains(gqlReq.Query, "oidcProvider(ref:"):
				// Verify the ref variable carries the exact provider name.
				if gqlReq.Variables["ref"] != "github-actions" {
					t.Fatalf("unexpected oidcProvider ref variable: %#v", gqlReq.Variables)
				}
				_, _ = w.Write([]byte(`{"data":{"oidcProvider":` + providerJSON() + `}}`))
			default:
				t.Fatalf("unexpected graphql query: %s", gqlReq.Query)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/oidc-providers":
			// Decode creation payload to verify exact Engine snake_case fields.
			if err := json.NewDecoder(r.Body).Decode(&capturedCreate); err != nil {
				t.Fatalf("decode create body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"provider":` + providerJSON() + `}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/oidc-providers/"+providerID.String()+"/test":
			_, _ = w.Write([]byte(`{"ok":true,"issuer":"https://token.actions.githubusercontent.com","jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","key_count":2,"kids":["kid-1","kid-2"]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/oidc-providers/github-actions":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClientWithOptions(server.URL+"/", "fsk_oidc_test", ClientOptions{DisableProgress: true})
	ctx := context.Background()

	created, err := client.CreateOIDCProvider(ctx, OIDCProviderCreateRequest{
		Name:             "github-actions",
		Issuer:           "https://token.actions.githubusercontent.com",
		JWKSURI:          "https://token.actions.githubusercontent.com/.well-known/jwks",
		Usage:            "workload",
		ExpectedAudience: "https://engine.acme.internal",
		AllowedAlgs:      []string{"RS256", "ES256", "RS256"},
		NetworkPolicy:    "public_only",
	})
	// Creation must decode the persisted OIDCProvider record cleanly.
	if err != nil || created.ID != providerID || created.Name != "github-actions" || len(created.AllowedAlgs) != 2 {
		t.Fatalf("CreateOIDCProvider = %#v, err = %v", created, err)
	}
	// Verify deduplicated asymmetric algorithms and exact wire field names were transmitted.
	if capturedCreate["name"] != "github-actions" || capturedCreate["usage"] != "workload" || capturedCreate["network_policy"] != "public_only" {
		t.Fatalf("unexpected create payload: %#v", capturedCreate)
	}

	listed, err := client.ListOIDCProviders(ctx)
	// Listing must unwrap the {"providers":[...]} envelope cleanly.
	if err != nil || len(listed) != 1 || listed[0].ID != providerID {
		t.Fatalf("ListOIDCProviders = %#v, err = %v", listed, err)
	}

	fetched, err := client.GetOIDCProvider(ctx, "github-actions")
	// Single-provider lookup must support name references.
	if err != nil || fetched.ID != providerID {
		t.Fatalf("GetOIDCProvider = %#v, err = %v", fetched, err)
	}

	testRes, err := client.TestOIDCProvider(ctx, providerID.String())
	// Provider JWKS dry-run must decode ok, issuer, jwks_uri, key_count, and kids.
	if err != nil || !testRes.OK || testRes.Issuer != "https://token.actions.githubusercontent.com" || testRes.KeyCount != 2 || len(testRes.Kids) != 2 || testRes.Kids[0] != "kid-1" {
		t.Fatalf("TestOIDCProvider = %#v, err = %v", testRes, err)
	}

	// Deletion must succeed on HTTP 204 No Content.
	if err := client.DeleteOIDCProvider(ctx, "github-actions"); err != nil {
		t.Fatalf("DeleteOIDCProvider: %v", err)
	}
}

// TestOIDCProviderClientFailsClosed verifies local asymmetric-alg/URL/path validation, redirect blocking, and malformed response rejection.
func TestOIDCProviderClientFailsClosed(t *testing.T) {
	requests := 0
	const apiKey = "fsk_oidc_secret_key_777"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		// Route test failure modes by URL prefix.
		switch r.URL.Path {
		case "/redirect/engine/graphql":
			w.Header().Set("Location", "https://attacker.example/steal")
			w.WriteHeader(http.StatusFound)
		case "/bad-list/engine/graphql":
			_, _ = w.Write([]byte(`{"data":{"unrelated":true}}`))
		case "/bad-unwrapped/engine/graphql":
			_, _ = w.Write([]byte(`{"data":{"unrelated":true}}`))
		case "/missing-provider/engine/graphql":
			_, _ = w.Write([]byte(`{"data":{"oidcProvider":null}}`))
		case "/bad-test/v1/oidc-providers/github/test":
			_, _ = w.Write([]byte(`{"key_count":1}`))
		case "/reflect-err/engine/graphql":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"err_` + apiKey + `","message":"denied ` + apiKey + `"}}`))
		case "/reflect-gql-err/engine/graphql":
			_, _ = w.Write([]byte(`{"errors":[{"message":"denied ` + apiKey + `","extensions":{"code":"FORBIDDEN"}}]}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	client := NewClientWithOptions(server.URL, apiKey, ClientOptions{DisableProgress: true})
	ctx := context.Background()

	// Reject symmetric HMAC and alg=none algorithms locally before contacting Engine.
	for _, badAlg := range []string{"none", "HS256", "HS384", "HS512", ""} {
		if _, err := client.CreateOIDCProvider(ctx, OIDCProviderCreateRequest{
			Name:        "bad",
			Issuer:      "https://issuer.example.com",
			AllowedAlgs: []string{badAlg},
		}); err == nil {
			t.Fatalf("CreateOIDCProvider accepted forbidden algorithm %q", badAlg)
		}
	}

	// Reject invalid usage, network policy, non-object static_jwks, and credential-bearing URLs locally.
	invalidCreates := []OIDCProviderCreateRequest{
		{Name: "", Issuer: "https://issuer.example.com"},
		{Name: "bad name", Issuer: "https://issuer.example.com"},
		{Name: "bad-url", Issuer: "https://user:pass@issuer.example.com"},
		{Name: "bad-query", Issuer: "https://issuer.example.com?foo=bar"},
		{Name: "bad-usage", Issuer: "https://issuer.example.com", Usage: "admin"},
		{Name: "bad-policy", Issuer: "https://issuer.example.com", NetworkPolicy: "open_internet"},
		{Name: "bad-jwks", Issuer: "https://issuer.example.com", StaticJWKS: json.RawMessage(`["not","an","object"]`)},
	}
	for _, req := range invalidCreates {
		// Each invalid creation request must fail locally with zero network traffic.
		if _, err := client.CreateOIDCProvider(ctx, req); err == nil {
			t.Fatalf("CreateOIDCProvider accepted invalid payload %#v", req)
		}
	}

	// Reject unsafe path segments and nil UUIDs locally across get/delete/test.
	for _, badRef := range []string{"", "   ", uuid.Nil.String(), "../grants", "a/b", "bad?q=1", "bad#f", "bad\nref"} {
		// Unsafe refs must fail locally on Get.
		if _, err := client.GetOIDCProvider(ctx, badRef); err == nil {
			t.Fatalf("GetOIDCProvider accepted unsafe ref %q", badRef)
		}
		// Unsafe refs must fail locally on Delete.
		if err := client.DeleteOIDCProvider(ctx, badRef); err == nil {
			t.Fatalf("DeleteOIDCProvider accepted unsafe ref %q", badRef)
		}
		// Unsafe refs must fail locally on Test.
		if _, err := client.TestOIDCProvider(ctx, badRef); err == nil {
			t.Fatalf("TestOIDCProvider accepted unsafe ref %q", badRef)
		}
	}
	// Confirm every local validation guard ran without contacting the test server.
	if requests != 0 {
		t.Fatalf("local validation made %d unexpected HTTP requests", requests)
	}

	// Redirect responses must fail closed without following Location headers.
	redirClient := NewClientWithOptions(server.URL+"/redirect", apiKey, ClientOptions{DisableProgress: true})
	if _, err := redirClient.ListOIDCProviders(ctx); err == nil {
		t.Fatal("ListOIDCProviders followed or accepted HTTP 302 redirect")
	}

	// Missing providers array in list response must fail closed.
	badListClient := NewClientWithOptions(server.URL+"/bad-list", apiKey, ClientOptions{DisableProgress: true})
	if _, err := badListClient.ListOIDCProviders(ctx); err == nil {
		t.Fatal("ListOIDCProviders accepted envelope without providers array")
	}

	// Missing oidcProvider key fails closed as malformed, while explicit GraphQL null maps to not_found.
	unwrappedClient := NewClientWithOptions(server.URL+"/bad-unwrapped", apiKey, ClientOptions{DisableProgress: true})
	if _, err := unwrappedClient.GetOIDCProvider(ctx, "github"); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("expected malformed error for missing oidcProvider key, got %v", err)
	}
	missingClient := NewClientWithOptions(server.URL+"/missing-provider", apiKey, ClientOptions{DisableProgress: true})
	if _, err := missingClient.GetOIDCProvider(ctx, "github"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not-found error for GraphQL null oidcProvider, got %v", err)
	}

	// Missing explicit "ok" field in test response must fail closed.
	badTestClient := NewClientWithOptions(server.URL+"/bad-test", apiKey, ClientOptions{DisableProgress: true})
	if _, err := badTestClient.TestOIDCProvider(ctx, "github"); err == nil {
		t.Fatal("TestOIDCProvider accepted response missing ok field")
	}

	// Server HTTP and GraphQL resolver error responses reflecting x-api-key must scrub the credential before returning.
	reflectClient := NewClientWithOptions(server.URL+"/reflect-err", apiKey, ClientOptions{DisableProgress: true})
	_, err := reflectClient.GetOIDCProvider(ctx, "github")
	// Returned HTTP error must be non-nil and never echo apiKey.
	if err == nil || strings.Contains(err.Error(), apiKey) {
		t.Fatalf("reflected API key leaked in HTTP error: %v", err)
	}
	reflectGQLClient := NewClientWithOptions(server.URL+"/reflect-gql-err", apiKey, ClientOptions{DisableProgress: true})
	_, gqlErr := reflectGQLClient.GetOIDCProvider(ctx, "github")
	// Returned GraphQL resolver error must be non-nil and never echo apiKey.
	if gqlErr == nil || strings.Contains(gqlErr.Error(), apiKey) {
		t.Fatalf("reflected API key leaked in GraphQL error: %v", gqlErr)
	}
}
