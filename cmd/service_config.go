package cmd

import (
	"fmt"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/spf13/cobra"
)

var serviceValidateCmd = &cobra.Command{
	Use:   "validate [service-name-or-path]",
	Short: "Validate service configuration files",
	Long: `Validate declarative TypeScript service configurations under fused/services/*.ts
locally without contacting Engine.

Pass an optional service name (for example acme-billing) or file path to validate
a single service config, or omit the argument to validate all service configs.`,
	Args: cobra.MaximumNArgs(1),
	RunE: WithTelemetry("cli.service.validate", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runServiceValidate(cmd, args)
	}),
}

var servicePlanCmd = &cobra.Command{
	Use:   "plan [service-name-or-path]",
	Short: "Plan service configuration changes",
	Long: `Plan declarative TypeScript service configurations under fused/services/*.ts,
including spec-backed Registry contract imports and workspace service policy.

Pass an optional service name (for example acme-billing) or file path to plan
a single service config, or omit the argument to plan all service configs.`,
	Args: cobra.MaximumNArgs(1),
	RunE: WithTelemetry("cli.service.plan", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runServicePlan(cmd, args)
	}),
}

var serviceApplyCmd = &cobra.Command{
	Use:   "apply [service-name-or-path]",
	Short: "Apply planned service configuration changes",
	Long: `Apply reviewed plans for declarative TypeScript service configurations under
fused/services/*.ts, committing spec imports and workspace service policy.

Pass an optional service name (for example acme-billing) or file path to apply
a single service config, or omit the argument to apply all service configs.`,
	Args: cobra.MaximumNArgs(1),
	RunE: WithTelemetry("cli.service.apply", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runServiceApply(cmd, args)
	}),
}

// init mounts `service validate`, `service plan`, `service apply`, and `service sync` onto `serviceCmd` with action-local flags.
func init() {
	serviceCmd.AddCommand(serviceValidateCmd, servicePlanCmd, serviceApplyCmd, serviceSyncCmd)
	addJSONOutputFlag(serviceValidateCmd)
	servicePlanCmd.Flags().Bool(jsonOutputFlag, false, "Print plan result JSON, including summary and notifications")
	servicePlanCmd.Flags().String("receipt-out", "", "Write the plan receipt to a specific path")
	serviceApplyCmd.Flags().String("plan-id", "", "Apply a specific remote plan ID for a single service config")
	serviceApplyCmd.Flags().String("receipt", "", "Read a specific plan receipt for a single service config")
}

// runServiceValidate validates one targeted or all discovered service configs offline without contacting Engine.
func runServiceValidate(cmd *cobra.Command, args []string) error {
	target, err := resolveScopedConfigTarget(configScopeService, args, ConfigFile)
	// Reject conflicting or missing targets before loading any files.
	if err != nil {
		return err
	}
	run, err := configfile.LoadServiceRun(target)
	// Surface syntax, schema, or duplicate-ownership failures immediately.
	if err != nil {
		return err
	}
	// Require at least one service config so empty or workspace-only repos do not falsely pass.
	if len(run.Configs) == 0 {
		return fmt.Errorf("no service configs found; add a service under fused/services/ or pass a service name or path")
	}
	count := len(run.SourcePaths)
	// Fall back to config count if a synthetic run omitted SourcePaths.
	if count == 0 {
		count = len(run.Configs)
	}
	// Emit structured validation summary for automation callers.
	if wantsJSON(cmd) {
		return writeJSON(cmd, validationResult(string(configfile.KindServices), count))
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "validated %d service config(s)\n", count)
	return err
}

// runServicePlan plans one targeted or all discovered service configs against Registry and Engine.
func runServicePlan(cmd *cobra.Command, args []string) error {
	target, err := resolveScopedConfigTarget(configScopeService, args, ConfigFile)
	// Reject conflicting or missing targets before contacting Engine.
	if err != nil {
		return err
	}
	receiptOut, err := cmd.Flags().GetString("receipt-out")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return err
	}
	return runConfigPlan(planOptions{
		scope:       configScopeService,
		targetFile:  target,
		filter:      filterWorkspace,
		jsonOut:     wantsJSON(cmd),
		receiptOut:  receiptOut,
		output:      cmd.OutOrStdout(),
		auditCtx:    cmd.Context(),
		auditAction: cmd.CommandPath(),
	})
}

// runServiceApply commits reviewed plans for one targeted or all discovered service configs.
func runServiceApply(cmd *cobra.Command, args []string) error {
	target, err := resolveScopedConfigTarget(configScopeService, args, ConfigFile)
	// Reject conflicting or missing targets before reading receipts or contacting Engine.
	if err != nil {
		return err
	}
	planID, err := cmd.Flags().GetString("plan-id")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return err
	}
	receiptPath, err := cmd.Flags().GetString("receipt")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return err
	}
	// Warn operators on a best-effort basis before committing service changes to a production Engine.
	warnIfProductionEnvironment(cmd)
	return runConfigApply(withApplyAudit(cmd, applyOptions{
		scope:       configScopeService,
		targetFile:  target,
		filter:      filterWorkspace,
		planID:      planID,
		receiptPath: receiptPath,
		output:      cmd.OutOrStdout(),
	}))
}
