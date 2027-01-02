package cmd

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/Usefused/cli/internal/api"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const (
	defaultExecutionTokenEnv   = "FUSED_EXECUTION_TOKEN"
	maxExecutionTokenStdinRead = 8192
)

var validEnvVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// getRuntimeAPIClient initializes a runtime-only API client using only Engine URL (never X-API-Key).
func getRuntimeAPIClient() (*api.Client, error) {
	rawURL, err := GetEngineURL()
	// Runtime calls still require a configured Engine URL.
	if err != nil {
		return nil, err
	}
	engineURL, err := validateSDKInvokeEngineURL(rawURL)
	// Reject malformed Engine URLs or embedded credentials before transmitting bearer tokens.
	if err != nil {
		return nil, err
	}
	return api.NewClientWithOptions(engineURL, "", api.ClientOptions{
		Context:         executionContext,
		Timeout:         RequestTimeout,
		RequestID:       RequestID,
		DisableProgress: nonInteractive(),
	}), nil
}

// readExecutionTokenSecret reads an Execution Token from stdin or a validated environment variable
// without accepting raw secrets on the command line or reflecting invalid flag input in errors.
func readExecutionTokenSecret(cmd *cobra.Command, envFlagName, stdinFlagName string) (string, error) {
	fromStdin, err := cmd.Flags().GetBool(stdinFlagName)
	// Propagate unexpected flag read errors fail-closed.
	if err != nil {
		return "", err
	}
	// Reject mutually exclusive stdin and env-var flags so operators never wonder which source won.
	if fromStdin && cmd.Flags().Changed(envFlagName) {
		return "", fmt.Errorf("--%s and --%s cannot be combined", envFlagName, stdinFlagName)
	}
	// Stdin mode reads one bounded secret directly for shell pipelines without exposing env vars.
	if fromStdin {
		return readExecutionTokenFromStdin(cmd.InOrStdin())
	}
	envVarName, err := cmd.Flags().GetString(envFlagName)
	// Propagate unexpected flag read errors fail-closed.
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(envVarName)
	// Validate strict POSIX env-var syntax without echoing raw values that might be an accidental token secret.
	if !validEnvVarNamePattern.MatchString(name) {
		return "", fmt.Errorf("--%s must name a valid environment variable (do not pass a raw token value)", envFlagName)
	}
	// Return the trimmed token when present in the selected environment variable.
	if token := strings.TrimSpace(os.Getenv(name)); token != "" {
		return token, nil
	}
	return "", fmt.Errorf("Fused execution token is not set in %s; set %s or pass --%s", name, name, envFlagName)
}

// readExecutionTokenFromStdin reads one bounded Execution Token from stdin without leaking its value.
func readExecutionTokenFromStdin(stdin io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(stdin, maxExecutionTokenStdinRead+1))
	// Surface I/O failures instead of treating partial stdin reads as a valid secret.
	if err != nil {
		return "", fmt.Errorf("read execution token from stdin: %w", err)
	}
	// Enforce a strict byte ceiling so unbounded stdin cannot exhaust memory.
	if len(data) > maxExecutionTokenStdinRead {
		return "", errors.New("execution token from stdin exceeds maximum size")
	}
	token := strings.TrimSpace(string(data))
	// Reject empty stdin input fail-closed.
	if token == "" {
		return "", errors.New("execution token from stdin is empty")
	}
	return token, nil
}

// parseSafeIdentifierArg validates a positional resource name argument (no whitespace, control runes, or path delimiters).
func parseSafeIdentifierArg(argName, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	// Reject blank, traversal, path-delimited, or control-bearing names locally.
	if trimmed == "" || trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "/\\?#") || hasWhitespaceOrControl(trimmed) {
		return "", fmt.Errorf("%s must be a non-empty identifier without whitespace or path separators", argName)
	}
	return trimmed, nil
}

