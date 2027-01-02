package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	cliapi "github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/cataloggen"
	"github.com/Usefused/cli/internal/configfile"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"
)

// mockOperationFinderClient records search, Fused App, and detail calls deterministically for TUI unit tests.
type mockOperationFinderClient struct {
	mu                sync.Mutex
	workspaceServices []cliapi.WorkspaceService
	appFamilies       []cliapi.ApplicationSummary
	appVersions       map[string][]cliapi.AppSummary
	appsByID          map[string]*cliapi.AppSummary
	serviceInfos      map[string]*cliapi.ServiceInfo
	versionSummaries  map[string][]cliapi.ServiceVersionSummary
	searchResults     map[string][]cliapi.Integration
	searchHandler     func(serviceID, version, q string, opts cliapi.PageOptions) ([]cliapi.Integration, error)
	details           map[string]*cliapi.ServiceOperationDetail
	searchCalls       []mockSearchCall
	detailCalls       []string
}

// mockSearchCall captures one SearchEndpointsPage invocation for exact scope and pagination assertions.
type mockSearchCall struct {
	serviceID string
	version   string
	query     string
	limit     int
}

// ListWorkspaceServices returns the configured workspace service fixtures.
func (m *mockOperationFinderClient) ListWorkspaceServices(_ ...string) ([]cliapi.WorkspaceService, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]cliapi.WorkspaceService(nil), m.workspaceServices...), nil
}

// ListApplications returns the configured Fused App family fixtures.
func (m *mockOperationFinderClient) ListApplications(_ string, _ cliapi.PageOptions) (*cliapi.ApplicationPage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := append([]cliapi.ApplicationSummary(nil), m.appFamilies...)
	return &cliapi.ApplicationPage{Items: items, Total: len(items)}, nil
}

// ListAppVersions returns the configured Fused App version fixtures for reference.
func (m *mockOperationFinderClient) ListAppVersions(_, reference string, _ cliapi.PageOptions) (*cliapi.AppSummaryPage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := append([]cliapi.AppSummary(nil), m.appVersions[reference]...)
	return &cliapi.AppSummaryPage{Items: items, Total: len(items)}, nil
}

// GetApp returns the configured Fused App version detail (including entries) by version ID.
func (m *mockOperationFinderClient) GetApp(appID string) (*cliapi.AppSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	app := m.appsByID[appID]
	// Return a clear not-found error when no app fixture exists for appID.
	if app == nil {
		return nil, errors.New("app not found")
	}
	copied := *app
	return &copied, nil
}

// GetServiceInfo returns the configured Registry service metadata for serviceSlug.
func (m *mockOperationFinderClient) GetServiceInfo(serviceSlug string) (*cliapi.ServiceInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.serviceInfos[serviceSlug], nil
}

// ServiceVersionSummaries returns the configured Registry version summaries for serviceSlug.
func (m *mockOperationFinderClient) ServiceVersionSummaries(serviceSlug string) ([]cliapi.ServiceVersionSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]cliapi.ServiceVersionSummary(nil), m.versionSummaries[serviceSlug]...), nil
}

// SearchEndpointsPage records search arguments and returns matching mock operations.
func (m *mockOperationFinderClient) SearchEndpointsPage(serviceID, version, q string, opts cliapi.PageOptions) ([]cliapi.Integration, error) {
	m.mu.Lock()
	m.searchCalls = append(m.searchCalls, mockSearchCall{
		serviceID: serviceID,
		version:   version,
		query:     q,
		limit:     opts.Limit,
	})
	handler := m.searchHandler
	results := m.searchResults[serviceID+"@"+version]
	m.mu.Unlock()

	// Allow specialized test fixtures to customize search matching or errors dynamically.
	if handler != nil {
		return handler(serviceID, version, q, opts)
	}
	needle := strings.ToLower(strings.TrimSpace(q))
	filtered := make([]cliapi.Integration, 0, len(results))
	for _, op := range results {
		haystack := strings.ToLower(op.Name + " " + op.Path + " " + op.Description)
		// Empty queries return every row in stable order; non-empty queries match any token across fields.
		if needle == "" || strings.Contains(haystack, needle) || matchesAnyQueryWord(haystack, needle) {
			filtered = append(filtered, op)
		}
	}
	// Honor the requested bounded page limit identically to Registry's searchEndpoints resolver.
	if opts.Limit > 0 && len(filtered) > opts.Limit {
		filtered = filtered[:opts.Limit]
	}
	return filtered, nil
}

// GetServiceOperation records lazy detail fetches and returns the exact fixture keyed by serviceID@version:name.
func (m *mockOperationFinderClient) GetServiceOperation(serviceID, version, operationName string, options cliapi.ServiceOperationDetailOptions) (*cliapi.ServiceOperationDetail, error) {
	key := serviceID + "@" + version + ":" + operationName
	m.mu.Lock()
	m.detailCalls = append(m.detailCalls, key)
	detail := m.details[key]
	m.mu.Unlock()
	// Finder detail reads must opt into request and response schemas for snippet and surgical sync fidelity.
	if !options.IncludeRequest || !options.IncludeResponses {
		return nil, errors.New("expected IncludeRequest and IncludeResponses to be true")
	}
	// Simulate Registry's missing operation error when no fixture matches.
	if detail == nil {
		return nil, errors.New("operation not found")
	}
	return detail, nil
}

// matchesAnyQueryWord reports whether at least one whitespace-separated word of query occurs in haystack.
func matchesAnyQueryWord(haystack, query string) bool {
	for _, word := range strings.Fields(query) {
		// Any matching word simulates server-side full-text/trigram recall for multi-word queries.
		if strings.Contains(haystack, word) {
			return true
		}
	}
	return false
}

// TestParseFinderQuery verifies `<service>:`, `<service>:<fuzzy>`, `@provider/slug:<fuzzy>`, and bare fuzzy queries.
func TestParseFinderQuery(t *testing.T) {
	tests := []struct {
		raw        string
		hasService bool
		service    string
		opQuery    string
	}{
		{raw: "stripe:", hasService: true, service: "stripe", opQuery: ""},
		{raw: "stripe:refund", hasService: true, service: "stripe", opQuery: "refund"},
		{raw: " stripe : refund invoice ", hasService: true, service: "stripe", opQuery: "refund invoice"},
		{raw: "@acme/billing:", hasService: true, service: "@acme/billing", opQuery: ""},
		{raw: "@acme/billing:create invoice", hasService: true, service: "@acme/billing", opQuery: "create invoice"},
		{raw: "refund invoice", hasService: false, service: "", opQuery: "refund invoice"},
		{raw: ":refund", hasService: false, service: "", opQuery: "refund"},
		{raw: "   ", hasService: false, service: "", opQuery: ""},
	}
	for _, tc := range tests {
		got := parseFinderQuery(tc.raw)
		// Each input form must produce the exact expected service filter and operation search query.
		if got.HasService != tc.hasService || got.ServiceFilter != tc.service || got.OpQuery != tc.opQuery {
			t.Fatalf("parseFinderQuery(%q) = %+v, want hasService=%t service=%q opQuery=%q", tc.raw, got, tc.hasService, tc.service, tc.opQuery)
		}
	}
}

