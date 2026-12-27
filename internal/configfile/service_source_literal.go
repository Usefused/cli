package configfile

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxStaticTSLiteralDepth bounds nested object/array recursion when scanning static TS literals.
const maxStaticTSLiteralDepth = 32

// TSObjectField stores one key-value member of a static TypeScript object literal in author order.
type TSObjectField struct {
	Key   string
	Value any
	Raw   string
}

// TSObject preserves author property ordering and duplicate-free keys for static TS object literals.
type TSObject struct {
	Fields []TSObjectField
}

// Lookup returns the field matching key when present on the static object literal.
func (o TSObject) Lookup(key string) (TSObjectField, bool) {
	for _, f := range o.Fields {
		// Exact property match preserves case-sensitive TypeScript object semantics.
		if f.Key == key {
			return f, true
		}
	}
	return TSObjectField{}, false
}

// supportedServiceSourceKinds mirrors SUPPORTED_SERVICE_SOURCE_KINDS in execution/src/services.ts.
var supportedServiceSourceKinds = map[string]bool{
	"openapi":         true,
	"mcp":             true,
	"a2a":             true,
	"googleDiscovery": true,
	"graphql":         true,
	"swagger2":        true,
	"postman":         true,
	"asyncapi":        true,
}

// attachableServiceSourceKinds mirrors ATTACHABLE_SERVICE_SOURCE_KINDS in execution/src/services.ts: surfaces Registry
// can attach onto an existing endpoint contract version (import target agent/mcp + destination_version).
var attachableServiceSourceKinds = map[string]bool{
	"a2a": true,
	"mcp": true,
}

// ServiceSourceSurface is one protocol + location pair attached onto a defineServiceSource primary contract.
type ServiceSourceSurface struct {
	Kind     string `json:"kind"`
	Location string `json:"location"`
}

// protectedAndSmugglingHeaders mirrors AUTH_SMUGGLING_HEADERS in execution/src/auth_headers.ts.
var protectedAndSmugglingHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"host":                true,
	"cookie":              true,
	"set-cookie":          true,
	"content-length":      true,
	"connection":          true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
	"x-api-key":           true,
	"x-auth-token":        true,
	"x-access-token":      true,
}

var (
	// headerNameTokenRe enforces RFC 9110 HTTP header field-name token syntax.
	headerNameTokenRe = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")
	// inlineSecretHeaderPatterns blocks hardcoded credential literals in static default headers.
	inlineSecretHeaderPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^\s*(?:bearer|basic)\s+[A-Za-z0-9\-._~+/=]{8,}\s*$`),
		regexp.MustCompile(`\bsk_(?:live|test)_[A-Za-z0-9]{12,}\b`),
		regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
		regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`),
	}
)

// IsSupportedServiceSourceKind reports whether kind is an admitted defineServiceSource protocol.
func IsSupportedServiceSourceKind(kind string) bool {
	return supportedServiceSourceKinds[kind]
}

