package configfile

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/Usefused/cli/internal/pagination"
	"github.com/Usefused/cli/internal/ratelimitpolicy"
	"github.com/Usefused/cli/internal/retrypolicy"
)

const (
	// Default pagination ceilings mirror Engine/Registry canonical v3 defaults.
	defaultPaginationMaxPages      = 100
	defaultPaginationMaxItems      = int64(10_000)
	defaultPaginationMaxBytes      = int64(16_777_216)
	defaultPaginationMaxDurationMs = int64(120_000)

	// Hard pagination bounds match Engine/Registry validation limits so invalid builder values fail locally.
	hardPaginationMaxPages      = 1000
	hardPaginationMaxItems      = int64(100_000)
	hardPaginationMaxBytes      = int64(67_108_864)
	hardPaginationMaxDurationMs = int64(300_000)

	// Default retry action bounds satisfy Engine/Registry v3 safety invariants out of the box.
	defaultRetryMaxAttempts    = 3
	defaultRetryMaxElapsedMs   = int64(30_000)
	defaultRetryBaseDelayMs    = int64(250)
	defaultRetryMaxDelayMs     = int64(5_000)
	defaultRetryJitterMs       = int64(100)
	defaultRetryAfterMaxMs     = int64(10_000)
	maxPolicyDurationMs        = int64(86_400_000)
	maxRateLimitWindowMs       = int64(2_678_400_000)
	maxRateLimitUnits          = int64(1_000_000_000_000)
	maxRateLimitConcurrency    = int64(10_000)
	maxRateLimitPolicyCount    = 16
	maxRetryRuleCount          = 32
	maxRetryAttemptCount       = 16
	maxStatusMatcherCount      = 32
	maxPaginationAllowedOrigin = 16
)

var (
	policyBuilderNamePattern   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	policyHeaderNamePattern    = regexp.MustCompile(`^[!#$%&'*+\-.^_` + "`" + `|~0-9A-Za-z]+$`)
	policyHTTPMethodPattern    = regexp.MustCompile(`^[A-Z][A-Z0-9!#$%&'*+.^_` + "`" + `|~-]{0,31}$`)
	policyBodyJSONPathPattern  = regexp.MustCompile(`^\$(?:\.[A-Za-z_][A-Za-z0-9_-]*)+$`)
	policyDurationChunkPattern = regexp.MustCompile(`^([0-9]+)(ms|s|m|h)`)
	policyByteSizePattern      = regexp.MustCompile(`^([0-9]+)(b|kb|kib|mb|mib|gb|gib)$`)
)

// parseServiceVersionsArray parses `versions: [...]` directly from the TS stream so per-version executionPolicy blocks admit policy builders.
func parseServiceVersionsArray(p *tsLiteralParser, depth int, imports serviceModuleImports) ([]WorkspaceServiceVersion, error) {
	// Bound recursion depth across parenthesized version arrays.
	if depth > maxStaticTSLiteralDepth {
		return nil, errors.New("static literal exceeds maximum nesting depth")
	}
	// Propagate unterminated block comments before reading the array.
	if err := p.skipWSAndComments(); err != nil {
		return nil, err
	}
	// Unwrap optional balanced outer parentheses around `versions`.
	if p.pos < len(p.src) && p.src[p.pos] == '(' {
		p.pos++
		versions, err := parseServiceVersionsArray(p, depth+1, imports)
		if err != nil {
			return nil, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Require matching closing parenthesis for parenthesized version lists.
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return nil, errors.New(`expected closing ')' in "versions"`)
		}
		p.pos++
		if err := p.consumeOptionalAsConst(); err != nil {
			return nil, err
		}
		return versions, nil
	}
	// Require an array literal for multi-version declarations.
	if p.pos >= len(p.src) || p.src[p.pos] != '[' {
		return nil, errors.New(`option "versions" must be a static array of version strings or version objects`)
	}
	p.pos++ // consume '['
	out := make([]WorkspaceServiceVersion, 0)
	for {
		// Propagate unterminated block comments inside `versions`.
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Fail closed on unterminated arrays.
		if p.pos >= len(p.src) {
			return nil, errors.New(`unterminated "versions" array literal`)
		}
		// Closing bracket completes empty or trailing-comma arrays cleanly.
		if p.src[p.pos] == ']' {
			p.pos++
			break
		}
		// Reject spreads and sparse holes inside static version arrays.
		if strings.HasPrefix(p.src[p.pos:], "...") {
			return nil, errors.New(`spread elements are not supported in "versions"`)
		}
		if p.src[p.pos] == ',' {
			return nil, errors.New(`sparse array elements are not supported in "versions"`)
		}
		entry, err := parseServiceVersionEntry(p, depth+1, len(out), imports)
		// Surface the failing version index immediately.
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Consume separator comma or terminate on closing bracket.
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == ']' {
			p.pos++
			break
		}
		return nil, errors.New(`expected ',' or ']' in "versions" array literal`)
	}
	// Permit harmless trailing `as const` narrowing on the versions array.
	if err := p.consumeOptionalAsConst(); err != nil {
		return nil, err
	}
	return out, nil
}

// parseServiceVersionEntry parses one element of `versions: [...]` as a version string or version config object.
func parseServiceVersionEntry(p *tsLiteralParser, depth, index int, imports serviceModuleImports) (WorkspaceServiceVersion, error) {
	// Bound recursion depth across parenthesized entries.
	if depth > maxStaticTSLiteralDepth {
		return WorkspaceServiceVersion{}, errors.New("static literal exceeds maximum nesting depth")
	}
	if err := p.skipWSAndComments(); err != nil {
		return WorkspaceServiceVersion{}, err
	}
	// Reject EOF inside a version array element.
	if p.pos >= len(p.src) {
		return WorkspaceServiceVersion{}, fmt.Errorf("versions[%d]: unexpected end of array", index)
	}
	// Unwrap optional parentheses around an individual version entry.
	if p.src[p.pos] == '(' {
		p.pos++
		entry, err := parseServiceVersionEntry(p, depth+1, index, imports)
		if err != nil {
			return WorkspaceServiceVersion{}, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return WorkspaceServiceVersion{}, err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return WorkspaceServiceVersion{}, fmt.Errorf("versions[%d]: expected closing ')'", index)
		}
		p.pos++
		if err := p.consumeOptionalAsConst(); err != nil {
			return WorkspaceServiceVersion{}, err
		}
		return entry, nil
	}
	// Object-form version entries support per-version executionPolicy with builders.
	if p.src[p.pos] == '{' {
		entry, err := parseServiceVersionEntryObject(p, depth+1, imports)
		if err != nil {
			return WorkspaceServiceVersion{}, fmt.Errorf("versions[%d]: %w", index, err)
		}
		return entry, nil
	}
	// Otherwise parse a static version string literal.
	val, err := p.parseValue(depth + 1)
	if err != nil {
		return WorkspaceServiceVersion{}, fmt.Errorf("versions[%d]: %w", index, err)
	}
	ver, ok := val.(string)
	if !ok {
		return WorkspaceServiceVersion{}, fmt.Errorf("versions[%d] must be a version string or object literal", index)
	}
	// Validate bare version strings against Fused's bounded whitespace-free version grammar.
	if !isValidServiceVersion(ver) {
		return WorkspaceServiceVersion{}, fmt.Errorf("versions[%d]: invalid Service version %q", index, ver)
	}
	return WorkspaceServiceVersion{Version: ver}, nil
}

// parseServiceVersionEntryObject parses one `{ version, serviceVersionId?, public?, executionPolicy?, connectionProfiles? }` object.
func parseServiceVersionEntryObject(p *tsLiteralParser, depth int, imports serviceModuleImports) (WorkspaceServiceVersion, error) {
	p.pos++ // consume '{'
	var entry WorkspaceServiceVersion
	seenRaw := make(map[string]bool)
	seenCanonical := make(map[string]string)

	for {
		if err := p.skipWSAndComments(); err != nil {
			return WorkspaceServiceVersion{}, err
		}
		if p.pos >= len(p.src) {
			return WorkspaceServiceVersion{}, errors.New("unterminated version entry object")
		}
		// Closing brace terminates empty or trailing-comma version objects.
		if p.src[p.pos] == '}' {
			p.pos++
			break
		}
		// Reject spreads and computed keys inside version entries.
		if strings.HasPrefix(p.src[p.pos:], "...") {
			return WorkspaceServiceVersion{}, errors.New("spread properties are not supported in versions entry")
		}
		if p.src[p.pos] == '[' {
			return WorkspaceServiceVersion{}, errors.New("computed property keys are not supported in versions entry")
		}
		key, err := p.parseObjectKey()
		if err != nil {
			return WorkspaceServiceVersion{}, err
		}
		// Reject duplicate literal keys on the same version entry.
		if seenRaw[key] {
			return WorkspaceServiceVersion{}, fmt.Errorf("duplicate field %q in versions entry", key)
		}
		seenRaw[key] = true
		canon, err := canonicalVersionFieldKey(key)
		// Reject unknown version properties fail-closed.
		if err != nil {
			return WorkspaceServiceVersion{}, err
		}
		// Reject competing camelCase and snake_case spellings on the same version entry.
		if prev, dup := seenCanonical[canon]; dup {
			return WorkspaceServiceVersion{}, fmt.Errorf("conflicting fields %q and %q on version entry", prev, key)
		}
		seenCanonical[canon] = key
		if err := p.skipWSAndComments(); err != nil {
			return WorkspaceServiceVersion{}, err
		}
		// Require explicit `key: value` pairs rather than shorthand identifiers.
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return WorkspaceServiceVersion{}, fmt.Errorf("expected ':' after field %q in versions entry", key)
		}
		p.pos++ // consume ':'
		if err := p.skipWSAndComments(); err != nil {
			return WorkspaceServiceVersion{}, err
		}
		// Route per-version executionPolicy through the builder-aware parser; parse all other version fields as static literals.
		if canon == "execution_policy" {
			ep, epErr := parseServiceExecutionPolicyValue(p, depth+1, imports)
			if epErr != nil {
				return WorkspaceServiceVersion{}, fmt.Errorf("executionPolicy: %w", epErr)
			}
			entry.ExecutionPolicy = ep
		} else {
			val, valErr := p.parseValue(depth + 1)
			if valErr != nil {
				return WorkspaceServiceVersion{}, fmt.Errorf("field %q: %w", key, valErr)
			}
			if err := applyServiceVersionField(&entry, canon, val); err != nil {
				return WorkspaceServiceVersion{}, err
			}
		}
		if err := p.skipWSAndComments(); err != nil {
			return WorkspaceServiceVersion{}, err
		}
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == '}' {
			p.pos++
			break
		}
		return WorkspaceServiceVersion{}, fmt.Errorf("expected ',' or '}' after field %q in versions entry", key)
	}
	// Permit optional trailing `as const` narrowing on version objects.
	if err := p.consumeOptionalAsConst(); err != nil {
		return WorkspaceServiceVersion{}, err
	}
	// Require a non-empty version label on every object-form entry.
	if strings.TrimSpace(entry.Version) == "" {
		return WorkspaceServiceVersion{}, errors.New(`version entry requires a non-empty "version" string`)
	}
	return entry, nil
}

// parseServiceExecutionPolicyValue parses an `executionPolicy: { ... }` object supporting `timeout` durations and
// compile-time `rateLimit.*`, `retry.*`, and `paginate.*` builders alongside canonical v3 object literals.
func parseServiceExecutionPolicyValue(p *tsLiteralParser, depth int, imports serviceModuleImports) (*ExecutionPolicy, error) {
	// Bound recursion depth across parenthesized executionPolicy blocks.
	if depth > maxStaticTSLiteralDepth {
		return nil, errors.New("static literal exceeds maximum nesting depth")
	}
	if err := p.skipWSAndComments(); err != nil {
		return nil, err
	}
	// Unwrap optional outer parentheses around executionPolicy.
	if p.pos < len(p.src) && p.src[p.pos] == '(' {
		p.pos++
		ep, err := parseServiceExecutionPolicyValue(p, depth+1, imports)
		if err != nil {
			return nil, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return nil, errors.New("expected closing ')' in executionPolicy")
		}
		p.pos++
		if err := p.consumeOptionalAsConst(); err != nil {
			return nil, err
		}
		return ep, nil
	}
	// Require an object literal for executionPolicy.
	if p.pos >= len(p.src) || p.src[p.pos] != '{' {
		return nil, errors.New("must be a static object literal")
	}
	p.pos++ // consume '{'
	policy := &ExecutionPolicy{}
	seenRaw := make(map[string]bool)
	seenCanonical := make(map[string]string)

	for {
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.src) {
			return nil, errors.New("unterminated executionPolicy object")
		}
		// Closing brace terminates empty or trailing-comma executionPolicy objects.
		if p.src[p.pos] == '}' {
			p.pos++
			break
		}
		// Reject spreads and computed keys fail-closed inside executionPolicy.
		if strings.HasPrefix(p.src[p.pos:], "...") {
			return nil, errors.New("spread properties are not supported in executionPolicy")
		}
		if p.src[p.pos] == '[' {
			return nil, errors.New("computed property keys are not supported in executionPolicy")
		}
		key, err := p.parseObjectKey()
		if err != nil {
			return nil, err
		}
		// Reject duplicate literal keys on the same executionPolicy object.
		if seenRaw[key] {
			return nil, fmt.Errorf("duplicate field %q in executionPolicy", key)
		}
		seenRaw[key] = true
		canon, err := canonicalExecutionPolicyKey(key)
		// Reject unknown executionPolicy properties fail-closed.
		if err != nil {
			return nil, err
		}
		// Reject competing alias spellings (for example `timeout` + `timeoutMs` or `timeoutMs` + `timeout_ms`).
		if prev, dup := seenCanonical[canon]; dup {
			return nil, fmt.Errorf("conflicting fields %q and %q in executionPolicy", prev, key)
		}
		seenCanonical[canon] = key
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return nil, fmt.Errorf("expected ':' after field %q in executionPolicy", key)
		}
		p.pos++ // consume ':'
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Parse builder-enabled policy fields directly; parse all remaining fields via static literals.
		if err := parseOneExecutionPolicyField(p, key, canon, policy, depth+1, imports); err != nil {
			return nil, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == '}' {
			p.pos++
			break
		}
		return nil, fmt.Errorf("expected ',' or '}' after field %q in executionPolicy", key)
	}
	// Permit harmless `as const` assertions on executionPolicy objects.
	if err := p.consumeOptionalAsConst(); err != nil {
		return nil, err
	}
	return policy, nil
}

// parseOneExecutionPolicyField parses and assigns one executionPolicy property, routing builder-capable fields to dedicated parsers.
func parseOneExecutionPolicyField(p *tsLiteralParser, rawKey, canon string, policy *ExecutionPolicy, depth int, imports serviceModuleImports) error {
	// Dispatch builder-enabled properties (`rateLimit`, `retry`, `pagination`, `timeout`) separately from pure-literal fields.
	switch canon {
	case "rate_limit":
		cfg, err := parseServiceRateLimitValue(p, depth, imports)
		if err != nil {
			return fmt.Errorf("rateLimit: %w", err)
		}
		policy.RateLimit = cfg
		return nil
	case "retry":
		cfg, err := parseServiceRetryValue(p, depth, imports)
		if err != nil {
			return fmt.Errorf("retry: %w", err)
		}
		policy.Retry = cfg
		return nil
	case "retry_config":
		cfg, err := parseServiceRetryValue(p, depth, imports)
		if err != nil {
			return fmt.Errorf("retryConfig: %w", err)
		}
		policy.RetryConfig = cfg
		return nil
	case "pagination":
		cfg, err := parseServicePaginationValue(p, depth, imports)
		if err != nil {
			return fmt.Errorf("pagination: %w", err)
		}
		policy.Pagination = cfg
		return nil
	case "timeout_ms":
		val, err := p.parseValue(depth)
		if err != nil {
			return fmt.Errorf("field %q: %w", rawKey, err)
		}
		// Author-friendly `timeout` accepts duration strings (`"30s"`) or positive integer ms; legacy `timeoutMs`/`timeout_ms` preserves integer validation semantics.
		if rawKey == "timeout" {
			ms64, err := parseTSDurationMs(val, "timeout", false)
			if err != nil {
				return err
			}
			// Guard against overflowing 32-bit int millisecond timeouts.
			if ms64 > math.MaxInt32 {
				return errors.New(`field "timeout" exceeds maximum supported duration`)
			}
			ms := int(ms64)
			policy.TimeoutMs = &ms
			return nil
		}
		num, ok := val.(float64)
		// Require finite integer milliseconds for explicit `timeoutMs` / `timeout_ms` fields so downstream timeout validation reports canonical `timeout_ms` errors.
		if !ok || math.IsNaN(num) || math.IsInf(num, 0) || math.Trunc(num) != num {
			return errors.New(`field "timeoutMs" must be an integer`)
		}
		if num > math.MaxInt32 || num < math.MinInt32 {
			return errors.New(`field "timeoutMs" exceeds supported integer range`)
		}
		ms := int(num)
		policy.TimeoutMs = &ms
		return nil
	default:
		val, err := p.parseValue(depth)
		if err != nil {
			return fmt.Errorf("field %q: %w", rawKey, err)
		}
		return applyExecutionPolicyField(policy, canon, val)
	}
}

