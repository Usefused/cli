package configfile_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
)

// TestParseCapabilityAppSource_ValidV1Source proves standalone .ts Capability Apps parse cleanly while ignoring retired-API mentions in comments and supporting nested template literals.
func TestParseCapabilityAppSource_ValidV1Source(t *testing.T) {
	const bt = "`"
	source := `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

// Pure capability app: bucket-free, credential-free, no useMcp/useSdk or buildUnifiedApp.
/* Also ignores block comments mentioning useBucket("default"). */
export default app("billing-ops", { version: "1.2.3-rc.1", }, () => {
  const refundInvoice = useFunction({
    description: "Verify invoice and issue refund.",
    input: z.object({ invoiceId: z.string() }),
    output: z.object({ status: z.string() }),
    async execute({ invoiceId }, { fused }) {
      const format = (v: string) => v;
      // Nested template literals, quoted backticks, object literals, and comments inside ${...} must scan cleanly.
      const label = ` + bt + `Invoice: ${format(` + bt + `#${invoiceId}` + bt + `)} ${"` + bt + `"} ${{ tag: /* useBucket */ "ok" }.tag}` + bt + `;
      void label;
      return fused.call("acme-billing:getInvoice", { invoiceId });
    },
  });
  return { refundInvoice };
});
`
	parsed, err := configfile.Parse([]byte(source), "fused/apps/billing-ops.ts")
	// Valid v1 TypeScript Capability App source must parse without error.
	if err != nil {
		t.Fatalf("Parse valid .ts Capability App failed: %v", err)
	}
	// Verify every derived UnifiedAppConfig identity and metadata field matches the TypeScript header.
	if parsed.Kind != configfile.KindUnifiedApp ||
		parsed.ConfigKey != "unified_app:billing-ops:1.2.3-rc.1" ||
		parsed.UnifiedApp.APIVersion != configfile.APIVersionV1 ||
		parsed.UnifiedApp.Name != "billing-ops" ||
		parsed.UnifiedApp.Version != "1.2.3-rc.1" ||
		parsed.UnifiedApp.Description != "" ||
		parsed.UnifiedApp.Bucket != "" ||
		parsed.UnifiedApp.Source != source {
		t.Fatalf("unexpected parsed Capability App: %#v", parsed)
	}
}

// TestParseCapabilityAppSource_SingleQuotedHeader verifies single-quoted TypeScript literals parse cleanly.
func TestParseCapabilityAppSource_SingleQuotedHeader(t *testing.T) {
	source := `import { app } from '@fused/unified-app';
export default app('customer-brief', { 'version': '1.0.0' }, () => ({}));
`
	parsed, err := configfile.Parse([]byte(source), "customer-brief.ts")
	// Single-quoted TypeScript headers are idiomatic and must parse identically to double-quoted headers.
	if err != nil {
		t.Fatalf("Parse single-quoted .ts Capability App failed: %v", err)
	}
	// Exact identity must survive normalization.
	if parsed.UnifiedApp.Name != "customer-brief" || parsed.UnifiedApp.Version != "1.0.0" {
		t.Fatalf("unexpected parsed header: %#v", parsed.UnifiedApp)
	}
}

