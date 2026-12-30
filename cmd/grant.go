package cmd

import (
	"encoding/json"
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

var grantCreateCmd = &cobra.Command{
	Use:   "create <grant-name>",
	Short: "Create an execution grant",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.create", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantCreate(cmd, args[0])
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

var grantGetCmd = &cobra.Command{
	Use:   "get <grant-name-or-id>",
	Short: "Show details for one execution grant",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.get", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantGet(cmd, args[0])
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
	Use:   "revoke <grant-name-or-id>",
	Short: "Revoke an execution grant and immediately kill all minted JWTs, live sessions, and static tokens",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.revoke", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantRevoke(cmd, args[0])
	}),
}

var grantMintCmd = &cobra.Command{
	Use:   "mint <grant-name-or-id>",
	Short: "Mint a short-lived runtime JWT (or --static break-glass token) from an execution grant",
	Long: `Mints a short-lived Ed25519 runtime JWT via POST /v1/grants/{grant}/mint by default
and prints it to stdout without writing to disk (compatible with cliDevAuth() in --json mode).

Pass --static to issue a break-glass static secret via POST /v1/grants/{grant}/tokens
when the Grant explicitly enables allowStaticTokens.`,
	Args: cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.mint", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantMint(cmd, args[0])
	}),
}

var grantTokensCmd = &cobra.Command{
	Use:   "tokens <grant-name-or-id>",
	Short: "List static execution tokens issued under an execution grant",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.tokens", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantTokens(cmd, args[0])
	}),
}

var grantRevokeTokenCmd = &cobra.Command{
	Use:   "revoke-token <token-id>",
	Short: "Revoke one static execution token and any derived substitute tokens",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.revoke_token", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantRevokeToken(cmd, args[0])
	}),
}

var grantBindOIDCCmd = &cobra.Command{
	Use:   "bind-oidc <grant-name-or-id>",
	Short: "Attach an OIDC workload or actor trust binding to an execution grant",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.bind_oidc", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantBindOIDC(cmd, args[0])
	}),
}

var grantUnbindOIDCCmd = &cobra.Command{
	Use:   "unbind-oidc <grant-name-or-id> <binding-id>",
	Short: "Remove an OIDC trust binding from an execution grant",
	Args:  cobra.ExactArgs(2),
	RunE: WithTelemetry("cli.grant.unbind_oidc", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantUnbindOIDC(cmd, args[0], args[1])
	}),
}

