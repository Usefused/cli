package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	cliapi "github.com/Usefused/cli/internal/api"
	"github.com/spf13/cobra"
)

// mustFindCommand resolves a registered Cobra command path or fails the test immediately.
func mustFindCommand(t *testing.T, path ...string) *cobra.Command {
	t.Helper()
	target, rest, err := RootCmd.Find(path)
	// An unresolved command indicates surface drift rather than a missing flag.
	if err != nil || len(rest) != 0 || target == RootCmd {
		t.Fatalf("resolve command %v: target=%v rest=%v err=%v", path, target, rest, err)
	}
	return target
}

// TestAgentReadCommandsExposeJSON keeps every documented structured read on the shared command-local JSON flag contract.
func TestAgentReadCommandsExposeJSON(t *testing.T) {
	commands := []*cobra.Command{
		serviceSearchCmd, serviceVersionsCmd, serviceShowCmd, serviceOperationsCmd, serviceOperationShowCmd, serviceWebhooksCmd, serviceValidateCmd,
		workspaceServicesListCmd, workspaceHasCmd, workspaceServiceVersionsCmd, workspaceServiceOperationsCmd,
		bucketListCmd, bucketShowCmd, bucketGetCmd, bucketSecretRevealCmd,
		mustFindCommand(t, "app", "list"),
		mustFindCommand(t, "app", "versions", "list"),
		mustFindCommand(t, "app", "show"),
		mustFindCommand(t, "app", "validate"),
		grantListCmd, grantGetCmd, grantExportCmd, grantTokensCmd, grantApprovalsCmd, grantValidateCmd,
		grantProviderListCmd, grantProviderGetCmd, grantProviderTestCmd,
		workspaceConnectionResourcesListCmd,
		whoAmICmd, workspaceAccessListCmd, teamListCmd, teamShowCmd,
		teamEligibleOwnersCmd, teamBuildAccessCmd, teamMemberListCmd, userListCmd, userShowCmd, configGetCmd, configListCmd, skillListCmd, skillPrintCmd,
		importStatusCmd,
	}
	// A missing local flag would make error output and success output disagree
	// about whether structured mode is active for that command.
	for _, command := range commands {
		// Every listed read command must declare its own --json flag.
		if command.Flags().Lookup(jsonOutputFlag) == nil {
			t.Errorf("%s does not expose --json", command.CommandPath())
		}
	}
}

// TestMutationCommandsDoNotInheritJSON keeps human-only mutating commands from accidentally advertising unreviewed JSON envelopes.
func TestMutationCommandsDoNotInheritJSON(t *testing.T) {
	for _, command := range []*cobra.Command{bucketInitCmd, bucketDeleteCmd, bucketSecretExportableCmd, serviceApplyCmd} {
		// Unreviewed mutations must remain without --json until their structured contract is designed.
		if command.Flags().Lookup(jsonOutputFlag) != nil {
			t.Errorf("%s unexpectedly exposes --json", command.CommandPath())
		}
	}
}

// TestMutationsNeededByAgentsExposeStableJSON verifies agent-facing v1 mutations expose reviewed structured JSON output.
func TestMutationsNeededByAgentsExposeStableJSON(t *testing.T) {
	commands := []*cobra.Command{
		mustFindCommand(t, "app", "apply"),
		mustFindCommand(t, "app", "deactivate"),
		grantCreateCmd,
		grantMintCmd,
		grantRevokeTokenCmd,
		grantRevokeCmd,
		grantApplyCmd,
		grantProviderAddCmd,
		grantSyncCmd,
		appSyncCmd,
		serviceSyncCmd,
		importApplyCmd,
		bucketSetCmd,
		bucketRemoveCmd,
	}
	// One-time tokens and structured receipts must never require parsing human prose.
	for _, command := range commands {
		// Every listed mutation has a reviewed success envelope for automation.
		if command.Flags().Lookup(jsonOutputFlag) == nil {
			t.Errorf("%s does not expose --json", command.CommandPath())
		}
	}
}

// TestWriteJSONPageUsesStablePaginationEnvelope verifies list pagination envelopes include items, total, limit, and offset.
func TestWriteJSONPageUsesStablePaginationEnvelope(t *testing.T) {
	command := &cobra.Command{}
	var out bytes.Buffer
	command.SetOut(&out)
	// Write one page and assert every pagination metadata field survives marshaling.
	if err := writeJSONPage(command, []map[string]string{{"id": "one"}}, 3, listFlags{Limit: 1, Offset: 2}); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Items  []map[string]string `json:"items"`
		Total  int                 `json:"total"`
		Limit  int                 `json:"limit"`
		Offset int                 `json:"offset"`
	}
	// Reject malformed JSON envelopes immediately.
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode JSON page: %v", err)
	}
	// Verify every envelope bound matches the input page.
	if len(result.Items) != 1 || result.Total != 3 || result.Limit != 1 || result.Offset != 2 {
		t.Fatalf("JSON page = %#v", result)
	}
}

