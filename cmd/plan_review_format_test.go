package cmd

import (
	"bytes"
	"strings"
	"testing"
)

// TestFormatEntryAccessReviewItemAndPrintPlanSummary verifies readable '+ entry → ops' rendering alongside JSON fallbacks.
func TestFormatEntryAccessReviewItemAndPrintPlanSummary(t *testing.T) {
	summary := map[string]interface{}{
		"review": map[string]interface{}{
			"public_operations": []interface{}{"billing:createInvoice"},
			"internal_access": []interface{}{
				map[string]interface{}{
					"entry_id":  "createInvoice",
					"change":    "added",
					"added_ops": []interface{}{"stripe:createCharge", "slack:postMessage"},
				},
				map[string]interface{}{
					"entry_id":     "syncCustomer",
					"change":       "changed",
					"added_ops":    []interface{}{"crm:upsert"},
					"removed_ops":  []interface{}{"crm:legacyUpdate"},
					"added_apps":   []interface{}{"audit-log:write"},
					"removed_apps": []interface{}{"old-audit:write"},
				},
				map[string]interface{}{
					"entry_id": "healthCheck",
					"change":   "removed",
				},
				map[string]interface{}{
					"unrelated": "stays-json",
				},
			},
			"removals": []interface{}{},
		},
	}

	var out bytes.Buffer
	// Review summary rendering must format all recognized review sections cleanly.
	if err := printPlanSummary(&out, summary); err != nil {
		t.Fatalf("printPlanSummary() failed: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"Review diff:",
		"  Public operations:",
		"    - billing:createInvoice",
		"  Internal access:",
		"    - + createInvoice → stripe:createCharge, slack:postMessage",
		"    - ~ syncCustomer → +crm:upsert, -crm:legacyUpdate, +app:audit-log:write, -app:old-audit:write",
		"    - - healthCheck",
		`    - {"unrelated":"stays-json"}`,
		"  Removals:",
		"    (none)",
	} {
		// Each formatted line confirms exact arrow, sign, and fallback behavior.
		if !strings.Contains(got, want) {
			t.Fatalf("rendered plan review missing %q:\n%s", want, got)
		}
	}

	// Non-review summaries continue using indented JSON output without regressions.
	var plainOut bytes.Buffer
	if err := printPlanSummary(&plainOut, map[string]interface{}{"action": "create"}); err != nil {
		t.Fatalf("printPlanSummary(plain) failed: %v", err)
	}
	if !strings.Contains(plainOut.String(), "Plan summary:") || !strings.Contains(plainOut.String(), `"action": "create"`) {
		t.Fatalf("unexpected plain summary output:\n%s", plainOut.String())
	}
}