// IsHTTPURL reports whether raw begins with an HTTP or HTTPS scheme, ignoring leading/trailing whitespace and case.
func IsHTTPURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// ValidateServiceSourceHeaders enforces RFC 9110 syntax, protected/smuggling bans, inline-secret bans,
// and rejects dynamic ${bucket.*} / ${resource.*} templates on defineServiceSource headers.
func ValidateServiceSourceHeaders(headers map[string]string) error {
	// Empty header maps carry no static declarations to validate.
	if len(headers) == 0 {
		return nil
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	// Sort header names so validation failures stay deterministic across Go map iterations.
	sort.Strings(keys)
	seenLower := make(map[string]string, len(keys))
	for _, name := range keys {
		val := headers[name]
		// Reject invalid RFC 9110 header tokens as well as CR/LF/NUL injection in name or value.
		if !headerNameTokenRe.MatchString(name) || strings.ContainsAny(name, "\r\n\x00") || strings.ContainsAny(val, "\r\n\x00") {
			return fmt.Errorf("invalid header name or value for %q", name)
		}
		lower := strings.ToLower(strings.TrimSpace(name))
		// Reject case-insensitive duplicate headers that would create ambiguous outbound values.
		if prev, dup := seenLower[lower]; dup {
			return fmt.Errorf("duplicate header name %q (collides with %q)", name, prev)
		}
		seenLower[lower] = name
		// Block transport framing and auth-smuggling headers so credentials remain in auth/buckets.
		if protectedAndSmugglingHeaders[lower] {
			return fmt.Errorf("protected or auth-smuggling header %q is forbidden", name)
		}
		// Reject dynamic ${bucket.*} or ${resource.*} templates because contract imports accept static headers only.
		if strings.Contains(val, "${") {
			return fmt.Errorf("defineServiceSource headers must be static string literals (header %q); dynamic templates are only supported on useService()", name)
		}
		// Block inline secret-shaped values so raw tokens are never committed into import overlays.
		if looksLikeSecretHeaderLiteral(val) {
			return fmt.Errorf("header %q appears to contain an inline secret literal; use auth or bucket templates", name)
		}
	}
	return nil
}

// looksLikeSecretHeaderLiteral checks whether a static header value matches common credential patterns.
func looksLikeSecretHeaderLiteral(value string) bool {
	for _, pattern := range inlineSecretHeaderPatterns {
		// Any credential-shaped token match disqualifies the static header literal.
		if pattern.MatchString(value) {
			return true
		}
	}
	return false
}

// ValidateServiceSourceDecl checks one extracted defineServiceSource declaration for parse, protocol, and header errors.
func ValidateServiceSourceDecl(decl ProjectServiceSourceDecl) error {
	// Surface static AST/literal extraction errors captured from the declaring TypeScript file first.
	if decl.ParseError != "" {
		return errors.New(decl.ParseError)
	}
	// Require a non-empty service source identifier for slug derivation and import planning.
	if strings.TrimSpace(decl.Name) == "" {
		return errors.New("defineServiceSource requires a non-empty static name")
	}
	// Enforce the closed set of supported source import protocols.
	if !IsSupportedServiceSourceKind(decl.FromKind) {
		return fmt.Errorf("unsupported defineServiceSource protocol %q", decl.FromKind)
	}
	// Require a concrete file path or remote URL location on every service source.
	if strings.TrimSpace(decl.Location) == "" {
		return errors.New("defineServiceSource requires a non-empty from location")
	}
	// Attachments need an endpoint-bearing primary version and must each be an attachable protocol with a location.
	if len(decl.Attach) > 0 {
		// An a2a/mcp primary has no endpoint-bearing version for other surfaces to attach onto.
		if attachableServiceSourceKinds[decl.FromKind] {
			return errors.New(multiSurfacePrimaryError)
		}
		for _, surface := range decl.Attach {
			// Directly constructed declarations get the same guarantees as statically parsed ones.
			if !attachableServiceSourceKinds[surface.Kind] || strings.TrimSpace(surface.Location) == "" {
				return fmt.Errorf("defineServiceSource attachment %q requires an a2a or mcp protocol with a non-empty location", surface.Kind)
			}
		}
	}
	// Security requirement tuples cannot reference scheme names when auth was omitted.
	if decl.HasSecurity && (!decl.HasAuth || strings.TrimSpace(decl.RawAuthSpec) == "") {
		return errors.New("defineServiceSource security requires an auth declaration")
	}
	// Validate static headers even when ProjectServiceSourceDecl was constructed directly in tests.
	if decl.HasHeaders || len(decl.Headers) > 0 {
		if err := ValidateServiceSourceHeaders(decl.Headers); err != nil {
			return err
		}
	}
	return nil
}

// ValidateServiceSourceDecls validates all extracted defineServiceSource declarations in deterministic order.
func ValidateServiceSourceDecls(decls []ProjectServiceSourceDecl) error {
	for _, decl := range decls {
		// Prefix any failure with the source name and file when available for actionable diagnostics.
		if err := ValidateServiceSourceDecl(decl); err != nil {
			// Include the service source name whenever static extraction succeeded far enough to read it.
			if strings.TrimSpace(decl.Name) != "" {
				return fmt.Errorf("defineServiceSource %q (%s): %w", decl.Name, decl.SourceFile, err)
			}
			return fmt.Errorf("defineServiceSource (%s): %w", decl.SourceFile, err)
		}
	}
	return nil
}

// serviceSourceFingerprint builds a canonical conflict-detection digest over protocol, project-relative location,
// static headers, auth literal, and security literal so differing duplicate declarations never get dropped silently.
func serviceSourceFingerprint(decl ProjectServiceSourceDecl) string {
	var b strings.Builder
	b.WriteString(decl.FromKind)
	b.WriteByte(0)
	b.WriteString(normalizeServiceSourceLocationForFingerprint(decl.SourceFile, decl.Location))
	b.WriteByte(0)
	// Attachments are already sorted by kind, so differing attached surfaces conflict deterministically.
	for _, surface := range decl.Attach {
		b.WriteString("+" + surface.Kind + ":")
		b.WriteString(normalizeServiceSourceLocationForFingerprint(decl.SourceFile, surface.Location))
		b.WriteByte('\n')
	}
	b.WriteByte(0)
	// Serialize headers in sorted key order so map iteration cannot cause false conflicts.
	if len(decl.Headers) > 0 {
		keys := make([]string, 0, len(decl.Headers))
		for k := range decl.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(decl.Headers[k])
			b.WriteByte('\n')
		}
	}
	b.WriteByte(0)
	// Canonicalize parsed static auth AST so formatting differences deduplicate while semantic changes conflict.
	if decl.HasAuth {
		b.WriteString("auth:")
		b.WriteString(canonicalStaticTSLiteralString(decl.RawAuthSpec))
	}
	b.WriteByte(0)
	// Canonicalize parsed static security tuples alongside auth so differing security matrices conflict.
	if decl.HasSecurity {
		b.WriteString("sec:")
		b.WriteString(canonicalStaticTSLiteralString(decl.RawSecuritySpec))
	}
	return b.String()
}

