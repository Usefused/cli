package cmd

import (
	"fmt"
	"strings"
	"text/tabwriter"

	cliapi "github.com/Usefused/cli/internal/api"
	"github.com/spf13/cobra"
)

var teamCmd = &cobra.Command{
	Use:   "team",
	Short: "Manage workspace teams and their access",
	Args:  cobra.NoArgs,
	RunE:  requireSubcommand,
}

var teamListFlags listFlags
var teamListSearch string
var teamListIncludeArchived bool
var teamListCmd = &cobra.Command{
	Use:   "list",
	Short: "List teams",
	Args:  cobra.NoArgs,
	RunE: WithTelemetry("cli.team.list", func(cmd *cobra.Command, _ []string) error {
		client, err := getAPIClient()
		if err != nil {
			return err
		}
		page, err := client.ListTeams(teamListSearch, teamListIncludeArchived, teamListFlags.pageOptions())
		if err != nil {
			return err
		}
		if wantsJSON(cmd) {
			return writeJSONPage(cmd, page.Items, page.Total, teamListFlags)
		}
		if len(page.Items) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "No teams found.")
			return nil
		}
		printTeams(cmd, page.Items)
		printPageSummary(cmd.OutOrStdout(), page.Total, teamListFlags)
		return nil
	}),
}

var teamShowCmd = &cobra.Command{
	Use:   "show <team-slug-or-id>",
	Short: "Show a team and its access",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.team.show", func(cmd *cobra.Command, args []string) error {
		client, err := getAPIClient()
		if err != nil {
			return err
		}
		team, err := client.GetTeam(args[0])
		if err != nil {
			return err
		}
		if wantsJSON(cmd) {
			return writeJSON(cmd, team)
		}
		printTeam(cmd, *team)
		return nil
	}),
}

var teamEligibleOwnerFlags listFlags
var teamEligibleOwnerSearch string
var teamEligibleOwnersCmd = &cobra.Command{
	Use:   "eligible-owners",
	Short: "List teams you can choose to own a new SDK, MCP server, or webhook",
	Args:  cobra.NoArgs,
	RunE: WithTelemetry("cli.team.eligible_owners", func(cmd *cobra.Command, _ []string) error {
		client, err := getAPIClient()
		if err != nil {
			return err
		}
		page, err := client.ListAppOwningTeams(teamEligibleOwnerSearch, teamEligibleOwnerFlags.pageOptions())
		if err != nil {
			return err
		}
		if wantsJSON(cmd) {
			return writeJSONPage(cmd, page.Items, page.Total, teamEligibleOwnerFlags)
		}
		if len(page.Items) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "No eligible owning teams found. Join an active team or ask an access administrator to add you.")
			return nil
		}
		printAppOwningTeams(cmd, page.Items)
		printPageSummary(cmd.OutOrStdout(), page.Total, teamEligibleOwnerFlags)
		return nil
	}),
}

var teamCreateSlug string
var teamCreateDescription string
var teamCreateCmd = &cobra.Command{
	Use:   "create <team-name>",
	Short: "Create a team",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.team.create", func(cmd *cobra.Command, args []string) error {
		client, err := getAPIClient()
		if err != nil {
			return err
		}
		payload, err := client.CreateTeam(cliapi.CreateTeamInput{
			Name: strings.TrimSpace(args[0]), Slug: strings.TrimSpace(teamCreateSlug), Description: strings.TrimSpace(teamCreateDescription),
		})
		if err != nil {
			return err
		}
		recordAppliedChangeIf(cmd.Context(), "team.create", "team", payload.Changed)
		if !payload.Changed {
			fmt.Fprintf(cmd.OutOrStdout(), "Team %s (%s) already exists.\n", payload.Team.Name, payload.Team.ID)
			return nil
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Created team %s (%s).\n", payload.Team.Name, payload.Team.ID)
		return nil
	}),
}

