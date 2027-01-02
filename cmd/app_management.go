package cmd

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var appCmd = commandGroup("app", "Manage Fused Apps and local runtime clients")
var appListFlags, appVersionFlags listFlags

var (
	appPlanJSON       bool
	appPlanReceiptOut string
	appApplyJSON      bool
	appApplyPlanID    string
	appApplyReceipt   string
)

// validateExactAppReference requires an explicit name@version selector or exact app version UUID.
func validateExactAppReference(raw, action string) error {
	name, version := parseAppVersionRef(raw)
	// Reject empty names and trailing '@' separators before contacting Engine.
	if name == "" || (strings.Contains(raw, "@") && version == "") {
		return fmt.Errorf("%s requires name@version or an app UUID", action)
	}
	// An explicit version suffix identifies one immutable release.
	if version != "" {
		return nil
	}
	// A bare identifier is valid only when it is an exact version UUID.
	if _, err := uuid.Parse(name); err != nil {
		return fmt.Errorf("%s requires name@version or an app UUID", action)
	}
	return nil
}

// parseAppVersionRef splits an optional @version suffix from a Fused App reference.
func parseAppVersionRef(raw string) (string, string) {
	name, version, found := strings.Cut(raw, "@")
	// Preserve bare UUIDs or family names without synthesizing a version.
	if !found {
		return strings.TrimSpace(raw), ""
	}
	return strings.TrimSpace(name), strings.TrimSpace(version)
}

// appClientAndVersion resolves one immutable Fused App target; ambiguous names are rejected by Engine.
func appClientAndVersion(target string) (*api.Client, string, error) {
	// Never resolve an unversioned name to an implicit latest version for inspection or mutations.
	if err := validateExactAppReference(target, "app"); err != nil {
		return nil, "", err
	}
	client, err := getAPIClient()
	// Authentication failures cannot trigger another identity strategy.
	if err != nil {
		return nil, "", err
	}
	name, version := parseAppVersionRef(strings.TrimSpace(target))
	id, err := client.ResolveAppReference(name, version)
	return client, id, err
}

// appReadCommand provides an exact-version boundary shared by app inspection and deactivation actions.
func appReadCommand(use, short string, run func(*cobra.Command, *api.Client, string) error) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(1)}
	c.RunE = func(cmd *cobra.Command, args []string) error {
		client, id, err := appClientAndVersion(args[0])
		// Exact resolution must succeed before reading or mutating app state.
		if err != nil {
			return err
		}
		return run(cmd, client, id)
	}
	addJSONOutputFlag(c)
	return c
}

// appListCommand lists Fused App families through Engine's server-paginated query.
func appListCommand() *cobra.Command {
	c := &cobra.Command{Use: "list", Short: "List Fused Apps", Args: cobra.NoArgs}
	c.RunE = func(cmd *cobra.Command, _ []string) error {
		client, err := getAPIClient()
		// No Engine lookup may run with invalid configuration.
		if err != nil {
			return err
		}
		page, err := client.ListApplications(string(configfile.KindUnifiedApp), appListFlags.pageOptions())
		// Failed pages must not appear empty.
		if err != nil {
			return err
		}
		// Preserve structured pagination envelopes for agents.
		if wantsJSON(cmd) {
			return writeJSONPage(cmd, page.Items, page.Total, appListFlags)
		}
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tAPP_ID\tVERSIONS\tLATEST\tSTATUS")
		for _, a := range page.Items {
			fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", a.Name, a.AppFamilyID, a.VersionCount, a.LatestVersion, a.LatestStatus)
		}
		// Output failures cannot report a successful page.
		if err := w.Flush(); err != nil {
			return err
		}
		printPageSummary(cmd.OutOrStdout(), page.Total, appListFlags)
		return nil
	}
	addListFlags(c, &appListFlags)
	addJSONOutputFlag(c)
	return c
}

