package configfile_test

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
)

// TestParseGrantSource_FullOptionsAndAllTrustPresets verifies all Grant fields and all four trust.* presets compile to exact Engine wire shapes.
func TestParseGrantSource_FullOptionsAndAllTrustPresets(t *testing.T) {
	source := `import { grant, trust } from "@fused/runtime";

// Full-featured Execution Grant exercising every static option and all four OIDC trust presets.
export default grant("checkout-backend", {
  bucket: "prod-billing",
  ownerTeam: "checkout-devs",
  serviceBuckets: {
    slack: "support-slack",
  },
  webhookBuckets: {
    github: "org-github",
  },
  allow: [
    "acme-billing:getInvoice",
    "billing-ops:refundInvoice",
  ],
  events: ["github:push"],
  transports: ["runtime", "mcp"],
  versionPins: {
    "acme-billing": "1.0.0",
  },
  bindingMode: "dynamic",
  actorMode: "required",
  defaultTtl: "10m",
  maxTtl: 900,
  capTtlToSubjectExp: true,
  allowStaticTokens: false,
  allowDeveloperMint: true,
  canDelegate: true,
  maxChildTtl: "5m",
  rateLimitRpm: 120,
  concurrencyLimit: 8,
  trust: [
    trust.github({
      name: "ci-deploy",
      ownerId: "12345678",
      repo: "acme-corp/checkout-api",
      env: ["production", "prod-canary"],
      ref: "refs/heads/main",
      workflowRef: "acme-corp/checkout-api/.github/workflows/deploy.yml@refs/heads/main",
      maxTtl: "10m",
    }),
    trust.k8s({
      name: "checkout-pod",
      provider: "k8s-prod",
      namespace: "payments",
      serviceAccount: "checkout-worker",
      actorProvider: "okta-users",
      actorAudience: "https://engine.acme.internal",
      actorClaimKey: "sub",
    }),
    trust.gcp({
      name: "gcp-worker",
      email: "checkout@acme.iam.gserviceaccount.com",
    }),
    trust.oidc({
      name: "custom-okta",
      provider: "okta-workloads",
      claims: {
        sub: "svc-checkout",
        verified: true,
      },
      claimRules: [
        { claim: "groups", op: "contains", value: "eng-payments" },
        { path: ["org", "tier"], op: "in", values: ["prod", "staging"] },
      ],
      actorClaimRules: [
        { claim: "email_verified", op: "eq", value: true },
      ],
    }),
  ],
});
`
	parsed, err := configfile.Parse([]byte(source), "fused/grants/checkout-backend.ts")
	// Valid Grant TypeScript source must parse without error.
	if err != nil {
		t.Fatalf("Parse valid Grant .ts failed: %v", err)
	}
	if parsed.Kind != configfile.KindGrant || parsed.ConfigKey != "grant:checkout-backend" || parsed.Grant == nil {
		t.Fatalf("unexpected parsed Grant envelope: %#v", parsed)
	}

	g := parsed.Grant
	// Verify scalar metadata, TTLs, booleans, and quotas lowered accurately.
	if g.APIVersion != configfile.APIVersionV1 || g.Kind != configfile.KindGrant || g.Name != "checkout-backend" ||
		g.OwnerTeam != "checkout-devs" || g.DefaultBucket != "prod-billing" || g.DefaultBucketID != "" ||
		g.BindingMode != "dynamic" || g.ActorMode != "required" {
		t.Fatalf("unexpected Grant scalar fields: %#v", g)
	}
	if g.DefaultTTLSec == nil || *g.DefaultTTLSec != 600 || g.MaxTTLSec == nil || *g.MaxTTLSec != 900 || g.MaxChildTTLSec == nil || *g.MaxChildTTLSec != 300 {
		t.Fatalf("unexpected Grant TTLs: default=%v max=%v child=%v", g.DefaultTTLSec, g.MaxTTLSec, g.MaxChildTTLSec)
	}
	if g.RateLimitRPM == nil || *g.RateLimitRPM != 120 || g.ConcurrencyLimit == nil || *g.ConcurrencyLimit != 8 {
		t.Fatalf("unexpected Grant quotas: rpm=%v conc=%v", g.RateLimitRPM, g.ConcurrencyLimit)
	}
	if g.CapTTLToSubjectExp == nil || !*g.CapTTLToSubjectExp || g.AllowStaticTokens == nil || *g.AllowStaticTokens ||
		g.AllowDeveloperMint == nil || !*g.AllowDeveloperMint || g.CanDelegate == nil || !*g.CanDelegate {
		t.Fatalf("unexpected Grant booleans: %#v", g)
	}
	// Verify all four compiled trust bindings match Engine's exact ClaimRule schema.
	if len(g.OIDCBindings) != 4 {
		t.Fatalf("expected 4 OIDC bindings, got %d", len(g.OIDCBindings))
	}

	// 1. GitHub preset defaults to github-actions and emits repository_owner_id, repository, job_workflow_ref, environment (in), ref (eq).
	gh := g.OIDCBindings[0]
	if gh.Name != "ci-deploy" || gh.OIDCProviderID != "github-actions" || gh.MaxTTLOverrideSec == nil || *gh.MaxTTLOverrideSec != 600 {
		t.Fatalf("unexpected github binding header: %#v", gh)
	}
	if len(gh.ClaimRules) != 5 || gh.ClaimRules[0].Claim != "repository_owner_id" || gh.ClaimRules[1].Claim != "repository" ||
		gh.ClaimRules[2].Claim != "job_workflow_ref" || gh.ClaimRules[3].Claim != "environment" || gh.ClaimRules[3].Op != "in" ||
		gh.ClaimRules[4].Claim != "ref" || gh.ClaimRules[4].Op != "eq" {
		t.Fatalf("unexpected github claim rules: %#v", gh.ClaimRules)
	}

	// 2. K8s preset compiles nested kubernetes.io namespace + serviceaccount.name paths plus actor fields.
	k8s := g.OIDCBindings[1]
	wantK8sRules := []configfile.GrantClaimRule{
		{Path: []string{"kubernetes.io", "namespace"}, Op: "eq", Value: "payments"},
		{Path: []string{"kubernetes.io", "serviceaccount", "name"}, Op: "eq", Value: "checkout-worker"},
	}
	if k8s.OIDCProviderID != "k8s-prod" || k8s.ActorProviderID != "okta-users" || k8s.ActorExpectedAudience != "https://engine.acme.internal" || k8s.ActorEndUserRefClaim != "sub" || !reflect.DeepEqual(k8s.ClaimRules, wantK8sRules) {
		t.Fatalf("unexpected k8s binding: %#v", k8s)
	}

	// 3. GCP preset defaults to "gcp" and pairs email with strict boolean email_verified == true.
	gcp := g.OIDCBindings[2]
	wantGCPRules := []configfile.GrantClaimRule{
		{Claim: "email", Op: "eq", Value: "checkout@acme.iam.gserviceaccount.com"},
		{Claim: "email_verified", Op: "eq", Value: true},
	}
	if gcp.OIDCProviderID != "gcp" || !reflect.DeepEqual(gcp.ClaimRules, wantGCPRules) {
		t.Fatalf("unexpected gcp binding: %#v", gcp)
	}

	// 4. Generic OIDC preset compiles sorted claims map to eq rules followed by raw claimRules and actorClaimRules.
	oidc := g.OIDCBindings[3]
	if oidc.OIDCProviderID != "okta-workloads" || len(oidc.ClaimRules) != 4 || oidc.ClaimRules[0].Claim != "sub" || oidc.ClaimRules[1].Claim != "verified" || oidc.ClaimRules[2].Op != "contains" || oidc.ClaimRules[3].Op != "in" || len(oidc.ActorClaimRules) != 1 {
		t.Fatalf("unexpected oidc binding: %#v", oidc)
	}

	// Verify wire JSON uses Engine's exact snake_case property names.
	raw, err := json.Marshal(g)
	if err != nil {
		t.Fatalf("marshal GrantConfig: %v", err)
	}
	for _, wantKey := range []string{`"apiVersion":"fused/v1"`, `"kind":"grant"`, `"owner_team":"checkout-devs"`, `"default_bucket":"prod-billing"`, `"oidc_bindings":[`, `"allow_developer_mint":true`} {
		if !strings.Contains(string(raw), wantKey) {
			t.Fatalf("marshaled GrantConfig missing %s: %s", wantKey, raw)
		}
	}
}