// TestExecuteFinderSearchServicePrefixAndFuzzyAcrossWorkspace proves `"stripe:"`, `"stripe:refund"`,
// `"@acme/billing:invoice"`, and bare fuzzy `"refund invoice"` route cleanly through SearchEndpointsPage.
func TestExecuteFinderSearchServicePrefixAndFuzzyAcrossWorkspace(t *testing.T) {
	targets := []finderServiceTarget{
		{ServiceID: "svc-billing", ServiceSlug: "@acme/billing", ServiceName: "Acme Billing", Version: "v2"},
		{ServiceID: "svc-slack", ServiceSlug: "slack", ServiceName: "Slack", Version: "v1"},
		{ServiceID: "svc-stripe", ServiceSlug: "stripe", ServiceName: "Stripe Payments", Version: "2026-01"},
	}

	newClient := func() *mockOperationFinderClient {
		return &mockOperationFinderClient{
			searchResults: map[string][]cliapi.Integration{
				"svc-stripe@2026-01": {
					{ID: "op-s1", Name: "createRefund", Method: "POST", Path: "/v1/refunds", Description: "Create a refund for an invoice charge"},
					{ID: "op-s2", Name: "listCustomers", Method: "GET", Path: "/v1/customers", Description: "List Stripe customers"},
					{ID: "op-soap", Name: "legacySoap", Method: "SOAP", Path: "/soap", Description: "Retired SOAP op"},
				},
				"svc-billing@v2": {
					{ID: "op-b1", Name: "getInvoice", Method: "GET", Path: "/invoices/{id}", Description: "Get invoice details"},
					{ID: "op-b2", Name: "refundInvoice", Method: "POST", Path: "/invoices/{id}/refund", Description: "Refund an invoice"},
				},
				"svc-slack@v1": {
					{ID: "op-k1", Name: "postMessage", Method: "POST", Path: "/chat.postMessage", Description: "Send message to a channel"},
				},
			},
		}
	}

	// Case 1: `"stripe:"` (service filter + empty opQuery) searches ONLY stripe with q="" and filters retired SOAP.
	client := newClient()
	items, _, err := executeFinderSearch(client, targets, "stripe:", finderDefaultLimit, nil)
	// Exact service prefix with blank query must return all visible Stripe operations immediately.
	if err != nil || len(items) != 2 {
		t.Fatalf(`"stripe:" items=%#v err=%v`, items, err)
	}
	// Only stripe must be queried, with empty query string and the concise default limit (10).
	if len(client.searchCalls) != 1 || client.searchCalls[0].serviceID != "svc-stripe" || client.searchCalls[0].query != "" || client.searchCalls[0].limit != 10 {
		t.Fatalf(`"stripe:" searchCalls=%#v`, client.searchCalls)
	}

	// Case 2: `"stripe:refund"` searches ONLY stripe with q="refund".
	client = newClient()
	items, _, err = executeFinderSearch(client, targets, "stripe:refund", finderDefaultLimit, nil)
	// Service-scoped fuzzy query must return only Stripe's refund operation.
	if err != nil || len(items) != 1 || items[0].CallID != "stripe:createRefund" {
		t.Fatalf(`"stripe:refund" items=%#v err=%v`, items, err)
	}
	if len(client.searchCalls) != 1 || client.searchCalls[0].serviceID != "svc-stripe" || client.searchCalls[0].query != "refund" {
		t.Fatalf(`"stripe:refund" searchCalls=%#v`, client.searchCalls)
	}

	// Case 3: `"@acme/billing:invoice"` matches provider-scoped ref and emits clean unambiguous bare slug `"billing:*"`.
	client = newClient()
	items, _, err = executeFinderSearch(client, targets, "@acme/billing:invoice", finderDefaultLimit, nil)
	// Provider-scoped prefix must match @acme/billing cleanly and emit clean bare call IDs when unambiguous.
	if err != nil || len(items) != 2 || items[0].Target.ServiceSlug != "@acme/billing" || items[0].CallID != "billing:getInvoice" {
		t.Fatalf(`"@acme/billing:invoice" items=%#v err=%v`, items, err)
	}
	if len(client.searchCalls) != 1 || client.searchCalls[0].serviceID != "svc-billing" || client.searchCalls[0].query != "invoice" {
		t.Fatalf(`"@acme/billing:invoice" searchCalls=%#v`, client.searchCalls)
	}

	// Case 4: bare fuzzy `"refund invoice"` searches across ALL workspace services (capped at 5 per service)
	// and floats multi-token matches (refundInvoice / createRefund) to the top.
	client = newClient()
	items, _, err = executeFinderSearch(client, targets, "refund invoice", finderDefaultLimit, nil)
	// Cross-service fuzzy search must contact all 3 enabled services with per-service cap 5.
	if err != nil || len(client.searchCalls) != 3 {
		t.Fatalf(`"refund invoice" calls=%#v err=%v`, client.searchCalls, err)
	}
	for _, call := range client.searchCalls {
		// Multi-service fan-out must cap each service query at finderMultiServiceCap (5).
		if call.limit != finderMultiServiceCap || call.limit > 5 || call.query != "refund invoice" {
			t.Fatalf("unexpected multi-service search call: %+v", call)
		}
	}
	// Highest-ranked hit must be one of the two operations matching BOTH "refund" and "invoice".
	if len(items) < 2 || (items[0].CallID != "billing:refundInvoice" && items[0].CallID != "stripe:createRefund") {
		t.Fatalf("unexpected fuzzy ranking order: %#v", items)
	}

	// Case 5: unknown service prefix returns 0 hits with 0 network calls and no error.
	client = newClient()
	items, _, err = executeFinderSearch(client, targets, "nonexistent:foo", finderDefaultLimit, nil)
	if err != nil || len(items) != 0 || len(client.searchCalls) != 0 {
		t.Fatalf("unknown service prefix items=%#v calls=%#v err=%v", items, client.searchCalls, err)
	}
}

