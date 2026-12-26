package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var unifiedCmd = &cobra.Command{Use: "unified-app", Short: "Manage hosted Unified Apps", Args: cobra.NoArgs, RunE: requireSubcommand}

var unifiedPlanCmd = &cobra.Command{
	Use: "plan", Short: "Plan a Unified App", Args: cobra.NoArgs,
	RunE: WithTelemetry("cli.unified.plan", func(cmd *cobra.Command, _ []string) error {
		// Planning reads the single TypeScript declaration without rewriting local authoring files.
		jsonOut, _ := cmd.Flags().GetBool("json")
		receiptOut, _ := cmd.Flags().GetString("receipt-out")
		ownerTeam, _ := cmd.Flags().GetString("owner-team")
		return runConfigPlan(planOptions{filter: filterUnified, jsonOut: jsonOut, receiptOut: receiptOut, ownerTeamSlug: ownerTeam,
			output: cmd.OutOrStdout(), auditCtx: cmd.Context(), auditAction: cmd.CommandPath()})
	}),
}

var unifiedApplyCmd = &cobra.Command{
	Use: "apply", Short: "Apply a Unified App plan", Args: cobra.NoArgs,
	RunE: WithTelemetry("cli.unified.apply", func(cmd *cobra.Command, _ []string) error {
		jsonOut, _ := cmd.Flags().GetBool("json")
		planID, _ := cmd.Flags().GetString("plan-id")
		receiptPath, _ := cmd.Flags().GetString("receipt")
		return runConfigApply(withApplyAudit(cmd, applyOptions{filter: filterUnified, jsonOut: jsonOut,
			planID: planID, receiptPath: receiptPath, output: cmd.OutOrStdout()}))
	}),
}

// unifiedApplyOutput reports App identity and one-time token without SDK package terminology.
type unifiedApplyOutput struct {
	ConfigKey        string                `json:"config_key"`
	PlanID           string                `json:"plan_id"`
	Status           string                `json:"status"`
	AppFamilyID      string                `json:"app_family_id"`
	AppID            string                `json:"app_id"`
	ExecutionURL     string                `json:"execution_url"`
	ExecutionToken   string                `json:"execution_token,omitempty"`
	HostedMCP        bool                  `json:"hosted_mcp,omitempty"`
	MCPTransportURLs *api.MCPTransportURLs `json:"mcp_transport_urls,omitempty"`
	SDKArtifacts     []api.AppSDKArtifact  `json:"sdk_artifacts,omitempty"`
}

// applyExecutionVersion retains deployment UUIDs while advertising the named family execution URL.
func applyExecutionVersion(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt) (unifiedApplyOutput, error) {
	name, _ := unifiedAppIdentity(cfg)
	resp, err := client.ApplyUnifiedAppConfig(receipt.PlanID, receipt.SourceHash, receipt.NoToken)
	// An uncertain mutation cannot be reported as a safe retry.
	if err != nil {
		return unifiedApplyOutput{}, fmt.Errorf("failed to apply Unified App %s: %w", name, err)
	}
	result := unifiedApplyOutput{ConfigKey: cfg.ConfigKey, PlanID: resp.PlanID, Status: resp.Status,
		AppFamilyID: resp.AppFamilyID, AppID: resp.AppID, ExecutionURL: unifiedAppExecutionURL(client.BaseURL, resp.AppFamilyID, name), ExecutionToken: resp.ExecutionToken, HostedMCP: resp.HostedMCP, SDKArtifacts: resp.SDKArtifacts}
	// The optional transport shares this exact App version and family token.
	if resp.HostedMCP {
		result.MCPTransportURLs = &resp.MCPTransportURLs
	}
	return result, nil
}

// unifiedAppIdentity extracts display name and version from either a v2 project entry or a legacy struct config.
func unifiedAppIdentity(cfg *configfile.ParsedConfig) (name, version string) {
	// Prefer static metadata extracted from v2 TypeScript entries over legacy YAML fields.
	if cfg.ProjectMeta != nil {
		return cfg.ProjectMeta.Name, cfg.ProjectMeta.Version
	}
	// Fall back to inline struct identity for direct non-project callers.
	if cfg.UnifiedApp != nil {
		return cfg.UnifiedApp.Name, cfg.UnifiedApp.Version
	}
	return cfg.ConfigKey, ""
}

// unifiedAppExecutionURL prefers the authored name without changing Engine's precedence for UUID references.
func unifiedAppExecutionURL(engineURL, familyID, name string) string {
	name = strings.TrimSpace(name)
	_, idErr := uuid.Parse(name)
	// Empty or UUID-shaped names need the known family ID to remain executable.
	if name == "" || idErr == nil {
		name = familyID
	}
	return sdkInvokeEndpoint(engineURL, name)
}

// applyPreparedExecution advertises stable invocation identity separately from the deployed version label.
func applyPreparedExecution(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt) error {
	result, err := applyExecutionVersion(client, cfg, receipt)
	if err != nil {
		return err
	}
	printUnifiedApplyResult(os.Stdout, cfg, result)
	return nil
}

// printUnifiedApplyResult writes human-readable Unified App apply metadata including per-language SDK artifacts.
func printUnifiedApplyResult(out io.Writer, cfg *configfile.ParsedConfig, result unifiedApplyOutput) {
	name, version := unifiedAppIdentity(cfg)
	fmt.Fprintf(out, "Applied Unified App %s (version %s).\n", name, version)
	fmt.Fprintf(out, "  App ID: %s\n  Execution URL: %s\n", result.AppFamilyID, result.ExecutionURL)
	// Plaintext tokens cannot be recovered from Engine after this response.
	if result.ExecutionToken != "" {
		fmt.Fprintf(out, "  Execution token (shown once): %s\n", result.ExecutionToken)
	}
	// Surface per-language build statuses when Engine reports SDK artifacts during apply.
	if len(result.SDKArtifacts) > 0 {
		printAppSDKArtifacts(out, result.SDKArtifacts)
	}
}

// applyUnifiedAppConfigsJSON keeps structured deployment output independent of SDK package fields.
func applyUnifiedAppConfigsJSON(client *api.Client, prepared []preparedConfigApply, opts applyOptions) error {
	results := make([]unifiedApplyOutput, 0, len(prepared))
	for _, item := range prepared {
		// A mixed apply must not quietly produce one kind's JSON schema for another.
		if item.config.Kind != configfile.KindUnifiedApp {
			return fmt.Errorf("structured app apply requires only unified_app configs")
		}
		result, err := applyExecutionVersion(client, item.config, item.receipt)
		if err != nil {
			return err
		}
		results = append(results, result)
		recordAppliedChange(opts.auditCtx, opts.auditAction, string(item.config.Kind))
	}
	output := opts.output
	if output == nil {
		output = os.Stdout
	}
	return json.NewEncoder(output).Encode(results)
}

// init prepares hosted workflow handlers for app authoring without exposing a standalone Unified App command.
func init() {
	unifiedCmd.AddCommand(unifiedPlanCmd, unifiedApplyCmd)
	unifiedPlanCmd.Flags().Bool("json", false, "Print plan result JSON")
	unifiedPlanCmd.Flags().String("receipt-out", "", "Write the plan receipt to this path")
	unifiedPlanCmd.Flags().String("owner-team", "", "Optional owning team slug")
	unifiedApplyCmd.Flags().Bool("json", false, "Print apply receipt as JSON")
	unifiedApplyCmd.Flags().String("plan-id", "", "Apply a specific remote plan ID")
	unifiedApplyCmd.Flags().String("receipt", "", "Read a plan receipt from this path")
}
