package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	cliapi "github.com/Usefused/cli/internal/api"
)

// TestWebhookListSearchUsesOneEnginePage covers the real command flags without Registry/service catalogue requests.
func TestWebhookListSearchUsesOneEnginePage(t *testing.T) {
	previousFlags, previousQuery, previousService := webhookListFlags, webhookListQuery, webhookListServiceID
	// Command globals must not leak the chosen page into another test invocation.
	t.Cleanup(func() {
		webhookListFlags, webhookListQuery, webhookListServiceID = previousFlags, previousQuery, previousService
	})
	calls := 0
	// A single page response carries a public URL different from the CLI's Engine endpoint.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body := decodeTestGraphQLBody(t, r)
		// Search must reach the shared resolver as server-side filters and exact page bounds.
		if r.URL.Path != "/engine/graphql" || !strings.Contains(body.Query, "workspaceWebhookPage(") || body.Variables["search"] != "invoice" || body.Variables["limit"] != float64(5) || body.Variables["offset"] != float64(10) || body.Variables["serviceId"] != "11111111-1111-4111-8111-111111111111" {
			t.Errorf("unexpected listing request: %+v", body)
		}
		_, _ = w.Write([]byte(`{"data":{"workspaceWebhookPage":{"total":11,"items":[{"label":"invoice","callback_url":"https://public.example/webhook/invoice","delivery_mode":"direct","signature":"set"}]}}}`))
	}))
	defer server.Close()
	output := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"webhook", "list", "--search", "invoice", "--service", "11111111-1111-4111-8111-111111111111", "--limit", "5", "--offset", "10", "--json"})
	var page cliapi.WorkspaceWebhookPage
	// JSON includes filtered totals for automation and preserves canonical Engine destinations.
	if err := json.Unmarshal([]byte(output), &page); err != nil || calls != 1 || page.Total != 11 || len(page.Items) != 1 || page.Items[0].CallbackURL != "https://public.example/webhook/invoice" {
		t.Fatalf("output=%s calls=%d error=%v", output, calls, err)
	}
}

// TestWebhookListTableDisplaysLifecycleColumn verifies the LIFECYCLE column renders managed
// subscription counts alongside manual and relay registrations without exposing secrets.
func TestWebhookListTableDisplaysLifecycleColumn(t *testing.T) {
	previousFlags, previousQuery, previousService := webhookListFlags, webhookListQuery, webhookListServiceID
	// Reset and restore package-level command flags so prior Cobra runs do not leak --service or --json state.
	webhookListFlags, webhookListQuery, webhookListServiceID = listFlags{}, "", ""
	t.Cleanup(func() {
		webhookListFlags, webhookListQuery, webhookListServiceID = previousFlags, previousQuery, previousService
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeTestGraphQLBody(t, r)
		// Ensure the CLI requests lifecycle_mode and non-secret subscriptions summary fields.
		if !strings.Contains(body.Query, "lifecycle_mode") || !strings.Contains(body.Query, "subscriptions") {
			t.Errorf("expected lifecycle_mode and subscriptions in query: %s", body.Query)
		}
		_, _ = w.Write([]byte(`{"data":{"workspaceWebhookPage":{"total":3,"items":[
			{"service_ref":"@fused-team/googledrive","label":"drive-watch","callback_url":"https://public.example/webhook/a","delivery_mode":"direct","signature":"none","lifecycle_mode":"managed","subscriptions":{"active":3,"pending":0,"renew_failed":0,"reconnect_required":0},"created_at":"2026-12-24T00:00:00Z"},
			{"service_ref":"@fused-team/msgraph","label":"graph-watch","callback_url":"https://public.example/webhook/b","delivery_mode":"direct","signature":"none","lifecycle_mode":"managed","subscriptions":{"active":2,"pending":1,"renew_failed":1,"reconnect_required":1},"created_at":"2026-12-24T00:00:00Z"},
			{"service_ref":"@fused-team/github","label":"manual-hook","callback_url":"https://public.example/webhook/c","delivery_mode":"direct","signature":"set","lifecycle_mode":"manual","created_at":"2026-12-24T00:00:00Z"}
		]}}}`))
	}))
	defer server.Close()
	output := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"webhook", "list", "--json=false", "--service=", "--search="})
	for _, want := range []string{
		"LIFECYCLE",
		"managed (3 active)",
		"managed (2 active, 1 pending, 2 failing)",
		"manual",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("expected %q in webhook list output:\n%s", want, output)
		}
	}
}