// normalizeServiceSourceLocationForFingerprint resolves non-URL relative locations against the declaring file's directory.
func normalizeServiceSourceLocationForFingerprint(sourceFile, location string) string {
	loc := strings.TrimSpace(location)
	// Remote HTTP(S) URLs (matched case-insensitively) and absolute/Windows-prefixed paths carry global identity and are not joined with sourceFile.
	if IsHTTPURL(loc) || strings.HasPrefix(loc, "/") || strings.Contains(loc, "\\") || IsWindowsAbsPath(loc) {
		return loc
	}
	// Resolve relative paths against the declaring TypeScript file directory so cross-directory duplicates compare accurately.
	if strings.TrimSpace(sourceFile) == "" {
		return path.Clean(loc)
	}
	return path.Clean(path.Join(path.Dir(sourceFile), loc))
}

// canonicalStaticTSLiteralString renders a parsed static TS literal deterministically independent of whitespace or quote style.
func canonicalStaticTSLiteralString(raw string) string {
	parsed, err := ParseStaticTSLiteral(raw)
	// Fall back to trimmed raw text if a caller constructed an unparsed declaration directly in Go.
	if err != nil {
		return strings.TrimSpace(raw)
	}
	var b strings.Builder
	writeCanonicalTSValue(&b, parsed)
	return b.String()
}

// writeCanonicalTSValue formats one static TS AST node (object, array, string, boolean) into a canonical structural string.
func writeCanonicalTSValue(b *strings.Builder, v any) {
	switch val := v.(type) {
	case TSObject:
		// Preserve author field ordering because keyed auth maps derive default OR security order from field sequence.
		b.WriteByte('{')
		for idx, f := range val.Fields {
			if idx > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(f.Key))
			b.WriteByte(':')
			writeCanonicalTSValue(b, f.Value)
		}
		b.WriteByte('}')
	case []any:
		// Preserve array element order across tagged auth lists and OR-of-AND security tuples.
		b.WriteByte('[')
		for idx, item := range val {
			if idx > 0 {
				b.WriteByte(',')
			}
			writeCanonicalTSValue(b, item)
		}
		b.WriteByte(']')
	case string:
		// Quote strings canonically so `'a'` and `"a"` compare equal without colliding with booleans.
		b.WriteString(strconv.Quote(val))
	case bool:
		// Format booleans as exact `true`/`false` tokens.
		if val {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	}
}

// multiSurfacePrimaryError mirrors the execution/src/services.ts message for ambiguous multi-surface `from` objects.
const multiSurfacePrimaryError = "defineServiceSource multi-surface from requires exactly one endpoint contract (openapi, swagger2, graphql, googleDiscovery, postman, or asyncapi) plus a2a and/or mcp attachments"

// NormalizeServiceSourceFrom normalizes `{ kind, location }`, single-protocol `{ openapi: "..." }` shorthand, or
// multi-surface `{ openapi: "...", a2a: "..." }` shorthand into a primary kind/location plus sorted attachments.
func NormalizeServiceSourceFrom(obj TSObject) (string, string, []ServiceSourceSurface, error) {
	_, hasKind := obj.Lookup("kind")
	_, hasLocation := obj.Lookup("location")
	// Handle explicit { kind, location } form while forbidding mixed shorthand keys on the same object.
	if hasKind || hasLocation {
		// Reject partial `{ kind }` / `{ location }` objects or extra properties mixed alongside kind and location.
		if len(obj.Fields) != 2 || !hasKind || !hasLocation {
			return "", "", nil, errors.New("defineServiceSource from with kind/location must specify both kind and location only")
		}
		kindField, _ := obj.Lookup("kind")
		locField, _ := obj.Lookup("location")
		kindStr, kindOK := kindField.Value.(string)
		locStr, locOK := locField.Value.(string)
		// Both protocol kind and location must be non-empty static string literals.
		if !kindOK || strings.TrimSpace(kindStr) == "" {
			return "", "", nil, errors.New("defineServiceSource from.kind must be a non-empty string")
		}
		// Reject blank or non-string source locations on explicit `{ kind, location }` descriptors.
		if !locOK || strings.TrimSpace(locStr) == "" {
			return "", "", nil, errors.New("defineServiceSource from.location must be a non-empty string")
		}
		// Reject unrecognized source protocol identifiers loudly.
		if !IsSupportedServiceSourceKind(kindStr) {
			return "", "", nil, fmt.Errorf("unsupported defineServiceSource protocol %q", kindStr)
		}
		return kindStr, locStr, nil, nil
	}
	// Every shorthand key must be a supported protocol such as { openapi: "./spec.yaml" } or { mcp: "https://..." }.
	if len(obj.Fields) == 0 {
		return "", "", nil, errors.New("defineServiceSource from must specify { kind, location } or supported protocol shorthand keys")
	}
	var primaries []TSObjectField
	var attach []ServiceSourceSurface
	for _, field := range obj.Fields {
		// Unknown keys fail closed so typos never silently drop a surface.
		if !IsSupportedServiceSourceKind(field.Key) {
			return "", "", nil, errors.New("defineServiceSource from must specify { kind, location } or supported protocol shorthand keys")
		}
		locStr, ok := field.Value.(string)
		// Reject blank or non-string shorthand locations on every surface.
		if !ok || strings.TrimSpace(locStr) == "" {
			return "", "", nil, fmt.Errorf("defineServiceSource from.%s must be a non-empty string", field.Key)
		}
		// With several keys, a2a/mcp become attachments and everything else competes for the primary slot.
		if len(obj.Fields) > 1 && attachableServiceSourceKinds[field.Key] {
			attach = append(attach, ServiceSourceSurface{Kind: field.Key, Location: locStr})
			continue
		}
		primaries = append(primaries, field)
	}
	// Attachments need exactly one endpoint contract version to land on.
	if len(primaries) != 1 {
		return "", "", nil, errors.New(multiSurfacePrimaryError)
	}
	// Sort attachments so authoring key order never changes fingerprints or import order.
	sort.Slice(attach, func(i, j int) bool { return attach[i].Kind < attach[j].Kind })
	return primaries[0].Key, primaries[0].Value.(string), attach, nil
}

