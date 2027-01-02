package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"

	cliapi "github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// finderWriteKind identifies whether `fused-cli find` writes selected operations into a Grant or App file.
type finderWriteKind string

const (
	finderWriteNone  finderWriteKind = ""
	finderWriteGrant finderWriteKind = "grant"
	finderWriteApp   finderWriteKind = "app"
)

// finderWriteTarget holds the validated local file destination when --app or --grant is supplied.
type finderWriteTarget struct {
	kind        finderWriteKind
	path        string
	fnName      string
	grantConfig *configfile.GrantConfig
}

// resolveFinderWriteTarget resolves and pre-validates --app / --grant / --fn before opening the interactive TUI.
func resolveFinderWriteTarget(appFlag, grantFlag, fnFlag string) (finderWriteTarget, error) {
	appRaw := strings.TrimSpace(appFlag)
	grantRaw := strings.TrimSpace(grantFlag)
	fnName := strings.TrimSpace(fnFlag)

	// Reject conflicting write targets so callers always update one explicit resource file.
	if appRaw != "" && grantRaw != "" {
		return finderWriteTarget{}, errors.New("--app and --grant cannot be used together")
	}
	// Reject --fn unless targeting a Fused App file.
	if fnName != "" && appRaw == "" {
		return finderWriteTarget{}, errors.New("--fn requires --app <app-name-or-path>")
	}
	if appRaw == "" && grantRaw == "" {
		return finderWriteTarget{}, nil
	}

	if grantRaw != "" {
		path, err := resolveTargetPathForScope(configScopeGrant, grantRaw)
		// Fail fast with an actionable hint when the Grant file does not exist yet.
		if err != nil {
			return finderWriteTarget{}, fmt.Errorf("%w (create one first with: fused-cli grant init %s)", err, grantRaw)
		}
		parsed, err := preflightFinderTargetFile(path, configfile.KindGrant, "")
		// Reject malformed or mismatched grant configs before opening the interactive finder.
		if err != nil {
			return finderWriteTarget{}, err
		}
		return finderWriteTarget{kind: finderWriteGrant, path: path, grantConfig: parsed.Grant}, nil
	}

	path, err := resolveTargetPathForScope(configScopeApp, appRaw)
	// Fail fast with an actionable hint when the Fused App file does not exist yet.
	if err != nil {
		return finderWriteTarget{}, fmt.Errorf("%w (create one first with: fused-cli app init %s)", err, appRaw)
	}
	if _, err := preflightFinderTargetFile(path, configfile.KindUnifiedApp, fnName); err != nil {
		return finderWriteTarget{}, err
	}
	return finderWriteTarget{kind: finderWriteApp, path: path, fnName: fnName}, nil
}

// preflightFinderTargetFile verifies the destination file parses as expectedKind (and has a valid target function for apps).
func preflightFinderTargetFile(path string, expectedKind configfile.ConfigKind, fnName string) (*configfile.ParsedConfig, error) {
	raw, err := os.ReadFile(path)
	// Surface unreadable target files before starting the TUI.
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	parsed, err := configfile.Parse(raw, path)
	// Reject malformed TypeScript files before asking the user to pick operations.
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if parsed.Kind != expectedKind {
		return nil, fmt.Errorf("expected %s config in %s, got %s", expectedKind, path, parsed.Kind)
	}
	// Verify the target useFunction exists and is unambiguous before opening the TUI.
	if expectedKind == configfile.KindUnifiedApp {
		if _, err := findAppExecuteBlock(string(raw), fnName); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return parsed, nil
}

// ---------------------------------------------------------------------------
// Minimal comment- and string-aware TypeScript lexical helpers
// ---------------------------------------------------------------------------

// tsSkipComment advances past a `//` line comment or `/* ... */` block comment starting at pos.
func tsSkipComment(src string, pos int) int {
	if pos+1 >= len(src) {
		return len(src)
	}
	// Single-line comments terminate at the newline (kept for caller line-structure checks).
	if src[pos+1] == '/' {
		end := pos + 2
		for end < len(src) && src[end] != '\n' {
			end++
		}
		return end
	}
	// Block comments terminate after `*/` or at EOF.
	if src[pos+1] == '*' {
		if idx := strings.Index(src[pos+2:], "*/"); idx >= 0 {
			return pos + 2 + idx + 2
		}
		return len(src)
	}
	return pos + 1
}

// tsSkipQuoted advances past a single-, double-, or backtick-quoted literal starting at pos.
func tsSkipQuoted(src string, pos int) int {
	quote := src[pos]
	end := pos + 1
	for end < len(src) {
		// Escaped characters skip the next byte so `\"` never closes the literal early.
		if src[end] == '\\' {
			end += 2
			continue
		}
		if src[end] == quote {
			return end + 1
		}
		end++
	}
	return len(src)
}

// tsSkipTrivia advances past ASCII whitespace and comments starting at pos.
func tsSkipTrivia(src string, pos int) int {
	for pos < len(src) {
		ch := src[pos]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			pos++
			continue
		}
		if ch == '/' && pos+1 < len(src) && (src[pos+1] == '/' || src[pos+1] == '*') {
			pos = tsSkipComment(src, pos)
			continue
		}
		break
	}
	return pos
}