// TestParseGrantSource_BucketUUIDRouting verifies UUID bucket values map to default_bucket_id while slugs map to default_bucket.
func TestParseGrantSource_BucketUUIDRouting(t *testing.T) {
	source := `export default grant("uuid-bucket-grant", {
  bucket: "11111111-1111-4111-8111-111111111111",
  allow: ["acme-billing:getInvoice"],
});`
	parsed, err := configfile.Parse([]byte(source), "fused/grants/uuid-bucket.ts")
	// UUID bucket literals must route to default_bucket_id cleanly.
	if err != nil {
		t.Fatalf("Parse UUID bucket grant failed: %v", err)
	}
	if parsed.Grant.DefaultBucketID != "11111111-1111-4111-8111-111111111111" || parsed.Grant.DefaultBucket != "" {
		t.Fatalf("unexpected bucket routing: id=%q slug=%q", parsed.Grant.DefaultBucketID, parsed.Grant.DefaultBucket)
	}
}

// TestParseGrantSource_GenericCatalogTypeArg verifies `export default grant<FusedCatalog>(...)` parses identically to untyped calls.
func TestParseGrantSource_GenericCatalogTypeArg(t *testing.T) {
	source := `import { grant } from "@fused/runtime";
import type { FusedCatalog } from "../.fused/catalog";

export default grant<FusedCatalog>("typed-checkout", {
  bucket: "prod-billing",
  allow: ["acme-billing:getInvoice"],
});`
	parsed, err := configfile.Parse([]byte(source), "fused/grants/typed-checkout.ts")
	// Generic catalog type parameters must be skipped transparently during static parsing.
	if err != nil {
		t.Fatalf("Parse generic grant failed: %v", err)
	}
	// Verify parsed identity and scope match the declared Grant options.
	if parsed.ConfigKey != "grant:typed-checkout" || parsed.Grant.DefaultBucket != "prod-billing" {
		t.Fatalf("unexpected parsed generic grant: %#v", parsed.Grant)
	}
}

