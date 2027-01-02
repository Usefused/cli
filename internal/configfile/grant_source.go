package configfile

import (
	"crypto/sha256"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

const (
	maxGrantSourceBytes     = 256 * 1024
	maxGrantNameLength      = 128
	maxGrantClaimRules      = 32
	maxGrantClaimInValues   = 64
	defaultGitHubProviderID = "github-actions"
	defaultGCPProviderID    = "gcp"
)

// grantConfigKey constructs the deterministic config key for one Execution Grant declaration.
func grantConfigKey(name string) string {
	return fmt.Sprintf("%s:%s", KindGrant, name)
}

// ParseGrantSource parses a standalone `.ts` Execution Grant (`fused/grants/*.ts`) into a validated ParsedConfig.
func ParseGrantSource(data []byte, sourcePath string) (*ParsedConfig, error) {
	return parseGrantSource(data, sourcePath)
}

// parseGrantSource parses a standalone `.ts` Execution Grant (`fused/grants/*.ts`) into a validated GrantConfig.
func parseGrantSource(data []byte, sourcePath string) (*ParsedConfig, error) {
	// Reject empty grant files fail-closed before scanning TypeScript syntax.
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, fmt.Errorf("Grant source %s must not be empty", sourcePath)
	}
	// Bound local source allocation before scanning or parsing nested structures.
	if len(data) > maxGrantSourceBytes {
		return nil, fmt.Errorf("Grant source %s exceeds maximum size of %d bytes", sourcePath, maxGrantSourceBytes)
	}

	stripped, codeOnly, err := scanTypeScript(string(data))
	// Reject unterminated comments, strings, or template expressions before extracting grant configuration.
	if err != nil {
		return nil, fmt.Errorf("failed to scan Grant source %s: %w", sourcePath, err)
	}

	grantCfg, err := extractGrantDeclaration(stripped, codeOnly)
	// Missing or dynamic grant(...) declarations fail closed so plan diffs remain deterministic.
	if err != nil {
		return nil, fmt.Errorf("invalid Grant declaration in %s: %w", sourcePath, err)
	}

	hash := sha256.Sum256(data)
	parsed := &ParsedConfig{
		Kind:       KindGrant,
		Path:       sourcePath,
		ConfigKey:  grantConfigKey(grantCfg.Name),
		SourceHash: fmt.Sprintf("sha256:%x", hash),
		Grant:      grantCfg,
	}
	// Enforce all semantic Grant invariants identically across TypeScript and YAML declarations.
	if err := validateConfig(parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

// extractGrantDeclaration locates `export default grant("<name>", { ... })` and lowers it into GrantConfig.
func extractGrantDeclaration(stripped, codeOnly string) (*GrantConfig, error) {
	argsStart, err := findExportDefaultCallArgsStart(codeOnly, "grant", `export default grant("<name>", { ... })`)
	// Require exactly one unambiguous `export default grant(` entry point.
	if err != nil {
		return nil, err
	}
	pos := skipSpaces(stripped, argsStart)
	name, nextPos, err := parseJSStringLiteral(stripped, pos)
	// First argument must be a static Grant name string literal.
	if err != nil {
		return nil, fmt.Errorf("first argument to grant(...) must be a static name string literal: %w", err)
	}
	pos = skipSpaces(stripped, nextPos)
	// Require comma separating grant name and configuration object.
	if pos >= len(stripped) || stripped[pos] != ',' {
		return nil, fmt.Errorf("expected ',' after Grant name")
	}
	pos = skipSpaces(stripped, pos+1)

	cfg := &GrantConfig{
		BaseConfig: BaseConfig{
			APIVersion: APIVersionV1,
			Kind:       KindGrant,
		},
		Name: name,
	}
	afterObj, err := parseGrantOptionsObject(stripped, pos, cfg)
	// Reject malformed options, dynamic values, or unknown keys fail-closed.
	if err != nil {
		return nil, err
	}
	pos = skipSpaces(stripped, afterObj)
	// Allow an optional trailing comma before closing the grant(...) call.
	if pos < len(stripped) && stripped[pos] == ',' {
		pos = skipSpaces(stripped, pos+1)
	}
	// Require closing parenthesis so unexpected extra arguments cannot pass silently.
	if pos >= len(stripped) || stripped[pos] != ')' {
		return nil, fmt.Errorf("expected ')' after Grant options object")
	}
	return cfg, nil
}

// parseGrantOptionsObject parses every static option in `grant(name, { ... })` and rejects unknown or duplicate keys.
func parseGrantOptionsObject(stripped string, start int, cfg *GrantConfig) (int, error) {
	// Options argument must begin with an object literal opening brace.
	if start >= len(stripped) || stripped[start] != '{' {
		return 0, fmt.Errorf("second argument to grant(...) must be an options object literal")
	}
	pos := skipSpaces(stripped, start+1)
	seenKeys := make(map[string]bool)

	for pos < len(stripped) && stripped[pos] != '}' {
		key, afterKey, err := parseJSObjectKey(stripped, pos)
		// Reject computed keys or invalid property names fail-closed.
		if err != nil {
			return 0, fmt.Errorf("invalid property in grant(...) options object: %w", err)
		}
		// Reject duplicate property keys to avoid ambiguous precedence.
		if seenKeys[key] {
			return 0, fmt.Errorf("duplicate option %q in grant(...) options object", key)
		}
		seenKeys[key] = true

		pos = skipSpaces(stripped, afterKey)
		// Require colon separating property name and option value.
		if pos >= len(stripped) || stripped[pos] != ':' {
			return 0, fmt.Errorf("expected ':' after option %q", key)
		}
		pos = skipSpaces(stripped, pos+1)

		afterVal, err := parseGrantOptionValue(stripped, pos, key, cfg)
		// Surface type, range, and unknown-key rejections immediately.
		if err != nil {
			return 0, err
		}
		pos = skipSpaces(stripped, afterVal)
		// Allow comma separator (including optional trailing comma) or closing brace.
		if pos < len(stripped) && stripped[pos] == ',' {
			pos = skipSpaces(stripped, pos+1)
			continue
		}
		// Stop cleanly on closing brace or fail on unexpected tokens.
		if pos < len(stripped) && stripped[pos] == '}' {
			break
		}
		return 0, fmt.Errorf("expected ',' or '}' after option %q", key)
	}
	// Fail closed if the options object never closed.
	if pos >= len(stripped) || stripped[pos] != '}' {
		return 0, fmt.Errorf("unterminated grant(...) options object")
	}
	return pos + 1, nil
}

// parseGrantOptionValue dispatches one `grant(...)` option key to its typed static parser.
func parseGrantOptionValue(stripped string, pos int, key string, cfg *GrantConfig) (int, error) {
	// Dispatch scalar string, collection, boolean, TTL, quota, and trust options explicitly.
	switch key {
	case "bucket", "ownerTeam", "bindingMode", "actorMode":
		return parseGrantStringOption(stripped, pos, key, cfg)
	case "allow", "events", "transports":
		return parseGrantStringSliceOption(stripped, pos, key, cfg)
	case "serviceBuckets", "webhookBuckets", "versionPins":
		return parseGrantStringMapOption(stripped, pos, key, cfg)
	case "capTtlToSubjectExp", "allowStaticTokens", "allowDeveloperMint", "canDelegate":
		return parseGrantBoolOption(stripped, pos, key, cfg)
	case "defaultTtl", "maxTtl", "maxChildTtl":
		return parseGrantTTLOption(stripped, pos, key, cfg)
	case "rateLimitRpm", "concurrencyLimit":
		return parseGrantPositiveIntOption(stripped, pos, key, cfg)
	case "trust":
		bindings, afterTrust, err := parseGrantTrustArray(stripped, pos)
		// Reject malformed trust arrays or unsafe preset declarations fail-closed.
		if err != nil {
			return 0, err
		}
		cfg.OIDCBindings = bindings
		return afterTrust, nil
	default:
		return 0, fmt.Errorf("unsupported option %q in grant(...) options object", key)
	}
}

// parseGrantStringOption parses scalar string options (`bucket`, `ownerTeam`, `bindingMode`, `actorMode`).
func parseGrantStringOption(stripped string, pos int, key string, cfg *GrantConfig) (int, error) {
	val, afterVal, err := parseJSStringLiteral(stripped, pos)
	// Require static string literals for scalar grant metadata.
	if err != nil {
		return 0, fmt.Errorf("option %q must be a static string literal: %w", key, err)
	}
	trimmed := strings.TrimSpace(val)
	// Reject explicit empty string values rather than silently dropping option intent.
	if trimmed == "" {
		return 0, fmt.Errorf("option %q cannot be empty", key)
	}
	// Route each scalar string option to its canonical wire field.
	switch key {
	case "bucket":
		// Route UUID bucket selectors to default_bucket_id and friendly slugs to default_bucket.
		if parsedUUID, uuidErr := uuid.Parse(trimmed); uuidErr == nil {
			// Reject the all-zero nil UUID fail-closed.
			if parsedUUID == uuid.Nil {
				return 0, fmt.Errorf("option %q cannot be the nil UUID", key)
			}
			cfg.DefaultBucketID = parsedUUID.String()
		} else {
			cfg.DefaultBucket = trimmed
		}
	case "ownerTeam":
		cfg.OwnerTeam = trimmed
	case "bindingMode":
		cfg.BindingMode = strings.ToLower(trimmed)
	case "actorMode":
		cfg.ActorMode = strings.ToLower(trimmed)
	}
	return afterVal, nil
}

// parseGrantStringSliceOption parses string array options (`allow`, `events`, `transports`).
func parseGrantStringSliceOption(stripped string, pos int, key string, cfg *GrantConfig) (int, error) {
	items, afterVal, err := parseJSStringArrayLiteral(stripped, pos)
	// Require static string arrays for allowlists, event subscriptions, and transport lists.
	if err != nil {
		return 0, fmt.Errorf("option %q must be a string array: %w", key, err)
	}
	// Assign to the exact target GrantConfig slice.
	switch key {
	case "allow":
		cfg.Allow = items
	case "events":
		cfg.Events = items
	case "transports":
		cfg.Transports = items
	}
	return afterVal, nil
}

// parseGrantStringMapOption parses string-to-string map options (`serviceBuckets`, `webhookBuckets`, `versionPins`).
func parseGrantStringMapOption(stripped string, pos int, key string, cfg *GrantConfig) (int, error) {
	values, afterVal, err := parseJSStringMapLiteral(stripped, pos)
	// Require static string-to-string objects for bucket overrides and version pins.
	if err != nil {
		return 0, fmt.Errorf("option %q must be a string map: %w", key, err)
	}
	// Assign to the exact target GrantConfig map.
	switch key {
	case "serviceBuckets":
		cfg.ServiceBuckets = values
	case "webhookBuckets":
		cfg.WebhookBuckets = values
	case "versionPins":
		cfg.VersionPins = values
	}
	return afterVal, nil
}

// parseGrantBoolOption parses boolean capability flags on a Grant.
func parseGrantBoolOption(stripped string, pos int, key string, cfg *GrantConfig) (int, error) {
	val, afterVal, err := parseJSBoolLiteral(stripped, pos)
	// Require static boolean literals so policy toggles are always explicit in code review.
	if err != nil {
		return 0, fmt.Errorf("option %q must be a boolean literal: %w", key, err)
	}
	b := val
	// Assign to the exact target GrantConfig boolean pointer.
	switch key {
	case "capTtlToSubjectExp":
		cfg.CapTTLToSubjectExp = &b
	case "allowStaticTokens":
		cfg.AllowStaticTokens = &b
	case "allowDeveloperMint":
		cfg.AllowDeveloperMint = &b
	case "canDelegate":
		cfg.CanDelegate = &b
	}
	return afterVal, nil
}

// parseGrantTTLOption parses positive whole-second TTL fields accepting either Go duration strings (`"15m"`) or integer seconds (`900`).
func parseGrantTTLOption(stripped string, pos int, key string, cfg *GrantConfig) (int, error) {
	secs, afterVal, err := parseJSTTLSeconds(stripped, pos)
	// Reject non-positive, fractional, or dynamic TTL expressions fail-closed.
	if err != nil {
		return 0, fmt.Errorf("option %q: %w", key, err)
	}
	val := secs
	// Assign to the exact target GrantConfig TTL pointer.
	switch key {
	case "defaultTtl":
		cfg.DefaultTTLSec = &val
	case "maxTtl":
		cfg.MaxTTLSec = &val
	case "maxChildTtl":
		cfg.MaxChildTTLSec = &val
	}
	return afterVal, nil
}

// parseGrantPositiveIntOption parses positive integer quota ceilings (`rateLimitRpm`, `concurrencyLimit`).
func parseGrantPositiveIntOption(stripped string, pos int, key string, cfg *GrantConfig) (int, error) {
	val64, afterVal, err := parseJSIntLiteral(stripped, pos)
	// Reject non-integer, non-positive, or overflowing quota values fail-closed.
	if err != nil || val64 <= 0 || val64 > math.MaxInt32 {
		return 0, fmt.Errorf("option %q must be a positive integer", key)
	}
	val := int(val64)
	// Assign to the exact target GrantConfig quota pointer.
	switch key {
	case "rateLimitRpm":
		cfg.RateLimitRPM = &val
	case "concurrencyLimit":
		cfg.ConcurrencyLimit = &val
	}
	return afterVal, nil
}

// parseJSTTLSeconds parses a positive whole-second duration from either a string literal (`"15m"`, `"900"`) or integer literal (`900`).
func parseJSTTLSeconds(stripped string, pos int) (int, int, error) {
	// Accept quoted duration strings (for example "15m", "300s", or "900").
	if pos < len(stripped) && (stripped[pos] == '"' || stripped[pos] == '\'') {
		raw, afterVal, err := parseJSStringLiteral(stripped, pos)
		// Propagate malformed string literal errors immediately.
		if err != nil {
			return 0, 0, err
		}
		secs, err := parseDurationOrSecondsInt(raw)
		// Reject blank, fractional, or non-positive TTL strings fail-closed.
		if err != nil {
			return 0, 0, err
		}
		return secs, afterVal, nil
	}
	// Otherwise accept a static positive integer count of seconds.
	secs64, afterVal, err := parseJSIntLiteral(stripped, pos)
	// Reject non-positive or overflowing integer seconds fail-closed.
	if err != nil || secs64 <= 0 || secs64 > math.MaxInt32 {
		return 0, 0, fmt.Errorf("must be a positive whole-second duration string (for example \"15m\") or integer seconds")
	}
	return int(secs64), afterVal, nil
}

// parseDurationOrSecondsInt converts either positive integer seconds or a whole-second Go duration string to int32 seconds.
func parseDurationOrSecondsInt(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	// Reject empty duration strings immediately.
	if trimmed == "" {
		return 0, fmt.Errorf("duration cannot be empty")
	}
	// Accept bare positive whole-second strings first.
	if secs64, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		// Enforce positive int32 bounds matching Engine storage columns.
		if secs64 <= 0 || secs64 > math.MaxInt32 {
			return 0, fmt.Errorf("duration must be a positive number of seconds")
		}
		return int(secs64), nil
	}
	dur, err := time.ParseDuration(trimmed)
	// Require a positive whole-second Go duration string (for example "10m" or "1h").
	if err != nil || dur <= 0 || dur%time.Second != 0 {
		return 0, fmt.Errorf("must be a positive whole-second duration (for example \"10m\" or \"900s\")")
	}
	secs64 := int64(dur / time.Second)
	// Enforce int32 column bounds cleanly.
	if secs64 > math.MaxInt32 {
		return 0, fmt.Errorf("duration exceeds maximum supported seconds")
	}
	return int(secs64), nil
}

// parseGrantTrustArray parses `trust: [ trust.github(...), trust.k8s(...), trust.gcp(...), trust.oidc(...) ]`.
func parseGrantTrustArray(stripped string, start int) ([]GrantOIDCBindingConfig, int, error) {
	// Require opening bracket of the trust binding array.
	if start >= len(stripped) || stripped[start] != '[' {
		return nil, 0, fmt.Errorf("option \"trust\" must be an array of trust.*(...) preset calls")
	}
	pos := skipSpaces(stripped, start+1)
	bindings := make([]GrantOIDCBindingConfig, 0)

	for pos < len(stripped) && stripped[pos] != ']' {
		binding, afterCall, err := parseGrantTrustEntry(stripped, pos)
		// Position-aware errors identify which trust preset failed validation.
		if err != nil {
			return nil, 0, fmt.Errorf("trust[%d]: %w", len(bindings), err)
		}
		bindings = append(bindings, binding)
		pos = skipSpaces(stripped, afterCall)
		// Allow comma separator (including optional trailing comma) or closing bracket.
		if pos < len(stripped) && stripped[pos] == ',' {
			pos = skipSpaces(stripped, pos+1)
			continue
		}
		// Stop cleanly on closing bracket or fail on unexpected tokens.
		if pos < len(stripped) && stripped[pos] == ']' {
			break
		}
		return nil, 0, fmt.Errorf("trust[%d]: expected ',' or ']'", len(bindings)-1)
	}
	// Fail closed on unterminated trust arrays.
	if pos >= len(stripped) || stripped[pos] != ']' {
		return nil, 0, fmt.Errorf("unterminated \"trust\" array")
	}
	return bindings, pos + 1, nil
}

// parseGrantTrustEntry parses one `trust.<preset>({ ... })` call and compiles it into GrantOIDCBindingConfig.
func parseGrantTrustEntry(stripped string, start int) (GrantOIDCBindingConfig, int, error) {
	pos, ok := consumeKeyword(stripped, start, "trust")
	// Require the canonical `trust.<preset>(...)` helper prefix.
	if !ok {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("expected trust.github(...), trust.k8s(...), trust.gcp(...), or trust.oidc(...)")
	}
	pos = skipSpaces(stripped, pos)
	// Require dot property access on the trust helper namespace.
	if pos >= len(stripped) || stripped[pos] != '.' {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("expected '.' after trust")
	}
	pos = skipSpaces(stripped, pos+1)
	preset, afterPreset, err := parseBareJSIdent(stripped, pos)
	// Require a valid preset identifier name directly after `trust.`.
	if err != nil {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("expected trust preset name: %w", err)
	}
	pos = skipSpaces(stripped, afterPreset)
	// Require opening parenthesis of the preset call.
	if pos >= len(stripped) || stripped[pos] != '(' {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("expected '(' after trust.%s", preset)
	}
	pos = skipSpaces(stripped, pos+1)

	var binding GrantOIDCBindingConfig
	var afterObj int
	// Dispatch strictly to the four supported @fused/runtime trust presets.
	switch preset {
	case "github":
		binding, afterObj, err = parseTrustGitHubObject(stripped, pos)
	case "k8s":
		binding, afterObj, err = parseTrustK8sObject(stripped, pos)
	case "gcp":
		binding, afterObj, err = parseTrustGCPObject(stripped, pos)
	case "oidc":
		binding, afterObj, err = parseTrustOIDCObject(stripped, pos)
	default:
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("unsupported trust preset %q; choose github, k8s, gcp, or oidc", preset)
	}
	// Propagate preset option or anti-confused-deputy validation errors immediately.
	if err != nil {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("trust.%s: %w", preset, err)
	}

	pos = skipSpaces(stripped, afterObj)
	// Allow optional trailing comma before closing the preset invocation.
	if pos < len(stripped) && stripped[pos] == ',' {
		pos = skipSpaces(stripped, pos+1)
	}
	// Require closing parenthesis to terminate the trust preset call cleanly.
	if pos >= len(stripped) || stripped[pos] != ')' {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("trust.%s: expected ')' after options object", preset)
	}
	return binding, pos + 1, nil
}

// parseBareJSIdent reads one unquoted JavaScript identifier starting at start.
func parseBareJSIdent(src string, start int) (string, int, error) {
	// Require a valid JavaScript identifier start character.
	if start >= len(src) || !isJSIdentStart(src[start]) {
		return "", 0, fmt.Errorf("expected identifier")
	}
	end := start + 1
	for end < len(src) && isJSIdentPart(src[end]) {
		end++
	}
	return src[start:end], end, nil
}

// parseTrustCommonField parses binding properties shared by every `trust.*` preset (`name`, actor settings, `maxTtl`, `enabled`).
func parseTrustCommonField(stripped string, pos int, key string, binding *GrantOIDCBindingConfig) (int, bool, error) {
	// Handle shared trust-binding metadata keys uniformly across all four presets.
	switch key {
	case "name":
		val, afterVal, err := parseJSStringLiteral(stripped, pos)
		// Require a static non-empty binding name string literal.
		if err != nil || strings.TrimSpace(val) == "" {
			return 0, true, fmt.Errorf("option %q must be a non-empty string literal", key)
		}
		binding.Name = strings.TrimSpace(val)
		return afterVal, true, nil
	case "provider":
		val, afterVal, err := parseJSStringLiteral(stripped, pos)
		// Require a static non-empty OIDC provider identifier literal.
		if err != nil || strings.TrimSpace(val) == "" {
			return 0, true, fmt.Errorf("option %q must be a non-empty string literal", key)
		}
		binding.OIDCProviderID = strings.TrimSpace(val)
		return afterVal, true, nil
	case "actorProvider":
		val, afterVal, err := parseJSStringLiteral(stripped, pos)
		// Require a static non-empty actor OIDC provider identifier.
		if err != nil || strings.TrimSpace(val) == "" {
			return 0, true, fmt.Errorf("option %q must be a non-empty string literal", key)
		}
		binding.ActorProviderID = strings.TrimSpace(val)
		return afterVal, true, nil
	case "actorAudience":
		val, afterVal, err := parseJSStringLiteral(stripped, pos)
		// Require a static non-empty actor expected audience string.
		if err != nil || strings.TrimSpace(val) == "" {
			return 0, true, fmt.Errorf("option %q must be a non-empty string literal", key)
		}
		binding.ActorExpectedAudience = strings.TrimSpace(val)
		return afterVal, true, nil
	case "actorClaimKey":
		val, afterVal, err := parseJSStringLiteral(stripped, pos)
		// Require a static non-empty actor end-user claim key.
		if err != nil || strings.TrimSpace(val) == "" {
			return 0, true, fmt.Errorf("option %q must be a non-empty string literal", key)
		}
		binding.ActorEndUserRefClaim = strings.TrimSpace(val)
		return afterVal, true, nil
	case "actorClaimRules":
		rules, afterVal, err := parseClaimRulesArray(stripped, pos)
		// Reject malformed actor claim predicate arrays fail-closed.
		if err != nil {
			return 0, true, fmt.Errorf("option %q: %w", key, err)
		}
		binding.ActorClaimRules = rules
		return afterVal, true, nil
	case "maxTtl":
		secs, afterVal, err := parseJSTTLSeconds(stripped, pos)
		// Reject non-positive or malformed binding TTL overrides fail-closed.
		if err != nil {
			return 0, true, fmt.Errorf("option %q: %w", key, err)
		}
		val := secs
		binding.MaxTTLOverrideSec = &val
		return afterVal, true, nil
	case "enabled":
		val, afterVal, err := parseJSBoolLiteral(stripped, pos)
		// Require a static boolean literal for binding enabled state.
		if err != nil {
			return 0, true, fmt.Errorf("option %q must be a boolean literal: %w", key, err)
		}
		b := val
		binding.Enabled = &b
		return afterVal, true, nil
	default:
		return pos, false, nil
	}
}

// walkJSObjectFields iterates properties of a `{ ... }` object literal, rejecting duplicate keys and syntax errors fail-closed.
func walkJSObjectFields(stripped string, start int, onField func(key string, valPos int) (int, error)) (int, error) {
	// Require opening brace before iterating object properties.
	if start >= len(stripped) || stripped[start] != '{' {
		return 0, fmt.Errorf("expected options object literal")
	}
	pos := skipSpaces(stripped, start+1)
	seen := make(map[string]bool)

	for pos < len(stripped) && stripped[pos] != '}' {
		key, afterKey, err := parseJSObjectKey(stripped, pos)
		// Reject computed keys or invalid property names fail-closed.
		if err != nil {
			return 0, fmt.Errorf("invalid property name: %w", err)
		}
		// Reject duplicate property keys to prevent silent overwrites.
		if seen[key] {
			return 0, fmt.Errorf("duplicate option %q", key)
		}
		seen[key] = true

		pos = skipSpaces(stripped, afterKey)
		// Require colon separating property name and value expression.
		if pos >= len(stripped) || stripped[pos] != ':' {
			return 0, fmt.Errorf("expected ':' after option %q", key)
		}
		pos = skipSpaces(stripped, pos+1)
		afterVal, err := onField(key, pos)
		// Propagate field-specific parse or validation errors immediately.
		if err != nil {
			return 0, err
		}
		pos = skipSpaces(stripped, afterVal)
		// Allow comma separator (including optional trailing comma) or closing brace.
		if pos < len(stripped) && stripped[pos] == ',' {
			pos = skipSpaces(stripped, pos+1)
			continue
		}
		// Stop cleanly on closing brace or fail on unexpected tokens.
		if pos < len(stripped) && stripped[pos] == '}' {
			break
		}
		return 0, fmt.Errorf("expected ',' or '}' after option %q", key)
	}
	// Fail closed on unterminated object literals.
	if pos >= len(stripped) || stripped[pos] != '}' {
		return 0, fmt.Errorf("unterminated options object")
	}
	return pos + 1, nil
}

// parseTrustGitHubObject compiles `trust.github({ name, provider?, ownerId?, repoId?, repo?, env?, ref?, workflowRef?, ... })`.
func parseTrustGitHubObject(stripped string, start int) (GrantOIDCBindingConfig, int, error) {
	binding := GrantOIDCBindingConfig{OIDCProviderID: defaultGitHubProviderID}
	var ownerID, repoID, repo, workflowRef string
	var envValues, refValues []string

	afterObj, err := walkJSObjectFields(stripped, start, func(key string, valPos int) (int, error) {
		// Delegate shared binding properties before handling GitHub-specific fields.
		if nextPos, handled, commonErr := parseTrustCommonField(stripped, valPos, key, &binding); handled {
			return nextPos, commonErr
		}
		// Parse GitHub Actions identity and scoping predicates strictly.
		switch key {
		case "ownerId":
			val, nextPos, err := parseRequiredNonEmptyJSString(stripped, valPos, key)
			ownerID = val
			return nextPos, err
		case "repoId":
			val, nextPos, err := parseRequiredNonEmptyJSString(stripped, valPos, key)
			repoID = val
			return nextPos, err
		case "repo":
			val, nextPos, err := parseRequiredNonEmptyJSString(stripped, valPos, key)
			repo = val
			return nextPos, err
		case "workflowRef":
			val, nextPos, err := parseRequiredNonEmptyJSString(stripped, valPos, key)
			workflowRef = val
			return nextPos, err
		case "env":
			vals, nextPos, err := parseStringOrStringArray(stripped, valPos, key)
			envValues = vals
			return nextPos, err
		case "ref":
			vals, nextPos, err := parseStringOrStringArray(stripped, valPos, key)
			refValues = vals
			return nextPos, err
		default:
			return 0, fmt.Errorf("unsupported option %q", key)
		}
	})
	// Propagate syntax or unknown-option failures immediately.
	if err != nil {
		return GrantOIDCBindingConfig{}, 0, err
	}
	// Anti-confused-deputy invariant: require immutable numeric ownerId or repoId to prevent org/repo rename takeover.
	if ownerID == "" && repoID == "" {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("requires ownerId or repoId (immutable numeric GitHub ID)")
	}
	// Anti-confused-deputy invariant: require scoping to a specific repo, repoId, or workflowRef.
	if repo == "" && repoID == "" && workflowRef == "" {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("requires repo, repoId, or workflowRef")
	}

	rules := make([]GrantClaimRule, 0, 6)
	// Emit deterministic claim predicates matching Engine's validateGitHubActionsRules contract.
	if ownerID != "" {
		rules = append(rules, GrantClaimRule{Claim: "repository_owner_id", Op: "eq", Value: ownerID})
	}
	if repoID != "" {
		rules = append(rules, GrantClaimRule{Claim: "repository_id", Op: "eq", Value: repoID})
	}
	if repo != "" {
		rules = append(rules, GrantClaimRule{Claim: "repository", Op: "eq", Value: repo})
	}
	if workflowRef != "" {
		rules = append(rules, GrantClaimRule{Claim: "job_workflow_ref", Op: "eq", Value: workflowRef})
	}
	if len(envValues) > 0 {
		rules = append(rules, eqOrInClaimRule("environment", envValues))
	}
	if len(refValues) > 0 {
		rules = append(rules, eqOrInClaimRule("ref", refValues))
	}
	binding.ClaimRules = rules
	return binding, afterObj, nil
}

// parseTrustK8sObject compiles `trust.k8s({ name, provider, namespace, serviceAccount, ... })`.
func parseTrustK8sObject(stripped string, start int) (GrantOIDCBindingConfig, int, error) {
	var binding GrantOIDCBindingConfig
	var namespace, serviceAccount string

	afterObj, err := walkJSObjectFields(stripped, start, func(key string, valPos int) (int, error) {
		// Delegate shared binding properties before handling Kubernetes-specific fields.
		if nextPos, handled, commonErr := parseTrustCommonField(stripped, valPos, key, &binding); handled {
			return nextPos, commonErr
		}
		// Parse mandatory Kubernetes namespace and serviceAccount pins strictly.
		switch key {
		case "namespace":
			val, nextPos, err := parseRequiredNonEmptyJSString(stripped, valPos, key)
			namespace = val
			return nextPos, err
		case "serviceAccount":
			val, nextPos, err := parseRequiredNonEmptyJSString(stripped, valPos, key)
			serviceAccount = val
			return nextPos, err
		default:
			return 0, fmt.Errorf("unsupported option %q", key)
		}
	})
	// Propagate syntax or unknown-option failures immediately.
	if err != nil {
		return GrantOIDCBindingConfig{}, 0, err
	}
	// Kubernetes clusters are tenant-specific so provider cannot assume a single global issuer.
	if binding.OIDCProviderID == "" {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("requires provider")
	}
	// Anti-confused-deputy invariant: require exact non-wildcard namespace and serviceAccount pins.
	if namespace == "" || strings.Contains(namespace, "*") {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("requires non-empty namespace without wildcards")
	}
	if serviceAccount == "" || strings.Contains(serviceAccount, "*") {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("requires non-empty serviceAccount without wildcards")
	}

	binding.ClaimRules = []GrantClaimRule{
		{Path: []string{"kubernetes.io", "namespace"}, Op: "eq", Value: namespace},
		{Path: []string{"kubernetes.io", "serviceaccount", "name"}, Op: "eq", Value: serviceAccount},
	}
	return binding, afterObj, nil
}

// parseTrustGCPObject compiles `trust.gcp({ name, provider?, sub?, email?, azp?, ... })`.
func parseTrustGCPObject(stripped string, start int) (GrantOIDCBindingConfig, int, error) {
	binding := GrantOIDCBindingConfig{OIDCProviderID: defaultGCPProviderID}
	var sub, email, azp string

	afterObj, err := walkJSObjectFields(stripped, start, func(key string, valPos int) (int, error) {
		// Delegate shared binding properties before handling GCP-specific fields.
		if nextPos, handled, commonErr := parseTrustCommonField(stripped, valPos, key, &binding); handled {
			return nextPos, commonErr
		}
		// Parse GCP Workload Identity subject, email, and authorized-party predicates.
		switch key {
		case "sub":
			val, nextPos, err := parseRequiredNonEmptyJSString(stripped, valPos, key)
			sub = val
			return nextPos, err
		case "email":
			val, nextPos, err := parseRequiredNonEmptyJSString(stripped, valPos, key)
			email = val
			return nextPos, err
		case "azp":
			val, nextPos, err := parseRequiredNonEmptyJSString(stripped, valPos, key)
			azp = val
			return nextPos, err
		default:
			return 0, fmt.Errorf("unsupported option %q", key)
		}
	})
	// Propagate syntax or unknown-option failures immediately.
	if err != nil {
		return GrantOIDCBindingConfig{}, 0, err
	}
	// Anti-confused-deputy invariant: GCP bindings must pin immutable sub OR verified email.
	if sub == "" && email == "" {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("requires sub or email")
	}

	rules := make([]GrantClaimRule, 0, 4)
	// Emit deterministic rules matching Engine's validateGCPRules contract (including strict boolean email_verified == true).
	if sub != "" {
		rules = append(rules, GrantClaimRule{Claim: "sub", Op: "eq", Value: sub})
	}
	if email != "" {
		rules = append(rules,
			GrantClaimRule{Claim: "email", Op: "eq", Value: email},
			GrantClaimRule{Claim: "email_verified", Op: "eq", Value: true},
		)
	}
	if azp != "" {
		rules = append(rules, GrantClaimRule{Claim: "azp", Op: "eq", Value: azp})
	}
	binding.ClaimRules = rules
	return binding, afterObj, nil
}

// parseTrustOIDCObject compiles `trust.oidc({ name, provider, claims?, claimRules?, ... })`.
func parseTrustOIDCObject(stripped string, start int) (GrantOIDCBindingConfig, int, error) {
	var binding GrantOIDCBindingConfig
	var claimMap map[string]any
	var rawRules []GrantClaimRule

	afterObj, err := walkJSObjectFields(stripped, start, func(key string, valPos int) (int, error) {
		// Delegate shared binding properties before handling generic OIDC claim fields.
		if nextPos, handled, commonErr := parseTrustCommonField(stripped, valPos, key, &binding); handled {
			return nextPos, commonErr
		}
		// Parse literal equality claims map and/or explicit declarative claimRules array.
		switch key {
		case "claims":
			parsedMap, nextPos, mapErr := parseJSScalarMapLiteral(stripped, valPos)
			claimMap = parsedMap
			return nextPos, mapErr
		case "claimRules":
			parsedRules, nextPos, rulesErr := parseClaimRulesArray(stripped, valPos)
			rawRules = parsedRules
			return nextPos, rulesErr
		default:
			return 0, fmt.Errorf("unsupported option %q", key)
		}
	})
	// Propagate syntax or unknown-option failures immediately.
	if err != nil {
		return GrantOIDCBindingConfig{}, 0, err
	}
	// Generic OIDC bindings must explicitly name their configured workspace OIDC provider.
	if binding.OIDCProviderID == "" {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("requires provider")
	}

	rules := make([]GrantClaimRule, 0, len(claimMap)+len(rawRules))
	// Sort literal claims map keys deterministically so compiled Grant JSON hashes stay stable.
	if len(claimMap) > 0 {
		keys := make([]string, 0, len(claimMap))
		for k := range claimMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			rules = append(rules, GrantClaimRule{Claim: k, Op: "eq", Value: claimMap[k]})
		}
	}
	rules = append(rules, rawRules...)
	// Require at least one claim predicate to prevent unrestricted multi-tenant issuer bindings.
	if len(rules) == 0 {
		return GrantOIDCBindingConfig{}, 0, fmt.Errorf("requires at least one claims or claimRules predicate")
	}
	binding.ClaimRules = rules
	return binding, afterObj, nil
}

