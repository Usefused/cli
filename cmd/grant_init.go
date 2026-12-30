package cmd

import (
	"fmt"
	"strings"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

const (
	defaultGrantInitBucket  = "default"
	defaultGrantInitAllowOp = "example-service:listItems"
	maxGrantInitNameLength  = 128
)

// grantInitSpec holds validated local parameters used to render a starter Execution Grant module.
type grantInitSpec struct {
	name               string
	bucket             string
	allow              []string
	usesDefaultAllow   bool
	ownerTeam          string
	allowStaticTokens  bool
	allowDeveloperMint bool
	canDelegate        bool
}

// grantInitCmd is the canonical `fused-cli grant init <grant-name>` command attached onto grantCmd.
var grantInitCmd = newGrantInitCommand()

// newGrantInitCommand builds the create-only `grant init <grant-name>` TypeScript scaffolder.
func newGrantInitCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "init <grant-name>",
		Short: "Initialize a TypeScript Execution Grant",
		Long: `Create an Execution Grant at fused/grants/<grant-name>.ts.

Execution Grants declare allowed operations, credential buckets, optional team
ownership, and trusted OIDC workloads without storing credentials, so they are
safe to commit to Git. Plan and apply with 'fused-cli grant plan' and
'fused-cli grant apply', then mint short-lived local dev JWTs with
'fused-cli grant mint <grant-name>'.`,
		Args: cobra.ExactArgs(1),
		RunE: WithTelemetry("cli.grant.init", func(cmd *cobra.Command, args []string) error {
			defer resetLocalCommandFlags(cmd)
			return runGrantInit(cmd, args[0])
		}),
	}
	command.Flags().String("bucket", defaultGrantInitBucket, "Default credential bucket slug or UUID")
	command.Flags().StringSlice("allow", nil, "Flat-catalog operations to allow (for example acme-billing:getInvoice; repeatable or comma-separated)")
	command.Flags().String("owner-team", "", "Optional owning workspace team slug emitted as ownerTeam")
	command.Flags().Bool("allow-static-tokens", false, "Allow break-glass static token issuance under this grant")
	command.Flags().Bool("allow-developer-mint", true, "Allow eligible developers to mint short-lived local dev JWTs via fused-cli grant mint")
	command.Flags().Bool("can-delegate", false, "Allow depth-0 minted tokens to derive depth-1 narrowed substitute tokens")
	addJSONOutputFlag(command)
	return command
}

// runGrantInit validates inputs, renders and double-validates fused/grants/<grant-name>.ts, writes atomically, and prints next steps.
func runGrantInit(cmd *cobra.Command, rawName string) error {
	spec, err := parseGrantInitSpec(cmd, rawName)
	// Reject invalid grant names, buckets, allowlists, or team slugs before computing paths or touching disk.
	if err != nil {
		return err
	}
	targetPath, err := scaffoldTargetPath(configfile.KindGrant, spec.name, ConfigFile)
	// Invalid output path resolution must fail closed before touching disk.
	if err != nil {
		return err
	}
	// Declarative Grant scaffolds must write to a .ts source file (never .d.ts or .yaml) so ParseFile dispatches cleanly.
	if !configfile.IsCapabilityAppSourcePath(targetPath) {
		return fmt.Errorf("Execution Grant target %q must use a .ts file extension (not .d.ts)", targetPath)
	}
	// Refuse to overwrite an existing file during create-only initialization.
	if err := ensureInitTargetAbsent(targetPath); err != nil {
		return err
	}
	data, err := renderGrantScaffold(spec, targetPath)
	// Reject rendering or parser validation failures before writing any file.
	if err != nil {
		return err
	}
	validator := func(candidate []byte) error {
		return validateGrantScaffold(candidate, targetPath)
	}
	// Atomic create-only write guarantees the file passes both parsers and never clobbers a concurrent file.
	if err := atomicCreateFile(targetPath, data, 0o644, validator); err != nil {
		return err
	}
	// Materialize local `@fused/runtime` grant types (and fused/tsconfig.json if absent) without shadowing installed node_modules/@fused/runtime.
	support, err := ensureGrantSupportFiles(targetPath)
	// Surface type installation failures explicitly so authors do not land in an untyped workspace.
	if err != nil {
		return err
	}
	result := scaffoldResult{
		Action:       "created",
		Kind:         configfile.KindGrant,
		Path:         targetPath,
		TypesPath:    support.typesPath,
		TSConfigPath: support.tsconfigPath,
		Changed:      true,
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "config_file")
	// Emit structured output when requested by automation callers.
	if wantsJSON(cmd) {
		return writeJSON(cmd, result)
	}
	// Print human summary plus exact declarative grant plan/apply/mint next steps.
	if err := printScaffoldResult(cmd, result); err != nil {
		return err
	}
	// Report installed `@fused/runtime` grant type path when created or refreshed.
	if support.typesWritten {
		fmt.Fprintf(cmd.OutOrStdout(), "Installed @fused/runtime grant types at %s.\n", support.typesPath)
	}
	// Confirm fused/tsconfig.json creation only when freshly scaffolded.
	if support.tsconfigCreated {
		fmt.Fprintf(cmd.OutOrStdout(), "Created %s.\n", support.tsconfigPath)
	}
	nextTarget := formatGrantInitNextStepArg(spec.name)
	// Keep custom -f destinations explicit when the caller overrode the conventional fused/grants/ directory.
	if strings.TrimSpace(ConfigFile) != "" {
		nextTarget = shellQuoteWorkspaceServiceArg(targetPath)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Next steps:\n  fused-cli grant plan %s\n  fused-cli grant apply %s\n  fused-cli grant mint %s\n",
		nextTarget, nextTarget, formatGrantInitNextStepArg(spec.name))
	return nil
}