// TestParseGrantSource_FailClosedCases verifies every anti-confused-deputy guardrail and invalid Grant option fails locally.
func TestParseGrantSource_FailClosedCases(t *testing.T) {
	cases := []struct {
		name   string
		source string
		want   string
	}{
		{name: "empty file", source: "   \n ", want: "must not be empty"},
		{name: "missing allow and events", source: `export default grant("empty-grant", { bucket: "default" });`, want: "requires at least one allow operation or webhook event"},
		{name: "nil bucket uuid", source: `export default grant("g", { bucket: "00000000-0000-0000-0000-000000000000", allow: ["a:b"] });`, want: "cannot be the nil UUID"},
		{name: "invalid ownerTeam", source: `export default grant("g", { ownerTeam: "Bad Team", allow: ["a:b"] });`, want: "owner_team"},
		{name: "unsupported transport", source: `export default grant("g", { allow: ["a:b"], transports: ["grpc"] });`, want: "unsupported transport"},
		{name: "unsupported actorMode", source: `export default grant("g", { allow: ["a:b"], actorMode: "always" });`, want: "unsupported actor_mode"},
		{name: "inverted ttl bounds", source: `export default grant("g", { allow: ["a:b"], defaultTtl: "20m", maxTtl: "10m" });`, want: "cannot exceed max_ttl_sec"},
		{name: "child ttl exceeds max ttl", source: `export default grant("g", { allow: ["a:b"], maxTtl: "10m", maxChildTtl: "15m" });`, want: "max_child_ttl_sec"},
		{name: "unknown grant option", source: `export default grant("g", { allow: ["a:b"], secret: "nope" });`, want: `unsupported option "secret"`},
		{name: "github missing immutable id", source: `export default grant("g", { allow: ["a:b"], trust: [trust.github({ name: "gh", repo: "acme/api" })] });`, want: "requires ownerId or repoId"},
		{name: "github missing repo scope", source: `export default grant("g", { allow: ["a:b"], trust: [trust.github({ name: "gh", ownerId: "123" })] });`, want: "requires repo, repoId, or workflowRef"},
		{name: "k8s missing provider", source: `export default grant("g", { allow: ["a:b"], trust: [trust.k8s({ name: "pod", namespace: "prod", serviceAccount: "api" })] });`, want: "requires provider"},
		{name: "k8s wildcard namespace", source: `export default grant("g", { allow: ["a:b"], trust: [trust.k8s({ name: "pod", provider: "k8s", namespace: "*", serviceAccount: "api" })] });`, want: "without wildcards"},
		{name: "gcp missing sub and email", source: `export default grant("g", { allow: ["a:b"], trust: [trust.gcp({ name: "w" })] });`, want: "requires sub or email"},
		{name: "oidc empty rules", source: `export default grant("g", { allow: ["a:b"], trust: [trust.oidc({ name: "o", provider: "okta" })] });`, want: "at least one claims or claimRules"},
		{name: "oidc regex op rejected", source: `export default grant("g", { allow: ["a:b"], trust: [trust.oidc({ name: "o", provider: "okta", claimRules: [{ claim: "sub", op: "regex", value: ".*" }] })] });`, want: `unsupported op "regex"`},
		{name: "duplicate trust binding name", source: `export default grant("g", { allow: ["a:b"], trust: [trust.gcp({ name: "dup", sub: "1" }), trust.gcp({ name: "dup", sub: "2" })] });`, want: `duplicate OIDC trust binding name "dup"`},
		{name: "unsupported trust preset", source: `export default grant("g", { allow: ["a:b"], trust: [trust.aws({ name: "a" })] });`, want: `unsupported trust preset "aws"`},
	}

	for _, tc := range cases {
		// Every invalid or confused-deputy grant declaration must fail locally before Engine plan.
		t.Run(tc.name, func(t *testing.T) {
			_, err := configfile.Parse([]byte(tc.source), "fused/grants/bad.ts")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse(%s) err = %v, want substring %q", tc.name, err, tc.want)
			}
		})
	}
}

