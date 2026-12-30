package cmd

import (
	"github.com/spf13/cobra"
)

// serviceImportCmd groups docs-based contract discovery and its explicit apply/status
// boundaries under `service`. Static spec files (OpenAPI, Swagger, Postman, GraphQL,
// AsyncAPI, A2A, MCP) belong to `service init` + `service plan` + `service apply`.
var serviceImportCmd = &cobra.Command{
	Use:   "import",
	Short: "Discover and import a Registry service contract from API documentation",
	Long: `Use "service import discover" to crawl API documentation pages, review
discovered operations and optional x-fused-* proposals, and write a reviewable
plan receipt. Only "service import apply" creates or updates the Registry
service. For static specification files (OpenAPI, Swagger, Postman, GraphQL,
AsyncAPI, A2A, or MCP), use "service init", "service plan", and "service apply".`,
	Args: cobra.NoArgs,
	RunE: requireSubcommand,
}

var (
	importApplyPlanID      string
	importApplyReviewHash  string
	importApplyReceiptPath string
	importApplyCloud       bool
	importStatusCloud      bool
)

// importApplyCmd commits one reviewed discovery plan receipt to the Registry.
var importApplyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Apply a reviewed plan from service import discover",
	Long: `Commits the plan produced by "service import discover": a new service is
created live immediately; an existing provider version is replaced by a new
internal revision, while a different provider version is created alongside it.
Defaults to the most recent local discovery receipt. Import apply requests
allow 20 minutes unless --timeout is explicitly set.`,
	Args: cobra.NoArgs,
	RunE: WithTelemetry("cli.service.import.apply", func(cmd *cobra.Command, args []string) error {
		return runImportApply(cmd, importSpecApplyOptions{
			planID:      importApplyPlanID,
			reviewHash:  importApplyReviewHash,
			receiptPath: importApplyReceiptPath,
			cloud:       importApplyCloud,
		})
	}),
}

// importStatusCmd reads the durable server-side outcome of an import apply without retrying.
var importStatusCmd = &cobra.Command{
	Use:   "status <operation-id>",
	Short: "Read a durable import apply outcome",
	Long: `Reads the operation recorded for an import plan. Use this after an
apply timeout or lost response; status never retries the import mutation.`,
	Args: cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.service.import.status", func(cmd *cobra.Command, args []string) error {
		return runImportStatusWithOptions(cmd, args[0], importStatusCloud)
	}),
}

// init mounts docs-only import commands under `service` with action-local flags.
func init() {
	serviceCmd.AddCommand(serviceImportCmd)

	serviceImportCmd.AddCommand(importApplyCmd)
	importApplyCmd.Flags().StringVar(&importApplyPlanID, "plan-id", "", "Apply a specific remote plan ID (requires --review-hash)")
	importApplyCmd.Flags().StringVar(&importApplyReviewHash, "review-hash", "", "Combined review hash to pair with --plan-id")
	importApplyCmd.Flags().StringVar(&importApplyReceiptPath, "receipt", "", "Read a specific discovery receipt (default: most recent local receipt)")
	importApplyCmd.Flags().BoolVar(&importApplyCloud, "cloud", false, "Target Fused Cloud Registry when applying with --plan-id without a local receipt")
	addJSONOutputFlag(importApplyCmd)

	serviceImportCmd.AddCommand(importStatusCmd)
	importStatusCmd.Flags().BoolVar(&importStatusCloud, "cloud", false, "Read operation status from Fused Cloud Registry")
	addJSONOutputFlag(importStatusCmd)
}
