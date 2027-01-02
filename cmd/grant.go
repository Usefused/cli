package cmd

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/spf13/cobra"
)

var grantCmd = commandGroup("grant", "Manage execution grants, minted and static tokens, OIDC providers, and team approvals")

var grantValidateCmd = &cobra.Command{
	Use:   "validate [grant-name-or-path]",
	Short: "Validate Execution Grant configuration files",
	Args:  cobra.MaximumNArgs(1),
	RunE: WithTelemetry("cli.grant.validate", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantValidate(cmd, args)
	}),
}

var grantPlanCmd = &cobra.Command{
	Use:   "plan [grant-name-or-path]",
	Short: "Plan Execution Grant configuration changes",
	Args:  cobra.MaximumNArgs(1),
	RunE: WithTelemetry("cli.grant.plan", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantPlan(cmd, args)
	}),
}

var grantApplyCmd = &cobra.Command{
	Use:   "apply [grant-name-or-path]",
	Short: "Apply planned Execution Grant configuration changes",
	Args:  cobra.MaximumNArgs(1),
	RunE: WithTelemetry("cli.grant.apply", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantApply(cmd, args)
	}),
}

var grantListCmd = &cobra.Command{
	Use:   "list",
	Short: "List workspace execution grants",
	Args:  cobra.NoArgs,
	RunE: WithTelemetry("cli.grant.list", func(cmd *cobra.Command, _ []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantList(cmd)
	}),
}

var grantShowCmd = &cobra.Command{
	Use:   "show <grant-name-or-id>",
	Short: "Show an execution grant, or list its active tokens or approval gates",
	Long: `Show details and authorized scope for an execution grant, or pass one view flag:

  --tokens     List execution tokens (short-lived and long-lived) issued under the grant
  --approvals  Show per-service approval gates and pending change requests`,
	Args: cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.show", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantShow(cmd, args[0])
	}),
}

var grantDeleteCmd = &cobra.Command{
	Use:   "delete <grant-name-or-id>",
	Short: "Delete an execution grant",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.delete", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantDelete(cmd, args[0])
	}),
}

var grantRevokeCmd = &cobra.Command{
	Use:   "revoke [grant-name-or-id]",
	Short: "Revoke an execution grant, one token (--token), or team approval (--approval)",
	Long: `Revoke an execution grant and immediately kill all active tokens and live sessions,
or pass one target selector flag:

  --token <token-id>  Revoke one execution token (minted or static) and any derived substitute tokens
  --approval          Withdraw team approval for <grant-name-or-id> (--service, --app, --team, --reason)`,
	Args: cobra.MaximumNArgs(1),
	RunE: WithTelemetry("cli.grant.revoke", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantRevoke(cmd, args)
	}),
}

var grantMintCmd = &cobra.Command{
	Use:   "mint <grant-name-or-id>",
	Short: "Mint a revocable execution token from an execution grant",
	Long: `Mints a short-lived opaque execution token (fused-tok-...) via POST /v1/grants/{grant}/mint
and prints it to stdout without writing to disk (compatible with cliDevAuth() in --json mode).
Every minted token is tracked under 'grant show <grant> --tokens' and can be deactivated
individually with 'grant revoke --token <token-id>'.

Pass --static to issue a long-lived or non-expiring token via POST /v1/grants/{grant}/tokens
when the Grant explicitly enables allowStaticTokens.`,
	Args: cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.mint", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantMint(cmd, args[0])
	}),
}

var grantApproveCmd = &cobra.Command{
	Use:   "approve <grant-name-or-id>",
	Short: "Approve team-owned service or app gates for an execution grant or staged change request",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.approve", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantApprovalDecision(cmd, args[0], "approve")
	}),
}

var grantRejectCmd = &cobra.Command{
	Use:   "reject <grant-name-or-id>",
	Short: "Reject team-owned service or app gates for an execution grant or staged change request",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.reject", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantApprovalDecision(cmd, args[0], "reject")
	}),
}

