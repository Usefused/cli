package cmd

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"strings"

	"github.com/Usefused/cli/internal/api"
	"github.com/charmbracelet/huh"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// bucketEntryOptions holds command-local options for `bucket set`, `bucket get`, and `bucket remove`.
type bucketEntryOptions struct {
	bucket     string
	entryType  string
	service    string
	location   string
	expires    string
	exportable bool
}

// bucketEntry captures one parsed `<name>[=<value>]` CLI argument before prompting or writing.
type bucketEntry struct {
	name, value string
	supplied    bool
}

var collectBucketEntryValue = promptBucketEntryValue

var bucketSetCmd = newBucketSetCommand()
var bucketGetCmd = newBucketGetCommand()
var bucketRemoveCmd = newBucketRemoveCommand()

// newBucketSetCommand constructs `fused-cli bucket set <entry-name>[=<value>]...` for secrets, env vars, certs, and service values.
func newBucketSetCommand() *cobra.Command {
	options := &bucketEntryOptions{}
	command := &cobra.Command{
		Use:   "set <entry-name>[=<value>]...",
		Short: "Set a bucket entry",
		Long: `Store one or more entries in a bucket (--bucket defaults to "default").

Use --type to choose the entry kind (default: secret):
  --type secret  Encrypted bucket secret (supports --expires-at and --exportable)
  --type env     Non-secret bucket environment variable
  --type cert    Public X.509 PEM certificate or chain

For service-scoped non-secret values (such as request headers or connection
profile bindings), pass --service <service-slug> and --location <location>:
  fused-cli bucket set X-Region=eu --service github --location header --bucket prod

Use 'fused-cli connect <service-slug>' to set provider authentication credentials.`,
		Args: cobra.MinimumNArgs(1),
		RunE: WithTelemetry("cli.bucket.set", func(cmd *cobra.Command, args []string) error {
			defer resetLocalCommandFlags(cmd)
			return runBucketSet(cmd, args, *options)
		}),
	}
	command.Flags().StringVar(&options.bucket, "bucket", "default", "Bucket name or UUID")
	command.Flags().StringVar(&options.entryType, "type", "secret", "Entry type: secret, env, cert, or value (with --service)")
	command.Flags().StringVar(&options.service, "service", "", "Target service slug or UUID for a service-scoped non-secret value (requires --location)")
	command.Flags().StringVar(&options.location, "location", "", "Value location for --service: env, body, query, header, or path")
	command.Flags().StringVar(&options.expires, "expires-at", "", "Optional RFC3339 expiry (--type secret only)")
	command.Flags().BoolVar(&options.exportable, "exportable", false, "Allow authorized callers to retrieve this secret with get or secret reveal (--type secret only)")
	addJSONOutputFlag(command)
	return command
}

// newBucketGetCommand constructs `fused-cli bucket get <entry-name>` for secrets, env vars, and PEM certificates.
func newBucketGetCommand() *cobra.Command {
	options := &bucketEntryOptions{}
	command := &cobra.Command{
		Use:   "get <entry-name>",
		Short: "Get a bucket entry",
		Long: `Retrieve one bucket entry by name (--bucket defaults to "default").

Use --type to choose the namespace (default: secret):
  --type secret  Reveal an exportable generic bucket secret (requires credentials.reveal)
  --type env     Read a non-secret bucket environment variable
  --type cert    Read a public X.509 PEM certificate`,
		Args: cobra.ExactArgs(1),
		RunE: WithTelemetry("cli.bucket.get", func(cmd *cobra.Command, args []string) error {
			defer resetLocalCommandFlags(cmd)
			return runBucketGet(cmd, args, *options)
		}),
	}
	command.Flags().StringVar(&options.bucket, "bucket", "default", "Bucket name or UUID")
	command.Flags().StringVar(&options.entryType, "type", "secret", "Entry type: secret, env, or cert")
	addJSONOutputFlag(command)
	return command
}