// parseSafePathRefArg validates a positional name-or-UUID path argument fail-closed.
func parseSafePathRefArg(argName, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	// Reject blank positional arguments before touching credentials or Engine URLs.
	if trimmed == "" {
		return "", fmt.Errorf("%s is required", argName)
	}
	// Canonicalize valid UUIDs and reject the all-zero nil UUID explicitly.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		// Nil UUIDs never match persisted Fused resources.
		if parsed == uuid.Nil {
			return "", fmt.Errorf("%s cannot be the nil UUID", argName)
		}
		return parsed.String(), nil
	}
	// Reject path traversal, separators, query/fragment delimiters, whitespace, and control runes.
	if trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "/\\?#") || hasWhitespaceOrControl(trimmed) {
		return "", fmt.Errorf("%s must be a valid name or non-nil UUID", argName)
	}
	return trimmed, nil
}

// parseServiceOwnerRefArg validates a plain service slug, provider-qualified @provider/slug, or non-nil UUID fail-closed.
func parseServiceOwnerRefArg(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	// Reject blank service references before touching credentials or Engine routes.
	if trimmed == "" {
		return "", errors.New("service-slug-or-id is required")
	}
	// Canonicalize valid UUIDs and reject the all-zero nil UUID explicitly.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		// Nil UUIDs never identify a persisted workspace service.
		if parsed == uuid.Nil {
			return "", errors.New("service-slug-or-id cannot be the nil UUID")
		}
		return parsed.String(), nil
	}
	// Reject traversal tokens, backslashes, query/fragment delimiters, whitespace, and control runes unconditionally.
	if trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "\\?#") || hasWhitespaceOrControl(trimmed) {
		return "", errors.New("service-slug-or-id must be a valid service slug, @provider/slug, or non-nil UUID")
	}
	// Admit '/' only inside canonical two-segment @provider/slug references.
	if strings.Contains(trimmed, "/") {
		// Reject arbitrary path segments, extra slashes, empty provider/slug parts, or extra '@' characters.
		if !isCanonicalScopedServiceRef(trimmed) {
			return "", errors.New("service-slug-or-id must be a valid service slug, @provider/slug, or non-nil UUID")
		}
		return trimmed, nil
	}
	return trimmed, nil
}

// isCanonicalScopedServiceRef reports whether trimmed is a safe two-segment `@provider/slug` service reference.
func isCanonicalScopedServiceRef(trimmed string) bool {
	// Provider-qualified service references must start with '@'.
	if !strings.HasPrefix(trimmed, "@") {
		return false
	}
	provider, slug, hasSlash := strings.Cut(trimmed[1:], "/")
	// Require non-empty provider and slug segments without nested slashes or extra '@' delimiters.
	if !hasSlash || provider == "" || slug == "" || strings.Contains(slug, "/") || strings.Contains(provider, "@") || strings.Contains(slug, "@") {
		return false
	}
	// Reject dot-only segments even when prefixed with '@'.
	if provider == "." || provider == ".." || slug == "." || slug == ".." {
		return false
	}
	return true
}

// parseOptionalTeamFlag reads and validates an optional `--team` / `--owner-team` flag fail-closed when supplied.
func parseOptionalTeamFlag(cmd *cobra.Command, flagName string) (string, error) {
	// Return empty when omitted so callers do not force a team filter or override.
	if !cmd.Flags().Changed(flagName) {
		return "", nil
	}
	raw, err := cmd.Flags().GetString(flagName)
	// Propagate unexpected pflag read errors fail-closed.
	if err != nil {
		return "", err
	}
	return validateTeamFlagValue(flagName, raw)
}

// validateTeamFlagValue enforces non-empty, non-nil UUID or control-free slug syntax on team flags.
func validateTeamFlagValue(flagName, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	// Explicit blank team values must fail closed instead of silently clearing or widening scope.
	if trimmed == "" {
		return "", fmt.Errorf("--%s cannot be empty", flagName)
	}
	// Canonicalize valid UUIDs and reject the all-zero nil UUID explicitly.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		// Nil UUIDs never identify a persisted workspace team.
		if parsed == uuid.Nil {
			return "", fmt.Errorf("--%s cannot be the nil UUID", flagName)
		}
		return parsed.String(), nil
	}
	// Reject whitespace and control characters so team slugs remain safe in JSON bodies and query params.
	if hasWhitespaceOrControl(trimmed) {
		return "", fmt.Errorf("--%s must be a valid team slug or non-nil UUID", flagName)
	}
	return trimmed, nil
}