// init registers the unified top-level `grant` command group, its provider subgroup, and all action-local flags.
func init() {
	RootCmd.AddCommand(grantCmd)
	grantCmd.AddCommand(
		grantInitCmd,
		grantValidateCmd,
		grantPlanCmd,
		grantApplyCmd,
		grantSyncCmd,
		grantListCmd,
		grantShowCmd,
		grantDeleteCmd,
		grantRevokeCmd,
		grantMintCmd,
		grantApproveCmd,
		grantRejectCmd,
	)
	registerGrantProviderCommands()

	addJSONOutputFlag(
		grantValidateCmd,
		grantPlanCmd,
		grantApplyCmd,
		grantListCmd,
		grantShowCmd,
		grantDeleteCmd,
		grantRevokeCmd,
		grantMintCmd,
		grantApproveCmd,
		grantRejectCmd,
	)

	// Declarative plan/apply flags mirror `app plan` and `app apply`.
	grantPlanCmd.Flags().String("receipt-out", "", "Write the plan receipt to a specific path")
	grantApplyCmd.Flags().String("plan-id", "", "Apply a specific remote plan ID for a single grant config")
	grantApplyCmd.Flags().String("receipt", "", "Read a specific plan receipt for a single grant config")

	// View flags stay owned exclusively by `grant show`.
	grantShowCmd.Flags().Bool("tokens", false, "List static execution tokens issued under the grant")
	grantShowCmd.Flags().Bool("approvals", false, "Show per-service approval gates and pending change requests for the grant")

	// Unified mint flags stay owned exclusively by `grant mint`.
	grantMintCmd.Flags().Bool("static", false, "Issue a break-glass static token bound to this grant instead of an ephemeral JWT")
	grantMintCmd.Flags().String("name", "", "Optional audit label for the minted or static token")
	grantMintCmd.Flags().StringSlice("allow", nil, "Optional narrowed subset of flat-catalog operations to allow")
	grantMintCmd.Flags().StringSlice("event", nil, "Optional narrowed subset of webhook events to allow")
	grantMintCmd.Flags().StringSlice("transport", nil, "Optional narrowed subset of runtime transports: runtime, mcp, webhooks")
	grantMintCmd.Flags().String("expires-in", "", "Optional narrowed token lifetime in seconds or duration (for example 300 or 5m)")
	grantMintCmd.Flags().Int("rate-limit-rpm", 0, "Optional narrowed per-minute execution rate ceiling")
	grantMintCmd.Flags().Int("concurrency-limit", 0, "Optional narrowed maximum concurrent executions ceiling")
	grantMintCmd.Flags().Bool("can-delegate", false, "Allow issued static token to derive depth-1 substitute tokens (valid only with --static)")

	// Approval decision flags stay owned exclusively by their respective decision subcommands.
	grantApproveCmd.Flags().String("service", "", "Optional locked service slug or UUID to approve")
	grantApproveCmd.Flags().String("app", "", "Optional Fused App slug or UUID whose owning team gates should be approved")
	grantApproveCmd.Flags().String("team", "", "Optional approving team slug or UUID")
	grantApproveCmd.Flags().String("change-request", "", "Optional staged widening change request UUID")
	grantApproveCmd.Flags().String("reason", "", "Optional reason explaining the approval decision")

	grantRejectCmd.Flags().String("service", "", "Optional locked service slug or UUID to reject")
	grantRejectCmd.Flags().String("app", "", "Optional Fused App slug or UUID whose owning team gates should be rejected")
	grantRejectCmd.Flags().String("team", "", "Optional approving team slug or UUID")
	grantRejectCmd.Flags().String("change-request", "", "Optional staged widening change request UUID")
	grantRejectCmd.Flags().String("reason", "", "Optional reason explaining the rejection decision")

	// Revoke target selector flags stay owned exclusively by `grant revoke`.
	grantRevokeCmd.Flags().String("token", "", "Revoke one static execution token UUID and any derived substitute tokens")
	grantRevokeCmd.Flags().Bool("approval", false, "Withdraw team approval and immediately kill live minted tokens and sessions")
	grantRevokeCmd.Flags().String("service", "", "Optional locked service slug or UUID whose approval should be withdrawn (requires --approval)")
	grantRevokeCmd.Flags().String("app", "", "Optional Fused App slug or UUID whose approval should be withdrawn (requires --approval)")
	grantRevokeCmd.Flags().String("team", "", "Optional approving team slug or UUID (requires --approval)")
	grantRevokeCmd.Flags().String("reason", "", "Optional reason explaining the approval withdrawal (requires --approval)")
}

