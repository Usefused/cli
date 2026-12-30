package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/api"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// installTestSpanExporter registers an in-memory OTEL span exporter for the duration of one test.
func installTestSpanExporter(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
	})
	return exporter
}

// spanTextWithAttributes flattens span names, span attributes, event names, and event attributes for secret-leakage checks.
func spanTextWithAttributes(spans tracetest.SpanStubs) string {
	var builder strings.Builder
	for _, span := range spans {
		builder.WriteString(span.Name)
		for _, attr := range span.Attributes {
			builder.WriteString(string(attr.Key))
			builder.WriteString(attr.Value.Emit())
		}
		for _, event := range span.Events {
			builder.WriteString(event.Name)
			for _, attr := range event.Attributes {
				builder.WriteString(string(attr.Key))
				builder.WriteString(attr.Value.Emit())
			}
		}
	}
	return builder.String()
}

// TestGrantProviderCLIWorkflowAndPresets exercises `grant provider add/list/get/test/delete`
// including `--preset github-actions` and `--preset gcp`, file loading, flag resets, and OTEL secrecy.
func TestGrantProviderCLIWorkflowAndPresets(t *testing.T) {
	providerID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	const secretCAPEM = "-----BEGIN CERTIFICATE-----\nMIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAtestca\n-----END CERTIFICATE-----"
	const secretStaticJWKS = `{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"airgap-kid-9","x":"11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo"}]}`

	var lastCreate map[string]any
	// providerFixture builds one valid Engine OIDCProvider wire JSON document.
	providerFixture := func(name, issuer, usage, policy string) string {
		if issuer == "" {
			issuer = "https://oidc.acme.internal"
		}
		if usage == "" {
			usage = "workload"
		}
		if policy == "" {
			policy = "public_only"
		}
		return `{"id":"` + providerID.String() + `","name":"` + name + `","issuer":"` + issuer + `","jwks_uri":"` + issuer + `/jwks","discovery_uri":"","usage":"` + usage + `","expected_audience":"https://engine.acme.internal","allowed_algs":["RS256","EdDSA"],"network_policy":"` + policy + `","enabled":true,"max_clock_skew_sec":30,"jwks_cache_ttl_sec":900,"max_assertion_ttl_sec":86400,"created_at":"2026-12-29T00:00:00Z","updated_at":"2026-12-29T00:01:00Z"}`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Dispatch Engine GraphQL reads and REST /v1/oidc-providers mutations strictly.
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/engine/graphql":
			var gqlReq struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			// Decode GraphQL query and variables to serve the exact provider read operation.
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				t.Fatalf("decode provider graphql: %v", err)
			}
			switch {
			case strings.Contains(gqlReq.Query, "oidcProviders"):
				_, _ = w.Write([]byte(`{"data":{"oidcProviders":[` + providerFixture("k8s-prod", "", "workload", "pinned_ca_private") + `]}}`))
			case strings.Contains(gqlReq.Query, "oidcProvider(ref:"):
				_, _ = w.Write([]byte(`{"data":{"oidcProvider":` + providerFixture("k8s-prod", "", "workload", "pinned_ca_private") + `}}`))
			default:
				t.Fatalf("unexpected provider graphql query: %s", gqlReq.Query)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/oidc-providers":
			lastCreate = nil
			// Decode creation payload to verify presets, CA PEM, static JWKS, and flag resets.
			if err := json.NewDecoder(r.Body).Decode(&lastCreate); err != nil {
				t.Fatalf("decode create provider: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			name, _ := lastCreate["name"].(string)
			issuer, _ := lastCreate["issuer"].(string)
			usage, _ := lastCreate["usage"].(string)
			policy, _ := lastCreate["network_policy"].(string)
			_, _ = w.Write([]byte(`{"provider":` + providerFixture(name, issuer, usage, policy) + `}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/oidc-providers/k8s-prod/test":
			_, _ = w.Write([]byte(`{"ok":true,"issuer":"https://oidc.acme.internal","jwks_uri":"https://oidc.acme.internal/jwks","key_count":2,"kids":["kid-a","kid-b"]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/oidc-providers/k8s-prod":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	exporter := installTestSpanExporter(t)
	workDir := t.TempDir()
	caPath := filepath.Join(workDir, "ca.pem")
	jwksPath := filepath.Join(workDir, "jwks.json")
	// Write local test CA bundle and static JWKS files inside the temp workDir.
	if err := os.WriteFile(caPath, []byte(secretCAPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jwksPath, []byte(secretStaticJWKS), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Add GitHub Actions provider using --preset github-actions (auto-fills issuer + usage=workload).
	ghJSON := runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "provider", "add", "github-actions", "--preset", "github-actions", "--json",
	})
	if !strings.Contains(ghJSON, "token.actions.githubusercontent.com") || lastCreate["issuer"] != "https://token.actions.githubusercontent.com" || lastCreate["usage"] != "workload" {
		t.Fatalf("github-actions preset failed: body=%#v out=%q", lastCreate, ghJSON)
	}

	// 2. Add GCP provider using --preset gcp (auto-fills issuer + usage=workload).
	gcpJSON := runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "provider", "add", "gcp", "--preset", "gcp", "--json",
	})
	if !strings.Contains(gcpJSON, "accounts.google.com") || lastCreate["issuer"] != "https://accounts.google.com" || lastCreate["usage"] != "workload" {
		t.Fatalf("gcp preset failed: body=%#v out=%q", lastCreate, gcpJSON)
	}

	// 3. Add pinned_ca_private provider with --ca-bundle-file.
	createJSON := runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "provider", "add", "k8s-prod",
		"--issuer", "https://oidc.acme.internal",
		"--jwks-uri", "https://oidc.acme.internal/jwks",
		"--usage", "workload",
		"--audience", "https://engine.acme.internal",
		"--alg", "RS256,EdDSA",
		"--network-policy", "pinned_ca_private",
		"--ca-bundle-file", caPath,
		"--json",
	})
	var created api.OIDCProvider
	// JSON output must decode cleanly into OIDCProvider with the persisted UUID.
	if err := json.Unmarshal([]byte(createJSON), &created); err != nil || created.ID != providerID {
		t.Fatalf("grant provider add JSON = %q, err = %v", createJSON, err)
	}
	if lastCreate["ca_bundle_pem"] != secretCAPEM || lastCreate["network_policy"] != "pinned_ca_private" {
		t.Fatalf("unexpected pinned_ca_private payload: %#v", lastCreate)
	}

	// 4. Subsequent static_jwks add in human mode must reset earlier --ca-bundle-file and --json flags.
	createHuman := runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "provider", "add", "airgap-idp",
		"--issuer", "https://oidc.acme.internal",
		"--network-policy", "static_jwks",
		"--static-jwks-file", jwksPath,
	})
	if !strings.Contains(createHuman, "airgap-idp") || strings.Contains(createHuman, "airgap-kid-9") {
		t.Fatalf("unexpected human add output: %q", createHuman)
	}
	if _, leaked := lastCreate["ca_bundle_pem"]; leaked {
		t.Fatalf("stale ca_bundle_pem leaked into second add: %#v", lastCreate)
	}
	if _, hasStatic := lastCreate["static_jwks"]; !hasStatic {
		t.Fatalf("static_jwks missing from second add payload: %#v", lastCreate)
	}

	// 5. List, get, test, and delete in JSON and human modes.
	listJSON := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "provider", "list", "--json"})
	if !strings.Contains(listJSON, `"name":"k8s-prod"`) {
		t.Fatalf("grant provider list JSON = %q", listJSON)
	}
	listTable := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "provider", "list"})
	if !strings.Contains(listTable, "NETWORK_POLICY") || !strings.Contains(listTable, "k8s-prod") {
		t.Fatalf("grant provider list table = %q", listTable)
	}
	getHuman := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "provider", "get", "k8s-prod"})
	if !strings.Contains(getHuman, "issuer:") || !strings.Contains(getHuman, "RS256,EdDSA") {
		t.Fatalf("grant provider get human = %q", getHuman)
	}
	testJSON := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "provider", "test", "k8s-prod", "--json"})
	if !strings.Contains(testJSON, `"ok":true`) || !strings.Contains(testJSON, `"key_count":2`) {
		t.Fatalf("grant provider test JSON = %q", testJSON)
	}
	testHuman := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "provider", "test", "k8s-prod"})
	if !strings.Contains(testHuman, "kid-a,kid-b") {
		t.Fatalf("grant provider test human = %q", testHuman)
	}
	deleteJSON := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "provider", "delete", "k8s-prod", "--json"})
	if !strings.Contains(deleteJSON, `"status":"deleted"`) {
		t.Fatalf("grant provider delete JSON = %q", deleteJSON)
	}
	deleteHuman := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "provider", "delete", "k8s-prod"})
	if !strings.Contains(deleteHuman, "OIDC provider k8s-prod deleted.") {
		t.Fatalf("grant provider delete human = %q", deleteHuman)
	}

	// Only mutations (4 adds + 2 deletes = 6) must emit applied-change events.
	spans := exporter.GetSpans()
	if got := countAppliedChangeEvents(spans); got != 6 {
		t.Fatalf("applied change event count = %d, want 6", got)
	}
	// OTEL spans must never capture CA PEMs, static JWKS keys, issuer URLs, or provider names.
	telemetry := spanTextWithAttributes(spans)
	for _, secret := range []string{"BEGIN CERTIFICATE", "airgap-kid-9", "oidc.acme.internal", "k8s-prod"} {
		if strings.Contains(telemetry, secret) {
			t.Fatalf("OTEL spans leaked %q: %q", secret, telemetry)
		}
	}
}