// TestOperationFinderModelInteractiveFlow exercises the Enter-to-search inline Bubble Tea state machine:
// no startup search when --query is empty, zero searches while typing, Enter in input submits search without quitting,
// stale sequence rejection, ↓/Tab enters results list, ↑/↓ navigates with lazy cached detail fetches,
// copy (`c`), surgical sync (`s`), `/` returns to input, zero-match persistence, Enter in list confirms, and Esc cancels.
func TestOperationFinderModelInteractiveFlow(t *testing.T) {
	workDir := t.TempDir()
	oldwd, err := os.Getwd()
	// Capture working directory so Cleanup always restores caller state.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Switch into temp project so in-TUI `s` surgical sync writes inside temp fused/generated/index.d.ts.
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}

	targets := []finderServiceTarget{
		{ServiceID: "svc-stripe", ServiceSlug: "stripe", ServiceName: "Stripe", Version: "2026-01"},
	}
	client := &mockOperationFinderClient{
		searchResults: map[string][]cliapi.Integration{
			"svc-stripe@2026-01": {
				{ID: "op-1", Name: "createRefund", Method: "POST", Path: "/v1/refunds", Description: "Create a refund"},
				{ID: "op-2", Name: "getCharge", Method: "GET", Path: "/v1/charges/{chargeId}", Description: "Retrieve a charge"},
			},
		},
		details: map[string]*cliapi.ServiceOperationDetail{
			"svc-stripe@2026-01:createRefund": {
				Integration: cliapi.Integration{ID: "op-1", Name: "createRefund", Method: "POST", Path: "/v1/refunds", Description: "Create a refund"},
				Version:     "2026-01",
				RequestContent: &cliapi.ServiceRuntimeRequestContent{
					Required: true,
					Representations: []cliapi.ServiceRuntimeRequestRepresentation{{
						MediaType: "application/json",
						Schema: &cliapi.ServiceRuntimeSchemaContract{
							Projection: cliapi.ServiceRuntimeSchema{
								Type:     "object",
								Required: []string{"chargeId"},
								Properties: map[string]cliapi.ServiceRuntimeSchema{
									"chargeId": {Type: "string"},
									"amount":   {Type: "integer"},
								},
							},
						},
					}},
				},
				Responses: map[string]cliapi.ServiceRuntimeResponseContract{
					"200": {Representations: []cliapi.ServiceRuntimeResponseRepresentation{{
						MediaType: "application/json",
						Schema: &cliapi.ServiceRuntimeSchemaContract{
							Projection: cliapi.ServiceRuntimeSchema{
								Type:     "object",
								Required: []string{"id"},
								Properties: map[string]cliapi.ServiceRuntimeSchema{
									"id": {Type: "string"},
								},
							},
						},
					}}},
				},
			},
			"svc-stripe@2026-01:getCharge": {
				Integration: cliapi.Integration{ID: "op-2", Name: "getCharge", Method: "GET", Path: "/v1/charges/{chargeId}", Description: "Retrieve a charge"},
				Version:     "2026-01",
				Parameters: []cliapi.ServiceOperationParameter{
					{Name: "chargeId", In: "path", Required: true, Type: "string"},
				},
			},
		},
	}

	var copiedText string
	model := newOperationFinderModel(client, targets, finderOptions{limit: finderDefaultLimit})
	model.copyClipboard = func(text string) error {
		copiedText = text
		return nil
	}

	// Step 0: Startup without --query must NOT auto-search and must show the idle prompt and input footer.
	initCmd := model.Init()
	// Verify Init emits no network search when --query is blank (only cursor blink).
	if initCmd != nil {
		// Execute initCmd safely; blink msg is non-network while a search batch would contact client.
		_ = initCmd()
	}
	if len(client.searchCalls) != 0 || model.searching || model.hasSearched {
		t.Fatalf("empty-query startup must not auto-search: calls=%d searching=%t hasSearched=%t", len(client.searchCalls), model.searching, model.hasSearched)
	}
	idleView := model.View()
	if !strings.Contains(idleView, finderIdlePromptMessage) || !strings.Contains(idleView, "Enter search · ↓/Tab select result · Ctrl+C/Esc quit") {
		t.Fatalf("unexpected idle view:\n%s", idleView)
	}

	// Step 1: Typing in the search box edits input ONLY with zero network searches until Enter.
	for _, ch := range "stripe:" {
		var typeCmd tea.Cmd
		updated, typeCmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{ch}})
		model = updated.(operationFinderModel)
		// Typing characters must never trigger searching state or network calls.
		if model.searching || len(client.searchCalls) != 0 {
			t.Fatalf("typing %q triggered premature search: searching=%t calls=%d", string(ch), model.searching, len(client.searchCalls))
		}
		_ = typeCmd
	}

	// Step 2: Pressing Enter in input focus submits search immediately and keeps the finder open (does NOT quit).
	updated, searchCmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(operationFinderModel)
	// Enter in input focus must trigger search without selecting or quitting.
	if searchCmd == nil || !model.searching || model.selected != nil || model.cancelled || model.focus != finderFocusInput {
		t.Fatalf("Enter in input did not start search cleanly: cmd=%v searching=%t selected=%#v focus=%v", searchCmd, model.searching, model.selected, model.focus)
	}
	searchMsg := searchCmd()
	updated, detailCmd := model.Update(searchMsg)
	model = updated.(operationFinderModel)
	// Search completion must populate the 2 results and lazily fetch ONLY row 0 detail.
	if len(model.items) != 2 || detailCmd == nil || len(client.searchCalls) != 1 || !model.hasSearched {
		t.Fatalf("expected 2 items and lazy detail cmd, got items=%d cmd=%v calls=%d hasSearched=%t", len(model.items), detailCmd, len(client.searchCalls), model.hasSearched)
	}
	updated, _ = model.Update(detailCmd())
	model = updated.(operationFinderModel)
	// Detail view must show exact call ID, required/optional params, and prefilled await fused.call snippet.
	view := model.View()
	for _, want := range []string{
		"stripe:createRefund",
		"POST /v1/refunds",
		"Required: chargeId (string)",
		"Optional: amount (integer)",
		`const result = await fused.call("stripe:createRefund", {`,
		`chargeId: "",`,
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("post-search view missing %q:\n%s", want, view)
		}
	}

	// Step 3: Out-of-order stale search response (seq != current searchSeq) must be ignored.
	model.searchSeq = 5
	updated, _ = model.Update(finderSearchResultMsg{seq: 4, query: "stale", items: nil})
	model = updated.(operationFinderModel)
	// Ignoring stale responses preserves the 2 active items intact.
	if len(model.items) != 2 {
		t.Fatalf("stale search response overwrote current results: %#v", model.items)
	}

	// Step 4: Down arrow from input enters list focus at row 0 (so Enter can pick row 0 immediately),
	// then a second Down arrow moves to row 1 (`getCharge`) and lazily fetches row 1 detail.
	updated, enterListCmd := model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(operationFinderModel)
	if model.focus != finderFocusList || model.cursor != 0 || enterListCmd != nil {
		t.Fatalf("expected Down from input to enter list at cached row 0, got focus=%v cursor=%d cmd=%v", model.focus, model.cursor, enterListCmd)
	}
	// List focus footer must advertise pick, copy, sync, and `/` return-to-search controls.
	if !strings.Contains(model.View(), "↑/↓ move · Enter pick & print · c copy · s sync · / search again · Esc quit") {
		t.Fatalf("unexpected list footer:\n%s", model.View())
	}
	updated, detailCmd2 := model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(operationFinderModel)
	if model.cursor != 1 || model.focus != finderFocusList || detailCmd2 == nil {
		t.Fatalf("expected cursor=1 list focus with lazy detail cmd, got cursor=%d focus=%v cmd=%v", model.cursor, model.focus, detailCmd2)
	}
	updated, _ = model.Update(detailCmd2())
	model = updated.(operationFinderModel)

	// Step 5: Navigate back up to row 0 -> MUST hit in-memory detailCache without a third GetServiceOperation call.
	updated, repeatDetailCmd := model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(operationFinderModel)
	if model.cursor != 0 || repeatDetailCmd != nil || len(client.detailCalls) != 2 {
		t.Fatalf("expected cached detail hit on row 0: cursor=%d cmd=%v detailCalls=%v", model.cursor, repeatDetailCmd, client.detailCalls)
	}

	// Step 6: Press `c` in list focus -> copies snippet and shows inline confirmation while staying open!
	updated, quitCmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	model = updated.(operationFinderModel)
	if quitCmd != nil || !strings.Contains(copiedText, `await fused.call("stripe:createRefund"`) || !strings.Contains(model.View(), "Copied stripe:createRefund to clipboard") {
		t.Fatalf("copy shortcut failed: quitCmd=%v copied=%q view=%s", quitCmd, copiedText, model.View())
	}

	// Step 7: Press `s` in list focus -> runs surgical sync into fused/generated/index.d.ts while staying open!
	updated, syncCmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	model = updated.(operationFinderModel)
	if syncCmd == nil {
		t.Fatal("expected async surgical sync cmd on `s`")
	}
	updated, _ = model.Update(syncCmd())
	model = updated.(operationFinderModel)
	if !strings.Contains(model.View(), "Synced stripe:createRefund -> fused/generated/index.d.ts") {
		t.Fatalf("expected inline sync confirmation in view:\n%s", model.View())
	}
	syncedBytes, err := os.ReadFile(filepath.Join(workDir, defaultRuntimeTypesOutPath))
	// In-TUI surgical sync must publish valid triple-module TypeScript declarations including @fused/unified-app.
	if err != nil || cataloggen.ValidateTypeScript(syncedBytes) != nil || !strings.Contains(string(syncedBytes), `"stripe:createRefund"`) {
		t.Fatalf("unexpected synced declarations: err=%v content=%q", err, string(syncedBytes))
	}

	// Step 8: Press `/` to return to search input, type a zero-match query, and press Enter -> stay open with clear message!
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	model = updated.(operationFinderModel)
	// Confirm `/` returned keyboard focus to search input so typing characters edits query text without searching.
	if model.focus != finderFocusInput {
		t.Fatalf("expected `/` to restore input focus, got %v", model.focus)
	}
	model.input.SetValue("")
	for _, ch := range "zzzz-none" {
		updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{ch}})
		model = updated.(operationFinderModel)
	}
	// Still only the 1 previous search call until Enter is pressed.
	if len(client.searchCalls) != 1 {
		t.Fatalf("typing zero-match query should not search before Enter, got %d calls", len(client.searchCalls))
	}
	updated, zeroSearchCmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(operationFinderModel)
	updated, _ = model.Update(zeroSearchCmd())
	model = updated.(operationFinderModel)
	// Zero matches must stay open and show the exact Enter-to-search refinement prompt.
	if model.cancelled || model.selected != nil || !strings.Contains(model.View(), `No matching operations for "zzzz-none" — refine your query and press Enter`) {
		t.Fatalf("unexpected zero-match state/view:\n%s", model.View())
	}

	// Step 9: Restore results, Tab into list focus, verify Enter confirms selection cleanly, while Esc cancels cleanly.
	model.items = []finderResultItem{{Target: targets[0], Integration: client.searchResults["svc-stripe@2026-01"][0], CallID: "stripe:createRefund"}}
	model.cursor = 0
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model = updated.(operationFinderModel)
	if model.focus != finderFocusList {
		t.Fatalf("expected Tab to enter list focus, got %v", model.focus)
	}
	confirmedModel, enterCmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	confirmed := confirmedModel.(operationFinderModel)
	if enterCmd == nil || confirmed.selected == nil || confirmed.selected.Item.CallID != "stripe:createRefund" {
		t.Fatalf("Enter in list did not confirm selection cleanly: selected=%#v cmd=%v", confirmed.selected, enterCmd)
	}
	cancelledModel, escCmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	cancelled := cancelledModel.(operationFinderModel)
	if escCmd == nil || !cancelled.cancelled {
		t.Fatalf("Esc did not cancel cleanly: cancelled=%t cmd=%v", cancelled.cancelled, escCmd)
	}
}