// tsFindMatchingDelimiter locates the closing delimiter matching src[openPos] (`{`, `[`, or `(`), skipping comments and strings.
func tsFindMatchingDelimiter(src string, openPos int) int {
	if openPos < 0 || openPos >= len(src) {
		return -1
	}
	openCh := src[openPos]
	var closeCh byte
	switch openCh {
	case '{':
		closeCh = '}'
	case '[':
		closeCh = ']'
	case '(':
		closeCh = ')'
	default:
		return -1
	}
	depth := 1
	for pos := openPos + 1; pos < len(src); {
		ch := src[pos]
		if ch == '/' && pos+1 < len(src) && (src[pos+1] == '/' || src[pos+1] == '*') {
			pos = tsSkipComment(src, pos)
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			pos = tsSkipQuoted(src, pos)
			continue
		}
		if ch == openCh {
			depth++
		} else if ch == closeCh {
			depth--
			if depth == 0 {
				return pos
			}
		}
		pos++
	}
	return -1
}

// tsReadIdentifier reads one JS/TS identifier starting at pos, returning the identifier and ending offset.
func tsReadIdentifier(src string, pos int) (string, int) {
	if pos >= len(src) || !isTSIdentStart(src[pos]) {
		return "", pos
	}
	end := pos + 1
	for end < len(src) && isTSIdentPart(src[end]) {
		end++
	}
	return src[pos:end], end
}

// isTSIdentStart reports whether b can start an ASCII TypeScript identifier.
func isTSIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$'
}

// isTSIdentPart reports whether b can continue an ASCII TypeScript identifier.
func isTSIdentPart(b byte) bool {
	return isTSIdentStart(b) || (b >= '0' && b <= '9')
}

// tsLineIndentAt returns the leading spaces/tabs on the line containing offset pos.
func tsLineIndentAt(src string, pos int) string {
	lineStart := strings.LastIndex(src[:pos], "\n") + 1
	end := lineStart
	for end < len(src) && (src[end] == ' ' || src[end] == '\t') {
		end++
	}
	return src[lineStart:end]
}

// ---------------------------------------------------------------------------
// Execution Grant (`fused/grants/*.ts`) allowlist patcher
// ---------------------------------------------------------------------------

// tsStringSpan records one decoded string element inside an array literal along with its source byte range.
type tsStringSpan struct {
	value string
	start int
	end   int
}

// patchGrantAllowOperations appends new callIDs into `allow: [...]` inside `export default grant(...)`,
// replacing the starter placeholder `"example-service:listItems"` when it is the sole entry.
func patchGrantAllowOperations(source []byte, targetPath string, callIDs []string) ([]byte, []string, []string, error) {
	src := string(source)
	grantObjOpen, grantObjClose, err := findGrantOptionsObject(src)
	// Refuse to modify files whose grant(...) structure cannot be located cleanly.
	if err != nil {
		return nil, nil, nil, err
	}

	allowStart, allowOpen, allowClose, hasAllow := findTopLevelObjectArrayProperty(src, grantObjOpen, grantObjClose, "allow")
	if !hasAllow {
		added := uniqueNonEmptyStrings(callIDs)
		// Nothing to write when no non-empty operations were supplied.
		if len(added) == 0 {
			return source, nil, nil, nil
		}
		patched, err := insertGrantAllowProperty(src, grantObjOpen, grantObjClose, added)
		if err != nil {
			return nil, nil, nil, err
		}
		out := []byte(patched)
		if err := validateGrantScaffold(out, targetPath); err != nil {
			return nil, nil, nil, fmt.Errorf("validate patched grant: %w", err)
		}
		return out, added, nil, nil
	}

	existingSpans := collectArrayStringSpans(src, allowOpen, allowClose)
	existingSet := make(map[string]bool, len(existingSpans))
	for _, sp := range existingSpans {
		existingSet[sp.value] = true
	}

	var added, skipped []string
	seenNew := make(map[string]bool, len(callIDs))
	for _, rawID := range callIDs {
		id := strings.TrimSpace(rawID)
		if id == "" || seenNew[id] {
			continue
		}
		seenNew[id] = true
		// Deduplicate operations already listed in allow: [...] cleanly.
		if existingSet[id] {
			skipped = append(skipped, id)
			continue
		}
		added = append(added, id)
	}
	// Preserve byte-for-byte contents when every selected operation is already allowed.
	if len(added) == 0 {
		return source, nil, skipped, nil
	}

	// Replace the starter placeholder when it is the sole entry in `allow: [...]`.
	isStarterPlaceholder := len(existingSpans) == 1 && existingSpans[0].value == defaultGrantInitAllowOp
	patched, err := rewriteGrantAllowArray(src, allowStart, allowOpen, allowClose, existingSpans, added, isStarterPlaceholder)
	if err != nil {
		return nil, nil, nil, err
	}
	out := []byte(patched)
	// Prove the patched Grant file satisfies both configfile.Parse and ParseGrantSource before writing.
	if err := validateGrantScaffold(out, targetPath); err != nil {
		return nil, nil, nil, fmt.Errorf("validate patched grant: %w", err)
	}
	return out, added, skipped, nil
}