var grantApprovalsCmd = &cobra.Command{
	Use:   "approvals <grant-name-or-id>",
	Short: "Show per-service approval gates and pending change requests for an execution grant",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.approvals", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantApprovals(cmd, args[0])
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

var grantRevokeApprovalCmd = &cobra.Command{
	Use:   "revoke-approval <grant-name-or-id>",
	Short: "Withdraw team approval and immediately kill live minted tokens and sessions",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.revoke_approval", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantRevokeApproval(cmd, args[0])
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
		grantCreateCmd,
		grantListCmd,
		grantGetCmd,
		grantExportCmd,
		grantDeleteCmd,
		grantRevokeCmd,
		grantMintCmd,
		grantTokensCmd,
		grantRevokeTokenCmd,
		grantBindOIDCCmd,
		grantUnbindOIDCCmd,
		grantApprovalsCmd,
		grantApproveCmd,
		grantRejectCmd,
		grantRevokeApprovalCmd,
	)
	registerGrantProviderCommands()

	addJSONOutputFlag(
		grantValidateCmd,
		grantPlanCmd,
		grantApplyCmd,
		grantCreateCmd,
		grantListCmd,
		grantGetCmd,
		grantExportCmd,
		grantDeleteCmd,
		grantRevokeCmd,
		grantMintCmd,
		grantTokensCmd,
		grantRevokeTokenCmd,
		grantBindOIDCCmd,
		grantUnbindOIDCCmd,
		grantApprovalsCmd,
		grantApproveCmd,
		grantRejectCmd,
		grantRevokeApprovalCmd,
	)

	// Declarative plan/apply flags mirror `app plan` and `app apply`.
	grantPlanCmd.Flags().String("receipt-out", "", "Write the plan receipt to a specific path")
	grantApplyCmd.Flags().String("plan-id", "", "Apply a specific remote plan ID for a single grant config")
	grantApplyCmd.Flags().String("receipt", "", "Read a specific plan receipt for a single grant config")

	// Creation flags stay owned exclusively by `grant create`.
	grantCreateCmd.Flags().StringSlice("allow", nil, "Flat-catalog operations to allow (for example acme-billing:getInvoice)")
	grantCreateCmd.Flags().String("bucket", "", "Default credential bucket slug or UUID")
	grantCreateCmd.Flags().StringArray("service-bucket", nil, "Per-service outbound bucket override in service=bucket format (repeatable)")
	grantCreateCmd.Flags().StringArray("webhook-bucket", nil, "Per-service webhook bucket override in service=bucket format (repeatable)")
	grantCreateCmd.Flags().StringArray("version-pin", nil, "Per-target version pin in target=version format (repeatable)")
	grantCreateCmd.Flags().StringSlice("event", nil, "Webhook events to allow (for example github:push)")
	grantCreateCmd.Flags().StringSlice("transport", nil, "Allowed runtime transports: runtime, mcp, webhooks")
	grantCreateCmd.Flags().String("actor-mode", "", "End-user actor_token enforcement policy: none, optional, or required")
	grantCreateCmd.Flags().String("max-ttl", "", "Maximum minted token lifetime (for example 15m or 900)")
	grantCreateCmd.Flags().String("default-ttl", "", "Default minted token lifetime (for example 10m or 600)")
	grantCreateCmd.Flags().Int("rate-limit-rpm", 0, "Optional Grant-wide per-minute execution rate ceiling")
	grantCreateCmd.Flags().Int("concurrency-limit", 0, "Optional Grant-wide maximum concurrent executions ceiling")
	grantCreateCmd.Flags().String("owner-team", "", "Optional owning team slug or UUID")
	grantCreateCmd.Flags().Bool("allow-static-tokens", false, "Allow break-glass static token issuance under this grant")
	grantCreateCmd.Flags().Bool("allow-developer-mint", false, "Allow eligible developers to mint short-lived local dev JWTs via fused-cli grant mint")
	grantCreateCmd.Flags().Bool("can-delegate", false, "Allow depth-0 minted tokens to derive depth-1 narrowed substitute tokens")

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

	// OIDC trust binding flags stay owned exclusively by `grant bind-oidc`.
	grantBindOIDCCmd.Flags().String("name", "", "Unique name for this OIDC trust binding on the grant (required)")
	grantBindOIDCCmd.Flags().String("provider", "", "Trusted OIDC provider name or UUID (required)")
	grantBindOIDCCmd.Flags().StringArray("claim", nil, "Exact top-level JWT claim match in key=value format (repeatable)")
	grantBindOIDCCmd.Flags().String("claim-rules-json", "", "JSON array of declarative claim rules (eq, in, contains, prefix, exists, path)")
	grantBindOIDCCmd.Flags().String("actor-provider", "", "Optional OIDC provider name or UUID for verifying end-user actor_token JWTs")
	grantBindOIDCCmd.Flags().String("actor-audience", "", "Optional expected audience for actor_token JWTs")
	grantBindOIDCCmd.Flags().String("actor-claim-key", "", "Verified actor_token claim used to derive end_user_ref (default sub)")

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

	grantRevokeApprovalCmd.Flags().String("service", "", "Optional locked service slug or UUID whose approval should be withdrawn")
	grantRevokeApprovalCmd.Flags().String("app", "", "Optional Fused App slug or UUID whose approval should be withdrawn")
	grantRevokeApprovalCmd.Flags().String("team", "", "Optional approving team slug or UUID")
	grantRevokeApprovalCmd.Flags().String("reason", "", "Optional reason explaining the approval withdrawal")

	// Export flags stay owned exclusively by `grant export`.
	grantExportCmd.Flags().String("format", grantExportFormatTS, "Export format: ts (fused/grants/*.ts) or cli (reproducible fused-cli commands)")
	grantExportCmd.Flags().String("out", "", "Optional destination file path to write the exported grant")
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

// runGrantCreate validates flags locally, submits POST /v1/grants, and records an audit event on success.
func runGrantCreate(cmd *cobra.Command, rawName string) error {
	req, err := buildGrantCreateRequest(cmd, rawName)
	// Reject malformed scopes, TTLs, modes, or references locally before contacting Engine.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Creating an Execution Grant requires control-plane authentication.
	if err != nil {
		return err
	}
	grant, err := client.CreateExecutionGrant(cmd.Context(), req)
	// Failed grant creation must never emit an applied-change audit event.
	if err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "execution_grant")
	// Structured output exposes the full ExecutionGrant DTO for automation.
	if wantsJSON(cmd) {
		return writeJSON(cmd, grant)
	}
	return writeExecutionGrantDetail(cmd.OutOrStdout(), grant)
}

