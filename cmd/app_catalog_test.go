package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestApplicationListsShowUniqueApplications verifies the Capability App table and JSON omit immutable version rows.
func TestApplicationListsShowUniqueApplications(t *testing.T) {
	// Engine returns one grouped Capability App family rather than immutable-version rows.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeGraphQLTestRequest(t, r)
		// Clean v1 app listing always scopes queries to kind: unified_app.
		if body.Variables["kind"] != "unified_app" {
			t.Errorf("unexpected kind: %#v", body.Variables)
		}
		_, _ = w.Write([]byte(`{"data":{"appFamilies":{"total":1,"items":[{"app_family_id":"family-1","name":"support:tools","version_count":2,"latest_version":"2","latest_version_id":"version-2"}]}}}`))
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"app", "list"})
	// The application appears once and exact version inspection stays under app versions list.
	if strings.Count(out, "support:tools") != 1 || strings.Contains(out, "VERSION_ID") || !strings.Contains(out, "VERSIONS") || !strings.Contains(out, "LATEST") {
		t.Fatalf("list table: %s", out)
	}

	out = runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"app", "list", "--json"})
	var page struct {
		Total int              `json:"total"`
		Items []map[string]any `json:"items"`
	}
	// JSON must remain parseable without prose mixed into the envelope.
	if err := json.Unmarshal([]byte(out), &page); err != nil {
		t.Fatal(err)
	}
	// Counts and identities must match the human application listing.
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0]["version_count"] != float64(2) || page.Items[0]["name"] != "support:tools" || page.Items[0]["latest_version"] != "2" {
		t.Fatalf("JSON: %s", out)
	}
	// A family row cannot masquerade as a particular immutable app version.
	if _, exists := page.Items[0]["app_id"]; exists {
		t.Fatalf("version identity leaked into application row: %s", out)
	}
}
