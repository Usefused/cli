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
	"github.com/spf13/cobra"
)

const (
	maxOIDCCABundleBytes   = 512 << 10
	maxOIDCStaticJWKSBytes = 256 << 10

	oidcPresetGitHubActions = "github-actions"
	oidcPresetGCP           = "gcp"
)

var grantProviderCmd = commandGroup("provider", "Manage trusted OIDC providers for zero-secret grant token minting")

var grantProviderAddCmd = &cobra.Command{
	Use:   "add <provider-name>",
	Short: "Register a trusted external OIDC provider",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.provider.add", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantProviderAdd(cmd, args[0])
	}),
}

var grantProviderListCmd = &cobra.Command{
	Use:   "list",
	Short: "List configured OIDC providers",
	Args:  cobra.NoArgs,
	RunE: WithTelemetry("cli.grant.provider.list", func(cmd *cobra.Command, _ []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantProviderList(cmd)
	}),
}

var grantProviderGetCmd = &cobra.Command{
	Use:   "get <provider-name-or-id>",
	Short: "Show details for one OIDC provider",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.provider.get", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantProviderGet(cmd, args[0])
	}),
}

var grantProviderDeleteCmd = &cobra.Command{
	Use:   "delete <provider-name-or-id>",
	Short: "Delete a configured OIDC provider",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.provider.delete", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantProviderDelete(cmd, args[0])
	}),
}

var grantProviderTestCmd = &cobra.Command{
	Use:   "test <provider-name-or-id>",
	Short: "Run an SSRF-safe JWKS verification dry-run against an OIDC provider",
	Args:  cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.provider.test", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantProviderTest(cmd, args[0])
	}),
}

// registerGrantProviderCommands wires `fused-cli grant provider` and all action-local flags under grantCmd.
func registerGrantProviderCommands() {
	grantCmd.AddCommand(grantProviderCmd)
	grantProviderCmd.AddCommand(
		grantProviderAddCmd,
		grantProviderListCmd,
		grantProviderGetCmd,
		grantProviderDeleteCmd,
		grantProviderTestCmd,
	)

	addJSONOutputFlag(
		grantProviderAddCmd,
		grantProviderListCmd,
		grantProviderGetCmd,
		grantProviderDeleteCmd,
		grantProviderTestCmd,
	)

	// Registration flags stay owned exclusively by `grant provider add`.
	grantProviderAddCmd.Flags().String("preset", "", "Built-in OIDC provider preset: github-actions or gcp")
	grantProviderAddCmd.Flags().String("issuer", "", "OIDC issuer URL (required unless --preset is specified)")
	grantProviderAddCmd.Flags().String("jwks-uri", "", "Optional explicit JWKS endpoint URL")
	grantProviderAddCmd.Flags().String("discovery-uri", "", "Optional explicit OIDC discovery document URL")
	grantProviderAddCmd.Flags().String("usage", "", "Provider usage policy: workload, actor, or both")
	grantProviderAddCmd.Flags().String("audience", "", "Optional expected JWT audience override")
	grantProviderAddCmd.Flags().StringSlice("alg", nil, "Allowed asymmetric JWS algorithms (for example RS256, ES256, EdDSA)")
	grantProviderAddCmd.Flags().String("network-policy", "", "SSRF egress policy: public_only, pinned_ca_private, or static_jwks")
	grantProviderAddCmd.Flags().String("ca-bundle-file", "", "Path to PEM-encoded root CA bundle file (required for pinned_ca_private)")
	grantProviderAddCmd.Flags().String("static-jwks-file", "", "Path to static JWKS JSON file (required for static_jwks)")
}

