package configfile

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	maxCapabilityAppSourceBytes = 256 * 1024
	maxTemplateNestingDepth     = 64
	maxTeamSlugLength           = 63
)

var (
	capabilityAppSlugPattern = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,62}[a-z0-9])?$`)
	strictSemVerPattern      = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	teamSlugPattern          = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	retiredCapabilityAPIs    = []string{"buildUnifiedApp", "useBucket", "useMcp", "useSdk"}
)

// ValidCapabilityAppSlug reports whether name satisfies Fused's strict lowercase Capability App slug contract.
func ValidCapabilityAppSlug(name string) bool {
	return capabilityAppSlugPattern.MatchString(name)
}

// ValidSemVer reports whether version is a strict semantic version string without floating aliases.
func ValidSemVer(version string) bool {
	return strictSemVerPattern.MatchString(version)
}

// ValidTeamSlug reports whether slug satisfies Fused's canonical lowercase team slug grammar.
func ValidTeamSlug(slug string) bool {
	return len(slug) > 0 && len(slug) <= maxTeamSlugLength && teamSlugPattern.MatchString(slug)
}

// IsCapabilityAppSourcePath reports whether path names a standalone TypeScript Capability App source file.
func IsCapabilityAppSourcePath(path string) bool {
	lower := strings.ToLower(filepath.Base(strings.TrimSpace(path)))
	// Exclude TypeScript declaration files (.d.ts) so generated catalog types never enter app parsing.
	if !strings.HasSuffix(lower, ".ts") || strings.HasSuffix(lower, ".d.ts") {
		return false
	}
	return true
}

// parseCapabilityAppSource parses a standalone v1 `.ts` Fused App (`export default app(...)`) into UnifiedAppConfig.
func parseCapabilityAppSource(data []byte, sourcePath string) (*ParsedConfig, error) {
	// Reject empty source files fail-closed before scanning for export headers.
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, fmt.Errorf("Fused App source %s must not be empty", sourcePath)
	}
	// Bound source size locally to match Engine's 256 KiB compilation limit.
	if len(data) > maxCapabilityAppSourceBytes {
		return nil, fmt.Errorf("Fused App source %s exceeds maximum size of %d bytes", sourcePath, maxCapabilityAppSourceBytes)
	}

	stripped, codeOnly, err := scanTypeScript(string(data))
	// Reject unterminated comments, strings, or nested template expressions before extracting metadata.
	if err != nil {
		return nil, fmt.Errorf("failed to scan Fused App source %s: %w", sourcePath, err)
	}
	// Reject retired draft APIs fail-closed across all real code, including template `${...}` expressions.
	if retired := findRetiredCapabilityIdentifier(codeOnly); retired != "" {
		return nil, fmt.Errorf("Fused App source %s uses retired API %q; Fused Apps must use export default app(...) with useFunction(...)", sourcePath, retired)
	}

	name, version, ownerTeam, err := extractCapabilityAppHeader(stripped, codeOnly)
	// Missing or dynamic headers fail closed so CLI config keys stay deterministic and Engine-aligned.
	if err != nil {
		return nil, fmt.Errorf("invalid Fused App header in %s: %w", sourcePath, err)
	}
	// Enforce the exact v1 Fused App slug grammar locally before Engine plan.
	if !ValidCapabilityAppSlug(name) {
		return nil, fmt.Errorf("invalid Fused App name %q in %s: must match ^[a-z](?:[a-z0-9-]{0,62}[a-z0-9])?$", name, sourcePath)
	}
	// Require strict SemVer versions so immutable deployment receipts cannot float.
	if !ValidSemVer(version) {
		return nil, fmt.Errorf("invalid Fused App version %q in %s: must be valid SemVer (for example, 1.0.0)", version, sourcePath)
	}
	// Validate optional ownerTeam slug locally so typos fail before planning.
	if ownerTeam != "" && !ValidTeamSlug(ownerTeam) {
		return nil, fmt.Errorf("invalid Fused App ownerTeam %q in %s: must match ^[a-z0-9]+(?:-[a-z0-9]+)*$ (max %d chars)", ownerTeam, sourcePath, maxTeamSlugLength)
	}

	hash := sha256.Sum256(data)
	appCfg := &UnifiedAppConfig{
		BaseConfig: BaseConfig{
			APIVersion: APIVersionV1,
			Kind:       KindUnifiedApp,
		},
		Name:      name,
		Version:   version,
		OwnerTeam: ownerTeam,
		Source:    string(data),
	}
	parsed := &ParsedConfig{
		Kind:       KindUnifiedApp,
		Path:       sourcePath,
		ConfigKey:  appConfigKey(KindUnifiedApp, name, version),
		SourceHash: fmt.Sprintf("sha256:%x", hash),
		UnifiedApp: appCfg,
	}
	// Run the shared Capability App validator so YAML and TypeScript manifests enforce identical invariants.
	if err := validateConfig(parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

// tsScanner builds byte-aligned stripped (comment-free) and codeOnly (comment- and string-masked) projections.
type tsScanner struct {
	src      string
	pos      int
	depth    int
	stripped strings.Builder
	codeOnly strings.Builder
}

// scanTypeScript strips JS/TS comments and masks string/template text while preserving `${...}` expression code at exact byte offsets.
func scanTypeScript(src string) (string, string, error) {
	scanner := &tsScanner{src: src}
	scanner.stripped.Grow(len(src))
	scanner.codeOnly.Grow(len(src))
	// Scan top-level source through EOF so every comment, string, and nested template expression is validated.
	if err := scanner.scanCode(false); err != nil {
		return "", "", err
	}
	return scanner.stripped.String(), scanner.codeOnly.String(), nil
}

// scanCode scans TypeScript code until EOF (top-level) or until the matching `}` closing a template `${...}` expression.
func (s *tsScanner) scanCode(stopOnCloseBrace bool) error {
	braceDepth := 0
	for s.pos < len(s.src) {
		ch := s.src[s.pos]
		// Strip single-line and block comments while keeping byte offsets aligned across projections.
		if ch == '/' && s.pos+1 < len(s.src) && (s.src[s.pos+1] == '/' || s.src[s.pos+1] == '*') {
			// Propagate unterminated block comment errors immediately.
			if err := s.scanComment(); err != nil {
				return err
			}
			continue
		}
		// Preserve single- and double-quoted literals in stripped while masking their contents in codeOnly.
		if ch == '"' || ch == '\'' {
			// Propagate unterminated string literal errors immediately.
			if err := s.scanQuotedString(); err != nil {
				return err
			}
			continue
		}
		// Recursively scan template literals so `${...}` expressions remain real scanned TypeScript code.
		if ch == '`' {
			// Propagate unterminated template literal or expression errors immediately.
			if err := s.scanTemplateLiteral(); err != nil {
				return err
			}
			continue
		}
		// Inside `${...}`, increment brace depth for nested `{ ... }` objects or blocks.
		if stopOnCloseBrace && ch == '{' {
			braceDepth++
		}
		// Inside `${...}`, decrement nested brace depth or close the interpolation when depth reaches zero.
		if stopOnCloseBrace && ch == '}' {
			// A closing brace at depth 0 ends the enclosing `${...}` expression.
			if braceDepth == 0 {
				s.stripped.WriteByte('}')
				s.codeOnly.WriteByte(' ')
				s.pos++
				return nil
			}
			braceDepth--
		}
		s.stripped.WriteByte(ch)
		s.codeOnly.WriteByte(ch)
		s.pos++
	}
	// Reaching EOF while inside `${...}` means the template interpolation was never closed.
	if stopOnCloseBrace {
		return fmt.Errorf("unterminated template expression")
	}
	return nil
}

