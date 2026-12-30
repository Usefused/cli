package cmd

import (
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	cliapi "github.com/Usefused/cli/internal/api"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var bucketCmd = &cobra.Command{
	Use:   "bucket",
	Short: "Manage workspace buckets",
	Args:  cobra.NoArgs,
	RunE:  requireSubcommand,
}

var bucketListFlags listFlags
var bucketShowFlags listFlags
var bucketShowServices bool
var bucketShowConnections bool
var bucketShowSecrets bool
var bucketShowValues bool
var bucketShowConnectionServices []string
var bucketShowConnectionUser string

var bucketInitCmd = newBucketCommand("init <bucket-name>", "Create a bucket", "cli.bucket.init", runBucketInit)
var bucketDeleteCmd = newBucketCommand("delete <bucket-name>", "Delete a bucket", "cli.bucket.delete", runBucketDelete)

var bucketListCmd = &cobra.Command{
	Use:   "list",
	Short: "List buckets",
	Args:  cobra.NoArgs,
	RunE: WithTelemetry("cli.bucket.list", func(cmd *cobra.Command, _ []string) error {
		defer resetLocalCommandFlags(cmd)
		return runBucketList(cmd)
	}),
}

var bucketShowCmd = &cobra.Command{
	Use:   "show <bucket-name-or-id>",
	Short: "Show a bucket, or list its services, connections, secrets, or values",
	Long: `Show metadata counts for a bucket, or pass one view flag to inspect its contents:

  --services     List services represented in the bucket
  --connections  List connected users in the bucket (supports --service and --user)
  --secrets      List secret and credential metadata in the bucket (never values)
  --values       List non-secret values in the bucket`,
	Args: cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.bucket.show", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runBucketShow(cmd, args[0])
	}),
}

// newBucketCommand builds a single-argument bucket lifecycle command with telemetry and local flag resets.
func newBucketCommand(use, short, spanName string, run func(*cobra.Command, string) error) *cobra.Command {
	return &cobra.Command{
		Use: use, Short: short, Args: cobra.ExactArgs(1),
		RunE: WithTelemetry(spanName, func(cmd *cobra.Command, args []string) error {
			defer resetLocalCommandFlags(cmd)
			return run(cmd, args[0])
		}),
	}
}

// runBucketInit creates one workspace credential bucket directly on Engine and records an audit event.
func runBucketInit(cmd *cobra.Command, name string) error {
	client, err := getAPIClient()
	// Bucket creation requires valid Engine credentials.
	if err != nil {
		return err
	}
	err = client.CreateBucket(name)
	// Failed creation must never emit an applied-change audit event.
	if err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "bucket")
	fmt.Fprintf(cmd.OutOrStdout(), "Bucket %q created.\n", name)
	return nil
}

// runBucketList fetches one paginated page of visible workspace buckets from Engine GraphQL.
func runBucketList(cmd *cobra.Command) error {
	client, err := getAPIClient()
	// Listing buckets requires valid Engine credentials.
	if err != nil {
		return err
	}
	page, err := client.ListBucketSummariesPage(bucketListFlags.pageOptions())
	// Do not render an empty table when Engine rejected the query.
	if err != nil {
		return err
	}
	// Preserve structured pagination envelopes for automation callers.
	if wantsJSON(cmd) {
		return writeJSONPage(cmd, page.Items, page.Total, bucketListFlags)
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tID\tSECRETS\tVALUES")
	for _, b := range page.Items {
		defStr := ""
		// Mark the workspace's default bucket inline so operators recognize it immediately.
		if b.IsDefault {
			defStr = " (default)"
		}
		fmt.Fprintf(w, "%s%s\t%s\t%d\t%d\n", b.Name, defStr, b.ID, b.SecretCount, b.ValueCount)
	}
	w.Flush()
	printPageSummary(cmd.OutOrStdout(), page.Total, bucketListFlags)
	return nil
}

// runBucketDelete permanently deletes a named workspace bucket and records an audit event on success.
func runBucketDelete(cmd *cobra.Command, name string) error {
	client, err := getAPIClient()
	// Deleting a bucket requires valid Engine credentials.
	if err != nil {
		return err
	}
	err = client.DeleteBucket(name)
	// Failed deletion must never emit an applied-change audit event.
	if err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "bucket")
	fmt.Fprintf(cmd.OutOrStdout(), "Bucket %q deleted.\n", name)
	return nil
}