// parseRequiredNonEmptyJSString reads a static quoted string literal and rejects empty or whitespace-only values.
func parseRequiredNonEmptyJSString(stripped string, pos int, key string) (string, int, error) {
	val, nextPos, err := parseJSStringLiteral(stripped, pos)
	// Reject dynamic or non-string property values fail-closed.
	if err != nil {
		return "", 0, fmt.Errorf("option %q must be a static string literal: %w", key, err)
	}
	trimmed := strings.TrimSpace(val)
	// Reject blank strings rather than silently omitting security constraints.
	if trimmed == "" {
		return "", 0, fmt.Errorf("option %q cannot be empty", key)
	}
	return trimmed, nextPos, nil
}

// parseStringOrStringArray reads either one non-empty string literal or a non-empty array of non-empty string literals.
func parseStringOrStringArray(stripped string, pos int, key string) ([]string, int, error) {
	// Accept an array of static strings for multi-value `in` predicates.
	if pos < len(stripped) && stripped[pos] == '[' {
		items, nextPos, err := parseJSStringArrayLiteral(stripped, pos)
		// Reject empty or malformed arrays fail-closed.
		if err != nil || len(items) == 0 {
			return nil, 0, fmt.Errorf("option %q must be a non-empty string or string array", key)
		}
		cleaned := make([]string, 0, len(items))
		for _, item := range items {
			trimmed := strings.TrimSpace(item)
			// Reject empty array entries so blank matches cannot sneak into `in` rules.
			if trimmed == "" {
				return nil, 0, fmt.Errorf("option %q cannot contain empty strings", key)
			}
			cleaned = append(cleaned, trimmed)
		}
		return cleaned, nextPos, nil
	}
	val, nextPos, err := parseRequiredNonEmptyJSString(stripped, pos, key)
	// Propagate non-string or blank string errors directly.
	if err != nil {
		return nil, 0, err
	}
	return []string{val}, nextPos, nil
}