// findGrantOptionsObject locates the `{ ... }` options object argument of `grant(name, { ... })`.
func findGrantOptionsObject(src string) (int, int, error) {
	for pos := 0; pos < len(src); {
		ch := src[pos]
		if ch == '/' && pos+1 < len(src) && (src[pos+1] == '/' || src[pos+1] == '*') {
			pos = tsSkipComment(src, pos)
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			pos = tsSkipQuoted(src, pos)
			continue
		}
		ident, next := tsReadIdentifier(src, pos)
		if ident == "grant" {
			openParen := tsSkipTrivia(src, next)
			if openParen < len(src) && src[openParen] == '(' {
				closeParen := tsFindMatchingDelimiter(src, openParen)
				if closeParen > openParen {
					if objOpen, objClose, ok := findSecondArgObject(src, openParen, closeParen); ok {
						return objOpen, objClose, nil
					}
				}
			}
		}
		if next > pos {
			pos = next
		} else {
			pos++
		}
	}
	return -1, -1, errors.New("could not locate grant(name, { ... }) options object")
}

// findSecondArgObject scans a call argument list `(arg1, arg2, ...)` and returns the `{ ... }` bounds of arg2.
func findSecondArgObject(src string, openParen, closeParen int) (int, int, bool) {
	depth := 0
	for pos := openParen + 1; pos < closeParen; {
		ch := src[pos]
		if ch == '/' && pos+1 < len(src) && (src[pos+1] == '/' || src[pos+1] == '*') {
			pos = tsSkipComment(src, pos)
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			pos = tsSkipQuoted(src, pos)
			continue
		}
		if ch == '(' || ch == '{' || ch == '[' {
			depth++
			pos++
			continue
		}
		if ch == ')' || ch == '}' || ch == ']' {
			depth--
			pos++
			continue
		}
		// Top-level comma separates arg1 (grant name) from arg2 (grant options object).
		if ch == ',' && depth == 0 {
			arg2 := tsSkipTrivia(src, pos+1)
			if arg2 < closeParen && src[arg2] == '{' {
				objClose := tsFindMatchingDelimiter(src, arg2)
				if objClose > arg2 && objClose < closeParen {
					return arg2, objClose, true
				}
			}
			return -1, -1, false
		}
		pos++
	}
	return -1, -1, false
}

// findTopLevelObjectArrayProperty locates `propName: [...]` directly inside `{ objOpen ... objClose }`.
func findTopLevelObjectArrayProperty(src string, objOpen, objClose int, propName string) (int, int, int, bool) {
	depth := 0
	for pos := objOpen + 1; pos < objClose; {
		pos = tsSkipTrivia(src, pos)
		if pos >= objClose {
			break
		}
		ch := src[pos]
		if ch == '"' || ch == '\'' || ch == '`' {
			pos = tsSkipQuoted(src, pos)
			continue
		}
		if ch == '{' || ch == '[' || ch == '(' {
			depth++
			pos++
			continue
		}
		if ch == '}' || ch == ']' || ch == ')' {
			depth--
			pos++
			continue
		}
		// Only inspect depth-0 keys directly owned by the grant options object.
		if depth == 0 && isTSIdentStart(ch) {
			ident, next := tsReadIdentifier(src, pos)
			if ident == propName {
				colon := tsSkipTrivia(src, next)
				if colon < objClose && src[colon] == ':' {
					arrOpen := tsSkipTrivia(src, colon+1)
					if arrOpen < objClose && src[arrOpen] == '[' {
						arrClose := tsFindMatchingDelimiter(src, arrOpen)
						if arrClose > arrOpen && arrClose < objClose {
							return pos, arrOpen, arrClose, true
						}
					}
				}
			}
			pos = next
			continue
		}
		pos++
	}
	return -1, -1, -1, false
}

