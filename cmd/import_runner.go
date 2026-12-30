package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/Usefused/cli/internal/api"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// defaultImportReceiptPath is deliberately a single fixed path, not one keyed
// per-service the way defaultReceiptPath(configKey) is for declarative
// configs: "service import apply" always means "apply the most recent discovery
// import plan", because there is no directory of many discovery receipts to
// disambiguate between.
const defaultImportReceiptPath = ".fused/.state/import.plan.json"

// defaultSpecImportTimeout gives bounded parser and set-based persistence work
// enough time without weakening the one-minute feedback loop for ordinary CLI
// reads. Large reviewed contracts can legitimately contain thousands of rows.
const defaultSpecImportTimeout = 20 * time.Minute

type importSpecApplyOptions struct {
	planID      string
	reviewHash  string
	receiptPath string
	cloud       bool
}

// importApplyOutcomeUnknownError distinguishes a lost response from a proven
// mutation failure. Import plans are one-shot, so callers must never use the
// generic retryable timeout classification to replay the same receipt.
type importApplyOutcomeUnknownError struct {
	cause       error
	timeout     time.Duration
	operationID string
	timedOut    bool
}

// Error explains both sides of the ambiguous boundary without exposing the
// Engine URL, credentials, source, or remote response body.
func (e *importApplyOutcomeUnknownError) Error() string {
	prefix := "import apply outcome is unknown."
	// Only a real deadline should claim elapsed timeout or suggest a larger future budget.
	if e.timedOut {
		prefix = fmt.Sprintf("import apply outcome is unknown after %s.", e.timeout)
	}
	return prefix + " " + e.remediation()
}

// Unwrap preserves deadline inspection for logs while command classification
// remains on the safer, non-retryable import-specific error.
func (e *importApplyOutcomeUnknownError) Unwrap() error {
	return e.cause
}

// remediation directs recovery through the durable read-only operation status
// because a blind mutation retry is unnecessary and may obscure the outcome.
func (e *importApplyOutcomeUnknownError) remediation() string {
	recovery := fmt.Sprintf("Check the durable outcome with `fused-cli service import status %s`.", safeImportOperationID(e.operationID))
	// Timeout tuning is relevant only when a deadline, rather than reset or malformed proof, lost the response.
	if e.timedOut {
		recovery += fmt.Sprintf(" For future large imports, set `--timeout` above %s.", e.timeout)
	}
	return recovery
}

// safeImportOperationID prevents a locally edited receipt from injecting
// terminal or shell syntax into the exact recovery command.
func safeImportOperationID(value string) string {
	operationID, err := uuid.Parse(strings.TrimSpace(value))
	// Only canonical UUIDs are safe and useful in the status command.
	if err != nil {
		return "<operation-id>"
	}
	return operationID.String()
}

// importPlanReceipt mirrors planReceipt's shape (config_runner.go) for the
// same reason: a local, on-disk record of what was just planned during
// `service import discover`, so a later `service import apply` knows what
// plan_id and review_hash to send without re-running discovery.
type importPlanReceipt struct {
	RepairMode       string `json:"repair_mode"`
	RegistryTarget   string `json:"registry_target,omitempty"`
	Slug             string `json:"slug,omitempty"`
	PlanID           string `json:"plan_id"`
	ReviewHash       string `json:"review_hash"`
	SourceHash       string `json:"source_hash,omitempty"`
	OverlayHash      string `json:"overlay_hash,omitempty"`
	SourceBundleHash string `json:"source_bundle_hash,omitempty"`
	EngineURL        string `json:"engine_url,omitempty"`
	CreatedAt        string `json:"created_at,omitempty"`
}

// selectImportRegistryTarget resolves the explicit or acknowledged Registry target for apply/status headers and receipts.
func selectImportRegistryTarget(cloud bool, sourceOrReceiptTarget string) string {
	// An explicit --cloud flag always selects Fused Cloud Registry.
	if cloud {
		return "cloud"
	}
	// Preserve canonical 'local' or 'cloud' provenance recorded by Engine or a prior receipt.
	if sourceOrReceiptTarget == "local" || sourceOrReceiptTarget == "cloud" {
		return sourceOrReceiptTarget
	}
	return ""
}