// runBucketShow validates view-flag combinations and dispatches to summary, services, connections, secrets, or values.
func runBucketShow(cmd *cobra.Command, nameOrID string) error {
	viewCount := 0
	// Count active view flags so mutually exclusive inspection modes fail closed locally.
	for _, active := range []bool{bucketShowServices, bucketShowConnections, bucketShowSecrets, bucketShowValues} {
		if active {
			viewCount++
		}
	}
	// Reject multiple view flags rather than picking one arbitrarily.
	if viewCount > 1 {
		return fmt.Errorf("pass at most one of --services, --connections, --secrets, or --values")
	}
	// Connection filter flags apply exclusively to --connections.
	if !bucketShowConnections && (cmd.Flags().Changed("service") || cmd.Flags().Changed("user")) {
		return fmt.Errorf("--service and --user require --connections")
	}
	// Pagination flags apply only to paginated collection views, not the singleton bucket summary.
	if viewCount == 0 && (cmd.Flags().Changed("limit") || cmd.Flags().Changed("offset")) {
		return fmt.Errorf("--limit and --offset require one of --services, --connections, --secrets, or --values")
	}

	// Route strictly to the selected read-only bucket view.
	switch {
	case bucketShowServices:
		return runBucketServices(cmd, nameOrID)
	case bucketShowConnections:
		return runBucketConnections(cmd, nameOrID)
	case bucketShowSecrets:
		return runBucketSecrets(cmd, nameOrID)
	case bucketShowValues:
		return runBucketValues(cmd, nameOrID)
	default:
		return runBucketSummary(cmd, nameOrID)
	}
}

// runBucketSummary renders singleton metadata and entry counts for one bucket.
func runBucketSummary(cmd *cobra.Command, nameOrID string) error {
	client, bucketID, err := bucketClientAndID(nameOrID)
	// Exact bucket resolution must succeed before reading summary metadata.
	if err != nil {
		return err
	}
	bucket, err := client.GetBucketSummary(bucketID)
	// Propagate authorization or lookup errors directly.
	if err != nil {
		return err
	}
	// Emit the structured bucket summary object for automation callers.
	if wantsJSON(cmd) {
		return writeJSON(cmd, bucket)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "name:\t%s\nid:\t%s\nsecrets:\t%d\nvalues:\t%d\ncreated_at:\t%s\n", bucket.Name, bucket.ID, bucket.SecretCount, bucket.ValueCount, bucket.CreatedAt)
	return nil
}

// runBucketServices lists per-service credential, value, OAuth app, and connected-user counts in one bucket.
func runBucketServices(cmd *cobra.Command, nameOrID string) error {
	client, bucketID, err := bucketClientAndID(nameOrID)
	// Exact bucket resolution must succeed before querying service summaries.
	if err != nil {
		return err
	}
	page, err := client.ListBucketServicePage(bucketID, bucketShowFlags.pageOptions())
	// Do not render an empty table when Engine rejected the query.
	if err != nil {
		return err
	}
	// Preserve structured pagination envelopes for automation callers.
	if wantsJSON(cmd) {
		return writeJSONPage(cmd, page.Items, page.Total, bucketShowFlags)
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "SERVICE_NAME\tSERVICE_ID\tSECRETS\tVALUES\tOAUTH_APPS\tUSERS")
	for _, service := range page.Items {
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%d\n", service.ServiceName, service.ServiceID, service.SecretCount, service.ValueCount, service.ApplicationCredentialCount, service.ConnectedUserCount)
	}
	w.Flush()
	printPageSummary(cmd.OutOrStdout(), page.Total, bucketShowFlags)
	return nil
}