// scanComment consumes a `//...` or `/*...*/` comment and writes equal-length spaces to both projections.
func (s *tsScanner) scanComment() error {
	start := s.pos
	// Line comments stop at the newline boundary without consuming the newline itself.
	if s.src[s.pos+1] == '/' {
		s.pos += 2
		for s.pos < len(s.src) && s.src[s.pos] != '\n' {
			s.pos++
		}
		s.writeSpacesBoth(s.pos - start)
		return nil
	}
	closeIdx := strings.Index(s.src[s.pos+2:], "*/")
	// Fail closed on unterminated block comments so subsequent tokens cannot be misread.
	if closeIdx < 0 {
		return fmt.Errorf("unterminated block comment")
	}
	s.pos = s.pos + 2 + closeIdx + 2
	s.writeSpacesBoth(s.pos - start)
	return nil
}

// scanQuotedString consumes a single- or double-quoted string literal, masking it in codeOnly.
func (s *tsScanner) scanQuotedString() error {
	start := s.pos
	end, err := scanQuotedStringEnd(s.src, start)
	// Reject unterminated strings fail-closed before extracting metadata or checking identifiers.
	if err != nil {
		return err
	}
	s.stripped.WriteString(s.src[start:end])
	s.writeSpacesCodeOnly(end - start)
	s.pos = end
	return nil
}