// TestGrantProviderCLILocalValidationFailsClosed confirms bad flags, unknown presets, and forbidden algorithms fail locally.
func TestGrantProviderCLILocalValidationFailsClosed(t *testing.T) {
	workDir := t.TempDir()
	badJWKSPath := filepath.Join(workDir, "bad-jwks.json")
	if err := os.WriteFile(badJWKSPath, []byte(`["not-an-object"]`), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing issuer and preset", args: []string{"grant", "provider", "add", "gh"}, want: "--issuer is required"},
		{name: "unsupported preset", args: []string{"grant", "provider", "add", "aws", "--preset", "aws"}, want: "unsupported --preset"},
		{name: "blank issuer", args: []string{"grant", "provider", "add", "gh", "--issuer", "   "}, want: "--issuer cannot be empty"},
		{name: "forbidden HS256 alg", args: []string{"grant", "provider", "add", "gh", "--issuer", "https://issuer.example", "--alg", "HS256"}, want: "only asymmetric algorithms"},
		{name: "forbidden none alg", args: []string{"grant", "provider", "add", "gh", "--issuer", "https://issuer.example", "--alg", "none"}, want: "only asymmetric algorithms"},
		{name: "invalid usage", args: []string{"grant", "provider", "add", "gh", "--issuer", "https://issuer.example", "--usage", "root"}, want: "unsupported OIDC provider usage"},
		{name: "pinned ca missing bundle", args: []string{"grant", "provider", "add", "k8s", "--issuer", "https://k8s.local", "--network-policy", "pinned_ca_private"}, want: "--ca-bundle-file is required"},
		{name: "static jwks missing file", args: []string{"grant", "provider", "add", "air", "--issuer", "https://k8s.local", "--network-policy", "static_jwks"}, want: "--static-jwks-file is required"},
		{name: "static jwks non-object", args: []string{"grant", "provider", "add", "air", "--issuer", "https://k8s.local", "--network-policy", "static_jwks", "--static-jwks-file", badJWKSPath}, want: "valid JSON object"},
		{name: "get path traversal", args: []string{"grant", "provider", "get", "../grants"}, want: "valid name or non-nil UUID"},
		{name: "delete nil uuid", args: []string{"grant", "provider", "delete", uuid.Nil.String()}, want: "cannot be the nil UUID"},
		{name: "test blank ref", args: []string{"grant", "provider", "test", "  "}, want: "provider-name-or-id is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := runCommandInDirExpectError(t, workDir, "http://127.0.0.1:1", tc.args)
			// Every local validation rejection must surface an actionable message without dialing Engine.
			if !strings.Contains(msg, tc.want) {
				t.Fatalf("args %v error = %q, want substring %q", tc.args, msg, tc.want)
			}
		})
	}
}