// runBucketSecrets lists secret and credential metadata without retrieving plaintext credential values.
func runBucketSecrets(cmd *cobra.Command, nameOrID string) error {
	client, bucketID, err := bucketClientAndID(nameOrID)
	// Exact bucket resolution must succeed before querying secret metadata.
	if err != nil {
		return err
	}
	page, err := client.ListSecretMetaPage(bucketID, bucketShowFlags.pageOptions())
	// Do not render an empty table when Engine rejected the query.
	if err != nil {
		return err
	}
	// Preserve structured pagination envelopes for automation callers.
	if wantsJSON(cmd) {
		return writeJSONPage(cmd, page.Items, page.Total, bucketShowFlags)
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSERVICE_ID\tKEY_NAME\tTYPE\tEXPORTABLE\tEXPIRES")
	for _, secret := range page.Items {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%t\t%s\n", secret.ID, secret.ServiceID, secret.KeyName, secret.CredentialType, secret.Exportable, formatOptionalTime(secret.ExpiresAt))
	}
	w.Flush()
	printPageSummary(cmd.OutOrStdout(), page.Total, bucketShowFlags)
	return nil
}

// runBucketValues lists non-secret values stored in one bucket without retrieving encrypted secrets.
func runBucketValues(cmd *cobra.Command, nameOrID string) error {
	client, bucketID, err := bucketClientAndID(nameOrID)
	// Exact bucket resolution must succeed before querying non-secret values.
	if err != nil {
		return err
	}
	page, err := client.ListBucketValuesPage(bucketID, bucketShowFlags.pageOptions())
	// Do not render an empty table when Engine rejected the query.
	if err != nil {
		return err
	}
	// Preserve structured pagination envelopes for automation callers.
	if wantsJSON(cmd) {
		return writeJSONPage(cmd, page.Items, page.Total, bucketShowFlags)
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "SERVICE_ID\tKEY_NAME\tLOCATION")
	for _, value := range page.Items {
		fmt.Fprintf(w, "%s\t%s\t%s\n", value.ServiceID, value.KeyName, value.Location)
	}
	w.Flush()
	printPageSummary(cmd.OutOrStdout(), page.Total, bucketShowFlags)
	return nil
}

// runBucketConnections renders safe connection and managed-refresh state for
// one bucket while leaving all token material inside Engine storage.
func runBucketConnections(cmd *cobra.Command, nameOrID string) error {
	client, bucketID, err := bucketClientAndID(nameOrID)
	// Exact bucket resolution must succeed before resolving service selectors or listing connections.
	if err != nil {
		return err
	}
	serviceIDs, serviceVersionIDs, err := resolveConnectionServiceSelectors(client, bucketShowConnectionServices)
	// A malformed or unresolved selector must fail before Engine receives a potentially broader filter.
	if err != nil {
		return err
	}
	page, err := client.ListAuthConnectionPage(bucketID, serviceIDs, serviceVersionIDs, bucketShowConnectionUser, bucketShowFlags.pageOptions())
	// Engine owns union filtering and pagination so limits apply across all requested services together.
	if err != nil {
		return err
	}
	// Preserve structured pagination envelopes for automation callers.
	if wantsJSON(cmd) {
		return writeJSONPage(cmd, page.Items, page.Total, bucketShowFlags)
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "USER_REF\tSERVICE_ID\tSERVICE_VERSION_ID\tAUTH_TYPE\tAUTH_NAME\tREFRESH_STATE\tLAST_REFRESHED\tNEXT_RETRY\tLAST_FAILURE\tTRACE_ID\tID")
	for _, conn := range page.Items {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			conn.EndUserRef, conn.ServiceID, conn.ServiceVersionID, conn.AuthType, conn.AuthName,
			conn.RefreshState, conn.LastRefreshedAt, conn.RefreshRetryNotBefore,
			conn.LastFailureCode, conn.LastFailureTraceID, conn.ID)
	}
	w.Flush()
	printPageSummary(cmd.OutOrStdout(), page.Total, bucketShowFlags)
	return nil
}

// bucketClientAndID resolves a bucket name or UUID to a canonical bucket ID without implicit creation.
func bucketClientAndID(nameOrID string) (*cliapi.Client, string, error) {
	client, err := getAPIClient()
	// Missing credentials fail before attempting bucket resolution.
	if err != nil {
		return nil, "", err
	}
	reference := strings.TrimSpace(nameOrID)
	bucketID := reference
	// Resolve friendly bucket names via Engine while passing canonical UUIDs through directly.
	if _, parseErr := uuid.Parse(reference); parseErr != nil {
		bucketID, err = client.ResolveBucketReference(reference)
	}
	// Propagate unresolved bucket errors fail-closed without creating a bucket implicitly.
	if err != nil {
		return nil, "", err
	}
	return client, bucketID, nil
}

// bucketDisplayName preserves the caller's validated bucket name for receipts and falls back to the UUID when an ID was supplied.
func bucketDisplayName(reference, bucketID string) string {
	trimmed := strings.TrimSpace(reference)
	// A validated non-UUID reference is already the bucket's human-readable name without requiring extra bucket.read queries.
	if trimmed != "" {
		if _, err := uuid.Parse(trimmed); err != nil {
			return trimmed
		}
	}
	return bucketID
}

// resolveExplicitBucketID resolves a bucket name or UUID using the active Engine client.
func resolveExplicitBucketID(value string) (string, error) {
	reference := strings.TrimSpace(value)
	// Direct UUIDs require no extra GraphQL round-trip.
	if _, err := uuid.Parse(reference); err == nil {
		return reference, nil
	}
	client, err := getAPIClient()
	// Missing credentials fail before attempting name resolution.
	if err != nil {
		return "", err
	}
	return client.ResolveBucketReference(reference)
}