// collectArrayStringSpans extracts all string literal elements inside `[ arrOpen ... arrClose ]`.
func collectArrayStringSpans(src string, arrOpen, arrClose int) []tsStringSpan {
	var spans []tsStringSpan
	for pos := arrOpen + 1; pos < arrClose; {
		pos = tsSkipTrivia(src, pos)
		if pos >= arrClose {
			break
		}
		ch := src[pos]
		if ch == '"' || ch == '\'' {
			end := tsSkipQuoted(src, pos)
			if decoded, ok := decodeTSStringLiteral(src[pos:end]); ok {
				spans = append(spans, tsStringSpan{value: decoded, start: pos, end: end})
			}
			pos = end
			continue
		}
		pos++
	}
	return spans
}

// decodeTSStringLiteral decodes a single- or double-quoted TypeScript string literal into its raw Go string.
func decodeTSStringLiteral(lit string) (string, bool) {
	if len(lit) < 2 {
		return "", false
	}
	if lit[0] == '"' {
		var out string
		if err := json.Unmarshal([]byte(lit), &out); err == nil {
			return out, true
		}
		return "", false
	}
	if lit[0] == '\'' {
		// Unescape single-quoted TS string into JSON-compatible double-quoted form.
		inner := lit[1 : len(lit)-1]
		inner = strings.ReplaceAll(inner, `\'`, `'`)
		inner = strings.ReplaceAll(inner, `"`, `\"`)
		var out string
		if err := json.Unmarshal([]byte(`"`+inner+`"`), &out); err == nil {
			return out, true
		}
	}
	return "", false
}

// insertGrantAllowProperty inserts a new `allow: [...]` property before the closing `}` of grant options.
func insertGrantAllowProperty(src string, grantObjOpen, grantObjClose int, added []string) (string, error) {
	objIndent := tsLineIndentAt(src, grantObjOpen)
	propIndent := objIndent + "  "
	elemIndent := propIndent + "  "
	var b strings.Builder
	fmt.Fprintf(&b, "%sallow: [\n", propIndent)
	for _, op := range added {
		quoted, err := jsStringLiteral(op)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "%s%s,\n", elemIndent, quoted)
	}
	fmt.Fprintf(&b, "%s],\n", propIndent)

	closeLineStart := strings.LastIndex(src[:grantObjClose], "\n") + 1
	return src[:closeLineStart] + b.String() + src[closeLineStart:], nil
}

// rewriteGrantAllowArray updates `allow: [...]` with added operations while preserving formatting and comments.
func rewriteGrantAllowArray(
	src string,
	allowStart, allowOpen, allowClose int,
	existing []tsStringSpan,
	added []string,
	replacePlaceholder bool,
) (string, error) {
	allowIndent := tsLineIndentAt(src, allowStart)
	elemIndent := allowIndent + "  "
	// Preserve existing element indentation when editing a multi-line allow array.
	if len(existing) > 0 && strings.Contains(src[allowOpen:allowClose], "\n") {
		elemIndent = tsLineIndentAt(src, existing[0].start)
	}

	var items strings.Builder
	for _, op := range added {
		quoted, err := jsStringLiteral(op)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&items, "%s%s,\n", elemIndent, quoted)
	}

	// Replace starter placeholder cleanly (and remove the default TODO comment line above `allow:` if present).
	if replacePlaceholder {
		replaced := src[:allowOpen+1] + "\n" + items.String() + allowIndent + src[allowClose:]
		todoLine := allowIndent + "// TODO: replace with real service:operation or app:function names.\n"
		replaced = strings.Replace(replaced, todoLine, "", 1)
		return replaced, nil
	}

	// Expand single-line `allow: [...]` cleanly into multi-line format when appending new entries.
	if !strings.Contains(src[allowOpen:allowClose], "\n") {
		var all strings.Builder
		for _, sp := range existing {
			quoted, err := jsStringLiteral(sp.value)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&all, "%s%s,\n", elemIndent, quoted)
		}
		all.WriteString(items.String())
		return src[:allowOpen+1] + "\n" + all.String() + allowIndent + src[allowClose:], nil
	}

	// Multi-line array: ensure the last existing element ends with a comma before appending new lines.
	prefix := src[:allowClose]
	if len(existing) > 0 {
		lastEnd := existing[len(existing)-1].end
		tail := src[lastEnd:allowClose]
		if !strings.Contains(tail, ",") {
			prefix = src[:lastEnd] + "," + tail
		}
	}
	closeLineStart := strings.LastIndex(prefix, "\n") + 1
	return prefix[:closeLineStart] + items.String() + prefix[closeLineStart:] + src[allowClose:], nil
}

