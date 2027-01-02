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
	addServiceDiscoveryFlags(servicePlanCmd)
	serviceApplyCmd.Flags().String("plan-id", "", "Apply a specific remote plan ID for a single service config")
	serviceApplyCmd.Flags().String("receipt", "", "Read a specific plan receipt for a single service config")
	addServiceDiscoveryFlags(serviceApplyCmd)
}

// addServiceDiscoveryFlags registers optional authenticated remote URL discovery flags onto a service lifecycle command.
func addServiceDiscoveryFlags(cmd *cobra.Command) {
	cmd.Flags().String("discovery-secret", "", "Bucket secret name used for authenticated spec, MCP, or GraphQL URL discovery")
	cmd.Flags().String("discovery-bucket", "default", "Bucket name or UUID for --discovery-secret")
	cmd.Flags().String("discovery-header", "", "Optional HTTP header name for --discovery-secret (for example Authorization or X-API-Key)")
}

// parseServiceDiscoveryFlags reads and validates optional --discovery-* flag overrides from cmd fail-closed.
func parseServiceDiscoveryFlags(cmd *cobra.Command) (discoveryCLIOptions, error) {
	var opts discoveryCLIOptions
	// Return zero overrides when invoked from synthetic tests without a Cobra command.
	if cmd == nil {
		return opts, nil
	}
	flags := cmd.Flags()
	// Validate --discovery-secret only when explicitly supplied on the command line.
	if flags.Lookup("discovery-secret") != nil && flags.Changed("discovery-secret") {
		secret, err := flags.GetString("discovery-secret")
		// Propagate pflag read failures fail-closed.
		if err != nil {
			return discoveryCLIOptions{}, err
		}
		// Reject blank, whitespace-containing, or inline-credential --discovery-secret values without echoing raw secrets.
		if err := configfile.ValidateDiscoverySecretName(secret); err != nil {
			return discoveryCLIOptions{}, fmt.Errorf("--discovery-secret: %w", err)
		}
		opts.secret = secret
		opts.secretChanged = true
	}
	// Read default or explicit --discovery-bucket value while tracking whether the caller explicitly passed it.
	if flags.Lookup("discovery-bucket") != nil {
		bucket, err := flags.GetString("discovery-bucket")
		// Propagate pflag read failures fail-closed.
		if err != nil {
			return discoveryCLIOptions{}, err
		}
		opts.bucket = bucket
		// Validate explicit --discovery-bucket overrides fail-closed so blank values never fall through silently.
		if flags.Changed("discovery-bucket") {
			if err := configfile.ValidateDiscoveryBucketRef(bucket); err != nil {
				return discoveryCLIOptions{}, fmt.Errorf("--discovery-bucket: %w", err)
			}
			opts.bucketChanged = true
		}
	}
	// Validate --discovery-header only when explicitly supplied on the command line.
	if flags.Lookup("discovery-header") != nil && flags.Changed("discovery-header") {
		header, err := flags.GetString("discovery-header")
		// Propagate pflag read failures fail-closed.
		if err != nil {
			return discoveryCLIOptions{}, err
		}
		// Require a valid RFC 9110 HTTP header token when --discovery-header is specified.
		if err := configfile.ValidateDiscoveryHeaderName(header); err != nil {
			return discoveryCLIOptions{}, fmt.Errorf("--discovery-header: %w", err)
		}
		opts.header = header
		opts.headerChanged = true
	}
	return opts, nil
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
	discoveryOpts, err := parseServiceDiscoveryFlags(cmd)
	// Reject invalid --discovery-* flag values locally before contacting Engine.
	if err != nil {
		return err
	}
	return runConfigPlan(planOptions{
		scope:       configScopeService,
		targetFile:  target,
		filter:      filterWorkspace,
		jsonOut:     wantsJSON(cmd),
		receiptOut:  receiptOut,
		discovery:   discoveryOpts,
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
	discoveryOpts, err := parseServiceDiscoveryFlags(cmd)
	// Reject invalid --discovery-* flag values locally before reading receipts or contacting Engine.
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
		discovery:   discoveryOpts,
		output:      cmd.OutOrStdout(),
	}))
}
