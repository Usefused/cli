package configfile

import (
	"fmt"
	"sort"
	"strings"
)

// ExtractFusedCallOperations statically extracts deduplicated, sorted operation IDs from
// `fused.call("<service>:<operation>", ...)` string literals in TypeScript source while
// ignoring comments, string contents, and dynamic/interpolated call arguments.
func ExtractFusedCallOperations(src string) ([]string, error) {
	// Bound source size consistently with Capability App parsing so static scanning stays fast and safe.
	if len(src) > maxCapabilityAppSourceBytes {
		return nil, fmt.Errorf("TypeScript source exceeds maximum size of %d bytes", maxCapabilityAppSourceBytes)
	}
	stripped, codeOnly, err := scanTypeScript(src)
	// Reject unterminated comments, strings, or template literals before scanning for call sites.
	if err != nil {
		return nil, err
	}

	seen := make(map[string]struct{})
	ops := make([]string, 0)
	for pos := 0; pos < len(codeOnly); {
		next, ok := matchFusedCallOpenParen(codeOnly, pos)
		// Advance one byte when the current position does not begin a `fused.call(` expression.
		if !ok {
			pos++
			continue
		}
		argStart := skipSpaces(stripped, next)
		// Parse static string or non-interpolated template literals; skip dynamic expressions cleanly.
		if op, afterArg, matched := parseStaticCallOperationArg(stripped, argStart); matched {
			// Deduplicate repeated calls to the same operation within one file.
			if _, dup := seen[op]; !dup {
				seen[op] = struct{}{}
				ops = append(ops, op)
			}
			pos = afterArg
			continue
		}
		pos = next
	}
	sort.Strings(ops)
	return ops, nil
}

// matchFusedCallOpenParen checks whether codeOnly[pos:] begins a `fused.call(` (or `fused?.call(`) call
// and returns the index immediately after `(`.
func matchFusedCallOpenParen(codeOnly string, pos int) (int, bool) {
	// Require a left identifier boundary so prefixes like `notFused.call(...)` never match.
	if pos > 0 && isJSIdentPart(codeOnly[pos-1]) {
		return pos, false
	}
	afterFused, ok := consumeKeyword(codeOnly, pos, "fused")
	// Position must begin with the exact `fused` identifier token.
	if !ok {
		return pos, false
	}
	p := skipSpaces(codeOnly, afterFused)
	// Support optional chaining (`fused?.call`) as well as ordinary member access (`fused.call`).
	if p < len(codeOnly) && codeOnly[p] == '?' {
		p++
	}
	// Member access dot must follow `fused` before `call`.
	if p >= len(codeOnly) || codeOnly[p] != '.' {
		return pos, false
	}
	p = skipSpaces(codeOnly, p+1)
	afterCall, ok := consumeKeyword(codeOnly, p, "call")
	// Require exact `call` method name so `fused.callApp(...)` never matches.
	if !ok {
		return pos, false
	}
	p = skipSpaces(codeOnly, afterCall)
	// Skip optional TypeScript explicit generic type arguments such as `fused.call<Out>("svc:op")`.
	if p < len(codeOnly) && codeOnly[p] == '<' {
		afterGenerics, closed := skipBalancedAngleBrackets(codeOnly, p)
		// Unclosed angle brackets are not valid generic call syntax.
		if !closed {
			return pos, false
		}
		p = skipSpaces(codeOnly, afterGenerics)
	}
	// Require opening parenthesis to distinguish call expressions from property references.
	if p >= len(codeOnly) || codeOnly[p] != '(' {
		return pos, false
	}
	return p + 1, true
}

// skipBalancedAngleBrackets advances past a balanced `<...>` TypeScript type-argument list starting at start.
func skipBalancedAngleBrackets(codeOnly string, start int) (int, bool) {
	depth := 0
	for i := start; i < len(codeOnly); i++ {
		// Track nested generic arguments and stop when matching `>` closes depth 0.
		switch codeOnly[i] {
		case '<':
			depth++
		case '>':
			// Ignore arrow function tokens (`=>`) inside generic constraints so `>` does not underflow depth.
			if i > start && codeOnly[i-1] == '=' {
				continue
			}
			depth--
			// Return immediately after the matching outer closing angle bracket.
			if depth == 0 {
				return i + 1, true
			}
		case ';', '{', '}':
			// Statement or block delimiters mean `<` was a comparison operator, not generic type args.
			return start, false
		}
	}
	return start, false
}

// parseStaticCallOperationArg extracts a static single-quoted, double-quoted, or non-interpolated
// backtick string literal at pos, returning matched=false for dynamic expressions.
func parseStaticCallOperationArg(stripped string, pos int) (string, int, bool) {
	// Guard against EOF right after `fused.call(`.
	if pos >= len(stripped) {
		return "", pos, false
	}
	// Decode ordinary single- or double-quoted static string literals.
	if stripped[pos] == '"' || stripped[pos] == '\'' {
		val, end, err := parseJSStringLiteral(stripped, pos)
		// Ignore malformed literals gracefully while letting valid literals pass through.
		if err != nil {
			return "", pos, false
		}
		return val, end, true
	}
	// Decode backtick template literals only when they contain no `${...}` interpolation.
	if stripped[pos] == '`' {
		return parseStaticTemplateLiteral(stripped, pos)
	}
	return "", pos, false
}

// parseStaticTemplateLiteral decodes a backtick literal without `${...}` interpolation starting at start.
func parseStaticTemplateLiteral(src string, start int) (string, int, bool) {
	// Caller must position start at an opening backtick.
	if start >= len(src) || src[start] != '`' {
		return "", start, false
	}
	var out strings.Builder
	for i := start + 1; i < len(src); i++ {
		ch := src[i]
		// Handle backslash escape sequences inside static template literals.
		if ch == '\\' {
			// Guard against trailing backslash before EOF.
			if i+1 >= len(src) {
				return "", start, false
			}
			next := src[i+1]
			// Decode common JS template escape sequences faithfully.
			switch next {
			case '`', '\\', '$', '\'', '"':
				out.WriteByte(next)
			case 'n':
				out.WriteByte('\n')
			case 'r':
				out.WriteByte('\r')
			case 't':
				out.WriteByte('\t')
			default:
				// Unrecognized or Unicode escapes are rejected conservatively so we never misdecode an ID.
				return "", start, false
			}
			i++
			continue
		}
		// Any unescaped `${` makes the template dynamic rather than a static operation literal.
		if ch == '$' && i+1 < len(src) && src[i+1] == '{' {
			return "", start, false
		}
		// Closing backtick finishes the static template literal cleanly.
		if ch == '`' {
			return out.String(), i + 1, true
		}
		out.WriteByte(ch)
	}
	return "", start, false
}