// hasWhitespaceOrControl reports whether value contains any Unicode whitespace or control character.
func hasWhitespaceOrControl(value string) bool {
	for _, r := range value {
		// Reject whitespace and non-printable control runes fail-closed.
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// parseRequiredNonEmptyStringFlag reads a required string flag and fails closed when absent or blank.
func parseRequiredNonEmptyStringFlag(cmd *cobra.Command, name string) (string, error) {
	// Require explicit flag presence so callers cannot omit mandatory arguments silently.
	if !cmd.Flags().Changed(name) {
		return "", fmt.Errorf("--%s is required", name)
	}
	raw, err := cmd.Flags().GetString(name)
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(raw)
	// Reject explicit whitespace-only or blank values fail-closed.
	if trimmed == "" {
		return "", fmt.Errorf("--%s cannot be empty", name)
	}
	return trimmed, nil
}

// parseOptionalNonEmptyStringFlag reads an optional text flag and rejects explicit empty values fail-closed.
func parseOptionalNonEmptyStringFlag(cmd *cobra.Command, name string) (string, error) {
	// Return empty only when the flag was omitted so explicit blank strings cannot pass silently.
	if !cmd.Flags().Changed(name) {
		return "", nil
	}
	raw, err := cmd.Flags().GetString(name)
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(raw)
	// Explicitly supplying whitespace or an empty string fails closed rather than dropping the flag.
	if trimmed == "" {
		return "", fmt.Errorf("--%s cannot be empty", name)
	}
	return trimmed, nil
}

// parseRequiredPathRefFlag reads a required name-or-UUID string flag and validates it fail-closed.
func parseRequiredPathRefFlag(cmd *cobra.Command, name string) (string, error) {
	raw, err := parseRequiredNonEmptyStringFlag(cmd, name)
	// Propagate missing or blank required flag errors immediately.
	if err != nil {
		return "", err
	}
	return parseSafePathRefArg("--"+name, raw)
}

// parseOptionalPathRefFlag reads an optional name-or-UUID string flag and validates it fail-closed when supplied.
func parseOptionalPathRefFlag(cmd *cobra.Command, name string) (string, error) {
	// Return empty only when the flag was omitted so explicit blank values fail closed.
	if !cmd.Flags().Changed(name) {
		return "", nil
	}
	raw, err := parseRequiredNonEmptyStringFlag(cmd, name)
	// Reject explicit empty flag values immediately.
	if err != nil {
		return "", err
	}
	return parseSafePathRefArg("--"+name, raw)
}

// parseOptionalBoolFlag forwards a boolean flag pointer only when the caller explicitly passed the flag.
func parseOptionalBoolFlag(cmd *cobra.Command, name string) (*bool, error) {
	// Omit unchanged flags so Engine applies its secure defaults.
	if !cmd.Flags().Changed(name) {
		return nil, nil
	}
	val, err := cmd.Flags().GetBool(name)
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return nil, err
	}
	return &val, nil
}

// parseTrimmedStringSliceFlag reads a StringSlice flag, trims entries, and rejects blank items.
func parseTrimmedStringSliceFlag(cmd *cobra.Command, name string) ([]string, error) {
	// Return nil when omitted so JSON omitempty preserves Engine or Grant defaults.
	if !cmd.Flags().Changed(name) {
		return nil, nil
	}
	values, err := cmd.Flags().GetStringSlice(name)
	// Propagate pflag errors fail-closed.
	if err != nil {
		return nil, err
	}
	// Reject explicitly supplied empty slices (such as `--allow ""`) instead of silently omitting the flag.
	if len(values) == 0 {
		return nil, fmt.Errorf("--%s cannot be empty", name)
	}
	out := make([]string, 0, len(values))
	for _, raw := range values {
		trimmed := strings.TrimSpace(raw)
		// Reject blank entries such as `--allow ""` or trailing commas.
		if trimmed == "" {
			return nil, fmt.Errorf("--%s cannot contain empty values", name)
		}
		out = append(out, trimmed)
	}
	return out, nil
}

// parseTransportsFlag validates optional --transport values against {runtime, mcp, webhooks}.
func parseTransportsFlag(cmd *cobra.Command) ([]string, error) {
	// Return nil when omitted so requests inherit Grant or parent transports.
	if !cmd.Flags().Changed("transport") {
		return nil, nil
	}
	values, err := parseTrimmedStringSliceFlag(cmd, "transport")
	// Reject blank entries before transport membership validation.
	if err != nil {
		return nil, err
	}
	// Reject explicit empty lists because a token with zero transports cannot execute anything.
	if len(values) == 0 {
		return nil, errors.New("--transport requires at least one of runtime, mcp, or webhooks")
	}
	out := make([]string, 0, len(values))
	for _, raw := range values {
		normalized := strings.ToLower(raw)
		// Admit only Fused's three supported runtime transport planes.
		switch normalized {
		case "runtime", "mcp", "webhooks":
			out = append(out, normalized)
		default:
			return nil, fmt.Errorf("unsupported --transport %q: choose runtime, mcp, or webhooks", raw)
		}
	}
	return out, nil
}

// parseBucketRefFlag interprets --bucket as either an explicit non-nil UUID or a friendly bucket name.
func parseBucketRefFlag(cmd *cobra.Command, name string) (*uuid.UUID, string, error) {
	// Omitted bucket flag leaves Engine default bucket resolution intact.
	if !cmd.Flags().Changed(name) {
		return nil, "", nil
	}
	raw, err := cmd.Flags().GetString(name)
	// Propagate flag read errors fail-closed.
	if err != nil {
		return nil, "", err
	}
	trimmed := strings.TrimSpace(raw)
	// Explicitly passing a blank bucket value must fail closed instead of silently clearing the override.
	if trimmed == "" {
		return nil, "", fmt.Errorf("--%s cannot be empty", name)
	}
	// Send valid UUIDs via default_bucket_id and friendly names via default_bucket to match Engine's API.
	if parsed, parseErr := uuid.Parse(trimmed); parseErr == nil {
		// Reject the all-zero nil UUID explicitly.
		if parsed == uuid.Nil {
			return nil, "", fmt.Errorf("--%s cannot be the nil UUID", name)
		}
		return &parsed, "", nil
	}
	return nil, trimmed, nil
}

// parseKeyValueArrayFlag parses repeatable `key=value` flags into a map while rejecting duplicates.
func parseKeyValueArrayFlag(cmd *cobra.Command, name string) (map[string]string, error) {
	// Return nil when omitted so omitempty preserves Engine or Grant defaults.
	if !cmd.Flags().Changed(name) {
		return nil, nil
	}
	entries, err := cmd.Flags().GetStringArray(name)
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(entries))
	for idx, entry := range entries {
		key, val, ok := strings.Cut(entry, "=")
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		// Require an explicit non-empty key=value pair so typos never silently truncate.
		if !ok || key == "" || val == "" {
			return nil, fmt.Errorf("--%s %d: expected key=value", name, idx+1)
		}
		// Reject duplicate keys pointing to conflicting values instead of silently last-write-winning.
		if existing, dup := out[key]; dup && existing != val {
			return nil, fmt.Errorf("--%s %d: conflicting duplicate key %q", name, idx+1, key)
		}
		out[key] = val
	}
	return out, nil
}