// TestLoadRun_DiscoversServicesAppsThenGrantsInOrder verifies discovery order and duplicate Grant identity rejection.
func TestLoadRun_DiscoversServicesAppsThenGrantsInOrder(t *testing.T) {
	dir := t.TempDir()
	// Include a valid single-declaration service module alongside app and grant fixtures.
	writeRawFixture(t, dir, "fused/services/acme-billing.ts", `export default service("acme-billing", { from: { engine: "acme-billing" }, version: "1.0.0", ownerTeam: "team-billing" });`)
	writeRawFixture(t, dir, "fused/apps/billing-ops.ts", `export default app("billing-ops", { version: "1.0.0", ownerTeam: "team-billing" }, () => ({}));`)
	writeRawFixture(t, dir, "fused/grants/checkout.ts", `export default grant("checkout", { bucket: "prod", allow: ["acme-billing:getInvoice", "billing-ops:refundInvoice"] });`)
	writeRawFixture(t, dir, "fused/grants/ignored.d.ts", `export type Ignored = string;`)

	oldwd, err := os.Getwd()
	// Capture working directory so Cleanup restores it unconditionally.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	run, err := configfile.LoadRun("")
	// Discovery must load services (workspace) first, apps second, and grants last while skipping .d.ts files.
	if err != nil {
		t.Fatalf("LoadRun failed: %v", err)
	}
	if len(run.Configs) != 3 {
		t.Fatalf("expected 3 configs, got %d: %#v", len(run.Configs), run.Configs)
	}
	if run.Configs[0].Kind != configfile.KindWorkspace || run.Configs[1].Kind != configfile.KindUnifiedApp || run.Configs[2].Kind != configfile.KindGrant {
		t.Fatalf("unexpected discovery order: [%s, %s, %s]", run.Configs[0].Kind, run.Configs[1].Kind, run.Configs[2].Kind)
	}

	// Duplicate Grant name across two files must fail closed.
	writeRawFixture(t, dir, "fused/grants/checkout-dup.ts", `export default grant("checkout", { bucket: "prod", allow: ["acme-billing:getInvoice"] });`)
	if _, err := configfile.LoadRun(""); err == nil || !strings.Contains(err.Error(), `duplicate config identity "grant:checkout"`) {
		t.Fatalf("expected duplicate grant identity error, got %v", err)
	}
}