// runGrantProviderAdd validates flags, applies optional presets, submits POST /v1/oidc-providers, and records an audit event.
func runGrantProviderAdd(cmd *cobra.Command, rawName string) error {
	req, err := buildGrantProviderAddRequest(cmd, rawName)
	// Reject invalid presets, URLs, forbidden algorithms, or unreadable bundle files before contacting Engine.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Registering an OIDC provider requires an authenticated control-plane client.
	if err != nil {
		return err
	}
	provider, err := client.CreateOIDCProvider(cmd.Context(), req)
	// Failed creation must never record an applied-change audit event.
	if err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "oidc_provider")
	// Structured JSON output returns the full OIDCProvider record for automation.
	if wantsJSON(cmd) {
		return writeJSON(cmd, provider)
	}
	return writeOIDCProviderDetail(cmd.OutOrStdout(), provider)
}

// buildGrantProviderAddRequest parses and validates all `grant provider add` flags, preset defaults, and bundle files fail-closed.
func buildGrantProviderAddRequest(cmd *cobra.Command, rawName string) (api.OIDCProviderCreateRequest, error) {
	name, err := parseSafeIdentifierArg("provider-name", rawName)
	// Reject blank, whitespace, or path-unsafe provider names locally.
	if err != nil {
		return api.OIDCProviderCreateRequest{}, err
	}
	presetIssuer, presetUsage, err := resolveOIDCProviderPreset(cmd)
	// Reject unknown or blank --preset values locally before reading remaining flags.
	if err != nil {
		return api.OIDCProviderCreateRequest{}, err
	}
	issuer, err := resolveOIDCProviderIssuer(cmd, presetIssuer)
	// Every OIDC provider requires an explicit issuer URL (from --issuer or --preset).
	if err != nil {
		return api.OIDCProviderCreateRequest{}, err
	}
	jwksURI, err := parseOptionalNonEmptyStringFlag(cmd, "jwks-uri")
	// Reject explicit blank --jwks-uri values fail-closed.
	if err != nil {
		return api.OIDCProviderCreateRequest{}, err
	}
	discoveryURI, err := parseOptionalNonEmptyStringFlag(cmd, "discovery-uri")
	// Reject explicit blank --discovery-uri values fail-closed.
	if err != nil {
		return api.OIDCProviderCreateRequest{}, err
	}
	usage, err := parseOptionalOIDCUsageFlag(cmd)
	// Reject invalid explicit usage policies before dialing Engine.
	if err != nil {
		return api.OIDCProviderCreateRequest{}, err
	}
	// Apply preset usage default when the caller did not pass an explicit --usage override.
	if usage == "" {
		usage = presetUsage
	}
	audience, err := parseOptionalNonEmptyStringFlag(cmd, "audience")
	// Reject explicit blank --audience values fail-closed.
	if err != nil {
		return api.OIDCProviderCreateRequest{}, err
	}
	algs, err := parseOptionalOIDCAlgsFlag(cmd)
	// Enforce asymmetric-only algorithms locally so alg=none and HS* never leave the CLI.
	if err != nil {
		return api.OIDCProviderCreateRequest{}, err
	}
	networkPolicy, err := parseOptionalOIDCNetworkPolicyFlag(cmd)
	// Reject unrecognized network policies before reading files or contacting Engine.
	if err != nil {
		return api.OIDCProviderCreateRequest{}, err
	}
	caBundlePEM, staticJWKS, err := readOIDCProviderBundleFiles(cmd, networkPolicy)
	// Enforce network-policy file requirements and bounded file reading fail-closed.
	if err != nil {
		return api.OIDCProviderCreateRequest{}, err
	}

	return api.OIDCProviderCreateRequest{
		Name:             name,
		Issuer:           issuer,
		JWKSURI:          jwksURI,
		DiscoveryURI:     discoveryURI,
		Usage:            usage,
		ExpectedAudience: audience,
		AllowedAlgs:      algs,
		NetworkPolicy:    networkPolicy,
		CABundlePEM:      caBundlePEM,
		StaticJWKS:       staticJWKS,
	}, nil
}