// parseGrantInitSpec validates positional grant-name and all action-local `grant init` flags fail-closed.
func parseGrantInitSpec(cmd *cobra.Command, rawName string) (grantInitSpec, error) {
	name, err := parseSafeIdentifierArg("grant-name", rawName)
	// Reject blank, whitespace, or path-unsafe grant identifiers locally.
	if err != nil {
		return grantInitSpec{}, err
	}
	// Bound grant name length to match configfile and Engine limits.
	if len(name) > maxGrantInitNameLength {
		return grantInitSpec{}, fmt.Errorf("grant-name cannot exceed %d characters", maxGrantInitNameLength)
	}
	bucket, err := parseGrantInitBucketFlag(cmd)
	// Reject explicit blank, nil-UUID, or whitespace-bearing bucket values locally.
	if err != nil {
		return grantInitSpec{}, err
	}
	allow, usesDefaultAllow, err := parseGrantInitAllowFlag(cmd)
	// Reject explicit blank allowlist items while supplying a starter placeholder when omitted.
	if err != nil {
		return grantInitSpec{}, err
	}
	ownerTeam, err := parseOptionalOwnerTeamSlug(cmd)
	// Reject explicit blank or invalid --owner-team slugs before touching disk.
	if err != nil {
		return grantInitSpec{}, err
	}
	allowStaticTokens, err := cmd.Flags().GetBool("allow-static-tokens")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return grantInitSpec{}, err
	}
	allowDeveloperMint, err := cmd.Flags().GetBool("allow-developer-mint")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return grantInitSpec{}, err
	}
	canDelegate, err := cmd.Flags().GetBool("can-delegate")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return grantInitSpec{}, err
	}
	return grantInitSpec{
		name:               name,
		bucket:             bucket,
		allow:              allow,
		usesDefaultAllow:   usesDefaultAllow,
		ownerTeam:          ownerTeam,
		allowStaticTokens:  allowStaticTokens,
		allowDeveloperMint: allowDeveloperMint,
		canDelegate:        canDelegate,
	}, nil
}

// parseGrantInitBucketFlag resolves --bucket to "default" when omitted or validates an explicit bucket slug or non-nil UUID.
func parseGrantInitBucketFlag(cmd *cobra.Command) (string, error) {
	// Default cleanly to the workspace "default" bucket when the flag is omitted.
	if !cmd.Flags().Changed("bucket") {
		return defaultGrantInitBucket, nil
	}
	raw, err := cmd.Flags().GetString("bucket")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(raw)
	// Explicit blank bucket values fail closed rather than silently reverting to "default".
	if trimmed == "" {
		return "", fmt.Errorf("--bucket cannot be empty")
	}
	// Canonicalize valid UUID bucket selectors and reject the all-zero nil UUID explicitly.
	if parsed, parseErr := uuid.Parse(trimmed); parseErr == nil {
		// Nil UUIDs never identify a persisted workspace bucket.
		if parsed == uuid.Nil {
			return "", fmt.Errorf("--bucket cannot be the nil UUID")
		}
		return parsed.String(), nil
	}
	// Reject whitespace and control characters so bucket slugs stay safe in declarative configs.
	if hasWhitespaceOrControl(trimmed) {
		return "", fmt.Errorf("--bucket must be a valid bucket slug or non-nil UUID")
	}
	return trimmed, nil
}

// parseGrantInitAllowFlag returns explicit --allow entries or falls back to a clearly marked starter placeholder when omitted.
func parseGrantInitAllowFlag(cmd *cobra.Command) ([]string, bool, error) {
	// Provide a valid placeholder operation when --allow is omitted so the scaffold parses immediately.
	if !cmd.Flags().Changed("allow") {
		return []string{defaultGrantInitAllowOp}, true, nil
	}
	allow, err := parseTrimmedStringSliceFlag(cmd, "allow")
	// Reject explicit empty or blank --allow entries fail-closed.
	if err != nil {
		return nil, false, err
	}
	return allow, false, nil
}