var teamUpdateName string
var teamUpdateSlug string
var teamUpdateDescription string
var teamUpdateCmd = &cobra.Command{
	Use:   "update <team-slug-or-id>",
	Short: "Update a team's details",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.team.update", func(cmd *cobra.Command, args []string) error {
		input, err := teamUpdateInput(cmd)
		if err != nil {
			return err
		}
		client, err := getAPIClient()
		if err != nil {
			return err
		}
		payload, err := client.UpdateTeam(args[0], input)
		if err != nil {
			return err
		}
		recordAppliedChangeIf(cmd.Context(), "team.update", "team", payload.Changed)
		if !payload.Changed {
			fmt.Fprintln(cmd.OutOrStdout(), "Team is already up to date.")
			return nil
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Updated team %s (%s).\n", payload.Team.Name, payload.Team.ID)
		return nil
	}),
}

var teamArchiveCmd = &cobra.Command{
	Use:   "archive <team-slug-or-id>",
	Short: "Archive a team that has no remaining bindings or owned apps",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.team.archive", func(cmd *cobra.Command, args []string) error {
		client, err := getAPIClient()
		if err != nil {
			return err
		}
		payload, err := client.ArchiveTeam(args[0])
		if err != nil {
			return err
		}
		recordAppliedChangeIf(cmd.Context(), "team.archive", "team", payload.Changed)
		if !payload.Changed {
			fmt.Fprintln(cmd.OutOrStdout(), "Team is already archived.")
			return nil
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Archived team %s (%s).\n", payload.Team.Name, payload.Team.ID)
		return nil
	}),
}

var teamBuildAccessFlags listFlags
var teamBuildAccessSearch string
var teamBuildAccessResource string
var teamBuildAccessCmd = &cobra.Command{
	Use:   "build-access <team-slug-or-id>",
	Short: "List services or buckets available to both you and a team",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.team.build_access", func(cmd *cobra.Command, args []string) error {
		resourceType, err := normalizeSelectorResourceType(teamBuildAccessResource)
		if err != nil {
			return err
		}
		client, err := getAPIClient()
		if err != nil {
			return err
		}
		page, err := client.ListAppBuildSelectors(args[0], resourceType, teamBuildAccessSearch, teamBuildAccessFlags.pageOptions())
		if err != nil {
			return err
		}
		if wantsJSON(cmd) {
			return writeJSONPage(cmd, page.Items, page.Total, teamBuildAccessFlags)
		}
		if len(page.Items) == 0 {
			fmt.Fprintf(cmd.OutOrStdout(), "No %s available to both you and this team.\n", strings.ToLower(resourceType)+"s")
			return nil
		}
		printAppBuildSelectors(cmd, page.Items)
		printPageSummary(cmd.OutOrStdout(), page.Total, teamBuildAccessFlags)
		return nil
	}),
}

var teamAccessCmd = commandGroup("access", "Manage a team's workspace and resource access")
var teamWorkspaceAccessCmd = commandGroup("workspace", "Manage workspace roles")
var teamWorkspaceSetCmd = &cobra.Command{
	Use:   "set <team-slug-or-id> <owner|admin|builder|viewer>",
	Short: "Set a team's workspace role",
	Args:  cobra.ExactArgs(2),
	RunE: WithTelemetry("cli.team.access.workspace.set", func(cmd *cobra.Command, args []string) error {
		role, err := normalizeWorkspaceRole(args[1])
		if err != nil {
			return err
		}
		client, err := getAPIClient()
		if err != nil {
			return err
		}
		payload, err := client.SetTeamWorkspaceRole(args[0], stringPointer(role))
		if err != nil {
			return err
		}
		recordAppliedChangeIf(cmd.Context(), "team.access.workspace.set", "team_binding", payload.Changed)
		printMutationOutcome(cmd, payload.Changed, "Workspace role updated.", "Workspace role is already up to date.")
		return nil
	}),
}