// TestParseCapabilityAppSource_OwnerTeam verifies optional ownerTeam parses cleanly and rejects invalid slugs fail-closed.
func TestParseCapabilityAppSource_OwnerTeam(t *testing.T) {
	source := `import { app } from "@fused/unified-app";
export default app("billing-ops", { version: "1.0.0", ownerTeam: "team-billing" }, () => ({}));
`
	parsed, err := configfile.Parse([]byte(source), "fused/apps/billing-ops.ts")
	// Valid lowercase ownerTeam slug must populate UnifiedApp.OwnerTeam cleanly.
	if err != nil {
		t.Fatalf("Parse with ownerTeam failed: %v", err)
	}
	if parsed.UnifiedApp.OwnerTeam != "team-billing" {
		t.Fatalf("OwnerTeam = %q, want %q", parsed.UnifiedApp.OwnerTeam, "team-billing")
	}

	// Invalid, empty, or dynamic ownerTeam values must fail closed.
	for _, tc := range []struct {
		name   string
		source string
		want   string
	}{
		{name: "blank ownerTeam", source: `export default app("billing-ops", { version: "1.0.0", ownerTeam: "   " }, () => ({}));`, want: "non-empty team slug"},
		{name: "uppercase ownerTeam", source: `export default app("billing-ops", { version: "1.0.0", ownerTeam: "TeamBilling" }, () => ({}));`, want: "invalid Fused App ownerTeam"},
		{name: "underscore ownerTeam", source: `export default app("billing-ops", { version: "1.0.0", ownerTeam: "team_billing" }, () => ({}));`, want: "invalid Fused App ownerTeam"},
		{name: "dynamic ownerTeam", source: `const team = "platform"; export default app("billing-ops", { version: "1.0.0", ownerTeam: team }, () => ({}));`, want: "must be a static string literal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := configfile.Parse([]byte(tc.source), "fused/apps/bad.ts")
			// Every malformed ownerTeam declaration must fail locally before Engine plan.
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse(%s) err = %v, want substring %q", tc.name, err, tc.want)
			}
		})
	}
}