// resolveOIDCProviderPreset resolves `--preset github-actions|gcp` into canonical issuer and usage defaults.
func resolveOIDCProviderPreset(cmd *cobra.Command) (string, string, error) {
	// Return empty defaults when no --preset flag was provided.
	if !cmd.Flags().Changed("preset") {
		return "", "", nil
	}
	raw, err := parseRequiredNonEmptyStringFlag(cmd, "preset")
	// Reject explicit blank --preset strings fail-closed.
	if err != nil {
		return "", "", err
	}
	// Map strictly supported first-party cloud/CI workload identity presets.
	switch strings.ToLower(raw) {
	case oidcPresetGitHubActions:
		return "https://token.actions.githubusercontent.com", "workload", nil
	case oidcPresetGCP:
		return "https://accounts.google.com", "workload", nil
	default:
		return "", "", fmt.Errorf("unsupported --preset %q: choose %s or %s", raw, oidcPresetGitHubActions, oidcPresetGCP)
	}
}

// resolveOIDCProviderIssuer prefers explicit --issuer and falls back to presetIssuer when supplied.
func resolveOIDCProviderIssuer(cmd *cobra.Command, presetIssuer string) (string, error) {
	// Explicit --issuer must be non-empty even when paired with --preset.
	if cmd.Flags().Changed("issuer") {
		return parseRequiredNonEmptyStringFlag(cmd, "issuer")
	}
	// Accept preset-derived issuer when --issuer was omitted.
	if presetIssuer != "" {
		return presetIssuer, nil
	}
	return "", errors.New("--issuer is required (or specify --preset github-actions|gcp)")
}

// readOIDCProviderBundleFiles loads optional --ca-bundle-file and --static-jwks-file inputs
// and enforces network-policy prerequisites locally.
func readOIDCProviderBundleFiles(cmd *cobra.Command, networkPolicy string) (string, json.RawMessage, error) {
	var caBundlePEM string
	// Read the PEM CA bundle only when --ca-bundle-file was explicitly provided.
	if cmd.Flags().Changed("ca-bundle-file") {
		path, err := parseRequiredNonEmptyStringFlag(cmd, "ca-bundle-file")
		// Reject blank file paths explicitly.
		if err != nil {
			return "", nil, err
		}
		data, err := readBoundedTextFile("ca-bundle-file", path, maxOIDCCABundleBytes)
		// Surface unreadable, empty, or oversized CA bundle files locally.
		if err != nil {
			return "", nil, err
		}
		caBundlePEM = data
	}

	var staticJWKS json.RawMessage
	// Read and validate the static JWKS JSON object only when --static-jwks-file was explicitly provided.
	if cmd.Flags().Changed("static-jwks-file") {
		path, err := parseRequiredNonEmptyStringFlag(cmd, "static-jwks-file")
		// Reject blank file paths explicitly.
		if err != nil {
			return "", nil, err
		}
		rawText, err := readBoundedTextFile("static-jwks-file", path, maxOIDCStaticJWKSBytes)
		// Surface unreadable, empty, or oversized static JWKS files locally.
		if err != nil {
			return "", nil, err
		}
		validJWKS, err := api.ValidateOIDCStaticJWKS([]byte(rawText))
		// Reject malformed or non-object JWKS JSON before contacting Engine.
		if err != nil {
			return "", nil, fmt.Errorf("--static-jwks-file: %w", err)
		}
		staticJWKS = validJWKS
	}

	// Private pinned-CA mode requires an explicit CA bundle to establish TLS trust without ambient roots.
	if networkPolicy == "pinned_ca_private" && caBundlePEM == "" {
		return "", nil, errors.New("--ca-bundle-file is required when --network-policy is pinned_ca_private")
	}
	// Static-JWKS air-gapped mode requires an explicit static JWKS JSON file.
	if networkPolicy == "static_jwks" && len(staticJWKS) == 0 {
		return "", nil, errors.New("--static-jwks-file is required when --network-policy is static_jwks")
	}
	return caBundlePEM, staticJWKS, nil
}

