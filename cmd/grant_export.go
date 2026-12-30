package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

const (
	grantExportFormatTS  = "ts"
	grantExportFormatCLI = "cli"
)

// grantExportResult is the structured JSON payload emitted by `fused-cli grant export --json`.
type grantExportResult struct {
	Grant   string `json:"grant"`
	Format  string `json:"format"`
	Path    string `json:"path,omitempty"`
	Content string `json:"content"`
}

var grantExportCmd = &cobra.Command{
	Use:   "export <grant-name-or-id>",
	Short: "Export an execution grant as declarative TypeScript (fused/grants/*.ts) or reproducible CLI commands",
	Long: `Fetches an existing Execution Grant from Engine and renders either a declarative
fused/grants/<name>.ts file (--format ts, default) or shell-safely quoted
fused-cli grant create / bind-oidc commands (--format cli).`,
	Args: cobra.ExactArgs(1),
	RunE: WithTelemetry("cli.grant.export", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantExport(cmd, args[0])
	}),
}

// runGrantExport validates export flags locally, fetches the Grant, renders ts or cli output, and optionally writes --out.
func runGrantExport(cmd *cobra.Command, rawGrantRef string) error {
	grantRef, err := parseSafePathRefArg("grant-name-or-id", rawGrantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references before contacting Engine.
	if err != nil {
		return err
	}
	format, err := parseGrantExportFormatFlag(cmd)
	// Restrict --format strictly to {ts, cli} locally before making any network request.
	if err != nil {
		return err
	}
	outPath, err := parseOptionalNonEmptyStringFlag(cmd, "out")
	// Reject explicit empty or whitespace-only --out file paths fail-closed.
	if err != nil {
		return err
	}

	client, err := getAPIClient()
	// Reading an Execution Grant for export requires control-plane authentication.
	if err != nil {
		return err
	}
	grant, err := client.GetExecutionGrant(cmd.Context(), grantRef)
	// Propagate lookup, visibility, and transport failures without emitting partial exports.
	if err != nil {
		return err
	}

	var rendered string
	// Dispatch to the exact requested export representation.
	switch format {
	case grantExportFormatTS:
		rendered = renderGrantTypeScript(grant)
	case grantExportFormatCLI:
		rendered = renderGrantCLI(grant)
	default:
		return fmt.Errorf("unsupported --format %q: choose ts or cli", format)
	}

	// Atomically write the rendered artifact when --out is requested.
	if outPath != "" {
		// Atomic replacement prevents truncated grant files on crash or interrupt.
		if err := atomicWriteFile(outPath, []byte(rendered), 0644, nil); err != nil {
			return fmt.Errorf("write exported grant to %s: %w", outPath, err)
		}
		// Structured output returns grant metadata, target path, and rendered content together.
		if wantsJSON(cmd) {
			return writeJSON(cmd, grantExportResult{
				Grant:   grant.Name,
				Format:  format,
				Path:    outPath,
				Content: rendered,
			})
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Exported grant %s (%s) to %s\n", grant.Name, format, outPath)
		return err
	}

	// Structured output emits {grant, format, content} when printing without --out.
	if wantsJSON(cmd) {
		return writeJSON(cmd, grantExportResult{
			Grant:   grant.Name,
			Format:  format,
			Content: rendered,
		})
	}
	_, err = fmt.Fprint(cmd.OutOrStdout(), rendered)
	return err
}

// parseGrantExportFormatFlag parses and validates `--format ts|cli` (defaulting to ts when omitted).
func parseGrantExportFormatFlag(cmd *cobra.Command) (string, error) {
	raw, err := cmd.Flags().GetString("format")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return "", err
	}
	normalized := strings.ToLower(strings.TrimSpace(raw))
	// Reject explicit empty --format flags rather than silently reverting to ts.
	if cmd.Flags().Changed("format") && normalized == "" {
		return "", errors.New("--format cannot be empty; choose ts or cli")
	}
	// Default omitted --format to declarative TypeScript.
	if normalized == "" {
		return grantExportFormatTS, nil
	}
	// Admit only the two canonical Grant export formats.
	switch normalized {
	case grantExportFormatTS, grantExportFormatCLI:
		return normalized, nil
	default:
		return "", fmt.Errorf("unsupported --format %q: choose ts or cli", raw)
	}
}

// shellQuotePOSIX wraps value in POSIX single quotes, escaping embedded single quotes safely so shell injection is impossible.
func shellQuotePOSIX(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// formatDurationSeconds formats a positive whole-second count as a concise Go/Fused duration string (for example 1h, 10m, 90s).
func formatDurationSeconds(seconds int) string {
	// Prefer exact hour multiples when cleanly divisible.
	if seconds > 0 && seconds%3600 == 0 {
		return fmt.Sprintf("%dh", seconds/3600)
	}
	// Prefer exact minute multiples when cleanly divisible.
	if seconds > 0 && seconds%60 == 0 {
		return fmt.Sprintf("%dm", seconds/60)
	}
	return fmt.Sprintf("%ds", seconds)
}

// formatGrantStaticMintCommand renders the exact shell-safely quoted `fused-cli grant mint --static` command for a listed static token.
func formatGrantStaticMintCommand(grantRef string, tok api.ExecutionTokenSummary) string {
	effectiveGrantRef := resolveTokenGrantRef(grantRef, tok)
	parts := []string{
		"fused-cli grant mint",
		shellQuotePOSIX(effectiveGrantRef),
		"--static",
	}
	// Preserve the token's audit label when present.
	if name := strings.TrimSpace(tok.Name); name != "" {
		parts = append(parts, "--name", shellQuotePOSIX(name))
	}
	// Emit deterministic per-operation --allow flags in sorted order.
	for _, op := range sortedNonEmptyStrings(tok.Allow) {
		parts = append(parts, "--allow", shellQuotePOSIX(op))
	}
	// Emit deterministic per-event --event flags in sorted order.
	for _, ev := range sortedNonEmptyStrings(tok.Events) {
		parts = append(parts, "--event", shellQuotePOSIX(ev))
	}
	// Emit deterministic comma-joined --transport selector when transports are recorded.
	if transports := sortedNonEmptyStrings(tok.Transports); len(transports) > 0 {
		parts = append(parts, "--transport", shellQuotePOSIX(strings.Join(transports, ",")))
	}
	// Derive original relative TTL when both created_at and expires_at are available and ordered.
	if tok.ExpiresAt != nil && !tok.CreatedAt.IsZero() && tok.ExpiresAt.After(tok.CreatedAt) {
		ttlSecs := int(tok.ExpiresAt.Sub(tok.CreatedAt).Round(time.Second) / time.Second)
		// Emit positive whole-second lifetimes only so rounded sub-second windows never yield 0s.
		if ttlSecs > 0 {
			parts = append(parts, "--expires-in", shellQuotePOSIX(formatDurationSeconds(ttlSecs)))
		}
	}
	// Emit positive rate limit ceiling when saved on the token.
	if tok.RateLimitRPM != nil && *tok.RateLimitRPM > 0 {
		parts = append(parts, "--rate-limit-rpm", strconv.Itoa(*tok.RateLimitRPM))
	}
	// Emit positive concurrency ceiling when saved on the token.
	if tok.ConcurrencyLimit != nil && *tok.ConcurrencyLimit > 0 {
		parts = append(parts, "--concurrency-limit", strconv.Itoa(*tok.ConcurrencyLimit))
	}
	// Include --can-delegate only when delegation was explicitly enabled.
	if tok.CanDelegate {
		parts = append(parts, "--can-delegate")
	}
	return strings.Join(parts, " ")
}

// formatIssuedStaticMintCommand renders the exact reproducible `fused-cli grant mint --static` command for a freshly issued static token.
func formatIssuedStaticMintCommand(grantRef string, tok api.ExecutionTokenResponse) string {
	return formatGrantStaticMintCommand(grantRef, tok)
}

// resolveTokenGrantRef picks the best available Grant name or UUID reference for formatting a reusable mint command.
func resolveTokenGrantRef(explicitRef string, tok api.ExecutionTokenResponse) string {
	// Prefer the caller-supplied Grant name or UUID whenever provided.
	if trimmed := strings.TrimSpace(explicitRef); trimmed != "" {
		return trimmed
	}
	// Fall back to the token's recorded Grant UUID when available.
	if tok.GrantID != nil && *tok.GrantID != uuid.Nil {
		return tok.GrantID.String()
	}
	return "<grant-name-or-id>"
}

// sortedNonEmptyStrings returns a deterministic sorted copy of non-empty trimmed strings.
func sortedNonEmptyStrings(items []string) []string {
	out := make([]string, 0, len(items))
	for _, raw := range items {
		trimmed := strings.TrimSpace(raw)
		// Skip empty entries defensively so exported flags never carry blank arguments.
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out
}

// renderGrantCLI renders shell-safely single-quoted `fused-cli grant create` and `fused-cli grant bind-oidc` commands.
func renderGrantCLI(grant *api.ExecutionGrant) string {
	commands := make([]string, 0, 1+len(grant.OIDCBindings))
	commands = append(commands, formatGrantCreateCLICommand(grant))
	for _, binding := range grant.OIDCBindings {
		commands = append(commands, formatGrantBindOIDCCLICommand(grant.Name, binding))
	}
	return strings.Join(commands, "\n\n") + "\n"
}

// formatGrantCreateCLICommand renders one shell-safely quoted `fused-cli grant create` command.
func formatGrantCreateCLICommand(grant *api.ExecutionGrant) string {
	lines := []string{
		"fused-cli grant create " + shellQuotePOSIX(grant.Name),
	}
	// Emit default bucket UUID when pinned on the Grant.
	if grant.DefaultBucketID != nil && *grant.DefaultBucketID != uuid.Nil {
		lines = append(lines, "--bucket "+shellQuotePOSIX(grant.DefaultBucketID.String()))
	}
	// Emit deterministic per-service outbound bucket overrides.
	for _, key := range sortedMapKeys(grant.ServiceBuckets) {
		lines = append(lines, "--service-bucket "+shellQuotePOSIX(key+"="+grant.ServiceBuckets[key]))
	}
	// Emit deterministic per-service webhook bucket overrides.
	for _, key := range sortedMapKeys(grant.WebhookBuckets) {
		lines = append(lines, "--webhook-bucket "+shellQuotePOSIX(key+"="+grant.WebhookBuckets[key]))
	}
	// Emit every authorized flat-catalog operation.
	for _, op := range grant.AllowedOperations {
		lines = append(lines, "--allow "+shellQuotePOSIX(op))
	}
	// Emit deterministic per-target version pins.
	for _, key := range sortedMapKeys(grant.VersionPins) {
		lines = append(lines, "--version-pin "+shellQuotePOSIX(key+"="+grant.VersionPins[key]))
	}
	// Emit every authorized webhook event subscription.
	for _, ev := range grant.AllowedEvents {
		lines = append(lines, "--event "+shellQuotePOSIX(ev))
	}
	// Emit allowed transports when populated.
	if len(grant.AllowedTransports) > 0 {
		lines = append(lines, "--transport "+shellQuotePOSIX(strings.Join(grant.AllowedTransports, ",")))
	}
	// Emit actor mode whenever non-default or explicitly configured.
	if mode := strings.TrimSpace(grant.ActorMode); mode != "" && mode != "none" {
		lines = append(lines, "--actor-mode "+shellQuotePOSIX(mode))
	}
	// Emit default and maximum minted token lifetimes when configured.
	if grant.DefaultTTLSec > 0 {
		lines = append(lines, "--default-ttl "+shellQuotePOSIX(formatDurationSeconds(grant.DefaultTTLSec)))
	}
	if grant.MaxTTLSec > 0 {
		lines = append(lines, "--max-ttl "+shellQuotePOSIX(formatDurationSeconds(grant.MaxTTLSec)))
	}
	// Emit Grant-wide quota ceilings when configured.
	if grant.RateLimitRPM != nil && *grant.RateLimitRPM > 0 {
		lines = append(lines, "--rate-limit-rpm "+strconv.Itoa(*grant.RateLimitRPM))
	}
	if grant.ConcurrencyLimit != nil && *grant.ConcurrencyLimit > 0 {
		lines = append(lines, "--concurrency-limit "+strconv.Itoa(*grant.ConcurrencyLimit))
	}
	// Emit owning team UUID when assigned.
	if grant.OwnerTeamID != nil && *grant.OwnerTeamID != uuid.Nil {
		lines = append(lines, "--owner-team "+shellQuotePOSIX(grant.OwnerTeamID.String()))
	}
	// Emit explicit boolean policy flags only when enabled on the Grant.
	if grant.AllowStaticTokens {
		lines = append(lines, "--allow-static-tokens")
	}
	if grant.AllowDeveloperMint {
		lines = append(lines, "--allow-developer-mint")
	}
	if grant.CanDelegate {
		lines = append(lines, "--can-delegate")
	}
	return joinMultilineShellCommand(lines)
}

// formatGrantBindOIDCCLICommand renders one shell-safely quoted `fused-cli grant bind-oidc` command for a single OIDC trust binding.
func formatGrantBindOIDCCLICommand(grantName string, binding api.GrantOIDCBinding) string {
	lines := []string{
		"fused-cli grant bind-oidc " + shellQuotePOSIX(grantName),
		"--name " + shellQuotePOSIX(binding.Name),
		"--provider " + shellQuotePOSIX(resolveOIDCProviderRef(binding)),
	}

	jsonRules := make([]api.ClaimRule, 0)
	for _, rule := range binding.ClaimRules {
		// Emit simple top-level string equality rules as ergonomic --claim key=value flags.
		if key, val, ok := extractSimpleStringEqClaim(rule); ok {
			lines = append(lines, "--claim "+shellQuotePOSIX(key+"="+val))
			continue
		}
		jsonRules = append(jsonRules, rule)
	}
	// Emit nested path, non-eq, or non-string scalar claim rules losslessly via --claim-rules-json.
	if len(jsonRules) > 0 {
		rawRules, _ := marshalCompactJSONNoEscape(jsonRules)
		lines = append(lines, "--claim-rules-json "+shellQuotePOSIX(rawRules))
	}

	// Emit optional actor_token OIDC provider, audience, and claim key settings.
	actorProvider := resolveOIDCActorProviderRef(binding)
	if actorProvider != "" {
		lines = append(lines, "--actor-provider "+shellQuotePOSIX(actorProvider))
	}
	if aud := strings.TrimSpace(binding.ActorExpectedAudience); aud != "" {
		lines = append(lines, "--actor-audience "+shellQuotePOSIX(aud))
	}
	if shouldEmitActorClaimKey(binding, actorProvider) {
		lines = append(lines, "--actor-claim-key "+shellQuotePOSIX(strings.TrimSpace(binding.ActorEndUserRefClaim)))
	}
	return joinMultilineShellCommand(lines)
}

// extractSimpleStringEqClaim reports whether rule can be represented losslessly as `--claim key=value`.
func extractSimpleStringEqClaim(rule api.ClaimRule) (string, string, bool) {
	// Require a top-level literal claim key (no nested path) using exact equality.
	if rule.Claim == "" || len(rule.Path) > 0 || strings.ToLower(strings.TrimSpace(rule.Op)) != "eq" {
		return "", "", false
	}
	// Keys containing '=' would be mis-split by strings.Cut in `--claim key=value`.
	if strings.Contains(rule.Claim, "=") || strings.TrimSpace(rule.Claim) != rule.Claim {
		return "", "", false
	}
	strVal, ok := rule.Value.(string)
	// Route non-string scalars (bool/int) and whitespace-padded values through --claim-rules-json to preserve exact types.
	if !ok || strVal == "" || strings.TrimSpace(strVal) != strVal {
		return "", "", false
	}
	return rule.Claim, strVal, true
}

// joinMultilineShellCommand formats a command header and flag lines with POSIX line continuations.
func joinMultilineShellCommand(lines []string) string {
	// Single-line commands need no trailing backslash continuation.
	if len(lines) <= 1 {
		return strings.Join(lines, "")
	}
	var b strings.Builder
	b.WriteString(lines[0])
	for _, line := range lines[1:] {
		b.WriteString(" \\\n  ")
		b.WriteString(line)
	}
	return b.String()
}

// renderGrantTypeScript renders a valid declarative `fused/grants/<name>.ts` file that round-trips cleanly through configfile.ParseGrantSource.
func renderGrantTypeScript(grant *api.ExecutionGrant) string {
	var b strings.Builder
	b.WriteString(`import { grant, trust } from "@fused/runtime";` + "\n\n")
	fmt.Fprintf(&b, "export default grant(%s, {\n", grantJSStringLiteral(grant.Name))

	// Emit default bucket UUID when bound on the Grant.
	if grant.DefaultBucketID != nil && *grant.DefaultBucketID != uuid.Nil {
		fmt.Fprintf(&b, "  bucket: %s,\n", grantJSStringLiteral(grant.DefaultBucketID.String()))
	}
	// Emit owning team identifier when present and valid for declarative Grant configs.
	if grant.OwnerTeamID != nil && *grant.OwnerTeamID != uuid.Nil && configfile.ValidTeamSlug(grant.OwnerTeamID.String()) {
		fmt.Fprintf(&b, "  ownerTeam: %s,\n", grantJSStringLiteral(grant.OwnerTeamID.String()))
	}
	// Emit per-service bucket overrides in deterministic key order.
	if len(grant.ServiceBuckets) > 0 {
		writeJSStringMapProperty(&b, "  ", "serviceBuckets", grant.ServiceBuckets)
	}
	// Emit per-service webhook bucket overrides in deterministic key order.
	if len(grant.WebhookBuckets) > 0 {
		writeJSStringMapProperty(&b, "  ", "webhookBuckets", grant.WebhookBuckets)
	}
	// Emit flat-catalog operation allowlist when populated.
	if len(grant.AllowedOperations) > 0 {
		writeJSStringArrayMultiline(&b, "  ", "allow", grant.AllowedOperations)
	}
	// Emit webhook event allowlist when populated.
	if len(grant.AllowedEvents) > 0 {
		writeJSStringArrayInline(&b, "  ", "events", grant.AllowedEvents)
	}
	// Emit runtime transport planes when populated.
	if len(grant.AllowedTransports) > 0 {
		writeJSStringArrayInline(&b, "  ", "transports", grant.AllowedTransports)
	}
	// Emit per-target version pins in deterministic key order.
	if len(grant.VersionPins) > 0 {
		writeJSStringMapProperty(&b, "  ", "versionPins", grant.VersionPins)
	}
	// Emit explicit binding mode when non-empty.
	if mode := strings.TrimSpace(grant.BindingMode); mode != "" {
		fmt.Fprintf(&b, "  bindingMode: %s,\n", grantJSStringLiteral(mode))
	}
	// Emit explicit actor mode when non-empty.
	if mode := strings.TrimSpace(grant.ActorMode); mode != "" {
		fmt.Fprintf(&b, "  actorMode: %s,\n", grantJSStringLiteral(mode))
	}
	// Emit default and max token lifetimes when configured.
	if grant.DefaultTTLSec > 0 {
		fmt.Fprintf(&b, "  defaultTtl: %s,\n", grantJSStringLiteral(formatDurationSeconds(grant.DefaultTTLSec)))
	}
	if grant.MaxTTLSec > 0 {
		fmt.Fprintf(&b, "  maxTtl: %s,\n", grantJSStringLiteral(formatDurationSeconds(grant.MaxTTLSec)))
	}
	// Emit explicit boolean toggles preserving non-default policy settings cleanly.
	if !grant.CapTTLToSubjectExp {
		b.WriteString("  capTtlToSubjectExp: false,\n")
	}
	if grant.AllowStaticTokens {
		b.WriteString("  allowStaticTokens: true,\n")
	}
	if grant.AllowDeveloperMint {
		b.WriteString("  allowDeveloperMint: true,\n")
	}
	if grant.CanDelegate {
		b.WriteString("  canDelegate: true,\n")
	}
	// Emit optional child TTL cap and quota ceilings when configured.
	if grant.MaxChildTTLSec != nil && *grant.MaxChildTTLSec > 0 {
		fmt.Fprintf(&b, "  maxChildTtl: %s,\n", grantJSStringLiteral(formatDurationSeconds(*grant.MaxChildTTLSec)))
	}
	if grant.RateLimitRPM != nil && *grant.RateLimitRPM > 0 {
		fmt.Fprintf(&b, "  rateLimitRpm: %d,\n", *grant.RateLimitRPM)
	}
	if grant.ConcurrencyLimit != nil && *grant.ConcurrencyLimit > 0 {
		fmt.Fprintf(&b, "  concurrencyLimit: %d,\n", *grant.ConcurrencyLimit)
	}
	// Emit OIDC trust bindings using ergonomic trust.* helpers when patterns match cleanly.
	if len(grant.OIDCBindings) > 0 {
		b.WriteString("  trust: [\n")
		for _, binding := range grant.OIDCBindings {
			b.WriteString(renderTrustBindingTS(binding))
		}
		b.WriteString("  ],\n")
	}

	b.WriteString("});\n")
	return b.String()
}

// gitHubTrustPreset captures the parsed fields of a binding that maps losslessly to `trust.github(...)`.
type gitHubTrustPreset struct {
	provider    string
	ownerID     string
	repoID      string
	repo        string
	workflowRef string
	env         []string
	ref         []string
}

// k8sTrustPreset captures the parsed fields of a binding that maps losslessly to `trust.k8s(...)`.
type k8sTrustPreset struct {
	provider       string
	namespace      string
	serviceAccount string
}

// gcpTrustPreset captures the parsed fields of a binding that maps losslessly to `trust.gcp(...)`.
type gcpTrustPreset struct {
	provider string
	sub      string
	email    string
	azp      string
}

// renderTrustBindingTS lowers one persisted GrantOIDCBinding back into trust.github, trust.k8s, trust.gcp, or lossless trust.oidc.
func renderTrustBindingTS(binding api.GrantOIDCBinding) string {
	// Prefer ergonomic GitHub Actions preset when claim rules match cleanly without loss.
	if gh, ok := matchGitHubTrustBinding(binding); ok {
		return formatGitHubTrustTS(binding, gh)
	}
	// Prefer ergonomic Kubernetes preset when claim rules pin exact namespace and serviceAccount.
	if k8s, ok := matchK8sTrustBinding(binding); ok {
		return formatK8sTrustTS(binding, k8s)
	}
	// Prefer ergonomic GCP preset when provider is GCP and rules match sub/email+email_verified/azp.
	if gcp, ok := matchGCPTrustBinding(binding); ok {
		return formatGCPTrustTS(binding, gcp)
	}
	return formatGenericOIDCTrustTS(binding)
}

// matchGitHubTrustBinding reports whether binding can be expressed losslessly using `trust.github(...)`.
func matchGitHubTrustBinding(binding api.GrantOIDCBinding) (gitHubTrustPreset, bool) {
	// Empty rule lists cannot form a valid preset binding.
	if len(binding.ClaimRules) == 0 {
		return gitHubTrustPreset{}, false
	}
	preset := gitHubTrustPreset{provider: resolveOIDCProviderRef(binding)}
	for _, rule := range binding.ClaimRules {
		// GitHub preset compiles strictly top-level claims, never nested paths.
		if len(rule.Path) > 0 {
			return gitHubTrustPreset{}, false
		}
		// Match each rule against the exact GitHub Actions claim schema.
		if !applyGitHubRuleToPreset(rule, &preset) {
			return gitHubTrustPreset{}, false
		}
	}
	// Enforce trust.github's anti-confused-deputy requirements before choosing the preset.
	if (preset.ownerID == "" && preset.repoID == "") || (preset.repo == "" && preset.repoID == "" && preset.workflowRef == "") {
		return gitHubTrustPreset{}, false
	}
	return preset, true
}

// applyGitHubRuleToPreset folds one ClaimRule into preset and returns false on duplicates or unsupported claims.
func applyGitHubRuleToPreset(rule api.ClaimRule, preset *gitHubTrustPreset) bool {
	// Dispatch each canonical GitHub Actions claim key strictly.
	switch rule.Claim {
	case "repository_owner_id":
		val, ok := extractNonEmptyEqString(rule)
		// Reject non-eq, empty, or duplicate repository_owner_id rules.
		if !ok || preset.ownerID != "" {
			return false
		}
		preset.ownerID = val
	case "repository_id":
		val, ok := extractNonEmptyEqString(rule)
		// Reject non-eq, empty, or duplicate repository_id rules.
		if !ok || preset.repoID != "" {
			return false
		}
		preset.repoID = val
	case "repository":
		val, ok := extractNonEmptyEqString(rule)
		// Reject non-eq, empty, or duplicate repository rules.
		if !ok || preset.repo != "" {
			return false
		}
		preset.repo = val
	case "job_workflow_ref":
		val, ok := extractNonEmptyEqString(rule)
		// Reject non-eq, empty, or duplicate job_workflow_ref rules.
		if !ok || preset.workflowRef != "" {
			return false
		}
		preset.workflowRef = val
	case "environment":
		vals, ok := extractEqOrInStrings(rule)
		// Reject unsupported operators or duplicate environment rules.
		if !ok || len(preset.env) > 0 {
			return false
		}
		preset.env = vals
	case "ref":
		vals, ok := extractEqOrInStrings(rule)
		// Reject unsupported operators or duplicate ref rules.
		if !ok || len(preset.ref) > 0 {
			return false
		}
		preset.ref = vals
	default:
		return false
	}
	return true
}

// matchK8sTrustBinding reports whether binding matches `trust.k8s({ provider, namespace, serviceAccount })` exactly.
func matchK8sTrustBinding(binding api.GrantOIDCBinding) (k8sTrustPreset, bool) {
	// trust.k8s compiles to exactly two nested kubernetes.io equality rules.
	if len(binding.ClaimRules) != 2 {
		return k8sTrustPreset{}, false
	}
	preset := k8sTrustPreset{provider: resolveOIDCProviderRef(binding)}
	for _, rule := range binding.ClaimRules {
		val, ok := extractNonEmptyEqString(rule)
		// Require exact non-wildcard string equality with nested path (no top-level claim key).
		if !ok || rule.Claim != "" || strings.Contains(val, "*") {
			return k8sTrustPreset{}, false
		}
		// Match strictly kubernetes.io.namespace and kubernetes.io.serviceaccount.name paths.
		switch {
		case len(rule.Path) == 2 && rule.Path[0] == "kubernetes.io" && rule.Path[1] == "namespace" && preset.namespace == "":
			preset.namespace = val
		case len(rule.Path) == 3 && rule.Path[0] == "kubernetes.io" && rule.Path[1] == "serviceaccount" && rule.Path[2] == "name" && preset.serviceAccount == "":
			preset.serviceAccount = val
		default:
			return k8sTrustPreset{}, false
		}
	}
	return preset, preset.namespace != "" && preset.serviceAccount != ""
}

// matchGCPTrustBinding reports whether binding matches `trust.gcp({ sub?, email?, azp? })` losslessly.
func matchGCPTrustBinding(binding api.GrantOIDCBinding) (gcpTrustPreset, bool) {
	// Empty rule lists cannot form a valid GCP binding.
	if len(binding.ClaimRules) == 0 {
		return gcpTrustPreset{}, false
	}
	providerRef := resolveOIDCProviderRef(binding)
	isGCPProvider := providerRef == "gcp" || strings.EqualFold(strings.TrimSpace(binding.ProviderIssuer), "https://accounts.google.com")
	// Require GCP provider identity so generic IdP bindings pinning `sub` are never misclassified as GCP.
	if !isGCPProvider {
		return gcpTrustPreset{}, false
	}
	preset := gcpTrustPreset{provider: providerRef}
	hasEmailVerifiedTrue := false
	for _, rule := range binding.ClaimRules {
		// GCP preset compiles strictly top-level eq rules.
		if len(rule.Path) > 0 || strings.ToLower(strings.TrimSpace(rule.Op)) != "eq" {
			return gcpTrustPreset{}, false
		}
		// Match each rule against GCP's exact sub, email + email_verified==true, and azp schema.
		switch rule.Claim {
		case "sub":
			val, ok := extractNonEmptyEqString(rule)
			// Reject empty or duplicate sub rules.
			if !ok || preset.sub != "" {
				return gcpTrustPreset{}, false
			}
			preset.sub = val
		case "email":
			val, ok := extractNonEmptyEqString(rule)
			// Reject empty or duplicate email rules.
			if !ok || preset.email != "" {
				return gcpTrustPreset{}, false
			}
			preset.email = val
		case "email_verified":
			bVal, ok := rule.Value.(bool)
			// Require strict boolean true paired with email so false/duplicate checks fall back to trust.oidc.
			if !ok || !bVal || hasEmailVerifiedTrue {
				return gcpTrustPreset{}, false
			}
			hasEmailVerifiedTrue = true
		case "azp":
			val, ok := extractNonEmptyEqString(rule)
			// Reject empty or duplicate azp rules.
			if !ok || preset.azp != "" {
				return gcpTrustPreset{}, false
			}
			preset.azp = val
		default:
			return gcpTrustPreset{}, false
		}
	}
	// Require sub or email, and enforce strict 1:1 pairing between email and email_verified==true.
	if (preset.sub == "" && preset.email == "") || ((preset.email != "") != hasEmailVerifiedTrue) {
		return gcpTrustPreset{}, false
	}
	return preset, true
}

// formatGitHubTrustTS renders a `trust.github({ ... })` entry.
func formatGitHubTrustTS(binding api.GrantOIDCBinding, preset gitHubTrustPreset) string {
	var b strings.Builder
	b.WriteString("    trust.github({\n")
	fmt.Fprintf(&b, "      name: %s,\n", grantJSStringLiteral(binding.Name))
	// Omit provider only when it matches trust.github's built-in "github-actions" default.
	if preset.provider != "github-actions" {
		fmt.Fprintf(&b, "      provider: %s,\n", grantJSStringLiteral(preset.provider))
	}
	// Emit populated GitHub identity and scoping properties in canonical order.
	if preset.ownerID != "" {
		fmt.Fprintf(&b, "      ownerId: %s,\n", grantJSStringLiteral(preset.ownerID))
	}
	if preset.repoID != "" {
		fmt.Fprintf(&b, "      repoId: %s,\n", grantJSStringLiteral(preset.repoID))
	}
	if preset.repo != "" {
		fmt.Fprintf(&b, "      repo: %s,\n", grantJSStringLiteral(preset.repo))
	}
	if preset.workflowRef != "" {
		fmt.Fprintf(&b, "      workflowRef: %s,\n", grantJSStringLiteral(preset.workflowRef))
	}
	if len(preset.env) > 0 {
		writeJSStringOrArrayProperty(&b, "      ", "env", preset.env)
	}
	if len(preset.ref) > 0 {
		writeJSStringOrArrayProperty(&b, "      ", "ref", preset.ref)
	}
	writeTrustCommonFieldsTS(&b, binding)
	b.WriteString("    }),\n")
	return b.String()
}

// formatK8sTrustTS renders a `trust.k8s({ ... })` entry.
func formatK8sTrustTS(binding api.GrantOIDCBinding, preset k8sTrustPreset) string {
	var b strings.Builder
	b.WriteString("    trust.k8s({\n")
	fmt.Fprintf(&b, "      name: %s,\n", grantJSStringLiteral(binding.Name))
	fmt.Fprintf(&b, "      provider: %s,\n", grantJSStringLiteral(preset.provider))
	fmt.Fprintf(&b, "      namespace: %s,\n", grantJSStringLiteral(preset.namespace))
	fmt.Fprintf(&b, "      serviceAccount: %s,\n", grantJSStringLiteral(preset.serviceAccount))
	writeTrustCommonFieldsTS(&b, binding)
	b.WriteString("    }),\n")
	return b.String()
}

// formatGCPTrustTS renders a `trust.gcp({ ... })` entry.
func formatGCPTrustTS(binding api.GrantOIDCBinding, preset gcpTrustPreset) string {
	var b strings.Builder
	b.WriteString("    trust.gcp({\n")
	fmt.Fprintf(&b, "      name: %s,\n", grantJSStringLiteral(binding.Name))
	// Omit provider only when it matches trust.gcp's built-in "gcp" default.
	if preset.provider != "gcp" {
		fmt.Fprintf(&b, "      provider: %s,\n", grantJSStringLiteral(preset.provider))
	}
	// Emit populated GCP identity pins in canonical order.
	if preset.sub != "" {
		fmt.Fprintf(&b, "      sub: %s,\n", grantJSStringLiteral(preset.sub))
	}
	if preset.email != "" {
		fmt.Fprintf(&b, "      email: %s,\n", grantJSStringLiteral(preset.email))
	}
	if preset.azp != "" {
		fmt.Fprintf(&b, "      azp: %s,\n", grantJSStringLiteral(preset.azp))
	}
	writeTrustCommonFieldsTS(&b, binding)
	b.WriteString("    }),\n")
	return b.String()
}

// formatGenericOIDCTrustTS renders a lossless `trust.oidc({ ... })` entry supporting both scalar `claims` and arbitrary `claimRules`.
func formatGenericOIDCTrustTS(binding api.GrantOIDCBinding) string {
	var b strings.Builder
	b.WriteString("    trust.oidc({\n")
	fmt.Fprintf(&b, "      name: %s,\n", grantJSStringLiteral(binding.Name))
	fmt.Fprintf(&b, "      provider: %s,\n", grantJSStringLiteral(resolveOIDCProviderRef(binding)))

	claimsMap := make(map[string]any)
	extraRules := make([]api.ClaimRule, 0)
	for _, rule := range binding.ClaimRules {
		// Group unique top-level scalar equality predicates into the ergonomic `claims` map.
		if canRenderAsClaimShortcut(rule, claimsMap) {
			claimsMap[rule.Claim] = rule.Value
			continue
		}
		extraRules = append(extraRules, rule)
	}
	// Emit scalar equality shortcuts in sorted key order when present.
	if len(claimsMap) > 0 {
		writeJSScalarMapProperty(&b, "      ", "claims", claimsMap)
	}
	// Emit all remaining declarative predicates in original order under `claimRules`.
	if len(extraRules) > 0 {
		writeJSClaimRulesProperty(&b, "      ", "claimRules", extraRules)
	}
	writeTrustCommonFieldsTS(&b, binding)
	b.WriteString("    }),\n")
	return b.String()
}

// canRenderAsClaimShortcut reports whether rule can be emitted inside `trust.oidc({ claims: { ... } })` without losing fidelity.
func canRenderAsClaimShortcut(rule api.ClaimRule, existing map[string]any) bool {
	// Require a top-level claim key with exact equality and no nested path.
	if rule.Claim == "" || len(rule.Path) > 0 || strings.ToLower(strings.TrimSpace(rule.Op)) != "eq" {
		return false
	}
	// Duplicate top-level claim keys must stay in claimRules rather than colliding in a JS object map.
	if _, dup := existing[rule.Claim]; dup {
		return false
	}
	_, ok := formatJSScalar(rule.Value)
	return ok
}

// writeTrustCommonFieldsTS emits shared optional trust binding properties (`actor*`, `maxTtl`, `enabled`) accepted by all four presets.
func writeTrustCommonFieldsTS(b *strings.Builder, binding api.GrantOIDCBinding) {
	actorProvider := resolveOIDCActorProviderRef(binding)
	// Emit actor OIDC provider when end-user actor_token verification is attached.
	if actorProvider != "" {
		fmt.Fprintf(b, "      actorProvider: %s,\n", grantJSStringLiteral(actorProvider))
	}
	// Emit actor expected audience when configured.
	if aud := strings.TrimSpace(binding.ActorExpectedAudience); aud != "" {
		fmt.Fprintf(b, "      actorAudience: %s,\n", grantJSStringLiteral(aud))
	}
	// Emit actor claim key when non-default or accompanied by actor verification settings.
	if shouldEmitActorClaimKey(binding, actorProvider) {
		fmt.Fprintf(b, "      actorClaimKey: %s,\n", grantJSStringLiteral(strings.TrimSpace(binding.ActorEndUserRefClaim)))
	}
	// Emit actor claim predicates when configured.
	if len(binding.ActorClaimRules) > 0 {
		writeJSClaimRulesProperty(b, "      ", "actorClaimRules", binding.ActorClaimRules)
	}
	// Emit binding-specific TTL cap when configured.
	if binding.MaxTTLOverrideSec != nil && *binding.MaxTTLOverrideSec > 0 {
		fmt.Fprintf(b, "      maxTtl: %s,\n", grantJSStringLiteral(formatDurationSeconds(*binding.MaxTTLOverrideSec)))
	}
	// Emit enabled: false explicitly when a persisted trust binding is disabled.
	if !binding.Enabled {
		b.WriteString("      enabled: false,\n")
	}
}

// shouldEmitActorClaimKey avoids emitting Engine's default "sub" claim key when no actor settings exist.
func shouldEmitActorClaimKey(binding api.GrantOIDCBinding, actorProvider string) bool {
	key := strings.TrimSpace(binding.ActorEndUserRefClaim)
	// Empty claim keys are never emitted.
	if key == "" {
		return false
	}
	// Omit the implicit "sub" default unless actor verification fields are also configured.
	if key == "sub" && actorProvider == "" && strings.TrimSpace(binding.ActorExpectedAudience) == "" && len(binding.ActorClaimRules) == 0 {
		return false
	}
	return true
}

// resolveOIDCProviderRef prefers the friendly workspace provider name and falls back to its UUID.
func resolveOIDCProviderRef(binding api.GrantOIDCBinding) string {
	// Prefer readable provider_name when Engine populated a safe identifier.
	if name := strings.TrimSpace(binding.ProviderName); name != "" && !hasWhitespaceOrControl(name) && !strings.ContainsAny(name, "/\\?#") {
		return name
	}
	return binding.OIDCProviderID.String()
}

// resolveOIDCActorProviderRef prefers the friendly actor provider name and falls back to its UUID when set.
func resolveOIDCActorProviderRef(binding api.GrantOIDCBinding) string {
	// Prefer readable actor_provider_name when Engine populated a safe identifier.
	if name := strings.TrimSpace(binding.ActorProviderName); name != "" && !hasWhitespaceOrControl(name) && !strings.ContainsAny(name, "/\\?#") {
		return name
	}
	// Fall back to non-nil actor_provider_id UUID when present.
	if binding.ActorProviderID != nil && *binding.ActorProviderID != uuid.Nil {
		return binding.ActorProviderID.String()
	}
	return ""
}

// extractNonEmptyEqString extracts a trimmed non-empty string value from an `eq` claim rule.
func extractNonEmptyEqString(rule api.ClaimRule) (string, bool) {
	// Require exact equality operator with a string operand.
	if strings.ToLower(strings.TrimSpace(rule.Op)) != "eq" {
		return "", false
	}
	s, ok := rule.Value.(string)
	// Reject non-string, blank, or whitespace-padded strings so preset lowering never distorts exact matching.
	if !ok || strings.TrimSpace(s) == "" || strings.TrimSpace(s) != s {
		return "", false
	}
	return s, true
}

// extractEqOrInStrings extracts one or more non-empty string values from an `eq` or `in` claim rule.
func extractEqOrInStrings(rule api.ClaimRule) ([]string, bool) {
	// Handle single-value equality shortcuts directly.
	if strings.ToLower(strings.TrimSpace(rule.Op)) == "eq" {
		s, ok := extractNonEmptyEqString(rule)
		// Propagate strict string equality validation.
		if !ok {
			return nil, false
		}
		return []string{s}, true
	}
	// Handle multi-value set membership rules when every candidate is a non-empty string.
	if strings.ToLower(strings.TrimSpace(rule.Op)) == "in" && len(rule.Values) > 0 {
		out := make([]string, 0, len(rule.Values))
		for _, item := range rule.Values {
			s, ok := item.(string)
			// Reject non-string or blank candidates so mixed-type `in` rules stay in trust.oidc.
			if !ok || strings.TrimSpace(s) == "" || strings.TrimSpace(s) != s {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

// writeJSStringOrArrayProperty writes either `key: "val",` or `key: ["a", "b"],`.
func writeJSStringOrArrayProperty(b *strings.Builder, indent, key string, values []string) {
	// Emit a single scalar string literal when only one value is present.
	if len(values) == 1 {
		fmt.Fprintf(b, "%s%s: %s,\n", indent, key, grantJSStringLiteral(values[0]))
		return
	}
	writeJSStringArrayInline(b, indent, key, values)
}

// writeJSStringArrayInline writes `key: ["a", "b"],` on one line.
func writeJSStringArrayInline(b *strings.Builder, indent, key string, values []string) {
	quoted := make([]string, len(values))
	for i, val := range values {
		quoted[i] = grantJSStringLiteral(val)
	}
	fmt.Fprintf(b, "%s%s: [%s],\n", indent, key, strings.Join(quoted, ", "))
}

// writeJSStringArrayMultiline writes a formatted multi-line string array property.
func writeJSStringArrayMultiline(b *strings.Builder, indent, key string, values []string) {
	fmt.Fprintf(b, "%s%s: [\n", indent, key)
	for _, val := range values {
		fmt.Fprintf(b, "%s  %s,\n", indent, grantJSStringLiteral(val))
	}
	fmt.Fprintf(b, "%s],\n", indent)
}

// writeJSStringMapProperty writes a deterministic sorted `{ key: "value" }` object property.
func writeJSStringMapProperty(b *strings.Builder, indent, key string, values map[string]string) {
	fmt.Fprintf(b, "%s%s: {\n", indent, key)
	for _, k := range sortedMapKeys(values) {
		fmt.Fprintf(b, "%s  %s: %s,\n", indent, formatJSObjectKey(k), grantJSStringLiteral(values[k]))
	}
	fmt.Fprintf(b, "%s},\n", indent)
}

// writeJSScalarMapProperty writes a deterministic sorted `{ key: scalar }` object property for `trust.oidc({ claims })`.
func writeJSScalarMapProperty(b *strings.Builder, indent, key string, values map[string]any) {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(b, "%s%s: {\n", indent, key)
	for _, k := range keys {
		formatted, _ := formatJSScalar(values[k])
		fmt.Fprintf(b, "%s  %s: %s,\n", indent, formatJSObjectKey(k), formatted)
	}
	fmt.Fprintf(b, "%s},\n", indent)
}

// writeJSClaimRulesProperty writes a `claimRules` or `actorClaimRules` TypeScript array literal.
func writeJSClaimRulesProperty(b *strings.Builder, indent, key string, rules []api.ClaimRule) {
	fmt.Fprintf(b, "%s%s: [\n", indent, key)
	for _, rule := range rules {
		fmt.Fprintf(b, "%s  %s,\n", indent, formatJSClaimRuleObject(rule))
	}
	fmt.Fprintf(b, "%s],\n", indent)
}

// formatJSClaimRuleObject formats one ClaimRule as `{ claim?/path?, op, value?/values? }`.
func formatJSClaimRuleObject(rule api.ClaimRule) string {
	fields := make([]string, 0, 3)
	// Emit either literal top-level claim key or nested path segment array.
	if len(rule.Path) > 0 {
		quoted := make([]string, len(rule.Path))
		for i, seg := range rule.Path {
			quoted[i] = grantJSStringLiteral(seg)
		}
		fields = append(fields, "path: ["+strings.Join(quoted, ", ")+"]")
	} else if rule.Claim != "" {
		fields = append(fields, "claim: "+grantJSStringLiteral(rule.Claim))
	}
	fields = append(fields, "op: "+grantJSStringLiteral(strings.ToLower(strings.TrimSpace(rule.Op))))
	// Emit `values` array for `in` rules or scalar `value` for eq/contains/prefix rules.
	if len(rule.Values) > 0 {
		items := make([]string, len(rule.Values))
		for i, v := range rule.Values {
			formatted, ok := formatJSScalar(v)
			// Fall back to string representation defensively if an unexpected JSON type appears.
			if !ok {
				formatted = grantJSStringLiteral(fmt.Sprint(v))
			}
			items[i] = formatted
		}
		fields = append(fields, "values: ["+strings.Join(items, ", ")+"]")
	} else if rule.Value != nil {
		formatted, ok := formatJSScalar(rule.Value)
		// Fall back to string representation defensively if an unexpected JSON type appears.
		if !ok {
			formatted = grantJSStringLiteral(fmt.Sprint(rule.Value))
		}
		fields = append(fields, "value: "+formatted)
	}
	return "{ " + strings.Join(fields, ", ") + " }"
}

// formatJSScalar formats a string, boolean, or whole integer into a static TypeScript literal accepted by ParseGrantSource.
func formatJSScalar(val any) (string, bool) {
	// Accept only the three static scalar types parsed by configfile.parseJSScalarLiteral.
	switch typed := val.(type) {
	case string:
		return grantJSStringLiteral(typed), true
	case bool:
		return strconv.FormatBool(typed), true
	case int:
		return strconv.Itoa(typed), true
	case int64:
		return strconv.FormatInt(typed, 10), true
	case float64:
		// JSON decoding produces float64; accept whole finite integers matching parseJSIntLiteral.
		if !math.IsNaN(typed) && !math.IsInf(typed, 0) && math.Trunc(typed) == typed {
			return strconv.FormatInt(int64(typed), 10), true
		}
		return "", false
	default:
		return "", false
	}
}

// formatJSObjectKey renders simple ASCII identifiers bare and quotes keys with dashes, slashes, or punctuation.
func formatJSObjectKey(key string) string {
	// Bare keys are valid only for non-empty ASCII identifiers starting with letter or underscore.
	if isSimpleJSIdentifier(key) {
		return key
	}
	return grantJSStringLiteral(key)
}

// isSimpleJSIdentifier reports whether s is a safe unquoted TypeScript object property name.
func isSimpleJSIdentifier(s string) bool {
	// Reject empty keys before indexing the first rune.
	if s == "" {
		return false
	}
	for i, r := range s {
		isLetter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		// First character must be a letter or underscore; subsequent characters may include digits.
		if (i == 0 && !isLetter) || (i > 0 && !isLetter && !isDigit) || r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

// grantJSStringLiteral encodes s as an ECMAScript-safe double-quoted TypeScript/JSON string without HTML-escaping angle brackets or ampersands.
func grantJSStringLiteral(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	raw := strings.TrimSuffix(buf.String(), "\n")
	return strings.NewReplacer("\u2028", `\u2028`, "\u2029", `\u2029`).Replace(raw)
}

// marshalCompactJSONNoEscape encodes v as compact JSON without HTML-escaping `<`, `>`, or `&`.
func marshalCompactJSONNoEscape(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// Propagate encoding failures fail-closed.
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// sortedMapKeys returns map keys in deterministic ascending lexicographic order.
func sortedMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
