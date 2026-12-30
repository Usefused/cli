package cmd

import (
	"path/filepath"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
)

// TestParseServiceSelectorSupportsCanonicalProviderForms locks one grammar across service add, sync, and buckets.
func TestParseServiceSelectorSupportsCanonicalProviderForms(t *testing.T) {
	tests := []struct {
		value       string
		require     bool
		wantName    string
		wantVersion string
	}{
		{value: "stripe@v1", wantName: "stripe", wantVersion: "v1"},
		{value: "@google/drive@v3", require: true, wantName: "@google/drive", wantVersion: "v3"},
		{value: "@google/drive", wantName: "@google/drive"},
	}
	for _, test := range tests {
		got, err := parseServiceSelector(test.value, test.require)
		// Each accepted spelling must preserve both sides of the service-version identity exactly.
		if err != nil || got.name != test.wantName || got.version != test.wantVersion {
			t.Fatalf("parseServiceSelector(%q) = %#v, %v", test.value, got, err)
		}
	}
	for _, value := range []string{"stripe@", "stripe@v1@v2", "stripe@v1=v2", "stripe=v1", "@google/drive=v3", ""} {
		// Malformed separators and empty identities must fail before config mutation.
		if _, err := parseServiceSelector(value, false); err == nil {
			t.Fatalf("parseServiceSelector(%q) unexpectedly succeeded", value)
		}
	}
}

// TestScaffoldTargetPathUsesV1TypeScriptKindDirectories verifies conventional fused/<kind>/*.ts paths and rejects YAML workspace scaffolds.
func TestScaffoldTargetPathUsesV1TypeScriptKindDirectories(t *testing.T) {
	tests := []struct {
		kind configfile.ConfigKind
		name string
		want string
	}{
		{kind: configfile.KindServices, name: "stripe", want: filepath.Join("fused", "services", "stripe.ts")},
		{kind: configfile.KindUnifiedApp, name: "billing-ops", want: filepath.Join("fused", "apps", "billing-ops.ts")},
		{kind: configfile.KindUnifiedApp, name: "support/billing", want: filepath.Join("fused", "apps", "support-billing.ts")},
		{kind: configfile.KindGrant, name: "billing-worker", want: filepath.Join("fused", "grants", "billing-worker.ts")},
	}
	for _, test := range tests {
		got, err := scaffoldTargetPath(test.kind, test.name, "")
		// Conventional TypeScript path computation must succeed for every supported v1 kind.
		if err != nil {
			t.Fatal(err)
		}
		// Exact conventional paths keep init output aligned with LoadRun discovery.
		if got != test.want {
			t.Errorf("target path = %q, want %q", got, test.want)
		}
	}
	// Legacy workspace YAML scaffold kind must be rejected fail-closed.
	if _, err := scaffoldTargetPath(configfile.KindWorkspace, "workspace", ""); err == nil {
		t.Fatal("expected KindWorkspace scaffold target path to be rejected in TypeScript-only Fused v1")
	}
}
