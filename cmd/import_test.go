package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/cli/internal/api"
	"github.com/spf13/cobra"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type importApplyRequestCapture struct {
	saw  bool
	body map[string]string
}

const importApplyTestPlanID = "11111111-1111-4111-8111-111111111111"

// newImportApplyTestServer returns a complete committed proof for the exact captured receipt.
func newImportApplyTestServer(t *testing.T) (*httptest.Server, *importApplyRequestCapture) {
	t.Helper()
	capture := &importApplyRequestCapture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Receipt apply must never silently recompute the reviewed plan.
		if r.URL.Path == "/integrations/import/plan" {
			t.Fatal("apply must not re-plan when a receipt exists")
		}
		// The fixture admits only the single mutation boundary under test.
		if r.URL.Path != "/integrations/import/apply" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		capture.saw = true
		// An unreadable request would invalidate the receipt-identity assertion.
		if err := json.NewDecoder(r.Body).Decode(&capture.body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"applied","plan_id":"` + importApplyTestPlanID + `","operation_id":"` + importApplyTestPlanID + `","phase":"complete","commit_state":"committed","service_id":"22222222-2222-4222-8222-222222222222","service_version_id":"33333333-3333-4333-8333-333333333333","slug":"widgets","is_new_service":false,"action":"update_version","version":"2026-07-14","revision":2}`))
	}))
	return server, capture
}

// setImportTestAPI redirects global CLI Engine settings to a local httptest server for one test.
func setImportTestAPI(t *testing.T, serverURL string) {
	t.Helper()
	previousEngineURL, previousAPIKey := EngineURL, APIKey
	EngineURL, APIKey = serverURL, "fsk_test"
	t.Cleanup(func() { EngineURL, APIKey = previousEngineURL, previousAPIKey })
}

// importPlanSpanAttribute locates a recorded OTEL attribute across spans for import telemetry assertions.
func importPlanSpanAttribute(spans tracetest.SpanStubs, key string) (any, bool) {
	for _, span := range spans {
		for _, value := range span.Attributes {
			// Match exact attribute key name before extracting its concrete value.
			if string(value.Key) == key {
				return value.Value.AsInterface(), true
			}
		}
	}
	return nil, false
}

// assertImportPlanSpanAttribute checks that one bounded telemetry attribute matches the expected value.
func assertImportPlanSpanAttribute(t *testing.T, spans tracetest.SpanStubs, key string, want any) {
	t.Helper()
	value, ok := importPlanSpanAttribute(spans, key)
	// Missing or altered telemetry dimensions break audit parity.
	if !ok || value != want {
		t.Fatalf("%s OTEL attribute = %#v, present=%v, want %#v", key, value, ok, want)
	}
}

// TestImportApplyFlagsOmitLegacySourceHash guards the apply flag contract against retired source-hash authorization.
func TestImportApplyFlagsOmitLegacySourceHash(t *testing.T) {
	// Combined Registry review_hash replaced source-hash authorization on apply.
	if importApplyCmd.Flags().Lookup("source-hash") != nil {
		t.Fatal("legacy --source-hash apply flag must not remain registered")
	}
}

// TestImportApplyUsesReceiptWithoutReplanning covers "apply reads the most
// recent local receipt" -- it must post plan_id/review_hash straight from
// the receipt file, never re-plan.
func TestImportApplyUsesReceiptWithoutReplanning(t *testing.T) {
	dir := t.TempDir()
	server, capture := newImportApplyTestServer(t)
	defer server.Close()
	receiptPath := filepath.Join(dir, ".fused/.state/import.plan.json")
	// Create the conventional state directory before writing the fixture receipt.
	if err := os.MkdirAll(filepath.Dir(receiptPath), 0755); err != nil {
		t.Fatal(err)
	}
	receipt := importPlanReceipt{Slug: "widgets", PlanID: importApplyTestPlanID, ReviewHash: "review-3", SourceHash: "hash-3", EngineURL: server.URL}
	data, _ := json.Marshal(receipt)
	// Persist the reviewed receipt on disk so `service import apply` reads it by default.
	if err := os.WriteFile(receiptPath, data, 0644); err != nil {
		t.Fatal(err)
	}

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "import", "apply"})

	// Apply must post directly to /integrations/import/apply using the receipt's plan_id and review_hash.
	if !capture.saw {
		t.Fatal("expected a request to /integrations/import/apply")
	}
	if capture.body["plan_id"] != importApplyTestPlanID || capture.body["review_hash"] != "review-3" {
		t.Errorf("expected plan_id/review_hash from the receipt, got %#v", capture.body)
	}
	if _, exists := capture.body["source_hash"]; exists {
		t.Errorf("source_hash must not authorize apply, got %#v", capture.body)
	}
	if !strings.Contains(out, "22222222-2222-4222-8222-222222222222") || !strings.Contains(out, "2026-07-14") {
		t.Errorf("expected apply result naming service/version, got %q", out)
	}
	if !strings.Contains(out, "revision 2") {
		t.Errorf("expected apply result naming the internal revision, got %q", out)
	}
}

// TestSpecImportTimeoutUsesLargeDefaultAndExplicitOverride protects the split
// between ordinary one-minute requests and source-size-dependent import work.
func TestSpecImportTimeoutUsesLargeDefaultAndExplicitOverride(t *testing.T) {
	// Default import work receives a 20-minute ceiling when --timeout is unset.
	if got := specImportTimeout(&cobra.Command{}); got != 20*time.Minute {
		t.Fatalf("default spec import timeout = %s, want 20m", got)
	}

	previous := RequestTimeout
	t.Cleanup(func() { RequestTimeout = previous })
	for _, args := range [][]string{{"--timeout", "37s", "apply"}, {"apply", "--timeout", "37s"}} {
		RequestTimeout = api.DefaultTimeout
		root := &cobra.Command{Use: "fused-cli"}
		apply := &cobra.Command{Use: "apply"}
		root.PersistentFlags().DurationVar(&RequestTimeout, "timeout", api.DefaultTimeout, "test timeout")
		root.AddCommand(apply)
		root.SetArgs(args)
		apply.RunE = func(cmd *cobra.Command, _ []string) error {
			// An explicit --timeout flag must override the 20m default in any flag position.
			if got := specImportTimeout(cmd); got != 37*time.Second {
				t.Fatalf("explicit spec import timeout = %s, want 37s", got)
			}
			return nil
		}
		if err := root.Execute(); err != nil {
			t.Fatalf("execute %v: %v", args, err)
		}
	}
}

// TestImportApplyTimeoutIsOutcomeUnknownAndNotRetried proves the CLI neither
// claims failure nor replays a one-shot mutation after losing its response.
func TestImportApplyTimeoutIsOutcomeUnknownAndNotRetried(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
		time.Sleep(100 * time.Millisecond)
	}))
	defer server.Close()
	setImportTestAPI(t, server.URL)

	receiptPath := writeImportTimeoutReceipt(t, server.URL)

	previous := RequestTimeout
	RequestTimeout = 10 * time.Millisecond
	t.Cleanup(func() { RequestTimeout = previous })
	command := &cobra.Command{Use: "apply"}
	command.SetContext(context.Background())
	command.Flags().Duration("timeout", api.DefaultTimeout, "test timeout")
	// Mark --timeout changed so specImportTimeout uses the 10ms test budget.
	if err := command.Flags().Set("timeout", RequestTimeout.String()); err != nil {
		t.Fatal(err)
	}

	err := runImportApply(command, importSpecApplyOptions{receiptPath: receiptPath})
	assertUnknownImportApplyTimeout(t, command, err, requests.Load())
}

// TestImportApplyMalformedSuccessRecoversThroughStatus proves a non-timeout 2xx
// body cannot record applied success or fall through to generic retry advice.
func TestImportApplyMalformedSuccessRecoversThroughStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"applied"`))
	}))
	defer server.Close()
	setImportTestAPI(t, server.URL)
	receiptPath := writeImportTimeoutReceipt(t, server.URL)
	command := &cobra.Command{Use: "apply"}
	command.SetContext(context.Background())
	err := runImportApply(command, importSpecApplyOptions{receiptPath: receiptPath})
	var unknown *importApplyOutcomeUnknownError
	// Malformed proof is unknown without pretending the configured budget expired.
	if !errors.As(err, &unknown) || unknown.timedOut || !strings.Contains(err.Error(), "fused-cli service import status "+importApplyTestPlanID) || strings.Contains(err.Error(), "future large imports") {
		t.Fatalf("malformed apply recovery = %T %v", err, err)
	}
	classified := classifyCommandError(command, err)
	// Structured classification must mark malformed 2xx proof as non-retryable unknown commit state.
	if classified.Code != "import_apply_outcome_unknown" || classified.Retryable || classified.CommitState != "unknown" || strings.Contains(strings.ToLower(classified.Message), "timeout") {
		t.Fatalf("malformed apply classification = %#v", classified)
	}
	// Non-timeout proof loss must omit deadline metadata instead of presenting a
	// configured budget as an elapsed duration.
	if _, present := classified.Details["timeout_ms"]; present {
		t.Fatalf("malformed apply classification retained timeout metadata: %#v", classified)
	}
}