// parseOptionalSecondsOrDurationInt64Flag parses an optional positive lifetime given as either
// whole seconds (for example "300") or a whole-second Go duration (for example "15m").
func parseOptionalSecondsOrDurationInt64Flag(cmd *cobra.Command, name string) (*int64, error) {
	// Return nil only when omitted so explicit blank values fail closed.
	if !cmd.Flags().Changed(name) {
		return nil, nil
	}
	raw, err := cmd.Flags().GetString(name)
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(raw)
	// Reject explicit empty duration values immediately.
	if trimmed == "" {
		return nil, fmt.Errorf("--%s cannot be empty", name)
	}
	// Accept pure positive integer seconds first (matching `--expires-in 300`).
	if secs, parseErr := strconv.ParseInt(trimmed, 10, 64); parseErr == nil {
		// Reject zero or negative second counts locally.
		if secs <= 0 {
			return nil, fmt.Errorf("--%s must be a positive number of seconds", name)
		}
		return &secs, nil
	}
	duration, err := time.ParseDuration(trimmed)
	// Otherwise require a positive whole-second Go duration string (for example "15m").
	if err != nil || duration <= 0 || duration%time.Second != 0 {
		return nil, fmt.Errorf("--%s must be a positive number of seconds or whole-second duration", name)
	}
	secs := int64(duration / time.Second)
	return &secs, nil
}