// parseDefineServiceSourceCall parses the raw inner argument slice of `defineServiceSource(...)` without executing JS.
func parseDefineServiceSourceCall(rawArgs, sourceFile string) ProjectServiceSourceDecl {
	decl := ProjectServiceSourceDecl{SourceFile: sourceFile}
	args, err := splitStaticCallArgs(rawArgs)
	// Malformed argument lists fail closed instead of silently skipping the declaration.
	if err != nil {
		decl.ParseError = fmt.Sprintf("invalid defineServiceSource call: %v", err)
		return decl
	}
	// Every defineServiceSource(name, spec) call requires exactly two arguments.
	if len(args) != 2 {
		decl.ParseError = "defineServiceSource requires (name, options) static arguments"
		return decl
	}
	nameVal, err := ParseStaticTSLiteral(args[0])
	// Dynamic variables or calls in the service source name break deterministic sync identity.
	if err != nil {
		decl.ParseError = fmt.Sprintf("defineServiceSource name must be a static string literal: %v", err)
		return decl
	}
	nameStr, ok := nameVal.(string)
	// Blank service source names cannot form a valid service slug.
	if !ok || strings.TrimSpace(nameStr) == "" {
		decl.ParseError = "defineServiceSource name must be a non-empty static string literal"
		return decl
	}
	decl.Name = nameStr

	specVal, err := ParseStaticTSLiteral(args[1])
	// Options must be a static object literal without dynamic expressions, spreads, or calls.
	if err != nil {
		decl.ParseError = fmt.Sprintf("defineServiceSource options must be a static object literal: %v", err)
		return decl
	}
	specObj, ok := specVal.(TSObject)
	// Reject primitive or array second arguments where ServiceSourceSpec is required.
	if !ok {
		decl.ParseError = "defineServiceSource options must be a static object literal"
		return decl
	}
	applyParsedServiceSourceSpec(&decl, specObj)
	return decl
}

// applyParsedServiceSourceSpec validates and populates from, headers, auth, and security fields onto decl.
func applyParsedServiceSourceSpec(decl *ProjectServiceSourceDecl, specObj TSObject) {
	var sawFrom bool
	for _, field := range specObj.Fields {
		switch field.Key {
		case "from":
			sawFrom = true
			fromObj, ok := field.Value.(TSObject)
			// Require a plain static object for `from` before inspecting protocol keys.
			if !ok {
				decl.ParseError = "defineServiceSource requires a literal from object"
				return
			}
			kind, loc, attach, err := NormalizeServiceSourceFrom(fromObj)
			// Propagate protocol or location validation errors onto the declaration.
			if err != nil {
				decl.ParseError = err.Error()
				return
			}
			decl.FromKind = kind
			decl.Location = loc
			decl.Attach = attach
		case "headers":
			headersObj, ok := field.Value.(TSObject)
			// Headers must be a static string map rather than an array or primitive.
			if !ok {
				decl.ParseError = "defineServiceSource headers must be a static string object"
				return
			}
			headers := make(map[string]string, len(headersObj.Fields))
			for _, hf := range headersObj.Fields {
				strVal, isStr := hf.Value.(string)
				// Every header value must be a static string literal.
				if !isStr {
					decl.ParseError = fmt.Sprintf("defineServiceSource header %q value must be a static string literal", hf.Key)
					return
				}
				headers[hf.Key] = strVal
			}
			// Run RFC, smuggling, inline-secret, and dynamic-template checks immediately.
			if err := ValidateServiceSourceHeaders(headers); err != nil {
				decl.ParseError = err.Error()
				return
			}
			// Record headers only when non-empty so empty `{}` maps omit redundant overlays.
			if len(headers) > 0 {
				decl.Headers = headers
				decl.HasHeaders = true
			}
		case "auth":
			// Capture the raw verified static auth literal for canonical ImportOverlay lowering during sync.
			decl.HasAuth = true
			decl.RawAuthSpec = field.Raw
		case "security":
			// Capture the raw verified static OR-of-AND security tuples for ImportOverlay lowering.
			decl.HasSecurity = true
			decl.RawSecuritySpec = field.Raw
		default:
			// Reject unknown properties so misspelled options cannot silently drop auth or headers.
			decl.ParseError = fmt.Sprintf("unsupported defineServiceSource option %q", field.Key)
			return
		}
	}
	// Every defineServiceSource declaration must specify `from`.
	if !sawFrom {
		decl.ParseError = "defineServiceSource requires a literal from object"
		return
	}
	// Security tuples cannot resolve scheme names when no auth schemes were declared.
	if decl.HasSecurity && !decl.HasAuth {
		decl.ParseError = "defineServiceSource security requires an auth declaration"
	}
}