// runGrantProviderList queries GET /v1/oidc-providers and prints a JSON array or human table.
func runGrantProviderList(cmd *cobra.Command) error {
	client, err := getAPIClient()
	// Listing OIDC providers requires control-plane authentication.
	if err != nil {
		return err
	}
	providers, err := client.ListOIDCProviders(cmd.Context())
	// Do not render an empty table when Engine rejected the request.
	if err != nil {
		return err
	}
	// Structured output emits a JSON array (never null) for automation callers.
	if wantsJSON(cmd) {
		return writeJSON(cmd, providers)
	}
	return writeOIDCProviderTable(cmd.OutOrStdout(), providers)
}

// runGrantProviderGet inspects one OIDC provider via GET /v1/oidc-providers/{id}.
func runGrantProviderGet(cmd *cobra.Command, rawRef string) error {
	providerRef, err := parseSafePathRefArg("provider-name-or-id", rawRef)
	// Reject blank, nil-UUID, or path-unsafe provider references locally.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Inspecting an OIDC provider requires control-plane authentication.
	if err != nil {
		return err
	}
	provider, err := client.GetOIDCProvider(cmd.Context(), providerRef)
	// Propagate lookup and authorization failures directly.
	if err != nil {
		return err
	}
	// Structured output emits the full OIDCProvider record.
	if wantsJSON(cmd) {
		return writeJSON(cmd, provider)
	}
	return writeOIDCProviderDetail(cmd.OutOrStdout(), provider)
}

// runGrantProviderDelete removes one OIDC provider via DELETE /v1/oidc-providers/{id}.
func runGrantProviderDelete(cmd *cobra.Command, rawRef string) error {
	providerRef, err := parseSafePathRefArg("provider-name-or-id", rawRef)
	// Reject blank, nil-UUID, or path-unsafe provider references locally before deleting.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Deleting an OIDC provider requires control-plane authentication.
	if err != nil {
		return err
	}
	// Failed deletion must never record an applied-change audit event.
	if err := client.DeleteOIDCProvider(cmd.Context(), providerRef); err != nil {
		return err
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "oidc_provider")
	// Structured output returns a stable deletion receipt for automation callers.
	if wantsJSON(cmd) {
		return writeJSON(cmd, map[string]string{"id": providerRef, "status": "deleted"})
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "OIDC provider %s deleted.\n", providerRef)
	return err
}

// runGrantProviderTest executes POST /v1/oidc-providers/{id}/test to verify JWKS reachability and keys.
func runGrantProviderTest(cmd *cobra.Command, rawRef string) error {
	providerRef, err := parseSafePathRefArg("provider-name-or-id", rawRef)
	// Reject blank, nil-UUID, or path-unsafe provider references locally.
	if err != nil {
		return err
	}
	client, err := getAPIClient()
	// Running a provider JWKS dry-run requires control-plane authentication.
	if err != nil {
		return err
	}
	result, err := client.TestOIDCProvider(cmd.Context(), providerRef)
	// Propagate SSRF rejections, JWKS fetch errors, and authorization denials directly.
	if err != nil {
		return err
	}
	// Structured output emits the exact OIDCProviderTestResult document.
	if wantsJSON(cmd) {
		return writeJSON(cmd, result)
	}
	return writeOIDCProviderTestHuman(cmd.OutOrStdout(), result)
}

// parseOptionalOIDCUsageFlag validates --usage against {workload, actor, both} when explicitly set.
func parseOptionalOIDCUsageFlag(cmd *cobra.Command) (string, error) {
	// Return empty when omitted so Engine or preset applies its default usage policy.
	if !cmd.Flags().Changed("usage") {
		return "", nil
	}
	raw, err := cmd.Flags().GetString("usage")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return "", err
	}
	return api.ValidateOIDCUsage(raw)
}

