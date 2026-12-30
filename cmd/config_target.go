package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Usefused/cli/internal/configfile"
)

// configTargetScope identifies which declarative resource surface owns config discovery and shorthand resolution.
type configTargetScope string

const (
	configScopeService configTargetScope = "service"
	configScopeApp     configTargetScope = "app"
	configScopeGrant   configTargetScope = "grant"
)

// resolveScopedConfigTarget resolves an optional positional name/path or --file flag for one resource scope.
// Passing both a positional argument and --file, or naming a missing/ambiguous target, fails closed.
func resolveScopedConfigTarget(scope configTargetScope, args []string, flagFile string) (string, error) {
	trimmedFlag := strings.TrimSpace(flagFile)
	// Positional argument targeting takes precedence only when --file is not simultaneously supplied.
	if len(args) > 0 {
		rawArg := strings.TrimSpace(args[0])
		// Reject whitespace-only positional arguments instead of silently falling back to full discovery.
		if rawArg == "" {
			return "", fmt.Errorf("%s target name or path cannot be empty", scope)
		}
		// Refuse competing target selectors so callers never wonder which file was planned or applied.
		if trimmedFlag != "" {
			return "", fmt.Errorf("cannot specify both positional target %q and --file %q", rawArg, trimmedFlag)
		}
		return resolveTargetPathForScope(scope, rawArg)
	}
	// Resolve explicit --file values through the same scoped path and shorthand rules.
	if trimmedFlag != "" {
		return resolveTargetPathForScope(scope, trimmedFlag)
	}
	// Empty target triggers scoped directory discovery for the command's resource family.
	return "", nil
}

// resolveTargetPathForScope resolves an exact file path or scope-specific short name (for example "acme-billing")
// without ever falling back to whole-directory discovery on a miss.
func resolveTargetPathForScope(scope configTargetScope, raw string) (string, error) {
	// Reject legacy YAML config paths immediately with actionable TypeScript guidance.
	if configfile.IsYAMLConfigPath(raw) {
		return "", fmt.Errorf("%s", configfile.YAMLNotSupportedMessage)
	}
	// Honor exact existing paths relative to the current working directory first.
	if info, err := os.Stat(raw); err == nil {
		// Reject directories explicitly so callers pass a config name or file path.
		if info.IsDir() {
			return "", fmt.Errorf("%s target %q is a directory; pass a config name or file path", scope, raw)
		}
		return raw, nil
	}
	// Absolute paths and parent-escaping paths cannot expand into conventional project subdirectories.
	if filepath.IsAbs(raw) || hasParentPathSegment(raw) {
		return "", fmt.Errorf("%s config %q not found", scope, raw)
	}

	// Probe conventional directories relative to cwd first so output paths stay short and readable.
	matches := findScopedTargetMatches("", scope, raw)
	// When invoked inside nested `fused/` directories, also check relative to the resolved project root.
	if len(matches) == 0 {
		matches = findProjectRootScopedTargetMatches(scope, raw)
	}
	// Report missing targets clearly with the conventional directories searched for this resource scope.
	if len(matches) == 0 {
		return "", fmt.Errorf("%s config %q not found (%s)", scope, raw, scopeSearchHint(scope))
	}
	// Refuse ambiguous short names (for example both .ts and .yaml present) so callers choose explicitly.
	if len(matches) > 1 {
		return "", fmt.Errorf("ambiguous %s target %q matches multiple files (%s); pass the exact file path", scope, raw, strings.Join(matches, ", "))
	}
	return matches[0], nil
}

// findProjectRootScopedTargetMatches probes the resolved project root when the caller runs from inside fused/.
func findProjectRootScopedTargetMatches(scope configTargetScope, raw string) []string {
	absCwd, err := filepath.Abs(".")
	// Skip project-root fallback if cwd cannot be determined.
	if err != nil {
		return nil
	}
	projectRoot, err := configfile.ResolveProjectRoot(absCwd)
	// Skip fallback when already at project root or root resolution fails.
	if err != nil || projectRoot == absCwd {
		return nil
	}
	// First check raw directly relative to project root (for example `fused/services/acme.ts` from inside `fused/`).
	direct := filepath.Join(projectRoot, raw)
	if info, statErr := os.Stat(direct); statErr == nil && !info.IsDir() {
		return []string{displayResolvedTargetPath(absCwd, direct)}
	}
	rawMatches := findScopedTargetMatches(projectRoot, scope, raw)
	display := make([]string, 0, len(rawMatches))
	for _, match := range rawMatches {
		display = append(display, displayResolvedTargetPath(absCwd, match))
	}
	return display
}

// displayResolvedTargetPath formats an absolute match relative to absCwd when concise, falling back to match.
func displayResolvedTargetPath(absCwd, absMatch string) string {
	rel, err := filepath.Rel(absCwd, absMatch)
	// Keep relative paths readable for terminal output when rel computes cleanly.
	if err == nil && rel != "" {
		return rel
	}
	return absMatch
}