// buildGrantCreateRequest parses and validates all `grant create` flags fail-closed.
func buildGrantCreateRequest(cmd *cobra.Command, rawName string) (api.ExecutionGrantCreateRequest, error) {
	name, err := parseSafeIdentifierArg("grant-name", rawName)
	// Reject blank, whitespace, or path-unsafe grant names locally.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	allow, err := parseTrimmedStringSliceFlag(cmd, "allow")
	// Reject blank --allow entries fail-closed.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	events, err := parseTrimmedStringSliceFlag(cmd, "event")
	// Reject blank --event entries fail-closed.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	// Require at least one capability grant so dead empty grants fail fast.
	if len(allow) == 0 && len(events) == 0 {
		return api.ExecutionGrantCreateRequest{}, errors.New("at least one --allow operation or --event grant is required")
	}

	defaultBucketID, defaultBucket, err := parseBucketRefFlag(cmd, "bucket")
	// Send UUID bucket references via default_bucket_id and friendly slugs via default_bucket matching Engine's ExecutionGrantWriteRequest.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	serviceBuckets, err := parseKeyValueArrayFlag(cmd, "service-bucket")
	// Reject malformed or conflicting service=bucket pairs locally.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	webhookBuckets, err := parseKeyValueArrayFlag(cmd, "webhook-bucket")
	// Reject malformed or conflicting webhook service=bucket pairs locally.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	versionPins, err := parseKeyValueArrayFlag(cmd, "version-pin")
	// Reject malformed or conflicting target=version pairs locally.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	transports, err := parseTransportsFlag(cmd)
	// Restrict transports to {runtime, mcp, webhooks} locally.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	actorMode, err := parseOptionalGrantActorModeFlag(cmd)
	// Restrict actor-mode to {none, optional, required} locally.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	maxTTL, defaultTTL, err := parseGrantTTLFlags(cmd)
	// Enforce positive whole-second durations and default_ttl <= max_ttl locally.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	rateLimitRPM, err := parseOptionalPositiveIntFlag(cmd, "rate-limit-rpm")
	// Reject zero or negative RPM ceilings locally.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	concurrencyLimit, err := parseOptionalPositiveIntFlag(cmd, "concurrency-limit")
	// Reject zero or negative concurrency ceilings locally.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	ownerTeam, err := parseOptionalTeamFlag(cmd, "owner-team")
	// Reject blank, nil-UUID, or whitespace-bearing team identifiers locally.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	allowStatic, err := parseOptionalBoolFlag(cmd, "allow-static-tokens")
	// Propagate pflag read errors fail-closed while omitting unchanged defaults.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	allowDevMint, err := parseOptionalBoolFlag(cmd, "allow-developer-mint")
	// Propagate pflag read errors fail-closed while omitting unchanged defaults.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}
	canDelegate, err := parseOptionalBoolFlag(cmd, "can-delegate")
	// Propagate pflag read errors fail-closed while omitting unchanged defaults.
	if err != nil {
		return api.ExecutionGrantCreateRequest{}, err
	}

	return api.ExecutionGrantCreateRequest{
		Name:               name,
		OwnerTeamID:        ownerTeam,
		DefaultBucketID:    defaultBucketID,
		DefaultBucket:      defaultBucket,
		ServiceBuckets:     serviceBuckets,
		WebhookBuckets:     webhookBuckets,
		Allow:              allow,
		VersionPins:        versionPins,
		Events:             events,
		Transports:         transports,
		ActorMode:          actorMode,
		DefaultTTLSec:      defaultTTL,
		MaxTTLSec:          maxTTL,
		AllowStaticTokens:  allowStatic,
		AllowDeveloperMint: allowDevMint,
		CanDelegate:        canDelegate,
		RateLimitRPM:       rateLimitRPM,
		ConcurrencyLimit:   concurrencyLimit,
	}, nil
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
	// Reject --can-delegate in ephemeral mode because JWT delegation is controlled strictly by the Grant.
	if !staticMode && canDelegate != nil {
		return errors.New("--can-delegate is only valid with --static; ephemeral JWT delegation is controlled by the Grant")
	}
	// Break-glass static tokens require an explicit audit label matching Engine's POST /v1/grants/{grant}/tokens contract.
	if staticMode && name == "" {
		return errors.New("--name is required with --static to give the break-glass token an audit label")
	}

	client, err := getAPIClient()
	// Both ephemeral JWT minting and static token issuance authenticate via the active Fused login or API key.
	if err != nil {
		return err
	}

	// Static mode issues a break-glass fused-tok-... secret bound to the Grant via POST /v1/grants/{grant}/tokens.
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

	// Default mode mints a short-lived Ed25519 JWT via POST /v1/grants/{grant}/mint without writing to disk.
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
	// Human mode prints only the raw signed JWT cleanly to stdout for shell capture and never writes to disk.
	_, err = fmt.Fprintln(cmd.OutOrStdout(), minted.AccessToken)
	return err
}