// parseOptionalSecondsOrDurationIntFlag parses an optional positive lifetime fitting in int32 seconds.
func parseOptionalSecondsOrDurationIntFlag(cmd *cobra.Command, name string) (*int, error) {
	secs64, err := parseOptionalSecondsOrDurationInt64Flag(cmd, name)
	// Propagate parse errors or absent flags unchanged.
	if err != nil || secs64 == nil {
		return nil, err
	}
	// Enforce Engine's 32-bit integer column ceiling locally.
	if *secs64 > math.MaxInt32 {
		return nil, fmt.Errorf("--%s exceeds maximum supported duration", name)
	}
	val := int(*secs64)
	return &val, nil
}

// parseOptionalPositiveIntFlag reads an optional integer flag and enforces positivity when explicitly supplied.
func parseOptionalPositiveIntFlag(cmd *cobra.Command, name string) (*int, error) {
	// Omit unchanged flags so Engine or Grant ceilings remain inherited.
	if !cmd.Flags().Changed(name) {
		return nil, nil
	}
	val, err := cmd.Flags().GetInt(name)
	// Reject zero or negative limits locally.
	if err != nil || val <= 0 {
		return nil, fmt.Errorf("--%s must be a positive integer", name)
	}
	return &val, nil
}

// optionalUUIDFlag parses an optional non-nil UUID string flag.
func optionalUUIDFlag(cmd *cobra.Command, name string) (*uuid.UUID, error) {
	// Return nil only when omitted so an explicit empty flag value fails closed.
	if !cmd.Flags().Changed(name) {
		return nil, nil
	}
	raw, err := cmd.Flags().GetString(name)
	// Propagate flag read errors fail-closed.
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(raw)
	parsed, err := uuid.Parse(trimmed)
	// Reject blank, malformed, or nil UUIDs locally.
	if trimmed == "" || err != nil || parsed == uuid.Nil {
		return nil, fmt.Errorf("--%s must be a valid non-nil UUID", name)
	}
	return &parsed, nil
}

// parseRequiredUUIDArg validates a positional UUID command argument before issuing a request.
func parseRequiredUUIDArg(argName, raw string) (uuid.UUID, error) {
	parsed, err := uuid.Parse(strings.TrimSpace(raw))
	// Require a valid non-nil UUID so path parameters remain exact.
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, fmt.Errorf("%s must be a valid non-nil UUID", argName)
	}
	return parsed, nil
}