// isURL reports whether s starts with an HTTP or HTTPS scheme.
func isURL(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// printImportDiagnostics distinguishes completed corrections from unresolved contract warnings.
func printImportDiagnostics(out io.Writer, diagnostics []api.SpecImportDiagnostic) {
	// Empty diagnostics need no review section.
	if len(diagnostics) == 0 {
		return
	}
	fmt.Fprintf(out, "Diagnostics (%d):\n", len(diagnostics))
	for _, diagnostic := range diagnostics {
		severity := strings.ToUpper(strings.TrimSpace(diagnostic.Severity))
		// Older servers may omit an informational severity.
		if severity == "" {
			severity = "INFO"
		}
		// Completed repairs are informational; incomplete contracts remain clearly distinguished.
		if diagnostic.Correction != nil {
			label := "Corrected"
			// Report-only describes required authoring work, never completed repairs.
			if diagnostic.Disposition == "suggested" {
				label = "Suggested"
			}
			// Unknown response bodies are a documented limitation, not a completed schema repair.
			if diagnostic.Disposition == "incomplete" {
				label = "Unspecified"
			}
			fmt.Fprintf(out, "  %s: %s\n    Source: %s · rule %s v%s\n", label, compactDiagnosticText(diagnostic.Message), compactDiagnosticText(diagnostic.Pointer), compactDiagnosticText(diagnostic.Correction.Rule), compactDiagnosticText(diagnostic.Correction.Version))
			continue
		}
		fmt.Fprintf(out, "  - %s %s [%s]: %s\n", severity, compactDiagnosticText(diagnostic.Code), importDiagnosticLocation(diagnostic), compactDiagnosticText(diagnostic.Message))
		// Actionable detail is separate from the stable summary so scripts and people receive the same repair reason.
		if detail := compactDiagnosticText(diagnostic.Detail); detail != "" {
			fmt.Fprintf(out, "    Detail: %s\n", detail)
		}
		// Suggested actions belong only to diagnostics that still require attention.
		if recommendation := compactDiagnosticText(diagnostic.Recommendation); recommendation != "" {
			fmt.Fprintf(out, "    Recommendation: %s\n", recommendation)
		}
	}
}

// importDiagnosticLocation picks the most specific available coordinate for a Registry diagnostic line.
func importDiagnosticLocation(diagnostic api.SpecImportDiagnostic) string {
	method := strings.ToUpper(strings.TrimSpace(diagnostic.Method))
	path := strings.TrimSpace(diagnostic.Path)
	// Prefer HTTP method + path coordinates when the diagnostic is bound to an endpoint.
	if method != "" || path != "" {
		return strings.TrimSpace(method + " " + path)
	}
	// Fall back to operation ID when no HTTP route was recorded.
	if operationID := strings.TrimSpace(diagnostic.OperationID); operationID != "" {
		return operationID
	}
	return compactDiagnosticText(diagnostic.Scope)
}

// compactDiagnosticText collapses multiline whitespace so diagnostic summaries render on one terminal line.
func compactDiagnosticText(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

// runImportApply validates the reviewed receipt, submits one mutation attempt,
// and records success only after the client proves the exact committed result.
func runImportApply(cmd *cobra.Command, opts importSpecApplyOptions) error {
	receipt, err := resolveImportApplyReceipt(opts)
	// Receipt or direct-flag validation must pass before creating a network client.
	if err != nil {
		return err
	}
	timeout := specImportTimeout(cmd)
	// Apply uses the same import-specific budget as planning so reviewed large
	// contracts are not cut off while their bounded SQL batches are committing.
	client, err := getAPIClientWithTimeout(timeout)
	// Client configuration errors stop before any apply request is attempted.
	if err != nil {
		return err
	}
	// Direct --plan-id apply targets the active Engine because no receipt file recorded one.
	if opts.planID != "" {
		receipt.EngineURL = canonicalEngineURLOrRaw(client.BaseURL)
	}
	// Refuse applying a receipt created against a different Engine deployment.
	if err := validateReceiptEngineURL(receipt.EngineURL, client.BaseURL); err != nil {
		return fmt.Errorf("import receipt target invalid: %w", err)
	}
	// Replay the Registry target recorded at discovery time (or --cloud when applying by raw --plan-id).
	client.RegistryTarget = selectImportRegistryTarget(opts.cloud, receipt.RegistryTarget)
	resp, err := client.ApplySpecImport(receipt.PlanID, receipt.ReviewHash)
	if err != nil {
		var unknown *api.SpecImportApplyOutcomeUnknownError
		// Structured safe HTTP errors are authoritative; every marked transport or proof failure recovers by status.
		if errors.As(err, &unknown) {
			return newImportApplyOutcomeUnknownError(cmd, err, timeout, receipt.PlanID)
		}
		var apiError *api.APIError
		// A structured committed partial failure is still mutation evidence even
		// though the requested composite outcome did not fully complete.
		if errors.As(err, &apiError) && apiError.CommitState == "committed" {
			recordAppliedChange(cmd.Context(), cmd.CommandPath(), "service_import")
			trace.SpanFromContext(cmd.Context()).SetAttributes(
				attribute.String("outcome", "partial"),
				attribute.String("failure_phase", safeImportFailurePhase(apiError.Phase)),
			)
		}
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "service_import")
	// Structured apply returns the complete committed proof that the API client already validated against the receipt.
	if wantsJSON(cmd) {
		return writeJSON(cmd, resp)
	}
	printImportApplyResult(cmd.OutOrStdout(), resp)
	return nil
}

// safeImportFailurePhase keeps remote phase text out of telemetry while retaining the reviewed partial-apply stage.
func safeImportFailurePhase(value string) string {
	// Workspace activation is the only Engine-local post-commit phase currently
	// returned through import apply; every other value stays a bounded unknown.
	if value == "workspace_activation" {
		return value
	}
	return "unknown"
}

// newImportApplyOutcomeUnknownError records one bounded unknown outcome and
// preserves timeout tuning only when the underlying transport hit its deadline.
func newImportApplyOutcomeUnknownError(cmd *cobra.Command, cause error, timeout time.Duration, operationID string) error {
	timedOut := isRequestTimeout(cause)
	attributes := []attribute.KeyValue{attribute.String("outcome", "unknown")}
	// Deadline duration is useful only for actual timeout recovery, not resets or malformed bodies.
	if timedOut {
		attributes = append(attributes, attribute.Int64("timeout_ms", timeout.Milliseconds()))
	}
	trace.SpanFromContext(cmd.Context()).SetAttributes(attributes...)
	return &importApplyOutcomeUnknownError{cause: cause, timeout: timeout, operationID: operationID, timedOut: timedOut}
}

// runImportStatus reads one durable operation and renders either stable JSON
// or a compact human recovery summary.
func runImportStatus(cmd *cobra.Command, operationID string) error {
	return runImportStatusWithOptions(cmd, operationID, false)
}

// runImportStatusWithOptions reads one durable operation, honoring --cloud or a matching local receipt target.
func runImportStatusWithOptions(cmd *cobra.Command, operationID string, cloud bool) error {
	canonicalOperationID := strings.TrimSpace(operationID)
	parsedOperationID, err := uuid.Parse(canonicalOperationID)
	// Local UUID validation keeps invalid path text away from the HTTP client.
	if err != nil {
		return errors.New("operation ID must be a UUID")
	}
	canonicalOperationID = parsedOperationID.String()
	client, err := getAPIClient()
	// Context/auth configuration must succeed before the read-only request.
	if err != nil {
		return err
	}
	// Route status checks to Fused Cloud Registry when --cloud is passed or the active receipt matches this operation.
	client.RegistryTarget = resolveStatusRegistryTarget(canonicalOperationID, cloud)
	status, err := client.GetSpecImportStatus(canonicalOperationID)
	// Shared API errors preserve stable recovery fields for automation.
	if err != nil {
		return err
	}
	// JSON mode is a direct stable projection for scripts and agents.
	if wantsJSON(cmd) {
		return writeJSON(cmd, status)
	}
	printImportStatus(cmd.OutOrStdout(), status)
	return nil
}

// resolveStatusRegistryTarget determines which Registry owns an operation status lookup.
func resolveStatusRegistryTarget(canonicalOperationID string, cloud bool) string {
	// An explicit --cloud flag overrides local receipt state.
	if cloud {
		return "cloud"
	}
	receipt, err := readImportPlanReceiptFile(defaultImportReceiptPath)
	// Ignore missing or unrelated receipts so arbitrary operation IDs use the default Registry.
	if err != nil || receipt.PlanID != canonicalOperationID {
		return ""
	}
	return selectImportRegistryTarget(false, receipt.RegistryTarget)
}

// printImportStatus renders the compact human recovery view separately from
// request validation so neither concern accumulates command complexity.
func printImportStatus(out io.Writer, status *api.SpecImportStatusResponse) {
	fmt.Fprintf(out, "Import %s: %s (%s, %s)\n", status.OperationID, status.Status, status.Phase, status.CommitState)
	// A complete committed operation carries the exact durable mutation result.
	if status.CommitState == "committed" && status.ServiceID != "" && status.Version != "" && status.Revision > 0 {
		fmt.Fprintf(out, "Service %s · version %s · revision %d\n", status.ServiceID, status.Version, status.Revision)
	}
	// Terminal failures include one stable selector for scripts and operators.
	if status.Code != "" {
		fmt.Fprintf(out, "Code: %s\n", status.Code)
	}
	// In-progress guidance is informational and deliberately carries no shell recovery command.
	if status.Guidance != "" {
		fmt.Fprintf(out, "Guidance: %s\n", status.Guidance)
	}
	// Recovery is printed only when the server has a non-looping next command.
	if status.Recovery != "" {
		fmt.Fprintf(out, "Recovery: `%s`\n", status.Recovery)
	}
}

// specImportTimeout honors an explicit global flag while giving import apply
// and spec-backed service planning a larger default than short control-plane requests.
func specImportTimeout(cmd *cobra.Command) time.Duration {
	// Respect caller-provided --timeout overrides before applying the 20m import default.
	if timeoutFlagChanged(cmd) {
		return RequestTimeout
	}
	return defaultSpecImportTimeout
}

// timeoutFlagChanged checks both local and inherited flag sets because Cobra
// permits a persistent flag before or after the import subcommands.
func timeoutFlagChanged(cmd *cobra.Command) bool {
	// Nil commands arise in direct helper tests and use the default import budget.
	if cmd == nil {
		return false
	}
	flag := cmd.Flag("timeout")
	return flag != nil && flag.Changed
}

// isRequestTimeout recognizes both context deadlines and transport timeout
// implementations without misclassifying an operator cancellation as unknown.
func isRequestTimeout(err error) bool {
	// Context deadlines directly prove an elapsed timeout budget.
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var timeoutError net.Error
	return errors.As(err, &timeoutError) && timeoutError.Timeout()
}

// resolveImportApplyReceipt mirrors receiptForApply's --plan-id/receipt-file
// split, but direct flags carry the Registry's opaque combined review hash.
// Why: apply must authorize the source and overlay reviewed by Registry; the
// CLI cannot safely reconstruct that identity from either local file.
func resolveImportApplyReceipt(opts importSpecApplyOptions) (importPlanReceipt, error) {
	planID := strings.TrimSpace(opts.planID)
	reviewHash := strings.TrimSpace(opts.reviewHash)
	receiptPath := strings.TrimSpace(opts.receiptPath)
	// Reject conflicting or partial direct-apply flag combinations before reading disk.
	if err := validateImportApplyOptions(planID, reviewHash, receiptPath); err != nil {
		return importPlanReceipt{}, err
	}
	// Explicit --plan-id and --review-hash bypass local receipt files.
	if planID != "" {
		return importPlanReceipt{PlanID: planID, ReviewHash: reviewHash}, nil
	}
	path := receiptPath
	// Omitted --receipt reads the latest local discovery receipt path.
	if path == "" {
		path = defaultImportReceiptPath
	}
	return readValidImportPlanReceipt(path)
}

// validateImportApplyOptions enforces mutually exclusive receipt vs direct plan-id/review-hash inputs.
func validateImportApplyOptions(planID, reviewHash, receiptPath string) error {
	// Combining --receipt with raw plan flags leaves the authorized review identity ambiguous.
	if receiptPath != "" {
		if planID != "" || reviewHash != "" {
			return errors.New("--receipt cannot be combined with --plan-id or --review-hash")
		}
	}
	// A review hash alone cannot identify which remote plan to commit.
	if planID == "" && reviewHash != "" {
		return errors.New("--plan-id is required when using --review-hash")
	}
	// A plan ID alone cannot prove the caller reviewed Registry's combined source + overlay hash.
	if planID != "" && reviewHash == "" {
		return errors.New("--review-hash is required when using --plan-id")
	}
	return nil
}

// readValidImportPlanReceipt loads a discovery plan receipt and requires both plan_id and review_hash.
func readValidImportPlanReceipt(path string) (importPlanReceipt, error) {
	receipt, err := readImportPlanReceiptFile(path)
	// Propagate file or JSON parse errors verbatim.
	if err != nil {
		return receipt, err
	}
	// Reject incomplete receipts lacking the remote plan identity.
	if strings.TrimSpace(receipt.PlanID) == "" {
		return receipt, errors.New("plan receipt has no plan_id; run service import discover again")
	}
	// Reject incomplete receipts lacking Registry's combined review hash.
	if strings.TrimSpace(receipt.ReviewHash) == "" {
		return receipt, errors.New("plan receipt has no review_hash; run service import discover again")
	}
	return receipt, nil
}

// printImportApplyResult prints a concise summary of the committed service, version, and internal revision.
func printImportApplyResult(out io.Writer, resp *api.SpecImportApplyResponse) {
	// Highlight slug when a brand-new Registry service was created.
	if resp.IsNewService {
		fmt.Fprintf(out, "Created service %s (version %s, revision %d)\n", resp.ServiceID, resp.Version, resp.Revision)
		fmt.Fprintf(out, "Slug: %s\n", resp.Slug)
		return
	}
	fmt.Fprintf(out, "Applied %s to service %s (version %s, revision %d)\n", resp.Action, resp.ServiceID, resp.Version, resp.Revision)
}

// writeImportPlanReceiptFile atomically persists a validated JSON import receipt.
func writeImportPlanReceiptFile(path string, receipt importPlanReceipt) error {
	data, err := json.MarshalIndent(receipt, "", "  ")
	// Serialization errors stop before touching disk.
	if err != nil {
		return err
	}
	return atomicWriteFile(path, append(data, '\n'), 0644, validateJSONContent)
}

// validateJSONContent verifies atomicWriteFile payloads are syntactically valid JSON before swapping.
func validateJSONContent(data []byte) error {
	// Refuse persisting truncated or malformed JSON bytes over an existing receipt.
	if !json.Valid(data) {
		return errors.New("invalid JSON")
	}
	return nil
}

// readImportPlanReceiptFile reads and unmarshals an import plan receipt from disk.
func readImportPlanReceiptFile(path string) (importPlanReceipt, error) {
	var receipt importPlanReceipt
	data, err := os.ReadFile(path)
	// Surface missing or unreadable receipt files with their exact path.
	if err != nil {
		return receipt, fmt.Errorf("failed to read plan receipt %s: %w", path, err)
	}
	// Reject corrupted JSON receipts fail-closed.
	if err := json.Unmarshal(data, &receipt); err != nil {
		return receipt, fmt.Errorf("failed to parse plan receipt %s: %w", path, err)
	}
	return receipt, nil
}