// TestGrantCLIWorkflowAndUnifiedApprovals exercises grant lifecycle, bind-oidc 201 & 202,
// per-service AND unified (--app/--team/omitted) approvals, and verifies flag resets and OTEL secrecy.
func TestGrantCLIWorkflowAndUnifiedApprovals(t *testing.T) {
	grantID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	principalID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	providerID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	bindingID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	serviceID := uuid.MustParse("55555555-5555-4555-8555-555555555555")
	appFamilyID := uuid.MustParse("88888888-8888-4888-8888-888888888888")
	teamID := uuid.MustParse("66666666-6666-4666-8666-666666666666")
	changeReqID := uuid.MustParse("77777777-7777-4777-8777-777777777777")
	const secretClaimVal = "org-secret-998877=abc"
	const secretReason = "ticket-INC-9001-confidential"

	bindMode := "created"
	var lastCreate map[string]any
	var lastBind map[string]any
	var lastApprovePath string
	var lastApprove map[string]any
	var lastRevokeApproval map[string]any

	// grantFixture constructs one valid store.ExecutionGrant JSON payload matching Engine's real wire schema.
	grantFixture := func(rev, status string) string {
		return `{"id":"` + grantID.String() + `","name":"checkout-backend","principal_id":"` + principalID.String() + `","grant_rev":` + rev + `,"owner_team_id":"` + teamID.String() + `","service_buckets":{"acme-billing":"` + providerID.String() + `"},"webhook_buckets":{},"allowed_operations":["acme-billing:getInvoice"],"version_pins":{},"allowed_events":["github:push"],"allowed_transports":["runtime","mcp"],"binding_mode":"dynamic","actor_mode":"required","default_ttl_sec":600,"max_ttl_sec":900,"cap_ttl_to_subject_exp":true,"allow_static_tokens":false,"allow_developer_mint":true,"can_delegate":true,"rate_limit_rpm":120,"concurrency_limit":8,"approval_status":"` + status + `","scope_digest":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","oidc_bindings":[],"approvals":[],"created_at":"2026-12-29T00:00:00Z","updated_at":"2026-12-29T00:01:00Z"}`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Dispatch Engine GraphQL reads and REST /v1/grants mutations strictly.
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/engine/graphql":
			var gqlReq struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			// Decode GraphQL query to serve exact grant and approval reads.
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				t.Fatalf("decode grant graphql: %v", err)
			}
			switch {
			case strings.Contains(gqlReq.Query, "executionGrants"):
				_, _ = w.Write([]byte(`{"data":{"executionGrants":[` + grantFixture("1", "approved") + `]}}`))
			case strings.Contains(gqlReq.Query, "executionGrantApprovals(grant:"):
				_, _ = w.Write([]byte(`{"data":{"executionGrantApprovals":{"grant_id":"` + grantID.String() + `","grant_name":"checkout-backend","approval_status":"pending_approval","grant_rev":1,"scope_digest":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","approvals":[{"id":"` + bindingID.String() + `","grant_id":"` + grantID.String() + `","service_id":"` + serviceID.String() + `","service_slug":"acme-billing","approving_team_id":"` + teamID.String() + `","approving_team_slug":"team-billing","approving_team_name":"Billing Team","scope_digest":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","status":"pending","created_at":"2026-12-29T00:00:00Z"},{"id":"` + providerID.String() + `","grant_id":"` + grantID.String() + `","app_family_id":"` + appFamilyID.String() + `","app_slug":"billing-ops","approving_team_id":"` + teamID.String() + `","approving_team_slug":"team-billing","approving_team_name":"Billing Team","scope_digest":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","status":"pending","created_at":"2026-12-29T00:00:00Z"}],"pending_change_request":{"id":"` + changeReqID.String() + `","grant_id":"` + grantID.String() + `","base_grant_rev":1,"status":"pending","approvals":[]}}}}`))
			case strings.Contains(gqlReq.Query, "executionGrant(ref:"):
				_, _ = w.Write([]byte(`{"data":{"executionGrant":` + grantFixture("1", "approved") + `}}`))
			default:
				t.Fatalf("unexpected grant graphql query: %s", gqlReq.Query)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants":
			lastCreate = nil
			if err := json.NewDecoder(r.Body).Decode(&lastCreate); err != nil {
				t.Fatalf("decode create grant: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"grant":` + grantFixture("1", "pending_approval") + `}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-backend/oidc-bindings":
			lastBind = nil
			if err := json.NewDecoder(r.Body).Decode(&lastBind); err != nil {
				t.Fatalf("decode bind-oidc: %v", err)
			}
			if bindMode == "pending" {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"status":"pending_approval","staged":true,"change_request":{"id":"` + changeReqID.String() + `","grant_id":"` + grantID.String() + `","base_grant_rev":1,"status":"pending","approvals":[]},"grant":` + grantFixture("1", "approved") + `}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"binding":{"id":"` + bindingID.String() + `","grant_id":"` + grantID.String() + `","oidc_provider_id":"` + providerID.String() + `","provider_name":"k8s-oidc","name":"k8s-prod","claim_rules":[{"claim":"kubernetes.io/serviceaccount/namespace","op":"eq","value":"payments"}],"actor_end_user_ref_claim":"sub","enabled":true,"created_at":"2026-12-29T00:00:00Z","updated_at":"2026-12-29T00:00:00Z"},"grant":` + grantFixture("2", "approved") + `}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/grants/checkout-backend/oidc-bindings/"+bindingID.String():
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && (r.URL.Path == "/v1/grants/checkout-backend/approvals/acme-billing/approve" || r.URL.Path == "/v1/grants/checkout-backend/approvals/approve"):
			lastApprovePath = r.URL.Path
			lastApprove = nil
			if err := json.NewDecoder(r.Body).Decode(&lastApprove); err != nil {
				t.Fatalf("decode approve: %v", err)
			}
			_, _ = w.Write([]byte(`{"grant":` + grantFixture("2", "approved") + `}`))
		case r.Method == http.MethodPost && (r.URL.Path == "/v1/grants/checkout-backend/approvals/acme-billing/reject" || r.URL.Path == "/v1/grants/checkout-backend/approvals/reject"):
			_, _ = w.Write([]byte(`{"grant":` + grantFixture("2", "rejected") + `}`))
		case r.Method == http.MethodPost && (r.URL.Path == "/v1/grants/checkout-backend/approvals/acme-billing/revoke" || r.URL.Path == "/v1/grants/checkout-backend/approvals/revoke"):
			lastRevokeApproval = nil
			if err := json.NewDecoder(r.Body).Decode(&lastRevokeApproval); err != nil {
				t.Fatalf("decode revoke-approval: %v", err)
			}
			_, _ = w.Write([]byte(`{"grant":` + grantFixture("3", "revoked") + `}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-backend/revoke":
			_, _ = w.Write([]byte(`{"grant":` + grantFixture("4", "revoked") + `}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/grants/checkout-backend":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	exporter := installTestSpanExporter(t)
	workDir := t.TempDir()

	// 1. `grant create` with full flags including --allow-static-tokens.
	createJSON := runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "create", "checkout-backend",
		"--allow", "acme-billing:getInvoice",
		"--bucket", "prod-billing",
		"--service-bucket", "acme-billing=prod-billing",
		"--event", "github:push",
		"--transport", "runtime,mcp",
		"--actor-mode", "required",
		"--max-ttl", "15m",
		"--default-ttl", "10m",
		"--rate-limit-rpm", "120",
		"--concurrency-limit", "8",
		"--owner-team", "team-billing",
		"--allow-static-tokens",
		"--allow-developer-mint",
		"--can-delegate",
		"--json",
	})
	var created api.ExecutionGrant
	if err := json.Unmarshal([]byte(createJSON), &created); err != nil || created.ID != grantID {
		t.Fatalf("grant create JSON = %q, err = %v", createJSON, err)
	}
	if lastCreate["allow_static_tokens"] != true || lastCreate["allow_developer_mint"] != true || lastCreate["default_bucket"] != "prod-billing" {
		t.Fatalf("unexpected create payload: %#v", lastCreate)
	}

	// 2. `grant list`, `grant get`, `grant bind-oidc` (201 & 202), `grant unbind-oidc`.
	if out := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "list"}); !strings.Contains(out, "checkout-backend") {
		t.Fatalf("grant list = %q", out)
	}
	if out := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "get", "checkout-backend", "--json"}); !strings.Contains(out, principalID.String()) {
		t.Fatalf("grant get = %q", out)
	}
	_ = runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "bind-oidc", "checkout-backend",
		"--name", "k8s-prod", "--provider", "k8s-oidc",
		"--claim", "org_token=" + secretClaimVal,
		"--json",
	})
	bindMode = "pending"
	bind202Human := runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "bind-oidc", "checkout-backend",
		"--name", "gh-staging", "--provider", "github-actions",
		"--claim", "repository_owner_id=12345",
	})
	if !strings.Contains(bind202Human, changeReqID.String()) {
		t.Fatalf("bind 202 human = %q", bind202Human)
	}
	_ = runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "unbind-oidc", "checkout-backend", bindingID.String()})

	// 3. `grant approvals`, per-service `approve`, scoped `@provider/slug` unified approve, and `--app`/`--team`/omitted approve.
	approvalsOut := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "approvals", "checkout-backend"})
	if !strings.Contains(approvalsOut, "Billing Team (team-billing)") || !strings.Contains(approvalsOut, "app billing-ops ("+appFamilyID.String()+")") || strings.Contains(approvalsOut, uuid.Nil.String()) {
		t.Fatalf("grant approvals = %q", approvalsOut)
	}
	_ = runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "approve", "checkout-backend",
		"--service", "acme-billing", "--change-request", changeReqID.String(), "--reason", secretReason, "--json",
	})
	if lastApprovePath != "/v1/grants/checkout-backend/approvals/acme-billing/approve" || lastApprove["reason"] != secretReason {
		t.Fatalf("per-service approve path/body = %s / %#v", lastApprovePath, lastApprove)
	}
	// Provider-qualified @provider/slug service ref must route through the unified JSON body endpoint.
	_ = runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "approve", "checkout-backend",
		"--service", "@acme/billing", "--json",
	})
	if lastApprovePath != "/v1/grants/checkout-backend/approvals/approve" || lastApprove["service"] != "@acme/billing" {
		t.Fatalf("scoped service approve path/body = %s / %#v", lastApprovePath, lastApprove)
	}
	// Unsafe slash-bearing service flags must still fail closed locally before contacting Engine.
	if msg := runCommandInDirExpectError(t, workDir, server.URL, []string{"grant", "approve", "checkout-backend", "--service", "../grants"}); !strings.Contains(msg, "@provider/slug") {
		t.Fatalf("expected scoped service validation error, got %q", msg)
	}
	_ = runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "approve", "checkout-backend",
		"--app", "billing-ops", "--team", "team-billing", "--json",
	})
	if lastApprovePath != "/v1/grants/checkout-backend/approvals/approve" || lastApprove["app"] != "billing-ops" || lastApprove["team"] != "team-billing" {
		t.Fatalf("unified approve path/body = %s / %#v", lastApprovePath, lastApprove)
	}
	// Omitting --service, --app, and --team also routes cleanly to /v1/grants/{id}/approvals/approve.
	_ = runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "approve", "checkout-backend"})
	if lastApprovePath != "/v1/grants/checkout-backend/approvals/approve" || len(lastApprove) != 0 {
		t.Fatalf("unfiltered approve path/body = %s / %#v", lastApprovePath, lastApprove)
	}
	_ = runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "reject", "checkout-backend", "--team", "team-billing", "--reason", "too broad"})
	_ = runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "revoke-approval", "checkout-backend", "--service", "acme-billing", "--reason", secretReason})
	if lastRevokeApproval["reason"] != secretReason {
		t.Fatalf("revoke-approval body = %#v", lastRevokeApproval)
	}
	_ = runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "revoke", "checkout-backend"})
	_ = runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "delete", "checkout-backend", "--json"})

	// OTEL spans must never capture allowlist operations, claim values, or justification reasons.
	telemetry := spanTextWithAttributes(exporter.GetSpans())
	for _, sensitive := range []string{"acme-billing:getInvoice", secretClaimVal, secretReason} {
		if strings.Contains(telemetry, sensitive) {
			t.Fatalf("OTEL spans leaked %q: %q", sensitive, telemetry)
		}
	}
}