// TestImportApplyCommittedPartialRecordsMutationEvidence proves a post-commit
// Engine failure remains an error while still leaving a durable OTEL audit event.
func TestImportApplyCommittedPartialRecordsMutationEvidence(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusFailedDependency)
		// The Engine owns this reviewed envelope, so the CLI can preserve its
		// recovery contract without recording the diagnostic text in telemetry.
		_, _ = w.Write([]byte(`{"error":{"code":"import_workspace_activation_failed","message":"The service was published, but workspace activation failed.","category":"partial","phase":"workspace_activation","operation_id":"` + importApplyTestPlanID + `","request_id":"request-1","commit_state":"committed","recovery":"fused-cli service add chargebee"}}`))
	}))
	defer server.Close()
	setImportTestAPI(t, server.URL)

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	ctx, span := provider.Tracer("test").Start(t.Context(), "cli.service.import.apply")
	command := &cobra.Command{Use: "apply"}
	command.SetContext(ctx)
	command.SetOut(&strings.Builder{})
	err := runImportApply(command, importSpecApplyOptions{receiptPath: writeImportTimeoutReceipt(t, server.URL)})
	span.End()

	var apiError *api.APIError
	// A committed partial must not be rewritten as outcome-unknown or success.
	if !errors.As(err, &apiError) || apiError.CommitState != "committed" || apiError.Phase != "workspace_activation" {
		t.Fatalf("committed partial = %T %v", err, err)
	}
	spans := exporter.GetSpans()
	if got := countAppliedChangeEvents(spans); got != 1 {
		t.Fatalf("applied change event count = %d, want 1", got)
	}
	assertImportPlanSpanAttribute(t, spans, "outcome", "partial")
	assertImportPlanSpanAttribute(t, spans, "failure_phase", "workspace_activation")
	// User-facing diagnostics are deliberately absent from bounded audit data.
	if strings.Contains(spanText(spans), apiError.Message) || strings.Contains(spanText(spans), apiError.Recovery) {
		t.Fatalf("telemetry contains Engine diagnostic text: %s", spanText(spans))
	}
}

