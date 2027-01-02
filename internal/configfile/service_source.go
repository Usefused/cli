package configfile

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

const (
	maxServiceSourceBytes   = 256 * 1024
	maxServiceSlugLength    = 128
	maxServiceVersionLength = 128

	// OperationSurfaceMCP identifies the secondary MCP operation namespace (`<service>/mcp:<operation>`).
	OperationSurfaceMCP = "mcp"
	// OperationSurfaceA2A identifies the secondary A2A operation namespace (`<service>/a2a:<action>`).
	OperationSurfaceA2A = "a2a"
)

var (
	plainServiceSlugPattern  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,126}[a-z0-9])?$`)
	scopedServiceSlugPattern = regexp.MustCompile(`^@[a-z0-9](?:[a-z0-9_-]{0,61}[a-z0-9])?/[a-z0-9](?:[a-z0-9._-]{0,61}[a-z0-9])?$`)
)

// IsValidOperationSurface reports whether surface names one of Fused's closed-set secondary operation surfaces ("mcp" or "a2a").
func IsValidOperationSurface(surface string) bool {
	return surface == OperationSurfaceMCP || surface == OperationSurfaceA2A
}

// FormatOperationTarget reconstructs the canonical operation target from a base service slug and optional surface ("mcp" or "a2a").
func FormatOperationTarget(baseTarget, surface string) string {
	// Primary API contracts and Capability Apps omit a secondary surface segment.
	if surface == "" {
		return baseTarget
	}
	return baseTarget + "/" + surface
}

// StripOperationSurfaceSuffix strips an optional trailing `/mcp` or `/a2a` secondary surface qualifier
// from a plain or `@<provider>/<slug>` target without requiring full slug validity (useful for finder prefix filtering).
func StripOperationSurfaceSuffix(target string) (baseTarget, surface string, hasSurface bool) {
	trimmed := strings.TrimSpace(target)
	lower := strings.ToLower(trimmed)
	// Strip closed-set `/mcp` or `/a2a` suffixes while preserving plain and `@provider/slug` base prefixes.
	for _, surf := range []string{OperationSurfaceMCP, OperationSurfaceA2A} {
		suffix := "/" + surf
		if strings.HasSuffix(lower, suffix) && len(lower) > len(suffix) {
			base := trimmed[:len(trimmed)-len(suffix)]
			// Require a concrete slug after `@provider/` so `@acme/mcp` (a service named "mcp") is never misparsed as a surface.
			if !strings.HasPrefix(base, "@") || strings.Contains(base[1:], "/") {
				return base, surf, true
			}
		}
	}
	return trimmed, "", false
}

// SplitOperationTarget parses `<slug>`, `<slug>/mcp`, `<slug>/a2a`, `@<provider>/<slug>`,
// `@<provider>/<slug>/mcp`, or `@<provider>/<slug>/a2a` into its canonical lowercase base target
// and optional closed-set secondary surface, failing closed on inline version pins or unknown surfaces.
func SplitOperationTarget(target string) (baseTarget, surface string, hasSurface, ok bool) {
	base, surf, hasSurf := StripOperationSurfaceSuffix(strings.ToLower(strings.TrimSpace(target)))
	// ValidServiceSlug admits only plain `<slug>` or `@<provider>/<slug>` (rejecting inline `@version`, extra slashes, unknown surfaces, and `..`).
	if !ValidServiceSlug(base) {
		return "", "", false, false
	}
	return base, surf, hasSurf, true
}

// ValidServiceSlug reports whether slug satisfies Fused's canonical lowercase service slug grammar (plain or @scope/name).
func ValidServiceSlug(slug string) bool {
	// Reject empty or oversized service slugs before running pattern checks.
	if len(slug) == 0 || len(slug) > maxServiceSlugLength {
		return false
	}
	// Reject path traversal segments inside dotted service slugs.
	if slug == "." || slug == ".." || strings.Contains(slug, "..") {
		return false
	}
	// Admit either scoped `@org/service` or plain lowercase service slugs.
	if strings.HasPrefix(slug, "@") {
		return scopedServiceSlugPattern.MatchString(slug)
	}
	return plainServiceSlugPattern.MatchString(slug)
}

// isValidServiceVersion reports whether version is a non-empty, bounded label free of whitespace or control runes.
func isValidServiceVersion(version string) bool {
	// Reject empty or overlength service version labels.
	if len(version) == 0 || len(version) > maxServiceVersionLength {
		return false
	}
	for _, r := range version {
		// Reject spaces and control runes that could corrupt version selectors or headers.
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// parseEngineServiceRef splits `<slug>`, `<slug>@<version>`, `@scope/<name>`, or `@scope/<name>@<version>` for `from: { engine: ... }`.
func parseEngineServiceRef(raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	// Reject empty or whitespace-padded Engine service references fail-closed.
	if trimmed == "" || trimmed != raw {
		return "", "", fmt.Errorf("invalid engine service reference %q", raw)
	}
	searchStart := 0
	// Scoped `@org/name[@version]` places the optional version delimiter after the scope slash.
	if strings.HasPrefix(trimmed, "@") {
		slashIdx := strings.IndexByte(trimmed, '/')
		// Require a slash separating non-empty scope and service name segments.
		if slashIdx <= 1 || slashIdx >= len(trimmed)-1 {
			return "", "", fmt.Errorf("invalid scoped engine service reference %q", raw)
		}
		searchStart = slashIdx + 1
	}
	slug, version := trimmed, ""
	// Split optional `@<version>` suffix appearing after the base service name segment.
	if atOffset := strings.IndexByte(trimmed[searchStart:], '@'); atOffset >= 0 {
		splitAt := searchStart + atOffset
		slug, version = trimmed[:splitAt], trimmed[splitAt+1:]
		// Reject trailing `@` with a missing version label.
		if version == "" {
			return "", "", fmt.Errorf("engine service reference %q has empty version after '@'", raw)
		}
		// Reject extra `@` separators inside the version suffix.
		if strings.Contains(version, "@") {
			return "", "", fmt.Errorf("invalid engine service version %q in %q", version, raw)
		}
	}
	// Validate the target base slug against Fused's canonical lowercase service slug grammar.
	if !ValidServiceSlug(slug) {
		return "", "", fmt.Errorf("invalid engine service slug %q in %q", slug, raw)
	}
	// Validate any explicit version pin so whitespace or control characters never reach Engine plans.
	if version != "" && !isValidServiceVersion(version) {
		return "", "", fmt.Errorf("invalid engine service version %q in %q", version, raw)
	}
	return slug, version, nil
}

// ParseServiceModuleDecl statically parses and validates one standalone `.ts` service module (`export default service("<slug>", { ... })`).
func ParseServiceModuleDecl(data []byte, sourcePath string) (ServiceSourceDecl, error) {
	// Reject empty service modules fail-closed before scanning TypeScript syntax.
	if len(strings.TrimSpace(string(data))) == 0 {
		return ServiceSourceDecl{}, fmt.Errorf("Service source %s must not be empty", sourcePath)
	}
	// Bound local source allocation to match Engine's 256 KiB module cap.
	if len(data) > maxServiceSourceBytes {
		return ServiceSourceDecl{}, fmt.Errorf("Service source %s exceeds maximum size of %d bytes", sourcePath, maxServiceSourceBytes)
	}
	raw := string(data)
	stripped, codeOnly, err := scanTypeScript(raw)
	// Reject unterminated comments, strings, or template expressions before inspecting declarations.
	if err != nil {
		return ServiceSourceDecl{}, fmt.Errorf("failed to scan Service source %s: %w", sourcePath, err)
	}
	decl := extractSingleExportDefaultServiceDecl(raw, stripped, codeOnly, sourcePath)
	// Run full declaration validation so Parse and service sync enforce identical fail-closed invariants.
	if err := ValidateServiceSourceDecl(decl); err != nil {
		return ServiceSourceDecl{}, fmt.Errorf("invalid Service declaration in %s: %w", sourcePath, err)
	}
	return decl, nil
}

// parseServiceSource lowers a standalone `.ts` service module (`fused/services/*.ts`) into a KindWorkspace (type: services) config.
func parseServiceSource(data []byte, sourcePath string) (*ParsedConfig, error) {
	decl, err := ParseServiceModuleDecl(data, sourcePath)
	// Reject malformed, removed-API, or invalid declarations fail-closed before lowering into workspace intent.
	if err != nil {
		return nil, err
	}

	targetSlug := decl.EffectiveSlug()
	targetVersions := resolveLoweredServiceVersions(decl)
	execPolicy, err := resolveLoweredServiceExecutionPolicy(decl)
	// Reject conflicting after() vs executionPolicy.afterHooks declarations before building workspace config.
	if err != nil {
		return nil, err
	}
	deprecations, err := resolveLoweredServiceDeprecations(decl)
	// Reject conflicting deprecation service_id bindings before building workspace config.
	if err != nil {
		return nil, err
	}

	wsSvc := WorkspaceService{
		ServiceID:       decl.ServiceID,
		OwnerTeam:       decl.OwnerTeam,
		Public:          decl.Public,
		Versions:        targetVersions,
		ExecutionPolicy: execPolicy,
	}

	hash := sha256.Sum256(data)
	// Attach spec-backed service declarations so plan/apply can run spec import automatically without a separate sync command.
	var serviceSources []ServiceSourceDecl
	if !decl.IsEngineExtension() {
		decl.SourceFile = filepath.ToSlash(sourcePath)
		serviceSources = []ServiceSourceDecl{decl}
	}
	parsed := &ParsedConfig{
		Kind:           KindWorkspace,
		Path:           sourcePath,
		ConfigKey:      "workspace",
		SourceHash:     fmt.Sprintf("sha256:%x", hash),
		ServiceSources: serviceSources,
		Workspace: &WorkspaceConfig{
			BaseConfig: BaseConfig{
				APIVersion: APIVersionV1,
				Type:       KindServices,
			},
			Services: map[string]WorkspaceService{
				targetSlug: wsSvc,
			},
			Deprecations: deprecations,
		},
	}
	// Run shared workspace semantic validation so every TypeScript service module obeys Engine's invariants.
	if err := validateConfig(parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

// resolveLoweredServiceVersions builds WorkspaceService.Versions from decl.Versions, decl.EngineTargetVersion, or decl.Version,
// attaching any service-level connectionProfiles onto versions that omit per-version profiles.
func resolveLoweredServiceVersions(decl ServiceSourceDecl) []WorkspaceServiceVersion {
	var out []WorkspaceServiceVersion
	// Prefer explicit multi-version declarations, falling back to single-version pins or nil (latest).
	if len(decl.Versions) > 0 {
		out = make([]WorkspaceServiceVersion, len(decl.Versions))
		copy(out, decl.Versions)
	} else if decl.EngineTargetVersion != "" {
		out = []WorkspaceServiceVersion{{Version: decl.EngineTargetVersion}}
	} else if decl.Version != "" {
		out = []WorkspaceServiceVersion{{Version: decl.Version}}
	}
	// Apply top-level connectionProfiles as defaults for versions that did not override connectionProfiles locally.
	if len(decl.ConnectionProfiles) > 0 {
		for i := range out {
			// Per-version connectionProfiles override service-level defaults cleanly.
			if len(out[i].ConnectionProfiles) == 0 {
				out[i].ConnectionProfiles = decl.ConnectionProfiles
			}
		}
	}
	return out
}

// resolveLoweredServiceExecutionPolicy merges decl.ExecutionPolicy and decl.AfterHooks into one ExecutionPolicy pointer.
func resolveLoweredServiceExecutionPolicy(decl ServiceSourceDecl) (*ExecutionPolicy, error) {
	// Combine explicit executionPolicy and top-level after() hooks without mutating decl.
	if decl.ExecutionPolicy != nil {
		epCopy := *decl.ExecutionPolicy
		// Reject competing after() and executionPolicy.afterHooks declarations so evaluation order stays unambiguous.
		if len(epCopy.AfterHooks) > 0 && len(decl.AfterHooks) > 0 {
			return nil, fmt.Errorf("service %q cannot declare both after() and executionPolicy.afterHooks", decl.Name)
		}
		// Attach top-level after() hooks onto the copied execution policy when declared.
		if len(decl.AfterHooks) > 0 {
			epCopy.AfterHooks = append([]AfterHookPolicy(nil), decl.AfterHooks...)
		}
		return &epCopy, nil
	}
	// Emit execution_policy only when workspace-local after hooks were declared so empty policies are never synthesized.
	if len(decl.AfterHooks) > 0 {
		return &ExecutionPolicy{
			AfterHooks: append([]AfterHookPolicy(nil), decl.AfterHooks...),
		}, nil
	}
	return nil, nil
}

// resolveLoweredServiceDeprecations inherits decl.ServiceID onto deprecations and folds optional replacement hints into reason.
func resolveLoweredServiceDeprecations(decl ServiceSourceDecl) ([]WorkspaceDeprecationDirective, error) {
	// Omit deprecations slice entirely when none were declared on this service module.
	if len(decl.Deprecations) == 0 {
		return nil, nil
	}
	out := make([]WorkspaceDeprecationDirective, 0, len(decl.Deprecations))
	for _, rawDep := range decl.Deprecations {
		dep := rawDep
		// Inherit the enclosing service's immutable serviceId when omitted on an individual deprecation entry.
		if dep.ServiceID == "" {
			dep.ServiceID = decl.ServiceID
		} else if decl.ServiceID != "" && dep.ServiceID != decl.ServiceID {
			// Reject deprecations targeting a different serviceId than the enclosing service module.
			return nil, fmt.Errorf("service %q deprecation serviceId %q conflicts with service serviceId %q", decl.Name, dep.ServiceID, decl.ServiceID)
		}
		// Fold optional TypeScript replacement guidance into Reason when Reason was omitted so Engine preserves it safely.
		if strings.TrimSpace(dep.Reason) == "" && strings.TrimSpace(dep.Replacement) != "" {
			dep.Reason = "Replaced by " + strings.TrimSpace(dep.Replacement)
		}
		out = append(out, dep)
	}
	return out, nil
}