var teamWorkspaceClearCmd = &cobra.Command{
	Use:   "clear <team-slug-or-id>",
	Short: "Clear a team's workspace role",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.team.access.workspace.clear", func(cmd *cobra.Command, args []string) error {
		client, err := getAPIClient()
		if err != nil {
			return err
		}
		payload, err := client.SetTeamWorkspaceRole(args[0], nil)
		if err != nil {
			return err
		}
		recordAppliedChangeIf(cmd.Context(), "team.access.workspace.clear", "team_binding", payload.Changed)
		printMutationOutcome(cmd, payload.Changed, "Workspace role cleared.", "Workspace role is already clear.")
		return nil
	}),
}

var teamServiceAccessCmd = commandGroup("service", "Manage service access")
var teamServiceGrantCmd = resourceAccessCommand("grant <team-slug-or-id> <service-slug-or-id> <use|manage>", "Grant service access", "cli.team.access.service.grant", grantTeamServiceAccess)
var teamServiceRevokeCmd = resourceAccessCommand("revoke <team-slug-or-id> <service-slug-or-id> <use|manage>", "Revoke service access", "cli.team.access.service.revoke", revokeTeamServiceAccess)
var teamBucketAccessCmd = commandGroup("bucket", "Manage bucket access")
var teamBucketGrantCmd = resourceAccessCommand("grant <team-slug-or-id> <bucket-name-or-id> <use|manage>", "Grant bucket access", "cli.team.access.bucket.grant", grantTeamBucketAccess)
var teamBucketRevokeCmd = resourceAccessCommand("revoke <team-slug-or-id> <bucket-name-or-id> <use|manage>", "Revoke bucket access", "cli.team.access.bucket.revoke", revokeTeamBucketAccess)
var teamAppAccessCmd = commandGroup("app", "Share SDKs and MCP servers with a team")
var teamAppGrantCmd = appAccessCommand("grant <team-slug-or-id> <app-id> <read|use|manage>", "Grant app access", "cli.team.access.app.grant", grantTeamAppAccess)
var teamAppRevokeCmd = appAccessCommand("revoke <team-slug-or-id> <app-id> <read|use|manage>", "Revoke app access", "cli.team.access.app.revoke", revokeTeamAppAccess)

var teamOperationAccessCmd = commandGroup("operation", "Manage narrow per-operation access grants")
var teamOperationGrantVersionID string
var teamOperationGrantCmd = &cobra.Command{
	Use:   "grant <team-slug-or-id> <service-slug-or-id> <stable-operation-key>",
	Short: "Grant one provider operation to a team",
	Args:  cobra.ExactArgs(3),
	RunE: WithTelemetry("cli.team.access.operation.grant", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		client, err := getAPIClient()
		// Abort before issuing the mutation when Engine credentials or URL are unavailable.
		if err != nil {
			return err
		}
		payload, err := client.GrantOperationAccess(cmd.Context(), cliapi.GrantOperationAccessInput{
			TeamID:             strings.TrimSpace(args[0]),
			ServiceID:          strings.TrimSpace(args[1]),
			StableOperationKey: strings.TrimSpace(args[2]),
			ServiceVersionID:   strings.TrimSpace(teamOperationGrantVersionID),
		})
		// Surface Engine validation, authorization, or entitlement errors without recording applied change.
		if err != nil {
			return err
		}
		recordAppliedChangeIf(cmd.Context(), "team.access.operation.grant", "operation_grant", payload.Changed)
		// Emit structured JSON when scripted callers request machine-readable output.
		if wantsJSON(cmd) {
			return writeJSON(cmd, payload)
		}
		printMutationOutcome(cmd, payload.Changed, fmt.Sprintf("Operation grant created (%s).", payload.Grant.GrantID), fmt.Sprintf("Operation grant already active (%s).", payload.Grant.GrantID))
		return nil
	}),
}