// eqOrInClaimRule compiles one value to an `eq` rule and multiple values to an `in` rule.
func eqOrInClaimRule(claim string, values []string) GrantClaimRule {
	// Use concise scalar equality when exactly one literal value is configured.
	if len(values) == 1 {
		return GrantClaimRule{Claim: claim, Op: "eq", Value: values[0]}
	}
	anyVals := make([]any, len(values))
	for i, v := range values {
		anyVals[i] = v
	}
	return GrantClaimRule{Claim: claim, Op: "in", Values: anyVals}
}

// parseJSScalarLiteral parses a static string, boolean, or integer scalar literal for JWT claim equality predicates.
func parseJSScalarLiteral(stripped string, pos int) (any, int, error) {
	// Parse quoted string literals first.
	if pos < len(stripped) && (stripped[pos] == '"' || stripped[pos] == '\'') {
		return parseJSStringLiteral(stripped, pos)
	}
	// Parse static boolean literals next.
	if b, nextPos, err := parseJSBoolLiteral(stripped, pos); err == nil {
		return b, nextPos, nil
	}
	// Parse static base-10 integer literals last.
	if n, nextPos, err := parseJSIntLiteral(stripped, pos); err == nil {
		return n, nextPos, nil
	}
	return nil, 0, fmt.Errorf("expected static string, boolean, or integer literal")
}

