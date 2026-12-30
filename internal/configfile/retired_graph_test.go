package configfile

import (
	"strings"
	"testing"
)

// TestRetiredYAMLAndNonTSConfigsRejected ensures .yaml, .yml, and .json Fused configs fail closed with actionable guidance.
func TestRetiredYAMLAndNonTSConfigsRejected(t *testing.T) {
	cases := []struct {
		name      string
		path      string
		document  string
		wantError string
	}{
		{
			name:      "workspace yaml rejected",
			path:      ".fused/workspace.yaml",
			document:  "apiVersion: fused/v1\nkind: workspace\nservices: {}\n",
			wantError: YAMLNotSupportedMessage,
		},
		{
			name:      "service yml rejected",
			path:      ".fused/services/stripe.yml",
			document:  "apiVersion: fused/v1\ntype: services\nservices: {}\n",
			wantError: YAMLNotSupportedMessage,
		},
		{
			name:      "retired sdk yaml rejected",
			path:      "test.yaml",
			document:  "apiVersion: fused/v1\nkind: sdk\nname: billing\nversion: 1.0.0\n",
			wantError: YAMLNotSupportedMessage,
		},
		{
			name:      "non-ts json rejected",
			path:      "workspace.json",
			document:  `{"apiVersion":"fused/v1","kind":"workspace","services":{}}`,
			wantError: "must be TypeScript modules (.ts)",
		},
		{
			name:      "declaration file rejected",
			path:      "fused/generated/services.d.ts",
			document:  `declare module "@fused/services" {}`,
			wantError: "must be TypeScript modules (.ts)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.document), tc.path)
			// YAML and non-TS config files must fail closed immediately with actionable migration errors.
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("Parse(%s) error = %v, want substring %q", tc.path, err, tc.wantError)
			}
		})
	}
}