// runGrantTokens lists static tokens issued under one Grant via GET /v1/grants/{grant}/tokens.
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

// parseOptionalGrantActorModeFlag validates --actor-mode against {none, optional, required} when supplied.
func parseOptionalGrantActorModeFlag(cmd *cobra.Command) (string, error) {
	// Return empty when omitted so Engine applies its default actor_mode ("none").
	if !cmd.Flags().Changed("actor-mode") {
		return "", nil
	}
	raw, err := cmd.Flags().GetString("actor-mode")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return "", err
	}
	return api.ValidateGrantActorMode(raw)
}

// parseGrantTTLFlags parses optional --max-ttl and --default-ttl and rejects inverted bounds locally.
func parseGrantTTLFlags(cmd *cobra.Command) (*int, *int, error) {
	maxTTL, err := parseOptionalSecondsOrDurationIntFlag(cmd, "max-ttl")
	// Reject non-positive or malformed --max-ttl values locally.
	if err != nil {
		return nil, nil, err
	}
	defaultTTL, err := parseOptionalSecondsOrDurationIntFlag(cmd, "default-ttl")
	// Reject non-positive or malformed --default-ttl values locally.
	if err != nil {
		return nil, nil, err
	}
	// Reject default TTLs exceeding max TTL before dialing Engine.
	if defaultTTL != nil && maxTTL != nil && *defaultTTL > *maxTTL {
		return nil, nil, errors.New("--default-ttl cannot exceed --max-ttl")
	}
	return maxTTL, defaultTTL, nil
}

// runGrantList queries GET /v1/grants and renders a JSON array or human summary table.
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