// parseJSScalarMapLiteral parses `{ claimKey: string | boolean | int }` objects used by `trust.oidc({ claims })`.
func parseJSScalarMapLiteral(stripped string, start int) (map[string]any, int, error) {
	out := make(map[string]any)
	afterObj, err := walkJSObjectFields(stripped, start, func(key string, valPos int) (int, error) {
		val, nextPos, err := parseJSScalarLiteral(stripped, valPos)
		// Only exact scalar literals are permitted in `claims` equality shortcuts.
		if err != nil {
			return 0, fmt.Errorf("claim %q: %w", key, err)
		}
		out[key] = val
		return nextPos, nil
	})
	// Propagate syntax or scalar-type errors fail-closed.
	if err != nil {
		return nil, 0, err
	}
	return out, afterObj, nil
}

// parseJSScalarArrayLiteral parses a non-empty array of scalar literals used by `op: "in"` claim rules.
func parseJSScalarArrayLiteral(stripped string, start int) ([]any, int, error) {
	// Require opening bracket of the scalar array literal.
	if start >= len(stripped) || stripped[start] != '[' {
		return nil, 0, fmt.Errorf("expected array of scalar literals")
	}
	pos := skipSpaces(stripped, start+1)
	items := make([]any, 0)
	for pos < len(stripped) && stripped[pos] != ']' {
		val, afterVal, err := parseJSScalarLiteral(stripped, pos)
		// Reject objects, arrays, or dynamic expressions inside `values`.
		if err != nil {
			return nil, 0, fmt.Errorf("values[%d]: %w", len(items), err)
		}
		items = append(items, val)
		pos = skipSpaces(stripped, afterVal)
		// Allow comma separator (including optional trailing comma) or closing bracket.
		if pos < len(stripped) && stripped[pos] == ',' {
			pos = skipSpaces(stripped, pos+1)
			continue
		}
		// Stop cleanly on closing bracket or fail on unexpected tokens.
		if pos < len(stripped) && stripped[pos] == ']' {
			break
		}
		return nil, 0, fmt.Errorf("expected ',' or ']' in values array")
	}
	// Fail closed on unterminated scalar arrays.
	if pos >= len(stripped) || stripped[pos] != ']' {
		return nil, 0, fmt.Errorf("unterminated values array")
	}
	return items, pos + 1, nil
}