// splitStaticCallArgs splits top-level comma-separated call arguments while respecting quotes, comments, and nesting.
func splitStaticCallArgs(raw string) ([]string, error) {
	var args []string
	depth := 0
	start := 0
	i := 0
	n := len(raw)
	for i < n {
		// Advance past comments so commas inside comments never split call arguments.
		if next, skipped, err := skipTSCommentAt(raw, i); err != nil {
			return nil, err
		} else if skipped {
			i = next
			continue
		}
		ch := raw[i]
		// Skip quoted and template literals intact so embedded commas or delimiters do not alter depth.
		if ch == '\'' || ch == '"' || ch == '`' {
			end, closed := skipQuotedLiteralClosed([]byte(raw), i)
			// Fail closed on unterminated strings (including escaped trailing quotes) or unclosed template `${...}` blocks.
			if !closed {
				return nil, errors.New("unterminated string literal")
			}
			i = end
			continue
		}
		switch ch {
		case '{', '[', '(':
			// Track nested composite literals so inner commas do not split top-level call arguments.
			depth++
		case '}', ']', ')':
			depth--
			// Negative depth indicates stray closing punctuation inside the argument list.
			if depth < 0 {
				return nil, errors.New("unbalanced delimiters in call arguments")
			}
		case ',':
			// Split only on commas at top-level call argument depth.
			if depth == 0 {
				seg := strings.TrimSpace(raw[start:i])
				// Reject empty elided call arguments such as `defineServiceSource(, {})`.
				if seg == "" {
					return nil, errors.New("empty argument in call")
				}
				args = append(args, seg)
				start = i + 1
			}
		}
		i++
	}
	// Unclosed nested delimiters leave call boundaries ambiguous and must fail closed.
	if depth != 0 {
		return nil, errors.New("unbalanced delimiters in call arguments")
	}
	tail := strings.TrimSpace(raw[start:])
	// Allow trailing comma after at least one argument (`fn(a, b,)`), while handling empty `fn()` cleanly.
	if tail != "" {
		args = append(args, tail)
	}
	return args, nil
}

// ParseStaticTSLiteral parses a static TypeScript value (object, array, string, or boolean) without executing JS,
// failing closed on identifiers, calls, template interpolations, spreads, shorthands, or trailing expressions.
func ParseStaticTSLiteral(raw string) (any, error) {
	p := &tsLiteralParser{src: raw}
	val, err := p.parseValue(0)
	// Abort immediately when the primary or nested expression failed static admission.
	if err != nil {
		return nil, err
	}
	if err := p.skipWSAndComments(); err != nil {
		return nil, err
	}
	// Reject trailing operators or tokens (e.g. `"a" + b` or `{ a: "1" } extra`) so dynamic suffixes never slip by.
	if p.pos < len(p.src) {
		return nil, fmt.Errorf("unexpected trailing syntax %q in static literal", truncateSnippet(p.src[p.pos:]))
	}
	return val, nil
}

type tsLiteralParser struct {
	src string
	pos int
}

// parseValue parses one static TS literal expression and optional `as const` assertion at the given nesting depth.
func (p *tsLiteralParser) parseValue(depth int) (any, error) {
	// Bound recursion depth so pathological nested literals cannot exhaust stack frames.
	if depth > maxStaticTSLiteralDepth {
		return nil, errors.New("static literal exceeds maximum nesting depth")
	}
	if err := p.skipWSAndComments(); err != nil {
		return nil, err
	}
	// Reject unexpected end-of-input where a value expression is required.
	if p.pos >= len(p.src) {
		return nil, errors.New("unexpected end of static literal")
	}
	val, err := p.parsePrimary(depth)
	if err != nil {
		return nil, err
	}
	// Permit harmless TypeScript `as const` literal narrowing suffixes after any static value.
	if err := p.consumeOptionalAsConst(); err != nil {
		return nil, err
	}
	return val, nil
}