// parsePolicyBuilderMethodName resolves `<ident>.<method>` or `<ns>.<exportName>.<method>` strictly against `@fused/services` imports.
func parsePolicyBuilderMethodName(p *tsLiteralParser, ident, exportName string, boundIdents map[string]bool, imports serviceModuleImports) (string, error) {
	// Direct or aliased named import from `@fused/services` resolves `<ident>.<method>`.
	if boundIdents[ident] {
		return parseDotIdentifier(p, fmt.Sprintf("expected '.<builder>(...)' after %q", ident))
	}
	// Namespace import `import * as svc from "@fused/services"` resolves `<ns>.<exportName>.<method>`.
	if imports.namespaceIdents[ident] {
		member, err := parseDotIdentifier(p, fmt.Sprintf("expected '.%s.<builder>(...)' after %q", exportName, ident))
		if err != nil {
			return "", err
		}
		// Require the exact expected builder namespace on the module import.
		if member != exportName {
			return "", fmt.Errorf("unsupported member %q on %q; expected %s.%s.<builder>(...)", member, ident, ident, exportName)
		}
		return parseDotIdentifier(p, fmt.Sprintf("expected '.<builder>(...)' after %q", ident+"."+exportName))
	}
	// Fail closed on unimported identifiers so dynamic references can never sneak into static policies.
	return "", fmt.Errorf("dynamic or unimported identifier %q; import %s from \"@fused/services\" or pass a static v3 object", ident, exportName)
}

// consumeBuilderSingleObjectArg parses `({ ... })` for a builder taking one required options object literal.
func consumeBuilderSingleObjectArg(p *tsLiteralParser, depth int, callLabel string) (TSObject, error) {
	if err := p.skipWSAndComments(); err != nil {
		return TSObject{}, err
	}
	// Require opening call parenthesis directly after the builder method name.
	if p.pos >= len(p.src) || p.src[p.pos] != '(' {
		return TSObject{}, fmt.Errorf("expected '(' after %s", callLabel)
	}
	p.pos++ // consume '('
	if err := p.skipWSAndComments(); err != nil {
		return TSObject{}, err
	}
	// Reject empty calls when options are mandatory.
	if p.pos < len(p.src) && p.src[p.pos] == ')' {
		return TSObject{}, fmt.Errorf("%s() requires an options object literal", callLabel)
	}
	// Reject spread arguments fail-closed.
	if strings.HasPrefix(p.src[p.pos:], "...") {
		return TSObject{}, fmt.Errorf("spread arguments are not supported in %s(...)", callLabel)
	}
	argVal, err := p.parseValue(depth + 1)
	if err != nil {
		return TSObject{}, fmt.Errorf("%s(): %w", callLabel, err)
	}
	opts, isObj := argVal.(TSObject)
	// Require a plain static object literal as the sole builder argument.
	if !isObj {
		return TSObject{}, fmt.Errorf("%s() argument must be a static options object literal", callLabel)
	}
	if err := consumeClosingBuilderParen(p, callLabel, "1 options object argument"); err != nil {
		return TSObject{}, err
	}
	return opts, nil
}

// consumeClosingBuilderParen consumes an optional trailing comma and required closing `)` for a builder call.
func consumeClosingBuilderParen(p *tsLiteralParser, callLabel, arityMsg string) error {
	if err := p.skipWSAndComments(); err != nil {
		return err
	}
	// Allow an optional trailing comma while rejecting unexpected extra arguments fail-closed.
	if p.pos < len(p.src) && p.src[p.pos] == ',' {
		p.pos++
		if err := p.skipWSAndComments(); err != nil {
			return err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return fmt.Errorf("%s() accepts at most %s", callLabel, arityMsg)
		}
	}
	if p.pos >= len(p.src) || p.src[p.pos] != ')' {
		return fmt.Errorf("expected ')' to close %s(...)", callLabel)
	}
	p.pos++ // consume ')'
	return nil
}

// --- Rate limit builders (`rateLimit.*`) ---

// parseServiceRateLimitValue parses `executionPolicy.rateLimit` as a single `rateLimit.*(...)` builder, an array of
// `rateLimit.<algo>(...)` builders, `rateLimit.policy(...)`, or a canonical v3 object literal.
func parseServiceRateLimitValue(p *tsLiteralParser, depth int, imports serviceModuleImports) (*RateLimitConfig, error) {
	if depth > maxStaticTSLiteralDepth {
		return nil, errors.New("static literal exceeds maximum nesting depth")
	}
	if err := p.skipWSAndComments(); err != nil {
		return nil, err
	}
	if p.pos >= len(p.src) {
		return nil, errors.New("unexpected end of rateLimit declaration")
	}
	var cfg *RateLimitConfig
	var err error
	switch p.src[p.pos] {
	case '(':
		// Unwrap grouped parenthesized rateLimit expressions.
		p.pos++
		cfg, err = parseServiceRateLimitValue(p, depth+1, imports)
		if err != nil {
			return nil, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return nil, errors.New("expected closing ')' in rateLimit declaration")
		}
		p.pos++
	case '{':
		// Plain v3 rateLimit contract objects remain supported via strict contract decoding.
		obj, parseErr := p.parseObject(depth + 1)
		if parseErr != nil {
			return nil, parseErr
		}
		cfg, err = decodeTSStrictContract[RateLimitConfig](obj, "rateLimit", nil)
	case '[':
		// Arrays of rateLimit algorithm builders compose multiple simultaneous quota/concurrency dimensions.
		policies, arrErr := parseRateLimitBuilderArray(p, depth+1, imports)
		if arrErr != nil {
			return nil, arrErr
		}
		cfg = &RateLimitConfig{Version: ratelimitpolicy.Version, Policies: policies}
	default:
		// Admit imported `rateLimit.<method>(...)` or `<ns>.rateLimit.<method>(...)` builder calls.
		if isJSIdentStart(p.src[p.pos]) {
			cfg, err = parseRateLimitTopBuilderCall(p, depth+1, imports)
		} else {
			return nil, errors.New("rateLimit must be a rateLimit.<builder>(...) call, array of builders, or static v3 object")
		}
	}
	if err != nil {
		return nil, err
	}
	if err := p.consumeOptionalAsConst(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// parseRateLimitTopBuilderCall parses either `rateLimit.policy(...)` or a single `rateLimit.<algo>(...)` call.
func parseRateLimitTopBuilderCall(p *tsLiteralParser, depth int, imports serviceModuleImports) (*RateLimitConfig, error) {
	ident := p.readIdent()
	// Boolean literals are never valid rateLimit declarations.
	if ident == "true" || ident == "false" {
		return nil, errors.New("rateLimit must be a rateLimit.<builder>(...) call, array of builders, or static v3 object")
	}
	method, err := parsePolicyBuilderMethodName(p, ident, "rateLimit", imports.rateLimitIdents, imports)
	if err != nil {
		return nil, err
	}
	// `rateLimit.policy({ policies: [...], cooldown?, retryAfter? })` bundles multiple policies with cooldown settings.
	if method == "policy" {
		return parseRateLimitBundleCall(p, depth, imports)
	}
	pol, explicitName, err := parseRateLimitAlgorithmCallArgs(p, depth, method)
	if err != nil {
		return nil, err
	}
	policies, err := finalizeRateLimitPolicies([]builtRateLimitPolicy{{policy: pol, explicitName: explicitName}})
	if err != nil {
		return nil, err
	}
	return &RateLimitConfig{
		Version:  ratelimitpolicy.Version,
		Policies: policies,
	}, nil
}

// builtRateLimitPolicy carries a lowered policy alongside whether its name was explicitly authored vs auto-generated.
type builtRateLimitPolicy struct {
	policy       ratelimitpolicy.Policy
	explicitName bool
}

// parseRateLimitBuilderArray parses `[rateLimit.fixedWindow(...), rateLimit.concurrency(...)]`.
func parseRateLimitBuilderArray(p *tsLiteralParser, depth int, imports serviceModuleImports) ([]ratelimitpolicy.Policy, error) {
	p.pos++ // consume '['
	items := make([]builtRateLimitPolicy, 0)
	for {
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.src) {
			return nil, errors.New("unterminated rateLimit array")
		}
		// Closing bracket finishes the list.
		if p.src[p.pos] == ']' {
			p.pos++
			break
		}
		if strings.HasPrefix(p.src[p.pos:], "...") {
			return nil, errors.New("spread elements are not supported in rateLimit array")
		}
		if p.src[p.pos] == ',' {
			return nil, errors.New("sparse array elements are not supported in rateLimit array")
		}
		item, err := parseRateLimitArrayElement(p, depth+1, len(items), imports)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == ']' {
			p.pos++
			break
		}
		return nil, errors.New("expected ',' or ']' in rateLimit array")
	}
	// Require 1..16 policies matching Engine's quota bounds.
	if len(items) == 0 {
		return nil, errors.New("rateLimit array requires at least 1 policy")
	}
	if len(items) > maxRateLimitPolicyCount {
		return nil, fmt.Errorf("rateLimit supports at most %d policies", maxRateLimitPolicyCount)
	}
	return finalizeRateLimitPolicies(items)
}

// parseRateLimitArrayElement parses one element of a rateLimit array (strictly an algorithm builder call).
func parseRateLimitArrayElement(p *tsLiteralParser, depth, index int, imports serviceModuleImports) (builtRateLimitPolicy, error) {
	if depth > maxStaticTSLiteralDepth {
		return builtRateLimitPolicy{}, errors.New("static literal exceeds maximum nesting depth")
	}
	if err := p.skipWSAndComments(); err != nil {
		return builtRateLimitPolicy{}, err
	}
	if p.pos >= len(p.src) {
		return builtRateLimitPolicy{}, fmt.Errorf("[%d]: unexpected end of rateLimit array", index)
	}
	// Unwrap optional parentheses around individual array items.
	if p.src[p.pos] == '(' {
		p.pos++
		item, err := parseRateLimitArrayElement(p, depth+1, index, imports)
		if err != nil {
			return builtRateLimitPolicy{}, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return builtRateLimitPolicy{}, err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return builtRateLimitPolicy{}, fmt.Errorf("[%d]: expected closing ')'", index)
		}
		p.pos++
		if err := p.consumeOptionalAsConst(); err != nil {
			return builtRateLimitPolicy{}, err
		}
		return item, nil
	}
	if !isJSIdentStart(p.src[p.pos]) {
		return builtRateLimitPolicy{}, fmt.Errorf("[%d]: expected rateLimit.fixedWindow(...), rollingWindow(...), tokenBucket(...), or concurrency(...)", index)
	}
	ident := p.readIdent()
	method, err := parsePolicyBuilderMethodName(p, ident, "rateLimit", imports.rateLimitIdents, imports)
	if err != nil {
		return builtRateLimitPolicy{}, fmt.Errorf("[%d]: %w", index, err)
	}
	// Nested rateLimit.policy(...) inside a policy array is invalid because cooldown belongs at top level.
	if method == "policy" {
		return builtRateLimitPolicy{}, fmt.Errorf("[%d]: rateLimit.policy() cannot be nested inside an array", index)
	}
	pol, explicitName, err := parseRateLimitAlgorithmCallArgs(p, depth, method)
	if err != nil {
		return builtRateLimitPolicy{}, fmt.Errorf("[%d]: %w", index, err)
	}
	if err := p.consumeOptionalAsConst(); err != nil {
		return builtRateLimitPolicy{}, err
	}
	return builtRateLimitPolicy{policy: pol, explicitName: explicitName}, nil
}

// parseRateLimitBundleCall parses `rateLimit.policy({ policies: [...], cooldown?, retryAfter? })`.
func parseRateLimitBundleCall(p *tsLiteralParser, depth int, imports serviceModuleImports) (*RateLimitConfig, error) {
	if err := p.skipWSAndComments(); err != nil {
		return nil, err
	}
	if p.pos >= len(p.src) || p.src[p.pos] != '(' {
		return nil, errors.New("expected '(' after rateLimit.policy")
	}
	p.pos++ // consume '('
	if err := p.skipWSAndComments(); err != nil {
		return nil, err
	}
	if p.pos >= len(p.src) || p.src[p.pos] != '{' {
		return nil, errors.New("rateLimit.policy() requires an options object literal")
	}
	p.pos++ // consume '{'
	cfg := &RateLimitConfig{Version: ratelimitpolicy.Version}
	seen := make(map[string]bool)

	for {
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.src) {
			return nil, errors.New("unterminated rateLimit.policy() options object")
		}
		if p.src[p.pos] == '}' {
			p.pos++
			break
		}
		if strings.HasPrefix(p.src[p.pos:], "...") {
			return nil, errors.New("spread properties are not supported in rateLimit.policy()")
		}
		if p.src[p.pos] == '[' {
			return nil, errors.New("computed property keys are not supported in rateLimit.policy()")
		}
		key, err := p.parseObjectKey()
		if err != nil {
			return nil, err
		}
		if seen[key] {
			return nil, fmt.Errorf("rateLimit.policy(): duplicate field %q", key)
		}
		seen[key] = true
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return nil, fmt.Errorf("rateLimit.policy(): expected ':' after %q", key)
		}
		p.pos++ // consume ':'
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Dispatch strictly over policies, cooldown, and retryAfter.
		switch key {
		case "policies":
			if p.pos >= len(p.src) || p.src[p.pos] != '[' {
				return nil, errors.New(`rateLimit.policy().policies must be an array of rateLimit.<algo>(...) builders`)
			}
			policies, err := parseRateLimitBuilderArray(p, depth+1, imports)
			if err != nil {
				return nil, fmt.Errorf("rateLimit.policy().policies: %w", err)
			}
			cfg.Policies = policies
		case "cooldown":
			val, err := p.parseValue(depth + 1)
			if err != nil {
				return nil, fmt.Errorf("rateLimit.policy().cooldown: %w", err)
			}
			cd, err := lowerTSRateLimitCooldown(val)
			if err != nil {
				return nil, fmt.Errorf("rateLimit.policy().cooldown: %w", err)
			}
			cfg.Cooldown = cd
		case "retryAfter":
			val, err := p.parseValue(depth + 1)
			if err != nil {
				return nil, fmt.Errorf("rateLimit.policy().retryAfter: %w", err)
			}
			ra, err := lowerTSRateLimitRetryAfter(val)
			if err != nil {
				return nil, fmt.Errorf("rateLimit.policy().retryAfter: %w", err)
			}
			cfg.RetryAfter = ra
		default:
			return nil, fmt.Errorf("rateLimit.policy(): unsupported option %q", key)
		}
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == '}' {
			p.pos++
			break
		}
		return nil, fmt.Errorf("rateLimit.policy(): expected ',' or '}' after %q", key)
	}
	if err := consumeClosingBuilderParen(p, "rateLimit.policy", "1 options object argument"); err != nil {
		return nil, err
	}
	// Require at least one quota/concurrency policy inside rateLimit.policy(...).
	if len(cfg.Policies) == 0 {
		return nil, errors.New(`rateLimit.policy() requires a non-empty "policies" array`)
	}
	return cfg, nil
}