// TestParseGrantSourceScopedProviderTargets verifies `@<provider>/<slug>` targets parse cleanly
// across allow, events (default and named webhooks), versionPins, serviceBuckets, and webhookBuckets.
func TestParseGrantSourceScopedProviderTargets(t *testing.T) {
	source := `import { grant } from "@fused/runtime";

export default grant("stripe-scoped", {
  bucket: "prod",
  allow: [
    "@local/stripe:GetWebhookEndpoints",
    "@acme/billing:*",
  ],
  events: [
    "@local/stripe:invoice.paid",
    "@local/stripe/eu-prod:invoice.paid",
  ],
  versionPins: {
    "@local/stripe": "1.0.0",
    "@acme/billing": "2",
  },
  serviceBuckets: {
    "@local/stripe": "stripe-prod",
  },
  webhookBuckets: {
    "@local/stripe": "stripe-hooks",
  },
});
`
	parsed, err := configfile.ParseGrantSource([]byte(source), "fused/grants/stripe-scoped.ts")
	// Scoped provider targets must round-trip intact through Grant TypeScript parsing and validation.
	if err != nil {
		t.Fatalf("ParseGrantSource(scoped) failed: %v", err)
	}
	if len(parsed.Grant.Allow) != 2 || parsed.Grant.Allow[0] != "@local/stripe:GetWebhookEndpoints" || parsed.Grant.Allow[1] != "@acme/billing:*" {
		t.Fatalf("unexpected scoped allow list: %#v", parsed.Grant.Allow)
	}
	if len(parsed.Grant.Events) != 2 || parsed.Grant.Events[1] != "@local/stripe/eu-prod:invoice.paid" {
		t.Fatalf("unexpected scoped events list: %#v", parsed.Grant.Events)
	}
	if parsed.Grant.VersionPins["@local/stripe"] != "1.0.0" || parsed.Grant.ServiceBuckets["@local/stripe"] != "stripe-prod" || parsed.Grant.WebhookBuckets["@local/stripe"] != "stripe-hooks" {
		t.Fatalf("unexpected scoped pin/bucket maps: pins=%#v svc=%#v hooks=%#v", parsed.Grant.VersionPins, parsed.Grant.ServiceBuckets, parsed.Grant.WebhookBuckets)
	}
}