// parsePrimary dispatches on the leading character of a static TS literal expression.
func (p *tsLiteralParser) parsePrimary(depth int) (any, error) {
	ch := p.src[p.pos]
	switch ch {
	case '{':
		// Object literals preserve ordered key-value pairs and reject duplicates/spreads.
		return p.parseObject(depth + 1)
	case '[':
		// Array literals preserve ordered static elements for tagged auth lists and security tuples.
		return p.parseArray(depth + 1)
	case '(':
		// Parenthesized expressions unwrap transparently around static inner literals.
		p.pos++
		val, err := p.parseValue(depth + 1)
		if err != nil {
			return nil, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Require a matching closing parenthesis around grouped static literals.
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return nil, errors.New("expected closing ')' in static literal")
		}
		p.pos++
		return val, nil
	case '"', '\'':
		// Single- and double-quoted strings decode standard JS/TS escape sequences.
		return p.parseQuotedString()
	case '`':
		// Backtick strings are admitted only when free of runtime `${...}` interpolations.
		return p.parseStaticTemplateString()
	default:
		// Only boolean keywords `true` and `false` are valid static identifier tokens; all other identifiers are dynamic.
		if isIdentStart(ch) {
			word := p.readIdent()
			// Map boolean literal keywords directly to Go bool values.
			if word == "true" {
				return true, nil
			}
			if word == "false" {
				return false, nil
			}
			return nil, fmt.Errorf("dynamic or unsupported identifier %q; only static string, boolean, array, and object literals are allowed", word)
		}
		return nil, fmt.Errorf("unsupported static literal syntax at %q", truncateSnippet(p.src[p.pos:]))
	}
}

// consumeOptionalAsConst skips zero or more trailing `as const` assertions on a static value.
func (p *tsLiteralParser) consumeOptionalAsConst() error {
	for {
		saved := p.pos
		if err := p.skipWSAndComments(); err != nil {
			return err
		}
		// Stop cleanly when no identifier follows the value.
		if p.pos >= len(p.src) || !isIdentStart(p.src[p.pos]) {
			return nil
		}
		word := p.readIdent()
		// Rewind if the following identifier is not a TypeScript `as` assertion keyword.
		if word != "as" {
			p.pos = saved
			return nil
		}
		if err := p.skipWSAndComments(); err != nil {
			return err
		}
		// Only `as const` preserves compile-time literal values; reject wider type casts.
		target := p.readIdent()
		if target != "const" {
			return fmt.Errorf("unsupported TypeScript type assertion 'as %s'; only 'as const' is allowed", target)
		}
	}
}

// parseObject parses `{ key: value, ... }` into an ordered duplicate-checked TSObject.
func (p *tsLiteralParser) parseObject(depth int) (TSObject, error) {
	p.pos++ // consume '{'
	var fields []TSObjectField
	seen := make(map[string]bool)
	for {
		if err := p.skipWSAndComments(); err != nil {
			return TSObject{}, err
		}
		// Fail closed if EOF arrives before the matching '}' delimiter.
		if p.pos >= len(p.src) {
			return TSObject{}, errors.New("unterminated object literal")
		}
		// Closing brace completes the object (handling both `{}` and trailing-comma `{ a: "b", }`).
		if p.src[p.pos] == '}' {
			p.pos++
			return TSObject{Fields: fields}, nil
		}
		// Reject object spread syntax `{ ...other }` explicitly because spread targets are non-literal.
		if strings.HasPrefix(p.src[p.pos:], "...") {
			return TSObject{}, errors.New("spread properties are not supported in static object literals")
		}
		// Reject computed property names `{ [expr]: val }` explicitly.
		if p.src[p.pos] == '[' {
			return TSObject{}, errors.New("computed property keys are not supported in static object literals")
		}
		key, err := p.parseObjectKey()
		if err != nil {
			return TSObject{}, err
		}
		// Reject duplicate keys so later properties cannot silently shadow earlier declarations.
		if seen[key] {
			return TSObject{}, fmt.Errorf("duplicate key %q in static object literal", key)
		}
		seen[key] = true
		if err := p.skipWSAndComments(); err != nil {
			return TSObject{}, err
		}
		// Require an explicit `:` separator to reject shorthand bindings `{ auth }` and methods `{ fn() {} }`.
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return TSObject{}, fmt.Errorf("unsupported shorthand or malformed member %q; use static key: value pairs", key)
		}
		p.pos++ // consume ':'
		if err := p.skipWSAndComments(); err != nil {
			return TSObject{}, err
		}
		valStart := p.pos
		val, err := p.parseValue(depth)
		if err != nil {
			return TSObject{}, fmt.Errorf("field %q: %w", key, err)
		}
		rawSlice := strings.TrimSpace(p.src[valStart:p.pos])
		fields = append(fields, TSObjectField{Key: key, Value: val, Raw: rawSlice})
		if err := p.skipWSAndComments(); err != nil {
			return TSObject{}, err
		}
		// Each member must be followed immediately by ',' or closing '}'.
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		// Closing brace terminates the object when the final member omits a trailing comma.
		if p.pos < len(p.src) && p.src[p.pos] == '}' {
			p.pos++
			return TSObject{Fields: fields}, nil
		}
		return TSObject{}, fmt.Errorf("expected ',' or '}' after field %q in static object literal", key)
	}
}