// appVersionListCommand keeps exact version discovery separate from family listing.
func appVersionListCommand() *cobra.Command {
	c := &cobra.Command{Use: "list [app-name-or-id]", Short: "List Fused App versions", Args: cobra.MaximumNArgs(1)}
	c.RunE = func(cmd *cobra.Command, args []string) error {
		client, err := getAPIClient()
		// Local configuration is required for a scoped read.
		if err != nil {
			return err
		}
		target := ""
		// An omitted family intentionally lists all visible versions.
		if len(args) > 0 {
			target = args[0]
		}
		page, err := client.ListAppVersions(string(configfile.KindUnifiedApp), target, appVersionFlags.pageOptions())
		// Resolution errors must not broaden the collection.
		if err != nil {
			return err
		}
		// Keep the complete immutable identities for machine consumers.
		if wantsJSON(cmd) {
			return writeJSONPage(cmd, page.Items, page.Total, appVersionFlags)
		}
		writer := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
		fmt.Fprintln(writer, "NAME\tVERSION\tAPP_ID\tVERSION_ID\tSTATUS\tCREATED")
		for _, app := range page.Items {
			fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\n",
				app.Name, app.Version, app.AppFamilyID, app.AppID, app.Status, app.CreatedAt)
		}
		// Report incomplete table writes as errors.
		if err := writer.Flush(); err != nil {
			return err
		}
		printPageSummary(cmd.OutOrStdout(), page.Total, appVersionFlags)
		return nil
	}
	addListFlags(c, &appVersionFlags)
	addJSONOutputFlag(c)
	return c
}

// runAppShow prints confirmed Engine-owned metadata and public `<app>:<function>` entries for one exact Fused App version.
func runAppShow(cmd *cobra.Command, client *api.Client, id string) error {
	result, err := client.GetApp(id)
	// No synthetic metadata replaces a failed read.
	if err != nil {
		return err
	}
	// Machine output retains all Engine metadata and structured function schemas verbatim.
	if wantsJSON(cmd) {
		return writeJSON(cmd, result)
	}
	out := cmd.OutOrStdout()
	// Emit core version identity header lines first.
	if _, err := fmt.Fprintf(out, "name:\t%s\nkind:\t%s\nversion:\t%s\nstatus:\t%s\napp_id:\t%s\nversion_id:\t%s\n",
		result.Name, result.Kind, result.Version, result.Status, result.AppFamilyID, result.AppID); err != nil {
		return err
	}
	// Render exported public functions as `<app>:<function>` call IDs so operators can copy them into Grants or fused.call(...).
	if len(result.Entries) > 0 {
		if _, err := fmt.Fprintln(out, "functions:"); err != nil {
			return err
		}
		for _, entry := range result.Entries {
			callID := result.Name + ":" + entry.Name
			meta := ""
			// Include idempotency mode when configured above "off" so callers see Idempotency-Key requirements immediately.
			if mode := strings.TrimSpace(entry.Idempotency); mode != "" && mode != "off" {
				meta = fmt.Sprintf("  (idempotency: %s)", mode)
			}
			desc := ""
			// Append concise description when authored on useFunction.
			if trimmedDesc := strings.TrimSpace(entry.Description); trimmedDesc != "" {
				desc = "  " + trimmedDesc
			}
			if _, err := fmt.Fprintf(out, "  %s%s%s\n", callID, meta, desc); err != nil {
				return err
			}
		}
	}
	return nil
}

// runAppDeactivate disables one exact Fused App version and never retries the mutation.
func runAppDeactivate(cmd *cobra.Command, client *api.Client, id string) error {
	// Unknown outcomes must remain errors.
	if err := client.DeactivateApp(id); err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "app")
	// Automation receives only confirmed metadata.
	if wantsJSON(cmd) {
		return writeJSON(cmd, map[string]string{"version_id": id, "status": "deactivated"})
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "Deactivated app version %s.\n", id)
	return err
}

