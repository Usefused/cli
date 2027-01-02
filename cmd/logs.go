package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Usefused/cli/internal/api"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var (
	logsShowFull bool
	logsJSONOut  bool
)

// logsCmd inspects one runtime or MCP execution record by execution_id, optionally revealing full payloads
// when the caller holds the explicit execution.payload.read permission.
var logsCmd = &cobra.Command{
	Use:   "logs <execution-id>",
	Short: "Inspect an execution record by execution ID",
	Long: `Inspect metadata and control-plane attribution (grant, bucket, token, connection, status, latency)
for a single runtime (/v1/execute) or MCP (/mcp) execution by execution_id.

By default, raw request inputs and response outputs are omitted. Pass --full to reveal the
captured request/response payloads (requires the execution.payload.read permission).`,
	Args: cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.logs.show", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runLogsShow(cmd, args[0])
	}),
}

// init registers the `logs` command and its flags on the root Fused CLI command.
func init() {
	logsCmd.Flags().BoolVar(&logsShowFull, "full", false, "Include raw request input and response output payloads (requires execution.payload.read)")
	logsCmd.Flags().BoolVar(&logsJSONOut, "json", false, "Output raw JSON")
	RootCmd.AddCommand(logsCmd)
}

// logsJSONEnvelope shapes structured JSON output for `fused-cli logs <execution-id> --json`.
type logsJSONEnvelope struct {
	Record  *api.ExecutionLog        `json:"record"`
	Payload *api.ExecutionLogPayload `json:"payload,omitempty"`
}

// runLogsShow fetches execution metadata and, when --full is requested, permission-gated payloads from Engine GraphQL.
func runLogsShow(cmd *cobra.Command, rawExecutionID string) error {
	trimmed := strings.TrimSpace(rawExecutionID)
	parsedID, parseErr := uuid.Parse(trimmed)
	// Reject malformed execution IDs locally before contacting Engine.
	if parseErr != nil || parsedID == uuid.Nil {
		return fmt.Errorf("invalid execution ID %q: must be a valid UUID", rawExecutionID)
	}

	client, err := getAPIClient()
	// Surface login/configuration errors cleanly.
	if err != nil {
		return err
	}

	record, err := client.GetExecutionLog(parsedID.String())
	// Propagate GraphQL auth/transport failures directly.
	if err != nil {
		return fmt.Errorf("failed to fetch execution log %s: %w", parsedID, err)
	}
	// Distinguish missing or expired execution IDs from empty responses cleanly.
	if record == nil {
		return fmt.Errorf("execution %s was not found (it may have expired or never existed)", parsedID)
	}

	var payload *api.ExecutionLogPayload
	// Query raw request/response payloads only when the operator explicitly requested --full.
	if logsShowFull {
		payload, err = client.GetExecutionLogPayload(parsedID.String())
		// Provide an actionable hint when the caller lacks the elevated execution.payload.read permission.
		if err != nil {
			if isLogsPermissionDenied(err) {
				return fmt.Errorf("permission denied revealing full execution data for %s (requires execution.payload.read); re-run without --full to view metadata only: %w", parsedID, err)
			}
			return fmt.Errorf("failed to fetch full execution data for %s: %w", parsedID, err)
		}
	}

	// Emit structured JSON when --json is set for automation and piping.
	if logsJSONOut {
		return writeJSON(cmd, logsJSONEnvelope{
			Record:  record,
			Payload: payload,
		})
	}
	return writeExecutionLogHuman(cmd.OutOrStdout(), record, payload, logsShowFull)
}

// isLogsPermissionDenied checks whether an Engine API error represents an authorization denial.
func isLogsPermissionDenied(err error) bool {
	var apiErr *api.APIError
	// Match structured Engine permission denials cleanly before falling back to string inspection.
	if errors.As(err, &apiErr) && (apiErr.Code == "permission_denied" || apiErr.Code == "forbidden") {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "execution.payload.read") || strings.Contains(lower, "permission denied") || strings.Contains(lower, "forbidden") || strings.Contains(lower, "http 403")
}