// renderGrantScaffold renders clean, idiomatic TypeScript for `fused/grants/<name>.ts` and validates it before returning.
func renderGrantScaffold(spec grantInitSpec, targetPath string) ([]byte, error) {
	nameJS, err := jsStringLiteral(spec.name)
	// Reject string encoding failures before emitting TypeScript.
	if err != nil {
		return nil, err
	}
	bucketJS, err := jsStringLiteral(spec.bucket)
	// Reject string encoding failures before emitting TypeScript.
	if err != nil {
		return nil, err
	}

	var b strings.Builder
	b.WriteString("import { grant } from \"@fused/runtime\";\n")
	b.WriteString("// Uncomment when adding OIDC workload trust bindings below:\n")
	b.WriteString("// import { grant, trust } from \"@fused/runtime\";\n\n")
	b.WriteString("// Execution Grant: safe to commit to Git (no credentials or static secrets are stored here).\n")
	b.WriteString("// Declares allowed operations, the target credential bucket, and optional OIDC workload trust rules.\n")
	fmt.Fprintf(&b, "export default grant(%s, {\n", nameJS)
	fmt.Fprintf(&b, "  bucket: %s,\n", bucketJS)
	// Emit ownerTeam only when --owner-team was explicitly supplied.
	if spec.ownerTeam != "" {
		ownerTeamJS, err := jsStringLiteral(spec.ownerTeam)
		// Reject string encoding failures before emitting TypeScript.
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "  ownerTeam: %s,\n", ownerTeamJS)
	}
	// Mark starter placeholder operations clearly when --allow was omitted so authors replace them before apply.
	if spec.usesDefaultAllow {
		b.WriteString("  // TODO: replace with real service:operation or app:function names.\n")
	}
	b.WriteString("  allow: [\n")
	for _, op := range spec.allow {
		opJS, err := jsStringLiteral(op)
		// Reject string encoding failures before emitting TypeScript.
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "    %s,\n", opJS)
	}
	b.WriteString("  ],\n")
	// Emit break-glass static token opt-in only when explicitly enabled.
	if spec.allowStaticTokens {
		b.WriteString("  allowStaticTokens: true,\n")
	}
	// Keep allowDeveloperMint explicit so local developer minting intent is obvious in code review.
	fmt.Fprintf(&b, "  allowDeveloperMint: %t,\n", spec.allowDeveloperMint)
	// Emit depth-1 delegation opt-in only when explicitly enabled.
	if spec.canDelegate {
		b.WriteString("  canDelegate: true,\n")
	}
	b.WriteString("  // Uncomment to authorize CI/production workloads via OIDC without static secrets:\n")
	b.WriteString("  // trust: [\n")
	b.WriteString("  //   trust.github({\n")
	b.WriteString("  //     name: \"ci-deploy\",\n")
	b.WriteString("  //     ownerId: \"12345678\",\n")
	b.WriteString("  //     repo: \"your-org/your-repo\",\n")
	b.WriteString("  //     env: \"production\",\n")
	b.WriteString("  //   }),\n")
	b.WriteString("  //   trust.k8s({\n")
	b.WriteString("  //     name: \"workload-pod\",\n")
	b.WriteString("  //     provider: \"k8s-prod\",\n")
	b.WriteString("  //     namespace: \"default\",\n")
	b.WriteString("  //     serviceAccount: \"your-service-account\",\n")
	b.WriteString("  //   }),\n")
	b.WriteString("  // ],\n")
	b.WriteString("});\n")

	data := []byte(b.String())
	// Prove the rendered TypeScript satisfies both generic configfile.Parse and direct ParseGrantSource before touching disk.
	if err := validateGrantScaffold(data, targetPath); err != nil {
		return nil, err
	}
	return data, nil
}

// validateGrantScaffold verifies candidate parses cleanly through both configfile.Parse and configfile.ParseGrantSource.
func validateGrantScaffold(candidate []byte, targetPath string) error {
	parsed, err := configfile.Parse(candidate, targetPath)
	// Reject any rendered file that fails top-level TypeScript config dispatch.
	if err != nil {
		return err
	}
	// Confirm top-level dispatch classified the file strictly as KindGrant.
	if parsed.Kind != configfile.KindGrant {
		return fmt.Errorf("expected %s config in %s, got %s", configfile.KindGrant, targetPath, parsed.Kind)
	}
	// Independently prove the dedicated Grant source parser accepts the exact bytes.
	if _, err := configfile.ParseGrantSource(candidate, targetPath); err != nil {
		return err
	}
	return nil
}

// formatGrantInitNextStepArg keeps ordinary grant slugs clean while POSIX-quoting any name with shell metacharacters.
func formatGrantInitNextStepArg(name string) string {
	// Quote identifiers starting with '-' or containing shell metacharacters so copy-pasted next steps stay safe.
	if name == "" || strings.HasPrefix(name, "-") || !isPlainShellToken(name) {
		return shellQuotePOSIX(name)
	}
	return name
}

// isPlainShellToken reports whether value consists strictly of unquoted shell-safe identifier characters.
func isPlainShellToken(value string) bool {
	for _, r := range value {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		// Reject any character that could be interpreted by POSIX shells.
		if !isAlphaNum && r != '-' && r != '_' && r != '.' && r != ':' && r != '@' {
			return false
		}
	}
	return true
}