// parseClaimRulesArray parses a static array of declarative ClaimRule objects (`{ claim?/path?, op, value?, values? }`).
func parseClaimRulesArray(stripped string, start int) ([]GrantClaimRule, int, error) {
	// Require opening bracket of the claimRules array literal.
	if start >= len(stripped) || stripped[start] != '[' {
		return nil, 0, fmt.Errorf("expected array of claim rule objects")
	}
	pos := skipSpaces(stripped, start+1)
	rules := make([]GrantClaimRule, 0)
	for pos < len(stripped) && stripped[pos] != ']' {
		rule, afterRule, err := parseClaimRuleObject(stripped, pos)
		// Surface position-aware claim rule syntax errors fail-closed.
		if err != nil {
			return nil, 0, fmt.Errorf("claimRules[%d]: %w", len(rules), err)
		}
		rules = append(rules, rule)
		pos = skipSpaces(stripped, afterRule)
		// Allow comma separator (including optional trailing comma) or closing bracket.
		if pos < len(stripped) && stripped[pos] == ',' {
			pos = skipSpaces(stripped, pos+1)
			continue
		}
		// Stop cleanly on closing bracket or fail on unexpected tokens.
		if pos < len(stripped) && stripped[pos] == ']' {
			break
		}
		return nil, 0, fmt.Errorf("claimRules[%d]: expected ',' or ']'", len(rules)-1)
	}
	// Fail closed on unterminated claimRules arrays.
	if pos >= len(stripped) || stripped[pos] != ']' {
		return nil, 0, fmt.Errorf("unterminated claimRules array")
	}
	return rules, pos + 1, nil
}