var teamOperationRevokeCmd = &cobra.Command{
	Use:   "revoke <grant-id>",
	Short: "Revoke an operation grant",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.team.access.operation.revoke", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		client, err := getAPIClient()
		// Abort before calling Engine when the CLI client cannot be initialized.
		if err != nil {
			return err
		}
		payload, err := client.RevokeOperationAccess(cmd.Context(), strings.TrimSpace(args[0]))
		// Abort before printing or recording telemetry when revocation fails.
		if err != nil {
			return err
		}
		recordAppliedChangeIf(cmd.Context(), "team.access.operation.revoke", "operation_grant", payload.Changed)
		// Emit structured JSON when scripted callers request machine-readable output.
		if wantsJSON(cmd) {
			return writeJSON(cmd, payload)
		}
		printMutationOutcome(cmd, payload.Changed, fmt.Sprintf("Operation grant revoked (%s). Future plan/apply runs are blocked; revoke affected Execution Grants or tokens, or deactivate affected Fused App versions for immediate traffic cutoff.", payload.Grant.GrantID), fmt.Sprintf("Operation grant is already revoked (%s).", payload.Grant.GrantID))
		return nil
	}),
}

var teamOperationListTeam string
var teamOperationListSubject string
var teamOperationListService string
var teamOperationListKey string
var teamOperationListIncludeRevoked bool
var teamOperationListCmd = &cobra.Command{
	Use:   "list",
	Short: "List per-operation grants",
	Args:  cobra.NoArgs,
	RunE: WithTelemetry("cli.team.access.operation.list", func(cmd *cobra.Command, _ []string) error {
		defer resetLocalCommandFlags(cmd)
		client, err := getAPIClient()
		// Abort before issuing list queries when Engine credentials or URL are missing.
		if err != nil {
			return err
		}
		grants, err := client.ListOperationGrants(cmd.Context(), cliapi.OperationGrantListFilter{
			TeamID:             strings.TrimSpace(teamOperationListTeam),
			SubjectID:          strings.TrimSpace(teamOperationListSubject),
			ServiceID:          strings.TrimSpace(teamOperationListService),
			StableOperationKey: strings.TrimSpace(teamOperationListKey),
			IncludeRevoked:     teamOperationListIncludeRevoked,
		})
		// Propagate API failures instead of rendering an empty grant table.
		if err != nil {
			return err
		}
		// Emit structured JSON when callers pass --json for automation.
		if wantsJSON(cmd) {
			return writeJSON(cmd, grants)
		}
		// Render a friendly empty state instead of header-only tables.
		if len(grants) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "No operation grants found.")
			return nil
		}
		printOperationGrants(cmd, grants)
		return nil
	}),
}

var teamOperationImpactCmd = &cobra.Command{
	Use:   "impact <grant-id>",
	Short: "Preview Execution Grants and deployed Fused App versions impacted by an operation grant",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.team.access.operation.impact", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		client, err := getAPIClient()
		// Abort before querying impact previews when Engine configuration is unavailable.
		if err != nil {
			return err
		}
		impacts, err := client.PreviewOperationGrantImpact(cmd.Context(), strings.TrimSpace(args[0]))
		// Fail loudly rather than implying zero Execution Grants or deployed apps depend on the grant.
		if err != nil {
			return err
		}
		// Emit structured JSON when callers pass --json for automation.
		if wantsJSON(cmd) {
			return writeJSON(cmd, impacts)
		}
		// Communicate zero Execution Grant or Fused App dependencies clearly before revocation.
		if len(impacts) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "No Execution Grants or deployed Fused App versions depend on this operation grant.")
			return nil
		}
		printOperationGrantImpacts(cmd, impacts)
		return nil
	}),
}

type resourceAccessMutation func(*cliapi.Client, string, string, string) (*cliapi.TeamBindingMutationPayload, error)

func resourceAccessCommand(use, short, spanName string, mutate resourceAccessMutation) *cobra.Command {
	return teamAccessCommand(use, short, spanName, normalizeAccessLevel, mutate)
}