// scanTemplateLiteral masks raw template text chunks while scanning `${...}` expression bodies as real code.
func (s *tsScanner) scanTemplateLiteral() error {
	// Bound recursive template nesting to protect against pathological stack exhaustion.
	if s.depth >= maxTemplateNestingDepth {
		return fmt.Errorf("template literal nesting exceeds maximum depth of %d", maxTemplateNestingDepth)
	}
	s.depth++
	defer func() { s.depth-- }()

	// Consume opening backtick and mask it in codeOnly.
	s.stripped.WriteByte('`')
	s.codeOnly.WriteByte(' ')
	s.pos++

	for s.pos < len(s.src) {
		ch := s.src[s.pos]
		// Preserve escaped template characters (including \` and \${) as inert template text.
		if ch == '\\' {
			// A trailing backslash at EOF leaves the template literal unterminated.
			if s.pos+1 >= len(s.src) {
				return fmt.Errorf("unterminated template literal")
			}
			s.stripped.WriteString(s.src[s.pos : s.pos+2])
			s.writeSpacesCodeOnly(2)
			s.pos += 2
			continue
		}
		// Closing backtick finishes the template literal cleanly.
		if ch == '`' {
			s.stripped.WriteByte('`')
			s.codeOnly.WriteByte(' ')
			s.pos++
			return nil
		}
		// `${` starts an embedded TypeScript expression that must be scanned as real code.
		if ch == '$' && s.pos+1 < len(s.src) && s.src[s.pos+1] == '{' {
			s.stripped.WriteString("${")
			s.writeSpacesCodeOnly(2)
			s.pos += 2
			// Scan the embedded expression until its matching `}` closes the interpolation.
			if err := s.scanCode(true); err != nil {
				return err
			}
			continue
		}
		s.stripped.WriteByte(ch)
		s.codeOnly.WriteByte(' ')
		s.pos++
	}
	return fmt.Errorf("unterminated template literal")
}

// writeSpacesBoth appends count ASCII spaces to both stripped and codeOnly to preserve exact byte indices.
func (s *tsScanner) writeSpacesBoth(count int) {
	for range count {
		s.stripped.WriteByte(' ')
		s.codeOnly.WriteByte(' ')
	}
}

// writeSpacesCodeOnly appends count ASCII spaces to codeOnly to mask literal text at identical byte offsets.
func (s *tsScanner) writeSpacesCodeOnly(count int) {
	for range count {
		s.codeOnly.WriteByte(' ')
	}
}

// scanQuotedStringEnd returns the index immediately after a single- or double-quoted string starting at start.
func scanQuotedStringEnd(src string, start int) (int, error) {
	quote := src[start]
	for i := start + 1; i < len(src); i++ {
		// Skip escaped characters so \" or \' never prematurely closes the literal.
		if src[i] == '\\' {
			i++
			continue
		}
		// Closing delimiter ends the literal cleanly.
		if src[i] == quote {
			return i + 1, nil
		}
		// Ordinary single/double-quoted strings cannot span raw unescaped newlines.
		if src[i] == '\n' {
			return 0, fmt.Errorf("unterminated string literal")
		}
	}
	return 0, fmt.Errorf("unterminated string literal")
}

// findRetiredCapabilityIdentifier returns the first retired draft identifier appearing in real TypeScript code, or "".
func findRetiredCapabilityIdentifier(codeOnly string) string {
	for i := 0; i < len(codeOnly); {
		// Skip non-identifier punctuation and masked string/comment spaces.
		if !isJSIdentStart(codeOnly[i]) {
			i++
			continue
		}
		end := i + 1
		for end < len(codeOnly) && isJSIdentPart(codeOnly[end]) {
			end++
		}
		ident := codeOnly[i:end]
		// Check whether the extracted code identifier matches any retired draft API.
		for _, retired := range retiredCapabilityAPIs {
			// Exact match guarantees prefixes or suffixes of unrelated identifiers remain allowed.
			if ident == retired {
				return retired
			}
		}
		i = end
	}
	return ""
}

