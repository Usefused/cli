package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/google/uuid"
)

// TestShellQuotePOSIXPreventsInjection verifies POSIX single-quote escaping neutralizes all shell metacharacters.
func TestShellQuotePOSIXPreventsInjection(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "simple identifier", in: "checkout-backend", want: `'checkout-backend'`},
		{name: "empty string", in: "", want: `''`},
		{name: "embedded single quote", in: `ci's break-glass`, want: `'ci'\''s break-glass'`},
		{name: "command substitution", in: `$(rm -rf /)`, want: `'$(rm -rf /)'`},
		{name: "backticks and dollar var", in: "`id` $FUSED_API_KEY; echo pwned", want: "'`id` $FUSED_API_KEY; echo pwned'"},
		{name: "double quotes and pipe", in: `"a" | cat /etc/passwd`, want: `'"a" | cat /etc/passwd'`},
	}
	for _, tc := range cases {
		// Each adversarial input must wrap strictly in POSIX single quotes with internal single quotes escaped.
		t.Run(tc.name, func(t *testing.T) {
			if got := shellQuotePOSIX(tc.in); got != tc.want {
				t.Fatalf("shellQuotePOSIX(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestFormatGrantStaticMintCommandProducesSafeReproducibleCommand verifies all saved flags, TTL derivation, quoting, and zero secret inclusion.
func TestFormatGrantStaticMintCommandProducesSafeReproducibleCommand(t *testing.T) {
	grantID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	created := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	expires := created.Add(2 * time.Hour)
	rpm := 120
	conc := 8

	tok := api.ExecutionTokenResponse{
		ID:               uuid.MustParse("22222222-2222-4222-8222-222222222222"),
		Name:             `ci's $(whoami) token`,
		GrantID:          &grantID,
		Allow:            []string{"billing-ops:refund", "acme-billing:getInvoice"},
		Events:           []string{"github:push"},
		Transports:       []string{"runtime", "mcp"},
		CanDelegate:      true,
		RateLimitRPM:     &rpm,
		ConcurrencyLimit: &conc,
		CreatedAt:        created,
		ExpiresAt:        &expires,
		Token:            "fused-tok-super-secret-must-never-appear",
	}

	cmdStr := formatIssuedStaticMintCommand("checkout-backend", tok)
	// Reusable commands must never embed the one-time token secret.
	if strings.Contains(cmdStr, tok.Token) {
		t.Fatalf("reuse command leaked token secret: %q", cmdStr)
	}
	wantSubstrings := []string{
		`fused-cli grant mint 'checkout-backend' --static`,
		`--name 'ci'\''s $(whoami) token'`,
		`--allow 'acme-billing:getInvoice' --allow 'billing-ops:refund'`,
		`--event 'github:push'`,
		`--transport 'mcp,runtime'`,
		`--expires-in '2h'`,
		`--rate-limit-rpm 120`,
		`--concurrency-limit 8`,
		`--can-delegate`,
	}
	for _, want := range wantSubstrings {
		// Every saved token option must appear in canonical quoted form.
		if !strings.Contains(cmdStr, want) {
			t.Fatalf("formatIssuedStaticMintCommand missing %q in %q", want, cmdStr)
		}
	}

	// Omitting explicit grantRef must fall back cleanly to tok.GrantID.
	fallback := formatGrantStaticMintCommand("", tok)
	if !strings.HasPrefix(fallback, "fused-cli grant mint '"+grantID.String()+"' --static") {
		t.Fatalf("expected GrantID fallback, got %q", fallback)
	}
}

// TestRenderGrantTypeScriptRoundTripsAllPresets verifies ergonomic trust.github/k8s/gcp/oidc lowering and exact round-trip via configfile.ParseGrantSource.
func TestRenderGrantTypeScriptRoundTripsAllPresets(t *testing.T) {
	bucketID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	teamID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	ghProviderID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	k8sProviderID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	gcpProviderID := uuid.MustParse("55555555-5555-4555-8555-555555555555")
	oktaProviderID := uuid.MustParse("66666666-6666-4666-8666-666666666666")
	actorProviderID := uuid.MustParse("77777777-7777-4777-8777-777777777777")
	maxChildTTL := 300
	rpm := 120
	conc := 8
	ghMaxTTL := 600

	grant := &api.ExecutionGrant{
		ID:                 uuid.MustParse("88888888-8888-4888-8888-888888888888"),
		Name:               "checkout-backend",
		PrincipalID:        uuid.MustParse("99999999-9999-4999-8999-999999999999"),
		GrantRev:           2,
		OwnerTeamID:        &teamID,
		DefaultBucketID:    &bucketID,
		ServiceBuckets:     map[string]string{"slack": "support-slack"},
		WebhookBuckets:     map[string]string{"github": "org-github"},
		AllowedOperations:  []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
		AllowedEvents:      []string{"github:push"},
		AllowedTransports:  []string{"runtime", "mcp"},
		VersionPins:        map[string]string{"acme-billing": "1.0.0"},
		BindingMode:        "dynamic",
		ActorMode:          "required",
		DefaultTTLSec:      600,
		MaxTTLSec:          900,
		CapTTLToSubjectExp: false,
		AllowStaticTokens:  true,
		AllowDeveloperMint: true,
		CanDelegate:        true,
		MaxChildTTLSec:     &maxChildTTL,
		RateLimitRPM:       &rpm,
		ConcurrencyLimit:   &conc,
		OIDCBindings: []api.GrantOIDCBinding{
			{
				ID:             uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"),
				OIDCProviderID: ghProviderID,
				ProviderName:   "github-actions",
				ProviderIssuer: "https://token.actions.githubusercontent.com",
				Name:           "ci-deploy",
				ClaimRules: []api.ClaimRule{
					{Claim: "repository_owner_id", Op: "eq", Value: "12345678"},
					{Claim: "repository", Op: "eq", Value: "acme-corp/checkout-api"},
					{Claim: "job_workflow_ref", Op: "eq", Value: "acme-corp/checkout-api/.github/workflows/deploy.yml@refs/heads/main"},
					{Claim: "environment", Op: "in", Values: []any{"production", "prod-canary"}},
					{Claim: "ref", Op: "eq", Value: "refs/heads/main"},
				},
				MaxTTLOverrideSec: &ghMaxTTL,
				Enabled:           true,
			},
			{
				ID:                    uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"),
				OIDCProviderID:        k8sProviderID,
				ProviderName:          "k8s-prod",
				Name:                  "checkout-pod",
				ClaimRules:            []api.ClaimRule{{Path: []string{"kubernetes.io", "namespace"}, Op: "eq", Value: "payments"}, {Path: []string{"kubernetes.io", "serviceaccount", "name"}, Op: "eq", Value: "checkout-worker"}},
				ActorProviderID:       &actorProviderID,
				ActorProviderName:     "okta-users",
				ActorExpectedAudience: "https://engine.acme.internal",
				ActorEndUserRefClaim:  "sub",
				Enabled:               true,
			},
			{
				ID:             uuid.MustParse("cccccccc-cccc-4ccc-8ccc-cccccccccccc"),
				OIDCProviderID: gcpProviderID,
				ProviderName:   "gcp",
				ProviderIssuer: "https://accounts.google.com",
				Name:           "gcp-worker",
				ClaimRules: []api.ClaimRule{
					{Claim: "email", Op: "eq", Value: "checkout@acme.iam.gserviceaccount.com"},
					{Claim: "email_verified", Op: "eq", Value: true},
				},
				Enabled: true,
			},
			{
				ID:             uuid.MustParse("dddddddd-dddd-4ddd-8ddd-dddddddddddd"),
				OIDCProviderID: oktaProviderID,
				ProviderName:   "okta-workloads",
				Name:           "custom-okta",
				ClaimRules: []api.ClaimRule{
					{Claim: "sub", Op: "eq", Value: "svc-checkout"},
					{Claim: "verified", Op: "eq", Value: true},
					{Claim: "groups", Op: "contains", Value: "eng-payments"},
					{Path: []string{"org", "tier"}, Op: "in", Values: []any{"prod", "staging"}},
				},
				ActorClaimRules: []api.ClaimRule{
					{Claim: "email_verified", Op: "eq", Value: true},
				},
				Enabled: false,
			},
		},
	}

	rendered := renderGrantTypeScript(grant)
	// Confirm the rendered source imports grant/trust and lowers each binding to its ergonomic preset helper.
	for _, want := range []string{
		`import { grant, trust } from "@fused/runtime";`,
		`trust.github({`,
		`trust.k8s({`,
		`trust.gcp({`,
		`trust.oidc({`,
		`enabled: false,`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered TS missing %q:\n%s", want, rendered)
		}
	}

	parsed, err := configfile.ParseGrantSource([]byte(rendered), "fused/grants/checkout-backend.ts")
	// Rendered TypeScript must round-trip cleanly through configfile.ParseGrantSource without syntax or validation errors.
	if err != nil {
		t.Fatalf("ParseGrantSource failed on exported TS: %v\n%s", err, rendered)
	}
	got := parsed.Grant
	// Verify every scalar option, map, TTL, boolean, and quota survived round-tripping accurately.
	if got.Name != grant.Name ||
		got.DefaultBucketID != bucketID.String() ||
		got.OwnerTeam != teamID.String() ||
		!reflect.DeepEqual(got.Allow, grant.AllowedOperations) ||
		!reflect.DeepEqual(got.Events, grant.AllowedEvents) ||
		!reflect.DeepEqual(got.Transports, grant.AllowedTransports) ||
		!reflect.DeepEqual(got.ServiceBuckets, grant.ServiceBuckets) ||
		!reflect.DeepEqual(got.WebhookBuckets, grant.WebhookBuckets) ||
		!reflect.DeepEqual(got.VersionPins, grant.VersionPins) ||
		got.BindingMode != "dynamic" ||
		got.ActorMode != "required" ||
		got.DefaultTTLSec == nil || *got.DefaultTTLSec != 600 ||
		got.MaxTTLSec == nil || *got.MaxTTLSec != 900 ||
		got.MaxChildTTLSec == nil || *got.MaxChildTTLSec != 300 ||
		got.CapTTLToSubjectExp == nil || *got.CapTTLToSubjectExp ||
		got.AllowStaticTokens == nil || !*got.AllowStaticTokens ||
		got.AllowDeveloperMint == nil || !*got.AllowDeveloperMint ||
		got.CanDelegate == nil || !*got.CanDelegate ||
		got.RateLimitRPM == nil || *got.RateLimitRPM != 120 ||
		got.ConcurrencyLimit == nil || *got.ConcurrencyLimit != 8 {
		t.Fatalf("round-tripped GrantConfig mismatch: %#v", got)
	}
	// Verify all four OIDC trust bindings compiled back to the exact expected ClaimRules and metadata.
	if len(got.OIDCBindings) != 4 {
		t.Fatalf("expected 4 round-tripped bindings, got %d", len(got.OIDCBindings))
	}
	if got.OIDCBindings[0].OIDCProviderID != "github-actions" || len(got.OIDCBindings[0].ClaimRules) != 5 {
		t.Fatalf("github binding round-trip mismatch: %#v", got.OIDCBindings[0])
	}
	if got.OIDCBindings[1].OIDCProviderID != "k8s-prod" || got.OIDCBindings[1].ActorProviderID != "okta-users" || len(got.OIDCBindings[1].ClaimRules) != 2 {
		t.Fatalf("k8s binding round-trip mismatch: %#v", got.OIDCBindings[1])
	}
	if got.OIDCBindings[2].OIDCProviderID != "gcp" || len(got.OIDCBindings[2].ClaimRules) != 2 {
		t.Fatalf("gcp binding round-trip mismatch: %#v", got.OIDCBindings[2])
	}
	if got.OIDCBindings[3].OIDCProviderID != "okta-workloads" || len(got.OIDCBindings[3].ClaimRules) != 4 || got.OIDCBindings[3].Enabled == nil || *got.OIDCBindings[3].Enabled {
		t.Fatalf("oidc binding round-trip mismatch: %#v", got.OIDCBindings[3])
	}
}

// TestRenderGrantTypeScriptFallbackToGenericOIDC ensures non-preset or partial bindings never lose predicates or misclassify providers.
func TestRenderGrantTypeScriptFallbackToGenericOIDC(t *testing.T) {
	providerID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	grant := &api.ExecutionGrant{
		ID:                 uuid.MustParse("11111111-1111-4111-8111-111111111111"),
		Name:               "fallback-test",
		PrincipalID:        uuid.MustParse("22222222-2222-4222-8222-222222222222"),
		GrantRev:           1,
		AllowedOperations:  []string{"acme-billing:getInvoice"},
		CapTTLToSubjectExp: true,
		OIDCBindings: []api.GrantOIDCBinding{
			{
				// Generic Okta provider pinning `sub` MUST NOT be misclassified as trust.gcp.
				OIDCProviderID: providerID,
				ProviderName:   "okta-prod",
				Name:           "okta-sub-only",
				ClaimRules:     []api.ClaimRule{{Claim: "sub", Op: "eq", Value: "svc-1"}},
				Enabled:        true,
			},
			{
				// GCP email without email_verified==true MUST fall back to trust.oidc cleanly.
				OIDCProviderID: providerID,
				ProviderName:   "gcp",
				ProviderIssuer: "https://accounts.google.com",
				Name:           "gcp-unverified-email",
				ClaimRules:     []api.ClaimRule{{Claim: "email", Op: "eq", Value: "worker@acme.iam.gserviceaccount.com"}},
				Enabled:        true,
			},
			{
				// GitHub binding with an extra custom claim rule MUST fall back to trust.oidc so zero rules are dropped.
				OIDCProviderID: providerID,
				ProviderName:   "github-actions",
				ProviderIssuer: "https://token.actions.githubusercontent.com",
				Name:           "gh-with-extra",
				ClaimRules: []api.ClaimRule{
					{Claim: "repository_owner_id", Op: "eq", Value: "12345"},
					{Claim: "repository", Op: "eq", Value: "acme/api"},
					{Claim: "actor", Op: "prefix", Value: "bot-"},
				},
				Enabled: true,
			},
		},
	}

	rendered := renderGrantTypeScript(grant)
	// None of these partial/extended bindings may silently degrade into preset helpers.
	if strings.Contains(rendered, "trust.github(") || strings.Contains(rendered, "trust.gcp(") || strings.Contains(rendered, "trust.k8s(") {
		t.Fatalf("expected all three edge bindings to fall back to trust.oidc:\n%s", rendered)
	}
	// Rendered fallback source must still parse cleanly via configfile.ParseGrantSource.
	parsed, err := configfile.ParseGrantSource([]byte(rendered), "fused/grants/fallback-test.ts")
	if err != nil {
		t.Fatalf("ParseGrantSource failed on fallback TS: %v\n%s", err, rendered)
	}
	if len(parsed.Grant.OIDCBindings) != 3 || len(parsed.Grant.OIDCBindings[2].ClaimRules) != 3 {
		t.Fatalf("unexpected fallback bindings after parse: %#v", parsed.Grant.OIDCBindings)
	}
}

// TestGrantExportCLICommandAndReuseCommandOutputs exercises `grant export` (ts, cli, --out, --json, hostile escaping),
// `grant get` Export tip, `grant mint --static` Reuse command, `grant tokens` per-token Reuse commands (active + revoked), and OTEL secrecy.
func TestGrantExportCLICommandAndReuseCommandOutputs(t *testing.T) {
	grantID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	principalID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	bucketID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	providerID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	activeTokID := uuid.MustParse("55555555-5555-4555-8555-555555555555")
	revokedTokID := uuid.MustParse("66666666-6666-4666-8666-666666666666")
	subTokID := uuid.MustParse("77777777-7777-4777-8777-777777777777")
	const hostileClaim = `org's $(touch /tmp/pwned)`
	const staticSecret = "fused-tok-static-secret-xyz987"

	grantDoc := map[string]any{
		"id":                     grantID.String(),
		"name":                   "checkout-export",
		"principal_id":           principalID.String(),
		"grant_rev":              2,
		"default_bucket_id":      bucketID.String(),
		"service_buckets":        map[string]string{},
		"webhook_buckets":        map[string]string{},
		"allowed_operations":     []string{"acme-billing:getInvoice"},
		"version_pins":           map[string]string{"acme-billing": "1.0.0"},
		"allowed_events":         []string{"github:push"},
		"allowed_transports":     []string{"runtime", "mcp"},
		"binding_mode":           "dynamic",
		"actor_mode":             "optional",
		"default_ttl_sec":        600,
		"max_ttl_sec":            900,
		"cap_ttl_to_subject_exp": true,
		"allow_static_tokens":    true,
		"allow_developer_mint":   true,
		"can_delegate":           true,
		"rate_limit_rpm":         100,
		"concurrency_limit":      4,
		"approval_status":        "approved",
		"scope_digest":           "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"oidc_bindings": []map[string]any{
			{
				"id":                       uuid.MustParse("88888888-8888-4888-8888-888888888888").String(),
				"grant_id":                 grantID.String(),
				"oidc_provider_id":         providerID.String(),
				"provider_name":            "custom-idp",
				"name":                     "hostile-binding",
				"claim_rules":              []map[string]any{{"claim": "org_label", "op": "eq", "value": hostileClaim}, {"path": []string{"org", "tier"}, "op": "in", "values": []any{"prod"}}},
				"actor_end_user_ref_claim": "sub",
				"enabled":                  true,
				"created_at":               "2026-12-29T00:00:00Z",
				"updated_at":               "2026-12-29T00:00:00Z",
			},
		},
		"approvals":  []any{},
		"created_at": "2026-12-29T00:00:00Z",
		"updated_at": "2026-12-29T00:01:00Z",
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Serve Engine GraphQL reads and REST static mint mutations strictly.
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/engine/graphql":
			var gqlReq struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			// Decode GraphQL operation and variables to verify exact query routing.
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				t.Fatalf("decode graphql request: %v", err)
			}
			switch {
			case strings.Contains(gqlReq.Query, "executionGrant(ref:"):
				// Confirm ref variable matches the requested Grant name.
				if gqlReq.Variables["ref"] != "checkout-export" {
					t.Fatalf("unexpected executionGrant ref: %#v", gqlReq.Variables)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"executionGrant": grantDoc}})
			case strings.Contains(gqlReq.Query, "executionGrantTokens("):
				// Confirm grant tokens requests include_revoked=true and include_expired=true so revoked tokens remain reusable.
				if !strings.Contains(gqlReq.Query, "include_revoked: true") ||
					!strings.Contains(gqlReq.Query, "include_expired: true") ||
					gqlReq.Variables["grant"] != "checkout-export" {
					t.Fatalf("unexpected executionGrantTokens query/vars: %s %#v", gqlReq.Query, gqlReq.Variables)
				}
				_, _ = w.Write([]byte(`{"data":{"executionGrantTokens":[` +
					`{"id":"` + activeTokID.String() + `","name":"ci-break-glass","grant_id":"` + grantID.String() + `","grant_rev":2,"allowed_operations":["acme-billing:getInvoice"],"allowed_events":["github:push"],"allowed_transports":["runtime"],"binding_mode":"dynamic","can_delegate":true,"rate_limit_rpm":60,"expires_at":"2026-12-29T11:00:00Z","created_at":"2026-12-29T10:00:00Z"},` +
					`{"id":"` + revokedTokID.String() + `","name":"old-break-glass","grant_id":"` + grantID.String() + `","grant_rev":1,"allowed_operations":["acme-billing:getInvoice"],"allowed_events":[],"allowed_transports":["mcp"],"binding_mode":"dynamic","can_delegate":false,"revoked_at":"2026-12-29T12:00:00Z","created_at":"2026-12-29T09:00:00Z"},` +
					`{"id":"` + subTokID.String() + `","name":"child-sub","grant_id":"` + grantID.String() + `","parent_token_id":"` + activeTokID.String() + `","allowed_operations":["acme-billing:getInvoice"],"allowed_events":[],"allowed_transports":["mcp"],"binding_mode":"dynamic","can_delegate":false,"created_at":"2026-12-29T10:05:00Z"}` +
					`]}}`))
			default:
				t.Fatalf("unexpected graphql query: %s", gqlReq.Query)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/grants/checkout-export/tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"` + activeTokID.String() + `","name":"ci-break-glass","grant_id":"` + grantID.String() + `","grant_rev":2,"principal_id":"` + principalID.String() + `","allow":["acme-billing:getInvoice"],"events":["github:push"],"transports":["runtime"],"binding_mode":"dynamic","can_delegate":true,"rate_limit_rpm":60,"concurrency_limit":2,"expires_at":"2026-12-29T11:00:00Z","created_at":"2026-12-29T10:00:00Z","token":"` + staticSecret + `"}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	exporter := installTestSpanExporter(t)
	workDir := t.TempDir()

	// 1. `grant get` human output includes the Export tip.
	getHuman := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "get", "checkout-export"})
	if !strings.Contains(getHuman, "Export:\tfused-cli grant export checkout-export --format ts|cli") {
		t.Fatalf("grant get missing Export tip:\n%s", getHuman)
	}

	// 2. Default `grant export` emits valid TypeScript to stdout that round-trips via configfile.ParseGrantSource.
	tsOut := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "export", "checkout-export"})
	if _, err := configfile.ParseGrantSource([]byte(tsOut), "fused/grants/checkout-export.ts"); err != nil {
		t.Fatalf("default grant export TS failed ParseGrantSource: %v\n%s", err, tsOut)
	}

	// 3. `grant export --format cli` quotes hostile claim values safely with POSIX single-quote escaping.
	cliOut := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "export", "checkout-export", "--format", "cli"})
	for _, want := range []string{
		`fused-cli grant create 'checkout-export'`,
		`--bucket '` + bucketID.String() + `'`,
		`--allow 'acme-billing:getInvoice'`,
		`--version-pin 'acme-billing=1.0.0'`,
		`--allow-static-tokens`,
		`--allow-developer-mint`,
		`--can-delegate`,
		`fused-cli grant bind-oidc 'checkout-export'`,
		`--claim 'org_label=org'\''s $(touch /tmp/pwned)'`,
		`--claim-rules-json '[{"path":["org","tier"],"op":"in","values":["prod"]}]'`,
	} {
		if !strings.Contains(cliOut, want) {
			t.Fatalf("grant export --format cli missing %q:\n%s", want, cliOut)
		}
	}

	// 4. `grant export --out <path>` writes atomically in human and --json modes.
	tsFile := filepath.Join(workDir, "fused", "grants", "checkout-export.ts")
	outHuman := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "export", "checkout-export", "--out", tsFile})
	if !strings.Contains(outHuman, "Exported grant checkout-export (ts) to "+tsFile) {
		t.Fatalf("unexpected --out human confirmation: %q", outHuman)
	}
	diskBytes, err := os.ReadFile(tsFile)
	if err != nil || string(diskBytes) != tsOut {
		t.Fatalf("exported file mismatch: err=%v len=%d", err, len(diskBytes))
	}
	cliFile := filepath.Join(workDir, "recreate.sh")
	outJSON := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "export", "checkout-export", "--format", "cli", "--out", cliFile, "--json"})
	var exportResp grantExportResult
	if err := json.Unmarshal([]byte(outJSON), &exportResp); err != nil || exportResp.Grant != "checkout-export" || exportResp.Format != "cli" || exportResp.Path != cliFile || exportResp.Content != cliOut {
		t.Fatalf("unexpected grant export --json output: %q, err=%v", outJSON, err)
	}

	// 5. `grant mint --static` prints one-time secret AND copyable Reuse command without secret.
	mintOut := runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "mint", "checkout-export", "--static", "--name", "ci-break-glass", "--expires-in", "1h", "--can-delegate",
	})
	if !strings.Contains(mintOut, staticSecret) || !strings.Contains(mintOut, "Reuse command: fused-cli grant mint 'checkout-export' --static --name 'ci-break-glass'") || !strings.Contains(mintOut, "--expires-in '1h'") {
		t.Fatalf("grant mint --static missing secret or Reuse command:\n%s", mintOut)
	}

	// 6. `grant tokens` prints Reuse commands for BOTH active and revoked root static tokens, skips substitutes, and never prints secrets.
	tokensOut := runCommandInDirOutput(t, workDir, server.URL, []string{"grant", "tokens", "checkout-export"})
	if !strings.Contains(tokensOut, "Reuse command (ci-break-glass): fused-cli grant mint 'checkout-export' --static --name 'ci-break-glass'") ||
		!strings.Contains(tokensOut, "Reuse command (old-break-glass): fused-cli grant mint 'checkout-export' --static --name 'old-break-glass'") ||
		strings.Contains(tokensOut, "Reuse command (child-sub)") ||
		strings.Contains(tokensOut, staticSecret) {
		t.Fatalf("unexpected grant tokens output:\n%s", tokensOut)
	}

	// 7. Local fail-closed validation rejects invalid formats, blank --out, and traversal grant refs before dialing Engine.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"grant", "export", "checkout-export", "--format", "yaml"}, want: "unsupported --format"},
		{args: []string{"grant", "export", "checkout-export", "--format", "   "}, want: "--format cannot be empty"},
		{args: []string{"grant", "export", "checkout-export", "--out", "   "}, want: "--out cannot be empty"},
		{args: []string{"grant", "export", "../grants"}, want: "valid name or non-nil UUID"},
	} {
		msg := runCommandInDirExpectError(t, workDir, "http://127.0.0.1:1", tc.args)
		if !strings.Contains(msg, tc.want) {
			t.Fatalf("args %v error = %q, want substring %q", tc.args, msg, tc.want)
		}
	}

	// 8. OTEL spans must never leak secrets, allowlist entries, or hostile claim strings.
	telemetry := spanTextWithAttributes(exporter.GetSpans())
	for _, sensitive := range []string{staticSecret, hostileClaim, "acme-billing:getInvoice"} {
		if strings.Contains(telemetry, sensitive) {
			t.Fatalf("OTEL spans leaked %q: %q", sensitive, telemetry)
		}
	}
}