// writeImportTimeoutReceipt preserves the real receipt boundary so the test
// exercises slug-based recovery guidance instead of constructing hidden state.
func writeImportTimeoutReceipt(t *testing.T, engineURL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "receipt.json")
	receipt := importPlanReceipt{Slug: "large-api", PlanID: importApplyTestPlanID, ReviewHash: "review-large", EngineURL: engineURL}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// assertUnknownImportApplyTimeout verifies both the human and structured
// contracts while keeping retry count explicit.
func assertUnknownImportApplyTimeout(t *testing.T, command *cobra.Command, err error, requests int32) {
	t.Helper()
	var unknown *importApplyOutcomeUnknownError
	// Timeout must classify as importApplyOutcomeUnknownError wrapping context.DeadlineExceeded.
	if !errors.As(err, &unknown) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("apply timeout = %T %v, want outcome-unknown deadline", err, err)
	}
	// One-shot apply requests must never be replayed automatically after timing out.
	if requests != 1 {
		t.Fatalf("apply request count = %d, want one", requests)
	}
	// Remediation must direct recovery through `service import status`.
	if !strings.Contains(err.Error(), "fused-cli service import status "+importApplyTestPlanID) {
		t.Fatalf("timeout remediation = %q", err)
	}
	assertTimeoutErrorHidesEngineURL(t, err)
	classified := classifyCommandError(command, err)
	if classified.Code != "import_apply_outcome_unknown" || classified.Retryable || classified.CommitState != "unknown" || classified.Recovery != "fused-cli service import status "+importApplyTestPlanID {
		t.Fatalf("classified timeout = %#v", classified)
	}
}

// assertTimeoutErrorHidesEngineURL prevents Go transport errors from exposing
// a private Engine endpoint through the human timeout message.
func assertTimeoutErrorHidesEngineURL(t *testing.T, err error) {
	t.Helper()
	// Transport errors can embed the full URL, so neither HTTP scheme may render.
	if strings.Contains(err.Error(), "http://") || strings.Contains(err.Error(), "https://") {
		t.Fatalf("timeout error leaked Engine URL: %q", err)
	}
}