// TestOperationFinderInitSearchesOnlyWhenQueryFlagSupplied proves Init() stays idle without -q and runs search with -q.
func TestOperationFinderInitSearchesOnlyWhenQueryFlagSupplied(t *testing.T) {
	targets := []finderServiceTarget{
		{ServiceID: "svc-stripe", ServiceSlug: "stripe", ServiceName: "Stripe", Version: "2026-01"},
	}
	client := &mockOperationFinderClient{
		searchResults: map[string][]cliapi.Integration{
			"svc-stripe@2026-01": {
				{ID: "op-1", Name: "createRefund", Method: "POST", Path: "/v1/refunds", Description: "Create a refund"},
			},
		},
	}

	// Explicit --query must mark searching=true and dispatch the initial search inside Init().
	withQuery := newOperationFinderModel(client, targets, finderOptions{query: "stripe:refund", limit: finderDefaultLimit})
	if !withQuery.searching {
		t.Fatal("expected model with initial --query to start in searching state")
	}
	cmd := withQuery.Init()
	// Init must return a non-nil tea.Batch carrying the initial search command.
	if cmd == nil {
		t.Fatal("expected Init() command when --query is supplied")
	}
	batchMsg, ok := cmd().(tea.BatchMsg)
	// Execute every batched init command so the search command runs deterministically.
	if !ok {
		t.Fatalf("expected tea.BatchMsg from Init() with --query, got %T", cmd())
	}
	var gotResult finderSearchResultMsg
	foundSearch := false
	for _, subCmd := range batchMsg {
		// Skip nil commands defensively.
		if subCmd == nil {
			continue
		}
		if res, isSearch := subCmd().(finderSearchResultMsg); isSearch {
			gotResult = res
			foundSearch = true
		}
	}
	if !foundSearch || len(gotResult.items) != 1 || gotResult.items[0].CallID != "stripe:createRefund" {
		t.Fatalf("expected initial --query search result, found=%t res=%+v", foundSearch, gotResult)
	}
}

// TestOperationFinderInlineCompactRendering verifies single-line row width bounds, compact parameter summaries,
// 8-line clamped detail snippet preview with `// ...`, and full unclamped clipboard copy on large endpoints.
func TestOperationFinderInlineCompactRendering(t *testing.T) {
	// Build a Stripe-sized operation with 16 required and 12 optional params plus a long path and description.
	props := make(map[string]cliapi.ServiceRuntimeSchema, 28)
	reqNames := make([]string, 0, 16)
	for i := 1; i <= 16; i++ {
		name := fmt.Sprintf("req_field_%02d", i)
		reqNames = append(reqNames, name)
		props[name] = cliapi.ServiceRuntimeSchema{Type: "string"}
	}
	for i := 1; i <= 12; i++ {
		name := fmt.Sprintf("opt_field_%02d", i)
		props[name] = cliapi.ServiceRuntimeSchema{Type: "integer"}
	}
	longOp := cliapi.Integration{
		ID:          "op-big",
		Name:        "postCheckoutSessionsSessionLineItemsCreate",
		Method:      "POST",
		Path:        "/v1/checkout/sessions/{session_id}/line_items/create_with_long_suffix",
		Description: "Creates a deeply configured Stripe checkout session line item with tax rates, discounts, and custom metadata.",
	}
	detail := &cliapi.ServiceOperationDetail{
		Integration: longOp,
		Version:     "2026-09-30.endive",
		RequestContent: &cliapi.ServiceRuntimeRequestContent{
			Required: true,
			Representations: []cliapi.ServiceRuntimeRequestRepresentation{{
				MediaType: "application/json",
				Schema: &cliapi.ServiceRuntimeSchemaContract{
					Projection: cliapi.ServiceRuntimeSchema{
						Type:       "object",
						Required:   reqNames,
						Properties: props,
					},
				},
			}},
		},
	}

	target := finderServiceTarget{ServiceID: "svc-stripe", ServiceSlug: "stripe", ServiceName: "Stripe", Version: "2026-09-30.endive"}
	item := finderResultItem{Target: target, Integration: longOp, CallID: "stripe:" + longOp.Name}

	var copied string
	model := newOperationFinderModel(&mockOperationFinderClient{}, []finderServiceTarget{target}, finderOptions{limit: finderDefaultLimit})
	model.width = 80
	model.hasSearched = true
	model.items = []finderResultItem{item}
	model.detailCache[item.detailKey()] = detail
	model.focus = finderFocusList
	model.copyClipboard = func(text string) error {
		copied = text
		return nil
	}

	// Single-line result row must never exceed terminal width (80 columns) so inline mode does not wrap.
	row := model.renderResultsView()
	if strings.Contains(row, "\n") || lipgloss.Width(row) > 80 {
		t.Fatalf("result row wrapped or exceeded width 80 (width=%d):\n%s", lipgloss.Width(row), row)
	}

	// Detail preview must clamp snippet to at most 8 lines with `// ...` and summarize overflowing params with `+N more`.
	pane := model.renderDetailPaneView()
	if !strings.Contains(pane, "+") || !strings.Contains(pane, "more") {
		t.Fatalf("expected compact +N more param summary in detail pane:\n%s", pane)
	}
	if !strings.Contains(pane, "// ...") {
		t.Fatalf("expected clamped snippet ellipsis `// ...` in detail pane:\n%s", pane)
	}
	clamped := clampSnippetPreview(renderFusedCallSnippet(item.CallID, detail), finderPreviewSnippetMaxLines)
	if gotLines := len(strings.Split(clamped, "\n")); gotLines > finderPreviewSnippetMaxLines {
		t.Fatalf("clamped preview snippet had %d lines, want <= %d:\n%s", gotLines, finderPreviewSnippetMaxLines, clamped)
	}

	// Copying with `c` must still copy the FULL unclamped 16-parameter snippet without `// ...`.
	_, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	if strings.Contains(copied, "// ...") || !strings.Contains(copied, "req_field_16") {
		t.Fatalf("clipboard copy should contain full unclamped snippet, got:\n%s", copied)
	}

	// Verify command default --limit is 10 and Long help reflects Enter-to-search inline UX.
	if def := findCmd.Flags().Lookup("limit").DefValue; def != "10" {
		t.Fatalf("expected default --limit=10, got %q", def)
	}
	if !strings.Contains(findCmd.Long, "press Enter to search") {
		t.Fatalf("expected updated Enter-to-search help text, got:\n%s", findCmd.Long)
	}
}

// TestOperationFinderEmptyWorkspaceMessage verifies 0 enabled workspace services shows inline onboarding guidance.
func TestOperationFinderEmptyWorkspaceMessage(t *testing.T) {
	client := &mockOperationFinderClient{}
	model := newOperationFinderModel(client, nil, finderOptions{limit: finderDefaultLimit})
	_ = model.Init()
	// Zero services must emit zero SearchEndpointsPage requests and show the exact add-service guidance.
	if len(client.searchCalls) != 0 || !strings.Contains(model.View(), finderEmptyWorkspaceMessage) {
		t.Fatalf("empty workspace view=%q calls=%#v", model.View(), client.searchCalls)
	}
}