// parseOptionalOIDCNetworkPolicyFlag validates --network-policy when explicitly set.
func parseOptionalOIDCNetworkPolicyFlag(cmd *cobra.Command) (string, error) {
	// Return empty when omitted so Engine applies its public_only default.
	if !cmd.Flags().Changed("network-policy") {
		return "", nil
	}
	raw, err := cmd.Flags().GetString("network-policy")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return "", err
	}
	return api.ValidateOIDCNetworkPolicy(raw)
}

// parseOptionalOIDCAlgsFlag parses --alg and enforces asymmetric-only JWS algorithms fail-closed.
func parseOptionalOIDCAlgsFlag(cmd *cobra.Command) ([]string, error) {
	// Return nil when omitted so Engine applies its default asymmetric allowlist.
	if !cmd.Flags().Changed("alg") {
		return nil, nil
	}
	values, err := parseTrimmedStringSliceFlag(cmd, "alg")
	// Reject blank entries before validating individual JWS algorithm identifiers.
	if err != nil {
		return nil, err
	}
	return api.ValidateOIDCAllowedAlgs(values)
}

// writeOIDCProviderTable renders a concise tabwriter table for `grant provider list`.
func writeOIDCProviderTable(out io.Writer, providers []api.OIDCProvider) error {
	writer := tabwriter.NewWriter(out, 0, 8, 2, ' ', 0)
	fmt.Fprintln(writer, "ID\tNAME\tUSAGE\tNETWORK_POLICY\tENABLED\tISSUER")
	for _, provider := range providers {
		fmt.Fprintf(
			writer,
			"%s\t%s\t%s\t%s\t%t\t%s\n",
			provider.ID,
			provider.Name,
			provider.Usage,
			provider.NetworkPolicy,
			provider.Enabled,
			provider.Issuer,
		)
	}
	return writer.Flush()
}

// writeOIDCProviderDetail renders detailed metadata for one OIDCProvider without exposing secrets.
func writeOIDCProviderDetail(out io.Writer, provider *api.OIDCProvider) error {
	fmt.Fprintf(out, "id:\t%s\n", provider.ID)
	fmt.Fprintf(out, "name:\t%s\n", provider.Name)
	fmt.Fprintf(out, "issuer:\t%s\n", provider.Issuer)
	// Show explicit jwks_uri only when populated on the provider record.
	if strings.TrimSpace(provider.JWKSURI) != "" {
		fmt.Fprintf(out, "jwks_uri:\t%s\n", provider.JWKSURI)
	}
	// Show explicit discovery_uri only when populated on the provider record.
	if strings.TrimSpace(provider.DiscoveryURI) != "" {
		fmt.Fprintf(out, "discovery_uri:\t%s\n", provider.DiscoveryURI)
	}
	fmt.Fprintf(out, "usage:\t%s\n", provider.Usage)
	fmt.Fprintf(out, "expected_audience:\t%s\n", provider.ExpectedAudience)
	fmt.Fprintf(out, "allowed_algs:\t%s\n", strings.Join(provider.AllowedAlgs, ","))
	fmt.Fprintf(out, "network_policy:\t%s\n", provider.NetworkPolicy)
	fmt.Fprintf(out, "enabled:\t%t\n", provider.Enabled)
	fmt.Fprintf(out, "created_at:\t%s\n", provider.CreatedAt.UTC().Format(time.RFC3339))
	_, err := fmt.Fprintf(out, "updated_at:\t%s\n", provider.UpdatedAt.UTC().Format(time.RFC3339))
	return err
}

// writeOIDCProviderTestHuman renders human-readable JWKS dry-run output for `grant provider test`.
func writeOIDCProviderTestHuman(out io.Writer, result *api.OIDCProviderTestResult) error {
	fmt.Fprintf(out, "ok:\t%t\n", result.OK)
	fmt.Fprintf(out, "key_count:\t%d\n", result.KeyCount)
	kids := "-"
	// Join discovered key IDs when at least one signing key was returned.
	if len(result.Kids) > 0 {
		kids = strings.Join(result.Kids, ",")
	}
	_, err := fmt.Fprintf(out, "kids:\t%s\n", kids)
	return err
}