// TestParseCapabilityAppSource_FailClosedCases verifies every retired draft API (including inside `${...}`), forbidden app option, invalid slug, bad semver, and malformed header is rejected.
func TestParseCapabilityAppSource_FailClosedCases(t *testing.T) {
	cases := []struct {
		name   string
		source string
		want   string
	}{
		{
			name:   "empty file",
			source: "   \n\t ",
			want:   "must not be empty",
		},
		{
			name:   "oversized source",
			source: `export default app("billing-ops", { version: "1.0.0" }, () => { return "` + strings.Repeat("a", 256*1024) + `"; });`,
			want:   "exceeds maximum size",
		},
		{
			name:   "retired buildUnifiedApp",
			source: `import { buildUnifiedApp } from "@fused/unified-app"; export default buildUnifiedApp({ config: { name: "x", version: "1.0.0" } });`,
			want:   `retired API "buildUnifiedApp"`,
		},
		{
			name:   "retired useBucket",
			source: `import { app, useBucket } from "@fused/unified-app"; export default app("billing-ops", { version: "1.0.0" }, () => { useBucket("default"); return {}; });`,
			want:   `retired API "useBucket"`,
		},
		{
			name:   "retired useBucket inside template interpolation",
			source: "export default app(\"billing-ops\", { version: \"1.0.0\" }, () => { const s = `${useBucket(\"default\")}`; return { s }; });",
			want:   `retired API "useBucket"`,
		},
		{
			name:   "retired useMcp inside nested template interpolation",
			source: "export default app(\"billing-ops\", { version: \"1.0.0\" }, () => { const s = `outer ${`inner ${useMcp({})}`}`; return { s }; });",
			want:   `retired API "useMcp"`,
		},
		{
			name:   "retired useMcp",
			source: `import { app, useMcp } from "@fused/unified-app"; export default app("billing-ops", { version: "1.0.0" }, () => { useMcp({}); return {}; });`,
			want:   `retired API "useMcp"`,
		},
		{
			name:   "retired useSdk",
			source: `import { app, useSdk } from "@fused/unified-app"; export default app("billing-ops", { version: "1.0.0" }, () => { useSdk({}); return {}; });`,
			want:   `retired API "useSdk"`,
		},
		{
			name:   "description option forbidden in app header",
			source: `export default app("billing-ops", { version: "1.0.0", description: "Not allowed on app()" }, () => ({}));`,
			want:   `option "description" is forbidden`,
		},
		{
			name:   "bucket option forbidden",
			source: `export default app("billing-ops", { version: "1.0.0", bucket: "default" }, () => ({}));`,
			want:   `option "bucket" is forbidden`,
		},
		{
			name:   "unknown option key",
			source: `export default app("billing-ops", { version: "1.0.0", owner: "ops" }, () => ({}));`,
			want:   `unsupported option "owner"`,
		},
		{
			name:   "uppercase slug rejected",
			source: `export default app("BillingOps", { version: "1.0.0" }, () => ({}));`,
			want:   "invalid Fused App name",
		},
		{
			name:   "underscore slug rejected",
			source: `export default app("billing_ops", { version: "1.0.0" }, () => ({}));`,
			want:   "invalid Fused App name",
		},
		{
			name:   "trailing hyphen slug rejected",
			source: `export default app("billing-", { version: "1.0.0" }, () => ({}));`,
			want:   "invalid Fused App name",
		},
		{
			name:   "overlength slug rejected",
			source: `export default app("` + strings.Repeat("a", 65) + `", { version: "1.0.0" }, () => ({}));`,
			want:   "invalid Fused App name",
		},
		{
			name:   "floating non-semver version rejected",
			source: `export default app("billing-ops", { version: "latest" }, () => ({}));`,
			want:   "must be valid SemVer",
		},
		{
			name:   "two-part version rejected",
			source: `export default app("billing-ops", { version: "1.0" }, () => ({}));`,
			want:   "must be valid SemVer",
		},
		{
			name:   "dynamic slug variable rejected",
			source: `const slug = "billing-ops"; export default app(slug, { version: "1.0.0" }, () => ({}));`,
			want:   "must be a static slug string literal",
		},
		{
			name:   "dynamic version expression rejected",
			source: `const ver = "1.0.0"; export default app("billing-ops", { version: ver }, () => ({}));`,
			want:   "must be a static string literal",
		},
		{
			name:   "missing export default app",
			source: `export const helper = () => 1;`,
			want:   "expected export default app(",
		},
		{
			name:   "duplicate export default app",
			source: `export default app("a", { version: "1.0.0" }, () => ({})); export default app("b", { version: "1.0.0" }, () => ({}));`,
			want:   "multiple export default app",
		},
		{
			name:   "unterminated block comment",
			source: `/* never closed export default app("a", { version: "1.0.0" }, () => ({}));`,
			want:   "unterminated block comment",
		},
		{
			name:   "unterminated template literal",
			source: "export default app(\"billing-ops\", { version: \"1.0.0\" }, () => { const s = `never closed; });",
			want:   "unterminated template literal",
		},
		{
			name:   "unterminated template expression",
			source: "export default app(\"billing-ops\", { version: \"1.0.0\" }, () => { const s = `${1 + 2",
			want:   "unterminated template expression",
		},
		{
			name:   "missing factory argument",
			source: `export default app("billing-ops", { version: "1.0.0" });`,
			want:   "expected ',' after Fused App options object",
		},
	}

	for _, tc := range cases {
		// Every malformed or retired input must fail closed with an actionable diagnostic.
		t.Run(tc.name, func(t *testing.T) {
			_, err := configfile.Parse([]byte(tc.source), "fused/apps/bad.ts")
			// Absence of an error or mismatched reason indicates a fail-open parser bug.
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse(%s) err = %v, want substring %q", tc.name, err, tc.want)
			}
		})
	}
}

// TestLoadRun_DiscoversStandaloneTSCapabilityApps verifies discovery across fused/services/*.ts and fused/apps/*.ts while ignoring .d.ts files.
func TestLoadRun_DiscoversStandaloneTSCapabilityApps(t *testing.T) {
	dir := t.TempDir()
	writeRawFixture(t, dir, "fused/apps/billing-ops.ts", `export default app("billing-ops", { version: "1.0.0" }, () => ({}));`)
	writeRawFixture(t, dir, "fused/apps/support-ops.ts", `export default app("support-ops", { version: "2.0.0" }, () => ({}));`)
	writeRawFixture(t, dir, "fused/apps/types.d.ts", `export type Ignored = string;`)
	writeRawFixture(t, dir, "fused/services/stripe.ts", `export default service("stripe", { version: "1.0.0" });`)

	oldwd, err := os.Getwd()
	// Capture current directory so Cleanup restores it unconditionally.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Switch into the isolated temp project for default directory discovery.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	run, err := configfile.LoadRun("")
	// Discovery must load fused/services/*.ts plus both standalone .ts Capability Apps and skip .d.ts files.
	if err != nil {
		t.Fatalf("LoadRun failed: %v", err)
	}
	// Expect workspace + billing-ops + support-ops = 3 configs total.
	if len(run.Configs) != 3 {
		t.Fatalf("expected 3 configs, got %d: %#v", len(run.Configs), run.Configs)
	}
	// Workspace must remain first in the planning order.
	if run.Configs[0].Kind != configfile.KindWorkspace {
		t.Fatalf("first config kind = %q, want workspace", run.Configs[0].Kind)
	}
	keys := map[string]bool{
		run.Configs[1].ConfigKey: true,
		run.Configs[2].ConfigKey: true,
	}
	// Both Capability App identities must be present with exact config keys.
	if !keys["unified_app:billing-ops:1.0.0"] || !keys["unified_app:support-ops:2.0.0"] {
		t.Fatalf("unexpected Capability App keys: %#v", keys)
	}
}