// parseRateLimitAlgorithmCallArgs parses options for fixedWindow, rollingWindow, tokenBucket, or concurrency.
func parseRateLimitAlgorithmCallArgs(p *tsLiteralParser, depth int, method string) (ratelimitpolicy.Policy, bool, error) {
	// Reject unknown builder names fail-closed so typos never slip past validation.
	switch method {
	case "fixedWindow", "rollingWindow", "tokenBucket", "concurrency":
	default:
		return ratelimitpolicy.Policy{}, false, fmt.Errorf("unsupported rateLimit builder %q; expected fixedWindow, rollingWindow, tokenBucket, concurrency, or policy", method)
	}
	opts, err := consumeBuilderSingleObjectArg(p, depth, "rateLimit."+method)
	if err != nil {
		return ratelimitpolicy.Policy{}, false, err
	}
	return lowerTSRateLimitAlgorithmBuilder(method, opts)
}

// lowerTSRateLimitAlgorithmBuilder converts one rateLimit.<algo>({ ... }) options object into a canonical v3 Policy.
func lowerTSRateLimitAlgorithmBuilder(method string, opts TSObject) (ratelimitpolicy.Policy, bool, error) {
	pol := ratelimitpolicy.Policy{
		Mode:     "enforce",
		Unit:     "requests",
		// Default to workspace account scope so API-key, bearer, and OAuth services all work out of the box;
		// per-user OAuth services can opt into `per: "connection"` explicitly.
		Identity: ratelimitpolicy.BucketIdentity{Inputs: []ratelimitpolicy.IdentityInput{{Kind: "account"}}},
		Cost:     ratelimitpolicy.CostPlan{Default: 1, Rules: []ratelimitpolicy.CostRule{}},
	}
	var (
		explicitName bool
		limitVal     int64
		hasLimit     bool
		windowMs     int64
		hasWindow    bool
		capacityVal  int64
		hasCapacity  bool
		refillVal    int64
		hasRefill    bool
		intervalMs   int64
		hasInterval  bool
	)

	for _, field := range opts.Fields {
		// Validate every option strictly against the shared + algorithm-specific schema.
		switch field.Key {
		case "name":
			nameStr, ok := field.Value.(string)
			if !ok || strings.TrimSpace(nameStr) == "" || len(nameStr) > 64 || !policyBuilderNamePattern.MatchString(nameStr) {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.%s(): name must match ^[A-Za-z0-9._-]+$ (max 64 chars)", method)
			}
			pol.Name = nameStr
			explicitName = true
		case "mode":
			modeStr, ok := field.Value.(string)
			if !ok || (modeStr != "enforce" && modeStr != "observe") {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf(`rateLimit.%s(): mode must be "enforce" or "observe"`, method)
			}
			pol.Mode = ratelimitpolicy.Mode(modeStr)
		case "unit":
			unitStr, ok := field.Value.(string)
			if !ok || (unitStr != "requests" && unitStr != "points" && unitStr != "complexity" && unitStr != "quota_units") {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf(`rateLimit.%s(): unit must be "requests", "points", "complexity", or "quota_units"`, method)
			}
			pol.Unit = ratelimitpolicy.Unit(unitStr)
		case "per":
			identity, err := lowerTSRateLimitIdentity(field.Value)
			if err != nil {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.%s().per: %w", method, err)
			}
			pol.Identity = identity
		case "cost":
			costPlan, err := lowerTSRateLimitCost(field.Value)
			if err != nil {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.%s().cost: %w", method, err)
			}
			pol.Cost = costPlan
		case "responseSignals":
			signals, err := decodeTSStrictContract[ratelimitpolicy.ResponseSignals](field.Value, "responseSignals", nil)
			if err != nil {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.%s(): %w", method, err)
			}
			pol.ResponseSignals = signals
		case "limit":
			// Only window and concurrency builders accept `limit`.
			if method == "tokenBucket" {
				return ratelimitpolicy.Policy{}, false, errors.New(`rateLimit.tokenBucket(): use "capacity" instead of "limit"`)
			}
			n, err := parseTSPositiveInt64(field.Value, "limit", maxRateLimitUnits)
			if err != nil {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.%s(): %w", method, err)
			}
			limitVal, hasLimit = n, true
		case "window":
			// Only fixedWindow and rollingWindow accept `window`.
			if method != "fixedWindow" && method != "rollingWindow" {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf(`rateLimit.%s(): unsupported option "window"`, method)
			}
			ms, err := parseTSDurationMs(field.Value, "window", false)
			if err != nil {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.%s(): %w", method, err)
			}
			if ms > maxRateLimitWindowMs {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.%s(): window exceeds maximum of %dms", method, maxRateLimitWindowMs)
			}
			windowMs, hasWindow = ms, true
		case "capacity":
			if method != "tokenBucket" {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf(`rateLimit.%s(): unsupported option "capacity"`, method)
			}
			n, err := parseTSPositiveInt64(field.Value, "capacity", maxRateLimitUnits)
			if err != nil {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.tokenBucket(): %w", err)
			}
			capacityVal, hasCapacity = n, true
		case "refill":
			if method != "tokenBucket" {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf(`rateLimit.%s(): unsupported option "refill"`, method)
			}
			n, err := parseTSPositiveInt64(field.Value, "refill", maxRateLimitUnits)
			if err != nil {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.tokenBucket(): %w", err)
			}
			refillVal, hasRefill = n, true
		case "interval":
			if method != "tokenBucket" {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf(`rateLimit.%s(): unsupported option "interval"`, method)
			}
			ms, err := parseTSDurationMs(field.Value, "interval", false)
			if err != nil {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.tokenBucket(): %w", err)
			}
			if ms > maxRateLimitWindowMs {
				return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.tokenBucket(): interval exceeds maximum of %dms", maxRateLimitWindowMs)
			}
			intervalMs, hasInterval = ms, true
		default:
			return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.%s(): unsupported option %q", method, field.Key)
		}
	}

	// Populate the exact v3 algorithm branch and derive a clean default name when omitted.
	switch method {
	case "fixedWindow":
		if !hasLimit || !hasWindow {
			return ratelimitpolicy.Policy{}, false, errors.New(`rateLimit.fixedWindow() requires "limit" and "window"`)
		}
		pol.Algorithm = "fixed_window"
		pol.FixedWindow = &ratelimitpolicy.FixedWindow{Limit: limitVal, DurationMs: windowMs}
		if !explicitName {
			pol.Name = "fixed_window_" + FormatCompactDurationToken(windowMs)
		}
	case "rollingWindow":
		if !hasLimit || !hasWindow {
			return ratelimitpolicy.Policy{}, false, errors.New(`rateLimit.rollingWindow() requires "limit" and "window"`)
		}
		pol.Algorithm = "rolling_window"
		pol.RollingWindow = &ratelimitpolicy.RollingWindow{Limit: limitVal, DurationMs: windowMs}
		if !explicitName {
			pol.Name = "rolling_window_" + FormatCompactDurationToken(windowMs)
		}
	case "tokenBucket":
		if !hasCapacity || !hasRefill || !hasInterval {
			return ratelimitpolicy.Policy{}, false, errors.New(`rateLimit.tokenBucket() requires "capacity", "refill", and "interval"`)
		}
		pol.Algorithm = "token_bucket"
		pol.TokenBucket = &ratelimitpolicy.TokenBucket{
			Capacity:         capacityVal,
			RefillUnits:      refillVal,
			RefillIntervalMs: intervalMs,
		}
		if !explicitName {
			pol.Name = "token_bucket_" + FormatCompactDurationToken(intervalMs)
		}
	case "concurrency":
		if !hasLimit {
			return ratelimitpolicy.Policy{}, false, errors.New(`rateLimit.concurrency() requires "limit"`)
		}
		if limitVal > maxRateLimitConcurrency {
			return ratelimitpolicy.Policy{}, false, fmt.Errorf("rateLimit.concurrency(): limit must be between 1 and %d", maxRateLimitConcurrency)
		}
		pol.Algorithm = "concurrency"
		pol.Concurrency = &ratelimitpolicy.Concurrency{Limit: limitVal}
		if !explicitName {
			pol.Name = "concurrency"
		}
	}
	return pol, explicitName, nil
}

// finalizeRateLimitPolicies rejects duplicate explicit names and appends numeric suffixes to colliding auto-derived names.
func finalizeRateLimitPolicies(built []builtRateLimitPolicy) ([]ratelimitpolicy.Policy, error) {
	used := make(map[string]bool, len(built))
	// Reserve explicit names first so auto-derived names never collide with user-chosen names.
	for i, item := range built {
		if !item.explicitName {
			continue
		}
		if used[item.policy.Name] {
			return nil, fmt.Errorf("policies[%d]: duplicate policy name %q", i, item.policy.Name)
		}
		used[item.policy.Name] = true
	}
	out := make([]ratelimitpolicy.Policy, len(built))
	for i, item := range built {
		pol := item.policy
		if !item.explicitName {
			base := pol.Name
			candidate := base
			suffix := 2
			// Disambiguate colliding auto-names deterministically (`fixed_window_1m`, `fixed_window_1m_2`, ...).
			for used[candidate] {
				candidate = fmt.Sprintf("%s_%d", base, suffix)
				suffix++
			}
			pol.Name = candidate
			used[candidate] = true
		}
		out[i] = pol
	}
	return out, nil
}

// lowerTSRateLimitIdentity converts `per: "connection" | { kind, binding?, name? } | [...]` into BucketIdentity.
func lowerTSRateLimitIdentity(val any) (ratelimitpolicy.BucketIdentity, error) {
	var rawItems []any
	// Accept a single identity shorthand or an array of identity inputs.
	switch typed := val.(type) {
	case []any:
		rawItems = typed
	default:
		rawItems = []any{val}
	}
	if len(rawItems) == 0 || len(rawItems) > 8 {
		return ratelimitpolicy.BucketIdentity{}, errors.New("must contain between 1 and 8 identity inputs")
	}
	inputs := make([]ratelimitpolicy.IdentityInput, 0, len(rawItems))
	seen := make(map[ratelimitpolicy.IdentityKind]bool, len(rawItems))
	for i, item := range rawItems {
		inp, err := lowerOneRateLimitIdentityInput(item)
		if err != nil {
			return ratelimitpolicy.BucketIdentity{}, fmt.Errorf("[%d]: %w", i, err)
		}
		// Reject duplicate identity kinds matching Engine's uniqueness check.
		if seen[inp.Kind] {
			return ratelimitpolicy.BucketIdentity{}, fmt.Errorf("[%d]: duplicate identity kind %q", i, inp.Kind)
		}
		seen[inp.Kind] = true
		inputs = append(inputs, inp)
	}
	return ratelimitpolicy.BucketIdentity{Inputs: inputs}, nil
}

// lowerOneRateLimitIdentityInput converts one string or `{ kind, binding?, name? }` entry into an IdentityInput.
func lowerOneRateLimitIdentityInput(val any) (ratelimitpolicy.IdentityInput, error) {
	// String shorthand applies to context-only kinds (`connection`, `account`, `service_version`).
	if s, ok := val.(string); ok {
		kind := ratelimitpolicy.IdentityKind(s)
		switch kind {
		case "account", "service_version", "connection":
			return ratelimitpolicy.IdentityInput{Kind: kind}, nil
		case "project", "tenant", "resource", "ip_class":
			return ratelimitpolicy.IdentityInput{}, fmt.Errorf("identity kind %q requires { kind: %q, binding: \"...\" }", s, s)
		case "named_shared_credential_family":
			return ratelimitpolicy.IdentityInput{}, errors.New(`identity kind "named_shared_credential_family" requires { kind: "named_shared_credential_family", name: "..." }`)
		default:
			return ratelimitpolicy.IdentityInput{}, fmt.Errorf("unsupported identity kind %q", s)
		}
	}
	obj, ok := val.(TSObject)
	if !ok {
		return ratelimitpolicy.IdentityInput{}, errors.New("identity input must be a kind string or { kind, binding?, name? } object")
	}
	var inp ratelimitpolicy.IdentityInput
	for _, f := range obj.Fields {
		s, isStr := f.Value.(string)
		if !isStr {
			return ratelimitpolicy.IdentityInput{}, fmt.Errorf("field %q must be a static string", f.Key)
		}
		switch f.Key {
		case "kind":
			inp.Kind = ratelimitpolicy.IdentityKind(s)
		case "binding":
			inp.Binding = strings.TrimSpace(s)
		case "name":
			inp.Name = strings.TrimSpace(s)
		default:
			return ratelimitpolicy.IdentityInput{}, fmt.Errorf("unsupported identity field %q", f.Key)
		}
	}
	// Validate required/forbidden binding and name fields per Engine's identity kind rules.
	switch inp.Kind {
	case "account", "service_version", "connection":
		if inp.Binding != "" || inp.Name != "" {
			return ratelimitpolicy.IdentityInput{}, fmt.Errorf("identity kind %q cannot declare binding or name", inp.Kind)
		}
	case "project", "tenant", "resource", "ip_class":
		if inp.Binding == "" || len(inp.Binding) > 128 || inp.Name != "" {
			return ratelimitpolicy.IdentityInput{}, fmt.Errorf("identity kind %q requires only a non-empty binding", inp.Kind)
		}
	case "named_shared_credential_family":
		if inp.Name == "" || len(inp.Name) > 128 || inp.Binding != "" {
			return ratelimitpolicy.IdentityInput{}, errors.New(`identity kind "named_shared_credential_family" requires only a non-empty name`)
		}
	default:
		return ratelimitpolicy.IdentityInput{}, fmt.Errorf("unsupported identity kind %q", inp.Kind)
	}
	return inp, nil
}

// lowerTSRateLimitCost converts `cost: 1` or `cost: { default, rules? }` into a canonical CostPlan.
func lowerTSRateLimitCost(val any) (ratelimitpolicy.CostPlan, error) {
	// Numeric shorthand sets the default per-request cost directly.
	if _, isNum := val.(float64); isNum {
		n, err := parseTSPositiveInt64(val, "cost", maxRateLimitUnits)
		if err != nil {
			return ratelimitpolicy.CostPlan{}, err
		}
		return ratelimitpolicy.CostPlan{Default: n, Rules: []ratelimitpolicy.CostRule{}}, nil
	}
	obj, ok := val.(TSObject)
	if !ok {
		return ratelimitpolicy.CostPlan{}, errors.New("must be a positive integer or { default, rules? } object")
	}
	plan := ratelimitpolicy.CostPlan{Rules: []ratelimitpolicy.CostRule{}}
	hasDefault := false
	for _, f := range obj.Fields {
		switch f.Key {
		case "default":
			n, err := parseTSNonNegativeInt64(f.Value, "cost.default", maxRateLimitUnits)
			if err != nil {
				return ratelimitpolicy.CostPlan{}, err
			}
			plan.Default = n
			hasDefault = true
		case "rules":
			items, isArr := f.Value.([]any)
			if !isArr {
				return ratelimitpolicy.CostPlan{}, errors.New("cost.rules must be an array")
			}
			seenOps := make(map[string]bool, len(items))
			for idx, rawRule := range items {
				ruleObj, isObj := rawRule.(TSObject)
				if !isObj {
					return ratelimitpolicy.CostPlan{}, fmt.Errorf("cost.rules[%d] must be an object", idx)
				}
				var r ratelimitpolicy.CostRule
				hasRuleCost := false
				for _, rf := range ruleObj.Fields {
					switch rf.Key {
					case "operation":
						op, isStr := rf.Value.(string)
						if !isStr || strings.TrimSpace(op) == "" || len(op) > 512 {
							return ratelimitpolicy.CostPlan{}, fmt.Errorf("cost.rules[%d].operation must be a non-empty string", idx)
						}
						r.Operation = strings.TrimSpace(op)
					case "cost":
						c, err := parseTSNonNegativeInt64(rf.Value, "cost", maxRateLimitUnits)
						if err != nil {
							return ratelimitpolicy.CostPlan{}, fmt.Errorf("cost.rules[%d]: %w", idx, err)
						}
						r.Cost = c
						hasRuleCost = true
					default:
						return ratelimitpolicy.CostPlan{}, fmt.Errorf("cost.rules[%d]: unsupported field %q", idx, rf.Key)
					}
				}
				if r.Operation == "" || !hasRuleCost {
					return ratelimitpolicy.CostPlan{}, fmt.Errorf("cost.rules[%d] requires operation and cost", idx)
				}
				if seenOps[r.Operation] {
					return ratelimitpolicy.CostPlan{}, fmt.Errorf("cost.rules[%d]: duplicate operation %q", idx, r.Operation)
				}
				seenOps[r.Operation] = true
				plan.Rules = append(plan.Rules, r)
			}
		default:
			return ratelimitpolicy.CostPlan{}, fmt.Errorf("unsupported cost field %q", f.Key)
		}
	}
	// Default to 1 if omitted and no positive rule was declared.
	if !hasDefault && len(plan.Rules) == 0 {
		plan.Default = 1
	}
	positive := plan.Default > 0
	for _, r := range plan.Rules {
		if r.Cost > 0 {
			positive = true
			break
		}
	}
	if !positive {
		return ratelimitpolicy.CostPlan{}, errors.New("cost.default or at least one cost rule must be positive")
	}
	return plan, nil
}