// TestImportApplyOutcomeUnknownSanitizesOperationID prevents edited receipts
// from injecting terminal text into the recommended status command.
func TestImportApplyOutcomeUnknownSanitizesOperationID(t *testing.T) {
	err := &importApplyOutcomeUnknownError{
		cause: context.DeadlineExceeded, timeout: time.Minute,
		operationID: "bad` && echo secret",
	}
	// Non-UUID operation IDs must be replaced with the static placeholder.
	if strings.Contains(err.Error(), "echo secret") || !strings.Contains(err.Error(), "fused-cli service import status <operation-id>") {
		t.Fatalf("unsafe timeout remediation = %q", err)
	}
}

// TestClassifyImportAPIErrorPreservesRecoveryFields keeps the Registry's slim
// safe error contract intact in CLI JSON output.
func TestClassifyImportAPIErrorPreservesRecoveryFields(t *testing.T) {
	apiError := &api.APIError{
		Code: "IMPORT_APPLY_FAILED", Message: "failed to apply import plan",
		Phase: "registry_apply", OperationID: "11111111-1111-4111-8111-111111111111",
		CommitState: "unknown", Recovery: "fused-cli service import status 11111111-1111-4111-8111-111111111111",
	}
	result := classifyCommandError(&cobra.Command{Use: "apply"}, apiError)
	if result.Phase != apiError.Phase || result.OperationID != apiError.OperationID || result.CommitState != apiError.CommitState || result.Recovery != apiError.Recovery {
		t.Fatalf("classified import error = %#v", result)
	}
}

// TestRunImportStatusPrintsCommittedResult verifies the composite recovery
// command reads status once and renders the stored service identity.
func TestRunImportStatusPrintsCommittedResult(t *testing.T) {
	operationID := "11111111-1111-4111-8111-111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Whitespace accepted by the CLI must not survive into the route segment.
		if r.URL.Path != "/integrations/import/operations/"+operationID {
			t.Fatalf("status path = %q", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(api.SpecImportStatusResponse{
			Status: "applied", OperationID: operationID,
			Phase: "complete", CommitState: "committed", ServiceID: "svc-1",
			Version: "2026-08-25", Revision: 4,
		})
	}))
	defer server.Close()
	setImportTestAPI(t, server.URL)
	command := &cobra.Command{Use: "status"}
	output := &strings.Builder{}
	command.SetOut(output)
	if err := runImportStatus(command, "  "+operationID+"  "); err != nil {
		t.Fatalf("runImportStatus: %v", err)
	}
	if !strings.Contains(output.String(), "applied (complete, committed)") || !strings.Contains(output.String(), "Service svc-1 · version 2026-08-25 · revision 4") {
		t.Fatalf("status output = %q", output)
	}
}

// TestRunImportStatusPrintsTerminalRecovery ensures failed and incomplete
// committed operations show a stable code without a blank guessed service row.
func TestRunImportStatusPrintsTerminalRecovery(t *testing.T) {
	operationID := "11111111-1111-4111-8111-111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.SpecImportStatusResponse{
			Status: "applied", OperationID: operationID,
			Phase: "failed", CommitState: "committed", Code: "IMPORT_RESULT_UNAVAILABLE",
			Recovery: "fused-cli service import discover --help",
		})
	}))
	defer server.Close()
	setImportTestAPI(t, server.URL)
	command := &cobra.Command{Use: "status"}
	output := &strings.Builder{}
	command.SetOut(output)
	if err := runImportStatus(command, operationID); err != nil {
		t.Fatalf("runImportStatus: %v", err)
	}
	if !strings.Contains(output.String(), "Code: IMPORT_RESULT_UNAVAILABLE") || !strings.Contains(output.String(), "fused-cli service import discover --help") || strings.Contains(output.String(), "Service  ·") {
		t.Fatalf("terminal status output = %q", output)
	}
}