// newBucketRemoveCommand constructs `fused-cli bucket remove <entry-name>` for generic entries, provider credentials, and service values.
func newBucketRemoveCommand() *cobra.Command {
	options := &bucketEntryOptions{}
	command := &cobra.Command{
		Use:   "remove <entry-name>",
		Short: "Remove a bucket entry or service credential",
		Long: `Remove one entry from a bucket (--bucket defaults to "default").

Without --service, --type selects the bucket-wide namespace (default: secret):
  --type secret  Remove a generic bucket secret
  --type env     Remove a non-secret bucket environment variable
  --type cert    Remove a public PEM certificate

With --service <service-slug>:
  --type secret  Remove a provider authentication credential (default)
  --type value   Remove a service-scoped non-secret bucket value`,
		Args: cobra.ExactArgs(1),
		RunE: WithTelemetry("cli.bucket.remove", func(cmd *cobra.Command, args []string) error {
			defer resetLocalCommandFlags(cmd)
			return runBucketRemove(cmd, args, *options)
		}),
	}
	command.Flags().StringVar(&options.bucket, "bucket", "default", "Bucket name or UUID")
	command.Flags().StringVar(&options.entryType, "type", "secret", "Entry type: secret, env, cert, or value (with --service)")
	command.Flags().StringVar(&options.service, "service", "", "Target service slug or UUID to remove a provider credential (--type secret) or service value (--type value)")
	addJSONOutputFlag(command)
	return command
}

// runBucketSet validates options and writes either service-scoped values or bucket-wide secret/env/cert entries.
func runBucketSet(cmd *cobra.Command, args []string, options bucketEntryOptions) error {
	serviceSlug := strings.TrimSpace(options.service)
	location := strings.TrimSpace(options.location)
	entryType := strings.ToLower(strings.TrimSpace(options.entryType))

	// Route service-scoped non-secret values when --service is supplied.
	if serviceSlug != "" {
		return runBucketSetServiceValues(cmd, args, options, serviceSlug, location, entryType)
	}
	// --location applies only to service-scoped values.
	if location != "" {
		return fmt.Errorf("--location requires --service")
	}
	// --type value is valid only with --service and --location.
	if entryType == "value" {
		return fmt.Errorf("--type value requires --service and --location")
	}
	// Restrict bucket-wide entries strictly to secret, env, and cert namespaces.
	if entryType != "secret" && entryType != "env" && entryType != "cert" {
		return fmt.Errorf("--type must be secret, env, cert, or value (got %q)", options.entryType)
	}
	// Secret lifecycle flags are rejected on non-secret env and cert writes.
	if entryType != "secret" && (cmd.Flags().Changed("expires-at") || options.exportable) {
		return fmt.Errorf("--expires-at and --exportable are only valid with --type secret")
	}
	// Validate every argument before resolving the bucket or opening interactive prompts.
	if err := validateBucketEntryArgs(cmd, "set", args, options); err != nil {
		return err
	}
	client, bucketID, err := bucketClientAndID(options.bucket)
	// Lookup failures must not select another bucket or create one implicitly.
	if err != nil {
		return err
	}
	return setBucketEntries(cmd, client, bucketID, bucketDisplayName(options.bucket, bucketID), entryType, args, options)
}

// runBucketSetServiceValues validates and stores one or more service-scoped non-secret bucket values.
func runBucketSetServiceValues(cmd *cobra.Command, args []string, options bucketEntryOptions, serviceSlug, location, entryType string) error {
	// Reject explicit non-value --type flags paired with --service so provider secrets stay on `connect`.
	if cmd.Flags().Changed("type") && entryType != "value" {
		// Point callers trying to store provider secrets directly to the dedicated `connect` flow.
		if entryType == "secret" {
			return fmt.Errorf("use 'fused-cli connect %s' to set provider credentials", serviceSlug)
		}
		return fmt.Errorf("--service cannot be combined with --type %s; omit --type or use --type value", entryType)
	}
	// Service-scoped values require an explicit request/binding location.
	if location == "" {
		return fmt.Errorf("--location is required with --service (for example header, query, body, path, or env)")
	}
	// Secret lifecycle flags never apply to non-secret service values.
	if cmd.Flags().Changed("expires-at") || options.exportable {
		return fmt.Errorf("--expires-at and --exportable are only valid with --type secret")
	}
	entries, err := parseServiceValueEntries(cmd, args)
	// Reject malformed or duplicate assignments locally before resolving bucket or service identity.
	if err != nil {
		return err
	}
	client, bucketID, err := bucketClientAndID(options.bucket)
	// Lookup failures must not fall back to another bucket.
	if err != nil {
		return err
	}
	serviceID, err := resolveServiceIDFromSlug(client, serviceSlug)
	// Service lookup must succeed before writing any values.
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		// Persist each non-secret service value under the exact resolved bucket and service IDs.
		if err := client.UpsertBucketValue(bucketID, serviceID, entry.name, location, entry.value); err != nil {
			return fmt.Errorf("%d entry(s) saved before value write failed: %w", len(names), err)
		}
		recordAppliedChange(cmd.Context(), cmd.CommandPath(), "bucket_value")
		names = append(names, entry.name)
	}
	return writeBucketEntryReceipt(cmd, bucketID, bucketDisplayName(options.bucket, bucketID), "value", names, "saved")
}