// parseObjectKey reads either a single/double-quoted property key or a TypeScript identifier key.
func (p *tsLiteralParser) parseObjectKey() (string, error) {
	ch := p.src[p.pos]
	// Quoted object keys support arbitrary header names like "X-Api-Version" or OAuth scopes like "read:jira".
	if ch == '"' || ch == '\'' {
		return p.parseQuotedString()
	}
	// Unquoted property keys must follow TypeScript identifier syntax.
	if isIdentStart(ch) {
		return p.readIdent(), nil
	}
	return "", fmt.Errorf("invalid object key at %q", truncateSnippet(p.src[p.pos:]))
}

// parseArray parses `[ elem1, elem2, ... ]` into an ordered slice of static values.
func (p *tsLiteralParser) parseArray(depth int) ([]any, error) {
	p.pos++ // consume '['
	out := make([]any, 0)
	for {
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Reject unclosed array literals.
		if p.pos >= len(p.src) {
			return nil, errors.New("unterminated array literal")
		}
		// Closing bracket completes empty `[]` and trailing-comma `["a",]` arrays.
		if p.src[p.pos] == ']' {
			p.pos++
			return out, nil
		}
		// Reject array spread `[...items]` and sparse elisions `[, "a"]`.
		if strings.HasPrefix(p.src[p.pos:], "...") {
			return nil, errors.New("spread elements are not supported in static array literals")
		}
		// Reject leading or consecutive commas that create sparse array holes in JS.
		if p.src[p.pos] == ',' {
			return nil, errors.New("sparse array elements are not supported in static array literals")
		}
		elem, err := p.parseValue(depth)
		if err != nil {
			return nil, err
		}
		out = append(out, elem)
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Elements must be separated by ',' or terminated by ']'.
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		// Closing bracket finishes the array when no trailing comma was written.
		if p.pos < len(p.src) && p.src[p.pos] == ']' {
			p.pos++
			return out, nil
		}
		return nil, errors.New("expected ',' or ']' in static array literal")
	}
}

// decodeQuotedTSString decodes a single- or double-quoted JS/TS string literal starting at src[pos],
// returning the decoded string, the index immediately after the closing quote, and whether decoding succeeded.
func decodeQuotedTSString(src []byte, pos int) (string, int, bool) {
	// Require a valid starting offset positioned on a single or double quote delimiter.
	if pos < 0 || pos >= len(src) || (src[pos] != '"' && src[pos] != '\'') {
		return "", pos, false
	}
	p := tsLiteralParser{src: string(src), pos: pos}
	decoded, err := p.parseQuotedString()
	// Reject unterminated strings or invalid escape sequences cleanly for token scanners.
	if err != nil {
		return "", pos, false
	}
	return decoded, p.pos, true
}

// parseQuotedString decodes a single- or double-quoted JS/TS string literal with standard escape sequences.
func (p *tsLiteralParser) parseQuotedString() (string, error) {
	quote := p.src[p.pos]
	p.pos++
	var b strings.Builder
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		// Closing quote terminates the string literal.
		if ch == quote {
			p.pos++
			return b.String(), nil
		}
		// Unescaped line breaks are illegal inside single- and double-quoted JS string literals.
		if ch == '\n' || ch == '\r' {
			return "", errors.New("unterminated string literal")
		}
		// Decode backslash escape sequences into their exact Unicode scalar values.
		if ch == '\\' {
			p.pos++
			r, err := p.decodeStringEscape()
			if err != nil {
				return "", err
			}
			b.WriteRune(r)
			continue
		}
		b.WriteByte(ch)
		p.pos++
	}
	return "", errors.New("unterminated string literal")
}

// parseStaticTemplateString decodes an interpolation-free backtick literal and rejects any `${...}` expression.
func (p *tsLiteralParser) parseStaticTemplateString() (string, error) {
	p.pos++ // consume opening '`'
	var b strings.Builder
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		// Closing backtick finishes the static template literal.
		if ch == '`' {
			p.pos++
			return b.String(), nil
		}
		// Unescaped `${` introduces a dynamic runtime interpolation and must fail closed.
		if ch == '$' && p.pos+1 < len(p.src) && p.src[p.pos+1] == '{' {
			return "", errors.New("template literal interpolation ${...} is not allowed; use a static string literal")
		}
		// Decode standard escape sequences including `\$` and `` \` ``.
		if ch == '\\' {
			p.pos++
			// Template literals additionally permit escaping backticks and dollar signs literally.
			if p.pos < len(p.src) && (p.src[p.pos] == '`' || p.src[p.pos] == '$') {
				b.WriteByte(p.src[p.pos])
				p.pos++
				continue
			}
			r, err := p.decodeStringEscape()
			if err != nil {
				return "", err
			}
			b.WriteRune(r)
			continue
		}
		b.WriteByte(ch)
		p.pos++
	}
	return "", errors.New("unterminated template literal")
}

