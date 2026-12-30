package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestFetchRuntimeCatalogNormalizesSnakeAndCamelCase verifies GET /v1/catalog decoding and Bearer-only auth.
func TestFetchRuntimeCatalogNormalizesSnakeAndCamelCase(t *testing.T) {
	const token = "fused-tok-catalog-secret"
	cases := []struct {
		name string
		body string
	}{
		{
			name: "snake_case",
			body: `{
				"schema_version": "1",
				"transports": ["runtime", "mcp"],
				"operations": [
					{
						"operation": "acme-billing:getInvoice",
						"kind": "service",
						"target": "acme-billing",
						"version": "1.0.0",
						"description": "Fetch one invoice",
						"idempotency": "on",
						"input_schema": {"type": "object", "properties": {"invoiceId": {"type": "string"}}, "required": ["invoiceId"]},
						"output_schema": {"type": "object", "properties": {"id": {"type": "string"}}},
						"input_optional": false
					}
				],
				"events": [
					{
						"event": "github/repo-a:push",
						"service": "github",
						"webhook_name": "repo-a",
						"description": "Push event",
						"payload_schema": {"type": "object"}
					}
				]
			}`,
		},
		{
			name: "camelCase",
			body: `{
				"schemaVersion": "1",
				"transports": ["runtime", "mcp"],
				"operations": [
					{
						"operation": "acme-billing:getInvoice",
						"kind": "service",
						"target": "acme-billing",
						"version": "1.0.0",
						"description": "Fetch one invoice",
						"idempotency": "on",
						"inputSchema": {"type": "object", "properties": {"invoiceId": {"type": "string"}}, "required": ["invoiceId"]},
						"outputSchema": {"type": "object", "properties": {"id": {"type": "string"}}},
						"inputOptional": false
					}
				],
				"events": [
					{
						"event": "github/repo-a:push",
						"service": "github",
						"webhookName": "repo-a",
						"description": "Push event",
						"payloadSchema": {"type": "object"}
					}
				]
			}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Catalog endpoint must use GET /v1/catalog strictly.
				if r.Method != http.MethodGet || r.URL.Path != "/v1/catalog" {
					t.Fatalf("unexpected catalog request %s %s", r.Method, r.URL.Path)
				}
				// Catalog endpoint must authenticate with Authorization: Bearer <token>.
				if r.Header.Get("Authorization") != "Bearer "+token {
					t.Fatalf("Authorization = %q, want Bearer token", r.Header.Get("Authorization"))
				}
				// Control-plane API keys must never be sent on runtime catalog calls.
				if r.Header.Get("x-api-key") != "" || r.Header.Get("X-API-Key") != "" || r.Header.Get(RegistryTargetHeader) != "" {
					t.Fatalf("control-plane headers leaked onto catalog request: %#v", r.Header)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			client := NewClientWithOptions(server.URL, "fsk_must_not_be_sent", ClientOptions{DisableProgress: true})
			client.RegistryTarget = "local"

			catalog, err := client.FetchRuntimeCatalog(token)
			// Valid catalog responses must succeed without decoding errors.
			if err != nil {
				t.Fatalf("FetchRuntimeCatalog: %v", err)
			}
			// Top-level schema version, operations, events, and transports must decode identically.
			if catalog.SchemaVersion != "1" || len(catalog.Operations) != 1 || len(catalog.Events) != 1 || len(catalog.Transports) != 2 {
				t.Fatalf("unexpected catalog summary: %#v", catalog)
			}
			op := catalog.Operations[0]
			// Operation schemas and optionality must normalize identically across snake_case and camelCase.
			if op.Operation != "acme-billing:getInvoice" || op.Kind != "service" || op.InputOptional == nil || *op.InputOptional || op.InputSchema == nil || op.OutputSchema == nil {
				t.Fatalf("unexpected operation descriptor: %#v", op)
			}
			ev := catalog.Events[0]
			// Event metadata and payload schema must normalize identically across snake_case and camelCase.
			if ev.Event != "github/repo-a:push" || ev.WebhookName != "repo-a" || ev.PayloadSchema == nil {
				t.Fatalf("unexpected event descriptor: %#v", ev)
			}
		})
	}
}

// TestFetchRuntimeCatalogFailsClosedOnMalformedAndErrorResponses verifies fail-closed catalog invariants.
func TestFetchRuntimeCatalogFailsClosedOnMalformedAndErrorResponses(t *testing.T) {
	malformedBodies := []struct {
		name string
		body string
	}{
		{name: "missing operations", body: `{"events":[]}`},
		{name: "non-array operations", body: `{"operations":"invalid"}`},
		{name: "missing operation key", body: `{"operations":[{"kind":"service"}]}`},
		{name: "missing operation kind", body: `{"operations":[{"operation":"svc:op"}]}`},
		{name: "non-array events", body: `{"operations":[],"events":"bad"}`},
		{name: "missing event key", body: `{"operations":[],"events":[{"service":"github"}]}`},
		{name: "unknown transport", body: `{"operations":[],"transports":["grpc"]}`},
		{name: "non-object input schema", body: `{"operations":[{"operation":"svc:op","kind":"service","input_schema":"bad"}]}`},
	}

	for _, tc := range malformedBodies {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			client := NewClientWithOptions(server.URL, "", ClientOptions{DisableProgress: true})
			// Every malformed catalog payload must fail closed rather than generating partial types.
			if _, err := client.FetchRuntimeCatalog("fused-tok-valid"); err == nil {
				t.Fatalf("expected error for malformed catalog %q", tc.name)
			}
		})
	}

	// Redirects and non-2xx responses echoing the bearer token must fail safely without secret leakage.
	secretToken := "fused-tok-never-echo-me"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Alternate between redirect and echoing HTTP 401 based on route prefix.
		if strings.HasPrefix(r.URL.Path, "/redir") {
			http.Redirect(w, r, "https://other.invalid/v1/catalog", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"invalid_execution_token","message":"bad token ` + secretToken + `"}}`))
	}))
	defer server.Close()

	// Redirect must fail closed without leaking token or target.
	redirClient := NewClientWithOptions(server.URL+"/redir", "", ClientOptions{DisableProgress: true})
	if _, err := redirClient.FetchRuntimeCatalog(secretToken); err == nil || strings.Contains(err.Error(), secretToken) {
		t.Fatalf("redirect should fail without leaking token: %v", err)
	}

	// Non-2xx failure must fail closed and scrub token plaintext from the returned error.
	errClient := NewClientWithOptions(server.URL, "", ClientOptions{DisableProgress: true})
	if _, err := errClient.FetchRuntimeCatalog(secretToken); err == nil || strings.Contains(err.Error(), secretToken) {
		t.Fatalf("HTTP 401 should fail without leaking token: %v", err)
	}

	// Invalid local bearer token must fail before any network request without echoing itself.
	if _, err := errClient.FetchRuntimeCatalog("bad token\nwith newline"); err == nil || strings.Contains(err.Error(), "bad token") {
		t.Fatalf("malformed local token should fail without reflection: %v", err)
	}
}