// runGrantGet inspects one Execution Grant via GET /v1/grants/{id}.
func runGrantGet(cmd *cobra.Command, rawRef string) error {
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
	// Surface human detail followed by a concise export hint for converting to code or CLI scripts.
	if err := writeExecutionGrantDetail(cmd.OutOrStdout(), grant); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Export:\tfused-cli grant export %s --format ts|cli\n", grant.Name)
	return err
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

// runGrantRevoke revokes one Execution Grant via POST /v1/grants/{id}/revoke.
func runGrantRevoke(cmd *cobra.Command, rawRef string) error {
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

// runGrantBindOIDC validates binding flags locally, submits POST /v1/grants/{id}/oidc-bindings,
// and handles both immediate attachment (201) and staged widening approval (202).
func runGrantBindOIDC(cmd *cobra.Command, rawGrantRef string) error {
	grantRef, err := parseSafePathRefArg("grant-name-or-id", rawGrantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally.
	if err != nil {
		return err
	}
	req, err := buildGrantBindOIDCRequest(cmd)
	// Reject missing provider, empty claim predicates, or malformed JSON rules before dialing Engine.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Attaching OIDC trust bindings requires control-plane authentication.
	if err != nil {
		return err
	}
	result, err := client.BindGrantOIDC(cmd.Context(), grantRef, req)
	// Failed binding mutations must never emit an applied-change audit event.
	if err != nil {
		return err
	}
	// Staged widening (HTTP 202) preserves active workloads while awaiting locked-service team approval.
	if result.PendingApproval {
		recordAppliedChange(cmd.Context(), cmd.CommandPath(), "execution_grant_change_request")
		// Structured output emits the exact pending_approval envelope including staged, change_request, and grant.
		if wantsJSON(cmd) {
			return writeJSON(cmd, api.GrantOIDCBindingPendingResponse{
				Status:        result.Status,
				Staged:        result.Staged,
				ChangeRequest: result.ChangeRequest,
				Grant:         result.Grant,
			})
		}
		return writeGrantBindPendingHuman(cmd.OutOrStdout(), grantRef, result)
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "execution_grant_oidc_binding")
	// Structured output emits Engine's canonical {"binding": ..., "grant": ...} envelope.
	if wantsJSON(cmd) {
		return writeJSON(cmd, api.GrantOIDCBindingCreatedResponse{
			Binding: result.Binding,
			Grant:   result.Grant,
		})
	}
	return writeGrantBindCreatedHuman(cmd.OutOrStdout(), grantRef, result)
}

// buildGrantBindOIDCRequest parses and validates `grant bind-oidc` flags, combining --claim and --claim-rules-json.
func buildGrantBindOIDCRequest(cmd *cobra.Command) (api.GrantOIDCBindingCreateRequest, error) {
	name, err := parseRequiredNonEmptyStringFlag(cmd, "name")
	// Every OIDC trust binding requires a unique non-empty name on the grant.
	if err != nil {
		return api.GrantOIDCBindingCreateRequest{}, err
	}
	// Reject whitespace or control characters in binding names locally.
	if hasWhitespaceOrControl(name) {
		return api.GrantOIDCBindingCreateRequest{}, errors.New("--name must not contain whitespace or control characters")
	}
	providerRef, err := parseRequiredPathRefFlag(cmd, "provider")
	// Every OIDC trust binding must reference a trusted workload OIDC provider.
	if err != nil {
		return api.GrantOIDCBindingCreateRequest{}, err
	}

	claimRules, err := parseGrantBindClaimRules(cmd)
	// Enforce at least one validated non-regex claim predicate locally to block confused-deputy bindings.
	if err != nil {
		return api.GrantOIDCBindingCreateRequest{}, err
	}
	actorProvider, err := parseOptionalPathRefFlag(cmd, "actor-provider")
	// Reject blank, nil-UUID, or unsafe optional actor provider references locally.
	if err != nil {
		return api.GrantOIDCBindingCreateRequest{}, err
	}
	actorAudience, err := parseOptionalNonEmptyStringFlag(cmd, "actor-audience")
	// Reject explicit blank --actor-audience flags fail-closed.
	if err != nil {
		return api.GrantOIDCBindingCreateRequest{}, err
	}
	actorClaimKey, err := parseOptionalNonEmptyStringFlag(cmd, "actor-claim-key")
	// Reject explicit blank --actor-claim-key flags fail-closed.
	if err != nil {
		return api.GrantOIDCBindingCreateRequest{}, err
	}
	// Reject whitespace or control runes in the actor claim key locally.
	if actorClaimKey != "" && hasWhitespaceOrControl(actorClaimKey) {
		return api.GrantOIDCBindingCreateRequest{}, errors.New("--actor-claim-key must not contain whitespace or control characters")
	}

	return api.GrantOIDCBindingCreateRequest{
		Name:                  name,
		OIDCProviderID:        providerRef,
		ClaimRules:            claimRules,
		ActorProviderID:       actorProvider,
		ActorExpectedAudience: actorAudience,
		ActorEndUserRefClaim:  actorClaimKey,
	}, nil
}

// parseGrantBindClaimRules parses ergonomic `--claim key=val` pairs and optional `--claim-rules-json` rules.
func parseGrantBindClaimRules(cmd *cobra.Command) ([]api.ClaimRule, error) {
	rules := make([]api.ClaimRule, 0)
	// Parse literal top-level claim equality predicates (`key=val` -> {claim: key, op: "eq", value: val}).
	if cmd.Flags().Changed("claim") {
		entries, err := cmd.Flags().GetStringArray("claim")
		// Propagate pflag read errors fail-closed.
		if err != nil {
			return nil, err
		}
		for idx, raw := range entries {
			key, val, ok := strings.Cut(raw, "=")
			key = strings.TrimSpace(key)
			val = strings.TrimSpace(val)
			// Require a non-empty literal claim key and non-empty scalar value on every --claim entry.
			if !ok || key == "" || val == "" {
				return nil, fmt.Errorf("--claim %d: expected key=value", idx+1)
			}
			rule := api.ClaimRule{
				Claim: key,
				Op:    "eq",
				Value: val,
			}
			// Validate each synthesized rule against Engine's declarative predicate invariants.
			if err := api.ValidateClaimRule(rule); err != nil {
				return nil, fmt.Errorf("--claim %d: %w", idx+1, err)
			}
			rules = append(rules, rule)
		}
	}

	// Parse optional structured JSON claim rules supporting in, contains, prefix, exists, and nested path.
	if cmd.Flags().Changed("claim-rules-json") {
		rawJSON, err := parseRequiredNonEmptyStringFlag(cmd, "claim-rules-json")
		// Reject explicit blank --claim-rules-json strings locally.
		if err != nil {
			return nil, err
		}
		var parsed []api.ClaimRule
		// Require a non-empty JSON array of valid ClaimRule objects.
		if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil || len(parsed) == 0 {
			return nil, errors.New("--claim-rules-json must be a non-empty JSON array of claim rules")
		}
		for idx, rule := range parsed {
			// Validate every JSON claim predicate locally so unsupported operators like regex fail fast.
			if err := api.ValidateClaimRule(rule); err != nil {
				return nil, fmt.Errorf("--claim-rules-json[%d]: %w", idx, err)
			}
			rules = append(rules, rule)
		}
	}

	// Enforce non-empty claim rules (1..32) so multi-tenant OIDC issuers can never be bound unrestricted.
	if len(rules) == 0 {
		return nil, errors.New("at least one --claim key=value or --claim-rules-json predicate is required")
	}
	// Enforce Engine's maximum of 32 claim rules per trust binding locally.
	if len(rules) > 32 {
		return nil, errors.New("at most 32 claim rules are allowed per OIDC trust binding")
	}
	return rules, nil
}

// runGrantUnbindOIDC removes one OIDC trust binding via DELETE /v1/grants/{id}/oidc-bindings/{binding_id}.
func runGrantUnbindOIDC(cmd *cobra.Command, rawGrantRef, rawBindingRef string) error {
	grantRef, err := parseSafePathRefArg("grant-name-or-id", rawGrantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally.
	if err != nil {
		return err
	}
	bindingRef, err := parseSafePathRefArg("binding-id", rawBindingRef)
	// Reject blank, nil-UUID, or path-unsafe binding identifiers locally.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Removing OIDC trust bindings requires control-plane authentication.
	if err != nil {
		return err
	}
	// Failed unbinding must never record an applied-change audit event.
	if err := client.UnbindGrantOIDC(cmd.Context(), grantRef, bindingRef); err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "execution_grant_oidc_binding")
	// Structured output provides a stable receipt for automation pipelines.
	if wantsJSON(cmd) {
		return writeJSON(cmd, map[string]string{"grant": grantRef, "binding_id": bindingRef, "status": "deleted"})
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "OIDC binding %s removed from grant %s.\n", bindingRef, grantRef)
	return err
}

// runGrantApprovals loads approval gates and any pending change request via GET /v1/grants/{id}/approvals.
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

// writeGrantBindCreatedHuman renders concise confirmation after an immediate HTTP 201 OIDC binding.
func writeGrantBindCreatedHuman(out io.Writer, grantRef string, result *api.BindGrantOIDCResult) error {
	// Prefer printing binding ID and name when Engine returned the created binding directly.
	if result.Binding != nil {
		_, err := fmt.Fprintf(out, "OIDC binding %s (%s) attached to grant %s (%d claim rules).\n", result.Binding.Name, result.Binding.ID, grantRef, len(result.Binding.ClaimRules))
		return err
	}
	_, err := fmt.Fprintf(out, "OIDC binding attached to grant %s (rev %d).\n", grantRef, result.Grant.GrantRev)
	return err
}

// writeGrantBindPendingHuman renders actionable staged-approval guidance when POST .../oidc-bindings returns HTTP 202.
func writeGrantBindPendingHuman(out io.Writer, grantRef string, result *api.BindGrantOIDCResult) error {
	fmt.Fprintln(out, "OIDC trust binding staged for team-owner approval (active workloads remain unaffected).")
	fmt.Fprintf(out, "Grant: %s\n", grantRef)
	fmt.Fprintf(out, "Status: %s\n", result.Status)
	// Print the change request ID and exact approval command when Engine supplied a staged change request.
	if result.ChangeRequest != nil {
		fmt.Fprintf(out, "Change request ID: %s\n", result.ChangeRequest.ID)
		_, err := fmt.Fprintf(out, "Next step: fused-cli grant approve %s --change-request %s\n", grantRef, result.ChangeRequest.ID)
		return err
	}
	_, err := fmt.Fprintf(out, "Inspect pending approvals: fused-cli grant approvals %s\n", grantRef)
	return err
}

// writeGrantApprovalsHuman renders locked service and Fused App approval gates and any staged change request for `grant approvals`.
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