// TestGrantMintAndStaticTokensWorkflow verifies ephemeral `grant mint`, break-glass `grant mint --static`,
// Engine GraphQL `grant tokens`, and `grant revoke-token` with zero disk writes and zero OTEL leakage.
func TestGrantMintAndStaticTokensWorkflow(t *testing.T) {
	tokenID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	grantID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	principalID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	const mintedJWT = "eyJhbGciOiJFZERTQSIsInR5cCI6ImZ1c2VkLWV4ZWMrand0In0.eyJzdWIiOiJkZXYiLCJnaWQiOiIyMjIyIn0.c2lnbmF0dXJlX3NlY3JldF85ODc2"
	const staticSecret = "fused-tok-static-secret-98765"

	var lastMintBody map[string]any
	var lastStaticBody map[string]any
	var revoked bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Dispatch REST mint/issue/revoke endpoints and Engine GraphQL token reads strictly.
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-dev/mint":
			lastMintBody = nil
			if err := json.NewDecoder(r.Body).Decode(&lastMintBody); err != nil {
				t.Fatalf("decode mint body: %v", err)
			}
			_, _ = w.Write([]byte(`{"access_token":"` + mintedJWT + `","issued_token_type":"urn:fused:params:oauth:token-type:execution_token","token_type":"Bearer","expires_in":300,"expires_at":"2026-12-29T05:05:00Z","scope":"acme-billing:getInvoice","token_id":"` + tokenID.String() + `","grant_id":"` + grantID.String() + `","grant_rev":3,"principal_id":"` + principalID.String() + `","can_delegate":false}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-dev/tokens":
			lastStaticBody = nil
			if err := json.NewDecoder(r.Body).Decode(&lastStaticBody); err != nil {
				t.Fatalf("decode static token body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"` + tokenID.String() + `","name":"ci-break-glass","grant_id":"` + grantID.String() + `","principal_id":"` + principalID.String() + `","service_buckets":{},"webhook_buckets":{},"allow":["acme-billing:getInvoice"],"version_pins":{},"events":[],"transports":["runtime"],"binding_mode":"dynamic","can_delegate":true,"created_at":"2026-12-29T05:00:00Z","token":"` + staticSecret + `"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/engine/graphql":
			var gqlReq struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				t.Fatalf("decode tokens graphql: %v", err)
			}
			if !strings.Contains(gqlReq.Query, "executionGrantTokens(") || gqlReq.Variables["grant"] != "checkout-dev" {
				t.Fatalf("unexpected tokens graphql: %s %#v", gqlReq.Query, gqlReq.Variables)
			}
			_, _ = w.Write([]byte(`{"data":{"executionGrantTokens":[{"id":"` + tokenID.String() + `","name":"ci-break-glass","grant_id":"` + grantID.String() + `","grant_rev":3,"service_buckets":{},"webhook_buckets":{},"allowed_operations":["acme-billing:getInvoice"],"version_pins":{},"allowed_events":[],"allowed_transports":["runtime"],"binding_mode":"dynamic","can_delegate":true,"created_at":"2026-12-29T05:00:00Z"}]}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/tokens/"+tokenID.String():
			revoked = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	exporter := installTestSpanExporter(t)
	workDir := t.TempDir()

	// 1. Default `grant mint <grant> --json` mints ephemeral JWT compatible with cliDevAuth().
	jsonOut := runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "mint", "checkout-dev",
		"--name", "dev-session",
		"--allow", "acme-billing:getInvoice",
		"--transport", "runtime",
		"--expires-in", "300",
		"--rate-limit-rpm", "60",
		"--json",
	})
	var minted api.MintedTokenResponse
	if err := json.Unmarshal([]byte(jsonOut), &minted); err != nil || minted.AccessToken != mintedJWT || minted.ExpiresIn != 300 || minted.GrantID != grantID {
		t.Fatalf("grant mint --json = %q, err = %v", jsonOut, err)
	}
	if lastMintBody["expires_in"] != float64(300) || lastMintBody["name"] != "dev-session" {
		t.Fatalf("unexpected mint body: %#v", lastMintBody)
	}

	// 2. Non-JSON `grant mint <grant>` prints ONLY raw JWT to stdout and writes zero files to disk.
	rawOut := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "mint", "checkout-dev", "--expires-in", "5m"})
	if strings.TrimSpace(rawOut) != mintedJWT {
		t.Fatalf("grant mint raw stdout = %q, want %q", rawOut, mintedJWT)
	}
	entries, err := os.ReadDir(workDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("grant mint wrote unexpected files to disk: %v", entries)
	}

	// 3. `grant mint <grant> --static` issues a break-glass static token (human warning + JSON modes).
	staticHuman := runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "mint", "checkout-dev",
		"--static", "--name", "ci-break-glass", "--can-delegate", "--expires-in", "1h",
	})
	if !strings.Contains(staticHuman, staticSecret) || !strings.Contains(staticHuman, "won't be shown again") || lastStaticBody["can_delegate"] != true {
		t.Fatalf("grant mint --static human = %q, body = %#v", staticHuman, lastStaticBody)
	}
	staticJSON := runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "mint", "checkout-dev", "--static", "--name", "ci-break-glass-json", "--json",
	})
	if !strings.Contains(staticJSON, staticSecret) {
		t.Fatalf("grant mint --static --json = %q", staticJSON)
	}

	// 4. `grant tokens <grant>` lists static tokens via Engine GraphQL without exposing secrets.
	tokensOut := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "tokens", "checkout-dev"})
	if !strings.Contains(tokensOut, "ci-break-glass") || strings.Contains(tokensOut, staticSecret) {
		t.Fatalf("grant tokens out = %q", tokensOut)
	}

	// 5. `grant revoke-token <token-id>` revokes the static token via DELETE /v1/tokens/{id}.
	revokeTokOut := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "revoke-token", tokenID.String()})
	if !revoked || !strings.Contains(revokeTokOut, tokenID.String()) {
		t.Fatalf("grant revoke-token out = %q, revoked = %v", revokeTokOut, revoked)
	}

	// 6. Local fail-closed checks (including --can-delegate rejected without --static).
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"grant", "mint", "checkout-dev", "--can-delegate"}, want: "--can-delegate is only valid with --static"},
		{args: []string{"grant", "mint", "checkout-dev", "--static"}, want: "--name is required with --static"},
		{args: []string{"grant", "mint", "checkout-dev", "--expires-in", "0"}, want: "positive number of seconds"},
		{args: []string{"grant", "mint", "checkout-dev", "--transport", "grpc"}, want: "unsupported --transport"},
		{args: []string{"grant", "revoke-token", "not-a-uuid"}, want: "valid non-nil UUID"},
	} {
		msg := runCommandInDirExpectError(t, workDir, server.URL, tc.args)
		if !strings.Contains(msg, tc.want) {
			t.Fatalf("args %v error = %q, want substring %q", tc.args, msg, tc.want)
		}
	}

	// 7. OTEL spans must never contain any JWT, static secret, or allowlist value.
	telemetry := spanTextWithAttributes(exporter.GetSpans())
	for _, secret := range []string{mintedJWT, staticSecret, "acme-billing:getInvoice"} {
		if strings.Contains(telemetry, secret) {
			t.Fatalf("OTEL spans leaked %q: %q", secret, telemetry)
		}
	}
}