// extractCapabilityAppHeader locates `export default app("<slug>", { version: "<semver>", ownerTeam?: "<team>" }, ...)` and returns name, version, and optional ownerTeam.
func extractCapabilityAppHeader(stripped, codeOnly string) (string, string, string, error) {
	argsStart, err := findExportDefaultCallArgsStart(codeOnly, "app", `export default app("<slug>", { version: "<semver>" }, () => ...)`)
	// Require an unambiguous `export default app(` entry point in real code.
	if err != nil {
		return "", "", "", err
	}
	pos := skipSpaces(stripped, argsStart)
	name, nextPos, err := parseJSStringLiteral(stripped, pos)
	// First argument must be a static string literal so CLI can compute deterministic config keys.
	if err != nil {
		return "", "", "", fmt.Errorf("first argument to app(...) must be a static slug string literal: %w", err)
	}
	pos = skipSpaces(stripped, nextPos)
	// Require comma separating app name and options object.
	if pos >= len(stripped) || stripped[pos] != ',' {
		return "", "", "", fmt.Errorf("expected ',' after Fused App slug")
	}
	pos = skipSpaces(stripped, pos+1)
	version, ownerTeam, nextPos, err := parseCapabilityAppOptionsObject(stripped, pos)
	// Second argument must be a static options object literal admitting strictly version and optional ownerTeam.
	if err != nil {
		return "", "", "", err
	}
	pos = skipSpaces(stripped, nextPos)
	// Require comma separating options object and app factory function.
	if pos >= len(stripped) || stripped[pos] != ',' {
		return "", "", "", fmt.Errorf("expected ',' after Fused App options object")
	}
	return name, version, ownerTeam, nil
}

// findExportDefaultCallArgsStart finds the single `export default <fnName>(` invocation in codeOnly.
func findExportDefaultCallArgsStart(codeOnly, fnName, expectedUsage string) (int, error) {
	found := -1
	for i := 0; i < len(codeOnly); i++ {
		// Match keyword sequence `export` -> `default` -> fnName -> `(`.
		if pos, ok := matchExportDefaultCallAt(codeOnly, i, fnName); ok {
			// Multiple default exports are syntactically invalid TypeScript and fail closed.
			if found >= 0 {
				return 0, fmt.Errorf("multiple export default %s(...) declarations found", fnName)
			}
			found = pos
			i = pos - 1
		}
	}
	// Fail closed when no valid default export declaration exists.
	if found < 0 {
		return 0, fmt.Errorf("expected %s", expectedUsage)
	}
	return found, nil
}

// hasExportDefaultCall reports whether codeOnly contains at least one `export default <fnName>(` call.
func hasExportDefaultCall(codeOnly, fnName string) bool {
	for i := 0; i < len(codeOnly); i++ {
		// Return true as soon as an exact identifier-bounded match is detected.
		if _, ok := matchExportDefaultCallAt(codeOnly, i, fnName); ok {
			return true
		}
	}
	return false
}

// matchExportDefaultCallAt checks if codeOnly[idx:] starts with `export default <fnName>(<...>)` or `export default <fnName><TypeArgs>(<...>)`.
func matchExportDefaultCallAt(codeOnly string, idx int, fnName string) (int, bool) {
	// Ensure `export` starts at an identifier boundary so `reexport` never matches.
	if idx > 0 && isJSIdentPart(codeOnly[idx-1]) {
		return 0, false
	}
	pos, ok := consumeKeyword(codeOnly, idx, "export")
	// Require `export` keyword first.
	if !ok {
		return 0, false
	}
	pos = skipSpaces(codeOnly, pos)
	pos, ok = consumeKeyword(codeOnly, pos, "default")
	// Require `default` immediately after `export`.
	if !ok {
		return 0, false
	}
	pos = skipSpaces(codeOnly, pos)
	pos, ok = consumeKeyword(codeOnly, pos, fnName)
	// Require the exact builder call immediately after `export default`.
	if !ok {
		return 0, false
	}
	pos = skipSpaces(codeOnly, pos)
	// Skip optional TypeScript generic type arguments (for example `grant<FusedCatalog>(...)`).
	if pos < len(codeOnly) && codeOnly[pos] == '<' {
		afterGeneric, okGeneric := skipBalancedTypeArgs(codeOnly, pos)
		// Reject unterminated generic parameter lists fail-closed.
		if !okGeneric {
			return 0, false
		}
		pos = skipSpaces(codeOnly, afterGeneric)
	}
	// Require opening parenthesis of the builder invocation.
	if pos >= len(codeOnly) || codeOnly[pos] != '(' {
		return 0, false
	}
	return pos + 1, true
}