func appAccessCommand(use, short, spanName string, mutate resourceAccessMutation) *cobra.Command {
	return teamAccessCommand(use, short, spanName, normalizeAppAccessLevel, mutate)
}

type accessLevelNormalizer func(string) (string, error)

func teamAccessCommand(use, short, spanName string, normalize accessLevelNormalizer, mutate resourceAccessMutation) *cobra.Command {
	return &cobra.Command{
		Use: use, Short: short, Args: cobra.ExactArgs(3),
		RunE: WithTelemetry(spanName, func(cmd *cobra.Command, args []string) error {
			level, err := normalize(args[2])
			if err != nil {
				return err
			}
			client, err := getAPIClient()
			if err != nil {
				return err
			}
			payload, err := mutate(client, args[0], args[1], level)
			if err != nil {
				return err
			}
			recordAppliedChangeIf(cmd.Context(), spanName, "team_binding", payload.Changed)
			printMutationOutcome(cmd, payload.Changed, "Team access updated.", "Team access is already up to date.")
			return nil
		}),
	}
}

func grantTeamServiceAccess(client *cliapi.Client, teamID, resourceID, level string) (*cliapi.TeamBindingMutationPayload, error) {
	return client.GrantTeamServiceAccess(teamID, resourceID, level)
}

func revokeTeamServiceAccess(client *cliapi.Client, teamID, resourceID, level string) (*cliapi.TeamBindingMutationPayload, error) {
	return client.RevokeTeamServiceAccess(teamID, resourceID, level)
}

func grantTeamBucketAccess(client *cliapi.Client, teamID, resourceID, level string) (*cliapi.TeamBindingMutationPayload, error) {
	return client.GrantTeamBucketAccess(teamID, resourceID, level)
}

func revokeTeamBucketAccess(client *cliapi.Client, teamID, resourceID, level string) (*cliapi.TeamBindingMutationPayload, error) {
	return client.RevokeTeamBucketAccess(teamID, resourceID, level)
}

func grantTeamAppAccess(client *cliapi.Client, teamID, resourceID, level string) (*cliapi.TeamBindingMutationPayload, error) {
	return client.GrantTeamAppAccess(teamID, resourceID, level)
}

func revokeTeamAppAccess(client *cliapi.Client, teamID, resourceID, level string) (*cliapi.TeamBindingMutationPayload, error) {
	return client.RevokeTeamAppAccess(teamID, resourceID, level)
}

func teamUpdateInput(cmd *cobra.Command) (cliapi.UpdateTeamInput, error) {
	input := cliapi.UpdateTeamInput{}
	if cmd.Flags().Changed("name") {
		input.Name = stringPointer(strings.TrimSpace(teamUpdateName))
	}
	if cmd.Flags().Changed("slug") {
		input.Slug = stringPointer(strings.TrimSpace(teamUpdateSlug))
	}
	if cmd.Flags().Changed("description") {
		input.Description = stringPointer(strings.TrimSpace(teamUpdateDescription))
	}
	if input.Name == nil && input.Slug == nil && input.Description == nil {
		return input, fmt.Errorf("provide at least one of --name, --slug, or --description")
	}
	return input, nil
}

func stringPointer(value string) *string { return &value }

func normalizeWorkspaceRole(value string) (string, error) {
	role := strings.ToUpper(strings.TrimSpace(value))
	switch role {
	case "OWNER", "ADMIN", "BUILDER", "VIEWER":
		return role, nil
	default:
		return "", fmt.Errorf("workspace role must be owner, admin, builder, or viewer")
	}
}

func normalizeAccessLevel(value string) (string, error) {
	// Product language is Use/Manage while the GraphQL enum uses USER/MANAGER
	// to match the seeded resource-role slugs.
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "use":
		return "USER", nil
	case "manage":
		return "MANAGER", nil
	default:
		return "", fmt.Errorf("access level must be use or manage")
	}
}