// resolveConnectionServiceSelectors turns CLI references into disjoint whole-service and exact-version ID filters.
func resolveConnectionServiceSelectors(client *cliapi.Client, values []string) ([]string, []string, error) {
	selectors, err := parseScaffoldServices(values, false)
	// Reject malformed input before any partial Registry resolution can influence the query.
	if err != nil {
		return nil, nil, err
	}
	serviceIDs := make([]string, 0, len(selectors))
	serviceVersionIDs := make([]string, 0, len(selectors))
	wholeServices := make(map[string]bool, len(selectors))
	seenVersionIDs := make(map[string]bool, len(selectors))
	versionServices := make(map[string]string, len(selectors))
	serviceIDsByName := make(map[string]string, len(selectors))
	versionsByService := make(map[string][]cliapi.ServiceVersion, len(selectors))
	for _, selector := range selectors {
		serviceID, cached := serviceIDsByName[selector.name]
		// Resolve stable service identity once when repeated exact versions share a service reference.
		if !cached {
			serviceID, err = resolveServiceIDFromSlug(client, selector.name)
			// Every named service must resolve so a typo cannot silently narrow a multi-service result.
			if err != nil {
				return nil, nil, err
			}
			serviceIDsByName[selector.name] = serviceID
		}
		// Omitting a version intentionally selects every connection version for this service.
		if selector.version == "" {
			// Repeated whole-service selectors contribute one stable query argument.
			if !wholeServices[serviceID] {
				wholeServices[serviceID] = true
				serviceIDs = append(serviceIDs, serviceID)
			}
			continue
		}
		versions, cached := versionsByService[selector.name]
		// Resolve the immutable version identity once per service even when several exact versions were requested.
		if !cached {
			versions, err = client.ServiceVersions(selector.name)
			// Version lookup failures must not degrade an exact selector into a whole-service match.
			if err != nil {
				return nil, nil, err
			}
			versionsByService[selector.name] = versions
		}
		versionID := ""
		for _, version := range versions {
			// Version names are exact immutable selectors; fuzzy or latest-version matching would make scripts drift.
			if version.Name == selector.version {
				versionID = version.ID
				break
			}
		}
		// A missing immutable identity means the requested service version cannot be filtered safely.
		if versionID == "" {
			return nil, nil, fmt.Errorf("service %s version %s not found", selector.name, selector.version)
		}
		// Repeated selectors are accepted but only one version ID is sent to Engine.
		if !seenVersionIDs[versionID] {
			seenVersionIDs[versionID] = true
			versionServices[versionID] = serviceID
			serviceVersionIDs = append(serviceVersionIDs, versionID)
		}
	}
	filteredVersionIDs := serviceVersionIDs[:0]
	for _, versionID := range serviceVersionIDs {
		// A whole-service selector subsumes every exact version selected for the same service.
		if wholeServices[versionServices[versionID]] {
			continue
		}
		filteredVersionIDs = append(filteredVersionIDs, versionID)
	}
	return serviceIDs, filteredVersionIDs, nil
}

// formatOptionalTime keeps absent timestamps readable in inventory output.
func formatOptionalTime(value *time.Time) string {
	// Show "never" when an entry has no configured expiry timestamp.
	if value == nil {
		return "never"
	}
	return value.Format(time.RFC3339)
}

// init registers the consolidated bucket lifecycle and inspection commands.
func init() {
	RootCmd.AddCommand(bucketCmd)
	bucketCmd.AddCommand(bucketInitCmd, bucketDeleteCmd, bucketListCmd, bucketShowCmd)
	addJSONOutputFlag(bucketListCmd, bucketShowCmd)
	addListFlags(bucketListCmd, &bucketListFlags)
	addListFlags(bucketShowCmd, &bucketShowFlags)
	bucketShowCmd.Flags().BoolVar(&bucketShowServices, "services", false, "List services represented in the bucket")
	bucketShowCmd.Flags().BoolVar(&bucketShowConnections, "connections", false, "List connected users in the bucket")
	bucketShowCmd.Flags().BoolVar(&bucketShowSecrets, "secrets", false, "List secret and credential metadata in the bucket (never values)")
	bucketShowCmd.Flags().BoolVar(&bucketShowValues, "values", false, "List non-secret values in the bucket")
	bucketShowCmd.Flags().StringSliceVar(&bucketShowConnectionServices, "service", nil, "Service filter for --connections as <service>[@<version>]; comma-separated or repeatable")
	bucketShowCmd.Flags().StringVar(&bucketShowConnectionUser, "user", "", "End-user reference filter for --connections")
}