// lowerTSRateLimitCooldown converts `{ on: StatusMatcher[], headers: [{ name, formats?, maxDelay }] }` into Cooldown.
func lowerTSRateLimitCooldown(val any) (*ratelimitpolicy.Cooldown, error) {
	obj, ok := val.(TSObject)
	if !ok {
		return nil, errors.New("must be a static object literal")
	}
	cd := &ratelimitpolicy.Cooldown{}
	for _, f := range obj.Fields {
		switch f.Key {
		case "on":
			ranges, err := parseTSStatusRangeList(f.Value, "on")
			if err != nil {
				return nil, err
			}
			cd.Statuses = make([]ratelimitpolicy.StatusRange, len(ranges))
			for i, r := range ranges {
				cd.Statuses[i] = ratelimitpolicy.StatusRange{Min: r.Min, Max: r.Max}
			}
		case "headers":
			items, isArr := f.Value.([]any)
			if !isArr || len(items) == 0 || len(items) > 16 {
				return nil, errors.New("headers must contain between 1 and 16 entries")
			}
			cd.Headers = make([]ratelimitpolicy.CooldownHeader, 0, len(items))
			for i, item := range items {
				hObj, isObj := item.(TSObject)
				if !isObj {
					return nil, fmt.Errorf("headers[%d] must be an object", i)
				}
				h, err := lowerOneCooldownHeader(hObj)
				if err != nil {
					return nil, fmt.Errorf("headers[%d]: %w", i, err)
				}
				cd.Headers = append(cd.Headers, h)
			}
		default:
			return nil, fmt.Errorf("unsupported cooldown field %q", f.Key)
		}
	}
	if len(cd.Statuses) == 0 || len(cd.Headers) == 0 {
		return nil, errors.New(`cooldown requires non-empty "on" statuses and "headers"`)
	}
	return cd, nil
}

// lowerOneCooldownHeader decodes `{ name, formats?, maxDelay }` into a ratelimitpolicy.CooldownHeader.
func lowerOneCooldownHeader(obj TSObject) (ratelimitpolicy.CooldownHeader, error) {
	h := ratelimitpolicy.CooldownHeader{
		Formats: []ratelimitpolicy.ResetFormat{"delta_seconds", "http_date"},
	}
	for _, f := range obj.Fields {
		switch f.Key {
		case "name":
			name, ok := f.Value.(string)
			if !ok || !validPolicyHeaderName(name) {
				return ratelimitpolicy.CooldownHeader{}, errors.New("name must be a valid HTTP header name")
			}
			h.Name = name
		case "formats":
			rawFormats, err := parseStaticStringSlice(f.Value, "formats")
			if err != nil || len(rawFormats) == 0 {
				return ratelimitpolicy.CooldownHeader{}, errors.New("formats must be a non-empty array of reset format names")
			}
			formats := make([]ratelimitpolicy.ResetFormat, 0, len(rawFormats))
			for _, rf := range rawFormats {
				if !validRateLimitResetFormat(rf) {
					return ratelimitpolicy.CooldownHeader{}, fmt.Errorf("unsupported reset format %q", rf)
				}
				formats = append(formats, ratelimitpolicy.ResetFormat(rf))
			}
			h.Formats = formats
		case "maxDelay":
			ms, err := parseTSDurationMs(f.Value, "maxDelay", false)
			if err != nil {
				return ratelimitpolicy.CooldownHeader{}, err
			}
			if ms > maxPolicyDurationMs {
				return ratelimitpolicy.CooldownHeader{}, fmt.Errorf("maxDelay exceeds maximum of %dms", maxPolicyDurationMs)
			}
			h.MaxDelayMs = ms
		default:
			return ratelimitpolicy.CooldownHeader{}, fmt.Errorf("unsupported cooldown header field %q", f.Key)
		}
	}
	if h.Name == "" || h.MaxDelayMs <= 0 {
		return ratelimitpolicy.CooldownHeader{}, errors.New(`cooldown header requires "name" and "maxDelay"`)
	}
	return h, nil
}

// lowerTSRateLimitRetryAfter converts `{ enabled?, maxDelay }` into ratelimitpolicy.RetryAfterConfig.
func lowerTSRateLimitRetryAfter(val any) (*ratelimitpolicy.RetryAfterConfig, error) {
	obj, ok := val.(TSObject)
	if !ok {
		return nil, errors.New("must be a static object literal")
	}
	ra := &ratelimitpolicy.RetryAfterConfig{Enabled: true}
	for _, f := range obj.Fields {
		switch f.Key {
		case "enabled":
			b, isBool := f.Value.(bool)
			if !isBool {
				return nil, errors.New(`field "enabled" must be a boolean`)
			}
			ra.Enabled = b
		case "maxDelay":
			ms, err := parseTSDurationMs(f.Value, "maxDelay", false)
			if err != nil {
				return nil, err
			}
			if ms > maxPolicyDurationMs {
				return nil, fmt.Errorf("maxDelay exceeds maximum of %dms", maxPolicyDurationMs)
			}
			ra.MaxDelayMs = ms
		default:
			return nil, fmt.Errorf("unsupported retryAfter field %q", f.Key)
		}
	}
	if ra.MaxDelayMs <= 0 {
		return nil, errors.New(`retryAfter requires "maxDelay"`)
	}
	return ra, nil
}

// --- Retry builders (`retry.*`) ---