// findScopedTargetMatches checks all conventional candidate paths for scope and deduplicates identical files.
func findScopedTargetMatches(baseRoot string, scope configTargetScope, raw string) []string {
	candidates := scopedTargetCandidates(baseRoot, scope, raw)
	matches := make([]string, 0, len(candidates))
	matchedInfos := make([]os.FileInfo, 0, len(candidates))
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		// Ignore missing paths and directories while keeping regular config files.
		if err != nil || info.IsDir() {
			continue
		}
		// Deduplicate files that resolve to the same inode (important on case-insensitive filesystems).
		if sameFileAlreadyRecorded(matchedInfos, info) {
			continue
		}
		matchedInfos = append(matchedInfos, info)
		matches = append(matches, candidate)
	}
	return matches
}

// sameFileAlreadyRecorded reports whether candidate matches any previously recorded FileInfo via os.SameFile.
func sameFileAlreadyRecorded(existing []os.FileInfo, candidate os.FileInfo) bool {
	for _, info := range existing {
		// Rely on OS inode identity so case-insensitive collisions do not look like distinct ambiguous files.
		if os.SameFile(info, candidate) {
			return true
		}
	}
	return false
}

// scopedTargetCandidates builds the ordered conventional file paths searched for one scope and target token.
func scopedTargetCandidates(baseRoot string, scope configTargetScope, raw string) []string {
	join := func(parts ...string) string {
		// Anchor to baseRoot only when probing outside cwd so cwd-relative display paths stay clean.
		if baseRoot != "" {
			return filepath.Join(append([]string{baseRoot}, parts...)...)
		}
		return filepath.Join(parts...)
	}
	names := scopedTargetNameVariants(scope, raw)
	var out []string
	seen := make(map[string]struct{})
	add := func(candidate string) {
		clean := filepath.Clean(candidate)
		// Avoid redundant stat calls for duplicate generated paths.
		if _, exists := seen[clean]; exists {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}

	// Map each declarative resource scope exclusively to its own conventional TypeScript directory.
	switch scope {
	case configScopeService:
		for _, name := range names {
			addTSCandidates(add, join, []string{"fused", "services"}, name)
		}
	case configScopeApp:
		for _, name := range names {
			addTSCandidates(add, join, []string{"fused", "apps"}, name)
		}
	case configScopeGrant:
		for _, name := range names {
			addTSCandidates(add, join, []string{"fused", "grants"}, name)
		}
	}
	return out
}

// scopedTargetNameVariants returns the raw target plus sanitized filename stems for scoped service slugs (e.g. @acme/billing).
func scopedTargetNameVariants(scope configTargetScope, raw string) []string {
	variants := []string{raw}
	// Scoped service slugs such as "@acme/billing" may live at "@acme-billing.ts" or "acme-billing.ts".
	if scope == configScopeService {
		if safe := safeConfigFileName(raw); safe != "" && safe != raw {
			variants = append(variants, safe)
		}
		if trimmed := safeConfigFileName(strings.TrimPrefix(raw, "@")); trimmed != "" && trimmed != raw {
			variants = append(variants, trimmed)
		}
	}
	return variants
}

// addTSCandidates appends .ts candidate paths under dirParts for an exact filename or bare stem.
func addTSCandidates(add func(string), join func(...string) string, dirParts []string, name string) {
	lower := strings.ToLower(name)
	// Honor explicit .ts suffixes without double-appending .ts.
	if strings.HasSuffix(lower, ".ts") {
		add(join(append(append([]string{}, dirParts...), name)...))
		return
	}
	add(join(append(append([]string{}, dirParts...), name+".ts")...))
}

// hasParentPathSegment reports whether raw contains a ".." path segment that would escape a base directory.
func hasParentPathSegment(raw string) bool {
	cleaned := filepath.ToSlash(filepath.Clean(raw))
	// Reject leading or interior parent-directory traversal tokens.
	return cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") || strings.HasSuffix(cleaned, "/..")
}

// scopeSearchHint returns the conventional TypeScript directories checked for a missing target in scope.
func scopeSearchHint(scope configTargetScope) string {
	// Keep not-found diagnostics specific to the owning resource command.
	switch scope {
	case configScopeService:
		return "checked fused/services/"
	case configScopeApp:
		return "checked fused/apps/"
	case configScopeGrant:
		return "checked fused/grants/"
	default:
		return "checked conventional Fused TypeScript directories"
	}
}

// loadConfigRunForScope dispatches target loading to the exact configfile loader for scope.
func loadConfigRunForScope(scope configTargetScope, targetFile string) (*configfile.Run, error) {
	// Keep each resource surface strictly isolated to its own config loader and discovery roots.
	switch scope {
	case configScopeService:
		return configfile.LoadServiceRun(targetFile)
	case configScopeApp:
		return configfile.LoadAppRun(targetFile)
	case configScopeGrant:
		return configfile.LoadGrantRun(targetFile)
	default:
		return configfile.LoadRun(targetFile)
	}
}

// scopeDisplayLabel returns the human-readable resource name used in empty-run diagnostics.
func scopeDisplayLabel(scope configTargetScope, filter configKindFilter) string {
	// Report "service" rather than "workspace" when a service-scoped command finds zero service files.
	if scope == configScopeService {
		return "service"
	}
	return configFilterName(filter)
}