// skipBalancedTypeArgs skips a balanced `<...>` TypeScript generic argument list starting at start.
func skipBalancedTypeArgs(codeOnly string, start int) (int, bool) {
	// Caller must position start at `<`.
	if start >= len(codeOnly) || codeOnly[start] != '<' {
		return 0, false
	}
	depth := 0
	for i := start; i < len(codeOnly); i++ {
		// Track nested generic angle brackets while disallowing statement terminators inside type args.
		switch codeOnly[i] {
		case '<':
			depth++
		case '>':
			depth--
			// Closing the outermost generic list returns the index immediately after `>`.
			if depth == 0 {
				return i + 1, true
			}
		case ';':
			return 0, false
		}
	}
	return 0, false
}

// parseCapabilityAppOptionsObject parses `{ version: "<semver>", ownerTeam?: "<team>" }` and rejects every other key to match Engine parity.
func parseCapabilityAppOptionsObject(stripped string, start int) (string, string, int, error) {
	// Options argument must begin with an object literal opening brace.
	if start >= len(stripped) || stripped[start] != '{' {
		return "", "", 0, fmt.Errorf("second argument to app(...) must be an options object literal")
	}
	pos := skipSpaces(stripped, start+1)
	var version string
	var ownerTeam string
	seenKeys := make(map[string]bool)

	for pos < len(stripped) && stripped[pos] != '}' {
		key, afterKey, err := parseJSObjectKey(stripped, pos)
		// Reject computed keys or invalid property names fail-closed.
		if err != nil {
			return "", "", 0, fmt.Errorf("invalid property in app(...) options object: %w", err)
		}
		// Reject duplicate property keys to avoid ambiguous precedence.
		if seenKeys[key] {
			return "", "", 0, fmt.Errorf("duplicate option %q in app(...) options object", key)
		}
		seenKeys[key] = true

		pos = skipSpaces(stripped, afterKey)
		// Require colon separating property name and static string value.
		if pos >= len(stripped) || stripped[pos] != ':' {
			return "", "", 0, fmt.Errorf("expected ':' after option %q", key)
		}
		pos = skipSpaces(stripped, pos+1)
		val, afterVal, err := parseJSStringLiteral(stripped, pos)
		// Only static string literals are permitted in v1 Capability App header metadata.
		if err != nil {
			return "", "", 0, fmt.Errorf("option %q must be a static string literal: %w", key, err)
		}
		// Admit strictly version and optional ownerTeam; reject description, bucket, and unknown keys.
		switch key {
		case "version":
			version = val
		case "ownerTeam":
			// Reject explicitly blank ownerTeam values rather than silently dropping ownership intent.
			if strings.TrimSpace(val) == "" {
				return "", "", 0, fmt.Errorf("option %q must be a non-empty team slug", key)
			}
			ownerTeam = val
		case "bucket":
			return "", "", 0, fmt.Errorf("option %q is forbidden in Fused Apps; assign buckets on an Execution Grant", key)
		case "description":
			return "", "", 0, fmt.Errorf("option %q is forbidden in app(...) options; place description on each useFunction({ description, ... })", key)
		default:
			return "", "", 0, fmt.Errorf("unsupported option %q in app(...) options object; only \"version\" and \"ownerTeam\" are allowed", key)
		}
		pos = skipSpaces(stripped, afterVal)
		// Allow comma separator (including optional trailing comma) or closing brace.
		if pos < len(stripped) && stripped[pos] == ',' {
			pos = skipSpaces(stripped, pos+1)
			continue
		}
		// Stop cleanly on closing brace or fail on unexpected token.
		if pos < len(stripped) && stripped[pos] == '}' {
			break
		}
		return "", "", 0, fmt.Errorf("expected ',' or '}' after option %q", key)
	}
	// Fail closed if the options object never closed.
	if pos >= len(stripped) || stripped[pos] != '}' {
		return "", "", 0, fmt.Errorf("unterminated app(...) options object")
	}
	// Version is mandatory in every v1 Capability App header.
	if version == "" {
		return "", "", 0, fmt.Errorf("app(...) options object must include a non-empty version string")
	}
	return version, ownerTeam, pos + 1, nil
}