// parseServiceRetryValue parses `executionPolicy.retry` as a `retry.on(...)`/`retry.onError(...)` call, an array of
// retry rule calls, or a canonical v3 object literal.
func parseServiceRetryValue(p *tsLiteralParser, depth int, imports serviceModuleImports) (*RetryConfig, error) {
	if depth > maxStaticTSLiteralDepth {
		return nil, errors.New("static literal exceeds maximum nesting depth")
	}
	if err := p.skipWSAndComments(); err != nil {
		return nil, err
	}
	if p.pos >= len(p.src) {
		return nil, errors.New("unexpected end of retry declaration")
	}
	var cfg *RetryConfig
	var err error
	switch p.src[p.pos] {
	case '(':
		// Unwrap grouped parenthesized retry declarations.
		p.pos++
		cfg, err = parseServiceRetryValue(p, depth+1, imports)
		if err != nil {
			return nil, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return nil, errors.New("expected closing ')' in retry declaration")
		}
		p.pos++
	case '{':
		// Plain v3 retry contract objects remain supported via strict contract decoding.
		obj, parseErr := p.parseObject(depth + 1)
		if parseErr != nil {
			return nil, parseErr
		}
		cfg, err = decodeTSStrictContract[RetryConfig](obj, "retry", nil)
	case '[':
		// Ordered array of retry.on(...) / retry.onError(...) rule builders.
		rules, arrErr := parseRetryBuilderArray(p, depth+1, imports)
		if arrErr != nil {
			return nil, arrErr
		}
		cfg = &RetryConfig{Version: retrypolicy.Version, Rules: rules}
	default:
		if isJSIdentStart(p.src[p.pos]) {
			rule, ruleErr := parseRetryBuilderCall(p, depth+1, imports)
			if ruleErr != nil {
				return nil, ruleErr
			}
			cfg = &RetryConfig{Version: retrypolicy.Version, Rules: []retrypolicy.Rule{rule}}
		} else {
			return nil, errors.New("retry must be a retry.on(...) / retry.onError(...) call, array of rules, or static v3 object")
		}
	}
	if err != nil {
		return nil, err
	}
	if err := p.consumeOptionalAsConst(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// parseRetryBuilderArray parses `[retry.on(...), retry.onError(...)]` preserving first-match rule order.
func parseRetryBuilderArray(p *tsLiteralParser, depth int, imports serviceModuleImports) ([]retrypolicy.Rule, error) {
	p.pos++ // consume '['
	rules := make([]retrypolicy.Rule, 0)
	for {
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.src) {
			return nil, errors.New("unterminated retry array")
		}
		if p.src[p.pos] == ']' {
			p.pos++
			break
		}
		if strings.HasPrefix(p.src[p.pos:], "...") {
			return nil, errors.New("spread elements are not supported in retry array")
		}
		if p.src[p.pos] == ',' {
			return nil, errors.New("sparse array elements are not supported in retry array")
		}
		rule, err := parseRetryArrayElement(p, depth+1, len(rules), imports)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == ']' {
			p.pos++
			break
		}
		return nil, errors.New("expected ',' or ']' in retry array")
	}
	// Require 1..32 retry rules matching Engine bounds.
	if len(rules) == 0 {
		return nil, errors.New("retry array requires at least 1 rule")
	}
	if len(rules) > maxRetryRuleCount {
		return nil, fmt.Errorf("retry supports at most %d rules", maxRetryRuleCount)
	}
	return rules, nil
}

// parseRetryArrayElement parses one element of a retry builder array (supporting optional outer parentheses).
func parseRetryArrayElement(p *tsLiteralParser, depth, index int, imports serviceModuleImports) (retrypolicy.Rule, error) {
	if depth > maxStaticTSLiteralDepth {
		return retrypolicy.Rule{}, errors.New("static literal exceeds maximum nesting depth")
	}
	if err := p.skipWSAndComments(); err != nil {
		return retrypolicy.Rule{}, err
	}
	if p.pos >= len(p.src) {
		return retrypolicy.Rule{}, fmt.Errorf("[%d]: unexpected end of retry array", index)
	}
	if p.src[p.pos] == '(' {
		p.pos++
		rule, err := parseRetryArrayElement(p, depth+1, index, imports)
		if err != nil {
			return retrypolicy.Rule{}, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return retrypolicy.Rule{}, err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return retrypolicy.Rule{}, fmt.Errorf("[%d]: expected closing ')'", index)
		}
		p.pos++
		if err := p.consumeOptionalAsConst(); err != nil {
			return retrypolicy.Rule{}, err
		}
		return rule, nil
	}
	if !isJSIdentStart(p.src[p.pos]) {
		return retrypolicy.Rule{}, fmt.Errorf("[%d]: expected retry.on(...) or retry.onError(...)", index)
	}
	rule, err := parseRetryBuilderCall(p, depth+1, imports)
	if err != nil {
		return retrypolicy.Rule{}, fmt.Errorf("[%d]: %w", index, err)
	}
	if err := p.consumeOptionalAsConst(); err != nil {
		return retrypolicy.Rule{}, err
	}
	return rule, nil
}

// parseRetryBuilderCall parses `retry.on(statuses, options)` or `retry.onError(errors, options)`.
func parseRetryBuilderCall(p *tsLiteralParser, depth int, imports serviceModuleImports) (retrypolicy.Rule, error) {
	ident := p.readIdent()
	if ident == "true" || ident == "false" {
		return retrypolicy.Rule{}, errors.New("retry must be a retry.on(...) / retry.onError(...) call, array of rules, or static v3 object")
	}
	method, err := parsePolicyBuilderMethodName(p, ident, "retry", imports.retryIdents, imports)
	if err != nil {
		return retrypolicy.Rule{}, err
	}
	if method != "on" && method != "onError" {
		return retrypolicy.Rule{}, fmt.Errorf("unsupported retry builder %q; expected on or onError", method)
	}
	callLabel := "retry." + method
	if err := p.skipWSAndComments(); err != nil {
		return retrypolicy.Rule{}, err
	}
	if p.pos >= len(p.src) || p.src[p.pos] != '(' {
		return retrypolicy.Rule{}, fmt.Errorf("expected '(' after %s", callLabel)
	}
	p.pos++ // consume '('
	if err := p.skipWSAndComments(); err != nil {
		return retrypolicy.Rule{}, err
	}
	if p.pos < len(p.src) && p.src[p.pos] == ')' {
		return retrypolicy.Rule{}, fmt.Errorf("%s() requires a match list and options object", callLabel)
	}
	if strings.HasPrefix(p.src[p.pos:], "...") {
		return retrypolicy.Rule{}, fmt.Errorf("spread arguments are not supported in %s(...)", callLabel)
	}
	// First argument is the status-matcher array (`retry.on`) or transport error array (`retry.onError`).
	firstArg, err := p.parseValue(depth + 1)
	if err != nil {
		return retrypolicy.Rule{}, fmt.Errorf("%s(): %w", callLabel, err)
	}
	if err := p.skipWSAndComments(); err != nil {
		return retrypolicy.Rule{}, err
	}
	// Require a second argument object declaring safe methods/operationKinds or idempotencyHeader.
	var opts TSObject
	if p.pos < len(p.src) && p.src[p.pos] == ',' {
		p.pos++
		if err := p.skipWSAndComments(); err != nil {
			return retrypolicy.Rule{}, err
		}
		if p.pos < len(p.src) && p.src[p.pos] != ')' {
			if strings.HasPrefix(p.src[p.pos:], "...") {
				return retrypolicy.Rule{}, fmt.Errorf("spread arguments are not supported in %s(...)", callLabel)
			}
			secondArg, err := p.parseValue(depth + 1)
			if err != nil {
				return retrypolicy.Rule{}, fmt.Errorf("%s(): %w", callLabel, err)
			}
			var isObj bool
			opts, isObj = secondArg.(TSObject)
			if !isObj {
				return retrypolicy.Rule{}, fmt.Errorf("%s() second argument must be an options object literal", callLabel)
			}
		}
	}
	if err := consumeClosingBuilderParen(p, callLabel, "2 arguments"); err != nil {
		return retrypolicy.Rule{}, err
	}
	return lowerTSRetryRuleBuilder(method, firstArg, opts)
}

// lowerTSRetryRuleBuilder lowers `retry.on(statuses, opts)` or `retry.onError(errors, opts)` into a validated v3 Rule.
func lowerTSRetryRuleBuilder(method string, matchVal any, opts TSObject) (retrypolicy.Rule, error) {
	rule := retrypolicy.Rule{
		Predicates: retrypolicy.Predicates{
			Methods:                 []string{},
			OperationKinds:          []retrypolicy.OperationKind{},
			Statuses:                []retrypolicy.StatusRange{},
			Errors:                  []retrypolicy.ErrorKind{},
			RequiredProviderHeaders: []string{},
		},
		Action: retrypolicy.Action{
			MaxAttempts:  defaultRetryMaxAttempts,
			MaxElapsedMs: defaultRetryMaxElapsedMs,
			Backoff: retrypolicy.Backoff{
				Strategy:    "exponential",
				BaseDelayMs: defaultRetryBaseDelayMs,
				MaxDelayMs:  defaultRetryMaxDelayMs,
				JitterMs:    defaultRetryJitterMs,
			},
			RetryAfterHeaders: []retrypolicy.RetryAfterHeader{},
		},
	}

	// Lower the primary failure predicate (either statuses or transport errors, never both).
	if method == "on" {
		ranges, err := parseTSStatusRangeList(matchVal, "statuses")
		if err != nil {
			return retrypolicy.Rule{}, fmt.Errorf("retry.on(): %w", err)
		}
		rule.Predicates.Statuses = ranges
	} else {
		errs, err := parseTSRetryErrorKindList(matchVal)
		if err != nil {
			return retrypolicy.Rule{}, fmt.Errorf("retry.onError(): %w", err)
		}
		rule.Predicates.Errors = errs
	}

	var (
		hasBodyReplay      bool
		hasIdempotencyHdr  bool
		hasIdempotencyObj  bool
		pendingRetryAfter  []TSObject
	)

	for _, f := range opts.Fields {
		switch f.Key {
		case "methods":
			methods, err := parseTSHTTPMethods(f.Value)
			if err != nil {
				return retrypolicy.Rule{}, fmt.Errorf("retry.%s().methods: %w", method, err)
			}
			rule.Predicates.Methods = methods
		case "operationKinds":
			kinds, err := parseTSRetryOperationKinds(f.Value)
			if err != nil {
				return retrypolicy.Rule{}, fmt.Errorf("retry.%s().operationKinds: %w", method, err)
			}
			rule.Predicates.OperationKinds = kinds
		case "idempotencyHeader":
			hdr, ok := f.Value.(string)
			if !ok || !validPolicyHeaderName(hdr) {
				return retrypolicy.Rule{}, fmt.Errorf("retry.%s().idempotencyHeader must be a valid HTTP header name", method)
			}
			hasIdempotencyHdr = true
			rule.Predicates.IdempotencyKey = retrypolicy.IdempotencyKeyPredicate{
				Requirement: "required",
				Header:      hdr,
			}
		case "idempotencyKey":
			pred, err := parseTSIdempotencyKeyPredicate(f.Value)
			if err != nil {
				return retrypolicy.Rule{}, fmt.Errorf("retry.%s().idempotencyKey: %w", method, err)
			}
			hasIdempotencyObj = true
			rule.Predicates.IdempotencyKey = pred
		case "bodyReplayability":
			s, ok := f.Value.(string)
			if !ok || (s != "any" && s != "replayable") {
				return retrypolicy.Rule{}, fmt.Errorf(`retry.%s().bodyReplayability must be "any" or "replayable"`, method)
			}
			hasBodyReplay = true
			rule.Predicates.BodyReplayability = retrypolicy.BodyReplayability(s)
		case "requiredHeaders":
			hdrs, err := parseTSHeaderList(f.Value, "requiredHeaders", 16)
			if err != nil {
				return retrypolicy.Rule{}, fmt.Errorf("retry.%s(): %w", method, err)
			}
			rule.Predicates.RequiredProviderHeaders = hdrs
		case "maxAttempts":
			n, err := parseTSPositiveInt64(f.Value, "maxAttempts", maxRetryAttemptCount)
			if err != nil || n < 2 {
				return retrypolicy.Rule{}, fmt.Errorf("retry.%s(): maxAttempts must be an integer between 2 and %d", method, maxRetryAttemptCount)
			}
			rule.Action.MaxAttempts = int(n)
		case "maxElapsed":
			ms, err := parseTSDurationMs(f.Value, "maxElapsed", false)
			if err != nil {
				return retrypolicy.Rule{}, fmt.Errorf("retry.%s(): %w", method, err)
			}
			if ms > maxPolicyDurationMs {
				return retrypolicy.Rule{}, fmt.Errorf("retry.%s(): maxElapsed exceeds maximum of %dms", method, maxPolicyDurationMs)
			}
			rule.Action.MaxElapsedMs = ms
		case "backoff":
			bo, err := parseTSRetryBackoff(f.Value)
			if err != nil {
				return retrypolicy.Rule{}, fmt.Errorf("retry.%s().backoff: %w", method, err)
			}
			rule.Action.Backoff = bo
		case "retryAfter":
			items, isArr := f.Value.([]any)
			if !isArr || len(items) > 8 {
				return retrypolicy.Rule{}, fmt.Errorf("retry.%s().retryAfter must be an array of up to 8 entries", method)
			}
			pendingRetryAfter = make([]TSObject, 0, len(items))
			for idx, rawItem := range items {
				obj, isObj := rawItem.(TSObject)
				if !isObj {
					return retrypolicy.Rule{}, fmt.Errorf("retry.%s().retryAfter[%d] must be an object", method, idx)
				}
				pendingRetryAfter = append(pendingRetryAfter, obj)
			}
		default:
			return retrypolicy.Rule{}, fmt.Errorf("retry.%s(): unsupported option %q", method, f.Key)
		}
	}

	// Reject competing idempotencyHeader shorthand and explicit idempotencyKey object.
	if hasIdempotencyHdr && hasIdempotencyObj {
		return retrypolicy.Rule{}, fmt.Errorf(`retry.%s(): specify either "idempotencyHeader" or "idempotencyKey", not both`, method)
	}
	// Default idempotencyKey to "any" when omitted.
	if !hasIdempotencyHdr && !hasIdempotencyObj {
		rule.Predicates.IdempotencyKey = retrypolicy.IdempotencyKeyPredicate{Requirement: "any"}
	}
	// Default bodyReplayability to "replayable" whenever an idempotency key is required, or "any" for safe reads.
	if !hasBodyReplay {
		if rule.Predicates.IdempotencyKey.Requirement == "required" {
			rule.Predicates.BodyReplayability = "replayable"
		} else {
			rule.Predicates.BodyReplayability = "any"
		}
	}
	// Enforce Engine's write/mutation retry safety rule locally so unsafe configs fail fast during `service validate`.
	if isUnsafeRetryPredicates(rule.Predicates) && (rule.Predicates.BodyReplayability != "replayable" || rule.Predicates.IdempotencyKey.Requirement != "required") {
		return retrypolicy.Rule{}, fmt.Errorf(`retry.%s(): write or unscoped retries require safe methods/operationKinds (for example methods: ["GET", "HEAD"] or operationKinds: ["read"]) or idempotencyHeader with replayable body`, method)
	}

	// Resolve retryAfter headers after maxElapsed is finalized so default and bound checks compare against exact maxElapsedMs.
	if len(pendingRetryAfter) > 0 {
		headers, err := lowerTSRetryAfterHeaders(pendingRetryAfter, rule.Action.MaxElapsedMs)
		if err != nil {
			return retrypolicy.Rule{}, fmt.Errorf("retry.%s().retryAfter: %w", method, err)
		}
		rule.Action.RetryAfterHeaders = headers
	}
	return rule, nil
}

// isUnsafeRetryPredicates mirrors Engine's retrypolicy safety rule requiring replayability and idempotency keys on writes.
func isUnsafeRetryPredicates(pred retrypolicy.Predicates) bool {
	if len(pred.OperationKinds) > 0 {
		for _, k := range pred.OperationKinds {
			if k != "read" && k != "delete" && k != "query" {
				return true
			}
		}
		return false
	}
	if len(pred.Methods) == 0 {
		return true
	}
	for _, m := range pred.Methods {
		switch m {
		case "GET", "HEAD", "PUT", "DELETE", "OPTIONS", "TRACE":
		default:
			return true
		}
	}
	return false
}

// parseTSRetryBackoff converts `{ strategy?, base?, max?, jitter? }` into a canonical retrypolicy.Backoff.
func parseTSRetryBackoff(val any) (retrypolicy.Backoff, error) {
	obj, ok := val.(TSObject)
	if !ok {
		return retrypolicy.Backoff{}, errors.New("must be a static object literal")
	}
	bo := retrypolicy.Backoff{
		Strategy:    "exponential",
		BaseDelayMs: defaultRetryBaseDelayMs,
		MaxDelayMs:  defaultRetryMaxDelayMs,
		JitterMs:    defaultRetryJitterMs,
	}
	hasMax := false
	hasJitter := false
	for _, f := range obj.Fields {
		switch f.Key {
		case "strategy":
			s, isStr := f.Value.(string)
			if !isStr || (s != "exponential" && s != "fixed") {
				return retrypolicy.Backoff{}, errors.New(`strategy must be "exponential" or "fixed"`)
			}
			bo.Strategy = retrypolicy.BackoffStrategy(s)
		case "base":
			ms, err := parseTSDurationMs(f.Value, "base", true)
			if err != nil {
				return retrypolicy.Backoff{}, err
			}
			bo.BaseDelayMs = ms
		case "max":
			ms, err := parseTSDurationMs(f.Value, "max", true)
			if err != nil {
				return retrypolicy.Backoff{}, err
			}
			bo.MaxDelayMs = ms
			hasMax = true
		case "jitter":
			ms, err := parseTSDurationMs(f.Value, "jitter", true)
			if err != nil {
				return retrypolicy.Backoff{}, err
			}
			bo.JitterMs = ms
			hasJitter = true
		default:
			return retrypolicy.Backoff{}, fmt.Errorf("unsupported backoff option %q", f.Key)
		}
	}
	// Derive sensible max delay when omitted (exact base for fixed backoff, or at least base for exponential).
	if !hasMax {
		if bo.Strategy == "fixed" || bo.BaseDelayMs > bo.MaxDelayMs {
			bo.MaxDelayMs = bo.BaseDelayMs
		}
	}
	// Cap default jitter at maxDelayMs when user customized a tiny max without specifying jitter.
	if !hasJitter && bo.JitterMs > bo.MaxDelayMs {
		bo.JitterMs = bo.MaxDelayMs
	}
	// Enforce Engine backoff ordering invariants locally.
	if bo.BaseDelayMs < 0 || bo.MaxDelayMs < bo.BaseDelayMs || bo.MaxDelayMs > maxPolicyDurationMs {
		return retrypolicy.Backoff{}, fmt.Errorf("backoff delays must satisfy 0 <= base <= max <= %dms", maxPolicyDurationMs)
	}
	if bo.JitterMs < 0 || bo.JitterMs > bo.MaxDelayMs {
		return retrypolicy.Backoff{}, errors.New("jitter must be between 0 and max")
	}
	return bo, nil
}

// lowerTSRetryAfterHeaders lowers `[{ header, formats?, maxDelay? }]` into canonical RetryAfterHeader slices.
func lowerTSRetryAfterHeaders(objs []TSObject, maxElapsedMs int64) ([]retrypolicy.RetryAfterHeader, error) {
	out := make([]retrypolicy.RetryAfterHeader, 0, len(objs))
	seen := make(map[string]bool, len(objs))
	for i, obj := range objs {
		defaultMax := defaultRetryAfterMaxMs
		if maxElapsedMs < defaultMax {
			defaultMax = maxElapsedMs
		}
		h := retrypolicy.RetryAfterHeader{
			Formats:    []retrypolicy.RetryAfterFormat{"delta_seconds", "http_date"},
			MaxDelayMs: defaultMax,
		}
		for _, f := range obj.Fields {
			switch f.Key {
			case "header", "name":
				name, isStr := f.Value.(string)
				if !isStr || !validPolicyHeaderName(name) {
					return nil, fmt.Errorf("[%d]: header must be a valid HTTP header name", i)
				}
				h.Name = name
			case "formats":
				rawFormats, err := parseStaticStringSlice(f.Value, "formats")
				if err != nil || len(rawFormats) == 0 || len(rawFormats) > 8 {
					return nil, fmt.Errorf("[%d]: formats must contain between 1 and 8 entries", i)
				}
				formats := make([]retrypolicy.RetryAfterFormat, 0, len(rawFormats))
				seenFmt := make(map[string]bool, len(rawFormats))
				for _, rf := range rawFormats {
					if !validRetryAfterFormat(rf) {
						return nil, fmt.Errorf("[%d]: unsupported retryAfter format %q", i, rf)
					}
					if seenFmt[rf] {
						return nil, fmt.Errorf("[%d]: duplicate format %q", i, rf)
					}
					seenFmt[rf] = true
					formats = append(formats, retrypolicy.RetryAfterFormat(rf))
				}
				h.Formats = formats
			case "maxDelay":
				ms, err := parseTSDurationMs(f.Value, "maxDelay", false)
				if err != nil {
					return nil, fmt.Errorf("[%d]: %w", i, err)
				}
				h.MaxDelayMs = ms
			default:
				return nil, fmt.Errorf("[%d]: unsupported retryAfter field %q", i, f.Key)
			}
		}
		if h.Name == "" {
			return nil, fmt.Errorf("[%d]: requires header name", i)
		}
		lowerName := strings.ToLower(h.Name)
		if seen[lowerName] {
			return nil, fmt.Errorf("[%d]: duplicate header %q", i, h.Name)
		}
		seen[lowerName] = true
		// Enforce Engine's rule that retryAfter maxDelay cannot exceed the rule's maxElapsed budget.
		if h.MaxDelayMs < 1 || h.MaxDelayMs > maxElapsedMs {
			return nil, fmt.Errorf("[%d]: maxDelay must be positive and no greater than maxElapsed (%dms)", i, maxElapsedMs)
		}
		out = append(out, h)
	}
	return out, nil
}

// --- Pagination builders (`paginate.*`) ---

// parseServicePaginationValue parses `executionPolicy.pagination` as a `paginate.<strategy>(...)` call or raw v3 object.
func parseServicePaginationValue(p *tsLiteralParser, depth int, imports serviceModuleImports) (*PaginationConfig, error) {
	if depth > maxStaticTSLiteralDepth {
		return nil, errors.New("static literal exceeds maximum nesting depth")
	}
	if err := p.skipWSAndComments(); err != nil {
		return nil, err
	}
	if p.pos >= len(p.src) {
		return nil, errors.New("unexpected end of pagination declaration")
	}
	var cfg *PaginationConfig
	var err error
	switch p.src[p.pos] {
	case '(':
		p.pos++
		cfg, err = parseServicePaginationValue(p, depth+1, imports)
		if err != nil {
			return nil, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return nil, errors.New("expected closing ')' in pagination declaration")
		}
		p.pos++
	case '{':
		// Plain v3 pagination contracts (for example GraphQL templates or conditional paths) pass through strictly.
		obj, parseErr := p.parseObject(depth + 1)
		if parseErr != nil {
			return nil, parseErr
		}
		cfg, err = decodeTSStrictContract[PaginationConfig](obj, "pagination", nil)
	default:
		if isJSIdentStart(p.src[p.pos]) {
			cfg, err = parsePaginateBuilderCall(p, depth+1, imports)
		} else {
			return nil, errors.New("pagination must be a paginate.<strategy>(...) builder call or static v3 object")
		}
	}
	if err != nil {
		return nil, err
	}
	if err := p.consumeOptionalAsConst(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// parsePaginateBuilderCall parses one `paginate.<strategy>({ ... })` call and lowers it to canonical pagination v3.
func parsePaginateBuilderCall(p *tsLiteralParser, depth int, imports serviceModuleImports) (*PaginationConfig, error) {
	ident := p.readIdent()
	if ident == "true" || ident == "false" {
		return nil, errors.New("pagination must be a paginate.<strategy>(...) builder call or static v3 object")
	}
	method, err := parsePolicyBuilderMethodName(p, ident, "paginate", imports.paginateIdents, imports)
	if err != nil {
		return nil, err
	}
	switch method {
	case "cursor", "offset", "page", "linkHeader", "nextUrl":
	default:
		return nil, fmt.Errorf("unsupported paginate builder %q; expected cursor, offset, page, linkHeader, or nextUrl", method)
	}
	opts, err := consumeBuilderSingleObjectArg(p, depth, "paginate."+method)
	if err != nil {
		return nil, err
	}
	switch method {
	case "cursor":
		return lowerTSPaginateCursor(opts)
	case "offset":
		return lowerTSPaginateOffset(opts)
	case "page":
		return lowerTSPaginatePage(opts)
	case "linkHeader":
		return lowerTSPaginateLinkHeader(opts)
	case "nextUrl":
		return lowerTSPaginateNextURL(opts)
	default:
		return nil, fmt.Errorf("unsupported paginate builder %q", method)
	}
}

// lowerTSPaginateCursor lowers `paginate.cursor({ param, items, next, valueType?, pageSize?, hasMore?, stopOnEmptyItems?, repeatedValue?, limits? })`.
func lowerTSPaginateCursor(opts TSObject) (*PaginationConfig, error) {
	var (
		target           pagination.RequestTarget
		hasParam         bool
		itemsPath        string
		nextVal          any
		hasNext          bool
		valueType        = "string"
		pageSizeTarget   pagination.RequestTarget
		pageSizeCount    int64
		hasPageSize      bool
		hasMorePath      string
		stopOnEmptyItems = true
		repeatedValue    = "error"
		limits           = defaultPaginationLimits()
	)
	for _, f := range opts.Fields {
		switch f.Key {
		case "param":
			t, err := parseTSParamTarget(f.Value, "param")
			if err != nil {
				return nil, fmt.Errorf("paginate.cursor(): %w", err)
			}
			target, hasParam = t, true
		case "items":
			p, err := parseTSPaginationItemsPath(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.cursor().items: %w", err)
			}
			itemsPath = p
		case "next":
			nextVal, hasNext = f.Value, true
		case "valueType":
			s, ok := f.Value.(string)
			if !ok || (s != "string" && s != "integer") {
				return nil, errors.New(`paginate.cursor().valueType must be "string" or "integer"`)
			}
			valueType = s
		case "pageSize":
			t, sz, err := parseTSPaginationPageSize(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.cursor().pageSize: %w", err)
			}
			pageSizeTarget, pageSizeCount, hasPageSize = t, sz, true
		case "hasMore":
			p, err := parseTSPaginationBodyPath(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.cursor().hasMore: %w", err)
			}
			hasMorePath = p
		case "stopOnEmptyItems":
			b, ok := f.Value.(bool)
			if !ok {
				return nil, errors.New("paginate.cursor().stopOnEmptyItems must be a boolean")
			}
			stopOnEmptyItems = b
		case "repeatedValue":
			rv, err := parseTSRepeatedValue(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.cursor(): %w", err)
			}
			repeatedValue = rv
		case "limits":
			l, err := parseTSPaginationLimits(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.cursor().limits: %w", err)
			}
			limits = l
		default:
			return nil, fmt.Errorf("paginate.cursor(): unsupported option %q", f.Key)
		}
	}
	if !hasParam || itemsPath == "" || !hasNext {
		return nil, errors.New(`paginate.cursor() requires "param", "items", and "next"`)
	}
	nextSource, err := parseTSPaginationNextSource(nextVal, valueType, true)
	if err != nil {
		return nil, fmt.Errorf("paginate.cursor().next: %w", err)
	}
	requestSteps := []pagination.RequestStep{
		{
			State:     "cursor",
			Target:    target,
			ValueType: valueType,
			Apply:     "subsequent",
		},
	}
	if hasPageSize {
		// Reject duplicate request targets when pageSize targets the same param as cursor.
		if pageSizeTarget == target {
			return nil, errors.New("paginate.cursor(): pageSize.param cannot match cursor param")
		}
		sz := pageSizeCount
		requestSteps = append(requestSteps, pagination.RequestStep{
			State:     "page_size",
			Target:    pageSizeTarget,
			ValueType: "integer",
			Constant:  &pagination.Scalar{Type: "integer", Integer: &sz},
			Apply:     "all",
		})
	}
	responseValues := []pagination.ResponseValue{
		{Name: "next_cursor", Source: nextSource},
	}
	var conditions []pagination.ResponseCondition
	if hasMorePath != "" {
		responseValues = append(responseValues, pagination.ResponseValue{
			Name: "has_more",
			Source: pagination.ValueSource{
				Location:  "body",
				Path:      hasMorePath,
				ValueType: "boolean",
			},
		})
		fVal := false
		conditions = append(conditions, pagination.ResponseCondition{
			ResponseValue: "has_more",
			Operator:      "equals",
			Value:         &pagination.Scalar{Type: "boolean", Boolean: &fVal},
		})
	}
	return &PaginationConfig{
		Version: 3,
		Request: requestSteps,
		Response: pagination.ResponsePlan{
			Items:  pagination.ItemsSource{Path: itemsPath},
			Values: responseValues,
		},
		Continuation: []pagination.ContinuationStep{
			{Kind: "token", State: "cursor", ResponseValue: "next_cursor"},
		},
		Termination: pagination.Termination{
			StopOnEmptyItems:    stopOnEmptyItems,
			StopOnMissingValues: []string{"next_cursor"},
			Conditions:          conditions,
			RepeatedValue:       repeatedValue,
		},
		Limits: limits,
	}, nil
}

// lowerTSPaginateOffset lowers `paginate.offset({ param, items, initial?, step?, pageSize?, total?, stopOnShortPage?, stopOnEmptyItems?, repeatedValue?, limits? })`.
func lowerTSPaginateOffset(opts TSObject) (*PaginationConfig, error) {
	var (
		target             pagination.RequestTarget
		hasParam           bool
		itemsPath          string
		initial            int64
		step               int64
		hasStep            bool
		pageSizeTarget     pagination.RequestTarget
		pageSizeCount      int64
		hasPageSize        bool
		totalPath          string
		stopOnShortPageSet bool
		stopOnShortPage    = true
		stopOnEmptyItems   = true
		repeatedValue      = "error"
		limits             = defaultPaginationLimits()
	)
	for _, f := range opts.Fields {
		switch f.Key {
		case "param":
			t, err := parseTSParamTarget(f.Value, "param")
			if err != nil {
				return nil, fmt.Errorf("paginate.offset(): %w", err)
			}
			target, hasParam = t, true
		case "items":
			p, err := parseTSPaginationItemsPath(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.offset().items: %w", err)
			}
			itemsPath = p
		case "initial":
			n, err := parseTSNonNegativeInt64(f.Value, "initial", math.MaxInt32)
			if err != nil {
				return nil, fmt.Errorf("paginate.offset(): %w", err)
			}
			initial = n
		case "step":
			n, err := parseTSPositiveInt64(f.Value, "step", math.MaxInt32)
			if err != nil {
				return nil, fmt.Errorf("paginate.offset(): %w", err)
			}
			step, hasStep = n, true
		case "pageSize":
			t, sz, err := parseTSPaginationPageSize(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.offset().pageSize: %w", err)
			}
			pageSizeTarget, pageSizeCount, hasPageSize = t, sz, true
		case "total":
			p, err := parseTSPaginationBodyPath(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.offset().total: %w", err)
			}
			totalPath = p
		case "stopOnShortPage":
			b, ok := f.Value.(bool)
			if !ok {
				return nil, errors.New("paginate.offset().stopOnShortPage must be a boolean")
			}
			stopOnShortPage, stopOnShortPageSet = b, true
		case "stopOnEmptyItems":
			b, ok := f.Value.(bool)
			if !ok {
				return nil, errors.New("paginate.offset().stopOnEmptyItems must be a boolean")
			}
			stopOnEmptyItems = b
		case "repeatedValue":
			rv, err := parseTSRepeatedValue(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.offset(): %w", err)
			}
			repeatedValue = rv
		case "limits":
			l, err := parseTSPaginationLimits(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.offset().limits: %w", err)
			}
			limits = l
		default:
			return nil, fmt.Errorf("paginate.offset(): unsupported option %q", f.Key)
		}
	}
	if !hasParam || itemsPath == "" {
		return nil, errors.New(`paginate.offset() requires "param" and "items"`)
	}
	if stopOnShortPageSet && stopOnShortPage && !hasPageSize {
		return nil, errors.New(`paginate.offset(): stopOnShortPage requires "pageSize"`)
	}
	initVal := initial
	requestSteps := []pagination.RequestStep{
		{
			State:     "offset",
			Target:    target,
			ValueType: "integer",
			Initial:   &pagination.Scalar{Type: "integer", Integer: &initVal},
			Apply:     "all",
		},
	}
	var shortPageTerm *pagination.ShortPageTermination
	if hasPageSize {
		if pageSizeTarget == target {
			return nil, errors.New("paginate.offset(): pageSize.param cannot match offset param")
		}
		sz := pageSizeCount
		requestSteps = append(requestSteps, pagination.RequestStep{
			State:     "page_size",
			Target:    pageSizeTarget,
			ValueType: "integer",
			Constant:  &pagination.Scalar{Type: "integer", Integer: &sz},
			Apply:     "all",
		})
		if stopOnShortPage {
			shortPageTerm = &pagination.ShortPageTermination{RequestState: "page_size"}
		}
	}
	responseValues := []pagination.ResponseValue{}
	var conditions []pagination.ResponseCondition
	if totalPath != "" {
		responseValues = append(responseValues, pagination.ResponseValue{
			Name:   "total",
			Source: pagination.ValueSource{Location: "body", Path: totalPath, ValueType: "integer"},
		})
		conditions = append(conditions, pagination.ResponseCondition{
			ResponseValue: "total",
			State:         "offset",
			Operator:      "state_gte",
		})
	}
	// Ensure at least one termination signal is active matching Engine validation rules.
	if !stopOnEmptyItems && shortPageTerm == nil && len(conditions) == 0 {
		return nil, errors.New("paginate.offset() requires at least one termination signal (stopOnEmptyItems, pageSize, or total)")
	}
	inc := &pagination.Increment{Mode: "items_returned"}
	if hasStep {
		inc = &pagination.Increment{Mode: "fixed", Value: step}
	}
	return &PaginationConfig{
		Version: 3,
		Request: requestSteps,
		Response: pagination.ResponsePlan{
			Items:  pagination.ItemsSource{Path: itemsPath},
			Values: responseValues,
		},
		Continuation: []pagination.ContinuationStep{
			{Kind: "offset", State: "offset", Increment: inc},
		},
		Termination: pagination.Termination{
			StopOnEmptyItems: stopOnEmptyItems,
			StopOnShortPage:  shortPageTerm,
			Conditions:       conditions,
			RepeatedValue:    repeatedValue,
		},
		Limits: limits,
	}, nil
}

// lowerTSPaginatePage lowers `paginate.page({ param, items, initial?, pageSize?, totalPages?, hasMore?, stopOnShortPage?, stopOnEmptyItems?, repeatedValue?, limits? })`.
func lowerTSPaginatePage(opts TSObject) (*PaginationConfig, error) {
	var (
		target             pagination.RequestTarget
		hasParam           bool
		itemsPath          string
		initial            int64 = 1
		pageSizeTarget     pagination.RequestTarget
		pageSizeCount      int64
		hasPageSize        bool
		totalPagesPath     string
		hasMorePath        string
		stopOnShortPageSet bool
		stopOnShortPage    = true
		stopOnEmptyItems   = true
		repeatedValue      = "error"
		limits             = defaultPaginationLimits()
	)
	for _, f := range opts.Fields {
		switch f.Key {
		case "param":
			t, err := parseTSParamTarget(f.Value, "param")
			if err != nil {
				return nil, fmt.Errorf("paginate.page(): %w", err)
			}
			target, hasParam = t, true
		case "items":
			p, err := parseTSPaginationItemsPath(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.page().items: %w", err)
			}
			itemsPath = p
		case "initial":
			n, err := parseTSNonNegativeInt64(f.Value, "initial", math.MaxInt32)
			if err != nil {
				return nil, fmt.Errorf("paginate.page(): %w", err)
			}
			initial = n
		case "pageSize":
			t, sz, err := parseTSPaginationPageSize(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.page().pageSize: %w", err)
			}
			pageSizeTarget, pageSizeCount, hasPageSize = t, sz, true
		case "totalPages":
			p, err := parseTSPaginationBodyPath(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.page().totalPages: %w", err)
			}
			totalPagesPath = p
		case "hasMore":
			p, err := parseTSPaginationBodyPath(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.page().hasMore: %w", err)
			}
			hasMorePath = p
		case "stopOnShortPage":
			b, ok := f.Value.(bool)
			if !ok {
				return nil, errors.New("paginate.page().stopOnShortPage must be a boolean")
			}
			stopOnShortPage, stopOnShortPageSet = b, true
		case "stopOnEmptyItems":
			b, ok := f.Value.(bool)
			if !ok {
				return nil, errors.New("paginate.page().stopOnEmptyItems must be a boolean")
			}
			stopOnEmptyItems = b
		case "repeatedValue":
			rv, err := parseTSRepeatedValue(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.page(): %w", err)
			}
			repeatedValue = rv
		case "limits":
			l, err := parseTSPaginationLimits(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.page().limits: %w", err)
			}
			limits = l
		default:
			return nil, fmt.Errorf("paginate.page(): unsupported option %q", f.Key)
		}
	}
	if !hasParam || itemsPath == "" {
		return nil, errors.New(`paginate.page() requires "param" and "items"`)
	}
	if stopOnShortPageSet && stopOnShortPage && !hasPageSize {
		return nil, errors.New(`paginate.page(): stopOnShortPage requires "pageSize"`)
	}
	initVal := initial
	requestSteps := []pagination.RequestStep{
		{
			State:     "page",
			Target:    target,
			ValueType: "integer",
			Initial:   &pagination.Scalar{Type: "integer", Integer: &initVal},
			Apply:     "all",
		},
	}
	var shortPageTerm *pagination.ShortPageTermination
	if hasPageSize {
		if pageSizeTarget == target {
			return nil, errors.New("paginate.page(): pageSize.param cannot match page param")
		}
		sz := pageSizeCount
		requestSteps = append(requestSteps, pagination.RequestStep{
			State:     "page_size",
			Target:    pageSizeTarget,
			ValueType: "integer",
			Constant:  &pagination.Scalar{Type: "integer", Integer: &sz},
			Apply:     "all",
		})
		if stopOnShortPage {
			shortPageTerm = &pagination.ShortPageTermination{RequestState: "page_size"}
		}
	}
	responseValues := []pagination.ResponseValue{}
	var conditions []pagination.ResponseCondition
	if totalPagesPath != "" {
		responseValues = append(responseValues, pagination.ResponseValue{
			Name:   "total_pages",
			Source: pagination.ValueSource{Location: "body", Path: totalPagesPath, ValueType: "integer"},
		})
		conditions = append(conditions, pagination.ResponseCondition{
			ResponseValue: "total_pages",
			State:         "page",
			Operator:      "state_gte",
		})
	}
	if hasMorePath != "" {
		responseValues = append(responseValues, pagination.ResponseValue{
			Name:   "has_more",
			Source: pagination.ValueSource{Location: "body", Path: hasMorePath, ValueType: "boolean"},
		})
		fVal := false
		conditions = append(conditions, pagination.ResponseCondition{
			ResponseValue: "has_more",
			Operator:      "equals",
			Value:         &pagination.Scalar{Type: "boolean", Boolean: &fVal},
		})
	}
	if !stopOnEmptyItems && shortPageTerm == nil && len(conditions) == 0 {
		return nil, errors.New("paginate.page() requires at least one termination signal (stopOnEmptyItems, pageSize, totalPages, or hasMore)")
	}
	return &PaginationConfig{
		Version: 3,
		Request: requestSteps,
		Response: pagination.ResponsePlan{
			Items:  pagination.ItemsSource{Path: itemsPath},
			Values: responseValues,
		},
		Continuation: []pagination.ContinuationStep{
			{Kind: "page", State: "page", Increment: &pagination.Increment{Mode: "fixed", Value: 1}},
		},
		Termination: pagination.Termination{
			StopOnEmptyItems: stopOnEmptyItems,
			StopOnShortPage:  shortPageTerm,
			Conditions:       conditions,
			RepeatedValue:    repeatedValue,
		},
		Limits: limits,
	}, nil
}

// lowerTSPaginateLinkHeader lowers `paginate.linkHeader({ items, header?, origin?, allowedOrigins?, stopOnEmptyItems?, repeatedValue?, limits? })`.
func lowerTSPaginateLinkHeader(opts TSObject) (*PaginationConfig, error) {
	var (
		itemsPath        string
		headerName       = "Link"
		originMode       string
		allowedOrigins   []string
		stopOnEmptyItems = true
		repeatedValue    = "error"
		limits           = defaultPaginationLimits()
	)
	for _, f := range opts.Fields {
		switch f.Key {
		case "items":
			p, err := parseTSPaginationItemsPath(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.linkHeader().items: %w", err)
			}
			itemsPath = p
		case "header":
			s, ok := f.Value.(string)
			if !ok || !validPolicyHeaderName(s) {
				return nil, errors.New("paginate.linkHeader().header must be a valid HTTP header name")
			}
			headerName = s
		case "origin":
			s, ok := f.Value.(string)
			if !ok || (s != "same_origin" && s != "allowlist") {
				return nil, errors.New(`paginate.linkHeader().origin must be "same_origin" or "allowlist"`)
			}
			originMode = s
		case "allowedOrigins":
			list, err := parseStaticStringSlice(f.Value, "allowedOrigins")
			if err != nil {
				return nil, fmt.Errorf("paginate.linkHeader(): %w", err)
			}
			allowedOrigins = list
		case "stopOnEmptyItems":
			b, ok := f.Value.(bool)
			if !ok {
				return nil, errors.New("paginate.linkHeader().stopOnEmptyItems must be a boolean")
			}
			stopOnEmptyItems = b
		case "repeatedValue":
			rv, err := parseTSRepeatedValue(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.linkHeader(): %w", err)
			}
			repeatedValue = rv
		case "limits":
			l, err := parseTSPaginationLimits(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.linkHeader().limits: %w", err)
			}
			limits = l
		default:
			return nil, fmt.Errorf("paginate.linkHeader(): unsupported option %q", f.Key)
		}
	}
	if itemsPath == "" {
		return nil, errors.New(`paginate.linkHeader() requires "items"`)
	}
	originPolicy, err := buildPaginationOriginPolicy(originMode, allowedOrigins)
	if err != nil {
		return nil, fmt.Errorf("paginate.linkHeader(): %w", err)
	}
	return &PaginationConfig{
		Version: 3,
		Request: []pagination.RequestStep{},
		Response: pagination.ResponsePlan{
			Items: pagination.ItemsSource{Path: itemsPath},
			Values: []pagination.ResponseValue{
				{
					Name: "next_link",
					Source: pagination.ValueSource{
						Location:  "link",
						Name:      headerName,
						Relation:  "next",
						ValueType: "url",
					},
				},
			},
		},
		Continuation: []pagination.ContinuationStep{
			{
				Kind:          "rfc_link",
				State:         "next_url",
				ResponseValue: "next_link",
				Origin:        originPolicy,
			},
		},
		Termination: pagination.Termination{
			StopOnEmptyItems:    stopOnEmptyItems,
			StopOnMissingValues: []string{"next_link"},
			RepeatedValue:       repeatedValue,
		},
		Limits: limits,
	}, nil
}

// lowerTSPaginateNextURL lowers `paginate.nextUrl({ items, next, origin?, allowedOrigins?, stopOnEmptyItems?, repeatedValue?, limits? })`.
func lowerTSPaginateNextURL(opts TSObject) (*PaginationConfig, error) {
	var (
		itemsPath        string
		nextVal          any
		hasNext          bool
		originMode       string
		allowedOrigins   []string
		stopOnEmptyItems = true
		repeatedValue    = "error"
		limits           = defaultPaginationLimits()
	)
	for _, f := range opts.Fields {
		switch f.Key {
		case "items":
			p, err := parseTSPaginationItemsPath(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.nextUrl().items: %w", err)
			}
			itemsPath = p
		case "next":
			nextVal, hasNext = f.Value, true
		case "origin":
			s, ok := f.Value.(string)
			if !ok || (s != "same_origin" && s != "allowlist") {
				return nil, errors.New(`paginate.nextUrl().origin must be "same_origin" or "allowlist"`)
			}
			originMode = s
		case "allowedOrigins":
			list, err := parseStaticStringSlice(f.Value, "allowedOrigins")
			if err != nil {
				return nil, fmt.Errorf("paginate.nextUrl(): %w", err)
			}
			allowedOrigins = list
		case "stopOnEmptyItems":
			b, ok := f.Value.(bool)
			if !ok {
				return nil, errors.New("paginate.nextUrl().stopOnEmptyItems must be a boolean")
			}
			stopOnEmptyItems = b
		case "repeatedValue":
			rv, err := parseTSRepeatedValue(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.nextUrl(): %w", err)
			}
			repeatedValue = rv
		case "limits":
			l, err := parseTSPaginationLimits(f.Value)
			if err != nil {
				return nil, fmt.Errorf("paginate.nextUrl().limits: %w", err)
			}
			limits = l
		default:
			return nil, fmt.Errorf("paginate.nextUrl(): unsupported option %q", f.Key)
		}
	}
	if itemsPath == "" || !hasNext {
		return nil, errors.New(`paginate.nextUrl() requires "items" and "next"`)
	}
	nextSource, err := parseTSPaginationNextSource(nextVal, "url", false)
	if err != nil {
		return nil, fmt.Errorf("paginate.nextUrl().next: %w", err)
	}
	originPolicy, err := buildPaginationOriginPolicy(originMode, allowedOrigins)
	if err != nil {
		return nil, fmt.Errorf("paginate.nextUrl(): %w", err)
	}
	return &PaginationConfig{
		Version: 3,
		Request: []pagination.RequestStep{},
		Response: pagination.ResponsePlan{
			Items: pagination.ItemsSource{Path: itemsPath},
			Values: []pagination.ResponseValue{
				{Name: "next_url", Source: nextSource},
			},
		},
		Continuation: []pagination.ContinuationStep{
			{
				Kind:          "next_url",
				State:         "next_url",
				ResponseValue: "next_url",
				Origin:        originPolicy,
			},
		},
		Termination: pagination.Termination{
			StopOnEmptyItems:    stopOnEmptyItems,
			StopOnMissingValues: []string{"next_url"},
			RepeatedValue:       repeatedValue,
		},
		Limits: limits,
	}, nil
}

// --- Shared scalar, duration, size, status, and target parsing helpers ---

// FormatCompactDurationToken formats ms into a compact identifier-safe duration suffix (e.g. `1m`, `30s`, `250ms`).
func FormatCompactDurationToken(ms int64) string {
	// Express whole hours, minutes, seconds, or compound durations cleanly without spaces.
	if ms <= 0 {
		return "0ms"
	}
	if ms%3_600_000 == 0 {
		return fmt.Sprintf("%dh", ms/3_600_000)
	}
	if ms%60_000 == 0 {
		return fmt.Sprintf("%dm", ms/60_000)
	}
	if ms%1_000 == 0 {
		secs := ms / 1_000
		if secs > 60 && secs%60 != 0 {
			return fmt.Sprintf("%dm%ds", secs/60, secs%60)
		}
		return fmt.Sprintf("%ds", secs)
	}
	return fmt.Sprintf("%dms", ms)
}

// parseTSDurationMs parses a human duration string (`"250ms"`, `"5s"`, `"1m"`, `"1m30s"`, `"1h"`) or integer ms.
func parseTSDurationMs(val any, field string, allowZero bool) (int64, error) {
	// Numeric literals represent exact whole-number milliseconds.
	if num, ok := val.(float64); ok {
		if math.IsNaN(num) || math.IsInf(num, 0) || math.Trunc(num) != num {
			return 0, fmt.Errorf("field %q must be a whole number of milliseconds or duration string", field)
		}
		if num < 0 || (!allowZero && num == 0) {
			if allowZero {
				return 0, fmt.Errorf("field %q must be non-negative", field)
			}
			return 0, fmt.Errorf("field %q must be positive", field)
		}
		if num > float64(math.MaxInt64/2) {
			return 0, fmt.Errorf("field %q exceeds maximum supported duration", field)
		}
		return int64(num), nil
	}
	str, ok := val.(string)
	if !ok {
		return 0, fmt.Errorf(`field %q must be a duration string (for example "30s", "1m", "250ms") or integer milliseconds`, field)
	}
	// Reject empty or whitespace-padded duration strings fail-closed.
	if str == "" || strings.TrimSpace(str) != str {
		return 0, fmt.Errorf(`field %q must be a valid duration string (for example "30s", "1m", "250ms")`, field)
	}
	var totalMs int64
	rest := str
	for len(rest) > 0 {
		m := policyDurationChunkPattern.FindStringSubmatch(rest)
		if len(m) != 3 {
			return 0, fmt.Errorf(`field %q has invalid duration %q; use units ms, s, m, or h (for example "250ms", "30s", "1m")`, field, str)
		}
		qty, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("field %q duration %q overflows", field, str)
		}
		var mult int64
		switch m[2] {
		case "ms":
			mult = 1
		case "s":
			mult = 1_000
		case "m":
			mult = 60_000
		case "h":
			mult = 3_600_000
		}
		// Guard against int64 overflow before multiplying and accumulating.
		if qty > (math.MaxInt64-totalMs)/mult {
			return 0, fmt.Errorf("field %q duration %q overflows", field, str)
		}
		totalMs += qty * mult
		rest = rest[len(m[0]):]
	}
	if !allowZero && totalMs <= 0 {
		return 0, fmt.Errorf("field %q must be positive", field)
	}
	return totalMs, nil
}

// parseTSByteSize parses a binary byte-size string (`"16mb"`, `"512kb"`, `"64mib"`, `"1024b"`) or positive integer bytes.
func parseTSByteSize(val any, field string) (int64, error) {
	if _, ok := val.(float64); ok {
		return parseTSPositiveInt64(val, field, math.MaxInt64/2)
	}
	str, ok := val.(string)
	if !ok {
		return 0, fmt.Errorf(`field %q must be a byte size string (for example "16mb", "512kb") or positive integer`, field)
	}
	m := policyByteSizePattern.FindStringSubmatch(strings.ToLower(str))
	if len(m) != 3 || strings.TrimSpace(str) != str {
		return 0, fmt.Errorf(`field %q has invalid byte size %q; use units b, kb, mb, or gb (for example "16mb")`, field, str)
	}
	qty, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || qty <= 0 {
		return 0, fmt.Errorf("field %q must be a positive byte size", field)
	}
	var mult int64
	switch m[2] {
	case "b":
		mult = 1
	case "kb", "kib":
		mult = 1 << 10
	case "mb", "mib":
		mult = 1 << 20
	case "gb", "gib":
		mult = 1 << 30
	}
	if qty > math.MaxInt64/mult {
		return 0, fmt.Errorf("field %q byte size %q overflows", field, str)
	}
	return qty * mult, nil
}

// parseTSPositiveInt64 parses a positive whole integer bounded by maxVal.
func parseTSPositiveInt64(val any, field string, maxVal int64) (int64, error) {
	num, ok := val.(float64)
	if !ok || math.IsNaN(num) || math.IsInf(num, 0) || math.Trunc(num) != num {
		return 0, fmt.Errorf("field %q must be an integer", field)
	}
	if num < 1 || num > float64(maxVal) {
		return 0, fmt.Errorf("field %q must be between 1 and %d", field, maxVal)
	}
	return int64(num), nil
}

// parseTSNonNegativeInt64 parses a whole integer >= 0 bounded by maxVal.
func parseTSNonNegativeInt64(val any, field string, maxVal int64) (int64, error) {
	num, ok := val.(float64)
	if !ok || math.IsNaN(num) || math.IsInf(num, 0) || math.Trunc(num) != num {
		return 0, fmt.Errorf("field %q must be an integer", field)
	}
	if num < 0 || num > float64(maxVal) {
		return 0, fmt.Errorf("field %q must be between 0 and %d", field, maxVal)
	}
	return int64(num), nil
}

// parseTSStatusRangeList converts `[429, "5xx", "500-504", { min: 500, max: 599 }]` into validated non-overlapping StatusRanges.
func parseTSStatusRangeList(val any, field string) ([]retrypolicy.StatusRange, error) {
	items, ok := val.([]any)
	if !ok || len(items) == 0 || len(items) > maxStatusMatcherCount {
		return nil, fmt.Errorf("field %q must be an array of 1 to %d status matchers", field, maxStatusMatcherCount)
	}
	out := make([]retrypolicy.StatusRange, 0, len(items))
	for i, item := range items {
		sr, err := parseOneTSStatusMatcher(item)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", field, i, err)
		}
		// Reject overlapping status ranges locally matching Engine's validation rule.
		for prevIdx, prev := range out {
			if sr.Min <= prev.Max && prev.Min <= sr.Max {
				return nil, fmt.Errorf("%s[%d] (%d-%d) overlaps %s[%d] (%d-%d)", field, i, sr.Min, sr.Max, field, prevIdx, prev.Min, prev.Max)
			}
		}
		out = append(out, sr)
	}
	return out, nil
}

// parseOneTSStatusMatcher converts an integer (`429`), wildcard (`"5xx"`), dash range (`"500-504"`), or `{ min, max }` object.
func parseOneTSStatusMatcher(val any) (retrypolicy.StatusRange, error) {
	switch typed := val.(type) {
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) || math.Trunc(typed) != typed || typed < 100 || typed > 599 {
			return retrypolicy.StatusRange{}, errors.New("status code must be an integer between 100 and 599")
		}
		code := int(typed)
		return retrypolicy.StatusRange{Min: code, Max: code}, nil
	case string:
		lower := strings.ToLower(strings.TrimSpace(typed))
		// Handle wildcard class strings such as `"5xx"` or `"4xx"`.
		if len(lower) == 3 && lower[1] == 'x' && lower[2] == 'x' && lower[0] >= '1' && lower[0] <= '5' {
			base := int(lower[0]-'0') * 100
			return retrypolicy.StatusRange{Min: base, Max: base + 99}, nil
		}
		// Handle inclusive dash ranges such as `"500-504"`.
		if parts := strings.Split(lower, "-"); len(parts) == 2 {
			minCode, err1 := strconv.Atoi(parts[0])
			maxCode, err2 := strconv.Atoi(parts[1])
			if err1 != nil || err2 != nil || minCode < 100 || maxCode > 599 || minCode > maxCode {
				return retrypolicy.StatusRange{}, fmt.Errorf("invalid status range %q; expected 100..599", typed)
			}
			return retrypolicy.StatusRange{Min: minCode, Max: maxCode}, nil
		}
		return retrypolicy.StatusRange{}, fmt.Errorf(`invalid status matcher %q; use an integer (429), class ("5xx"), or range ("500-504")`, typed)
	case TSObject:
		var minCode, maxCode int
		var hasMin, hasMax bool
		for _, f := range typed.Fields {
			switch f.Key {
			case "min":
				n, err := parseTSPositiveInt64(f.Value, "min", 599)
				if err != nil {
					return retrypolicy.StatusRange{}, err
				}
				minCode, hasMin = int(n), true
			case "max":
				n, err := parseTSPositiveInt64(f.Value, "max", 599)
				if err != nil {
					return retrypolicy.StatusRange{}, err
				}
				maxCode, hasMax = int(n), true
			default:
				return retrypolicy.StatusRange{}, fmt.Errorf("unsupported status range field %q", f.Key)
			}
		}
		if !hasMin || !hasMax || minCode < 100 || maxCode > 599 || minCode > maxCode {
			return retrypolicy.StatusRange{}, errors.New("status range requires 100 <= min <= max <= 599")
		}
		return retrypolicy.StatusRange{Min: minCode, Max: maxCode}, nil
	default:
		return retrypolicy.StatusRange{}, errors.New(`status matcher must be an integer (429), string ("5xx" / "500-504"), or { min, max }`)
	}
}