// parseClaimRuleObject parses one static `{ claim?/path?, op, value?, values? }` claim predicate object.
func parseClaimRuleObject(stripped string, start int) (GrantClaimRule, int, error) {
	var rule GrantClaimRule
	afterObj, err := walkJSObjectFields(stripped, start, func(key string, valPos int) (int, error) {
		// Admit strictly the five canonical ClaimRule wire properties.
		switch key {
		case "claim":
			val, nextPos, err := parseRequiredNonEmptyJSString(stripped, valPos, key)
			rule.Claim = val
			return nextPos, err
		case "path":
			segments, nextPos, err := parseJSStringArrayLiteral(stripped, valPos)
			rule.Path = segments
			return nextPos, err
		case "op":
			val, nextPos, err := parseRequiredNonEmptyJSString(stripped, valPos, key)
			rule.Op = strings.ToLower(val)
			return nextPos, err
		case "value":
			val, nextPos, err := parseJSScalarLiteral(stripped, valPos)
			rule.Value = val
			return nextPos, err
		case "values":
			vals, nextPos, err := parseJSScalarArrayLiteral(stripped, valPos)
			rule.Values = vals
			return nextPos, err
		default:
			return 0, fmt.Errorf("unsupported claim rule property %q", key)
		}
	})
	// Propagate syntax or unknown-property rejections immediately.
	if err != nil {
		return GrantClaimRule{}, 0, err
	}
	return rule, afterObj, nil
}