// TestParseGrantSourceSurfaceQualifiedTargets verifies `/mcp` and `/a2a` operation targets (including wildcards and
// scoped `@provider/slug` refs) parse cleanly while rejecting unknown surfaces and surface-suffixed versionPins/serviceBuckets.
func TestParseGrantSourceSurfaceQualifiedTargets(t *testing.T) {
	source := `import { grant } from "@fused/runtime";

export default grant("multi-surface-demo", {
  bucket: "default",
  serviceBuckets: {
    "github-mcp": "github-oauth",
    "@acme/billing": "billing-prod",
  },
  versionPins: {
    "github-mcp": "1.0.0",
    "@acme/billing": "2",
  },
  allow: [
    "stripe:GetPaymentLinks",
    "stripe/mcp:get_stripe_account_info",
    "github-mcp:get_me",
    "github-mcp/mcp:get_me",
    "github-mcp/mcp:*",
    "@acme/billing/mcp:search_invoices",
    "@acme/billing/mcp:*",
    "dispute-agent/a2a:sendMessage",
    "dispute-agent/a2a:*",
    "@acme/agent/a2a:getTask",
  ],
});
`
	parsed, err := configfile.ParseGrantSource([]byte(source), "fused/grants/multi-surface-demo.ts")
	// Valid surface-qualified allow entries with base-target serviceBuckets and versionPins must parse cleanly.
	if err != nil {
		t.Fatalf("ParseGrantSource(surface-qualified) failed: %v", err)
	}
	if len(parsed.Grant.Allow) != 10 || parsed.Grant.Allow[3] != "github-mcp/mcp:get_me" || parsed.Grant.Allow[7] != "dispute-agent/a2a:sendMessage" {
		t.Fatalf("unexpected parsed surface-qualified allow list: %#v", parsed.Grant.Allow)
	}

	// Verify SplitOperationTarget and FormatOperationTarget directly across valid and invalid inputs.
	base, surf, hasSurf, ok := configfile.SplitOperationTarget("@acme/billing/mcp")
	if !ok || !hasSurf || base != "@acme/billing" || surf != configfile.OperationSurfaceMCP {
		t.Fatalf("SplitOperationTarget(@acme/billing/mcp) = (%q, %q, %t, %t)", base, surf, hasSurf, ok)
	}
	if got := configfile.FormatOperationTarget(base, surf); got != "@acme/billing/mcp" {
		t.Fatalf("FormatOperationTarget = %q, want @acme/billing/mcp", got)
	}

	// Reject malformed allow targets, unknown secondary surfaces, inline version pins, and surface-suffixed maps fail-closed.
	badCases := []struct {
		name   string
		source string
		want   string
	}{
		{name: "unknown surface on plain target", source: `export default grant("g", { allow: ["stripe/graphql:list"] });`, want: "invalid target"},
		{name: "unknown surface on scoped target", source: `export default grant("g", { allow: ["@acme/stripe/rest:list"] });`, want: "invalid target"},
		{name: "extra slash after mcp", source: `export default grant("g", { allow: ["stripe/mcp/tools:list"] });`, want: "invalid target"},
		{name: "inline version pin rejected", source: `export default grant("g", { allow: ["stripe@1.0.0/mcp:list"] });`, want: "invalid target"},
		{name: "missing colon delimiter", source: `export default grant("g", { allow: ["stripe/mcp"] });`, want: "must match <target>[/mcp|/a2a]:<operation>"},
		{name: "empty activity after colon", source: `export default grant("g", { allow: ["stripe/mcp:"] });`, want: "must match <target>[/mcp|/a2a]:<operation>"},
		{name: "surface suffix in versionPins rejected", source: `export default grant("g", { allow: ["stripe/mcp:*"], versionPins: { "stripe/mcp": "1.0.0" } });`, want: `without /mcp`},
		{name: "surface suffix in serviceBuckets rejected", source: `export default grant("g", { allow: ["dispute-agent/a2a:*"], serviceBuckets: { "dispute-agent/a2a": "default" } });`, want: `without /a2a`},
	}
	for _, tc := range badCases {
		// Each invalid surface declaration must fail closed before reaching Engine.
		t.Run(tc.name, func(t *testing.T) {
			_, parseErr := configfile.ParseGrantSource([]byte(tc.source), "fused/grants/bad-surface.ts")
			if parseErr == nil || !strings.Contains(parseErr.Error(), tc.want) {
				t.Fatalf("ParseGrantSource(%s) err = %v, want substring %q", tc.name, parseErr, tc.want)
			}
		})
	}
}