func normalizeAppAccessLevel(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "read":
		return "READER", nil
	case "use":
		return "USER", nil
	case "manage":
		return "MANAGER", nil
	default:
		return "", fmt.Errorf("app access level must be read, use, or manage")
	}
}

func normalizeSelectorResourceType(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "service":
		return "SERVICE", nil
	case "bucket":
		return "BUCKET", nil
	default:
		return "", fmt.Errorf("resource must be service or bucket")
	}
}

func printAppBuildSelectors(cmd *cobra.Command, selectors []cliapi.AppBuildSelector) {
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "TYPE\tNAME\tRESOURCE_ID")
	for _, selector := range selectors {
		fmt.Fprintf(w, "%s\t%s\t%s\n", strings.ToLower(selector.ResourceType), selector.DisplayName, selector.ResourceID)
	}
	_ = w.Flush()
}

func printTeams(cmd *cobra.Command, teams []cliapi.Team) {
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSLUG\tSTATUS\tTEAM_ID")
	for _, team := range teams {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", team.Name, team.Slug, team.Status, team.ID)
	}
	_ = w.Flush()
}

func printAppOwningTeams(cmd *cobra.Command, teams []cliapi.AppOwningTeam) {
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSLUG\tTEAM_ID")
	for _, team := range teams {
		fmt.Fprintf(w, "%s\t%s\t%s\n", team.Name, team.Slug, team.ID)
	}
	_ = w.Flush()
}

// printTeam renders access metadata without exposing credential material.
func printTeam(cmd *cobra.Command, team cliapi.Team) {
	fmt.Fprintf(cmd.OutOrStdout(), "Name: %s\nSlug: %s\nStatus: %s\nTeam ID: %s\nDescription: %s\n", team.Name, team.Slug, team.Status, team.ID, team.Description)
	if len(team.Bindings) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "Access: none")
		return
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "ACCESS\tRESOURCE\tRESOURCE_ID")
	for _, binding := range team.Bindings {
		resource := binding.ResourceDisplayName
		if resource == "" {
			resource = binding.ResourceType
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", binding.RoleDisplayName, resource, binding.ResourceID)
	}
	_ = w.Flush()
}

// printOperationGrants renders operation grants with principal type and status.
func printOperationGrants(cmd *cobra.Command, grants []cliapi.OperationGrant) {
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "GRANT_ID\tPRINCIPAL\tSERVICE_ID\tOPERATION_KEY\tSTATUS")
	for _, grant := range grants {
		principal := ""
		// Distinguish team vs. personal subject grants in CLI output.
		if grant.TeamID != nil {
			principal = "team:" + *grant.TeamID
		} else if grant.SubjectID != nil {
			principal = "subject:" + *grant.SubjectID
		}
		status := "active"
		// Surface revoked rows explicitly when --include-revoked is supplied.
		if grant.RevokedAt != nil {
			status = "revoked"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", grant.GrantID, principal, grant.ServiceID, grant.StableOperationKey, status)
	}
	_ = w.Flush()
}

// printOperationGrantImpacts renders impacted Execution Grants and deployed Fused App entries cleanly.
func printOperationGrantImpacts(cmd *cobra.Command, impacts []cliapi.OperationGrantImpact) {
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "TARGET_KIND\tTARGET\tTARGET_ID\tVERSION\tSTATUS\tENTRY\tOPERATION_KEY")
	for _, impact := range impacts {
		targetName := strings.TrimSpace(impact.DisplayName)
		// Fall back to canonical name when display name is unset so every row stays identifiable.
		if targetName == "" {
			targetName = impact.CanonicalName
		}
		version := strings.TrimSpace(impact.Version)
		// Execution Grants have no SemVer version column, so show a clean placeholder.
		if version == "" {
			version = "-"
		}
		entry := strings.TrimSpace(impact.EntryID)
		// Execution Grants authorize operations directly without a Fused App entry ID.
		if entry == "" {
			entry = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", impact.TargetKind, targetName, impact.TargetID, version, impact.Status, entry, impact.StableOperationKey)
	}
	_ = w.Flush()
}