// TestOperationFinderCommandGuardsAndEndToEndSelection verifies flag validation, non-TTY remediation,
// Registry scope, workspace non-deprecated version resolution, Enter stdout + --sync + non-fatal clipboard, and silent Esc.
func TestOperationFinderCommandGuardsAndEndToEndSelection(t *testing.T) {
	// 1. Local flag validation errors must fail closed before TTY or network checks.
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "version without slug", args: []string{"find", "--version", "v1"}, want: "--version requires a <target-slug>"},
		{name: "registry without slug", args: []string{"find", "--registry"}, want: "--registry requires a <target-slug>"},
		{name: "blank version", args: []string{"find", "stripe", "--version", "  "}, want: "--version cannot be empty"},
		{name: "zero limit", args: []string{"find", "--limit", "0"}, want: "--limit must be between 1 and 100"},
		{name: "over max limit", args: []string{"find", "--limit", "101"}, want: "--limit must be between 1 and 100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", tc.args)
			if !strings.Contains(msg, tc.want) {
				t.Fatalf("args %v error = %q, want substring %q", tc.args, msg, tc.want)
			}
		})
	}

	// 2. Non-TTY and --no-input guards direct callers to `fused-cli service operation list ... --search ... --json`.
	oldNoInput := NoInput
	t.Cleanup(func() {
		NoInput = oldNoInput
		// Reset persistent --no-input flag state so later tests in this package observe clean interactive defaults.
		if flag := RootCmd.PersistentFlags().Lookup("no-input"); flag != nil {
			_ = flag.Value.Set("false")
			flag.Changed = false
		}
	})
	nonTTYErr := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", []string{"--no-input", "find", "stripe", "-q", "refund"})
	if !strings.Contains(nonTTYErr, `fused-cli service operation list stripe --search "refund" --json`) || !strings.Contains(nonTTYErr, "fused-cli app show") {
		t.Fatalf("unexpected non-TTY remediation error: %q", nonTTYErr)
	}
	// Restore NoInput immediately after exercising --no-input and verify non-TTY buffer stdout also fails cleanly.
	NoInput = oldNoInput
	if flag := RootCmd.PersistentFlags().Lookup("no-input"); flag != nil {
		_ = flag.Value.Set("false")
		flag.Changed = false
	}
	pipedErr := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", []string{"find", "--registry", "github"})
	if !strings.Contains(pipedErr, `fused-cli service operation list --registry github --search "<query>" --json`) {
		t.Fatalf("unexpected piped non-TTY remediation error: %q", pipedErr)
	}

	// 3. End-to-end interactive flow with Enter + --sync + non-fatal clipboard failure + silent Esc.
	origInteractive := finderInteractiveCheck
	origClientFactory := finderClientFactory
	origProgramRunner := finderProgramRunner
	origClipboard := finderClipboardWrite
	t.Cleanup(func() {
		finderInteractiveCheck = origInteractive
		finderClientFactory = origClientFactory
		finderProgramRunner = origProgramRunner
		finderClipboardWrite = origClipboard
	})

	mockClient := &mockOperationFinderClient{
		workspaceServices: []cliapi.WorkspaceService{
			{
				ServiceID:   "svc-stripe",
				ServiceName: "Stripe",
				ServiceSlug: "stripe",
				Version:     "v1",
				EnabledVersions: []cliapi.WorkspaceServiceVersion{
					{Version: "v1", Status: "active", EnabledAt: "2026-01-01T00:00:00Z"},
					{Version: "v2", Status: "active", EnabledAt: "2026-02-01T00:00:00Z"},
					{Version: "v3", Status: "deprecated", EnabledAt: "2026-03-01T00:00:00Z"},
				},
			},
		},
		serviceInfos: map[string]*cliapi.ServiceInfo{
			"github": {ID: "svc-gh", Name: "GitHub", Slug: "github", IsOwner: true},
		},
		versionSummaries: map[string][]cliapi.ServiceVersionSummary{
			"github": {
				{Name: "2025-01", Status: "active", CreatedAt: "2025-01-01T00:00:00Z"},
				{Name: "2026-01", Status: "deprecated", CreatedAt: "2026-01-01T00:00:00Z"},
			},
		},
		details: map[string]*cliapi.ServiceOperationDetail{
			"svc-stripe@v2:getCustomer": {
				Integration: cliapi.Integration{ID: "op-cust", Name: "getCustomer", Method: "GET", Path: "/v1/customers/{id}"},
				Version:     "v2",
				Parameters:  []cliapi.ServiceOperationParameter{{Name: "id", In: "path", Required: true, Type: "string"}},
				Responses: map[string]cliapi.ServiceRuntimeResponseContract{
					"200": {Representations: []cliapi.ServiceRuntimeResponseRepresentation{{
						MediaType: "application/json",
						Schema: &cliapi.ServiceRuntimeSchemaContract{
							Projection: cliapi.ServiceRuntimeSchema{
								Type:       "object",
								Required:   []string{"id"},
								Properties: map[string]cliapi.ServiceRuntimeSchema{"id": {Type: "string"}},
							},
						},
					}}},
				},
			},
		},
	}

	finderInteractiveCheck = func(*cobra.Command) bool { return true }
	finderClientFactory = func() (operationFinderClient, error) { return mockClient, nil }
	// Simulate unavailable headless clipboard to prove clipboard failures remain non-fatal.
	finderClipboardWrite = func(string) error { return errors.New("no clipboard utility") }

	workDir := t.TempDir()
	var sawLoadedTargets []finderServiceTarget
	finderProgramRunner = func(_ *cobra.Command, m operationFinderModel) (operationFinderModel, error) {
		sawLoadedTargets = append([]finderServiceTarget(nil), m.targets...)
		m.selected = &finderSelection{
			Item: finderResultItem{
				Target:      m.targets[0],
				Integration: cliapi.Integration{ID: "op-cust", Name: "getCustomer", Method: "GET", Path: "/v1/customers/{id}"},
				CallID:      "stripe:getCustomer",
			},
		}
		return m, nil
	}

	out := runFinderCommandForTest(t, workDir, []string{"find", "--sync"})
	// Workspace target resolution must select active v2 and skip deprecated v3.
	if len(sawLoadedTargets) != 1 || sawLoadedTargets[0].Version != "v2" {
		t.Fatalf("unexpected resolved workspace targets: %#v", sawLoadedTargets)
	}
	// Stdout must emit the call ID and prefilled await fused.call snippet even when clipboard fails.
	if !strings.Contains(out, "stripe:getCustomer") || !strings.Contains(out, `const result = await fused.call("stripe:getCustomer", {`) || !strings.Contains(out, `id: "",`) {
		t.Fatalf("unexpected Enter stdout:\n%s", out)
	}
	// --sync must have written valid TypeScript declarations containing stripe:getCustomer.
	synced, err := os.ReadFile(filepath.Join(workDir, defaultRuntimeTypesOutPath))
	if err != nil || cataloggen.ValidateTypeScript(synced) != nil || !strings.Contains(string(synced), `"stripe:getCustomer"`) {
		t.Fatalf("unexpected --sync output: err=%v content=%q", err, string(synced))
	}

	// 4. --registry <slug> resolves Registry service + latest active version and Esc exits silently.
	finderProgramRunner = func(_ *cobra.Command, m operationFinderModel) (operationFinderModel, error) {
		sawLoadedTargets = append([]finderServiceTarget(nil), m.targets...)
		m.cancelled = true
		return m, nil
	}
	escOut := runFinderCommandForTest(t, workDir, []string{"find", "--registry", "github"})
	// Registry target resolution must pick active 2025-01 and skip deprecated 2026-01.
	if len(sawLoadedTargets) != 1 || sawLoadedTargets[0].ServiceID != "svc-gh" || sawLoadedTargets[0].Version != "2025-01" {
		t.Fatalf("unexpected --registry targets: %#v", sawLoadedTargets)
	}
	// Esc cancellation must exit cleanly with empty stdout.
	if escOut != "" {
		t.Fatalf("expected silent stdout on Esc cancellation, got %q", escOut)
	}
}

// TestSanitizeTerminalTextStripsANSIEscapes proves remote OpenAPI metadata cannot inject terminal escapes.
func TestSanitizeTerminalTextStripsANSIEscapes(t *testing.T) {
	dirty := "\x1b[31mCreate\x1b[0m\t\x1b]0;evil-title\x07invoice\n\x00now 😀"
	got := sanitizeTerminalText(dirty)
	// CSI color codes, OSC title sequences, NUL bytes, and raw newlines must all be neutralized cleanly.
	if got != "Create invoice now 😀" {
		t.Fatalf("sanitizeTerminalText = %q, want %q", got, "Create invoice now 😀")
	}
}