// validateGrantConfig enforces semantic invariants on both TypeScript and YAML `kind: grant` configurations.
func validateGrantConfig(cfg *GrantConfig) error {
	// Reject nil grant pointers defensively.
	if cfg == nil {
		return fmt.Errorf("grant config is required")
	}
	name := strings.TrimSpace(cfg.Name)
	// Enforce safe non-empty Grant identifier syntax matching Engine control-plane paths.
	if !isSafeGrantIdentifier(name) {
		return fmt.Errorf("grant config requires a valid non-empty name without whitespace or path separators (max %d chars)", maxGrantNameLength)
	}
	cfg.Name = name
	// Require at least one authorized operation or webhook event so empty dead grants fail early.
	if len(cfg.Allow) == 0 && len(cfg.Events) == 0 {
		return fmt.Errorf("grant %q requires at least one allow operation or webhook event", name)
	}
	// Validate optional owner_team slug against Fused's canonical team slug grammar.
	if cfg.OwnerTeam != "" && !ValidTeamSlug(cfg.OwnerTeam) {
		return fmt.Errorf("grant %q owner_team %q must match ^[a-z0-9]+(?:-[a-z0-9]+)*$ (max %d chars)", name, cfg.OwnerTeam, maxTeamSlugLength)
	}
	// Validate bucket selectors, capability lists, maps, modes, limits, and OIDC trust bindings.
	if err := validateGrantBucketsAndScope(cfg); err != nil {
		return err
	}
	if err := validateGrantModesAndBounds(cfg); err != nil {
		return err
	}
	return validateGrantOIDCBindings(cfg)
}

// validateGrantBucketsAndScope validates default/per-service buckets, allowlists, events, transports, and version pins.
func validateGrantBucketsAndScope(cfg *GrantConfig) error {
	// Refuse conflicting default_bucket and default_bucket_id on the same grant.
	if strings.TrimSpace(cfg.DefaultBucket) != "" && strings.TrimSpace(cfg.DefaultBucketID) != "" {
		return fmt.Errorf("grant %q cannot set both default_bucket and default_bucket_id", cfg.Name)
	}
	// Validate default_bucket_id strictly as a non-nil UUID when populated.
	if trimmedID := strings.TrimSpace(cfg.DefaultBucketID); trimmedID != "" {
		parsedID, err := uuid.Parse(trimmedID)
		// Reject malformed or nil bucket UUIDs locally.
		if err != nil || parsedID == uuid.Nil {
			return fmt.Errorf("grant %q default_bucket_id must be a valid non-nil UUID", cfg.Name)
		}
	}
	// Validate every allow entry against Fused's flat-catalog and surface-qualified target grammar.
	for i, op := range cfg.Allow {
		// Reject empty entries, malformed target slugs, inline version pins, or unsupported surfaces fail-closed.
		if err := validateGrantAllowEntry(cfg.Name, i, op); err != nil {
			return err
		}
	}
	for i, ev := range cfg.Events {
		// Every events entry must identify a non-empty webhook event.
		if strings.TrimSpace(ev) == "" {
			return fmt.Errorf("grant %q events[%d] cannot be empty", cfg.Name, i)
		}
	}
	// Restrict explicit transports strictly to Engine's closed runtime plane enum.
	for i, tr := range cfg.Transports {
		// Normalize and verify transport names against {runtime, mcp, webhooks}.
		switch strings.ToLower(strings.TrimSpace(tr)) {
		case "runtime", "mcp", "webhooks":
			cfg.Transports[i] = strings.ToLower(strings.TrimSpace(tr))
		default:
			return fmt.Errorf("grant %q has unsupported transport %q: choose runtime, mcp, or webhooks", cfg.Name, tr)
		}
	}
	// Bucket overrides and version pins are keyed strictly on base service targets (never surface-qualified /mcp or /a2a keys).
	if err := validateGrantTargetKeyMap(cfg.Name, "service_buckets", cfg.ServiceBuckets, true); err != nil {
		return err
	}
	if err := validateGrantTargetKeyMap(cfg.Name, "webhook_buckets", cfg.WebhookBuckets, true); err != nil {
		return err
	}
	return validateGrantTargetKeyMap(cfg.Name, "version_pins", cfg.VersionPins, false)
}

// validateGrantAllowEntry verifies one `allow` entry matches `<target>[/mcp|/a2a]:<op>` or `@<provider>/<slug>[/mcp|/a2a]:<op>` (including `:*` wildcards).
func validateGrantAllowEntry(grantName string, index int, raw string) error {
	trimmed := strings.TrimSpace(raw)
	// Every allow entry must identify a non-empty flat-catalog operation.
	if trimmed == "" {
		return fmt.Errorf("grant %q allow[%d] cannot be empty", grantName, index)
	}
	target, activity, hasColon := strings.Cut(trimmed, ":")
	// Require explicit `<target>:<operation>` delimiter with a non-empty operation/wildcard segment.
	if !hasColon || strings.TrimSpace(activity) == "" {
		return fmt.Errorf("grant %q allow[%d] %q must match <target>[/mcp|/a2a]:<operation>", grantName, index, raw)
	}
	// Validate base service/app slug and optional closed-set /mcp or /a2a surface fail-closed.
	if _, _, _, ok := SplitOperationTarget(target); !ok {
		return fmt.Errorf("grant %q allow[%d] %q has invalid target %q: expected <slug>[/mcp|/a2a] or @<provider>/<slug>[/mcp|/a2a]", grantName, index, raw, target)
	}
	return nil
}

// validateGrantTargetKeyMap ensures bucket override and version pin maps use non-empty base targets without /mcp or /a2a surface suffixes.
func validateGrantTargetKeyMap(grantName, fieldName string, values map[string]string, allowUUIDKeys bool) error {
	for rawKey, rawVal := range values {
		key := strings.TrimSpace(rawKey)
		val := strings.TrimSpace(rawVal)
		// Reject blank map keys or values fail-closed.
		if key == "" || val == "" {
			return fmt.Errorf("grant %q %s must use non-empty keys and values", grantName, fieldName)
		}
		// Allow non-nil UUID keys on bucket override maps matching Engine's NormalizeBucketMap contract.
		if allowUUIDKeys {
			if parsedID, err := uuid.Parse(key); err == nil {
				// Reject the all-zero nil UUID explicitly.
				if parsedID == uuid.Nil {
					return fmt.Errorf("grant %q %s key cannot be the nil UUID", grantName, fieldName)
				}
				continue
			}
		}
		lowerKey := strings.ToLower(key)
		// Reject surface-qualified keys (/mcp, /a2a) explicitly with an actionable message pointing to the base service slug.
		if baseTarget, surface, hasSurface, ok := SplitOperationTarget(lowerKey); ok && hasSurface {
			return fmt.Errorf("grant %q %s key %q must use the base service target %q without /%s", grantName, fieldName, rawKey, baseTarget, surface)
		}
		// Enforce canonical plain or @provider/slug base target grammar fail-closed.
		if !ValidServiceSlug(lowerKey) {
			return fmt.Errorf("grant %q %s key %q must be a valid base service target slug", grantName, fieldName, rawKey)
		}
	}
	return nil
}