// init places workspace-owned teams alongside workspace policy and access commands.
func init() {
	workspaceCmd.AddCommand(teamCmd)
	teamCmd.AddCommand(teamListCmd, teamEligibleOwnersCmd, teamShowCmd, teamCreateCmd, teamUpdateCmd, teamArchiveCmd, teamBuildAccessCmd, teamAccessCmd)
	addJSONOutputFlag(teamListCmd, teamShowCmd, teamEligibleOwnersCmd, teamBuildAccessCmd)
	addListFlags(teamListCmd, &teamListFlags)
	teamListCmd.Flags().StringVar(&teamListSearch, "search", "", "Search team names and slugs")
	teamListCmd.Flags().BoolVar(&teamListIncludeArchived, "include-archived", false, "Include archived teams")
	addListFlags(teamEligibleOwnersCmd, &teamEligibleOwnerFlags)
	teamEligibleOwnersCmd.Flags().StringVar(&teamEligibleOwnerSearch, "search", "", "Search eligible team names and slugs")
	teamCreateCmd.Flags().StringVar(&teamCreateSlug, "slug", "", "Optional stable team slug; omitted derives it from the name")
	teamCreateCmd.Flags().StringVar(&teamCreateDescription, "description", "", "Team description")
	teamUpdateCmd.Flags().StringVar(&teamUpdateName, "name", "", "New team name")
	teamUpdateCmd.Flags().StringVar(&teamUpdateSlug, "slug", "", "New team slug")
	teamUpdateCmd.Flags().StringVar(&teamUpdateDescription, "description", "", "New description; pass an empty value to clear")
	addListFlags(teamBuildAccessCmd, &teamBuildAccessFlags)
	teamBuildAccessCmd.Flags().StringVar(&teamBuildAccessResource, "resource", "service", "Resource to list: service or bucket")
	teamBuildAccessCmd.Flags().StringVar(&teamBuildAccessSearch, "search", "", "Search available resource names")
	teamAccessCmd.AddCommand(teamWorkspaceAccessCmd, teamServiceAccessCmd, teamBucketAccessCmd, teamAppAccessCmd, teamOperationAccessCmd)
	teamWorkspaceAccessCmd.AddCommand(teamWorkspaceSetCmd, teamWorkspaceClearCmd)
	teamServiceAccessCmd.AddCommand(teamServiceGrantCmd, teamServiceRevokeCmd)
	teamBucketAccessCmd.AddCommand(teamBucketGrantCmd, teamBucketRevokeCmd)
	teamAppAccessCmd.AddCommand(teamAppGrantCmd, teamAppRevokeCmd)
	teamOperationAccessCmd.AddCommand(teamOperationGrantCmd, teamOperationRevokeCmd, teamOperationListCmd, teamOperationImpactCmd)
	addJSONOutputFlag(teamOperationGrantCmd, teamOperationRevokeCmd, teamOperationListCmd, teamOperationImpactCmd)
	teamOperationGrantCmd.Flags().StringVar(&teamOperationGrantVersionID, "service-version-id", "", "Optional service version UUID pin")
	teamOperationListCmd.Flags().StringVar(&teamOperationListTeam, "team", "", "Filter by team slug or ID")
	teamOperationListCmd.Flags().StringVar(&teamOperationListSubject, "subject", "", "Filter by subject ID")
	teamOperationListCmd.Flags().StringVar(&teamOperationListService, "service", "", "Filter by service slug or UUID")
	teamOperationListCmd.Flags().StringVar(&teamOperationListKey, "operation-key", "", "Filter by canonical stable operation key")
	teamOperationListCmd.Flags().BoolVar(&teamOperationListIncludeRevoked, "include-revoked", false, "Include revoked grants")
}