// writeExecutionLogHuman formats one execution log record (and optional full payload) for terminal reading.
func writeExecutionLogHuman(w io.Writer, rec *api.ExecutionLog, payload *api.ExecutionLogPayload, fullRequested bool) error {
	var b strings.Builder

	fmt.Fprintf(&b, "Execution:   %s\n", rec.ExecutionID)
	fmt.Fprintf(&b, "Operation:   %s (%s", rec.Operation, rec.Kind)
	// Append resolved version when present.
	if rec.Version != "" {
		fmt.Fprintf(&b, ", version %s", rec.Version)
	}
	b.WriteString(")\n")
	fmt.Fprintf(&b, "Status:      %s (HTTP %d, attempt %d)\n", rec.Status, rec.StatusCode, rec.Attempt)
	fmt.Fprintf(&b, "Transport:   %s\n", rec.Transport)
	// Display service slug when the execution targeted a native service operation.
	if rec.ServiceSlug != "" {
		fmt.Fprintf(&b, "Service:     %s\n", rec.ServiceSlug)
	}
	fmt.Fprintf(&b, "Created:     %s\n", rec.CreatedAt)
	// Display completion time and wall-clock latency once settled.
	if rec.CompletedAt != nil && *rec.CompletedAt != "" {
		fmt.Fprintf(&b, "Completed:   %s", *rec.CompletedAt)
		if rec.LatencyMS != nil {
			fmt.Fprintf(&b, " (%dms)", *rec.LatencyMS)
		}
		b.WriteByte('\n')
	}

	b.WriteString("\nAttribution:\n")
	fmt.Fprintf(&b, "  Grant:      %s\n", formatNamedID(rec.GrantName, rec.GrantID))
	fmt.Fprintf(&b, "  Bucket:     %s\n", formatNamedID(rec.BucketName, rec.BucketID))
	fmt.Fprintf(&b, "  Token:      %s\n", rec.TokenID)
	// Display parent token lineage when this call used an attenuated substitute token.
	if rec.ParentTokenID != nil && *rec.ParentTokenID != "" {
		fmt.Fprintf(&b, "  Parent Tok: %s\n", *rec.ParentTokenID)
	}
	// Display connected OAuth connection ID when the call used a connected auth record.
	if rec.AuthConnectionID != nil && *rec.AuthConnectionID != "" {
		fmt.Fprintf(&b, "  Connection: %s\n", *rec.AuthConnectionID)
	}
	fmt.Fprintf(&b, "  Principal:  %s\n", rec.PrincipalID)

	// Display classified error details whenever the execution recorded a failure or required action.
	if (rec.ErrorCode != nil && *rec.ErrorCode != "") || (rec.ErrorMessage != nil && *rec.ErrorMessage != "") {
		b.WriteString("\nError:\n")
		if rec.ErrorCode != nil && *rec.ErrorCode != "" {
			fmt.Fprintf(&b, "  Code:       %s (retryable: %t)\n", *rec.ErrorCode, rec.ErrorRetryable)
		}
		if rec.ErrorMessage != nil && *rec.ErrorMessage != "" {
			fmt.Fprintf(&b, "  Message:    %s\n", *rec.ErrorMessage)
		}
	}
	// Display end-user action required summary when execution paused for OAuth connect/reconnect.
	if rec.ActionRequiredType != nil && *rec.ActionRequiredType != "" {
		b.WriteString("\nAction Required:\n")
		fmt.Fprintf(&b, "  Type:       %s\n", *rec.ActionRequiredType)
		if rec.ActionRequiredService != nil && *rec.ActionRequiredService != "" {
			fmt.Fprintf(&b, "  Service:    %s\n", *rec.ActionRequiredService)
		}
		if rec.ActionRequiredReason != nil && *rec.ActionRequiredReason != "" {
			fmt.Fprintf(&b, "  Reason:     %s\n", *rec.ActionRequiredReason)
		}
	}

	// Render full captured payloads when --full succeeded, or print availability summary + --full hint otherwise.
	if fullRequested && payload != nil {
		b.WriteString("\nInput:\n")
		b.WriteString(formatLogPayloadBlock(payload.InputJSON))
		b.WriteString("\nOutput:\n")
		b.WriteString(formatLogPayloadBlock(payload.OutputJSON))
		// Display optional selector metadata only when the request supplied one.
		if payload.SelectorJSON != nil && strings.TrimSpace(*payload.SelectorJSON) != "" {
			b.WriteString("\nSelector:\n")
			b.WriteString(formatLogPayloadBlock(payload.SelectorJSON))
		}
		// Display optional pagination controls only when the request supplied them.
		if payload.PaginationJSON != nil && strings.TrimSpace(*payload.PaginationJSON) != "" {
			b.WriteString("\nPagination:\n")
			b.WriteString(formatLogPayloadBlock(payload.PaginationJSON))
		}
	} else {
		b.WriteString("\nPayloads:\n")
		fmt.Fprintf(&b, "  Input:      %s\n", formatPresenceLabel(rec.HasInput))
		fmt.Fprintf(&b, "  Output:     %s\n", formatPresenceLabel(rec.HasOutput))
		b.WriteString("  Hint:       Re-run with --full to inspect raw input/output data (requires execution.payload.read).\n")
	}

	_, err := io.WriteString(w, b.String())
	return err
}

// formatNamedID formats an optional resource name and UUID as "<name> (<id>)", "<id>", or "none".
func formatNamedID(name, id *string) string {
	hasName := name != nil && strings.TrimSpace(*name) != ""
	hasID := id != nil && strings.TrimSpace(*id) != ""
	// Prefer "name (uuid)" when both are available so operators see human context and exact ID.
	if hasName && hasID {
		return fmt.Sprintf("%s (%s)", strings.TrimSpace(*name), strings.TrimSpace(*id))
	}
	if hasID {
		return strings.TrimSpace(*id)
	}
	if hasName {
		return strings.TrimSpace(*name)
	}
	return "none"
}

// formatPresenceLabel renders a concise captured/none indicator for omitted payload fields.
func formatPresenceLabel(present bool) string {
	// Indicate whether payload bytes are persisted and available under --full.
	if present {
		return "captured (hidden)"
	}
	return "none"
}

// formatLogPayloadBlock pretty-prints raw JSON payload bytes with 2-space indentation, or "(none)" when empty.
func formatLogPayloadBlock(raw *string) string {
	// Emit a clear placeholder when no payload was persisted for this field.
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return "  (none)\n"
	}
	var indented bytes.Buffer
	// Pretty-print valid JSON cleanly; fall back to raw text if bytes are non-JSON.
	if err := json.Indent(&indented, []byte(strings.TrimSpace(*raw)), "  ", "  "); err != nil {
		return "  " + strings.TrimSpace(*raw) + "\n"
	}
	return "  " + indented.String() + "\n"
}