// TestWriteJSONUsesEmptyArrayForNilSlices ensures empty list responses serialize as [] rather than null.
func TestWriteJSONUsesEmptyArrayForNilSlices(t *testing.T) {
	command := &cobra.Command{}
	var out bytes.Buffer
	command.SetOut(&out)
	var rows []string
	// Nil Go slices must normalize to [] for downstream JSON consumers.
	if err := writeJSON(command, rows); err != nil {
		t.Fatal(err)
	}
	// Exact output check guarantees no extra prose or null literal.
	if out.String() != "[]\n" {
		t.Fatalf("empty JSON slice = %q", out.String())
	}
}

// TestBucketListJSONUsesAPIPageWithoutHumanSummary confirms bucket list --json emits pure pagination JSON.
func TestBucketListJSONUsesAPIPageWithoutHumanSummary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"bucketSummaryPage":{"total":2,"items":[{"id":"bucket-1","workspace_id":"ws-1","name":"prod","is_default":true,"secret_count":3,"value_count":1,"created_at":"2026-07-21T00:00:00Z","updated_at":"2026-07-21T00:00:00Z"}]}}}`))
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "list", "--limit", "1", "--offset", "1", "--json"})
	var page jsonPage
	// Structured bucket output must parse cleanly without human summary footers.
	if err := json.Unmarshal([]byte(out), &page); err != nil {
		t.Fatalf("decode bucket JSON %q: %v", out, err)
	}
	// Pagination counts must reflect the Engine response and CLI flags.
	if page.Total != 2 || page.Limit != 1 || page.Offset != 1 {
		t.Fatalf("bucket JSON page = %#v", page)
	}
}

// TestWriteCommandErrorPreservesStructuredEngineFields verifies human-safe Engine diagnostics survive agent JSON output.
func TestWriteCommandErrorPreservesStructuredEngineFields(t *testing.T) {
	// JSON output exposes the same reviewed server detail as human output so an
	// agent can diagnose validation failures without parsing prose.
	command := &cobra.Command{Use: "inspect"}
	addJSONOutputFlag(command)
	// Activate JSON mode explicitly on the synthetic command.
	if err := command.Flags().Set(jsonOutputFlag, "true"); err != nil {
		t.Fatal(err)
	}
	apiError := &cliapi.APIError{
		Code: "runtime_contract_rejected", Message: "The runtime contract was rejected.",
		Category: "validation", Remediation: "Refresh the service contract and retry.", TraceID: "trace-1", RequestID: "request-1", HTTPStatus: http.StatusBadRequest,
	}
	apiError.Details.ServerDetail = `unknown field "items_path"`
	apiError.Details.ServiceID = "service-1"
	apiError.Details.ServiceVersionID = "version-1"
	apiError.Details.WorkspaceOutcome = "contract_snapshot_failed"

	var out bytes.Buffer
	// Wrap the Engine error to verify errors.As traversal during JSON projection.
	if err := writeCommandError(&out, command, fmt.Errorf("plan failed: %w", apiError)); err != nil {
		t.Fatal(err)
	}
	var envelope jsonErrorEnvelope
	// Decode the emitted JSON error envelope to verify exact field fidelity.
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error JSON %q: %v", out.String(), err)
	}
	// Core structured error metadata must survive intact.
	if envelope.OK || envelope.Error.Code != apiError.Code || envelope.Error.Message != apiError.Message ||
		envelope.Error.TraceID != "trace-1" || envelope.Error.RequestID != "request-1" || envelope.Error.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("error envelope = %#v", envelope)
	}
	// Server detail must remain accessible under details.server_detail.
	if envelope.Error.Details["server_detail"] != apiError.Details.ServerDetail {
		t.Fatalf("server detail = %#v", envelope.Error.Details)
	}
	// Partial outcome identifiers must survive for workspace remediation.
	if envelope.Error.Details["service_id"] != "service-1" || envelope.Error.Details["service_version_id"] != "version-1" || envelope.Error.Details["workspace_outcome"] != "contract_snapshot_failed" {
		t.Fatalf("partial outcome details = %#v", envelope.Error.Details)
	}
}

// TestWriteCommandErrorStructuresLocalFailures verifies non-API CLI errors serialize cleanly in JSON mode.
func TestWriteCommandErrorStructuresLocalFailures(t *testing.T) {
	command := &cobra.Command{Use: "inspect"}
	addJSONOutputFlag(command)
	_ = command.Flags().Set(jsonOutputFlag, "true")
	var out bytes.Buffer
	// Write a plain local validation error through the JSON error renderer.
	if err := writeCommandError(&out, command, errors.New("--version is required")); err != nil {
		t.Fatal(err)
	}
	var envelope jsonErrorEnvelope
	// Confirm valid JSON output.
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	// Local CLI errors use stable command_failed / cli classification.
	if envelope.Error.Code != "command_failed" || envelope.Error.Category != "cli" || envelope.Error.Message != "--version is required" {
		t.Fatalf("local error envelope = %#v", envelope)
	}
}

// TestWriteCommandErrorPreservesStrictImportDiagnostics verifies strict import diagnostics survive JSON error serialization.
func TestWriteCommandErrorPreservesStrictImportDiagnostics(t *testing.T) {
	command := &cobra.Command{Use: "import-plan"}
	addJSONOutputFlag(command)
	_ = command.Flags().Set(jsonOutputFlag, "true")
	strictError := &cliapi.SpecImportStrictError{
		HTTPStatus: http.StatusUnprocessableEntity, Code: "strict_import_rejected", Message: "Contract diagnostics must be resolved.",
		Diagnostics: []cliapi.SpecImportDiagnostic{{Code: "missing_operation_id", Severity: "error", Path: "/payments"}},
	}
	var out bytes.Buffer
	// Render strict import errors into JSON mode.
	if err := writeCommandError(&out, command, strictError); err != nil {
		t.Fatal(err)
	}
	var envelope jsonErrorEnvelope
	// Confirm valid JSON output.
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	diagnostics, ok := envelope.Error.Details["diagnostics"].([]any)
	// Structured diagnostics slice must be retained verbatim for agent repair loops.
	if envelope.Error.Code != "strict_import_rejected" || !ok || len(diagnostics) != 1 {
		t.Fatalf("strict import envelope = %#v", envelope)
	}
}

// TestWriteCommandErrorKeepsHumanOutput verifies non-JSON commands keep plain newline-terminated stderr messages.
func TestWriteCommandErrorKeepsHumanOutput(t *testing.T) {
	command := &cobra.Command{Use: "inspect"}
	var out bytes.Buffer
	// Render without --json set.
	if err := writeCommandError(&out, command, errors.New("plain failure")); err != nil {
		t.Fatal(err)
	}
	// Plain terminal output must not emit JSON wrappers.
	if out.String() != "plain failure\n" {
		t.Fatalf("human error output = %q", out.String())
	}
}

// TestWriteCommandErrorClassifiesCobraUsageFailures ensures argument count rejections emit invalid_arguments validation errors.
func TestWriteCommandErrorClassifiesCobraUsageFailures(t *testing.T) {
	command := &cobra.Command{Use: "inspect"}
	addJSONOutputFlag(command)
	_ = command.Flags().Set(jsonOutputFlag, "true")
	var out bytes.Buffer
	// Render a standard Cobra argument-count error in JSON mode.
	if err := writeCommandError(&out, command, errors.New("accepts 1 arg(s), received 0")); err != nil {
		t.Fatal(err)
	}
	var envelope jsonErrorEnvelope
	// Confirm valid JSON output.
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	// Usage failures must classify as invalid_arguments validation errors.
	if envelope.Error.Code != "invalid_arguments" || envelope.Error.Category != "validation" {
		t.Fatalf("usage error envelope = %#v", envelope)
	}
}

// TestJSONReadCommandRendersStructuredAPIError verifies end-to-end JSON error emission on a real Cobra read command.
func TestJSONReadCommandRendersStructuredAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"registry_request_failed","message":"Registry dependency failed.","category":"dependency","retryable":true,"remediation":"Retry the request.","trace_id":"trace-1"}}`))
	}))
	defer server.Close()

	oldEngineURL, oldAPIKey, oldConfigFile := EngineURL, APIKey, ConfigFile
	t.Cleanup(func() {
		EngineURL, APIKey, ConfigFile = oldEngineURL, oldAPIKey, oldConfigFile
		resetHelpFlags(RootCmd)
	})
	EngineURL, APIKey, ConfigFile = server.URL, "fsk_test", ""
	resetHelpFlags(RootCmd)
	var stdout, cobraErr, rendered bytes.Buffer
	RootCmd.SetOut(&stdout)
	RootCmd.SetErr(&cobraErr)
	RootCmd.SetArgs([]string{"service", "show", "--registry", "github", "--json"})
	executed, commandErr := RootCmd.ExecuteC()
	// Simulated 503 must return an error through Cobra execution.
	if commandErr == nil {
		t.Fatal("expected service show to fail")
	}
	// Render the returned command error via writeCommandError.
	if err := writeCommandError(&rendered, executed, commandErr); err != nil {
		t.Fatal(err)
	}
	// Failed commands must not pollute stdout or stderr prior to writeCommandError.
	if stdout.Len() != 0 || cobraErr.Len() != 0 {
		t.Fatalf("failure polluted normal output: stdout=%q stderr=%q", stdout.String(), cobraErr.String())
	}
	var envelope jsonErrorEnvelope
	// Rendered error output must decode as a valid JSON error envelope.
	if err := json.Unmarshal(rendered.Bytes(), &envelope); err != nil {
		t.Fatalf("decode rendered error %q: %v", rendered.String(), err)
	}
	// Preserve error code, retryability, and canonical command path.
	if envelope.Error.Code != "registry_request_failed" || !envelope.Error.Retryable || envelope.Error.Command != "fused-cli service show" {
		t.Fatalf("rendered error = %#v", envelope)
	}
}