// uniqueNonEmptyStrings returns trimmed, deduplicated non-empty strings preserving first-seen order.
func uniqueNonEmptyStrings(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

// ---------------------------------------------------------------------------
// Fused App (`fused/apps/*.ts`) execute() patcher
// ---------------------------------------------------------------------------

// appExecuteBlock records the exact source coordinates of one `useFunction({ ... execute(...) { ... } })`.
type appExecuteBlock struct {
	fnName    string
	bodyOpen  int
	bodyClose int
}

// patchAppExecuteOperations inserts typed `await fused.call(...)` statements with parameters into the target
// useFunction's `execute(...)` body right before its final `return`.
func patchAppExecuteOperations(
	source []byte,
	targetPath string,
	selections []finderSelection,
	fnName string,
) ([]byte, string, []string, error) {
	if len(selections) == 0 {
		return source, "", nil, nil
	}
	src := string(source)
	block, err := findAppExecuteBlock(src, fnName)
	if err != nil {
		return nil, "", nil, err
	}

	insertPos, bodyIndent := findAppExecuteInsertionPoint(src, block.bodyOpen, block.bodyClose)
	usedVars := collectDeclaredVarNames(src[block.bodyOpen:block.bodyClose])

	var callsBuilder strings.Builder
	added := make([]string, 0, len(selections))
	for _, sel := range selections {
		varName := allocateFinderCallVarName(sel.Item, usedVars)
		usedVars[varName] = true
		callsBuilder.WriteString(renderAppExecuteCallStatement(varName, sel.Item, sel.Detail, bodyIndent))
		callsBuilder.WriteByte('\n')
		added = append(added, sel.Item.CallID)
	}

	patched := src[:insertPos] + callsBuilder.String() + src[insertPos:]

	out := []byte(patched)
	parsed, parseErr := configfile.Parse(out, targetPath)
	// Fail closed if the patched Fused App file fails TypeScript config parsing.
	if parseErr != nil {
		return nil, "", nil, fmt.Errorf("validate patched app: %w", parseErr)
	}
	if parsed.Kind != configfile.KindUnifiedApp {
		return nil, "", nil, fmt.Errorf("expected %s config in %s, got %s", configfile.KindUnifiedApp, targetPath, parsed.Kind)
	}
	return out, block.fnName, added, nil
}

// findAppExecuteBlock locates all `useFunction(...)` execute bodies and selects the exact requested function.
func findAppExecuteBlock(src, requestedFn string) (appExecuteBlock, error) {
	blocks := scanAppUseFunctionExecuteBlocks(src)
	if len(blocks) == 0 {
		return appExecuteBlock{}, errors.New("could not locate a useFunction({ execute(...) { ... } }) block")
	}
	wanted := strings.TrimSpace(requestedFn)
	if wanted != "" {
		for _, block := range blocks {
			if block.fnName == wanted {
				return block, nil
			}
		}
		return appExecuteBlock{}, fmt.Errorf("function %q not found (available: %s)", wanted, formatBlockFnNames(blocks))
	}
	// Require explicit --fn when an app defines multiple useFunction entries so callers never edit the wrong one.
	if len(blocks) > 1 {
		return appExecuteBlock{}, fmt.Errorf("app defines multiple functions (%s); pass --fn <name> to choose one", formatBlockFnNames(blocks))
	}
	return blocks[0], nil
}

// formatBlockFnNames joins discovered useFunction names for clear error messages.
func formatBlockFnNames(blocks []appExecuteBlock) string {
	names := make([]string, 0, len(blocks))
	for i, b := range blocks {
		if b.fnName != "" {
			names = append(names, b.fnName)
		} else {
			names = append(names, fmt.Sprintf("#%d", i+1))
		}
	}
	return strings.Join(names, ", ")
}

// scanAppUseFunctionExecuteBlocks scans source for `const <name> = useFunction({ ... execute(...) { ... } })` blocks.
func scanAppUseFunctionExecuteBlocks(src string) []appExecuteBlock {
	var blocks []appExecuteBlock
	lastConstName := ""
	for pos := 0; pos < len(src); {
		ch := src[pos]
		if ch == '/' && pos+1 < len(src) && (src[pos+1] == '/' || src[pos+1] == '*') {
			pos = tsSkipComment(src, pos)
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			pos = tsSkipQuoted(src, pos)
			continue
		}
		if isTSIdentStart(ch) {
			ident, next := tsReadIdentifier(src, pos)
			// Capture `const <fnName> =` immediately preceding `useFunction(...)`.
			if ident == "const" || ident == "let" || ident == "var" {
				namePos := tsSkipTrivia(src, next)
				if name, afterName := tsReadIdentifier(src, namePos); name != "" {
					eqPos := tsSkipTrivia(src, afterName)
					if eqPos < len(src) && src[eqPos] == '=' {
						lastConstName = name
					}
				}
			} else if ident == "useFunction" {
				openParen := tsSkipTrivia(src, next)
				if openParen < len(src) && src[openParen] == '(' {
					closeParen := tsFindMatchingDelimiter(src, openParen)
					objOpen := tsSkipTrivia(src, openParen+1)
					if closeParen > openParen && objOpen < closeParen && src[objOpen] == '{' {
						objClose := tsFindMatchingDelimiter(src, objOpen)
						if objClose > objOpen && objClose < closeParen {
							if blk, ok := findExecuteMethodInObject(src, objOpen, objClose, lastConstName); ok {
								blocks = append(blocks, blk)
							}
							lastConstName = ""
							pos = closeParen + 1
							continue
						}
					}
				}
			}
			pos = next
			continue
		}
		pos++
	}
	return blocks
}

// findExecuteMethodInObject locates `async execute(...) { ... }` or `execute: async (...) => { ... }` inside a useFunction object.
func findExecuteMethodInObject(src string, objOpen, objClose int, fnName string) (appExecuteBlock, bool) {
	depth := 0
	for pos := objOpen + 1; pos < objClose; {
		pos = tsSkipTrivia(src, pos)
		if pos >= objClose {
			break
		}
		ch := src[pos]
		if ch == '"' || ch == '\'' || ch == '`' {
			pos = tsSkipQuoted(src, pos)
			continue
		}
		if ch == '{' || ch == '[' || ch == '(' {
			depth++
			pos++
			continue
		}
		if ch == '}' || ch == ']' || ch == ')' {
			depth--
			pos++
			continue
		}
		if depth == 0 && isTSIdentStart(ch) {
			ident, next := tsReadIdentifier(src, pos)
			if ident == "execute" {
				if blk, ok := parseExecuteAfterName(src, next, objClose, fnName); ok {
					return blk, true
				}
			}
			pos = next
			continue
		}
		pos++
	}
	return appExecuteBlock{}, false
}

// parseExecuteAfterName parses either method shorthand `execute(...) { ... }` or property `execute: async (...) => { ... }`.
func parseExecuteAfterName(src string, afterName, limit int, fnName string) (appExecuteBlock, bool) {
	pos := tsSkipTrivia(src, afterName)
	if pos >= limit {
		return appExecuteBlock{}, false
	}
	// Property form: `execute: async (...) => { ... }` or `execute: async function(...) { ... }`.
	if src[pos] == ':' {
		pos = tsSkipTrivia(src, pos+1)
		if ident, next := tsReadIdentifier(src, pos); ident == "async" {
			pos = tsSkipTrivia(src, next)
		}
		if ident, next := tsReadIdentifier(src, pos); ident == "function" {
			pos = tsSkipTrivia(src, next)
		}
	}
	if pos >= limit || src[pos] != '(' {
		return appExecuteBlock{}, false
	}
	paramsOpen := pos
	paramsClose := tsFindMatchingDelimiter(src, paramsOpen)
	if paramsClose < 0 || paramsClose >= limit {
		return appExecuteBlock{}, false
	}
	// Advance past optional TypeScript return type annotation or `=>` until the opening `{` of the function body.
	bodyOpen := findExecuteBodyBrace(src, paramsClose+1, limit)
	if bodyOpen < 0 {
		return appExecuteBlock{}, false
	}
	bodyClose := tsFindMatchingDelimiter(src, bodyOpen)
	if bodyClose < 0 || bodyClose >= limit {
		return appExecuteBlock{}, false
	}
	return appExecuteBlock{
		fnName:    fnName,
		bodyOpen:  bodyOpen,
		bodyClose: bodyClose,
	}, true
}

// findExecuteBodyBrace scans from after `)` past optional `: ReturnType` or `=>` to the body's opening `{`.
func findExecuteBodyBrace(src string, start, limit int) int {
	depth := 0
	for pos := start; pos < limit; {
		pos = tsSkipTrivia(src, pos)
		if pos >= limit {
			return -1
		}
		ch := src[pos]
		if ch == '"' || ch == '\'' || ch == '`' {
			pos = tsSkipQuoted(src, pos)
			continue
		}
		if ch == '(' || ch == '[' || ch == '<' {
			depth++
			pos++
			continue
		}
		if ch == ')' || ch == ']' || ch == '>' {
			// Skip `=>` arrow token without treating `>` as a closing generic angle bracket.
			if ch == '>' && pos > start && src[pos-1] == '=' {
				pos++
				continue
			}
			if depth > 0 {
				depth--
			}
			pos++
			continue
		}
		if ch == '{' && depth == 0 {
			return pos
		}
		pos++
	}
	return -1
}

// findAppExecuteInsertionPoint locates the line start of the last depth-0 `return` inside execute's body,
// falling back to the closing `}` line when no top-level return exists.
func findAppExecuteInsertionPoint(src string, bodyOpen, bodyClose int) (int, string) {
	depth := 0
	lastReturnPos := -1
	for pos := bodyOpen + 1; pos < bodyClose; {
		ch := src[pos]
		if ch == '/' && pos+1 < len(src) && (src[pos+1] == '/' || src[pos+1] == '*') {
			pos = tsSkipComment(src, pos)
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			pos = tsSkipQuoted(src, pos)
			continue
		}
		if ch == '{' || ch == '(' || ch == '[' {
			depth++
			pos++
			continue
		}
		if ch == '}' || ch == ')' || ch == ']' {
			depth--
			pos++
			continue
		}
		if depth == 0 && isTSIdentStart(ch) {
			ident, next := tsReadIdentifier(src, pos)
			if ident == "return" {
				lastReturnPos = pos
			}
			pos = next
			continue
		}
		pos++
	}

	if lastReturnPos >= 0 {
		lineStart := strings.LastIndex(src[:lastReturnPos], "\n") + 1
		return lineStart, tsLineIndentAt(src, lastReturnPos)
	}
	closeLineStart := strings.LastIndex(src[:bodyClose], "\n") + 1
	return closeLineStart, tsLineIndentAt(src, bodyClose) + "  "
}

// collectDeclaredVarNames collects top-level `const`/`let`/`var` names already declared inside execute's body.
func collectDeclaredVarNames(body string) map[string]bool {
	used := make(map[string]bool)
	for pos := 0; pos < len(body); {
		ch := body[pos]
		if ch == '/' && pos+1 < len(body) && (body[pos+1] == '/' || body[pos+1] == '*') {
			pos = tsSkipComment(body, pos)
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			pos = tsSkipQuoted(body, pos)
			continue
		}
		if isTSIdentStart(ch) {
			ident, next := tsReadIdentifier(body, pos)
			if ident == "const" || ident == "let" || ident == "var" {
				namePos := tsSkipTrivia(body, next)
				if name, _ := tsReadIdentifier(body, namePos); name != "" {
					used[name] = true
				}
			}
			pos = next
			continue
		}
		pos++
	}
	return used
}

// allocateFinderCallVarName derives a readable camelCase variable name from an operation name without colliding with used.
func allocateFinderCallVarName(item finderResultItem, used map[string]bool) string {
	rawName := item.Integration.Name
	if item.AppEntry != nil {
		rawName = item.AppEntry.Name
	}
	base := toCamelCaseTSIdent(rawName)
	if !used[base] {
		return base
	}
	for suffix := 2; ; suffix++ {
		candidate := fmt.Sprintf("%s%d", base, suffix)
		if !used[candidate] {
			return candidate
		}
	}
}

// toCamelCaseTSIdent converts an operation name (PascalCase, snake_case, kebab-case) into a safe camelCase variable name.
func toCamelCaseTSIdent(raw string) string {
	var b strings.Builder
	upperNext := false
	for _, r := range raw {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			upperNext = b.Len() > 0
			continue
		}
		if b.Len() == 0 {
			// Prefix leading digits so the emitted variable name is always a valid JS identifier.
			if unicode.IsDigit(r) {
				b.WriteString("op")
				b.WriteRune(r)
				continue
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		if upperNext {
			b.WriteRune(unicode.ToUpper(r))
			upperNext = false
			continue
		}
		b.WriteRune(r)
	}
	name := b.String()
	// Fall back to `result` for empty names or reserved JS keywords.
	if name == "" || isJSReservedWord(name) {
		return "result"
	}
	return name
}

// isJSReservedWord reports whether ident cannot be used as a plain `const` variable name in TypeScript.
func isJSReservedWord(ident string) bool {
	switch ident {
	case "break", "case", "catch", "class", "const", "continue", "debugger", "default", "delete",
		"do", "else", "enum", "export", "extends", "false", "finally", "for", "function", "if",
		"import", "in", "instanceof", "new", "null", "return", "super", "switch", "this", "throw",
		"true", "try", "typeof", "var", "void", "while", "with", "yield", "let", "await", "input", "fused":
		return true
	default:
		return false
	}
}

// renderAppExecuteCallStatement formats one concise `const <var> = await fused.call("<id>", ...);` statement
// with required parameters prefilled; optional parameters and response shapes are provided via fused/generated/index.d.ts.
func renderAppExecuteCallStatement(varName string, item finderResultItem, detail *cliapi.ServiceOperationDetail, indent string) string {
	quotedCallID, err := jsStringLiteral(item.CallID)
	// Fall back to Go quoting only if JSON encoding fails unexpectedly.
	if err != nil {
		quotedCallID = fmt.Sprintf("%q", item.CallID)
	}
	reqParams, optParams := extractFinderItemParams(item, detail)

	// Prefill only required parameters; optional parameters and response types auto-load in the IDE via fused/generated/index.d.ts.
	if len(reqParams) > 0 {
		var b strings.Builder
		propIndent := indent + "  "
		fmt.Fprintf(&b, "%sconst %s = await fused.call(%s, {\n", indent, varName, quotedCallID)
		for _, param := range reqParams {
			fmt.Fprintf(&b, "%s%s: %s,\n", propIndent, formatFinderTSKey(param.Name), snippetPlaceholderForType(param.Type))
		}
		fmt.Fprintf(&b, "%s});", indent)
		return b.String()
	}

	// Omit the empty object argument when the operation explicitly declares zero inputs.
	if len(optParams) == 0 && ((detail != nil && item.AppEntry == nil) || (item.AppEntry != nil && item.AppEntry.InputOptional != nil && *item.AppEntry.InputOptional)) {
		return fmt.Sprintf("%sconst %s = await fused.call(%s);", indent, varName, quotedCallID)
	}
	return fmt.Sprintf("%sconst %s = await fused.call(%s, {});", indent, varName, quotedCallID)
}

// applyFinderSelectionsToFile patches the resolved Grant or App file atomically and prints a concise summary.
func applyFinderSelectionsToFile(target finderWriteTarget, selections []finderSelection) (string, error) {
	raw, err := os.ReadFile(target.path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", target.path, err)
	}

	if target.kind == finderWriteGrant {
		callIDs := make([]string, 0, len(selections))
		for _, sel := range selections {
			callIDs = append(callIDs, sel.Item.CallID)
		}
		patched, added, skipped, err := patchGrantAllowOperations(raw, target.path, callIDs)
		if err != nil {
			return "", err
		}
		// Skip disk write when every selected operation is already present in allow: [...].
		if len(added) == 0 || bytes.Equal(raw, patched) {
			return fmt.Sprintf("No changes needed in %s (already allowed: %s).", target.path, strings.Join(skipped, ", ")), nil
		}
		validator := func(candidate []byte) error {
			return validateGrantScaffold(candidate, target.path)
		}
		if err := atomicWriteFile(target.path, patched, 0o644, validator); err != nil {
			return "", err
		}
		msg := fmt.Sprintf("Added %d operation(s) to %s: %s", len(added), target.path, strings.Join(added, ", "))
		if len(skipped) > 0 {
			msg += fmt.Sprintf(" (already present: %s)", strings.Join(skipped, ", "))
		}
		return msg, nil
	}

	patched, fnName, added, err := patchAppExecuteOperations(raw, target.path, selections, target.fnName)
	if err != nil {
		return "", err
	}
	validator := func(candidate []byte) error {
		parsed, parseErr := configfile.Parse(candidate, target.path)
		if parseErr != nil {
			return parseErr
		}
		if parsed.Kind != configfile.KindUnifiedApp {
			return fmt.Errorf("expected %s config in %s, got %s", configfile.KindUnifiedApp, target.path, parsed.Kind)
		}
		return nil
	}
	if err := atomicWriteFile(target.path, patched, 0o644, validator); err != nil {
		return "", err
	}
	fnLabel := ""
	if fnName != "" {
		fnLabel = fmt.Sprintf(" (%s)", fnName)
	}
	return fmt.Sprintf("Inserted %d call(s) into %s%s: %s", len(added), target.path, fnLabel, strings.Join(added, ", ")), nil
}