// appPlanCommand builds the Fused App plan command scoped strictly to kind: unified_app.
func appPlanCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "plan [app-name-or-path]",
		Short: "Plan a Fused App configuration",
		Args:  cobra.MaximumNArgs(1),
		RunE: WithTelemetry("cli.app.plan", func(cmd *cobra.Command, args []string) error {
			defer resetLocalCommandFlags(cmd)
			target, err := resolveScopedConfigTarget(configScopeApp, args, ConfigFile)
			// Reject conflicting or missing targets before contacting Engine.
			if err != nil {
				return err
			}
			return runConfigPlan(planOptions{
				scope:       configScopeApp,
				targetFile:  target,
				filter:      filterUnified,
				jsonOut:     appPlanJSON,
				receiptOut:  appPlanReceiptOut,
				output:      cmd.OutOrStdout(),
				auditCtx:    cmd.Context(),
				auditAction: cmd.CommandPath(),
			})
		}),
	}
	c.Flags().BoolVar(&appPlanJSON, "json", false, "Print plan result JSON, including summary and notifications")
	c.Flags().StringVar(&appPlanReceiptOut, "receipt-out", "", "Write the plan receipt to a specific path")
	return c
}

// appApplyCommand builds the Fused App apply command scoped strictly to kind: unified_app.
func appApplyCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "apply [app-name-or-path]",
		Short: "Apply a planned Fused App configuration",
		Args:  cobra.MaximumNArgs(1),
		RunE: WithTelemetry("cli.app.apply", func(cmd *cobra.Command, args []string) error {
			defer resetLocalCommandFlags(cmd)
			target, err := resolveScopedConfigTarget(configScopeApp, args, ConfigFile)
			// Reject conflicting or missing targets before reading receipts or contacting Engine.
			if err != nil {
				return err
			}
			return runConfigApply(withApplyAudit(cmd, applyOptions{
				scope:       configScopeApp,
				targetFile:  target,
				filter:      filterUnified,
				jsonOut:     appApplyJSON,
				planID:      appApplyPlanID,
				receiptPath: appApplyReceipt,
				output:      cmd.OutOrStdout(),
			}))
		}),
	}
	c.Flags().BoolVar(&appApplyJSON, "json", false, "Print apply result as JSON")
	c.Flags().StringVar(&appApplyPlanID, "plan-id", "", "Apply a specific remote plan ID for a single config")
	c.Flags().StringVar(&appApplyReceipt, "receipt", "", "Read a specific plan receipt for a single config")
	return c
}

// appValidateCommand validates local Fused App configs without contacting Engine.
func appValidateCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "validate [app-name-or-path]",
		Short: "Validate Fused App configuration files",
		Args:  cobra.MaximumNArgs(1),
		RunE: WithTelemetry("cli.app.validate", func(cmd *cobra.Command, args []string) error {
			defer resetLocalCommandFlags(cmd)
			target, err := resolveScopedConfigTarget(configScopeApp, args, ConfigFile)
			// Reject conflicting or missing targets before loading files.
			if err != nil {
				return err
			}
			run, err := configfile.LoadAppRun(target)
			// Invalid config syntax, wrong kinds, or retired fields fail before counting.
			if err != nil {
				return err
			}
			configs := filteredConfigs(run.Configs, filterUnified)
			// Require at least one Fused App config so workspace-only directories do not falsely pass.
			if len(configs) == 0 {
				return fmt.Errorf("no unified_app configs found; add a Fused App under fused/apps/ or pass an app name or path")
			}
			// Emit structured validation summary for automation callers.
			if wantsJSON(cmd) {
				return writeJSON(cmd, validationResult(string(configfile.KindUnifiedApp), len(configs)))
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "validated %d unified_app config(s)\n", len(configs))
			return err
		}),
	}
	addJSONOutputFlag(c)
	return c
}

// configureAppSurface attaches the clean v1 Fused App lifecycle directly under RootCmd.
func configureAppSurface() {
	RootCmd.AddCommand(appCmd)
	version := commandGroup("versions", "Inspect Fused App versions")
	version.AddCommand(appVersionListCommand())
	appCmd.AddCommand(
		appInitCmd,
		appListCommand(),
		version,
		appReadCommand("show <app-name@version-or-version-id>", "Show one exact Fused App version", runAppShow),
		appReadCommand("deactivate <app-name@version-or-version-id>", "Permanently deactivate one exact Fused App version", runAppDeactivate),
		appPlanCommand(),
		appApplyCommand(),
		appValidateCommand(),
		appSyncCmd,
	)
}