// TestLoadRun_DiscoversFusedAppsWithoutDotFused verifies projects containing only fused/apps/*.ts work cleanly.
func TestLoadRun_DiscoversFusedAppsWithoutDotFused(t *testing.T) {
	dir := t.TempDir()
	writeRawFixture(t, dir, "fused/apps/billing-ops.ts", `export default app("billing-ops", { version: "1.0.0" }, () => ({}));`)

	oldwd, err := os.Getwd()
	// Capture current directory for cleanup restoration.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Enter project containing only fused/apps/.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	run, err := configfile.LoadRun("")
	// Standalone fused/apps/ projects must discover cleanly.
	if err != nil {
		t.Fatalf("LoadRun without .fused failed: %v", err)
	}
	// Verify the single TypeScript app was discovered.
	if len(run.Configs) != 1 || run.Configs[0].ConfigKey != "unified_app:billing-ops:1.0.0" {
		t.Fatalf("unexpected run configs: %#v", run.Configs)
	}
}

// TestLoadRun_RejectsDuplicateIdentityAcrossTSApps prevents split ownership of the same Capability App version across files.
func TestLoadRun_RejectsDuplicateIdentityAcrossTSApps(t *testing.T) {
	dir := t.TempDir()
	writeRawFixture(t, dir, "fused/apps/billing-ops.ts", `export default app("billing-ops", { version: "1.0.0" }, () => ({}));`)
	writeRawFixture(t, dir, "fused/apps/billing-ops-dup.ts", `export default app("billing-ops", { version: "1.0.0" }, () => ({}));`)

	oldwd, err := os.Getwd()
	// Capture working directory for cleanup restoration.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Enter temp project to trigger duplicate identity detection.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	_, err = configfile.LoadRun("")
	// Duplicate name@version across fused/apps files must fail closed.
	if err == nil || !strings.Contains(err.Error(), "duplicate config identity") {
		t.Fatalf("expected duplicate config identity error, got %v", err)
	}
}

// TestIsCapabilityAppSourcePath verifies .ts admission and .d.ts exclusion.
func TestIsCapabilityAppSourcePath(t *testing.T) {
	// Ordinary .ts files are valid Capability App source paths.
	if !configfile.IsCapabilityAppSourcePath("fused/apps/billing-ops.ts") {
		t.Fatal("expected .ts path to be admitted")
	}
	// TypeScript declaration files (.d.ts) and YAML files must never route to the TS parser.
	for _, rejected := range []string{"fused/generated/index.d.ts", "billing.D.TS", "billing.yaml", "billing.tsx"} {
		// Each non-source extension must stay excluded from TS Capability App parsing.
		if configfile.IsCapabilityAppSourcePath(rejected) {
			t.Fatalf("expected %q to be excluded", rejected)
		}
	}
}

// writeRawFixture writes exact bytes to a relative path under dir and fails the test on I/O error.
func writeRawFixture(t *testing.T, dir, rel, content string) string {
	t.Helper()
	path := filepath.Join(dir, rel)
	// Create enclosing directories for nested project layouts.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// Write exact fixture content without reformatting.
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