// runFinderCommandForTest runs `fused-cli find ...` through RootCmd inside dir and returns stdout.
func runFinderCommandForTest(t *testing.T, dir string, args []string) string {
	t.Helper()
	oldwd, err := os.Getwd()
	// Capture caller working directory so defer restores it unconditionally.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldwd) }()

	var stdout, stderr bytes.Buffer
	RootCmd.SetOut(&stdout)
	RootCmd.SetErr(&stderr)
	RootCmd.SetArgs(args)
	defer func() {
		RootCmd.SetOut(os.Stdout)
		RootCmd.SetErr(os.Stderr)
		RootCmd.SetArgs(nil)
	}()
	// Fail immediately when the happy-path finder invocation returns an error.
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("execute %v failed: %v\nstdout=%q\nstderr=%q", args, err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// TestFinderCanonicalCallSlugDisambiguation proves single `@local/stripe` emits clean `stripe:GetWebhookEndpoints`
// (matching both `"stripe:"` and `"@local/stripe:"`), while colliding `@acme/billing` + `@partner/billing`
// retain their full scoped `@provider/slug:op` CallIDs across search, single-service loading, and sync.
func TestFinderCanonicalCallSlugDisambiguation(t *testing.T) {
	client := &mockOperationFinderClient{
		workspaceServices: []cliapi.WorkspaceService{
			{
				ServiceID:   "svc-local-stripe",
				ServiceName: "Stripe",
				ServiceSlug: "@local/stripe",
				Version:     "2026-01",
				EnabledVersions: []cliapi.WorkspaceServiceVersion{
					{Version: "2026-01", Status: "active", EnabledAt: "2026-01-01T00:00:00Z"},
				},
			},
			{
				ServiceID:   "svc-acme-billing",
				ServiceName: "Acme Billing",
				ServiceSlug: "@acme/billing",
				Version:     "1.0.0",
				EnabledVersions: []cliapi.WorkspaceServiceVersion{
					{Version: "1.0.0", Status: "active", EnabledAt: "2026-01-01T00:00:00Z"},
				},
			},
			{
				ServiceID:   "svc-partner-billing",
				ServiceName: "Partner Billing",
				ServiceSlug: "@partner/billing",
				Version:     "1.0.0",
				EnabledVersions: []cliapi.WorkspaceServiceVersion{
					{Version: "1.0.0", Status: "active", EnabledAt: "2026-01-01T00:00:00Z"},
				},
			},
		},
		searchResults: map[string][]cliapi.Integration{
			"svc-local-stripe@2026-01": {
				{ID: "op-wh", Name: "GetWebhookEndpoints", Method: "GET", Path: "/v1/webhook_endpoints", Description: "List webhook endpoints"},
			},
			"svc-acme-billing@1.0.0": {
				{ID: "op-acme-inv", Name: "getInvoice", Method: "GET", Path: "/acme/invoices/{id}", Description: "Get Acme invoice"},
			},
			"svc-partner-billing@1.0.0": {
				{ID: "op-partner-inv", Name: "getInvoice", Method: "GET", Path: "/partner/invoices/{id}", Description: "Get Partner invoice"},
			},
		},
	}

	// 1. All-workspace loading shortens unambiguous `@local/stripe` -> `stripe` and preserves colliding `@acme/billing` & `@partner/billing`.
	targets, err := loadFinderServiceTargets(client, finderOptions{limit: finderDefaultLimit})
	if err != nil || len(targets) != 3 {
		t.Fatalf("loadFinderServiceTargets = (%#v, %v), want 3 targets", targets, err)
	}
	byID := make(map[string]finderServiceTarget, len(targets))
	for _, tgt := range targets {
		byID[tgt.ServiceID] = tgt
	}
	if byID["svc-local-stripe"].callSlug() != "stripe" {
		t.Fatalf("unambiguous @local/stripe callSlug = %q, want stripe", byID["svc-local-stripe"].callSlug())
	}
	if byID["svc-acme-billing"].callSlug() != "@acme/billing" || byID["svc-partner-billing"].callSlug() != "@partner/billing" {
		t.Fatalf("ambiguous billing targets callSlugs = (%q, %q), want scoped refs", byID["svc-acme-billing"].callSlug(), byID["svc-partner-billing"].callSlug())
	}

	// 2. Both `"stripe:"` and `"@local/stripe:"` match `@local/stripe` and emit `stripe:GetWebhookEndpoints`.
	for _, q := range []string{"stripe:", "@local/stripe:"} {
		items, _, searchErr := executeFinderSearch(client, targets, q, finderDefaultLimit, nil)
		// Both bare and provider-qualified prefixes must resolve to clean `stripe:GetWebhookEndpoints`.
		if searchErr != nil || len(items) != 1 || items[0].CallID != "stripe:GetWebhookEndpoints" {
			t.Fatalf("executeFinderSearch(%q) = (%#v, %v), want [stripe:GetWebhookEndpoints]", q, items, searchErr)
		}
	}

	// 3. Ambiguous `"billing:"` returns BOTH `@acme/billing:getInvoice` and `@partner/billing:getInvoice` without collision.
	billingItems, _, err := executeFinderSearch(client, targets, "billing:", finderDefaultLimit, nil)
	if err != nil || len(billingItems) != 2 {
		t.Fatalf(`executeFinderSearch("billing:") = (%#v, %v), want 2 items`, billingItems, err)
	}
	gotCallIDs := map[string]bool{billingItems[0].CallID: true, billingItems[1].CallID: true}
	if !gotCallIDs["@acme/billing:getInvoice"] || !gotCallIDs["@partner/billing:getInvoice"] {
		t.Fatalf("unexpected ambiguous billing CallIDs: %#v", billingItems)
	}

	// 4. Single-service finder mode preserves workspace-wide disambiguation for both unambiguous and colliding services.
	singleStripe, err := loadFinderServiceTargets(client, finderOptions{serviceSlug: "stripe", limit: finderDefaultLimit})
	if err != nil || len(singleStripe) != 1 || singleStripe[0].callSlug() != "stripe" {
		t.Fatalf("single-service stripe target = (%#v, %v), want callSlug=stripe", singleStripe, err)
	}
	singleAcme, err := loadFinderServiceTargets(client, finderOptions{serviceSlug: "@acme/billing", limit: finderDefaultLimit})
	if err != nil || len(singleAcme) != 1 || singleAcme[0].callSlug() != "@acme/billing" {
		t.Fatalf("single-service @acme/billing target = (%#v, %v), want callSlug=@acme/billing", singleAcme, err)
	}

	// 5. In-TUI surgical sync uses the clean callSlug (`stripe:GetWebhookEndpoints`), matching the emitted snippet.
	workDir := t.TempDir()
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	stripeItems, _, err := executeFinderSearch(client, targets, "stripe:", finderDefaultLimit, nil)
	if err != nil || len(stripeItems) != 1 {
		t.Fatalf("stripe search failed: %#v %v", stripeItems, err)
	}
	detail := &cliapi.ServiceOperationDetail{
		Integration: stripeItems[0].Integration,
		Version:     "2026-01",
	}
	_, desc, err := defaultFinderSyncHandler(stripeItems[0], detail, nil)
	if err != nil || desc.Operation != "stripe:GetWebhookEndpoints" {
		t.Fatalf("defaultFinderSyncHandler = (%+v, %v), want stripe:GetWebhookEndpoints", desc, err)
	}
}

// TestFinderDiscoversSearchesAndSyncsFusedAppFunctions verifies `fused-cli find` loads deployed Fused Apps
// alongside workspace services, searches `<app>:` and cross-target fuzzy queries, renders required params
// and idempotency badges immediately without extra RPCs, and surgically syncs `<app>:<function>` types.
func TestFinderDiscoversSearchesAndSyncsFusedAppFunctions(t *testing.T) {
	inputOptionalFalse := false
	client := &mockOperationFinderClient{
		workspaceServices: []cliapi.WorkspaceService{
			{
				ServiceID:   "svc-stripe",
				ServiceName: "Stripe",
				ServiceSlug: "stripe",
				Version:     "2026-01",
				EnabledVersions: []cliapi.WorkspaceServiceVersion{
					{Version: "2026-01", Status: "active", EnabledAt: "2026-01-01T00:00:00Z"},
				},
			},
		},
		appFamilies: []cliapi.ApplicationSummary{
			{
				AppFamilyID:     "fam-billing-ops",
				Kind:            "unified_app",
				Name:            "billing-ops",
				VersionCount:    1,
				LatestVersion:   "1.0.0",
				LatestVersionID: "app-billing-ops-v1",
				LatestStatus:    "active",
			},
		},
		appVersions: map[string][]cliapi.AppSummary{
			"billing-ops": {
				{
					AppFamilyID: "fam-billing-ops",
					AppID:       "app-billing-ops-v1",
					Name:        "billing-ops",
					Version:     "1.0.0",
					Kind:        "unified_app",
					Status:      "active",
				},
			},
		},
		appsByID: map[string]*cliapi.AppSummary{
			"app-billing-ops-v1": {
				AppFamilyID: "fam-billing-ops",
				AppID:       "app-billing-ops-v1",
				Name:        "billing-ops",
				Version:     "1.0.0",
				Kind:        "unified_app",
				Status:      "active",
				Entries: []cliapi.AppEntrySummary{
					{
						Name:          "refundInvoice",
						Description:   "Verify an invoice and issue a full refund.",
						Idempotency:   "required",
						InputOptional: &inputOptionalFalse,
						InputSchema: map[string]any{
							"type":     "object",
							"required": []any{"invoiceId", "reason"},
							"properties": map[string]any{
								"invoiceId": map[string]any{"type": "string"},
								"reason":    map[string]any{"type": "string"},
								"dryRun":    map[string]any{"type": "boolean"},
							},
						},
						OutputSchema: map[string]any{
							"type":     "object",
							"required": []any{"refundId"},
							"properties": map[string]any{
								"refundId": map[string]any{"type": "string"},
							},
						},
					},
				},
			},
		},
		searchResults: map[string][]cliapi.Integration{
			"svc-stripe@2026-01": {
				{ID: "op-s1", Name: "createRefund", Method: "POST", Path: "/v1/refunds", Description: "Create a Stripe refund"},
			},
		},
	}

	// 1. Workspace-wide loading includes both `stripe` service and `billing-ops` Fused App.
	targets, err := loadFinderServiceTargets(client, finderOptions{limit: finderDefaultLimit})
	if err != nil || len(targets) != 2 {
		t.Fatalf("loadFinderServiceTargets = (%#v, %v), want 2 targets (service + app)", targets, err)
	}

	// 2. Scoped `"billing-ops:"` returns `billing-ops:refundInvoice` with 0 SearchEndpointsPage RPCs.
	appOnlyItems, _, err := executeFinderSearch(client, targets, "billing-ops:", finderDefaultLimit, nil)
	if err != nil || len(appOnlyItems) != 1 || appOnlyItems[0].CallID != "billing-ops:refundInvoice" || len(client.searchCalls) != 0 {
		t.Fatalf(`"billing-ops:" items=%#v calls=%d err=%v`, appOnlyItems, len(client.searchCalls), err)
	}

	// 3. Bare fuzzy `"refund"` returns BOTH `billing-ops:refundInvoice` and `stripe:createRefund`.
	combinedItems, _, err := executeFinderSearch(client, targets, "refund", finderDefaultLimit, nil)
	if err != nil || len(combinedItems) != 2 {
		t.Fatalf(`"refund" combinedItems=%#v err=%v`, combinedItems, err)
	}

	// 4. Single-target `fused-cli find billing-ops` resolves the Fused App directly without `--registry`.
	singleAppTargets, err := loadFinderServiceTargets(client, finderOptions{serviceSlug: "billing-ops", limit: finderDefaultLimit})
	if err != nil || len(singleAppTargets) != 1 || !singleAppTargets[0].IsApp || singleAppTargets[0].Version != "1.0.0" {
		t.Fatalf("single-app target = (%#v, %v)", singleAppTargets, err)
	}

	// 5. Detail pane & snippet render immediately (no "Loading parameters & schema...") and surgical sync writes `billing-ops:refundInvoice`.
	model := newOperationFinderModel(client, targets, finderOptions{limit: finderDefaultLimit})
	model.hasSearched = true
	model.items = appOnlyItems
	view := model.View()
	for _, want := range []string{
		"(1 workspace service, 1 Fused App)",
		"billing-ops:refundInvoice",
		"APP · idempotency: required",
		"Required: invoiceId (string), reason (string)",
		"Optional: dryRun (boolean)",
		`const result = await fused.call("billing-ops:refundInvoice", {`,
		`invoiceId: "",`,
		`reason: "",`,
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("app finder view missing %q:\n%s", want, view)
		}
	}

	workDir := t.TempDir()
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	typesOut, desc, err := defaultFinderSyncHandler(appOnlyItems[0], nil, nil)
	if err != nil || desc.Kind != "app" || desc.Operation != "billing-ops:refundInvoice" {
		t.Fatalf("app surgical sync failed: out=%q desc=%+v err=%v", typesOut, desc, err)
	}
	syncedRaw, err := os.ReadFile(filepath.Join(workDir, defaultRuntimeTypesOutPath))
	if err != nil || cataloggen.ValidateTypeScript(syncedRaw) != nil || !strings.Contains(string(syncedRaw), `"billing-ops:refundInvoice"`) {
		t.Fatalf("unexpected synced app TypeScript types: err=%v content=%q", err, string(syncedRaw))
	}
}

// TestFinderWriteTargetStaysOpenForMultipleSelections verifies that pressing Enter in --app/--grant
// mode writes the selected operation(s) inline and keeps the finder open so users can add multiple operations.
func TestFinderWriteTargetStaysOpenForMultipleSelections(t *testing.T) {
	targets := []finderServiceTarget{{
		ServiceID:   "svc-stripe",
		ServiceSlug: "stripe",
		Version:     "2026-09-30",
	}}
	model := newOperationFinderModel(nil, targets, finderOptions{
		limit: finderDefaultLimit,
		writeTarget: finderWriteTarget{
			kind: finderWriteApp,
			path: "fused/apps/payment.ts",
		},
	})
	model.focus = finderFocusList
	model.hasSearched = true
	model.items = []finderResultItem{
		{
			Target:      targets[0],
			Integration: cliapi.Integration{Name: "GetWebhookEndpoints", Method: "GET", Path: "/v1/webhook_endpoints"},
			CallID:      "stripe:GetWebhookEndpoints",
		},
		{
			Target:      targets[0],
			Integration: cliapi.Integration{Name: "PostPaymentIntents", Method: "POST", Path: "/v1/payment_intents"},
			CallID:      "stripe:PostPaymentIntents",
		},
	}

	var appliedBatches [][]string
	model.applyHandler = func(target finderWriteTarget, selections []finderSelection) (string, error) {
		var ids []string
		for _, sel := range selections {
			ids = append(ids, sel.Item.CallID)
		}
		appliedBatches = append(appliedBatches, ids)
		return fmt.Sprintf("Added %s to %s", strings.Join(ids, ", "), target.path), nil
	}
	model.syncHandler = nil

	// First Enter adds GetWebhookEndpoints inline without quitting the TUI.
	nextModel, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatalf("expected inline apply command on Enter in --app mode")
	}
	msg := cmd()
	// Ensure the returned command is an apply result, not tea.QuitMsg.
	if _, isQuit := msg.(tea.QuitMsg); isQuit {
		t.Fatalf("expected finder to stay open after adding first operation, got tea.QuitMsg")
	}
	nextModel, _ = nextModel.Update(msg)
	updated := nextModel.(operationFinderModel)
	if len(updated.appliedCallIDs) != 1 || updated.appliedCallIDs[0] != "stripe:GetWebhookEndpoints" {
		t.Fatalf("unexpected appliedCallIDs after first Enter: %#v", updated.appliedCallIDs)
	}

	// Move down and press Enter again to add a second operation in the same session.
	nextModel, _ = updated.Update(tea.KeyMsg{Type: tea.KeyDown})
	nextModel, cmd = nextModel.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatalf("expected inline apply command on second Enter in --app mode")
	}
	msg = cmd()
	if _, isQuit := msg.(tea.QuitMsg); isQuit {
		t.Fatalf("expected finder to stay open after adding second operation, got tea.QuitMsg")
	}
	nextModel, _ = nextModel.Update(msg)
	updated = nextModel.(operationFinderModel)
	if len(updated.appliedCallIDs) != 2 || updated.appliedCallIDs[1] != "stripe:PostPaymentIntents" {
		t.Fatalf("unexpected appliedCallIDs after second Enter: %#v", updated.appliedCallIDs)
	}
	if len(appliedBatches) != 2 {
		t.Fatalf("expected 2 inline apply batches, got %#v", appliedBatches)
	}
	view := updated.View()
	if !strings.Contains(view, "[2 added]") || !strings.Contains(view, "[✓]") {
		t.Fatalf("expected view to show [2 added] and [✓] checkmarks:\n%s", view)
	}

	// Esc closes cleanly while preserving all appliedCallIDs for the exit summary.
	nextModel, escCmd := updated.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if escCmd == nil {
		t.Fatalf("expected Esc to return tea.Quit")
	}
	if _, isQuit := escCmd().(tea.QuitMsg); !isQuit {
		t.Fatalf("expected Esc command to emit tea.QuitMsg")
	}
	finalModel := nextModel.(operationFinderModel)
	if len(finalModel.appliedCallIDs) != 2 {
		t.Fatalf("expected finalModel to retain 2 appliedCallIDs on Esc, got %#v", finalModel.appliedCallIDs)
	}
}