// runGrantValidate validates local Execution Grant configs without contacting Engine.
func runGrantValidate(cmd *cobra.Command, args []string) error {
	target, err := resolveScopedConfigTarget(configScopeGrant, args, ConfigFile)
	// Reject conflicting or missing targets before loading any grant files.
	if err != nil {
		return err
	}
	run, err := configfile.LoadGrantRun(target)
	// Reject invalid syntax, wrong config kinds, or unsafe trust predicates before counting configs.
	if err != nil {
		return err
	}
	configs := filteredConfigs(run.Configs, filterGrant)
	// Require at least one Grant config so workspace-only directories do not falsely pass.
	if len(configs) == 0 {
		return fmt.Errorf("no grant configs found; add a Grant under fused/grants/ or pass a grant name or path")
	}
	// Emit structured validation summary for automation callers.
	if wantsJSON(cmd) {
		return writeJSON(cmd, validationResult(string(configfile.KindGrant), len(configs)))
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "validated %d grant config(s)\n", len(configs))
	return err
}

// runGrantPlan plans declarative Grant configs scoped strictly to kind: grant.
func runGrantPlan(cmd *cobra.Command, args []string) error {
	target, err := resolveScopedConfigTarget(configScopeGrant, args, ConfigFile)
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
		scope:       configScopeGrant,
		targetFile:  target,
		filter:      filterGrant,
		jsonOut:     wantsJSON(cmd),
		receiptOut:  receiptOut,
		output:      cmd.OutOrStdout(),
		auditCtx:    cmd.Context(),
		auditAction: cmd.CommandPath(),
	})
}

// runGrantApply applies reviewed Grant plans scoped strictly to kind: grant.
func runGrantApply(cmd *cobra.Command, args []string) error {
	target, err := resolveScopedConfigTarget(configScopeGrant, args, ConfigFile)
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
	return runConfigApply(withApplyAudit(cmd, applyOptions{
		scope:       configScopeGrant,
		targetFile:  target,
		filter:      filterGrant,
		jsonOut:     wantsJSON(cmd),
		planID:      planID,
		receiptPath: receiptPath,
		output:      cmd.OutOrStdout(),
	}))
}

// runGrantMint dispatches either ephemeral JWT minting (default) or break-glass static token issuance (--static).
func runGrantMint(cmd *cobra.Command, rawGrantRef string) error {
	grantRef, err := parseSafePathRefArg("grant-name-or-id", rawGrantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references before contacting Engine.
	if err != nil {
		return err
	}
	staticMode, err := cmd.Flags().GetBool("static")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return err
	}
	name, err := parseOptionalNonEmptyStringFlag(cmd, "name")
	// Reject explicit blank --name strings fail-closed.
	if err != nil {
		return err
	}
	allow, err := parseTrimmedStringSliceFlag(cmd, "allow")
	// Reject blank --allow entries locally.
	if err != nil {
		return err
	}
	events, err := parseTrimmedStringSliceFlag(cmd, "event")
	// Reject blank --event entries locally.
	if err != nil {
		return err
	}
	transports, err := parseTransportsFlag(cmd)
	// Restrict transports to {runtime, mcp, webhooks} locally.
	if err != nil {
		return err
	}
	expiresIn, err := parseOptionalSecondsOrDurationInt64Flag(cmd, "expires-in")
	// Reject zero, negative, fractional, or blank lifetimes locally.
	if err != nil {
		return err
	}
	rateLimitRPM, err := parseOptionalPositiveIntFlag(cmd, "rate-limit-rpm")
	// Reject zero or negative RPM ceilings locally.
	if err != nil {
		return err
	}
	concurrencyLimit, err := parseOptionalPositiveIntFlag(cmd, "concurrency-limit")
	// Reject zero or negative concurrency ceilings locally.
	if err != nil {
		return err
	}
	canDelegate, err := parseOptionalBoolFlag(cmd, "can-delegate")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return err
	}
	// Reject --can-delegate in short-lived mint mode because delegation is inherited strictly from the Grant.
	if !staticMode && canDelegate != nil {
		return errors.New("--can-delegate is only valid with --static; short-lived token delegation is controlled by the Grant")
	}
	// Break-glass static tokens require an explicit audit label matching Engine's POST /v1/grants/{grant}/tokens contract.
	if staticMode && name == "" {
		return errors.New("--name is required with --static to give the break-glass token an audit label")
	}

	client, err := getAPIClient()
	// Both short-lived minting and static token issuance authenticate via the active Fused login or API key.
	if err != nil {
		return err
	}

	// Static mode issues a long-lived fused-tok-... credential bound to the Grant via POST /v1/grants/{grant}/tokens.
	if staticMode {
		issued, issueErr := client.IssueGrantStaticToken(cmd.Context(), grantRef, api.GrantStaticTokenIssueRequest{
			Name:             name,
			Allow:            allow,
			Events:           events,
			Transports:       transports,
			ExpiresIn:        expiresIn,
			RateLimitRPM:     rateLimitRPM,
			ConcurrencyLimit: concurrencyLimit,
			CanDelegate:      canDelegate,
		})
		// Failed static token issuance must never emit an applied-change audit event.
		if issueErr != nil {
			return issueErr
		}
		recordAppliedChange(cmd.Context(), cmd.CommandPath(), "execution_token")
		// Structured output emits the full ExecutionTokenResponse for automation callers.
		if wantsJSON(cmd) {
			return writeJSON(cmd, issued)
		}
		return writeCreatedExecutionTokenHuman(cmd.OutOrStdout(), grantRef, issued)
	}

	// Default mode mints a short-lived opaque fused-tok-... credential via POST /v1/grants/{grant}/mint without writing to disk.
	minted, mintErr := client.MintGrantToken(cmd.Context(), grantRef, api.GrantMintRequest{
		Name:             name,
		Allow:            allow,
		Events:           events,
		Transports:       transports,
		ExpiresIn:        expiresIn,
		RateLimitRPM:     rateLimitRPM,
		ConcurrencyLimit: concurrencyLimit,
	})
	// Propagate developer-mint denials, unapproved grant rejections, and transport errors directly.
	if mintErr != nil {
		return mintErr
	}
	// Structured JSON mode emits the exact RFC 8693 envelope expected by SDK cliDevAuth() adapters.
	if wantsJSON(cmd) {
		return writeJSON(cmd, minted)
	}
	// Human mode prints only the raw opaque token cleanly to stdout for shell capture and never writes to disk.
	_, err = fmt.Fprintln(cmd.OutOrStdout(), minted.AccessToken)
	return err
}