// TestRunImportStatusUsesSharedJSONOutput verifies status reads use the common
// command-local flag and encoder instead of maintaining parallel JSON state.
func TestRunImportStatusUsesSharedJSONOutput(t *testing.T) {
	operationID := "11111111-1111-4111-8111-111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.SpecImportStatusResponse{
			Status: "pending", OperationID: operationID,
			Phase: "ready", CommitState: "unknown", Guidance: "import apply is in progress; poll status again",
		})
	}))
	defer server.Close()
	setImportTestAPI(t, server.URL)
	command := &cobra.Command{Use: "status"}
	addJSONOutputFlag(command)
	// Setting the shared flag is the only supported structured-output switch;
	// no package-global status boolean should influence this direct command.
	if err := command.Flags().Set(jsonOutputFlag, "true"); err != nil {
		t.Fatal(err)
	}
	output := &strings.Builder{}
	command.SetOut(output)
	// The direct runner must observe the command-local flag without Cobra's
	// package-global execution state.
	if err := runImportStatus(command, operationID); err != nil {
		t.Fatalf("runImportStatus JSON: %v", err)
	}
	// Pending JSON carries poll guidance without presenting the same command as terminal recovery.
	if !strings.Contains(output.String(), `"operation_id":"`+operationID+`"`) || !strings.Contains(output.String(), `"guidance":"import apply is in progress; poll status again"`) || strings.Contains(output.String(), `"recovery"`) {
		t.Fatalf("shared status JSON output = %q", output)
	}
}

// TestImportApplyRejectsReceiptForDifferentEngine stops cross-Engine receipt replay locally before any request.
func TestImportApplyRejectsReceiptForDifferentEngine(t *testing.T) {
	dir := t.TempDir()
	var requestCount int
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requestCount++
	}))
	defer server.Close()
	receiptPath := filepath.Join(dir, ".fused/.state/import.plan.json")
	if err := os.MkdirAll(filepath.Dir(receiptPath), 0755); err != nil {
		t.Fatal(err)
	}
	receipt := importPlanReceipt{
		Slug: "widgets", PlanID: "plan-3", ReviewHash: "review-3", SourceHash: "hash-3",
		EngineURL: "https://different-engine.example.com",
	}
	data, _ := json.Marshal(receipt)
	if err := os.WriteFile(receiptPath, data, 0644); err != nil {
		t.Fatal(err)
	}

	out := runCommandInDirExpectError(t, dir, server.URL, []string{"service", "import", "apply"})
	if !strings.Contains(out, "receipt targets") {
		t.Fatalf("expected target mismatch, got %q", out)
	}
	if requestCount != 0 {
		t.Fatalf("target mismatch must happen before import mutation; got %d request(s)", requestCount)
	}
}

// TestImportApplyPlanIDRequiresReviewHash guards the direct apply contract:
// --plan-id alone isn't enough because Registry owns the combined source and overlay review identity.
func TestImportApplyPlanIDRequiresReviewHash(t *testing.T) {
	dir := t.TempDir()
	oldwd, _ := os.Getwd()
	defer os.Chdir(oldwd)
	os.Chdir(dir)

	oldEngineURL, oldAPIKey := EngineURL, APIKey
	defer func() { EngineURL, APIKey = oldEngineURL, oldAPIKey }()
	EngineURL, APIKey = "http://example.invalid", "fsk_test"

	err := runImportApply(RootCmd, importSpecApplyOptions{planID: "plan-4"})
	if err == nil || !strings.Contains(err.Error(), "--review-hash") {
		t.Fatalf("expected a --review-hash-required error, got %v", err)
	}
}

// TestResolveImportApplyReceiptValidatesFlagPairsAndLegacyReceipts rejects partial direct flags and receipts lacking review_hash.
func TestResolveImportApplyReceiptValidatesFlagPairsAndLegacyReceipts(t *testing.T) {
	tests := []struct {
		name string
		opts importSpecApplyOptions
		want string
	}{
		{name: "review without plan", opts: importSpecApplyOptions{reviewHash: "review-1"}, want: "--plan-id is required"},
		{name: "receipt and direct", opts: importSpecApplyOptions{planID: "plan-1", reviewHash: "review-1", receiptPath: "receipt.json"}, want: "cannot be combined"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := resolveImportApplyReceipt(test.opts)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}

	legacyPath := filepath.Join(t.TempDir(), "legacy-receipt.json")
	if err := os.WriteFile(legacyPath, []byte(`{"plan_id":"plan-1","source_hash":"source-1"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := resolveImportApplyReceipt(importSpecApplyOptions{receiptPath: legacyPath})
	if err == nil || !strings.Contains(err.Error(), "no review_hash") {
		t.Fatalf("legacy source-only receipt must fail closed, got %v", err)
	}
}