// mockBucketMCPFinderClient extends mockOperationFinderClient with bucket-scoped MCP catalog responses.
type mockBucketMCPFinderClient struct {
	*mockOperationFinderClient
	bucketCatalogs map[string]*cliapi.MCPCatalogResponse
	bucketCalls    []string
}

// GetBucketMCPCatalog records bucket lookups and returns the configured bucket-scoped MCP response.
func (m *mockBucketMCPFinderClient) GetBucketMCPCatalog(serviceID, versionID, bucket string) (*cliapi.MCPCatalogResponse, error) {
	key := serviceID + "@" + versionID + "?bucket=" + bucket
	m.mu.Lock()
	m.bucketCalls = append(m.bucketCalls, key)
	resp := m.bucketCatalogs[key]
	m.mu.Unlock()
	return resp, nil
}

// TestExecuteFinderSearchSurfaceQualifiedMCPA2AAndBucketSync verifies surface-qualified `<slug>/mcp:<op>` and
// `<slug>/a2a:<action>` formatting, zero cross-surface `mcp_` prefixing, surface-prefix filtering, distinct detailKeys,
// and grant-aware bucket-synced MCP tool discovery.
func TestExecuteFinderSearchSurfaceQualifiedMCPA2AAndBucketSync(t *testing.T) {
	base := &mockOperationFinderClient{
		searchResults: map[string][]cliapi.Integration{
			"svc-gh@1.0.0": {
				{ID: "gh-rest-1", Name: "get_me", Method: "GET", Path: "/user", Description: "REST user profile", ProviderProtocol: "rest"},
				{ID: "gh-rest-2", Name: "get_rate_limit", Method: "GET", Path: "/rate_limit", Description: "REST rate limit", ProviderProtocol: "rest"},
				{ID: "gh-base-mcp", Name: "stale_baseline_tool", Method: "POST", Path: "/mcp/tools/stale_baseline_tool", ResourceName: "mcp", ProviderProtocol: "mcp", OperationKind: "tool"},
			},
			"svc-a2a@1.0.0": {
				{ID: "a2a-1", Name: "sendMessage", Method: "POST", Path: "/message:send", ResourceName: "a2a", ProviderProtocol: "a2a", OperationKind: "action", Description: "Send message to dispute agent"},
				{ID: "a2a-2", Name: "getTask", Method: "GET", Path: "/tasks/{id}", ResourceName: "a2a", ProviderProtocol: "a2a", OperationKind: "action", Description: "Retrieve task"},
			},
		},
	}
	client := &mockBucketMCPFinderClient{
		mockOperationFinderClient: base,
		bucketCatalogs: map[string]*cliapi.MCPCatalogResponse{
			"svc-gh@ver-gh-1?bucket=github-oauth": {
				Source: "bucket",
				Catalog: &cliapi.MCPCatalogSnapshot{
					ID:         "00000000-0000-4000-8000-000000000010",
					BucketName: "github-oauth",
					URL:        "https://mcp.github.example/mcp",
					Catalog: cliapi.MCPCatalog{
						ProtocolVersion: "2025-03-26",
						Tools: []json.RawMessage{
							json.RawMessage(`{"name":"get_me","description":"MCP tool get_me","inputSchema":{"type":"object","required":["include_orgs"],"properties":{"include_orgs":{"type":"boolean"}}}}`),
							json.RawMessage(`{"name":"search_repositories","description":"Search GitHub repos","inputSchema":{"type":"object","required":["query"],"properties":{"query":{"type":"string"}}}}`),
						},
						Prompts: []json.RawMessage{
							json.RawMessage(`{"name":"get_me","description":"Prompt colliding with MCP tool"}`),
						},
					},
				},
			},
		},
	}

	targets := []finderServiceTarget{
		{ServiceID: "svc-gh", ServiceVersionID: "ver-gh-1", ServiceSlug: "@local/github-mcp", ServiceName: "GitHub MCP", Version: "1.0.0"},
		{ServiceID: "svc-a2a", ServiceVersionID: "ver-a2a-1", ServiceSlug: "dispute-agent", ServiceName: "Dispute Agent", Version: "1.0.0"},
	}
	grantCfg := &configfile.GrantConfig{
		Name:           "multi-surface-demo",
		DefaultBucket:  "default",
		ServiceBuckets: map[string]string{"github-mcp": "github-oauth"},
	}

	// 1. Browsing "github-mcp:" returns primary REST ops alongside bucket-synced MCP ops (replacing stale baseline MCP) with zero mcp_ prefixing.
	ghItems, _, err := executeFinderSearch(client, targets, "github-mcp:", 20, grantCfg)
	if err != nil {
		t.Fatalf("executeFinderSearch(github-mcp:) err=%v", err)
	}
	byCallID := make(map[string]finderResultItem, len(ghItems))
	for _, it := range ghItems {
		byCallID[it.CallID] = it
	}
	// Primary REST get_me and bucket MCP get_me must coexist cleanly with distinct detailKeys and preloaded MCP schemas.
	if _, ok := byCallID["github-mcp:get_me"]; !ok {
		t.Fatalf("missing primary REST github-mcp:get_me in %#v", byCallID)
	}
	mcpGetMe, ok := byCallID["github-mcp/mcp:get_me"]
	if !ok || mcpGetMe.BucketMCPDetail == nil {
		t.Fatalf("missing bucket MCP github-mcp/mcp:get_me with preloaded detail in %#v", byCallID)
	}
	if _, ok := byCallID["github-mcp/mcp:search_repositories"]; !ok {
		t.Fatalf("missing bucket MCP github-mcp/mcp:search_repositories in %#v", byCallID)
	}
	// Prompt colliding within /mcp itself disambiguates with prompt_, while stale baseline MCP tool is dropped.
	if _, ok := byCallID["github-mcp/mcp:prompt_get_me"]; !ok {
		t.Fatalf("expected intra-MCP prompt disambiguation github-mcp/mcp:prompt_get_me in %#v", byCallID)
	}
	if _, stale := byCallID["github-mcp/mcp:stale_baseline_tool"]; stale {
		t.Fatalf("expected bucket MCP snapshot to replace stale Registry baseline MCP tool")
	}
	if byCallID["github-mcp:get_me"].detailKey() == mcpGetMe.detailKey() {
		t.Fatalf("colliding REST and MCP operations must have distinct detailKeys, got %q", mcpGetMe.detailKey())
	}

	// 2. Surface-scoped query "github-mcp/mcp:" isolates strictly to /mcp operations.
	mcpOnly, _, err := executeFinderSearch(client, targets, "github-mcp/mcp:", 20, grantCfg)
	if err != nil || len(mcpOnly) != 3 {
		t.Fatalf("github-mcp/mcp: items=%#v err=%v", mcpOnly, err)
	}
	for _, it := range mcpOnly {
		if !strings.HasPrefix(it.CallID, "github-mcp/mcp:") {
			t.Fatalf("unexpected non-MCP item in github-mcp/mcp: results: %s", it.CallID)
		}
	}

	// 3. A2A operations format as `<slug>/a2a:<action>` and filter cleanly under "dispute-agent/a2a:".
	a2aItems, _, err := executeFinderSearch(client, targets, "dispute-agent/a2a:", 20, grantCfg)
	if err != nil || len(a2aItems) != 2 {
		t.Fatalf("dispute-agent/a2a: items=%#v err=%v", a2aItems, err)
	}
	a2aIDs := map[string]bool{a2aItems[0].CallID: true, a2aItems[1].CallID: true}
	if !a2aIDs["dispute-agent/a2a:sendMessage"] || !a2aIDs["dispute-agent/a2a:getTask"] {
		t.Fatalf("unexpected A2A call IDs: %#v", a2aIDs)
	}

	// 4. Surgical sync of a bucket-synced MCP tool preserves `<slug>/mcp:<tool>` in index.d.ts with Base target and MCP schema fields.
	workDir := t.TempDir()
	origWD, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	outPath, desc, syncErr := finderSyncHandlerWithClient(nil, mcpGetMe, mcpGetMe.BucketMCPDetail, nil)
	if syncErr != nil || desc.Operation != "github-mcp/mcp:get_me" || desc.Target != "github-mcp" {
		t.Fatalf("finderSyncHandlerWithClient = (%q, %#v, %v)", outPath, desc, syncErr)
	}
	rawTypes, err := os.ReadFile(outPath)
	if err != nil || !strings.Contains(string(rawTypes), `"github-mcp/mcp:get_me"`) || !strings.Contains(string(rawTypes), `include_orgs`) {
		t.Fatalf("unexpected synced bucket MCP types: err=%v content=%s", err, string(rawTypes))
	}
}