// parseServiceValueEntries parses `<key>=<value>` assignments for service-scoped non-secret values.
func parseServiceValueEntries(cmd *cobra.Command, args []string) ([]bucketEntry, error) {
	entries := make([]bucketEntry, 0, len(args))
	seen := make(map[string]bool, len(args))
	for _, raw := range args {
		name, value, supplied := strings.Cut(raw, "=")
		// Reject blank or leading/trailing-whitespace key names locally.
		if strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name {
			return nil, fmt.Errorf("value key name must be non-empty without leading or trailing whitespace")
		}
		// Duplicate names would silently overwrite an earlier entry in the same batch.
		if seen[name] {
			return nil, fmt.Errorf("duplicate entry name")
		}
		seen[name] = true
		entry := bucketEntry{name: name, value: value, supplied: supplied}
		// Require explicit name=value in non-interactive or JSON runs.
		if err := validateBucketEntryInput(cmd, entry); err != nil {
			return nil, err
		}
		// Prompt interactively when the value was omitted in a terminal.
		if !entry.supplied {
			prompted, err := collectBucketEntryValue("value", entry.name)
			// Cancelled prompts must stop before any value is persisted.
			if err != nil {
				return nil, err
			}
			entry.value = prompted
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// runBucketGet validates options and retrieves one secret, env, or cert entry from the selected bucket.
func runBucketGet(cmd *cobra.Command, args []string, options bucketEntryOptions) error {
	entryType := strings.ToLower(strings.TrimSpace(options.entryType))
	// Restrict reads strictly to secret, env, and cert namespaces.
	if entryType != "secret" && entryType != "env" && entryType != "cert" {
		return fmt.Errorf("--type must be secret, env, or cert (got %q)", options.entryType)
	}
	// Reject assignments or invalid entry names before contacting Engine.
	if err := validateBucketEntryNameArg("get", args); err != nil {
		return err
	}
	client, bucketID, err := bucketClientAndID(options.bucket)
	// Lookup failures must not select another bucket.
	if err != nil {
		return err
	}
	value, err := getBucketEntry(client, bucketID, entryType, args[0])
	// Retrieval errors must never print partial or synthetic values.
	if err != nil {
		return err
	}
	// JSON is explicit value output, while mutation receipts remain metadata-only.
	if wantsJSON(cmd) {
		return writeJSON(cmd, map[string]string{"name": args[0], "value": value})
	}
	_, err = fmt.Fprint(cmd.OutOrStdout(), value)
	return err
}

// runBucketRemove validates options and deletes a generic entry, provider credential, or service-scoped value.
func runBucketRemove(cmd *cobra.Command, args []string, options bucketEntryOptions) error {
	serviceSlug := strings.TrimSpace(options.service)
	entryType := strings.ToLower(strings.TrimSpace(options.entryType))

	// Service-scoped removal deletes either a provider credential (--type secret) or a service value (--type value).
	if serviceSlug != "" {
		return runBucketRemoveServiceEntry(cmd, args, options, serviceSlug, entryType)
	}
	// --type value requires a service slug to identify the service-scoped value row.
	if entryType == "value" {
		return fmt.Errorf("--type value requires --service")
	}
	// Restrict bucket-wide removals strictly to secret, env, and cert namespaces.
	if entryType != "secret" && entryType != "env" && entryType != "cert" {
		return fmt.Errorf("--type must be secret, env, cert, or value (got %q)", options.entryType)
	}
	// Reject assignments or invalid entry names before contacting Engine.
	if err := validateBucketEntryNameArg("remove", args); err != nil {
		return err
	}
	client, bucketID, err := bucketClientAndID(options.bucket)
	// Lookup failures must not redirect removal to another bucket.
	if err != nil {
		return err
	}
	// Only confirmed deletion produces a successful receipt and audit event.
	if err := removeBucketEntry(client, bucketID, entryType, args[0]); err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "bucket_"+entryType)
	return writeBucketEntryReceipt(cmd, bucketID, bucketDisplayName(options.bucket, bucketID), entryType, []string{args[0]}, "removed")
}

// runBucketRemoveServiceEntry deletes one provider credential (--type secret) or service value (--type value).
func runBucketRemoveServiceEntry(cmd *cobra.Command, args []string, options bucketEntryOptions, serviceSlug, entryType string) error {
	// Service-scoped rows live exclusively in provider credentials (secret) or service values (value).
	if entryType != "secret" && entryType != "value" {
		return fmt.Errorf("--service supports only --type secret (provider credential) or --type value (got %q)", options.entryType)
	}
	keyName := args[0]
	// Reject assignment syntax or blank key names locally before contacting Engine.
	if strings.TrimSpace(keyName) == "" || strings.TrimSpace(keyName) != keyName || strings.Contains(keyName, "=") {
		return fmt.Errorf("remove requires one key name without a value")
	}
	client, bucketID, err := bucketClientAndID(options.bucket)
	// Bucket lookup must succeed before issuing a destructive deletion.
	if err != nil {
		return err
	}
	serviceID, err := resolveServiceIDFromSlug(client, serviceSlug)
	// Service lookup must succeed before issuing a destructive deletion.
	if err != nil {
		return err
	}
	// Dispatch to the exact Engine delete route for provider credentials vs non-secret service values.
	if entryType == "secret" {
		if err := client.DeleteSecret(serviceID, keyName, bucketID); err != nil {
			return err
		}
		recordAppliedChange(cmd.Context(), cmd.CommandPath(), "secret")
		return writeBucketEntryReceipt(cmd, bucketID, bucketDisplayName(options.bucket, bucketID), "credential", []string{keyName}, "removed")
	}
	if err := client.DeleteBucketValue(bucketID, serviceID, keyName); err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "bucket_value")
	return writeBucketEntryReceipt(cmd, bucketID, bucketDisplayName(options.bucket, bucketID), "value", []string{keyName}, "removed")
}

// parseBucketEntry splits only the first equals sign so URLs, tokens, and PEM contents retain every subsequent byte.
func parseBucketEntry(argument string) (bucketEntry, error) {
	name, value, supplied := strings.Cut(argument, "=")
	// Public names use the existing bucket-reference grammar.
	if err := validateBucketSecretName(name); err != nil {
		return bucketEntry{}, err
	}
	return bucketEntry{name: name, value: value, supplied: supplied}, nil
}

// validateBucketEntryArgs rejects ambiguous input modes before any network request or partial batch mutation.
func validateBucketEntryArgs(cmd *cobra.Command, action string, args []string, options bucketEntryOptions) error {
	// Retrieval and deletion never accept values that could accidentally enter output or URLs.
	if action != "set" {
		return validateBucketEntryNameArg(action, args)
	}
	// At least one named assignment is required, even when values will be prompted.
	if len(args) == 0 {
		return fmt.Errorf("set requires at least one name[=value]")
	}
	names := make(map[string]bool)
	for _, argument := range args {
		entry, err := parseBucketEntry(argument)
		// Invalid names fail before a preceding valid assignment can be written.
		if err != nil {
			return err
		}
		// Duplicate names would conceal an unintended overwrite in the same batch.
		if names[entry.name] {
			return fmt.Errorf("duplicate entry name")
		}
		names[entry.name] = true
		// Each assignment must own exactly one input channel before the batch can proceed.
		if err := validateBucketEntryInput(cmd, entry); err != nil {
			return err
		}
	}
	_, err := parseBucketSecretExpiresAt(options.expires)
	return err
}

// validateBucketEntryNameArg requires a single public identity for reads and removals.
func validateBucketEntryNameArg(action string, args []string) error {
	// Values are meaningful only for set and must never be interpreted as a deletion target.
	if len(args) != 1 || strings.Contains(args[0], "=") {
		return fmt.Errorf("%s requires one name without a value", action)
	}
	return validateBucketSecretName(args[0])
}

// validateBucketEntryInput keeps unattended writes from waiting for terminal input.
func validateBucketEntryInput(cmd *cobra.Command, entry bucketEntry) error {
	// Omitted values require a terminal, while explicitly empty env values remain valid.
	if !entry.supplied && (nonInteractive() || wantsJSON(cmd)) {
		return fmt.Errorf("value is required; pass name=value in non-interactive mode")
	}
	return nil
}

// collectBucketEntries completes validation and prompting for the batch before the first write.
func collectBucketEntries(cmd *cobra.Command, kind string, args []string) ([]bucketEntry, error) {
	entries := make([]bucketEntry, 0, len(args))
	for _, argument := range args {
		entry, err := parseBucketEntry(argument)
		// Direct callers receive the same validation as command parsing.
		if err != nil {
			return nil, err
		}
		// Only omitted values open a prompt; explicit bytes are never reinterpreted.
		if !entry.supplied {
			entry.value, err = collectBucketEntryValue(kind, entry.name)
		}
		// A cancelled prompt or truncated input must not leave a partially written batch.
		if err != nil {
			return nil, err
		}
		// Empty environment variables are legitimate; secret and certificate material must be present.
		if kind != "env" && entry.value == "" {
			return nil, fmt.Errorf("%s value cannot be empty", kind)
		}
		// Certificates must never become an accidental private-key storage channel.
		if kind == "cert" {
			if err := validateBucketCertificate(entry.value); err != nil {
				return nil, err
			} // Validate all PEM blocks before storage.
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// setBucketEntries writes validated entries in order and reports only names, never values.
func setBucketEntries(cmd *cobra.Command, client *api.Client, bucketID, bucketName, kind string, args []string, options bucketEntryOptions) error {
	entries, err := collectBucketEntries(cmd, kind, args)
	// Collecting and validating the batch must finish before any mutation.
	if err != nil {
		return err
	}
	expires, err := parseBucketSecretExpiresAt(options.expires)
	// Invalid expiry must not silently become an unlimited lifetime.
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		// Generic secrets use encrypted storage; env and certificate values use their non-secret namespaces.
		if kind == "secret" {
			err = client.UpsertBucketSecret(bucketID, entry.name, entry.value, expires, options.exportable)
		} else {
			err = client.UpsertBucketValue(bucketID, uuid.Nil.String(), bucketEntryKey(kind, entry.name), kind, entry.value)
		}
		// Never replay a failed mutation; report confirmed progress without exposing values.
		if err != nil {
			return fmt.Errorf("%d entry(s) saved before %s write failed: %w", len(names), kind, err)
		}
		recordAppliedChange(cmd.Context(), cmd.CommandPath(), "bucket_"+kind)
		names = append(names, entry.name)
	}
	return writeBucketEntryReceipt(cmd, bucketID, bucketName, kind, names, "saved")
}

// bucketEntryKey keeps certificates separate from environment values sharing the same public name.
func bucketEntryKey(kind, name string) string {
	// Secret keys already use Engine's established generic-secret namespace.
	if kind == "secret" || kind == "cert" {
		return kind + ":" + name
	}
	return name
}

// removeBucketEntry deletes an exact bucket-scoped item without involving provider credential identities.
func removeBucketEntry(client *api.Client, bucketID, kind, name string) error {
	// Generic secrets live in the credential store; public values use the bucket-value API.
	if kind == "secret" {
		return client.DeleteSecret(uuid.Nil.String(), bucketEntryKey(kind, name), bucketID)
	}
	return client.DeleteBucketValue(bucketID, uuid.Nil.String(), bucketEntryKey(kind, name))
}

// getBucketEntry resolves an exact namespace and preserves Engine's opt-in secret reveal authorization.
func getBucketEntry(client *api.Client, bucketID, kind, name string) (string, error) {
	// Secret metadata is safe to inspect, but plaintext retrieval must go through the dedicated audited endpoint.
	if kind == "secret" {
		metadata, err := findNamedBucketSecret(client, bucketID, bucketEntryKey(kind, name))
		// A missing or denied metadata read must not attempt another bucket or provider secret.
		if err != nil {
			return "", err
		}
		return client.RevealBucketSecret(bucketID, metadata.ID)
	}
	return findNamedBucketValue(client, bucketID, kind, bucketEntryKey(kind, name))
}

// findNamedBucketSecret walks bounded metadata pages and never selects a same-name provider credential.
func findNamedBucketSecret(client *api.Client, bucketID, key string) (*api.SecretMetaResponse, error) {
	for offset := 0; ; {
		page, err := client.ListSecretMetaPage(bucketID, api.PageOptions{Limit: 100, Offset: offset})
		// A denial is not absence and must propagate without another lookup strategy.
		if err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			// Namespace and nil service identity jointly isolate generic secrets.
			if item.ServiceID == uuid.Nil.String() && item.KeyName == key && item.CredentialType == "bucket_secret" {
				return &item, nil
			}
		}
		offset += len(page.Items)
		// Only a complete inventory establishes that the requested name is missing.
		if offset >= page.Total {
			return nil, fmt.Errorf("bucket secret not found")
		}
		// Stop inconsistent pagination instead of looping forever or revealing the wrong row.
		if len(page.Items) == 0 {
			return nil, fmt.Errorf("secret metadata pagination made no progress")
		}
	}
}

// findNamedBucketValue preserves type and service isolation when resolving an environment value or certificate.
func findNamedBucketValue(client *api.Client, bucketID, kind, key string) (string, error) {
	for offset := 0; ; {
		page, err := client.ListBucketValuesPage(bucketID, api.PageOptions{Limit: 100, Offset: offset})
		// Values are never returned after a failed authorization or transport check.
		if err != nil {
			return "", err
		}
		for _, item := range page.Items {
			// Typed namespaces prevent returning service bindings or another kind's same-name value.
			if item.ServiceID == uuid.Nil.String() && item.KeyName == key && item.Location == kind {
				return item.Value, nil
			}
		}
		offset += len(page.Items)
		// A complete page sequence establishes absence without fallback.
		if offset >= page.Total {
			return "", fmt.Errorf("bucket %s not found", kind)
		}
		// An inconsistent page cannot be treated as a successful empty value.
		if len(page.Items) == 0 {
			return "", fmt.Errorf("bucket value pagination made no progress")
		}
	}
}

// promptBucketEntryValue masks secrets and offers multiline input for PEM certificates.
func promptBucketEntryValue(kind, name string) (string, error) {
	// Direct helper callers must respect automation settings too.
	if err := requireInteractive("pass name=value"); err != nil {
		return "", err
	}
	var value string
	// Certificate PEM is multiline public material; a text area preserves its block layout.
	if kind == "cert" {
		err := huh.NewText().Title("PEM certificate for " + name).Value(&value).Run()
		return value, err
	}
	input := huh.NewInput().Title(kind + " value for " + name).Value(&value)
	// Only secret material needs masked terminal echo.
	if kind == "secret" {
		input.EchoMode(huh.EchoModePassword)
	}
	err := input.Run()
	return value, err
}

// validateBucketCertificate accepts certificate chains while excluding keys and trailing non-PEM material.
func validateBucketCertificate(value string) error {
	remaining := strings.TrimSpace(value)
	// Empty PEM is not a certificate.
	if remaining == "" {
		return fmt.Errorf("a PEM certificate is required")
	}
	for remaining != "" {
		// Decode must start at the boundary rather than skipping pasted private material or prose.
		if !strings.HasPrefix(remaining, "-----BEGIN CERTIFICATE-----") {
			return fmt.Errorf("cert accepts PEM certificates only")
		}
		block, rest := pem.Decode([]byte(remaining))
		// All blocks must contain a parseable X.509 certificate.
		if block == nil || block.Type != "CERTIFICATE" {
			return fmt.Errorf("invalid PEM certificate")
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return fmt.Errorf("invalid X.509 certificate")
		} // Never echo malformed PEM contents.
		remaining = strings.TrimSpace(string(rest))
	}
	return nil
}

// writeBucketEntryReceipt keeps mutation output useful without retaining any supplied values.
func writeBucketEntryReceipt(cmd *cobra.Command, bucketID, bucketName, kind string, names []string, status string) error {
	// Fall back to the canonical UUID only when no friendly bucket label is available.
	displayBucket := strings.TrimSpace(bucketName)
	if displayBucket == "" {
		displayBucket = bucketID
	}
	// JSON receipts contain only public identities and confirmed mutation state.
	if wantsJSON(cmd) {
		return writeJSON(cmd, map[string]any{"bucket_id": bucketID, "bucket_name": displayBucket, "kind": kind, "names": names, "status": status})
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %d %s entry(s) in bucket %s.\n", status, len(names), kind, displayBucket)
	return err
}

// init mounts the flat bucket entry verbs directly on bucketCmd.
func init() {
	bucketCmd.AddCommand(bucketSetCmd, bucketGetCmd, bucketRemoveCmd)
}