// parseJSObjectKey parses an unquoted JS identifier key or a quoted string property key.
func parseJSObjectKey(src string, start int) (string, int, error) {
	// Accept quoted property names (e.g. "version") as well as bare identifiers.
	if start < len(src) && (src[start] == '"' || src[start] == '\'') {
		return parseJSStringLiteral(src, start)
	}
	// Bare keys must begin with a valid JS identifier start character.
	if start >= len(src) || !isJSIdentStart(src[start]) {
		return "", 0, fmt.Errorf("expected property name")
	}
	end := start + 1
	for end < len(src) && isJSIdentPart(src[end]) {
		end++
	}
	return src[start:end], end, nil
}

// parseJSStringLiteral decodes a single-quoted or double-quoted static JavaScript string literal at start.
func parseJSStringLiteral(src string, start int) (string, int, error) {
	// Reject empty positions, template literals, and non-string expressions fail-closed.
	if start >= len(src) || (src[start] != '"' && src[start] != '\'') {
		return "", 0, fmt.Errorf("expected quoted string literal")
	}
	quote := src[start]
	end, err := scanQuotedStringEnd(src, start)
	// Propagate unterminated string errors directly.
	if err != nil {
		return "", 0, err
	}
	raw := src[start+1 : end-1]
	// Normalize single-quoted JS string into double-quoted JSON-compatible syntax for strict unescaping.
	if quote == '\'' {
		raw = normalizeSingleQuotedJSBody(raw)
	}
	unquoted, err := strconv.Unquote(`"` + raw + `"`)
	// Reject invalid escape sequences fail-closed.
	if err != nil {
		return "", 0, fmt.Errorf("invalid string literal escape: %w", err)
	}
	return unquoted, end, nil
}

// normalizeSingleQuotedJSBody converts single-quoted JS string escapes so strconv.Unquote handles them cleanly.
func normalizeSingleQuotedJSBody(raw string) string {
	var out strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		// Handle backslash escapes inside single-quoted JS strings.
		if raw[i] == '\\' && i+1 < len(raw) {
			next := raw[i+1]
			// Unescape \' because double-quoted Go strings do not permit \' escapes.
			if next == '\'' {
				out.WriteByte('\'')
				i++
				continue
			}
			out.WriteByte('\\')
			out.WriteByte(next)
			i++
			continue
		}
		// Escape raw double quotes before wrapping in double quotes for strconv.Unquote.
		if raw[i] == '"' {
			out.WriteString(`\"`)
			continue
		}
		out.WriteByte(raw[i])
	}
	return out.String()
}

// consumeKeyword checks that src[pos:] begins with keyword followed by a non-identifier boundary.
func consumeKeyword(src string, pos int, keyword string) (int, bool) {
	// Ensure enough remaining bytes exist for the keyword.
	if !strings.HasPrefix(src[pos:], keyword) {
		return pos, false
	}
	after := pos + len(keyword)
	// Reject prefix matches inside longer identifiers.
	if after < len(src) && isJSIdentPart(src[after]) {
		return pos, false
	}
	return after, true
}

// skipSpaces advances pos past ASCII whitespace characters.
func skipSpaces(src string, pos int) int {
	for pos < len(src) && (src[pos] == ' ' || src[pos] == '\t' || src[pos] == '\n' || src[pos] == '\r') {
		pos++
	}
	return pos
}

// parseJSBoolLiteral parses a static JavaScript boolean literal (`true` or `false`) at start.
func parseJSBoolLiteral(src string, start int) (bool, int, error) {
	// Match identifier-bounded `true` literal first.
	if nextPos, ok := consumeKeyword(src, start, "true"); ok {
		return true, nextPos, nil
	}
	// Match identifier-bounded `false` literal second.
	if nextPos, ok := consumeKeyword(src, start, "false"); ok {
		return false, nextPos, nil
	}
	return false, 0, fmt.Errorf("expected boolean literal (true or false)")
}