// validateGrantModesAndBounds checks binding_mode, actor_mode, TTL ordering, and positive quota ceilings.
func validateGrantModesAndBounds(cfg *GrantConfig) error {
	// Validate optional binding_mode against {dynamic, fixed}.
	if cfg.BindingMode != "" && cfg.BindingMode != "dynamic" && cfg.BindingMode != "fixed" {
		return fmt.Errorf("grant %q has unsupported binding_mode %q: choose dynamic or fixed", cfg.Name, cfg.BindingMode)
	}
	// Validate optional actor_mode against {none, optional, required}.
	if cfg.ActorMode != "" && cfg.ActorMode != "none" && cfg.ActorMode != "optional" && cfg.ActorMode != "required" {
		return fmt.Errorf("grant %q has unsupported actor_mode %q: choose none, optional, or required", cfg.Name, cfg.ActorMode)
	}
	// Enforce positive TTL and quota values when specified.
	if cfg.DefaultTTLSec != nil && *cfg.DefaultTTLSec <= 0 {
		return fmt.Errorf("grant %q default_ttl_sec must be positive", cfg.Name)
	}
	if cfg.MaxTTLSec != nil && *cfg.MaxTTLSec <= 0 {
		return fmt.Errorf("grant %q max_ttl_sec must be positive", cfg.Name)
	}
	// Prevent inverted default/max TTL ceilings before dialing Engine.
	if cfg.DefaultTTLSec != nil && cfg.MaxTTLSec != nil && *cfg.DefaultTTLSec > *cfg.MaxTTLSec {
		return fmt.Errorf("grant %q default_ttl_sec (%d) cannot exceed max_ttl_sec (%d)", cfg.Name, *cfg.DefaultTTLSec, *cfg.MaxTTLSec)
	}
	if cfg.MaxChildTTLSec != nil && *cfg.MaxChildTTLSec <= 0 {
		return fmt.Errorf("grant %q max_child_ttl_sec must be positive", cfg.Name)
	}
	// Prevent child TTL caps that exceed the Grant's maximum TTL ceiling.
	if cfg.MaxChildTTLSec != nil && cfg.MaxTTLSec != nil && *cfg.MaxChildTTLSec > *cfg.MaxTTLSec {
		return fmt.Errorf("grant %q max_child_ttl_sec (%d) cannot exceed max_ttl_sec (%d)", cfg.Name, *cfg.MaxChildTTLSec, *cfg.MaxTTLSec)
	}
	if cfg.RateLimitRPM != nil && *cfg.RateLimitRPM <= 0 {
		return fmt.Errorf("grant %q rate_limit_rpm must be positive", cfg.Name)
	}
	if cfg.ConcurrencyLimit != nil && *cfg.ConcurrencyLimit <= 0 {
		return fmt.Errorf("grant %q concurrency_limit must be positive", cfg.Name)
	}
	return nil
}

// validateGrantOIDCBindings enforces unique binding names, valid providers, and non-regex claim predicate bounds.
func validateGrantOIDCBindings(cfg *GrantConfig) error {
	seenNames := make(map[string]bool, len(cfg.OIDCBindings))
	for i, binding := range cfg.OIDCBindings {
		// Every trust binding needs a unique safe identifier within its parent Grant.
		if !isSafeGrantIdentifier(binding.Name) {
			return fmt.Errorf("grant %q oidc_bindings[%d] requires a valid non-empty name", cfg.Name, i)
		}
		// Reject duplicate binding names matching Engine's UNIQUE (grant_id, name) constraint.
		if seenNames[binding.Name] {
			return fmt.Errorf("grant %q has duplicate OIDC trust binding name %q", cfg.Name, binding.Name)
		}
		seenNames[binding.Name] = true
		// Every trust binding must reference a configured workspace OIDC provider.
		if !isSafeGrantIdentifier(binding.OIDCProviderID) {
			return fmt.Errorf("grant %q binding %q requires a valid oidc_provider_id", cfg.Name, binding.Name)
		}
		// Enforce Engine's mandatory 1..32 claim_rules constraint against confused-deputy bindings.
		if len(binding.ClaimRules) == 0 || len(binding.ClaimRules) > maxGrantClaimRules {
			return fmt.Errorf("grant %q binding %q must contain between 1 and %d claim_rules", cfg.Name, binding.Name, maxGrantClaimRules)
		}
		for rIdx, rule := range binding.ClaimRules {
			// Validate every workload claim predicate locally.
			if err := validateGrantClaimRule(rule); err != nil {
				return fmt.Errorf("grant %q binding %q claim_rules[%d]: %w", cfg.Name, binding.Name, rIdx, err)
			}
		}
		// Bound optional actor_claim_rules to Engine's 32-rule limit.
		if len(binding.ActorClaimRules) > maxGrantClaimRules {
			return fmt.Errorf("grant %q binding %q actor_claim_rules cannot exceed %d rules", cfg.Name, binding.Name, maxGrantClaimRules)
		}
		for rIdx, rule := range binding.ActorClaimRules {
			// Validate every actor claim predicate locally.
			if err := validateGrantClaimRule(rule); err != nil {
				return fmt.Errorf("grant %q binding %q actor_claim_rules[%d]: %w", cfg.Name, binding.Name, rIdx, err)
			}
		}
		// Enforce positive binding TTL overrides when specified.
		if binding.MaxTTLOverrideSec != nil && *binding.MaxTTLOverrideSec <= 0 {
			return fmt.Errorf("grant %q binding %q max_ttl_override_sec must be positive", cfg.Name, binding.Name)
		}
	}
	return nil
}

// validateGrantClaimRule enforces Fused's closed non-regex claim predicate grammar locally.
func validateGrantClaimRule(rule GrantClaimRule) error {
	hasClaim := strings.TrimSpace(rule.Claim) != ""
	hasPath := len(rule.Path) > 0
	// Require exactly one of top-level claim key or nested path to prevent ambiguity.
	if hasClaim == hasPath {
		return fmt.Errorf("must specify exactly one of claim or path")
	}
	// Reject whitespace or control characters in literal claim keys.
	if hasClaim && hasSpaceOrControlRune(rule.Claim) {
		return fmt.Errorf("claim key must not contain whitespace or control characters")
	}
	// Validate every nested path segment when path traversal is used.
	for i, seg := range rule.Path {
		// Reject blank or control-bearing path segments fail-closed.
		if strings.TrimSpace(seg) == "" || hasSpaceOrControlRune(seg) {
			return fmt.Errorf("path segment %d must be non-empty", i+1)
		}
	}
	// Validate operator against Engine's closed non-Turing-complete predicate set.
	switch strings.ToLower(strings.TrimSpace(rule.Op)) {
	case "eq", "contains":
		// Equality and array containment require a concrete non-nil scalar value.
		if rule.Value == nil {
			return fmt.Errorf("op %q requires a value", rule.Op)
		}
		// Reject empty string values for eq/contains.
		if s, ok := rule.Value.(string); ok && strings.TrimSpace(s) == "" {
			return fmt.Errorf("op %q requires a non-empty value", rule.Op)
		}
	case "prefix":
		s, ok := rule.Value.(string)
		// Prefix matching requires a non-empty string operand.
		if !ok || strings.TrimSpace(s) == "" {
			return fmt.Errorf(`op "prefix" requires a non-empty string value`)
		}
	case "in":
		// Membership matching requires 1..64 candidate literals.
		if len(rule.Values) == 0 || len(rule.Values) > maxGrantClaimInValues {
			return fmt.Errorf(`op "in" requires between 1 and %d values`, maxGrantClaimInValues)
		}
	case "exists":
		return nil
	default:
		return fmt.Errorf("unsupported op %q: choose eq, in, contains, prefix, or exists", rule.Op)
	}
	return nil
}

// isSafeGrantIdentifier checks that an identifier is non-empty, bounded, and free of whitespace, control runes, or path delimiters.
func isSafeGrantIdentifier(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	// Reject empty, overlength, traversal, or path-delimited identifiers fail-closed.
	if trimmed == "" || len(trimmed) > maxGrantNameLength || trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "/\\?#") {
		return false
	}
	return !hasSpaceOrControlRune(trimmed)
}

// hasSpaceOrControlRune reports whether s contains any Unicode whitespace or control rune.
func hasSpaceOrControlRune(s string) bool {
	for _, r := range s {
		// Reject whitespace and non-printable control characters.
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