// decodeStringEscape decodes the escape character starting at p.pos (immediately after `\`) into a rune.
func (p *tsLiteralParser) decodeStringEscape() (rune, error) {
	// Reject a trailing backslash at EOF.
	if p.pos >= len(p.src) {
		return 0, errors.New("trailing escape in string literal")
	}
	esc := p.src[p.pos]
	p.pos++
	switch esc {
	case '\\', '"', '\'', '/':
		// Identity escapes emit their literal ASCII punctuation character.
		return rune(esc), nil
	case 'n':
		return '\n', nil
	case 'r':
		return '\r', nil
	case 't':
		return '\t', nil
	case 'b':
		return '\b', nil
	case 'f':
		return '\f', nil
	case 'v':
		return '\v', nil
	case '0':
		// Reject legacy octal escapes like `\07` while permitting standard NUL `\0` when needed.
		if p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			return 0, errors.New("octal escape sequences are not supported")
		}
		return 0, nil
	case 'x':
		// Hex escape `\xHH` requires exactly two hex digits.
		if p.pos+2 > len(p.src) {
			return 0, errors.New("incomplete \\x escape in string literal")
		}
		v, err := strconv.ParseUint(p.src[p.pos:p.pos+2], 16, 8)
		// Reject non-hexadecimal byte sequences inside `\xHH`.
		if err != nil {
			return 0, fmt.Errorf("invalid \\x escape: %w", err)
		}
		p.pos += 2
		return rune(v), nil
	case 'u':
		// Delegate `\uHHHH` and `\u{...}` Unicode escapes to the scalar decoder.
		return p.decodeUnicodeEscape()
	default:
		// Reject unknown escape characters instead of silently dropping the backslash.
		return 0, fmt.Errorf("unsupported escape sequence \\%c", esc)
	}
}

// decodeUnicodeEscape decodes `\uHHHH` and `\u{H...}` escapes into valid Unicode scalar values.
func (p *tsLiteralParser) decodeUnicodeEscape() (rune, error) {
	// Braced code-point form `\u{1F680}` accepts 1..6 hex digits within valid UTF-8 scalar range.
	if p.pos < len(p.src) && p.src[p.pos] == '{' {
		closeIdx := strings.IndexByte(p.src[p.pos+1:], '}')
		// Require 1..6 hex digits terminated by '}'.
		if closeIdx <= 0 || closeIdx > 6 {
			return 0, errors.New("invalid \\u{...} escape in string literal")
		}
		hexDigits := p.src[p.pos+1 : p.pos+1+closeIdx]
		v, err := strconv.ParseUint(hexDigits, 16, 32)
		// Reject code points above U+10FFFF or unpaired UTF-16 surrogates.
		if err != nil || v > utf8.MaxRune || !utf8.ValidRune(rune(v)) {
			return 0, errors.New("invalid Unicode scalar in \\u{...} escape")
		}
		p.pos += closeIdx + 2
		return rune(v), nil
	}
	// Fixed 4-digit BMP escape `\uHHHH`.
	if p.pos+4 > len(p.src) {
		return 0, errors.New("incomplete \\u escape in string literal")
	}
	v, err := strconv.ParseUint(p.src[p.pos:p.pos+4], 16, 32)
	// Reject non-hex digits or lone UTF-16 surrogate code units that cannot encode valid UTF-8.
	if err != nil || !utf8.ValidRune(rune(v)) {
		return 0, errors.New("invalid Unicode scalar in \\u escape")
	}
	p.pos += 4
	return rune(v), nil
}

// readIdent consumes one ASCII/TS identifier starting at p.pos.
func (p *tsLiteralParser) readIdent() string {
	start := p.pos
	for p.pos < len(p.src) && isIdentPart(p.src[p.pos]) {
		p.pos++
	}
	return p.src[start:p.pos]
}

// skipWSAndComments advances p.pos past ASCII whitespace, `//` line comments, and `/* ... */` block comments.
func (p *tsLiteralParser) skipWSAndComments() error {
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		// Consume standard ASCII whitespace characters directly.
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			p.pos++
			continue
		}
		next, skipped, err := skipTSCommentAt(p.src, p.pos)
		if err != nil {
			return err
		}
		if skipped {
			p.pos = next
			continue
		}
		return nil
	}
	return nil
}

// skipTSCommentAt skips a single `//` or `/* ... */` comment starting at idx if present.
func skipTSCommentAt(src string, idx int) (int, bool, error) {
	// Line comments run until the next newline or EOF.
	if idx+1 < len(src) && src[idx] == '/' && src[idx+1] == '/' {
		idx += 2
		for idx < len(src) && src[idx] != '\n' {
			idx++
		}
		return idx, true, nil
	}
	// Block comments require a matching closing `*/`.
	if idx+1 < len(src) && src[idx] == '/' && src[idx+1] == '*' {
		end := strings.Index(src[idx+2:], "*/")
		if end < 0 {
			return idx, false, errors.New("unterminated block comment")
		}
		return idx + 2 + end + 2, true, nil
	}
	return idx, false, nil
}

// truncateSnippet bounds error context excerpts so diagnostics remain concise and readable.
func truncateSnippet(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 32 {
		return s[:32] + "..."
	}
	return s
}