// parseTSRetryErrorKindList converts an array of transport error strings into validated deduplicated ErrorKinds.
func parseTSRetryErrorKindList(val any) ([]retrypolicy.ErrorKind, error) {
	raw, err := parseStaticStringSlice(val, "errors")
	if err != nil || len(raw) == 0 || len(raw) > 16 {
		return nil, errors.New("errors must be a non-empty array of up to 16 transport error kinds")
	}
	out := make([]retrypolicy.ErrorKind, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for i, s := range raw {
		switch s {
		case "connect_timeout", "read_timeout", "connection_reset", "temporary_dns", "tls_handshake", "transport":
		default:
			return nil, fmt.Errorf("errors[%d]: unsupported error kind %q", i, s)
		}
		if seen[s] {
			return nil, fmt.Errorf("errors[%d]: duplicate error kind %q", i, s)
		}
		seen[s] = true
		out = append(out, retrypolicy.ErrorKind(s))
	}
	return out, nil
}

// parseTSHTTPMethods converts an array of HTTP method names into uppercased, deduplicated methods.
func parseTSHTTPMethods(val any) ([]string, error) {
	raw, err := parseStaticStringSlice(val, "methods")
	if err != nil || len(raw) > 16 {
		return nil, errors.New("methods must be an array of up to 16 HTTP method strings")
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for i, s := range raw {
		m := strings.ToUpper(strings.TrimSpace(s))
		if !policyHTTPMethodPattern.MatchString(m) {
			return nil, fmt.Errorf("methods[%d]: invalid HTTP method %q", i, s)
		}
		if seen[m] {
			return nil, fmt.Errorf("methods[%d]: duplicate HTTP method %q", i, m)
		}
		seen[m] = true
		out = append(out, m)
	}
	return out, nil
}

// parseTSRetryOperationKinds converts an array of operation kind strings into validated OperationKinds.
func parseTSRetryOperationKinds(val any) ([]retrypolicy.OperationKind, error) {
	raw, err := parseStaticStringSlice(val, "operationKinds")
	if err != nil || len(raw) > 8 {
		return nil, errors.New("operationKinds must be an array of up to 8 operation kinds")
	}
	out := make([]retrypolicy.OperationKind, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for i, s := range raw {
		switch s {
		case "read", "write", "delete", "stream", "query", "mutation":
		default:
			return nil, fmt.Errorf("operationKinds[%d]: unsupported operation kind %q", i, s)
		}
		if seen[s] {
			return nil, fmt.Errorf("operationKinds[%d]: duplicate operation kind %q", i, s)
		}
		seen[s] = true
		out = append(out, retrypolicy.OperationKind(s))
	}
	return out, nil
}

// parseTSIdempotencyKeyPredicate converts `"any"`, `"absent"`, or `{ requirement, header? }` into IdempotencyKeyPredicate.
func parseTSIdempotencyKeyPredicate(val any) (retrypolicy.IdempotencyKeyPredicate, error) {
	if s, ok := val.(string); ok {
		if s == "any" || s == "absent" {
			return retrypolicy.IdempotencyKeyPredicate{Requirement: retrypolicy.IdempotencyKeyRequirement(s)}, nil
		}
		return retrypolicy.IdempotencyKeyPredicate{}, errors.New(`string shorthand must be "any" or "absent"; use idempotencyHeader for required keys`)
	}
	obj, ok := val.(TSObject)
	if !ok {
		return retrypolicy.IdempotencyKeyPredicate{}, errors.New(`must be "any", "absent", or { requirement, header? }`)
	}
	var pred retrypolicy.IdempotencyKeyPredicate
	for _, f := range obj.Fields {
		s, isStr := f.Value.(string)
		if !isStr {
			return retrypolicy.IdempotencyKeyPredicate{}, fmt.Errorf("field %q must be a string", f.Key)
		}
		switch f.Key {
		case "requirement":
			pred.Requirement = retrypolicy.IdempotencyKeyRequirement(s)
		case "header":
			pred.Header = s
		default:
			return retrypolicy.IdempotencyKeyPredicate{}, fmt.Errorf("unsupported field %q", f.Key)
		}
	}
	switch pred.Requirement {
	case "required":
		if !validPolicyHeaderName(pred.Header) {
			return retrypolicy.IdempotencyKeyPredicate{}, errors.New(`requirement "required" needs a valid header name`)
		}
	case "any", "absent":
		if pred.Header != "" {
			return retrypolicy.IdempotencyKeyPredicate{}, errors.New(`header is only allowed when requirement is "required"`)
		}
	default:
		return retrypolicy.IdempotencyKeyPredicate{}, fmt.Errorf("unsupported requirement %q", pred.Requirement)
	}
	return pred, nil
}

// parseTSHeaderList validates a list of unique HTTP header names bounded by maxCount.
func parseTSHeaderList(val any, field string, maxCount int) ([]string, error) {
	raw, err := parseStaticStringSlice(val, field)
	if err != nil || len(raw) > maxCount {
		return nil, fmt.Errorf("field %q must be an array of up to %d header names", field, maxCount)
	}
	seen := make(map[string]bool, len(raw))
	for i, h := range raw {
		if !validPolicyHeaderName(h) {
			return nil, fmt.Errorf("%s[%d]: invalid HTTP header name %q", field, i, h)
		}
		lower := strings.ToLower(h)
		if seen[lower] {
			return nil, fmt.Errorf("%s[%d]: duplicate header %q", field, i, h)
		}
		seen[lower] = true
	}
	return raw, nil
}

// parseTSParamTarget parses `"query.cursor"`, `"header.X-Cursor"`, `"body.cursor"`, or `{ location, name }`.
func parseTSParamTarget(val any, field string) (pagination.RequestTarget, error) {
	if s, ok := val.(string); ok {
		for _, loc := range []string{"query", "header", "body"} {
			prefix := loc + "."
			if strings.HasPrefix(s, prefix) {
				name := s[len(prefix):]
				return validateTSParamTarget(pagination.RequestTarget{Location: loc, Name: name}, field)
			}
		}
		return pagination.RequestTarget{}, fmt.Errorf(`field %q must use "query.<name>", "header.<name>", "body.<name>", or { location, name }`, field)
	}
	obj, ok := val.(TSObject)
	if !ok {
		return pagination.RequestTarget{}, fmt.Errorf(`field %q must be "query.<name>", "header.<name>", "body.<name>", or { location, name }`, field)
	}
	var target pagination.RequestTarget
	for _, f := range obj.Fields {
		s, isStr := f.Value.(string)
		if !isStr {
			return pagination.RequestTarget{}, fmt.Errorf("%s.%s must be a string", field, f.Key)
		}
		switch f.Key {
		case "location":
			target.Location = s
		case "name":
			target.Name = s
		default:
			return pagination.RequestTarget{}, fmt.Errorf("%s: unsupported field %q", field, f.Key)
		}
	}
	return validateTSParamTarget(target, field)
}

// validateTSParamTarget checks target location, length, and RFC header syntax matching Engine validation.
func validateTSParamTarget(target pagination.RequestTarget, field string) (pagination.RequestTarget, error) {
	switch target.Location {
	case "query", "header", "body":
	default:
		return pagination.RequestTarget{}, fmt.Errorf(`%s.location must be "query", "header", or "body"`, field)
	}
	if target.Name == "" || len(target.Name) > 128 || strings.ContainsAny(target.Name, "\r\n") {
		return pagination.RequestTarget{}, fmt.Errorf("%s.name is invalid", field)
	}
	if target.Location == "header" && !validPolicyHeaderName(target.Name) {
		return pagination.RequestTarget{}, fmt.Errorf("%s.name must be a valid HTTP header name", field)
	}
	return target, nil
}

// parseTSPaginationItemsPath validates `items` (`"$"` or bounded `$.a.b` body JSONPath).
func parseTSPaginationItemsPath(val any) (string, error) {
	s, ok := val.(string)
	if !ok {
		return "", errors.New("must be a JSONPath string")
	}
	if s == "$" {
		return s, nil
	}
	return parseTSPaginationBodyPath(s)
}

// parseTSPaginationBodyPath validates a bounded nested body JSONPath (`$.a.b`).
func parseTSPaginationBodyPath(val any) (string, error) {
	s, ok := val.(string)
	if !ok || s == "" || len(s) > 512 || !policyBodyJSONPathPattern.MatchString(s) || strings.Count(s, ".") > 32 {
		return "", errors.New(`must be a bounded body JSONPath (for example "$.items" or "$.metadata.next_cursor")`)
	}
	return s, nil
}

// parseTSPaginationNextSource parses `"$.body.path"`, `"header.X-Next"`, `{ from: "lastItem", path? }`, or `{ location, path|name }`.
func parseTSPaginationNextSource(val any, valueType string, allowLastItem bool) (pagination.ValueSource, error) {
	if s, ok := val.(string); ok {
		// Header shorthand `"header.<Header-Name>"` reads the next cursor or URL from a response header.
		if strings.HasPrefix(s, "header.") {
			hdr := s[len("header."):]
			if !validPolicyHeaderName(hdr) {
				return pagination.ValueSource{}, errors.New("header source requires a valid HTTP header name")
			}
			return pagination.ValueSource{Location: "header", Name: hdr, ValueType: valueType}, nil
		}
		// Body JSONPath shorthand `"$.metadata.next_cursor"` reads from the JSON response body.
		path, err := parseTSPaginationBodyPath(s)
		if err != nil {
			return pagination.ValueSource{}, errors.New(`must be a body JSONPath ("$.next_cursor"), "header.<Name>", or source object`)
		}
		return pagination.ValueSource{Location: "body", Path: path, ValueType: valueType}, nil
	}
	obj, ok := val.(TSObject)
	if !ok {
		return pagination.ValueSource{}, errors.New(`must be a body JSONPath ("$.next_cursor"), "header.<Name>", or source object`)
	}
	// Handle Stripe-style keyset cursor `{ from: "lastItem", path?: "$.id" }` when admitted.
	if fromField, hasFrom := obj.Lookup("from"); hasFrom {
		if !allowLastItem {
			return pagination.ValueSource{}, errors.New(`{ from: "lastItem" } is only supported on paginate.cursor()`)
		}
		fromStr, isStr := fromField.Value.(string)
		if !isStr || fromStr != "lastItem" {
			return pagination.ValueSource{}, errors.New(`field "from" must be "lastItem"`)
		}
		itemPath := ""
		for _, f := range obj.Fields {
			switch f.Key {
			case "from":
			case "path":
				p, err := parseTSPaginationItemsPath(f.Value)
				if err != nil {
					return pagination.ValueSource{}, fmt.Errorf("path: %w", err)
				}
				itemPath = p
			default:
				return pagination.ValueSource{}, fmt.Errorf("unsupported lastItem option %q", f.Key)
			}
		}
		return pagination.ValueSource{
			Location:  "items",
			ValueType: valueType,
			Item:      &pagination.ItemSelector{Position: "last", Path: itemPath},
		}, nil
	}
	// Otherwise admit explicit `{ location: "body", path }` or `{ location: "header", name }`.
	var loc, path, name string
	for _, f := range obj.Fields {
		s, isStr := f.Value.(string)
		if !isStr {
			return pagination.ValueSource{}, fmt.Errorf("field %q must be a string", f.Key)
		}
		switch f.Key {
		case "location":
			loc = s
		case "path":
			path = s
		case "name":
			name = s
		default:
			return pagination.ValueSource{}, fmt.Errorf("unsupported source option %q", f.Key)
		}
	}
	switch loc {
	case "body":
		validPath, err := parseTSPaginationBodyPath(path)
		if err != nil || name != "" {
			return pagination.ValueSource{}, errors.New(`body source requires a valid "path" and no "name"`)
		}
		return pagination.ValueSource{Location: "body", Path: validPath, ValueType: valueType}, nil
	case "header":
		if !validPolicyHeaderName(name) || path != "" {
			return pagination.ValueSource{}, errors.New(`header source requires a valid "name" and no "path"`)
		}
		return pagination.ValueSource{Location: "header", Name: name, ValueType: valueType}, nil
	default:
		return pagination.ValueSource{}, errors.New(`source location must be "body" or "header"`)
	}
}

// parseTSPaginationPageSize decodes `{ param: ParamTarget, size: int }` into a constant page-size request step spec.
func parseTSPaginationPageSize(val any) (pagination.RequestTarget, int64, error) {
	obj, ok := val.(TSObject)
	if !ok {
		return pagination.RequestTarget{}, 0, errors.New("must be { param, size }")
	}
	var (
		target   pagination.RequestTarget
		hasParam bool
		size     int64
		hasSize  bool
	)
	for _, f := range obj.Fields {
		switch f.Key {
		case "param":
			t, err := parseTSParamTarget(f.Value, "param")
			if err != nil {
				return pagination.RequestTarget{}, 0, err
			}
			target, hasParam = t, true
		case "size":
			n, err := parseTSPositiveInt64(f.Value, "size", math.MaxInt32)
			if err != nil {
				return pagination.RequestTarget{}, 0, err
			}
			size, hasSize = n, true
		default:
			return pagination.RequestTarget{}, 0, fmt.Errorf("unsupported pageSize option %q", f.Key)
		}
	}
	if !hasParam || !hasSize {
		return pagination.RequestTarget{}, 0, errors.New(`pageSize requires "param" and "size"`)
	}
	return target, size, nil
}

// parseTSRepeatedValue validates repeated cursor/page value behavior (`"error"` or `"stop"`).
func parseTSRepeatedValue(val any) (string, error) {
	s, ok := val.(string)
	if !ok || (s != "error" && s != "stop") {
		return "", errors.New(`repeatedValue must be "error" or "stop"`)
	}
	return s, nil
}

// defaultPaginationLimits returns Engine's canonical pagination v3 default limits.
func defaultPaginationLimits() pagination.Limits {
	return pagination.Limits{
		MaxPages:      defaultPaginationMaxPages,
		MaxItems:      defaultPaginationMaxItems,
		MaxBytes:      defaultPaginationMaxBytes,
		MaxDurationMs: defaultPaginationMaxDurationMs,
	}
}

// parseTSPaginationLimits converts `{ maxPages?, maxItems?, maxBytes?, maxDuration? }` into validated pagination.Limits.
func parseTSPaginationLimits(val any) (pagination.Limits, error) {
	obj, ok := val.(TSObject)
	if !ok {
		return pagination.Limits{}, errors.New("must be a static object literal")
	}
	limits := defaultPaginationLimits()
	for _, f := range obj.Fields {
		switch f.Key {
		case "maxPages":
			n, err := parseTSPositiveInt64(f.Value, "maxPages", hardPaginationMaxPages)
			if err != nil {
				return pagination.Limits{}, err
			}
			limits.MaxPages = int(n)
		case "maxItems":
			n, err := parseTSPositiveInt64(f.Value, "maxItems", hardPaginationMaxItems)
			if err != nil {
				return pagination.Limits{}, err
			}
			limits.MaxItems = n
		case "maxBytes":
			b, err := parseTSByteSize(f.Value, "maxBytes")
			if err != nil {
				return pagination.Limits{}, err
			}
			if b > hardPaginationMaxBytes {
				return pagination.Limits{}, fmt.Errorf("maxBytes must be at most %d", hardPaginationMaxBytes)
			}
			limits.MaxBytes = b
		case "maxDuration":
			ms, err := parseTSDurationMs(f.Value, "maxDuration", false)
			if err != nil {
				return pagination.Limits{}, err
			}
			if ms > hardPaginationMaxDurationMs {
				return pagination.Limits{}, fmt.Errorf("maxDuration must be at most %dms", hardPaginationMaxDurationMs)
			}
			limits.MaxDurationMs = ms
		default:
			return pagination.Limits{}, fmt.Errorf("unsupported limits option %q", f.Key)
		}
	}
	return limits, nil
}

// buildPaginationOriginPolicy validates same_origin vs HTTPS/loopback allowlist origins for URL continuations.
func buildPaginationOriginPolicy(mode string, allowedOrigins []string) (*pagination.OriginPolicy, error) {
	// Default to allowlist automatically when allowedOrigins is provided without explicit mode, or same_origin otherwise.
	if mode == "" {
		if len(allowedOrigins) > 0 {
			mode = "allowlist"
		} else {
			mode = "same_origin"
		}
	}
	if mode == "same_origin" {
		if len(allowedOrigins) > 0 {
			return nil, errors.New(`allowedOrigins requires origin: "allowlist"`)
		}
		return &pagination.OriginPolicy{Mode: "same_origin"}, nil
	}
	if len(allowedOrigins) == 0 || len(allowedOrigins) > maxPaginationAllowedOrigin {
		return nil, fmt.Errorf("allowedOrigins must contain between 1 and %d origins", maxPaginationAllowedOrigin)
	}
	seen := make(map[string]bool, len(allowedOrigins))
	for i, raw := range allowedOrigins {
		if seen[raw] {
			return nil, fmt.Errorf("allowedOrigins[%d]: duplicate origin %q", i, raw)
		}
		seen[raw] = true
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, fmt.Errorf("allowedOrigins[%d]: must be an origin without path, credentials, query, or fragment", i)
		}
		// Require HTTPS (or loopback HTTP for local testing) so credentials never leak over plaintext links.
		isLoopback := strings.EqualFold(parsed.Hostname(), "localhost")
		if !isLoopback {
			if ip := net.ParseIP(parsed.Hostname()); ip != nil && ip.IsLoopback() {
				isLoopback = true
			}
		}
		if parsed.Scheme != "https" && !(parsed.Scheme == "http" && isLoopback) {
			return nil, fmt.Errorf("allowedOrigins[%d]: must use HTTPS or loopback HTTP", i)
		}
	}
	return &pagination.OriginPolicy{Mode: "allowlist", AllowedOrigins: allowedOrigins}, nil
}

// validPolicyHeaderName reports whether name is a bounded RFC HTTP header token.
func validPolicyHeaderName(name string) bool {
	return name != "" && len(name) <= 256 && policyHeaderNamePattern.MatchString(name)
}

// validRateLimitResetFormat reports whether format is an admitted rate-limit reset header format.
func validRateLimitResetFormat(format string) bool {
	switch format {
	case "delta_seconds", "delta_milliseconds", "unix_seconds", "unix_milliseconds", "rfc3339", "http_date":
		return true
	default:
		return false
	}
}

// validRetryAfterFormat reports whether format is an admitted retry-after header format.
func validRetryAfterFormat(format string) bool {
	switch format {
	case "delta_seconds", "unix_seconds", "unix_milliseconds", "rfc3339", "http_date":
		return true
	default:
		return false
	}
}