// readBoundedTextFile reads a local UTF-8 text file up to maxBytes and rejects missing, empty, or oversized files.
func readBoundedTextFile(flagName, path string, maxBytes int64) (string, error) {
	file, err := os.Open(path)
	// Surface open errors cleanly without leaking sensitive file contents.
	if err != nil {
		return "", fmt.Errorf("--%s: %w", flagName, err)
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	// Surface read failures instead of accepting partial PEM or JWKS files.
	if err != nil {
		return "", fmt.Errorf("--%s: read file: %w", flagName, err)
	}
	// Enforce the file byte cap so unexpectedly large files cannot exhaust memory.
	if int64(len(data)) > maxBytes {
		return "", fmt.Errorf("--%s exceeds maximum size of %d bytes", flagName, maxBytes)
	}
	trimmed := strings.TrimSpace(string(data))
	// Reject empty or whitespace-only files fail-closed.
	if trimmed == "" {
		return "", fmt.Errorf("--%s file is empty", flagName)
	}
	return trimmed, nil
}

// writeCreatedExecutionTokenHuman renders concise human-readable output for one-time break-glass static token issuance.
func writeCreatedExecutionTokenHuman(out io.Writer, grantRef string, tok *api.ExecutionTokenResponse) error {
	fmt.Fprintf(out, "Token ID: %s\n", tok.ID)
	fmt.Fprintf(out, "Name: %s\n", tok.Name)
	fmt.Fprintf(out, "Token: %s\n", tok.Token)
	// Print resolved transports when returned by Engine.
	if len(tok.Transports) > 0 {
		fmt.Fprintf(out, "Transports: %s\n", strings.Join(tok.Transports, ","))
	}
	// Print explicit expiration boundary when the token is time-limited.
	if tok.ExpiresAt != nil {
		fmt.Fprintf(out, "Expires: %s\n", tok.ExpiresAt.UTC().Format(time.RFC3339))
	}
	// Warn that the secret cannot be displayed again before printing the reusable command.
	if _, err := fmt.Fprintln(out, "Make sure to copy it now; it won't be shown again."); err != nil {
		return err
	}
	_, err := fmt.Fprintf(out, "Reuse command: %s\n", formatIssuedStaticMintCommand(grantRef, *tok))
	return err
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
		// Skip empty entries defensively so formatted flags never carry blank arguments.
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out
}

// writeExecutionTokenTable renders a compact metadata-only tabwriter table and per-token reusable mint commands for `grant tokens`.
func writeExecutionTokenTable(out io.Writer, grantRef string, tokens []api.ExecutionTokenSummary, now time.Time) error {
	writer := tabwriter.NewWriter(out, 0, 8, 2, ' ', 0)
	fmt.Fprintln(writer, "ID\tNAME\tPARENT_ID\tTRANSPORTS\tDELEGATE\tSTATUS\tEXPIRES\tCREATED")
	for _, tok := range tokens {
		parent := "-"
		// Render parent token UUID for depth-1 substitutes and '-' for root static tokens.
		if tok.ParentTokenID != nil {
			parent = tok.ParentTokenID.String()
		}
		fmt.Fprintf(
			writer,
			"%s\t%s\t%s\t%s\t%t\t%s\t%s\t%s\n",
			tok.ID,
			tok.Name,
			parent,
			strings.Join(tok.Transports, ","),
			tok.CanDelegate,
			executionTokenLifecycleStatus(tok, now),
			executionTokenExpiryLabel(tok.ExpiresAt),
			tok.CreatedAt.UTC().Format(time.RFC3339),
		)
	}
	// Flush the summary table before appending per-token reusable CLI commands.
	if err := writer.Flush(); err != nil {
		return err
	}
	printedHeader := false
	for _, tok := range tokens {
		// Depth-1 substitute tokens are derived programmatically via the SDK, not `grant mint --static`.
		if tok.ParentTokenID != nil {
			continue
		}
		// Separate the reusable command section cleanly from the table once when at least one root static token exists.
		if !printedHeader {
			// Preserve clean spacing between the table and reusable commands.
			if _, err := fmt.Fprintln(out); err != nil {
				return err
			}
			printedHeader = true
		}
		label := strings.TrimSpace(tok.Name)
		// Fall back to token UUID when an older record omits a human label.
		if label == "" {
			label = tok.ID.String()
		}
		// Print the exact reusable static mint command for both active and revoked root tokens without revealing secrets.
		if _, err := fmt.Fprintf(out, "Reuse command (%s): %s\n", label, formatGrantStaticMintCommand(grantRef, tok)); err != nil {
			return err
		}
	}
	return nil
}

// executionTokenLifecycleStatus derives active, expired, or revoked status from token timestamps.
func executionTokenLifecycleStatus(tok api.ExecutionTokenSummary, now time.Time) string {
	// Revocation takes precedence over expiry because it permanently terminates lineage.
	if tok.RevokedAt != nil {
		return "revoked"
	}
	// Tokens past their absolute expiry timestamp are no longer usable.
	if tok.ExpiresAt != nil && !tok.ExpiresAt.After(now) {
		return "expired"
	}
	return "active"
}

// executionTokenExpiryLabel formats an optional RFC 3339 expiry timestamp or "never".
func executionTokenExpiryLabel(expiresAt *time.Time) string {
	// Absent expiry indicates a non-expiring static token.
	if expiresAt == nil {
		return "never"
	}
	return expiresAt.UTC().Format(time.RFC3339)
}

// resetLocalCommandFlags restores command-owned pflag state after each execution so repeated
// in-process Cobra invocations (such as test suites) never inherit flags from an earlier run.
func resetLocalCommandFlags(cmd *cobra.Command) {
	cmd.LocalNonPersistentFlags().VisitAll(func(flag *pflag.Flag) {
		// Clear slice and array flags via SliceValue.Replace so default "[]" is not appended as an element.
		if sliceVal, ok := flag.Value.(pflag.SliceValue); ok {
			_ = sliceVal.Replace(nil)
		} else {
			_ = flag.Value.Set(flag.DefValue)
		}
		flag.Changed = false
	})
}