// parseJSIntLiteral parses a static base-10 integer literal (optionally signed) at start.
func parseJSIntLiteral(src string, start int) (int64, int, error) {
	pos := start
	// Reject empty positions before inspecting numeric digits.
	if pos >= len(src) {
		return 0, 0, fmt.Errorf("expected integer literal")
	}
	// Allow an optional leading minus sign so callers can diagnose negative numbers explicitly.
	if src[pos] == '-' {
		pos++
	}
	digitStart := pos
	for pos < len(src) && src[pos] >= '0' && src[pos] <= '9' {
		pos++
	}
	// Require at least one ASCII digit and reject floating-point or identifier suffixes.
	if pos == digitStart || (pos < len(src) && (src[pos] == '.' || isJSIdentPart(src[pos]))) {
		return 0, 0, fmt.Errorf("expected integer literal")
	}
	val, err := strconv.ParseInt(src[start:pos], 10, 64)
	// Reject out-of-range integer literals fail-closed.
	if err != nil {
		return 0, 0, fmt.Errorf("invalid integer literal: %w", err)
	}
	return val, pos, nil
}

// parseJSStringArrayLiteral parses a static array of quoted string literals (`["a", "b"]`).
func parseJSStringArrayLiteral(src string, start int) ([]string, int, error) {
	// Require opening bracket of the array literal.
	if start >= len(src) || src[start] != '[' {
		return nil, 0, fmt.Errorf("expected string array literal")
	}
	pos := skipSpaces(src, start+1)
	items := make([]string, 0)
	for pos < len(src) && src[pos] != ']' {
		val, afterVal, err := parseJSStringLiteral(src, pos)
		// Every element must be a static string literal without dynamic expressions.
		if err != nil {
			return nil, 0, fmt.Errorf("array element %d: %w", len(items)+1, err)
		}
		items = append(items, val)
		pos = skipSpaces(src, afterVal)
		// Allow comma separator (including optional trailing comma) or closing bracket.
		if pos < len(src) && src[pos] == ',' {
			pos = skipSpaces(src, pos+1)
			continue
		}
		// Stop cleanly when reaching the closing array bracket.
		if pos < len(src) && src[pos] == ']' {
			break
		}
		return nil, 0, fmt.Errorf("expected ',' or ']' after array element %d", len(items))
	}
	// Fail closed on unterminated array literals.
	if pos >= len(src) || src[pos] != ']' {
		return nil, 0, fmt.Errorf("unterminated array literal")
	}
	return items, pos + 1, nil
}

// parseJSStringMapLiteral parses a static string-to-string object literal (`{ key: "value" }`).
func parseJSStringMapLiteral(src string, start int) (map[string]string, int, error) {
	// Require opening brace of the object literal.
	if start >= len(src) || src[start] != '{' {
		return nil, 0, fmt.Errorf("expected object literal")
	}
	pos := skipSpaces(src, start+1)
	out := make(map[string]string)
	for pos < len(src) && src[pos] != '}' {
		key, afterKey, err := parseJSObjectKey(src, pos)
		// Reject computed keys or invalid property names fail-closed.
		if err != nil {
			return nil, 0, fmt.Errorf("invalid map key: %w", err)
		}
		// Reject duplicate keys so precedence is never ambiguous.
		if _, dup := out[key]; dup {
			return nil, 0, fmt.Errorf("duplicate key %q", key)
		}
		pos = skipSpaces(src, afterKey)
		// Require colon separating property name and static string value.
		if pos >= len(src) || src[pos] != ':' {
			return nil, 0, fmt.Errorf("expected ':' after key %q", key)
		}
		pos = skipSpaces(src, pos+1)
		val, afterVal, err := parseJSStringLiteral(src, pos)
		// Require static string literal values for deterministic map entries.
		if err != nil {
			return nil, 0, fmt.Errorf("value for key %q must be a static string literal: %w", key, err)
		}
		out[key] = val
		pos = skipSpaces(src, afterVal)
		// Allow comma separator (including optional trailing comma) or closing brace.
		if pos < len(src) && src[pos] == ',' {
			pos = skipSpaces(src, pos+1)
			continue
		}
		// Stop cleanly on closing brace or fail on unexpected token.
		if pos < len(src) && src[pos] == '}' {
			break
		}
		return nil, 0, fmt.Errorf("expected ',' or '}' after key %q", key)
	}
	// Fail closed on unterminated map literals.
	if pos >= len(src) || src[pos] != '}' {
		return nil, 0, fmt.Errorf("unterminated object literal")
	}
	return out, pos + 1, nil
}

// isJSIdentStart reports whether ch may start a JavaScript identifier.
func isJSIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' || ch == '$'
}

// isJSIdentPart reports whether ch may continue a JavaScript identifier.
func isJSIdentPart(ch byte) bool {
	return isJSIdentStart(ch) || (ch >= '0' && ch <= '9')
}