// runGrantShow dispatches `grant show <grant>` across default grant detail, `--tokens`, and `--approvals`.
func runGrantShow(cmd *cobra.Command, rawRef string) error {
	showTokens, err := cmd.Flags().GetBool("tokens")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return err
	}
	showApprovals, err := cmd.Flags().GetBool("approvals")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return err
	}
	// Reject combining multiple view selectors so JSON output always has a single unambiguous schema.
	if showTokens && showApprovals {
		return errors.New("pass at most one of --tokens or --approvals")
	}
	// Dispatch static token listing when --tokens is selected.
	if showTokens {
		return runGrantTokens(cmd, rawRef)
	}
	// Dispatch approval gate and staged change-request inspection when --approvals is selected.
	if showApprovals {
		return runGrantApprovals(cmd, rawRef)
	}
	return runGrantShowDetail(cmd, rawRef)
}

// runGrantTokens lists static tokens issued under one Grant via Engine GraphQL.
func runGrantTokens(cmd *cobra.Command, rawGrantRef string) error {
	grantRef, err := parseSafePathRefArg("grant-name-or-id", rawGrantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Listing static tokens requires control-plane authentication.
	if err != nil {
		return err
	}
	tokens, err := client.ListGrantStaticTokens(cmd.Context(), grantRef)
	// Do not render an empty table when Engine rejected the request.
	if err != nil {
		return err
	}
	// Structured output emits a JSON array (never null) for automation callers.
	if wantsJSON(cmd) {
		return writeJSON(cmd, tokens)
	}
	return writeExecutionTokenTable(cmd.OutOrStdout(), grantRef, tokens, time.Now().UTC())
}

// runGrantList queries Engine GraphQL and renders a JSON array or human summary table.
func runGrantList(cmd *cobra.Command) error {
	client, err := getAPIClient()
	// Listing Execution Grants requires control-plane authentication.
	if err != nil {
		return err
	}
	grants, err := client.ListExecutionGrants(cmd.Context())
	// Do not render an empty table when Engine rejected the request.
	if err != nil {
		return err
	}
	// Structured output emits a JSON array (never null) for automation callers.
	if wantsJSON(cmd) {
		return writeJSON(cmd, grants)
	}
	return writeExecutionGrantTable(cmd.OutOrStdout(), grants)
}

// runGrantShowDetail inspects one Execution Grant via Engine GraphQL.
func runGrantShowDetail(cmd *cobra.Command, rawRef string) error {
	grantRef, err := parseSafePathRefArg("grant-name-or-id", rawRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Inspecting an Execution Grant requires control-plane authentication.
	if err != nil {
		return err
	}
	grant, err := client.GetExecutionGrant(cmd.Context(), grantRef)
	// Propagate lookup and authorization failures directly.
	if err != nil {
		return err
	}
	// Structured output exposes the full ExecutionGrant DTO.
	if wantsJSON(cmd) {
		return writeJSON(cmd, grant)
	}
	return writeExecutionGrantDetail(cmd.OutOrStdout(), grant)
}

// runGrantDelete removes one Execution Grant via DELETE /v1/grants/{id}.
func runGrantDelete(cmd *cobra.Command, rawRef string) error {
	grantRef, err := parseSafePathRefArg("grant-name-or-id", rawRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally before deleting.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Deleting an Execution Grant requires control-plane authentication.
	if err != nil {
		return err
	}
	// Failed deletion must never record an applied-change audit event.
	if err := client.DeleteExecutionGrant(cmd.Context(), grantRef); err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "execution_grant")
	// Structured output provides a stable deletion receipt for automation pipelines.
	if wantsJSON(cmd) {
		return writeJSON(cmd, map[string]string{"id": grantRef, "status": "deleted"})
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Execution grant %s deleted.\n", grantRef)
	return err
}

// runGrantRevoke dispatches `grant revoke` across grant-wide revocation, `--token <id>`, and `--approval`.
func runGrantRevoke(cmd *cobra.Command, args []string) error {
	hasToken := cmd.Flags().Changed("token")
	approvalMode, err := cmd.Flags().GetBool("approval")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return err
	}
	// Reject combining mutually-exclusive revocation targets.
	if hasToken && approvalMode {
		return errors.New("--token and --approval cannot be combined")
	}
	hasApprovalFilters := cmd.Flags().Changed("service") || cmd.Flags().Changed("app") || cmd.Flags().Changed("team") || cmd.Flags().Changed("reason")

	// Static token revocation targets an exact token UUID without a positional grant argument.
	if hasToken {
		// Reject unexpected positional grant argument or approval-only filter flags when --token is set.
		if len(args) > 0 {
			return errors.New("grant name must be omitted when revoking a static token with --token")
		}
		if hasApprovalFilters {
			return errors.New("--service, --app, --team, and --reason are only valid with --approval")
		}
		rawTokenID, tokenErr := parseRequiredNonEmptyStringFlag(cmd, "token")
		// Reject explicit blank --token values fail-closed.
		if tokenErr != nil {
			return tokenErr
		}
		return runGrantRevokeToken(cmd, rawTokenID)
	}

	// Both --approval withdrawal and full grant revocation require the positional <grant-name-or-id> target.
	if len(args) != 1 {
		return errors.New("grant-name-or-id is required unless --token is specified")
	}
	// Dispatch team-approval withdrawal when --approval is set.
	if approvalMode {
		return runGrantRevokeApproval(cmd, args[0])
	}
	// Reject approval-only filter flags when --approval was omitted so partial withdrawal is never mistaken for full grant revocation.
	if hasApprovalFilters {
		return errors.New("--service, --app, --team, and --reason require --approval")
	}
	return runGrantRevokeGrant(cmd, args[0])
}

// runGrantRevokeGrant revokes one Execution Grant via POST /v1/grants/{id}/revoke.
func runGrantRevokeGrant(cmd *cobra.Command, rawRef string) error {
	grantRef, err := parseSafePathRefArg("grant-name-or-id", rawRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally before revoking.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Revoking an Execution Grant requires control-plane authentication.
	if err != nil {
		return err
	}
	grant, err := client.RevokeExecutionGrant(cmd.Context(), grantRef)
	// Failed revocation must never record an applied-change audit event.
	if err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "execution_grant")
	// Structured output returns the revoked ExecutionGrant with its bumped grant_rev.
	if wantsJSON(cmd) {
		return writeJSON(cmd, grant)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Execution grant %s (%s) revoked (rev %d).\n", grant.Name, grant.ID, grant.GrantRev)
	return err
}

// runGrantRevokeToken revokes one static token (and any derived substitutes) via DELETE /v1/tokens/{token_id}.
func runGrantRevokeToken(cmd *cobra.Command, rawTokenID string) error {
	tokenID, err := parseRequiredUUIDArg("token-id", rawTokenID)
	// Enforce an exact non-nil UUID before issuing a destructive revocation mutation.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Revoking a static token requires control-plane authentication.
	if err != nil {
		return err
	}
	// Failed revocation must never emit an applied-change audit event.
	if err := client.RevokeExecutionToken(tokenID.String()); err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "execution_token")
	// Structured output provides a stable revocation receipt for scripts.
	if wantsJSON(cmd) {
		return writeJSON(cmd, map[string]string{"id": tokenID.String(), "status": "revoked"})
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Execution token %s revoked.\n", tokenID)
	return err
}

// runGrantApprovals loads approval gates and any pending change request via Engine GraphQL.
func runGrantApprovals(cmd *cobra.Command, rawGrantRef string) error {
	grantRef, err := parseSafePathRefArg("grant-name-or-id", rawGrantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Reading grant approvals requires control-plane authentication.
	if err != nil {
		return err
	}
	approvals, err := client.GetGrantApprovals(cmd.Context(), grantRef)
	// Propagate lookup and authorization failures directly.
	if err != nil {
		return err
	}
	// Structured output exposes the full GrantApprovalsResponse envelope.
	if wantsJSON(cmd) {
		return writeJSON(cmd, approvals)
	}
	return writeGrantApprovalsHuman(cmd.OutOrStdout(), approvals)
}

// runGrantApprovalDecision dispatches `grant approve` or `grant reject` for service, app, team, or all caller-owned gates.
func runGrantApprovalDecision(cmd *cobra.Command, rawGrantRef, action string) error {
	grantRef, req, err := buildGrantApprovalDecisionInput(cmd, rawGrantRef, true)
	// Reject invalid selectors, change-request UUIDs, or blank reason flags locally.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Recording approval decisions requires control-plane authentication.
	if err != nil {
		return err
	}

	var updated *api.ExecutionGrant
	// Route strictly to the approve or reject Engine endpoint matching the invoked subcommand.
	switch action {
	case "approve":
		updated, err = client.ApproveGrant(cmd.Context(), grantRef, req)
	case "reject":
		updated, err = client.RejectGrant(cmd.Context(), grantRef, req)
	default:
		return fmt.Errorf("unsupported grant approval action %q", action)
	}
	// Failed approval mutations must never emit an applied-change audit event.
	if err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "execution_grant_approval")
	// Structured output returns the updated ExecutionGrant state.
	if wantsJSON(cmd) {
		return writeJSON(cmd, updated)
	}
	return writeExecutionGrantDetail(cmd.OutOrStdout(), updated)
}

// runGrantRevokeApproval withdraws team approval (instant kill) for service, app, team, or all caller-owned gates.
func runGrantRevokeApproval(cmd *cobra.Command, rawGrantRef string) error {
	grantRef, req, err := buildGrantApprovalDecisionInput(cmd, rawGrantRef, false)
	// Reject invalid selectors or blank reason flags locally.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Withdrawing team approval requires control-plane authentication.
	if err != nil {
		return err
	}
	updated, err := client.RevokeGrantApproval(cmd.Context(), grantRef, req)
	// Failed revocation must never record an applied-change audit event.
	if err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "execution_grant_approval")
	// Structured output returns the revoked ExecutionGrant with bumped grant_rev.
	if wantsJSON(cmd) {
		return writeJSON(cmd, updated)
	}
	return writeExecutionGrantDetail(cmd.OutOrStdout(), updated)
}

// buildGrantApprovalDecisionInput parses grant ref and optional --service, --app, --team, --change-request, and --reason flags.
func buildGrantApprovalDecisionInput(cmd *cobra.Command, rawGrantRef string, allowChangeRequest bool) (string, api.GrantApprovalDecisionRequest, error) {
	grantRef, err := parseSafePathRefArg("grant-name-or-id", rawGrantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally.
	if err != nil {
		return "", api.GrantApprovalDecisionRequest{}, err
	}
	serviceRef, err := parseOptionalServiceFlag(cmd)
	// Reject blank, nil-UUID, or path-unsafe optional --service values locally.
	if err != nil {
		return "", api.GrantApprovalDecisionRequest{}, err
	}
	appRef, err := parseOptionalPathRefFlag(cmd, "app")
	// Reject blank, nil-UUID, or path-unsafe optional --app values locally.
	if err != nil {
		return "", api.GrantApprovalDecisionRequest{}, err
	}
	teamRef, err := parseOptionalTeamFlag(cmd, "team")
	// Reject blank, nil-UUID, or whitespace-bearing optional --team values locally.
	if err != nil {
		return "", api.GrantApprovalDecisionRequest{}, err
	}
	reason, err := parseOptionalNonEmptyStringFlag(cmd, "reason")
	// Reject explicit blank --reason strings fail-closed.
	if err != nil {
		return "", api.GrantApprovalDecisionRequest{}, err
	}

	req := api.GrantApprovalDecisionRequest{
		Service: serviceRef,
		App:     appRef,
		Team:    teamRef,
		Reason:  reason,
	}
	// Parse optional --change-request UUID only on approve/reject subcommands that accept it.
	if allowChangeRequest {
		changeReqID, crErr := optionalUUIDFlag(cmd, "change-request")
		// Reject malformed or nil --change-request UUIDs locally.
		if crErr != nil {
			return "", api.GrantApprovalDecisionRequest{}, crErr
		}
		// Forward optional change_request_id only when approving or rejecting a staged widening change request.
		if changeReqID != nil {
			req.ChangeRequestID = changeReqID.String()
		}
	}
	return grantRef, req, nil
}

// parseOptionalServiceFlag reads and validates an optional `--service <service-slug-or-id>` flag fail-closed when supplied.
func parseOptionalServiceFlag(cmd *cobra.Command) (string, error) {
	// Return empty only when omitted so callers can target all eligible gates or filter by --app/--team.
	if !cmd.Flags().Changed("service") {
		return "", nil
	}
	raw, err := parseRequiredNonEmptyStringFlag(cmd, "service")
	// Reject explicit blank --service values immediately.
	if err != nil {
		return "", err
	}
	return parseServiceOwnerRefArg(raw)
}

// writeExecutionGrantTable renders a compact tabwriter table for `grant list`.
func writeExecutionGrantTable(out io.Writer, grants []api.ExecutionGrant) error {
	writer := tabwriter.NewWriter(out, 0, 8, 2, ' ', 0)
	fmt.Fprintln(writer, "ID\tNAME\tREV\tAPPROVAL\tACTOR_MODE\tBINDINGS\tCREATED")
	for _, grant := range grants {
		fmt.Fprintf(
			writer,
			"%s\t%s\t%d\t%s\t%s\t%d\t%s\n",
			grant.ID,
			grant.Name,
			grant.GrantRev,
			grant.ApprovalStatus,
			grant.ActorMode,
			len(grant.OIDCBindings),
			grant.CreatedAt.UTC().Format(time.RFC3339),
		)
	}
	return writer.Flush()
}

// writeExecutionGrantDetail renders detailed metadata for one Execution Grant without exposing secrets.
func writeExecutionGrantDetail(out io.Writer, grant *api.ExecutionGrant) error {
	fmt.Fprintf(out, "id:\t%s\n", grant.ID)
	fmt.Fprintf(out, "name:\t%s\n", grant.Name)
	fmt.Fprintf(out, "principal_id:\t%s\n", grant.PrincipalID)
	fmt.Fprintf(out, "grant_rev:\t%d\n", grant.GrantRev)
	fmt.Fprintf(out, "approval_status:\t%s\n", grant.ApprovalStatus)
	// Show owning team UUID only when assigned.
	if grant.OwnerTeamID != nil {
		fmt.Fprintf(out, "owner_team_id:\t%s\n", grant.OwnerTeamID)
	}
	// Show default bucket UUID only when bound.
	if grant.DefaultBucketID != nil {
		fmt.Fprintf(out, "default_bucket_id:\t%s\n", grant.DefaultBucketID)
	}
	fmt.Fprintf(out, "allowed_operations:\t%s\n", strings.Join(grant.AllowedOperations, ","))
	fmt.Fprintf(out, "allowed_events:\t%s\n", strings.Join(grant.AllowedEvents, ","))
	fmt.Fprintf(out, "allowed_transports:\t%s\n", strings.Join(grant.AllowedTransports, ","))
	fmt.Fprintf(out, "actor_mode:\t%s\n", grant.ActorMode)
	fmt.Fprintf(out, "default_ttl_sec:\t%d\n", grant.DefaultTTLSec)
	fmt.Fprintf(out, "max_ttl_sec:\t%d\n", grant.MaxTTLSec)
	fmt.Fprintf(out, "allow_static_tokens:\t%t\n", grant.AllowStaticTokens)
	fmt.Fprintf(out, "allow_developer_mint:\t%t\n", grant.AllowDeveloperMint)
	fmt.Fprintf(out, "can_delegate:\t%t\n", grant.CanDelegate)
	// Show RPM quota ceiling only when configured.
	if grant.RateLimitRPM != nil {
		fmt.Fprintf(out, "rate_limit_rpm:\t%d\n", *grant.RateLimitRPM)
	}
	// Show concurrency ceiling only when configured.
	if grant.ConcurrencyLimit != nil {
		fmt.Fprintf(out, "concurrency_limit:\t%d\n", *grant.ConcurrencyLimit)
	}
	fmt.Fprintf(out, "oidc_bindings:\t%d\n", len(grant.OIDCBindings))
	fmt.Fprintf(out, "approvals:\t%d\n", len(grant.Approvals))
	// Surface revocation timestamp when the grant has been revoked.
	if grant.RevokedAt != nil {
		fmt.Fprintf(out, "revoked_at:\t%s\n", grant.RevokedAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(out, "created_at:\t%s\n", grant.CreatedAt.UTC().Format(time.RFC3339))
	_, err := fmt.Fprintf(out, "updated_at:\t%s\n", grant.UpdatedAt.UTC().Format(time.RFC3339))
	return err
}

// writeGrantApprovalsHuman renders locked service and Fused App approval gates and any staged change request for `grant show --approvals`.
func writeGrantApprovalsHuman(out io.Writer, resp *api.GrantApprovalsResponse) error {
	fmt.Fprintf(out, "grant_id:\t%s\n", resp.GrantID)
	fmt.Fprintf(out, "approval_status:\t%s\n", resp.ApprovalStatus)
	// Surface an active staged widening change request when present.
	if resp.PendingChangeRequest != nil {
		fmt.Fprintf(out, "pending_change_request:\t%s (%s)\n", resp.PendingChangeRequest.ID, resp.PendingChangeRequest.Status)
	}
	// Render a clear empty indicator when no locked service or Fused App approval gates apply.
	if len(resp.Approvals) == 0 {
		_, err := fmt.Fprintln(out, "approvals:\tnone")
		return err
	}
	fmt.Fprintln(out, "approvals:")
	for _, gate := range resp.Approvals {
		targetLabel := formatGrantApprovalTargetLabel(gate)
		teamLabel := formatGrantApprovalTeamLabel(gate)
		line := fmt.Sprintf("  - %s [%s] team=%s", targetLabel, gate.Status, teamLabel)
		// Append decision timestamp when an approver has acted.
		if gate.DecidedAt != nil {
			line += fmt.Sprintf(" decided=%s", gate.DecidedAt.UTC().Format(time.RFC3339))
		}
		// Append optional decision reason when present.
		if strings.TrimSpace(gate.DecisionReason) != "" {
			line += fmt.Sprintf(" reason=%q", gate.DecisionReason)
		}
		fmt.Fprintln(out, line)
	}
	return nil
}

// formatGrantApprovalTargetLabel picks the richest available locked-service or Fused App display label without emitting nil UUIDs.
func formatGrantApprovalTargetLabel(gate api.GrantServiceApproval) string {
	appSlug := strings.TrimSpace(gate.AppSlug)
	// Render Fused App approval gates explicitly using app slug and/or app_family_id.
	if gate.AppFamilyID != nil || appSlug != "" {
		// Show both slug and family UUID when Engine populated both fields.
		if appSlug != "" && gate.AppFamilyID != nil {
			return fmt.Sprintf("app %s (%s)", appSlug, gate.AppFamilyID)
		}
		// Fall back to slug when family UUID was omitted.
		if appSlug != "" {
			return fmt.Sprintf("app %s", appSlug)
		}
		return fmt.Sprintf("app %s", gate.AppFamilyID)
	}
	svcSlug := strings.TrimSpace(gate.ServiceSlug)
	// Render locked service approval gates using service slug and/or service_id.
	if gate.ServiceID != nil || svcSlug != "" {
		// Show both slug and service UUID when Engine populated both fields.
		if svcSlug != "" && gate.ServiceID != nil {
			return fmt.Sprintf("%s (%s)", svcSlug, gate.ServiceID)
		}
		// Fall back to slug when service UUID was omitted.
		if svcSlug != "" {
			return svcSlug
		}
		return gate.ServiceID.String()
	}
	return gate.ID.String()
}

// formatGrantApprovalTeamLabel picks the richest available team display label for one service approval row.
func formatGrantApprovalTeamLabel(gate api.GrantServiceApproval) string {
	name := strings.TrimSpace(gate.ApprovingTeamName)
	slug := strings.TrimSpace(gate.ApprovingTeamSlug)
	// Prefer name + slug, falling back cleanly to slug, name, or UUID.
	switch {
	case name != "" && slug != "":
		return fmt.Sprintf("%s (%s)", name, slug)
	case slug != "":
		return slug
	case name != "":
		return name
	default:
		return gate.ApprovingTeamID.String()
	}
}