// TestDeclarativeFullStackPlanAndApply verifies fused/services/*.ts, fused/apps/*.ts, and fused/grants/*.ts
// across `service|app|grant validate/plan/apply` with positional short names and discovery (including 200 applied and 202 staged widening).
func TestDeclarativeFullStackPlanAndApply(t *testing.T) {
	grantID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	principalID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	changeReqID := uuid.MustParse("77777777-7777-4777-8777-777777777777")
	grantFixture := `{"id":"` + grantID.String() + `","name":"checkout","principal_id":"` + principalID.String() + `","grant_rev":1,"service_buckets":{},"webhook_buckets":{},"allowed_operations":["acme-billing:getInvoice","billing-ops:run"],"version_pins":{},"allowed_events":[],"allowed_transports":["runtime"],"binding_mode":"dynamic","actor_mode":"none","default_ttl_sec":600,"max_ttl_sec":900,"cap_ttl_to_subject_exp":true,"allow_static_tokens":false,"allow_developer_mint":true,"can_delegate":false,"approval_status":"approved","scope_digest":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","oidc_bindings":[],"approvals":[],"created_at":"2026-12-29T00:00:00Z","updated_at":"2026-12-29T00:01:00Z"}`

	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/services/acme-billing.ts", `
import { service } from "@fused/services";
export default service("acme-billing", { version: "1.0.0", ownerTeam: "team-billing", public: false, from: { engine: "acme-billing" } });
`)
	writeSprintConfig(t, dir, "fused/apps/billing-ops.ts", `
import { app } from "@fused/unified-app";
export default app("billing-ops", { version: "1.0.0", ownerTeam: "team-billing" }, () => ({}));
`)
	writeSprintConfig(t, dir, "fused/grants/checkout.ts", `
import { grant, trust } from "@fused/runtime";
export default grant("checkout", {
  bucket: "prod-billing",
  ownerTeam: "checkout-devs",
  allow: ["acme-billing:getInvoice", "billing-ops:run"],
  allowDeveloperMint: true,
  trust: [
    trust.github({ name: "ci", ownerId: "12345", repo: "acme/checkout" }),
  ],
});
`)

	var planOrder []string
	var applyOrder []string
	var wsOwnerTeam string
	var appOwnerTeam string
	grantApplyStatus := http.StatusOK

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Record plan and apply ordering and verify strict wire shapes across workspace, app, and grant routes.
		switch r.URL.Path {
		case "/health":
			// Allow best-effort production warning check before service apply.
			_, _ = w.Write([]byte(`{"status":"ok","environment":"staging"}`))
		case "/workspace/config/plan":
			planOrder = append(planOrder, "workspace")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			cfg := body["config"].(map[string]any)
			svcs := cfg["services"].(map[string]any)
			wsOwnerTeam, _ = svcs["acme-billing"].(map[string]any)["owner_team"].(string)
			_, _ = w.Write([]byte(`{"plan_id":"plan-ws","config_key":"workspace","source_hash":"` + body["source_hash"].(string) + `","summary":{}}`))
		case "/workspace/config/apply":
			applyOrder = append(applyOrder, "workspace")
			_, _ = w.Write([]byte(`{"status":"applied"}`))
		case "/unified-app-config/plan":
			planOrder = append(planOrder, "app")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			// Verify strict capabilityAppPlanRequest envelope (no top-level owner_team or source_hash).
			if _, hasTop := body["owner_team"]; hasTop {
				t.Fatalf("unexpected top-level owner_team on app plan: %#v", body)
			}
			appOwnerTeam, _ = body["config"].(map[string]any)["owner_team"].(string)
			_, _ = w.Write([]byte(`{"plan_id":"plan-app","plan_revision":1,"config_key":"unified_app:billing-ops:1.0.0","source_hash":"sha256:app","bundle_digest":"sha256:bundle-1","entries":["run"],"actions":[{"type":"create_version","target":"billing-ops@1.0.0","summary":"Create version 1.0.0"}],"warnings":[],"blockers":[]}`))
		case "/unified-app-config/apply":
			applyOrder = append(applyOrder, "app")
			_, _ = w.Write([]byte(`{"status":"applied","app_family_id":"99999999-9999-4999-8999-999999999999","app_id":"11111111-1111-4111-8111-111111111111"}`))
		case "/grant-config/plan":
			planOrder = append(planOrder, "grant")
			_, _ = w.Write([]byte(`{"plan_id":"plan-grant","plan_revision":1,"config_key":"grant:checkout","source_hash":"sha256:grant","action":"create","requires_approval_teams":["team-billing"],"changes":["allow acme-billing:getInvoice"],"warnings":[]}`))
		case "/grant-config/apply":
			applyOrder = append(applyOrder, "grant")
			if grantApplyStatus == http.StatusAccepted {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"status":"pending_approval","staged":true,"change_request":{"id":"` + changeReqID.String() + `","grant_id":"` + grantID.String() + `","base_grant_rev":1,"status":"pending"},"grant":` + grantFixture + `}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"applied","grant":` + grantFixture + `}`))
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	// 1. Scoped validate commands verify service, app, and grant modules independently.
	svcValOut := runCommandInDirOutput(t, dir, server.URL, []string{"service", "validate", "acme-billing"})
	if !strings.Contains(svcValOut, "validated 1 service config(s)") {
		t.Fatalf("service validate out = %q", svcValOut)
	}
	appValOut := runCommandInDirOutput(t, dir, server.URL, []string{"app", "validate", "billing-ops"})
	if !strings.Contains(appValOut, "validated 1 unified_app config(s)") {
		t.Fatalf("app validate out = %q", appValOut)
	}
	// Grant-scoped validate counts only kind: grant.
	grantValOut := runCommandInDirOutput(t, dir, server.URL, []string{"grant", "validate"})
	if !strings.Contains(grantValOut, "validated 1 grant config(s)") {
		t.Fatalf("grant validate out = %q", grantValOut)
	}

	// 2. Scoped plan commands target each primitive by short name, pass owner_team cleanly, and render real Engine diff summaries.
	svcPlanOut := runCommandInDirOutput(t, dir, server.URL, []string{"service", "plan", "acme-billing"})
	appPlanOut := runCommandInDirOutput(t, dir, server.URL, []string{"app", "plan", "billing-ops"})
	grantShortPlanOut := runCommandInDirOutput(t, dir, server.URL, []string{"grant", "plan", "checkout"})
	planOut := svcPlanOut + "\n" + appPlanOut + "\n" + grantShortPlanOut
	if got := strings.Join(planOrder, ","); got != "workspace,app,grant" {
		t.Fatalf("plan order = %q, want workspace,app,grant", got)
	}
	if wsOwnerTeam != "team-billing" || appOwnerTeam != "team-billing" {
		t.Fatalf("owner_team propagation failed: ws=%q app=%q", wsOwnerTeam, appOwnerTeam)
	}
	// Verify projected Capability App and Grant plan summaries display actions, bundle_digest, entries, changes, and approving teams.
	for _, want := range []string{"sha256:bundle-1", "create_version", "team-billing", "allow acme-billing:getInvoice"} {
		if !strings.Contains(planOut, want) {
			t.Fatalf("expected %q in projected plan summary output, got %q", want, planOut)
		}
	}

	// 3. Scoped apply commits service, app, and grant by short name.
	runCommandInDir(t, dir, server.URL, []string{"service", "apply", "acme-billing"})
	runCommandInDir(t, dir, server.URL, []string{"app", "apply", "billing-ops"})
	runCommandInDir(t, dir, server.URL, []string{"grant", "apply", "checkout"})
	if got := strings.Join(applyOrder, ","); got != "workspace,app,grant" {
		t.Fatalf("apply order = %q, want workspace,app,grant", got)
	}

	// 3b. `app apply --json` preserves receipt PlanID even when Engine's v1 /unified-app-config/apply omits plan_id.
	appApplyJSON := runCommandInDirOutput(t, dir, server.URL, []string{"app", "apply", "--json"})
	if !strings.Contains(appApplyJSON, `"plan_id":"plan-app"`) {
		t.Fatalf("expected receipt plan_id fallback in app apply JSON, got %q", appApplyJSON)
	}

	// 4. Grant-scoped `grant plan -f checkout.ts` resolves the fused/grants shortcut cleanly and renders Engine's projected summary.
	grantPlanOut := runCommandInDirOutput(t, dir, server.URL, []string{"grant", "plan", "-f", "checkout.ts"})
	if !strings.Contains(grantPlanOut, "Plan created for grant:checkout") || !strings.Contains(grantPlanOut, "requires_approval_teams") || strings.Contains(grantPlanOut, "no changes reported") {
		t.Fatalf("grant plan out = %q", grantPlanOut)
	}

	// 5. `grant apply` handles HTTP 200 applied cleanly in human mode.
	applyOut := runCommandInDirOutput(t, dir, server.URL, []string{"grant", "apply"})
	if !strings.Contains(applyOut, "Applied Execution Grant checkout") || !strings.Contains(applyOut, "fused-cli grant mint checkout") {
		t.Fatalf("grant apply 200 out = %q", applyOut)
	}

	// 6. `grant apply` handles HTTP 202 staged widening in both human and JSON modes (including -f shortcut resolution and plan_id fallback!).
	grantApplyStatus = http.StatusAccepted
	stagedHuman := runCommandInDirOutput(t, dir, server.URL, []string{"grant", "apply", "-f", "checkout.ts"})
	if !strings.Contains(stagedHuman, "staged for team approval") || !strings.Contains(stagedHuman, changeReqID.String()) {
		t.Fatalf("grant apply 202 human = %q", stagedHuman)
	}
	stagedJSON := runCommandInDirOutput(t, dir, server.URL, []string{"grant", "apply", "-f", "checkout.ts", "--json"})
	if !strings.Contains(stagedJSON, `"pending_approval":true`) || !strings.Contains(stagedJSON, `"plan_id":"plan-grant"`) || !strings.Contains(stagedJSON, changeReqID.String()) {
		t.Fatalf("grant apply 202 JSON = %q", stagedJSON)
	}
}
