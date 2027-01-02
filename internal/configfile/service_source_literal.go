package configfile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxStaticTSLiteralDepth bounds nested object/array recursion when scanning static TS literals.
	maxStaticTSLiteralDepth = 32
	// maxDiscoveredServiceFiles caps the number of fused/services/*.ts files scanned by service sync.
	maxDiscoveredServiceFiles = 128
	// ServiceSourceKindEngine marks a service declaration extending an existing Engine/Registry service via `from: { engine: "<slug>[@<ver>]" }`.
	ServiceSourceKindEngine = "engine"
)

// errFileExceedsMaxBytes marks a bounded file read that exceeded its caller-provided byte cap.
var errFileExceedsMaxBytes = errors.New("file exceeds maximum allowed size")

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

// ServiceSourceSurface is one protocol + location pair attached onto a service(...) primary contract.
type ServiceSourceSurface struct {
	Kind     string `json:"kind"`
	Location string `json:"location"`
}

// ServiceSourceFile carries one project-relative TypeScript service module for static declaration extraction.
type ServiceSourceFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// ServiceSourceDecl captures a statically extracted `export default service("<slug>", { ... })` declaration for service sync and validation.
type ServiceSourceDecl struct {
	Name                string                          `json:"name"`
	ServiceID           string                          `json:"service_id,omitempty"`
	Version             string                          `json:"version,omitempty"`
	Versions            []WorkspaceServiceVersion       `json:"versions,omitempty"`
	FromKind            string                          `json:"from_kind"`
	Location            string                          `json:"location"`
	ExplicitFrom        bool                            `json:"-"`
	EngineTargetSlug    string                          `json:"engine_target_slug,omitempty"`
	EngineTargetVersion string                          `json:"engine_target_version,omitempty"`
	Attach              []ServiceSourceSurface          `json:"attach,omitempty"`
	Discovery           *ServiceSourceDiscovery         `json:"discovery,omitempty"`
	Headers             map[string]string               `json:"headers,omitempty"`
	HasHeaders          bool                            `json:"has_headers,omitempty"`
	HasAuth             bool                            `json:"has_auth,omitempty"`
	RawAuthSpec         string                          `json:"-"`
	HasSecurity         bool                            `json:"has_security,omitempty"`
	RawSecuritySpec     string                          `json:"-"`
	HasCache            bool                            `json:"has_cache,omitempty"`
	RawCacheSpec        string                          `json:"-"`
	OwnerTeam           *string                         `json:"owner_team,omitempty"`
	Public              *bool                           `json:"public,omitempty"`
	ExecutionPolicy     *ExecutionPolicy                `json:"execution_policy,omitempty"`
	ConnectionProfiles  []map[string]interface{}        `json:"connection_profiles,omitempty"`
	Deprecations        []WorkspaceDeprecationDirective `json:"deprecations,omitempty"`
	AfterHooks          []AfterHookPolicy               `json:"after_hooks,omitempty"`
	SourceFile          string                          `json:"source_file"`
	ParseError          string                          `json:"-"`
}

// IsEngineExtension reports whether this service declaration targets an already-registered Engine service via `from: { engine: ... }` or omitted `from`.
func (d ServiceSourceDecl) IsEngineExtension() bool {
	return d.FromKind == ServiceSourceKindEngine
}

// EffectiveSlug returns the target Registry/workspace service key lowered onto WorkspaceConfig.Services.
func (d ServiceSourceDecl) EffectiveSlug() string {
	// Engine extensions lower onto EngineTargetSlug (which defaults to Name when from is omitted).
	if d.IsEngineExtension() && strings.TrimSpace(d.EngineTargetSlug) != "" {
		return d.EngineTargetSlug
	}
	return d.Name
}

// supportedServiceSourceKinds lists every admitted spec import protocol for service(...) declarations.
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

// attachableServiceSourceKinds lists additive surfaces Registry can attach onto an endpoint contract version.
var attachableServiceSourceKinds = map[string]bool{
	"a2a": true,
	"mcp": true,
}

// protectedAndSmugglingHeaders blocks transport framing and credential-smuggling header names in static overlays.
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
	// importBindingsPattern extracts named import lists to honor aliased @fused/services or @fused/runtime imports.
	importBindingsPattern = regexp.MustCompile(`(?s)\bimport\s*\{([^}]*)\}\s*from\s*["']([^"']+)["']`)
)

// supportedAuthBuilders lists the closed set of compile-time `auth.<scheme>(...)` builders and whether an options object is required.
var supportedAuthBuilders = map[string]bool{
	"bearer": false,
	"basic":  false,
	"mtls":   false,
	"apiKey": true,
	"oauth2": true,
	"oidc":   true,
}

// oidcEndpointFieldAliases lists the accepted discovery or issuer URL option names on `auth.oidc(...)`.
var oidcEndpointFieldAliases = []string{
	"openIdConnectUrl",
	"open_id_connect_url",
	"discoveryUrl",
	"discovery_url",
	"url",
	"issuerUrl",
	"issuer_url",
}

// serviceModuleImports tracks value import bindings resolved from `@fused/services` (and `@fused/runtime` for `service`).
type serviceModuleImports struct {
	serviceIdents   map[string]bool
	authIdents      map[string]bool
	rateLimitIdents map[string]bool
	retryIdents     map[string]bool
	paginateIdents  map[string]bool
	namespaceIdents map[string]bool
}

// multiSurfacePrimaryError describes the rule requiring one primary endpoint contract for multi-surface from objects.
const multiSurfacePrimaryError = "service multi-surface from requires exactly one endpoint contract (openapi, swagger2, graphql, googleDiscovery, postman, or asyncapi) plus a2a and/or mcp attachments"

// IsSupportedServiceSourceKind reports whether kind is an admitted service spec import protocol.
func IsSupportedServiceSourceKind(kind string) bool {
	return supportedServiceSourceKinds[kind]
}

// IsHTTPURL reports whether raw begins with an HTTP or HTTPS scheme, ignoring leading/trailing whitespace and case.
func IsHTTPURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// IsWindowsAbsPath reports whether p starts with a Windows drive prefix such as `C:\` or `C:/`.
func IsWindowsAbsPath(p string) bool {
	// Require an ASCII drive letter followed by ':' and a slash or backslash separator.
	if len(p) < 3 {
		return false
	}
	drive := p[0]
	isLetter := (drive >= 'a' && drive <= 'z') || (drive >= 'A' && drive <= 'Z')
	return isLetter && p[1] == ':' && (p[2] == '/' || p[2] == '\\')
}

// isInnerFusedSourceDir reports whether fusedDir is a project's inner `fused/` source directory
// rather than an independent repository root named `fused`.
func isInnerFusedSourceDir(fusedDir string) bool {
	// Never step across a Git repository or worktree boundary when the repository itself is named `fused`.
	if _, err := os.Lstat(filepath.Join(fusedDir, ".git")); err == nil {
		return false
	}
	// Never treat a directory hosting its own nested `fused/` subdirectory as an inner source folder.
	if info, err := os.Stat(filepath.Join(fusedDir, "fused")); err == nil && info.IsDir() {
		return false
	}
	return true
}

// ResolveProjectRoot normalizes dir to an absolute project root, stepping up automatically when
// invoked from inside `<repo>/fused`, `<repo>/fused/apps`, or `<repo>/fused/services` without crossing `.git`.
func ResolveProjectRoot(dir string) (string, error) {
	absDir, err := filepath.Abs(dir)
	// Absolute normalization ensures sibling directory probes and path comparisons stay anchored.
	if err != nil {
		return "", fmt.Errorf("resolve project root %q: %w", dir, err)
	}
	base := filepath.Base(absDir)
	// Step up one level when invoked from `<repo>/fused`.
	if base == "fused" && isInnerFusedSourceDir(absDir) {
		return filepath.Dir(absDir), nil
	}
	// Step up two levels when invoked from `<repo>/fused/apps` or `<repo>/fused/services`.
	if (base == "apps" || base == "services") && filepath.Base(filepath.Dir(absDir)) == "fused" {
		fusedDir := filepath.Dir(absDir)
		// Respect the same `.git` and nested `fused/` boundary guards before stepping above `fused/`.
		if isInnerFusedSourceDir(fusedDir) {
			return filepath.Dir(fusedDir), nil
		}
	}
	return absDir, nil
}

// CheckNonSymlinkDir verifies that dir, when present, is a real non-symlink directory.
// It returns (false, nil) when dir does not exist so callers can treat optional directories as empty.
func CheckNonSymlinkDir(dir, label string) (bool, error) {
	info, err := os.Lstat(dir)
	// Absent directories are valid for optional project roots.
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	// Stat failures other than absence must fail closed instead of treating the directory as empty.
	if err != nil {
		return false, fmt.Errorf("inspect %s %s: %w", label, dir, err)
	}
	// Reject symlinked directories so traversal never escapes the intended workspace root.
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%s %q must not be a symlink", label, dir)
	}
	// Reject non-directory paths before joining nested files underneath them.
	if !info.IsDir() {
		return false, fmt.Errorf("%s %q must be a directory", label, dir)
	}
	return true, nil
}

// ValidatedRelPathWithinRoot verifies rel is a clean, non-escaping relative POSIX path inside root
// with zero symlink ancestor or leaf components.
func ValidatedRelPathWithinRoot(root, rel string) (string, error) {
	// Reject empty strings, non-UTF-8 sequences, and embedded NUL bytes immediately.
	if strings.TrimSpace(rel) == "" || !utf8.ValidString(rel) || strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("invalid empty, non-UTF-8, or NUL-containing relative path %q", rel)
	}
	// Reject backslashes so Windows separators cannot smuggle traversal segments past POSIX cleaning.
	if strings.Contains(rel, "\\") {
		return "", fmt.Errorf("relative path %q must use POSIX '/' separators", rel)
	}
	// Reject absolute POSIX and drive-letter paths outright.
	if strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) || IsWindowsAbsPath(rel) {
		return "", fmt.Errorf("path %q must be relative to root %q", rel, root)
	}
	// Reject any raw upward traversal segment even when cleaning would stay inside root.
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", fmt.Errorf("path %q escapes root %q", rel, root)
		}
	}
	cleaned := path.Clean(rel)
	// Reject root references and any cleaned escaping or absolute path.
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("path %q escapes root %q", rel, root)
	}
	absRoot, err := filepath.Abs(root)
	// Normalize root before checking relative containment and walking child segments.
	if err != nil {
		return "", fmt.Errorf("resolve root %q: %w", root, err)
	}
	cleanRoot := filepath.Clean(absRoot)
	absTarget := filepath.Join(cleanRoot, filepath.FromSlash(cleaned))
	joinedRel, err := filepath.Rel(cleanRoot, absTarget)
	// Double-check containment after OS-native joining.
	if err != nil || joinedRel == "." || joinedRel == ".." || strings.HasPrefix(joinedRel, ".."+string(filepath.Separator)) || filepath.IsAbs(joinedRel) {
		return "", fmt.Errorf("path %q escapes root %q", rel, root)
	}
	parts := strings.Split(cleaned, "/")
	current := cleanRoot
	for idx, part := range parts {
		current = filepath.Join(current, part)
		info, lstatErr := os.Lstat(current)
		// Missing components stop traversal cleanly because no symlink can exist below them.
		if errors.Is(lstatErr, os.ErrNotExist) {
			break
		}
		// Any other inspection error fails closed instead of assuming containment.
		if lstatErr != nil {
			return "", fmt.Errorf("inspect %q: %w", current, lstatErr)
		}
		// Reject symlinks anywhere along the path from root to leaf, including dangling symlinks.
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("symlink %q is not allowed inside a Fused project", path.Join(parts[:idx+1]...))
		}
		// Existing intermediate ancestors must be directories rather than regular files or devices.
		if idx < len(parts)-1 && !info.IsDir() {
			return "", fmt.Errorf("path ancestor %q is not a directory", path.Join(parts[:idx+1]...))
		}
	}
	return cleaned, nil
}

// ReadRegularFileBounded verifies filePath is a regular non-symlink file and reads at most maxBytes bytes.
func ReadRegularFileBounded(filePath string, maxBytes int64) ([]byte, os.FileInfo, error) {
	// A negative budget indicates an exhausted cap and must reject before opening any file.
	if maxBytes < 0 {
		return nil, nil, errFileExceedsMaxBytes
	}
	info, err := os.Lstat(filePath)
	// Missing or unreadable paths abort without opening them.
	if err != nil {
		return nil, nil, err
	}
	// Reject symlinks and special files before reading to avoid leaking host devices or escaping root.
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%q must be a regular non-symlink file", filePath)
	}
	f, err := os.Open(filePath)
	// Propagate open failures directly.
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	openedInfo, err := f.Stat()
	// Propagate fstat failures before trusting the open file descriptor.
	if err != nil {
		return nil, nil, err
	}
	// Re-verify the opened descriptor matches the Lstat inode and remains a regular file to narrow TOCTOU races.
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		return nil, nil, fmt.Errorf("%q changed during inspection or is not a regular file", filePath)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	// Surface I/O errors directly.
	if err != nil {
		return nil, nil, err
	}
	// Exceeding maxBytes signals an oversized file without buffering its full contents.
	if int64(len(data)) > maxBytes {
		return nil, nil, fmt.Errorf("%w (%d bytes)", errFileExceedsMaxBytes, maxBytes)
	}
	return data, info, nil
}

// DiscoverServiceSourceFiles reads all non-symlink `fused/services/*.ts` files (excluding `.d.ts`) under rootDir.
func DiscoverServiceSourceFiles(rootDir string) ([]ServiceSourceFile, error) {
	absRoot, err := ResolveProjectRoot(rootDir)
	// Anchor discovery to the normalized project root so running inside fused/ works identically.
	if err != nil {
		return nil, err
	}
	fusedOK, err := CheckNonSymlinkDir(filepath.Join(absRoot, "fused"), "project directory")
	// Reject symlinked fused/ directories and return empty cleanly when fused/ does not exist.
	if err != nil || !fusedOK {
		return nil, err
	}
	servicesDir := filepath.Join(absRoot, "fused", "services")
	servicesOK, err := CheckNonSymlinkDir(servicesDir, "services directory")
	// Reject symlinked fused/services/ directories and return empty cleanly when absent.
	if err != nil || !servicesOK {
		return nil, err
	}
	entries, err := os.ReadDir(servicesDir)
	// Surface unreadable services directory errors fail-closed.
	if err != nil {
		return nil, fmt.Errorf("read directory %q: %w", servicesDir, err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var files []ServiceSourceFile
	seenLower := make(map[string]string)
	for _, entry := range entries {
		name := entry.Name()
		// Ignore subdirectories, declaration stubs (.d.ts), and non-TypeScript files.
		if entry.IsDir() || !strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".d.ts") {
			continue
		}
		// Bound discovered file count to keep local scans deterministic and memory-safe.
		if len(files) >= maxDiscoveredServiceFiles {
			return nil, fmt.Errorf("fused/services exceeds maximum of %d TypeScript files", maxDiscoveredServiceFiles)
		}
		relPath := path.Join("fused", "services", name)
		// Reject case-colliding filenames so behavior is identical on case-sensitive and case-insensitive disks.
		lower := strings.ToLower(relPath)
		if prev, dup := seenLower[lower]; dup && prev != relPath {
			return nil, fmt.Errorf("case-colliding service source paths: %q and %q", prev, relPath)
		}
		seenLower[lower] = relPath
		absPath := filepath.Join(servicesDir, name)
		data, _, err := ReadRegularFileBounded(absPath, maxServiceSourceBytes)
		// Symlinks, special files, and oversized TypeScript modules fail closed.
		if err != nil {
			return nil, fmt.Errorf("read service module %s: %w", relPath, err)
		}
		files = append(files, ServiceSourceFile{Path: relPath, Content: string(data)})
	}
	return files, nil
}

// ValidateServiceSourceHeaders enforces RFC 9110 syntax, protected/smuggling bans, inline-secret bans,
// and rejects dynamic ${bucket.*} / ${resource.*} templates on static service headers.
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
		// Reject dynamic ${bucket.*} or ${resource.*} templates because static service headers accept literals only.
		if strings.Contains(val, "${") {
			return fmt.Errorf("service headers must be static string literals (header %q); dynamic ${...} templates are not allowed", name)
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

// ValidateServiceSourceDecl checks one extracted service(...) declaration for parse, slug, version, protocol/engine, header, ownerTeam, and hook errors.
func ValidateServiceSourceDecl(decl ServiceSourceDecl) error {
	// Surface static AST/literal extraction errors captured from the declaring TypeScript file first.
	if decl.ParseError != "" {
		return errors.New(decl.ParseError)
	}
	// Require a non-empty static slug before checking canonical slug grammar.
	if strings.TrimSpace(decl.Name) == "" {
		return errors.New("service(...) requires a non-empty static slug")
	}
	// Enforce Fused's canonical lowercase service slug pattern for Registry/workspace identity.
	if !ValidServiceSlug(decl.Name) {
		return fmt.Errorf("invalid Service slug %q: must be a lowercase service slug (for example acme-billing)", decl.Name)
	}
	// Validate optional immutable serviceId against whitespace-free bounded ID rules.
	if decl.ServiceID != "" && !isValidOpaqueServiceID(decl.ServiceID) {
		return fmt.Errorf("invalid Service serviceId %q: must be a non-empty identifier without whitespace", decl.ServiceID)
	}
	// Validate optional explicit version pin against Fused's bounded whitespace-free label rules.
	if decl.Version != "" && !isValidServiceVersion(decl.Version) {
		return fmt.Errorf("invalid Service version %q: must be a non-empty version without whitespace (max %d chars)", decl.Version, maxServiceVersionLength)
	}
	// Reject competing singular `version` and array `versions` options fail-closed.
	if decl.Version != "" && len(decl.Versions) > 0 {
		return errors.New(`service(...) cannot specify both "version" and "versions"`)
	}
	// Validate `from: { engine: "<slug>[@<version>]" }` (or omitted `from`) extensions separately from spec imports.
	if decl.FromKind == ServiceSourceKindEngine {
		slug, ver, err := parseEngineServiceRef(decl.Location)
		// Require a valid Engine target reference even for directly constructed Go declarations.
		if err != nil {
			return err
		}
		// Reject inconsistent pre-populated target slug when callers construct ServiceSourceDecl directly.
		if decl.EngineTargetSlug != "" && decl.EngineTargetSlug != slug {
			return fmt.Errorf("conflicting engine_target_slug %q and from.engine target %q", decl.EngineTargetSlug, slug)
		}
		// Reject inconsistent pre-populated target version when callers construct ServiceSourceDecl directly.
		if decl.EngineTargetVersion != "" && decl.EngineTargetVersion != ver {
			return fmt.Errorf("conflicting engine_target_version %q and from.engine version %q", decl.EngineTargetVersion, ver)
		}
		// Reject conflicting top-level `version` and `from.engine` `@<version>` pins fail-closed.
		if decl.Version != "" && ver != "" && decl.Version != ver {
			return fmt.Errorf("conflicting version %q and from.engine version %q", decl.Version, ver)
		}
		// Reject combining an inline `from.engine` `@<version>` pin with a `versions` array fail-closed.
		if ver != "" && len(decl.Versions) > 0 {
			return errors.New(`service(...) cannot combine from.engine @version with "versions"`)
		}
		// Multi-surface attachments apply only to spec contract imports, never Engine extensions.
		if len(decl.Attach) > 0 {
			return errors.New("from.engine cannot include multi-surface attachments")
		}
		// Auth/security schemas belong to spec imports, never Engine extensions.
		if decl.HasAuth || decl.HasSecurity || strings.TrimSpace(decl.RawAuthSpec) != "" || strings.TrimSpace(decl.RawSecuritySpec) != "" {
			return errors.New("auth/security cannot be used with from.engine")
		}
	} else {
		// Enforce the closed set of supported source import protocols.
		if !IsSupportedServiceSourceKind(decl.FromKind) {
			return fmt.Errorf("unsupported service protocol %q", decl.FromKind)
		}
		// Require a concrete file path or remote URL location on every spec import source.
		if strings.TrimSpace(decl.Location) == "" {
			return errors.New("service(...) requires a non-empty from location")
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
					return fmt.Errorf("service attachment %q requires an a2a or mcp protocol with a non-empty location", surface.Kind)
				}
			}
		}
		// Security requirement tuples cannot reference scheme names when auth was omitted.
		if decl.HasSecurity && (!decl.HasAuth || strings.TrimSpace(decl.RawAuthSpec) == "") {
			return errors.New("service security requires an auth declaration")
		}
	}
	// Validate optional owning team slug against Fused's canonical team slug pattern; explicit "" clears an existing team lock on Engine.
	if decl.OwnerTeam != nil && *decl.OwnerTeam != "" && !ValidTeamSlug(*decl.OwnerTeam) {
		return fmt.Errorf("invalid Service ownerTeam %q: must match ^[a-z0-9]+(?:-[a-z0-9]+)*$ (max %d chars)", *decl.OwnerTeam, maxTeamSlugLength)
	}
	// Reject competing top-level `after()` and `executionPolicy.afterHooks` so execution order stays unambiguous.
	if decl.ExecutionPolicy != nil && len(decl.ExecutionPolicy.AfterHooks) > 0 && len(decl.AfterHooks) > 0 {
		return errors.New(`service(...) cannot declare both "after()" and "executionPolicy.afterHooks"`)
	}
	// Validate static headers even when ServiceSourceDecl was constructed directly in tests.
	if decl.HasHeaders || len(decl.Headers) > 0 {
		// Propagate RFC/smuggling/secret/template violations immediately.
		if err := ValidateServiceSourceHeaders(decl.Headers); err != nil {
			return err
		}
	}
	// Validate optional authenticated URL discovery secret reference even when ServiceSourceDecl was constructed directly.
	if decl.Discovery != nil {
		// Reject missing/empty secret names, raw inline credentials, or invalid HTTP header tokens fail-closed.
		if err := ValidateServiceSourceDiscovery(decl.Discovery); err != nil {
			return err
		}
	}
	// Validate any declared after hooks through the shared workspace after-hook validator.
	if len(decl.AfterHooks) > 0 {
		// Propagate JSONPath, service ref, or failure-mode errors immediately.
		if err := validateWorkspaceAfterHooks(decl.AfterHooks); err != nil {
			return err
		}
	}
	// Validate service-level connectionProfiles early when declared directly on the service options object.
	if len(decl.ConnectionProfiles) > 0 {
		// Top-level connectionProfiles attach onto declared versions and require at least one version target.
		if decl.Version == "" && decl.EngineTargetVersion == "" && len(decl.Versions) == 0 {
			return errors.New(`option "connectionProfiles" requires "version" or "versions" to bind profiles onto a service version`)
		}
		// Enforce shared connection profile invariants (reset exclusivity, oauth2_flow) locally.
		if err := validateWorkspaceConnectionProfiles(decl.Name, decl.ConnectionProfiles); err != nil {
			return err
		}
	}
	return nil
}

// ValidateServiceSourceDecls validates all extracted service(...) declarations in deterministic order.
func ValidateServiceSourceDecls(decls []ServiceSourceDecl) error {
	for _, decl := range decls {
		// Prefix any failure with the service name and file when available for actionable diagnostics.
		if err := ValidateServiceSourceDecl(decl); err != nil {
			// Include the service slug whenever static extraction succeeded far enough to read it.
			if strings.TrimSpace(decl.Name) != "" {
				return fmt.Errorf("service %q (%s): %w", decl.Name, decl.SourceFile, err)
			}
			return fmt.Errorf("service (%s): %w", decl.SourceFile, err)
		}
	}
	return nil
}

// ExtractAndValidateServiceSources extracts all `export default service(...)` declarations across files and validates them fail-closed.
func ExtractAndValidateServiceSources(files []ServiceSourceFile) ([]ServiceSourceDecl, error) {
	sources := ExtractServiceSourceDecls(files)
	// Reject malformed, dynamic, removed-API, conflicting, or templated-header service declarations immediately.
	if err := ValidateServiceSourceDecls(sources); err != nil {
		return nil, err
	}
	return sources, nil
}

// ExtractServiceSourceDecls statically scans TypeScript service files for single `export default service(...)` declarations and detects conflicts.
func ExtractServiceSourceDecls(files []ServiceSourceFile) []ServiceSourceDecl {
	var sources []ServiceSourceDecl
	seenSourceFingerprint := make(map[string]string)

	for _, f := range files {
		// Reject empty service modules fail-closed rather than silently skipping them.
		if len(strings.TrimSpace(f.Content)) == 0 {
			sources = append(sources, ServiceSourceDecl{
				SourceFile: f.Path,
				ParseError: "Service source must not be empty",
			})
			continue
		}
		stripped, codeOnly, err := scanTypeScript(f.Content)
		// Preserve scanner failures explicitly so downstream validation fails closed instead of skipping broken files.
		if err != nil {
			sources = append(sources, ServiceSourceDecl{
				SourceFile: f.Path,
				ParseError: fmt.Sprintf("failed to scan TypeScript source: %v", err),
			})
			continue
		}
		for _, decl := range extractFileServiceSourceDecls(f.Content, stripped, codeOnly, f.Path) {
			// Retain invalid declarations verbatim so downstream validation surfaces their exact ParseError.
			if decl.ParseError != "" {
				sources = append(sources, decl)
				continue
			}
			fingerprint := serviceSourceFingerprint(decl)
			// Flag conflicting definitions under the same name instead of silently dropping the second declaration.
			if prev, exists := seenSourceFingerprint[decl.Name]; exists {
				if prev != fingerprint {
					decl.ParseError = fmt.Sprintf("conflicting service definition for %q", decl.Name)
					sources = append(sources, decl)
				}
				continue
			}
			seenSourceFingerprint[decl.Name] = fingerprint
			sources = append(sources, decl)
		}
	}

	sort.Slice(sources, func(i, j int) bool {
		// Sort primarily by service slug, breaking ties deterministically by declaring file path.
		if sources[i].Name != sources[j].Name {
			return sources[i].Name < sources[j].Name
		}
		return sources[i].SourceFile < sources[j].SourceFile
	})
	return sources
}

// extractFileServiceSourceDecls extracts the single `export default service(...)` declaration from one TypeScript file.
func extractFileServiceSourceDecls(rawSource, stripped, codeOnly, filePath string) []ServiceSourceDecl {
	return []ServiceSourceDecl{extractSingleExportDefaultServiceDecl(rawSource, stripped, codeOnly, filePath)}
}

// extractSingleExportDefaultServiceDecl rejects removed APIs fail-closed and parses the single `export default service("<slug>", { ... })` call.
func extractSingleExportDefaultServiceDecl(_, stripped, codeOnly, filePath string) ServiceSourceDecl {
	// Reject removed `defineServiceSource(...)` and `useService(...)` calls anywhere in real code before parsing.
	if forbiddenErr := findForbiddenServiceAPICall(stripped, codeOnly); forbiddenErr != "" {
		return ServiceSourceDecl{
			SourceFile: filePath,
			ParseError: forbiddenErr,
		}
	}
	// Resolve value bindings for `service`, `auth` (including aliases), and namespace imports from `@fused/services`.
	imports := resolveServiceModuleImports(stripped, codeOnly)
	openParen, err := findExportDefaultServiceCallOpenParen(codeOnly, imports)
	// Require strictly one `export default service(...)` declaration per service module.
	if err != nil {
		return ServiceSourceDecl{
			SourceFile: filePath,
			ParseError: err.Error(),
		}
	}
	closeParen := matchingParenEnd(stripped, openParen)
	// Record unterminated call expressions explicitly so parsing and sync fail closed.
	if closeParen <= openParen {
		return ServiceSourceDecl{
			SourceFile: filePath,
			ParseError: "unterminated export default service(...) call",
		}
	}
	rawArgs := stripped[openParen+1 : closeParen]
	return parseServiceCallDecl(rawArgs, filePath, imports)
}

// findForbiddenServiceAPICall detects removed `defineServiceSource(...)` or `useService(...)` invocations in masked code.
func findForbiddenServiceAPICall(stripped, codeOnly string) string {
	defineCallees := resolveNamedImportCallees(stripped, "defineServiceSource")
	// Reject any direct or aliased call to removed `defineServiceSource(...)` with migration guidance.
	if hasIdentifierCall(codeOnly, defineCallees) {
		return `defineServiceSource(...) has been removed; declare services with export default service("<slug>", { from: ... })`
	}
	useCallees := resolveNamedImportCallees(stripped, "useService")
	// Reject any direct or aliased call to removed `useService(...)` with migration guidance.
	if hasIdentifierCall(codeOnly, useCallees) {
		return `useService(...) has been removed; extend an existing service with export default service("<slug>", { from: { engine: "<target>" } })`
	}
	return ""
}

// hasIdentifierCall reports whether codeOnly contains an identifier-bounded standalone function call matching callees.
func hasIdentifierCall(codeOnly string, callees map[string]bool) bool {
	n := len(codeOnly)
	for i := 0; i < n; i++ {
		// Skip non-identifier punctuation and masked comment/string spaces.
		if !isJSIdentStart(codeOnly[i]) {
			continue
		}
		// Avoid matching suffixes inside a longer identifier token.
		if i > 0 && isJSIdentPart(codeOnly[i-1]) {
			continue
		}
		start := i
		end := i + 1
		for end < n && isJSIdentPart(codeOnly[end]) {
			end++
		}
		ident := codeOnly[start:end]
		i = end - 1
		// Ignore unrelated identifiers not present in callees.
		if !callees[ident] {
			continue
		}
		// Ignore member calls (`obj.fn(...)`) and local function definitions (`function fn(...)`).
		if isPropertyAccessAt(codeOnly, start) || isPrecededByKeywordAt(codeOnly, start, "function") {
			continue
		}
		pos := skipSpaces(codeOnly, end)
		// Skip optional TypeScript generic type arguments (`fn<T>(...)`) before checking for '('.
		if pos < n && codeOnly[pos] == '<' {
			afterGeneric, okGeneric := skipBalancedTypeArgs(codeOnly, pos)
			// Only advance past well-formed generic parameter lists so `<` comparisons never swallow code.
			if okGeneric {
				pos = skipSpaces(codeOnly, afterGeneric)
			}
		}
		// Presence of '(' confirms a real call expression rather than an import or type reference.
		if pos < n && codeOnly[pos] == '(' {
			return true
		}
	}
	return false
}

// resolveNamedImportCallees returns exportedName plus any local aliases imported from `@fused/services` or `@fused/runtime`.
func resolveNamedImportCallees(strippedSource, exportedName string) map[string]bool {
	callees := map[string]bool{exportedName: true}
	for _, m := range importBindingsPattern.FindAllStringSubmatch(strippedSource, -1) {
		// Only honor named imports originating from Fused's service or runtime authoring modules.
		if len(m) < 3 || (m[2] != "@fused/services" && m[2] != "@fused/runtime") {
			continue
		}
		for _, part := range strings.Split(m[1], ",") {
			trimmed := strings.TrimSpace(part)
			// Skip empty trailing comma segments and type-only specifiers that cannot be called at runtime.
			if trimmed == "" || strings.HasPrefix(trimmed, "type ") {
				continue
			}
			fields := strings.Fields(trimmed)
			// Match `<exportedName> as <alias>` while ignoring unrelated bindings.
			if len(fields) == 3 && fields[0] == exportedName && fields[1] == "as" && fields[2] != "" {
				callees[fields[2]] = true
			}
		}
	}
	return callees
}

// resolveServiceModuleImports scans real code (ignoring comments and masked string literals) for value imports from `@fused/services`.
func resolveServiceModuleImports(stripped, codeOnly string) serviceModuleImports {
	imports := serviceModuleImports{
		serviceIdents:   map[string]bool{"service": true},
		authIdents:      make(map[string]bool),
		rateLimitIdents: make(map[string]bool),
		retryIdents:     make(map[string]bool),
		paginateIdents:  make(map[string]bool),
		namespaceIdents: make(map[string]bool),
	}
	n := len(codeOnly)
	for i := 0; i < n; i++ {
		// Ensure `import` begins on a standalone identifier boundary and not on a property access like `obj.import`.
		if i > 0 && isJSIdentPart(codeOnly[i-1]) {
			continue
		}
		if isPropertyAccessAt(codeOnly, i) {
			continue
		}
		afterImport, ok := consumeKeyword(codeOnly, i, "import")
		// Advance only when a real `import` keyword starts at i.
		if !ok {
			continue
		}
		nextIdx := parseOneServiceModuleImport(stripped, codeOnly, afterImport, &imports)
		// Advance the scan cursor past any consumed import tokens while avoiding backward jumps.
		if nextIdx > i {
			i = nextIdx - 1
		}
	}
	return imports
}

// parseOneServiceModuleImport inspects one `import ... from "..."` statement and records value bindings onto imports.
func parseOneServiceModuleImport(stripped, codeOnly string, afterImport int, imports *serviceModuleImports) int {
	pos := skipSpaces(stripped, afterImport)
	// Ignore EOF, side-effect imports (`import "..."`), dynamic `import(...)`, `import.meta`, or `{ import: ... }`.
	if pos >= len(stripped) || stripped[pos] == '"' || stripped[pos] == '\'' || codeOnly[pos] == '(' || codeOnly[pos] == '.' || codeOnly[pos] == ':' {
		return pos
	}
	// Skip import-level `import type ...` statements because type-only imports never bind runtime builder values.
	if afterType, isType := consumeKeyword(codeOnly, pos, "type"); isType {
		nextPos := skipSpaces(codeOnly, afterType)
		// Treat `import type { ... }` / `import type * as ...` / `import type Foo from ...` as type-only, leaving `import type from ...` alone.
		if nextPos < len(codeOnly) && codeOnly[nextPos] != ',' {
			if _, isFrom := consumeKeyword(codeOnly, nextPos, "from"); !isFrom {
				return nextPos
			}
		}
	}
	// Skip an optional default binding followed by `,` (for example `import def, { auth } from "@fused/services"`).
	if isJSIdentStart(codeOnly[pos]) {
		for pos < len(codeOnly) && isJSIdentPart(codeOnly[pos]) {
			pos++
		}
		pos = skipSpaces(codeOnly, pos)
		// Default-only imports cannot bind named `auth`/`service` or `* as ns` namespace identifiers.
		if pos >= len(codeOnly) || codeOnly[pos] != ',' {
			return pos
		}
		pos = skipSpaces(codeOnly, pos+1)
	}
	// Dispatch namespace (`* as ns`) and named (`{ ... }`) import clauses.
	if pos < len(codeOnly) && codeOnly[pos] == '*' {
		return parseNamespaceImportClause(stripped, codeOnly, pos, imports)
	}
	if pos < len(codeOnly) && codeOnly[pos] == '{' {
		return parseNamedImportClause(stripped, codeOnly, pos, imports)
	}
	return pos
}

// parseNamespaceImportClause parses `* as <ident> from "<module>"` and records `@fused/services` namespace bindings.
func parseNamespaceImportClause(stripped, codeOnly string, starPos int, imports *serviceModuleImports) int {
	pos := skipSpaces(codeOnly, starPos+1)
	afterAs, okAs := consumeKeyword(codeOnly, pos, "as")
	// Malformed namespace imports without `as` cannot bind a namespace identifier.
	if !okAs {
		return pos
	}
	pos = skipSpaces(codeOnly, afterAs)
	// Require a valid JavaScript identifier after `import * as`.
	if pos >= len(codeOnly) || !isJSIdentStart(codeOnly[pos]) {
		return pos
	}
	nsStart := pos
	for pos < len(codeOnly) && isJSIdentPart(codeOnly[pos]) {
		pos++
	}
	nsIdent := codeOnly[nsStart:pos]
	moduleSpec, afterMod, okMod := parseImportFromModule(stripped, codeOnly, pos)
	// Ignore malformed clauses or imports targeting non-Fused packages.
	if !okMod {
		return pos
	}
	// Admit namespace builder access (`<ns>.auth.*` and `<ns>.service`) strictly from `@fused/services`.
	if moduleSpec == "@fused/services" {
		imports.namespaceIdents[nsIdent] = true
	}
	return afterMod
}

// parseNamedImportClause parses `{ spec1, spec2 } from "<module>"` and records non-type `auth`/`service` bindings.
func parseNamedImportClause(stripped, codeOnly string, openBrace int, imports *serviceModuleImports) int {
	closeBrace := strings.IndexByte(codeOnly[openBrace+1:], '}')
	// Ignore unterminated named import lists rather than misreading subsequent declarations.
	if closeBrace < 0 {
		return openBrace + 1
	}
	closeIdx := openBrace + 1 + closeBrace
	specList := codeOnly[openBrace+1 : closeIdx]
	moduleSpec, afterMod, okMod := parseImportFromModule(stripped, codeOnly, closeIdx+1)
	// Ignore malformed clauses or imports targeting unrelated modules.
	if !okMod {
		return closeIdx + 1
	}
	// Only `@fused/services` (and `@fused/runtime` for `service`) can supply trusted Fused authoring symbols.
	if moduleSpec != "@fused/services" && moduleSpec != "@fused/runtime" {
		return afterMod
	}
	for _, part := range strings.Split(specList, ",") {
		recordNamedImportSpecifier(part, moduleSpec, imports)
	}
	return afterMod
}

// recordNamedImportSpecifier decodes one named import item (skipping `type` specifiers) and records matching Fused bindings.
func recordNamedImportSpecifier(spec, moduleSpec string, imports *serviceModuleImports) {
	fields := strings.Fields(strings.TrimSpace(spec))
	// Skip empty trailing comma items cleanly.
	if len(fields) == 0 {
		return
	}
	// Ignore specifier-level `type` imports (`import { type auth }`) because they do not bind runtime values.
	if fields[0] == "type" && len(fields) >= 2 && fields[1] != "as" {
		return
	}
	var exported, local string
	// Support both direct `{ auth }` and aliased `{ auth as serviceAuth }` named specifiers.
	if len(fields) == 1 {
		exported, local = fields[0], fields[0]
	} else if len(fields) == 3 && fields[1] == "as" {
		exported, local = fields[0], fields[2]
	} else {
		return
	}
	// Reject non-identifier tokens defensively before adding them to binding maps.
	if !isValidJSIdent(exported) || !isValidJSIdent(local) {
		return
	}
	// Bind auth and execution-policy builders strictly from `@fused/services`; bind `service` from `@fused/services` or `@fused/runtime`.
	if moduleSpec == "@fused/services" {
		switch exported {
		case "auth":
			imports.authIdents[local] = true
		case "rateLimit":
			imports.rateLimitIdents[local] = true
		case "retry":
			imports.retryIdents[local] = true
		case "paginate":
			imports.paginateIdents[local] = true
		}
	}
	if exported == "service" {
		imports.serviceIdents[local] = true
	}
}

// parseImportFromModule consumes `from "<specifier>"` using codeOnly for `from` and stripped for the quoted module path.
func parseImportFromModule(stripped, codeOnly string, start int) (string, int, bool) {
	pos := skipSpaces(codeOnly, start)
	afterFrom, okFrom := consumeKeyword(codeOnly, pos, "from")
	// Require the `from` keyword directly preceding the module specifier string.
	if !okFrom {
		return "", start, false
	}
	// Skip spaces in stripped (not codeOnly) so we stop right on the opening quote of the module specifier.
	modPos := skipSpaces(stripped, afterFrom)
	if modPos >= len(stripped) || (stripped[modPos] != '"' && stripped[modPos] != '\'') {
		return "", afterFrom, false
	}
	p := &tsLiteralParser{src: stripped, pos: modPos}
	modSpec, err := p.parseQuotedString()
	// Fail closed on malformed or escaped-unterminated module specifier strings.
	if err != nil {
		return "", modPos, false
	}
	return modSpec, p.pos, true
}

// isValidJSIdent reports whether token is a non-empty ASCII JavaScript identifier matching Fused's static lexer rules.
func isValidJSIdent(token string) bool {
	// Reject empty tokens or tokens starting with a non-identifier byte.
	if len(token) == 0 || !isJSIdentStart(token[0]) {
		return false
	}
	for i := 1; i < len(token); i++ {
		// Reject punctuation or spaces embedded inside a purported identifier.
		if !isJSIdentPart(token[i]) {
			return false
		}
	}
	return true
}

// findExportDefaultServiceCallOpenParen locates the single `export default <callee>(` call in codeOnly and returns the index of `(`.
func findExportDefaultServiceCallOpenParen(codeOnly string, imports serviceModuleImports) (int, error) {
	foundOpenParen := -1
	for i := 0; i < len(codeOnly); i++ {
		// Match `export default <callee>(...)` or `export default <ns>.service(...)` (with optional generic type arguments).
		if openParen, ok := matchExportDefaultCalleeAt(codeOnly, i, imports); ok {
			// Multiple default exports in one service module are invalid and must fail closed.
			if foundOpenParen >= 0 {
				return 0, errors.New("multiple export default service(...) declarations found")
			}
			foundOpenParen = openParen
			i = openParen
		}
	}
	// Every service module must declare exactly one `export default service("<slug>", { from: ... })`.
	if foundOpenParen < 0 {
		return 0, errors.New(`expected export default service("<slug>", { from: ... })`)
	}
	return foundOpenParen, nil
}

// matchExportDefaultCalleeAt checks whether codeOnly[idx:] begins with `export default <callee>[<TypeArgs>](` or `<ns>.service(` and returns the index of `(`.
func matchExportDefaultCalleeAt(codeOnly string, idx int, imports serviceModuleImports) (int, bool) {
	// Ensure `export` begins on an identifier boundary so `reexport` never matches.
	if idx > 0 && isJSIdentPart(codeOnly[idx-1]) {
		return 0, false
	}
	pos, ok := consumeKeyword(codeOnly, idx, "export")
	// Require the leading `export` keyword.
	if !ok {
		return 0, false
	}
	pos = skipSpaces(codeOnly, pos)
	pos, ok = consumeKeyword(codeOnly, pos, "default")
	// Require `default` directly after `export`.
	if !ok {
		return 0, false
	}
	pos = skipSpaces(codeOnly, pos)
	// Require an identifier callee matching `service`, a resolved import alias, or an imported `@fused/services` namespace.
	if pos >= len(codeOnly) || !isJSIdentStart(codeOnly[pos]) {
		return 0, false
	}
	identStart := pos
	for pos < len(codeOnly) && isJSIdentPart(codeOnly[pos]) {
		pos++
	}
	ident := codeOnly[identStart:pos]
	matched := imports.serviceIdents[ident]
	// Also admit `<ns>.service(...)` when `<ns>` is a value namespace import from `@fused/services`.
	if !matched && imports.namespaceIdents[ident] {
		pos = skipSpaces(codeOnly, pos)
		if pos < len(codeOnly) && codeOnly[pos] == '.' {
			pos = skipSpaces(codeOnly, pos+1)
			if pos < len(codeOnly) && isJSIdentStart(codeOnly[pos]) {
				memberStart := pos
				for pos < len(codeOnly) && isJSIdentPart(codeOnly[pos]) {
					pos++
				}
				// Only `.service` is a valid default service factory on the `@fused/services` namespace.
				if codeOnly[memberStart:pos] == "service" {
					matched = true
				}
			}
		}
	}
	// Reject unrelated default exports such as `export default app(...)` or `export default grant(...)`.
	if !matched {
		return 0, false
	}
	pos = skipSpaces(codeOnly, pos)
	// Skip optional TypeScript generic type arguments before the opening call parenthesis.
	if pos < len(codeOnly) && codeOnly[pos] == '<' {
		afterGeneric, okGeneric := skipBalancedTypeArgs(codeOnly, pos)
		// Reject unterminated generic parameter lists fail-closed.
		if !okGeneric {
			return 0, false
		}
		pos = skipSpaces(codeOnly, afterGeneric)
	}
	// Require '(' directly opening the service(...) call argument list.
	if pos >= len(codeOnly) || codeOnly[pos] != '(' {
		return 0, false
	}
	return pos, true
}

// isPropertyAccessAt reports whether the identifier starting at idx is immediately preceded by `.`.
func isPropertyAccessAt(codeOnly string, idx int) bool {
	j := idx - 1
	for j >= 0 && (codeOnly[j] == ' ' || codeOnly[j] == '\t' || codeOnly[j] == '\n' || codeOnly[j] == '\r') {
		j--
	}
	return j >= 0 && codeOnly[j] == '.'
}

// isPrecededByKeywordAt reports whether the identifier starting at idx is immediately preceded by keyword.
func isPrecededByKeywordAt(codeOnly string, idx int, keyword string) bool {
	end := idx
	for end > 0 && (codeOnly[end-1] == ' ' || codeOnly[end-1] == '\t' || codeOnly[end-1] == '\n' || codeOnly[end-1] == '\r') {
		end--
	}
	start := end - len(keyword)
	// Reject when there are too few preceding bytes or when keyword is part of a longer identifier.
	if start < 0 || (start > 0 && isJSIdentPart(codeOnly[start-1])) {
		return false
	}
	return codeOnly[start:end] == keyword
}

// matchingParenEnd finds the closing ')' index matching openIdx in comment-stripped source while skipping quoted/template strings.
func matchingParenEnd(stripped string, openIdx int) int {
	// Require openIdx to point directly at '(' before counting nested parentheses.
	if openIdx < 0 || openIdx >= len(stripped) || stripped[openIdx] != '(' {
		return -1
	}
	depth := 0
	for i := openIdx; i < len(stripped); i++ {
		ch := stripped[i]
		// Skip quoted and template literals so embedded parentheses never skew call boundary detection.
		if ch == '\'' || ch == '"' || ch == '`' {
			end, closed := skipQuotedLiteralClosed([]byte(stripped), i)
			// Fail closed when an unterminated string literal prevents unambiguous parenthesis matching.
			if !closed {
				return -1
			}
			i = end - 1
			continue
		}
		// Track nested parenthesis depth until the matching outer ')' closes the call expression.
		if ch == '(' {
			depth++
		} else if ch == ')' {
			depth--
			// Return immediately upon closing the outermost call parenthesis.
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// serviceSourceFingerprint builds a canonical conflict-detection digest across all semantic service(...) fields.
func serviceSourceFingerprint(decl ServiceSourceDecl) string {
	var b strings.Builder
	b.WriteString(decl.Version)
	b.WriteByte(0)
	b.WriteString(decl.FromKind)
	b.WriteByte(0)
	// Engine targets are global Registry references, not relative filesystem paths joined against sourceFile.
	if decl.FromKind == ServiceSourceKindEngine {
		b.WriteString(strings.TrimSpace(decl.Location))
	} else {
		b.WriteString(normalizeServiceSourceLocationForFingerprint(decl.SourceFile, decl.Location))
	}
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
	b.WriteByte(0)
	// Canonicalize parsed static cache configuration so differing cache policies conflict.
	if decl.HasCache {
		b.WriteString("cache:")
		b.WriteString(canonicalStaticTSLiteralString(decl.RawCacheSpec))
	}
	b.WriteByte(0)
	// Include optional ownerTeam so differing ownership declarations conflict.
	if decl.OwnerTeam != nil {
		b.WriteString("ownerTeam:")
		b.WriteString(*decl.OwnerTeam)
	}
	b.WriteByte(0)
	// Include optional public flag so differing visibility declarations conflict.
	if decl.Public != nil {
		fmt.Fprintf(&b, "public:%t", *decl.Public)
	}
	b.WriteByte(0)
	// Include optional serviceId so differing Registry UUID bindings conflict.
	if decl.ServiceID != "" {
		b.WriteString("serviceId:")
		b.WriteString(decl.ServiceID)
	}
	b.WriteByte(0)
	// Include canonical versions JSON so differing version sets or overrides conflict.
	if len(decl.Versions) > 0 {
		if rawVersions, err := json.Marshal(decl.Versions); err == nil {
			b.WriteString("versions:")
			b.Write(rawVersions)
		}
	}
	b.WriteByte(0)
	// Include canonical executionPolicy JSON so differing transport policies conflict.
	if decl.ExecutionPolicy != nil {
		if rawPolicy, err := json.Marshal(decl.ExecutionPolicy); err == nil {
			b.WriteString("executionPolicy:")
			b.Write(rawPolicy)
		}
	}
	b.WriteByte(0)
	// Include canonical connectionProfiles JSON so differing profile bindings conflict.
	if len(decl.ConnectionProfiles) > 0 {
		if rawProfiles, err := json.Marshal(decl.ConnectionProfiles); err == nil {
			b.WriteString("connectionProfiles:")
			b.Write(rawProfiles)
		}
	}
	b.WriteByte(0)
	// Include canonical deprecations JSON so differing deprecation schedules conflict.
	if len(decl.Deprecations) > 0 {
		if rawDeps, err := json.Marshal(decl.Deprecations); err == nil {
			b.WriteString("deprecations:")
			b.Write(rawDeps)
		}
	}
	b.WriteByte(0)
	// Include canonical after hooks JSON so differing post-call policies conflict.
	if len(decl.AfterHooks) > 0 {
		if rawHooks, err := json.Marshal(decl.AfterHooks); err == nil {
			b.WriteString("after:")
			b.Write(rawHooks)
		}
	}
	b.WriteByte(0)
	// Include canonical discovery JSON so differing discovery bucket/secret/header declarations conflict.
	if decl.Discovery != nil {
		if rawDisc, err := json.Marshal(decl.Discovery); err == nil {
			b.WriteString("discovery:")
			b.Write(rawDisc)
		}
	}
	return b.String()
}

// normalizeServiceSourceLocationForFingerprint resolves non-URL relative locations against the declaring file's directory.
func normalizeServiceSourceLocationForFingerprint(sourceFile, location string) string {
	loc := strings.TrimSpace(location)
	// Remote HTTP(S) URLs and absolute/Windows-prefixed paths carry global identity and are not joined with sourceFile.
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

// writeCanonicalTSValue formats one static TS AST node (object, array, string, bool, number) into a canonical string.
func writeCanonicalTSValue(b *strings.Builder, v any) {
	switch val := v.(type) {
	case TSObject:
		// Preserve author field ordering because keyed auth maps derive default OR security order from field sequence.
		b.WriteByte('{')
		for idx, f := range val.Fields {
			// Separate adjacent properties with a single comma.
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
			// Separate adjacent elements with a single comma.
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
	case float64:
		// Format finite numbers deterministically without locale or precision drift.
		b.WriteString(strconv.FormatFloat(val, 'f', -1, 64))
	case nil:
		// Emit explicit JSON null token for static null literals.
		b.WriteString("null")
	}
}

// NormalizeServiceSourceFrom normalizes `{ engine: "<slug>[@<ver>]" }`, `{ kind, location }`, single-protocol
// `{ openapi: "..." }` shorthand, or multi-surface `{ openapi: "...", a2a: "...", mcp: "..." }` shorthand.
func NormalizeServiceSourceFrom(obj TSObject) (string, string, []ServiceSourceSurface, error) {
	// Handle `from: { engine: "<slug>[@<version>]" }` exclusively without mixing any other keys.
	if engineField, hasEngine := obj.Lookup(ServiceSourceKindEngine); hasEngine {
		// Engine extensions cannot combine `engine` with spec protocols, attachments, or kind/location fields.
		if len(obj.Fields) != 1 {
			return "", "", nil, errors.New("service from.engine cannot be combined with other from keys")
		}
		engineVal, ok := engineField.Value.(string)
		trimmedVal := strings.TrimSpace(engineVal)
		// Engine service references must be non-empty static string literals.
		if !ok || trimmedVal == "" {
			return "", "", nil, errors.New("service from.engine must be a non-empty string")
		}
		// Enforce canonical `<slug>[@<version>]` or `@scope/<name>[@<version>]` grammar immediately.
		if _, _, err := parseEngineServiceRef(engineVal); err != nil {
			return "", "", nil, err
		}
		return ServiceSourceKindEngine, trimmedVal, nil, nil
	}

	_, hasKind := obj.Lookup("kind")
	_, hasLocation := obj.Lookup("location")
	// Handle explicit { kind, location } form for spec protocols while forbidding mixed shorthand keys on the same object.
	if hasKind || hasLocation {
		// Reject partial `{ kind }` / `{ location }` objects or extra properties mixed alongside kind and location.
		if len(obj.Fields) != 2 || !hasKind || !hasLocation {
			return "", "", nil, errors.New("service from with kind/location must specify both kind and location only")
		}
		kindField, _ := obj.Lookup("kind")
		locField, _ := obj.Lookup("location")
		kindStr, kindOK := kindField.Value.(string)
		locStr, locOK := locField.Value.(string)
		// Both protocol kind and location must be non-empty static string literals.
		if !kindOK || strings.TrimSpace(kindStr) == "" {
			return "", "", nil, errors.New("service from.kind must be a non-empty string")
		}
		// Reject blank or non-string source locations on explicit `{ kind, location }` descriptors.
		if !locOK || strings.TrimSpace(locStr) == "" {
			return "", "", nil, errors.New("service from.location must be a non-empty string")
		}
		// Reject `{ kind: "engine", location: ... }` so `from: { engine: "..." }` remains the one canonical syntax.
		if kindStr == ServiceSourceKindEngine {
			return "", "", nil, errors.New(`unsupported service from.kind "engine"; use from: { engine: "<slug>[@<version>]" }`)
		}
		// Reject unrecognized source protocol identifiers loudly.
		if !IsSupportedServiceSourceKind(kindStr) {
			return "", "", nil, fmt.Errorf("unsupported service protocol %q", kindStr)
		}
		return kindStr, locStr, nil, nil
	}
	// Every shorthand key must be `engine` or a supported spec protocol such as `{ openapi: "./spec.yaml" }`.
	if len(obj.Fields) == 0 {
		return "", "", nil, errors.New("service from must specify { engine: \"...\" }, { kind, location }, or supported protocol shorthand keys")
	}
	var primaries []TSObjectField
	var attach []ServiceSourceSurface
	for _, field := range obj.Fields {
		// Unknown keys fail closed so typos never silently drop a surface.
		if !IsSupportedServiceSourceKind(field.Key) {
			return "", "", nil, errors.New("service from must specify { engine: \"...\" }, { kind, location }, or supported protocol shorthand keys")
		}
		locStr, ok := field.Value.(string)
		// Reject blank or non-string shorthand locations on every surface.
		if !ok || strings.TrimSpace(locStr) == "" {
			return "", "", nil, fmt.Errorf("service from.%s must be a non-empty string", field.Key)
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

// parseServiceCallDecl parses the raw inner argument slice of `export default service("<slug>", { ... })` without executing JS.
func parseServiceCallDecl(rawArgs, sourceFile string, imports serviceModuleImports) ServiceSourceDecl {
	decl := ServiceSourceDecl{SourceFile: sourceFile}
	args, err := splitStaticCallArgs(rawArgs)
	// Malformed argument lists fail closed instead of silently skipping the declaration.
	if err != nil {
		decl.ParseError = fmt.Sprintf("invalid service(...) call: %v", err)
		return decl
	}
	// Reject 3+ argument factory callback invocations explicitly with zero fallback.
	if len(args) > 2 {
		decl.ParseError = "service(...) accepts exactly 2 arguments (name, options); factory callbacks have been removed"
		return decl
	}
	// Require both static service slug and static options object arguments.
	if len(args) != 2 {
		decl.ParseError = `service(...) accepts exactly 2 arguments (name, options); expected export default service("<slug>", { from: ... })`
		return decl
	}
	nameVal, err := ParseStaticTSLiteral(args[0])
	// Dynamic variables or calls in the service slug break deterministic plan/sync identity.
	if err != nil {
		decl.ParseError = fmt.Sprintf("first argument to service(...) must be a static slug string literal: %v", err)
		return decl
	}
	nameStr, ok := nameVal.(string)
	// Blank or non-string first arguments cannot form a valid service slug.
	if !ok || strings.TrimSpace(nameStr) == "" {
		decl.ParseError = "first argument to service(...) must be a non-empty static slug string literal"
		return decl
	}
	decl.Name = nameStr

	// Parse the top-level service options object, admitting static literals, imported `auth.*(...)` builders, and function-only `after` hooks.
	if err := parseServiceSourceSpecObject(args[1], &decl, imports); err != nil {
		decl.ParseError = err.Error()
		return decl
	}
	return decl
}

// parseServiceSourceSpecObject parses the second argument `{ from, version?, ownerTeam?, public?, headers?, auth?, security?, cache?, after? }`
// of `service(...)`, allowing parenthesized objects and `as const` while rejecting dynamic expressions, array `after`, and unknown keys.
func parseServiceSourceSpecObject(raw string, decl *ServiceSourceDecl, imports serviceModuleImports) error {
	p := &tsLiteralParser{src: raw}
	if err := p.skipWSAndComments(); err != nil {
		return fmt.Errorf("second argument to service(...) must be a static object literal: %w", err)
	}
	// Unwrap optional balanced outer parentheses around the options object literal.
	openParens := 0
	for p.pos < len(p.src) && p.src[p.pos] == '(' {
		openParens++
		p.pos++
		if err := p.skipWSAndComments(); err != nil {
			return fmt.Errorf("second argument to service(...) must be a static object literal: %w", err)
		}
	}
	// Require a plain object literal as the second argument to service(...).
	if p.pos >= len(p.src) || p.src[p.pos] != '{' {
		return errors.New("second argument to service(...) must be a static object literal")
	}
	p.pos++ // consume '{'
	seen := make(map[string]bool)
	sawFrom := false

	for {
		if err := p.skipWSAndComments(); err != nil {
			return err
		}
		// Reject unterminated options object literals fail-closed.
		if p.pos >= len(p.src) {
			return errors.New("unterminated service(...) options object")
		}
		// Closing brace terminates empty or trailing-comma options objects.
		if p.src[p.pos] == '}' {
			p.pos++
			break
		}
		// Reject spreads and computed keys because static extraction cannot evaluate dynamic properties.
		if strings.HasPrefix(p.src[p.pos:], "...") {
			return errors.New("spread properties are not supported in service(...) options")
		}
		if p.src[p.pos] == '[' {
			return errors.New("computed property keys are not supported in service(...) options")
		}
		key, err := p.parseObjectKey()
		// Reject invalid property names fail-closed.
		if err != nil {
			return fmt.Errorf("service(...) options: %w", err)
		}
		// Reject duplicate options so later entries never silently shadow earlier declarations.
		if seen[key] {
			return fmt.Errorf("duplicate option %q in service(...) options object", key)
		}
		seen[key] = true
		if err := p.skipWSAndComments(); err != nil {
			return err
		}
		// `after` admits method shorthand `after() { ... }` in addition to `after: () => ...` and `after: function() { ... }`.
		if key == "after" {
			if err := parseServiceAfterProperty(p, decl); err != nil {
				return err
			}
		} else {
			// All other options require explicit `key: value` pairs rather than shorthand identifiers or methods.
			if p.pos >= len(p.src) || p.src[p.pos] != ':' {
				return fmt.Errorf("unsupported shorthand or malformed member %q; use static key: value pairs", key)
			}
			p.pos++ // consume ':'
			if err := p.skipWSAndComments(); err != nil {
				return err
			}
			// Parse each admitted option with its exact validator and fail closed on unknown keys.
			if err := parseOneServiceSourceSpecField(p, key, decl, &sawFrom, imports); err != nil {
				return err
			}
		}
		if err := p.skipWSAndComments(); err != nil {
			return err
		}
		// Consume separator comma or close the options object cleanly.
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == '}' {
			p.pos++
			break
		}
		return fmt.Errorf("expected ',' or '}' after option %q in service(...) options", key)
	}
	// Consume matching closing parentheses and optional trailing `as const` narrowing assertions.
	for i := 0; i < openParens; i++ {
		if err := p.skipWSAndComments(); err != nil {
			return err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return errors.New("expected closing ')' in service(...) options")
		}
		p.pos++
	}
	if err := p.consumeOptionalAsConst(); err != nil {
		return err
	}
	if err := p.skipWSAndComments(); err != nil {
		return err
	}
	// Reject trailing operators or expressions after the options object literal.
	if p.pos < len(p.src) {
		return fmt.Errorf("unexpected trailing syntax %q in service(...) options", truncateSnippet(p.src[p.pos:]))
	}
	// Omitting `from` defaults to an Engine-backed service referencing the top-level service slug.
	if !sawFrom {
		decl.FromKind = ServiceSourceKindEngine
		decl.Location = decl.Name
		decl.EngineTargetSlug = decl.Name
		decl.ExplicitFrom = false
	} else {
		decl.ExplicitFrom = true
	}
	// Reject competing singular `version` and array `versions` declarations fail-closed.
	if decl.Version != "" && len(decl.Versions) > 0 {
		return errors.New(`service(...) cannot specify both "version" and "versions"`)
	}
	// Enforce Engine-extension invariants across version and auth/security fields.
	if decl.FromKind == ServiceSourceKindEngine {
		// Reject conflicting top-level `version` and `from.engine` `@<version>` pins fail-closed.
		if decl.Version != "" && decl.EngineTargetVersion != "" && decl.Version != decl.EngineTargetVersion {
			return fmt.Errorf("conflicting version %q and from.engine version %q", decl.Version, decl.EngineTargetVersion)
		}
		// Reject combining an inline `from.engine` `@<version>` pin with a `versions` array fail-closed.
		if decl.EngineTargetVersion != "" && len(decl.Versions) > 0 {
			return errors.New(`service(...) cannot combine from.engine @version with "versions"`)
		}
		// Auth and security declarations belong to spec onboarding, never `from.engine` extensions.
		if decl.HasAuth || decl.HasSecurity {
			return errors.New("auth/security cannot be used with from.engine")
		}
	}
	// Security tuples cannot resolve scheme names when no auth schemes were declared.
	if decl.HasSecurity && !decl.HasAuth {
		return errors.New("service security requires an auth declaration")
	}
	// Reject competing top-level `after()` and `executionPolicy.afterHooks` so execution order stays unambiguous.
	if decl.ExecutionPolicy != nil && len(decl.ExecutionPolicy.AfterHooks) > 0 && len(decl.AfterHooks) > 0 {
		return errors.New(`service(...) cannot declare both "after()" and "executionPolicy.afterHooks"`)
	}
	return nil
}

// parseOneServiceSourceSpecField decodes and validates one static `key: value` property of `service(...)` options.
func parseOneServiceSourceSpecField(p *tsLiteralParser, key string, decl *ServiceSourceDecl, sawFrom *bool, imports serviceModuleImports) error {
	// Parse `auth` with dedicated static object, array, and compile-time `auth.<scheme>(...)` builder lowering.
	if key == "auth" {
		val, err := parseServiceAuthValue(p, 1, imports)
		// Fail closed on unimported identifiers, unknown auth builders, spreads, extra args, or non-object auth values.
		if err != nil {
			return fmt.Errorf("field %q: %w", key, err)
		}
		var canonical strings.Builder
		writeCanonicalTSValue(&canonical, val)
		decl.HasAuth = true
		decl.RawAuthSpec = canonical.String()
		return nil
	}
	// Parse `executionPolicy` directly so `rateLimit.*`, `retry.*`, `paginate.*` builders and `timeout` durations lower statically.
	if key == "executionPolicy" {
		policy, err := parseServiceExecutionPolicyValue(p, 1, imports)
		// Propagate strict policy builder and contract errors fail-closed.
		if err != nil {
			return fmt.Errorf("executionPolicy: %w", err)
		}
		decl.ExecutionPolicy = policy
		return nil
	}
	// Parse `versions` directly so per-version `executionPolicy` blocks admit the same declarative policy builders.
	if key == "versions" {
		versions, err := parseServiceVersionsArray(p, 1, imports)
		// Propagate version string, object, or per-version executionPolicy errors fail-closed.
		if err != nil {
			return err
		}
		decl.Versions = versions
		return nil
	}

	valStart := p.pos
	val, err := p.parseValue(1)
	// Reject dynamic identifiers, calls, template interpolations, or malformed literals on every non-after field.
	if err != nil {
		return fmt.Errorf("field %q: %w", key, err)
	}
	rawSlice := strings.TrimSpace(p.src[valStart:p.pos])

	// Dispatch on the closed set of admitted `service(...)` static options.
	switch key {
	case "from":
		*sawFrom = true
		fromObj, ok := val.(TSObject)
		// Require a plain static object for `from` before inspecting engine or protocol keys.
		if !ok {
			return errors.New("service(...) requires a literal from object")
		}
		kind, loc, attach, err := NormalizeServiceSourceFrom(fromObj)
		// Propagate protocol, engine reference, or location validation errors onto the declaration.
		if err != nil {
			return err
		}
		decl.FromKind = kind
		decl.Location = loc
		decl.Attach = attach
		// Record parsed Engine target slug and optional version pin for downstream lowering and conflict checks.
		if kind == ServiceSourceKindEngine {
			slug, ver, refErr := parseEngineServiceRef(loc)
			// Re-verify target parsing defensively even though NormalizeServiceSourceFrom already validated it.
			if refErr != nil {
				return refErr
			}
			decl.EngineTargetSlug = slug
			decl.EngineTargetVersion = ver
		}
		return nil
	case "serviceId":
		idStr, ok := val.(string)
		// Require a non-empty static string without whitespace for Registry serviceId binding.
		if !ok || !isValidOpaqueServiceID(idStr) {
			return errors.New(`option "serviceId" must be a non-empty static string literal without whitespace`)
		}
		decl.ServiceID = idStr
		return nil
	case "version":
		verStr, ok := val.(string)
		// Require a static string literal when pinning a service version.
		if !ok {
			return errors.New(`option "version" must be a static string literal`)
		}
		// Reject blank, overlength, or whitespace/control-bearing version labels locally.
		if !isValidServiceVersion(verStr) {
			return fmt.Errorf("invalid Service version %q: must be a non-empty version without whitespace (max %d chars)", verStr, maxServiceVersionLength)
		}
		decl.Version = verStr
		return nil
	case "connectionProfiles":
		profiles, err := lowerTSConnectionProfiles(val)
		// Propagate connection profile array/object errors fail-closed.
		if err != nil {
			return fmt.Errorf("connectionProfiles: %w", err)
		}
		decl.ConnectionProfiles = profiles
		return nil
	case "deprecations":
		deps, err := lowerTSDeprecations(val)
		// Propagate deprecation entry validation errors fail-closed.
		if err != nil {
			return err
		}
		decl.Deprecations = deps
		return nil
	case "headers":
		return applyServiceSourceHeadersValue(decl, val)
	case "discovery":
		return applyServiceSourceDiscoveryValue(decl, val)
	case "security":
		// Capture the verified static OR-of-AND security tuples for ImportOverlay lowering.
		decl.HasSecurity = true
		decl.RawSecuritySpec = rawSlice
		return nil
	case "cache":
		return applyServiceSourceCacheValue(decl, val, rawSlice)
	case "ownerTeam":
		teamStr, ok := val.(string)
		// Require a static string literal for owning team assignment.
		if !ok {
			return errors.New(`option "ownerTeam" must be a static string literal`)
		}
		// Explicit empty string "" clears an existing Engine team lock; whitespace-only values remain invalid.
		if teamStr != "" && strings.TrimSpace(teamStr) == "" {
			return errors.New(`option "ownerTeam" must be a non-empty team slug`)
		}
		// Validate canonical team slug grammar locally when a non-empty team is specified.
		if teamStr != "" && !ValidTeamSlug(teamStr) {
			return fmt.Errorf("invalid Service ownerTeam %q: must match ^[a-z0-9]+(?:-[a-z0-9]+)*$ (max %d chars)", teamStr, maxTeamSlugLength)
		}
		team := teamStr
		decl.OwnerTeam = &team
		return nil
	case "public":
		pubVal, ok := val.(bool)
		// Require a static boolean literal for Registry visibility intent.
		if !ok {
			return errors.New(`option "public" must be a static boolean literal`)
		}
		pub := pubVal
		decl.Public = &pub
		return nil
	default:
		// Reject unknown properties fail-closed so misspelled options cannot silently drop auth, headers, or cache.
		return fmt.Errorf("unsupported option %q in service(...) options object", key)
	}
}

// parseServiceAuthValue parses a top-level `auth:` option accepting a static object literal, a compile-time `auth.<scheme>(...)` call,
// or an array combining static auth objects and `auth.<scheme>(...)` builder calls.
func parseServiceAuthValue(p *tsLiteralParser, depth int, imports serviceModuleImports) (any, error) {
	// Bound recursion depth so pathological nested parentheses cannot exhaust stack frames.
	if depth > maxStaticTSLiteralDepth {
		return nil, errors.New("static literal exceeds maximum nesting depth")
	}
	// Propagate unterminated block comments before reading the auth expression.
	if err := p.skipWSAndComments(); err != nil {
		return nil, err
	}
	// Reject unexpected EOF where an auth declaration is required.
	if p.pos >= len(p.src) {
		return nil, errors.New("unexpected end of auth declaration")
	}
	var val any
	var err error
	switch p.src[p.pos] {
	case '(':
		// Unwrap grouped parenthesized auth declarations such as `(auth.oidc({ ... }))`.
		p.pos++
		val, err = parseServiceAuthValue(p, depth+1, imports)
		if err != nil {
			return nil, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Require matching closing parenthesis for every opening parenthesis.
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return nil, errors.New("expected closing ')' in auth declaration")
		}
		p.pos++
	case '{':
		// Plain static object literals (`{ oidc: { ... } }`, `{ type: "bearer" }`) remain 100% supported.
		val, err = p.parseObject(depth + 1)
	case '[':
		// Multi-scheme arrays may mix static tagged objects and imported `auth.<scheme>(...)` builder calls.
		val, err = parseServiceAuthArray(p, depth+1, imports)
	default:
		// Admit imported `auth.<scheme>(...)` or `<ns>.auth.<scheme>(...)` builder calls; reject all other identifiers and primitives.
		if isJSIdentStart(p.src[p.pos]) {
			val, err = parseAuthBuilderCall(p, depth+1, imports)
		} else {
			return nil, errors.New("auth declaration must be a static object, array, or auth.<scheme>(...) builder call")
		}
	}
	// Abort immediately when auth parsing or builder lowering failed.
	if err != nil {
		return nil, err
	}
	// Permit harmless `as const` literal narrowing suffixes while rejecting wider casts.
	if err := p.consumeOptionalAsConst(); err != nil {
		return nil, err
	}
	return val, nil
}

// parseServiceAuthArray parses `[ ... ]` in an `auth:` option where each element is a static auth object or `auth.<scheme>(...)` call.
func parseServiceAuthArray(p *tsLiteralParser, depth int, imports serviceModuleImports) ([]any, error) {
	p.pos++ // consume '['
	out := make([]any, 0)
	for {
		// Propagate unterminated block comments inside auth arrays fail-closed.
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Fail closed on unterminated auth arrays.
		if p.pos >= len(p.src) {
			return nil, errors.New("unterminated array literal")
		}
		// Closing bracket completes the array (handling trailing commas cleanly).
		if p.src[p.pos] == ']' {
			p.pos++
			break
		}
		// Reject array spread syntax `[...schemes]` because spread sources are non-static.
		if strings.HasPrefix(p.src[p.pos:], "...") {
			return nil, errors.New("spread elements are not supported in static array literals")
		}
		// Reject sparse holes `[, auth.bearer()]` fail-closed.
		if p.src[p.pos] == ',' {
			return nil, errors.New("sparse array elements are not supported in static array literals")
		}
		elem, err := parseServiceAuthArrayElement(p, depth, imports)
		// Propagate element syntax, unimported builder, or validation failures immediately.
		if err != nil {
			return nil, err
		}
		out = append(out, elem)
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Advance past comma separator or terminate on closing bracket.
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.pos < len(p.src) && p.src[p.pos] == ']' {
			p.pos++
			break
		}
		return nil, errors.New("expected ',' or ']' in static array literal")
	}
	// Reject empty `auth: []` arrays so authentication cannot silently collapse to zero schemes.
	if len(out) == 0 {
		return nil, errors.New("auth declaration requires at least one scheme")
	}
	return out, nil
}

// parseServiceAuthArrayElement parses one element of `auth: [...]` as a static object literal or imported `auth.<scheme>(...)` call.
func parseServiceAuthArrayElement(p *tsLiteralParser, depth int, imports serviceModuleImports) (TSObject, error) {
	// Bound recursion depth across parenthesized array elements.
	if depth > maxStaticTSLiteralDepth {
		return TSObject{}, errors.New("static literal exceeds maximum nesting depth")
	}
	if err := p.skipWSAndComments(); err != nil {
		return TSObject{}, err
	}
	// Reject unexpected EOF inside an auth array element.
	if p.pos >= len(p.src) {
		return TSObject{}, errors.New("unexpected end of auth declaration")
	}
	var obj TSObject
	var err error
	switch p.src[p.pos] {
	case '(':
		// Allow parenthesized elements such as `[(auth.bearer())]`.
		p.pos++
		obj, err = parseServiceAuthArrayElement(p, depth+1, imports)
		if err != nil {
			return TSObject{}, err
		}
		if err := p.skipWSAndComments(); err != nil {
			return TSObject{}, err
		}
		// Require matching closing parenthesis for parenthesized auth elements.
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return TSObject{}, errors.New("expected closing ')' in auth declaration")
		}
		p.pos++
	case '{':
		// Static tagged object element such as `{ type: "bearer" }`.
		obj, err = p.parseObject(depth + 1)
	default:
		// Admit imported `auth.<scheme>(...)` or `<ns>.auth.<scheme>(...)` builder calls while rejecting primitives/nested arrays.
		if isJSIdentStart(p.src[p.pos]) {
			obj, err = parseAuthBuilderCall(p, depth+1, imports)
		} else {
			return TSObject{}, errors.New("auth array elements must be static object literals or auth.<scheme>(...) builder calls")
		}
	}
	if err != nil {
		return TSObject{}, err
	}
	// Permit harmless `as const` assertions on individual auth array elements.
	if err := p.consumeOptionalAsConst(); err != nil {
		return TSObject{}, err
	}
	return obj, nil
}

// parseAuthBuilderCall parses and lowers one imported `auth.<scheme>(...)` or `<ns>.auth.<scheme>(...)` call into a tagged TSObject.
func parseAuthBuilderCall(p *tsLiteralParser, depth int, imports serviceModuleImports) (TSObject, error) {
	ident := p.readIdent()
	// Boolean literals are never valid top-level auth values.
	if ident == "true" || ident == "false" {
		return TSObject{}, errors.New("auth declaration must be a static object, array, or auth.<scheme>(...) builder call")
	}
	method, err := parseAuthBuilderMethodName(p, ident, imports)
	// Reject unimported identifiers, unknown namespace members, or malformed property chains fail-closed.
	if err != nil {
		return TSObject{}, err
	}
	requireOpts, supported := supportedAuthBuilders[method]
	// Enforce the closed set of 6 declarative auth builders so typos or unknown helpers fail closed.
	if !supported {
		return TSObject{}, fmt.Errorf("unsupported auth builder %q; expected bearer, basic, apiKey, oauth2, oidc, or mtls", method)
	}
	if err := p.skipWSAndComments(); err != nil {
		return TSObject{}, err
	}
	// Require a direct call parenthesis so bare function references (`auth: auth.bearer`) fail closed.
	if p.pos >= len(p.src) || p.src[p.pos] != '(' {
		return TSObject{}, fmt.Errorf("expected '(' after auth.%s", method)
	}
	p.pos++ // consume '('
	if err := p.skipWSAndComments(); err != nil {
		return TSObject{}, err
	}
	// Handle zero-argument calls (`auth.bearer()`, `auth.basic()`, `auth.mtls()`), rejecting omitted required options.
	if p.pos < len(p.src) && p.src[p.pos] == ')' {
		// Schemes requiring transport, flow, or discovery configuration cannot omit their options object.
		if requireOpts {
			return TSObject{}, fmt.Errorf("auth.%s() requires an options object literal", method)
		}
		p.pos++ // consume ')'
		return TSObject{
			Fields: []TSObjectField{{Key: "type", Value: method, Raw: strconv.Quote(method)}},
		}, nil
	}
	// Reject spread call arguments such as `auth.oidc(...opts)` fail-closed.
	if strings.HasPrefix(p.src[p.pos:], "...") {
		return TSObject{}, fmt.Errorf("spread arguments are not supported in auth.%s(...)", method)
	}
	argVal, err := p.parseValue(depth + 1)
	// Propagate dynamic expressions, template interpolations, spreads, or syntax errors inside builder options.
	if err != nil {
		return TSObject{}, fmt.Errorf("auth.%s(): %w", method, err)
	}
	optsObj, isObj := argVal.(TSObject)
	// Every auth builder accepts strictly a static options object literal as its sole argument.
	if !isObj {
		return TSObject{}, fmt.Errorf("auth.%s() argument must be a static options object literal", method)
	}
	if err := p.skipWSAndComments(); err != nil {
		return TSObject{}, err
	}
	// Allow an optional trailing comma after the single options object, while rejecting any 2nd argument fail-closed.
	if p.pos < len(p.src) && p.src[p.pos] == ',' {
		p.pos++
		if err := p.skipWSAndComments(); err != nil {
			return TSObject{}, err
		}
		// Any token other than ')' after the comma indicates a forbidden second argument.
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return TSObject{}, fmt.Errorf("auth.%s() accepts at most 1 options object argument", method)
		}
	}
	// Require closing ')' directly following the single options object argument.
	if p.pos >= len(p.src) || p.src[p.pos] != ')' {
		return TSObject{}, fmt.Errorf("expected ')' after auth.%s(...) options object", method)
	}
	p.pos++ // consume ')'
	return finalizeAuthBuilderObject(method, optsObj)
}

// parseAuthBuilderMethodName resolves `<authIdent>.<method>` or `<nsIdent>.auth.<method>` strictly against `@fused/services` value imports.
func parseAuthBuilderMethodName(p *tsLiteralParser, ident string, imports serviceModuleImports) (string, error) {
	// Direct or aliased `import { auth } / { auth as serviceAuth } from "@fused/services"` resolves `<ident>.<method>`.
	if imports.authIdents[ident] {
		return parseDotIdentifier(p, fmt.Sprintf("expected '.<scheme>(...)' after %q", ident))
	}
	// Namespace `import * as svc from "@fused/services"` resolves strictly `<ns>.auth.<method>`.
	if imports.namespaceIdents[ident] {
		member, err := parseDotIdentifier(p, fmt.Sprintf("expected '.auth.<scheme>(...)' after %q", ident))
		if err != nil {
			return "", err
		}
		// Only the `.auth` namespace member exposes auth builders on `@fused/services`.
		if member != "auth" {
			return "", fmt.Errorf("unsupported member %q on %q in auth declaration; expected %s.auth.<scheme>(...)", member, ident, ident)
		}
		return parseDotIdentifier(p, fmt.Sprintf("expected '.<scheme>(...)' after %q", ident+".auth"))
	}
	// Fail closed on any identifier or call not imported as a value from `@fused/services`.
	return "", fmt.Errorf("dynamic or unsupported identifier %q; use a static auth object/array literal or import auth from \"@fused/services\"", ident)
}

// parseDotIdentifier consumes `.` followed by an ASCII/TS identifier, skipping intervening whitespace and comments.
func parseDotIdentifier(p *tsLiteralParser, errMsg string) (string, error) {
	if err := p.skipWSAndComments(); err != nil {
		return "", err
	}
	// Require a property-access dot directly preceding the member identifier.
	if p.pos >= len(p.src) || p.src[p.pos] != '.' {
		return "", errors.New(errMsg)
	}
	p.pos++ // consume '.'
	if err := p.skipWSAndComments(); err != nil {
		return "", err
	}
	// Require an identifier name immediately following '.'.
	if p.pos >= len(p.src) || !isJSIdentStart(p.src[p.pos]) {
		return "", errors.New(errMsg)
	}
	return p.readIdent(), nil
}

// finalizeAuthBuilderObject injects `type: "<method>"` into optsObj while rejecting contradictory explicit `type` values and incomplete OIDC configs.
func finalizeAuthBuilderObject(method string, optsObj TSObject) (TSObject, error) {
	typeField, hasType := optsObj.Lookup("type")
	// Reject explicit type properties that contradict the builder's fixed scheme discriminator.
	if hasType {
		typeStr, isStr := typeField.Value.(string)
		if !isStr || strings.TrimSpace(typeStr) != method {
			return TSObject{}, fmt.Errorf("auth.%s() cannot override type with %v", method, typeField.Value)
		}
	}
	// Enforce at least one non-empty discovery or issuer URL on `auth.oidc(...)` matching the TypeScript signature.
	if method == "oidc" && !hasNonEmptyStringField(optsObj, oidcEndpointFieldAliases) {
		return TSObject{}, errors.New("auth.oidc() requires one of openIdConnectUrl, issuerUrl, discoveryUrl, or url")
	}
	// Preserve optsObj directly when an identical `type` field was already present to avoid duplicate keys.
	if hasType {
		return optsObj, nil
	}
	fields := make([]TSObjectField, 0, len(optsObj.Fields)+1)
	fields = append(fields, TSObjectField{Key: "type", Value: method, Raw: strconv.Quote(method)})
	fields = append(fields, optsObj.Fields...)
	return TSObject{Fields: fields}, nil
}

// hasNonEmptyStringField reports whether obj contains at least one non-empty static string property among aliases.
func hasNonEmptyStringField(obj TSObject, aliases []string) bool {
	for _, key := range aliases {
		field, ok := obj.Lookup(key)
		// Check each candidate alias until one carries a non-blank string value.
		if !ok {
			continue
		}
		if str, isStr := field.Value.(string); isStr && strings.TrimSpace(str) != "" {
			return true
		}
	}
	return false
}

// parseServiceAfterProperty parses `after` strictly as a zero-argument function (method shorthand, arrow, or function expression),
// rejecting array syntax, parameters, empty bodies, and unknown statements fail-closed.
func parseServiceAfterProperty(p *tsLiteralParser, decl *ServiceSourceDecl) error {
	var hooks []AfterHookPolicy
	var err error
	// Admit ES method shorthand `after() { ... }` when '(' follows the key directly.
	if p.pos < len(p.src) && p.src[p.pos] == '(' {
		hooks, err = parseAfterMethodShorthand(p)
	} else if p.pos < len(p.src) && p.src[p.pos] == ':' {
		// Admit `after: () => { ... }`, `after: () => usePii(...)`, and `after: function() { ... }`.
		p.pos++ // consume ':'
		// Propagate unterminated block comments between `:` and the function expression fail-closed.
		if skipErr := p.skipWSAndComments(); skipErr != nil {
			return skipErr
		}
		hooks, err = parseAfterPropertyValue(p)
	} else {
		// Reject shorthand identifiers such as `{ after }` fail-closed.
		return errors.New(`after must be a function (for example after() { usePii(...); })`)
	}
	// Propagate syntax, array-rejection, parameter, or hook parsing errors immediately.
	if err != nil {
		return err
	}
	// Run full workspace after-hook semantic checks (JSONPaths, service refs, failure modes, bounds).
	if err := validateWorkspaceAfterHooks(hooks); err != nil {
		return err
	}
	decl.AfterHooks = hooks
	return nil
}

// parseAfterMethodShorthand parses `after() { usePii(...); ... }` with zero parameters and a non-empty hook block.
func parseAfterMethodShorthand(p *tsLiteralParser) ([]AfterHookPolicy, error) {
	// Enforce zero parameters on the `after()` method shorthand.
	if err := consumeEmptyAfterParams(p); err != nil {
		return nil, err
	}
	// Propagate unterminated block comments between `()` and `{` fail-closed.
	if err := p.skipWSAndComments(); err != nil {
		return nil, err
	}
	// Require an opening block brace immediately following `after()`.
	if p.pos >= len(p.src) || p.src[p.pos] != '{' {
		return nil, errors.New(`expected '{' for after() function body`)
	}
	return parseAfterHookBlock(p)
}

// parseAfterPropertyValue parses the value after `after:` as an arrow function or anonymous `function()` expression, rejecting arrays and parameters.
func parseAfterPropertyValue(p *tsLiteralParser) ([]AfterHookPolicy, error) {
	// Reject EOF where an after function expression is required.
	if p.pos >= len(p.src) {
		return nil, errors.New(`after must be a function (for example after() { usePii(...); })`)
	}
	// Explicitly reject removed array syntax `after: [...]` with zero fallback.
	if p.src[p.pos] == '[' {
		return nil, errors.New(`after must be a function (for example after() { usePii(...); }); array syntax is not supported`)
	}
	// Arrow function form: `() => { usePii(...); }` or single-expression `() => usePii(...)`.
	if p.src[p.pos] == '(' {
		// Reject any declared parameters before inspecting the arrow token.
		if err := consumeEmptyAfterParams(p); err != nil {
			return nil, err
		}
		// Propagate unterminated block comments between `()` and `=>` fail-closed.
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Require `=>` so parenthesized non-function expressions fail closed.
		if !strings.HasPrefix(p.src[p.pos:], "=>") {
			return nil, errors.New(`after must be a function (for example after() { usePii(...); })`)
		}
		p.pos += 2
		// Propagate unterminated block comments between `=>` and the arrow body fail-closed.
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Block-body arrow `() => { ... }` parses one or more ordered `usePii(...)` statements.
		if p.pos < len(p.src) && p.src[p.pos] == '{' {
			return parseAfterHookBlock(p)
		}
		// Explicitly reject array-returning arrow functions `() => [usePii(...)]` as unsupported array syntax.
		if p.pos < len(p.src) && p.src[p.pos] == '[' {
			return nil, errors.New(`after must be a function (for example after() { usePii(...); }); array syntax is not supported`)
		}
		// Single-expression arrow `() => usePii({ ... })` parses strictly one hook call.
		hook, err := parseAfterHookCall(p)
		// Surface index 0 on invalid single-expression arrow hooks for consistent diagnostics.
		if err != nil {
			return nil, fmt.Errorf("after[0]: %w", err)
		}
		return []AfterHookPolicy{hook}, nil
	}
	// Function expression form: `function() { usePii(...); ... }`.
	if afterFn, ok := consumeKeyword(p.src, p.pos, "function"); ok {
		p.pos = afterFn
		// Propagate unterminated block comments between `function` and `(` fail-closed.
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Enforce zero parameters on `function()` expressions.
		if err := consumeEmptyAfterParams(p); err != nil {
			return nil, err
		}
		// Propagate unterminated block comments between `()` and `{` fail-closed.
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Require an opening block brace for the function expression body.
		if p.pos >= len(p.src) || p.src[p.pos] != '{' {
			return nil, errors.New(`expected '{' for after function body`)
		}
		return parseAfterHookBlock(p)
	}
	// Detect unparenthesized single-parameter arrow functions (`res => ...`) and fail closed on parameters.
	if isJSIdentStart(p.src[p.pos]) {
		saved := p.pos
		_ = p.readIdent()
		// Propagate unterminated block comments between the identifier and `=>` fail-closed.
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Unparenthesized single-argument arrow declares an unsupported parameter.
		if strings.HasPrefix(p.src[p.pos:], "=>") {
			return nil, errors.New(`option "after" function must not declare parameters`)
		}
		p.pos = saved
	}
	return nil, errors.New(`after must be a function (for example after() { usePii(...); })`)
}

// consumeEmptyAfterParams parses `()` and rejects any non-empty parameter list fail-closed.
func consumeEmptyAfterParams(p *tsLiteralParser) error {
	// Parameter list must begin with '('.
	if p.pos >= len(p.src) || p.src[p.pos] != '(' {
		return errors.New(`expected '(' for after function parameters`)
	}
	p.pos++ // consume '('
	// Propagate unterminated block comments inside `()` fail-closed.
	if err := p.skipWSAndComments(); err != nil {
		return err
	}
	// Reject EOF before closing ')' fail-closed.
	if p.pos >= len(p.src) {
		return errors.New(`unterminated parameter list in after function`)
	}
	// Reject any parameter declarations (for example `after(res)` or `after: (x) => ...`).
	if p.src[p.pos] != ')' {
		return errors.New(`option "after" function must not declare parameters`)
	}
	p.pos++ // consume ')'
	return nil
}

// parseAfterHookBlock parses `{ usePii(...); ... }` in exact statement order, rejecting empty blocks, `return`, and unknown statements.
func parseAfterHookBlock(p *tsLiteralParser) ([]AfterHookPolicy, error) {
	// Require opening brace of the `after` function body.
	if p.pos >= len(p.src) || p.src[p.pos] != '{' {
		return nil, errors.New(`expected '{' for after function body`)
	}
	p.pos++ // consume '{'
	hooks := make([]AfterHookPolicy, 0)

	for {
		// Propagate unterminated block comments between statements fail-closed.
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		// Fail closed on unterminated function bodies.
		if p.pos >= len(p.src) {
			return nil, errors.New(`unterminated "after" function body`)
		}
		// Closing brace completes the statement block.
		if p.src[p.pos] == '}' {
			p.pos++
			break
		}
		// Reject `return` statements explicitly so authors register hooks imperatively via `usePii(...)`.
		if _, isReturn := consumeKeyword(p.src, p.pos, "return"); isReturn {
			return nil, fmt.Errorf("after[%d]: return statements are not allowed inside after(); call usePii({...}) directly", len(hooks))
		}
		hook, err := parseAfterHookCall(p)
		// Surface the hook index on every failed statement so authors can pinpoint the invalid call.
		if err != nil {
			return nil, fmt.Errorf("after[%d]: %w", len(hooks), err)
		}
		hooks = append(hooks, hook)
		// Enforce the maximum stacked hook ceiling early to bound runtime and memory cost.
		if len(hooks) > maxWorkspaceAfterHooks {
			return nil, fmt.Errorf(`option "after" may contain at most %d hooks`, maxWorkspaceAfterHooks)
		}
		sepStart := p.pos
		// Propagate unterminated block comments after `usePii(...)` fail-closed.
		if err := p.skipWSAndComments(); err != nil {
			return nil, err
		}
		sawNewline := strings.ContainsAny(p.src[sepStart:p.pos], "\n\r")
		// Consume optional semicolon directly terminating a `usePii(...)` statement.
		if p.pos < len(p.src) && p.src[p.pos] == ';' {
			p.pos++
			continue
		}
		// Allow closing brace directly after the final statement without requiring a trailing semicolon.
		if p.pos < len(p.src) && p.src[p.pos] == '}' {
			continue
		}
		// Allow JavaScript automatic semicolon insertion across an actual newline boundary.
		if sawNewline {
			continue
		}
		return nil, fmt.Errorf("expected ';' or '}' after after[%d]", len(hooks)-1)
	}
	// Reject empty `after() {}` bodies so no-op declarations fail closed.
	if len(hooks) == 0 {
		return nil, errors.New(`option "after" function body must contain at least one usePii({...}) call`)
	}
	return hooks, nil
}

// parseAfterHookCall parses one static `usePii({ ... })` call expression inside an `after` function.
func parseAfterHookCall(p *tsLiteralParser) (AfterHookPolicy, error) {
	afterName, ok := consumeKeyword(p.src, p.pos, "usePii")
	// Reject unknown hook functions or arbitrary statements fail-closed.
	if !ok {
		return AfterHookPolicy{}, errors.New("unsupported after hook statement; only usePii({...}) calls are allowed")
	}
	p.pos = afterName
	// Propagate unterminated block comments between `usePii` and `(` fail-closed.
	if err := p.skipWSAndComments(); err != nil {
		return AfterHookPolicy{}, err
	}
	// Require opening parenthesis directly after `usePii`.
	if p.pos >= len(p.src) || p.src[p.pos] != '(' {
		return AfterHookPolicy{}, errors.New("expected '(' after usePii")
	}
	p.pos++ // consume '('
	// Propagate unterminated block comments before the options object fail-closed.
	if err := p.skipWSAndComments(); err != nil {
		return AfterHookPolicy{}, err
	}
	hook, err := parseUsePiiOptionsObject(p)
	// Reject invalid or dynamic `usePii(...)` option blocks immediately.
	if err != nil {
		return AfterHookPolicy{}, err
	}
	// Propagate unterminated block comments after the options object fail-closed.
	if err := p.skipWSAndComments(); err != nil {
		return AfterHookPolicy{}, err
	}
	// Allow an optional trailing comma before closing the `usePii(...)` call.
	if p.pos < len(p.src) && p.src[p.pos] == ',' {
		p.pos++
		// Propagate unterminated block comments after the trailing comma fail-closed.
		if err := p.skipWSAndComments(); err != nil {
			return AfterHookPolicy{}, err
		}
	}
	// Require closing parenthesis so unexpected extra arguments cannot pass silently.
	if p.pos >= len(p.src) || p.src[p.pos] != ')' {
		return AfterHookPolicy{}, errors.New("expected ')' after usePii(...) options object")
	}
	p.pos++ // consume ')'
	return hook, nil
}

// parseUsePiiOptionsObject parses `{ fields?, service?, mcpOnly?, onFailure? }` and rejects unknown, duplicate, or empty options fail-closed.
func parseUsePiiOptionsObject(p *tsLiteralParser) (AfterHookPolicy, error) {
	// Require an object literal as the sole argument to `usePii(...)`.
	if p.pos >= len(p.src) || p.src[p.pos] != '{' {
		return AfterHookPolicy{}, errors.New("argument to usePii(...) must be an options object literal")
	}
	obj, err := p.parseObject(1)
	// Reject duplicate keys, dynamic expressions, shorthand properties, or spreads inside `usePii(...)`.
	if err != nil {
		return AfterHookPolicy{}, fmt.Errorf("usePii(...) options: %w", err)
	}
	hook := AfterHookPolicy{Kind: "pii"}
	for _, field := range obj.Fields {
		// Validate each admitted option strictly by type and allowed values.
		if err := applyUsePiiOptionField(&hook, field); err != nil {
			return AfterHookPolicy{}, err
		}
	}
	// Require non-empty fields or service so empty `usePii({})` declarations fail closed immediately.
	if len(hook.Fields) == 0 && hook.Service == "" {
		return AfterHookPolicy{}, errors.New(`usePii(...) requires non-empty "fields" or "service"`)
	}
	return hook, nil
}

// applyUsePiiOptionField decodes one admitted `usePii(...)` option field onto hook.
func applyUsePiiOptionField(hook *AfterHookPolicy, field TSObjectField) error {
	// Admit strictly fields, service, mcpOnly, and onFailure in `usePii(...)` declarations.
	switch field.Key {
	case "fields":
		fields, err := parseUsePiiFieldsMap(field.Value)
		// Require a static JSONPath-to-boolean object literal so field marks remain deterministic.
		if err != nil {
			return fmt.Errorf(`option "fields" must be a static boolean map: %w`, err)
		}
		// Keep Fields nil when empty so omitempty and non-empty presence checks stay consistent.
		if len(fields) > 0 {
			hook.Fields = fields
		}
		return nil
	case "service":
		val, ok := field.Value.(string)
		// Require a static string literal for custom Engine-registered PII service references.
		if !ok {
			return errors.New(`option "service" must be a static string literal`)
		}
		// Reject explicitly empty service strings fail-closed.
		if val == "" {
			return errors.New(`option "service" must be a non-empty Fused service reference`)
		}
		hook.Service = val
		return nil
	case "mcpOnly":
		val, ok := field.Value.(bool)
		// Require a static boolean literal for transport scoping.
		if !ok {
			return errors.New(`option "mcpOnly" must be a static boolean literal`)
		}
		b := val
		hook.MCPOnly = &b
		return nil
	case "onFailure":
		val, ok := field.Value.(string)
		// Require a static string literal naming a supported failure policy.
		if !ok {
			return errors.New(`option "onFailure" must be a static string literal`)
		}
		// Admit strictly "block" or "passthrough" so invalid failure modes fail closed.
		if val != "block" && val != "passthrough" {
			return errors.New(`option "onFailure" must be "block" or "passthrough"`)
		}
		hook.OnFailure = val
		return nil
	default:
		return fmt.Errorf(`unsupported option %q in usePii(...) options object; only "fields", "service", "mcpOnly", and "onFailure" are allowed`, field.Key)
	}
}

// parseUsePiiFieldsMap converts a parsed static TSObject into a boolean field-mark map, rejecting non-boolean entries.
func parseUsePiiFieldsMap(val any) (map[string]bool, error) {
	fieldsObj, ok := val.(TSObject)
	// Require an object literal mapping JSONPath keys to boolean literals.
	if !ok {
		return nil, errors.New("expected object literal")
	}
	out := make(map[string]bool, len(fieldsObj.Fields))
	for _, entry := range fieldsObj.Fields {
		b, isBool := entry.Value.(bool)
		// Every field mark value must be a static boolean literal (`true` or `false`).
		if !isBool {
			return nil, fmt.Errorf("value for field %q must be a static boolean literal", entry.Key)
		}
		out[entry.Key] = b
	}
	return out, nil
}

// applyServiceSourceHeadersValue validates a parsed static headers TSObject and stores it on decl.
func applyServiceSourceHeadersValue(decl *ServiceSourceDecl, val any) error {
	headersObj, ok := val.(TSObject)
	// Headers must be a static string map rather than an array or primitive.
	if !ok {
		return errors.New("service headers must be a static string object")
	}
	headers := make(map[string]string, len(headersObj.Fields))
	for _, hf := range headersObj.Fields {
		strVal, isStr := hf.Value.(string)
		// Every header value must be a static string literal.
		if !isStr {
			return fmt.Errorf("service header %q value must be a static string literal", hf.Key)
		}
		headers[hf.Key] = strVal
	}
	// Run RFC 9110, smuggling, inline-secret, and dynamic-template checks immediately.
	if err := ValidateServiceSourceHeaders(headers); err != nil {
		return err
	}
	// Record headers only when non-empty so empty `{}` maps omit redundant overlays.
	if len(headers) > 0 {
		decl.Headers = headers
		decl.HasHeaders = true
	}
	return nil
}

// ValidateDiscoveryHeaderName verifies an optional discovery HTTP header name is a non-empty RFC 9110 field-name token.
func ValidateDiscoveryHeaderName(header string) error {
	trimmed := strings.TrimSpace(header)
	// Require an exact non-empty header token without leading/trailing whitespace or CR/LF/NUL bytes.
	if trimmed == "" || trimmed != header || !headerNameTokenRe.MatchString(trimmed) || strings.ContainsAny(header, "\r\n\x00") {
		return fmt.Errorf("invalid discovery header name %q: must be a valid HTTP header field name", header)
	}
	return nil
}

// ValidateDiscoverySecretName ensures a discovery secret field names an Engine bucket secret rather than an empty string or raw credential.
func ValidateDiscoverySecretName(secret string) error {
	trimmed := strings.TrimSpace(secret)
	// Reject blank or whitespace-padded secret names without echoing potentially sensitive values.
	if trimmed == "" || trimmed != secret {
		return errors.New("service discovery.secret must be a non-empty secret name without leading or trailing whitespace")
	}
	for _, r := range trimmed {
		// Reject whitespace, control characters, assignment syntax, and ${...} interpolation delimiters without echoing raw input.
		if unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(".${}=", r) {
			return errors.New("invalid discovery secret name: must be a bucket secret name without whitespace, '.', '=', or ${...} syntax")
		}
	}
	// Block accidental inline credential tokens without echoing the secret-shaped value into errors or telemetry.
	if looksLikeSecretHeaderLiteral(trimmed) {
		return errors.New("discovery secret appears to contain an inline credential literal; pass the bucket secret name instead")
	}
	return nil
}

// ValidateDiscoveryBucketRef ensures an optional discovery bucket reference is non-empty and free of whitespace or control characters.
func ValidateDiscoveryBucketRef(bucket string) error {
	trimmed := strings.TrimSpace(bucket)
	// Reject blank or whitespace-padded bucket names/UUIDs when explicitly supplied.
	if trimmed == "" || trimmed != bucket {
		return errors.New("service discovery.bucket must be a non-empty bucket name or UUID without leading or trailing whitespace")
	}
	for _, r := range trimmed {
		// Reject whitespace, control runes, and template interpolation characters in bucket selectors.
		if unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune("${}", r) {
			return fmt.Errorf("invalid discovery bucket %q: must not contain whitespace, control characters, or ${...} syntax", bucket)
		}
	}
	return nil
}

// ValidateServiceSourceDiscovery checks a ServiceSourceDiscovery struct for either Skip=true or a required secret name with optional bucket/header.
func ValidateServiceSourceDiscovery(discovery *ServiceSourceDiscovery) error {
	// Nil discovery configs represent unauthenticated URL discovery and need no validation.
	if discovery == nil {
		return nil
	}
	// Endpoint-only skip mode cannot be combined with secret, bucket, or header fields.
	if discovery.Skip {
		if strings.TrimSpace(discovery.Secret) != "" || strings.TrimSpace(discovery.Bucket) != "" || strings.TrimSpace(discovery.Header) != "" {
			return errors.New(`service discovery "skip: true" cannot be combined with "secret", "bucket", or "header"`)
		}
		return nil
	}
	// Require a valid non-empty Engine bucket secret name when skip is not enabled.
	if err := ValidateDiscoverySecretName(discovery.Secret); err != nil {
		return err
	}
	// Validate optional bucket override when present; omitted bucket defaults to "default" on Engine.
	if discovery.Bucket != "" {
		if err := ValidateDiscoveryBucketRef(discovery.Bucket); err != nil {
			return err
		}
	}
	// Validate optional HTTP header name override when present.
	if discovery.Header != "" {
		if err := ValidateDiscoveryHeaderName(discovery.Header); err != nil {
			return err
		}
	}
	return nil
}

// applyServiceSourceDiscoveryValue parses and validates a static `discovery: { skip: true } | { secret, bucket?, header? }` object literal onto decl.
func applyServiceSourceDiscoveryValue(decl *ServiceSourceDecl, val any) error {
	discObj, ok := val.(TSObject)
	// Require a static object literal for discovery configuration.
	if !ok {
		return errors.New("service discovery must be a static object literal")
	}
	var disc ServiceSourceDiscovery
	sawSecret := false
	sawSkip := false
	for _, field := range discObj.Fields {
		// Enforce the closed set of admitted discovery keys fail-closed.
		switch field.Key {
		case "skip":
			boolVal, isBool := field.Value.(bool)
			// Require a static boolean literal when opting into endpoint-only registration.
			if !isBool {
				return errors.New(`service discovery "skip" must be a static boolean literal`)
			}
			sawSkip = true
			disc.Skip = boolVal
		case "secret":
			strVal, isStr := field.Value.(string)
			// Require a static string literal for the bucket secret name.
			if !isStr {
				return errors.New(`service discovery "secret" must be a non-empty static string literal`)
			}
			sawSecret = true
			disc.Secret = strVal
		case "bucket":
			strVal, isStr := field.Value.(string)
			// Require a non-empty static string literal when overriding the target bucket.
			if !isStr || strings.TrimSpace(strVal) == "" {
				return errors.New(`service discovery "bucket" must be a non-empty static string literal`)
			}
			disc.Bucket = strVal
		case "header":
			strVal, isStr := field.Value.(string)
			// Require a non-empty static string literal when overriding the discovery HTTP header name.
			if !isStr || strings.TrimSpace(strVal) == "" {
				return errors.New(`service discovery "header" must be a non-empty static string literal`)
			}
			disc.Header = strVal
		default:
			return fmt.Errorf(`unsupported option %q in service discovery; only "skip", "secret", "bucket", and "header" are allowed`, field.Key)
		}
	}
	// Require either `skip: true` or a non-empty `secret` field so `{}` or `{ skip: false }` never masks intent.
	if !disc.Skip && !sawSecret {
		if sawSkip {
			return errors.New(`service discovery with "skip: false" requires a non-empty "secret" or omit "discovery"`)
		}
		return errors.New(`service discovery requires either "skip: true" or a non-empty "secret" string literal`)
	}
	// Run full skip/secret/bucket/header checks before storing onto decl.
	if err := ValidateServiceSourceDiscovery(&disc); err != nil {
		return err
	}
	decl.Discovery = &disc
	return nil
}

// applyServiceSourceCacheValue validates a parsed static cache literal (bool, duration string, positive number, or object).
func applyServiceSourceCacheValue(decl *ServiceSourceDecl, val any, rawSlice string) error {
	// Admit static boolean, non-empty duration string, positive finite number, or non-empty static config object.
	switch typed := val.(type) {
	case bool:
		decl.HasCache = true
		decl.RawCacheSpec = rawSlice
		return nil
	case string:
		// Reject blank cache duration strings fail-closed.
		if strings.TrimSpace(typed) == "" {
			return errors.New("service cache string must be non-empty")
		}
		decl.HasCache = true
		decl.RawCacheSpec = rawSlice
		return nil
	case float64:
		// Reject zero or negative numeric cache TTL values fail-closed.
		if typed <= 0 || math.IsNaN(typed) || math.IsInf(typed, 0) {
			return errors.New("service cache TTL must be a positive number")
		}
		decl.HasCache = true
		decl.RawCacheSpec = rawSlice
		return nil
	case TSObject:
		// Reject empty cache `{}` objects rather than silently emitting a no-op policy.
		if len(typed.Fields) == 0 {
			return errors.New("service cache object must not be empty")
		}
		decl.HasCache = true
		decl.RawCacheSpec = rawSlice
		return nil
	default:
		return errors.New("service cache must be a static boolean, duration string, positive number, or object literal")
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
				// Reject empty elided call arguments such as `service(, {})`.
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

// skipQuotedLiteralClosed advances past a quoted or template literal starting at pos and reports whether it closed cleanly.
func skipQuotedLiteralClosed(src []byte, pos int) (int, bool) {
	// Guard against out-of-bounds callers so empty slices fail closed immediately.
	if pos < 0 || pos >= len(src) {
		return pos, false
	}
	quote := src[pos]
	pos++
	for pos < len(src) {
		// Consume backslash-escaped character pairs; a trailing backslash at EOF leaves the literal unclosed.
		if src[pos] == '\\' {
			if pos+1 >= len(src) {
				return len(src), false
			}
			pos += 2
			continue
		}
		// Recurse across `${...}` interpolations in template literals so nested backticks do not prematurely close the outer literal.
		if quote == '`' && src[pos] == '$' && pos+1 < len(src) && src[pos+1] == '{' {
			pos += 2
			depth := 1
			for pos < len(src) && depth > 0 {
				ch := src[pos]
				// Nested strings inside `${...}` must also close cleanly before brace depth resumes.
				if ch == '\'' || ch == '"' || ch == '`' {
					nextPos, innerClosed := skipQuotedLiteralClosed(src, pos)
					if !innerClosed {
						return nextPos, false
					}
					pos = nextPos
					continue
				}
				// Track object/block braces inside the interpolation until the matching `}` returns to template text.
				if ch == '{' {
					depth++
				} else if ch == '}' {
					depth--
				}
				pos++
			}
			// An unclosed `${...}` expression at EOF leaves the outer template literal unterminated.
			if depth != 0 {
				return pos, false
			}
			continue
		}
		// Matching unescaped closing quote terminates the literal cleanly.
		if src[pos] == quote {
			return pos + 1, true
		}
		pos++
	}
	return pos, false
}

// ParseStaticTSLiteral parses a static TypeScript value (object, array, string, boolean, or finite number) without executing JS,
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
	// Propagate primary syntax or dynamic-token rejections immediately.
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
		// Admit finite decimal numeric literals (e.g. cache TTLs) while rejecting malformed tokens.
		if (ch >= '0' && ch <= '9') || (ch == '-' && p.pos+1 < len(p.src) && p.src[p.pos+1] >= '0' && p.src[p.pos+1] <= '9') {
			return p.parseNumber()
		}
		// Only boolean and null keywords (`true`, `false`, `null`) are valid static identifier tokens; all other identifiers are dynamic.
		if isJSIdentStart(ch) {
			word := p.readIdent()
			// Map boolean and null literal keywords directly to Go values.
			if word == "true" {
				return true, nil
			}
			if word == "false" {
				return false, nil
			}
			if word == "null" {
				return nil, nil
			}
			return nil, fmt.Errorf("dynamic or unsupported identifier %q; only static string, boolean, number, null, array, and object literals are allowed", word)
		}
		return nil, fmt.Errorf("unsupported static literal syntax at %q", truncateSnippet(p.src[p.pos:]))
	}
}

// parseNumber parses a finite decimal number literal supporting ECMAScript numeric separators (e.g. `10_000`)
// while rejecting malformed underscores and trailing identifier suffixes fail-closed.
func (p *tsLiteralParser) parseNumber() (float64, error) {
	start := p.pos
	var clean strings.Builder
	// Allow a single leading minus sign so callers can explicitly validate positivity.
	if p.pos < len(p.src) && p.src[p.pos] == '-' {
		clean.WriteByte('-')
		p.pos++
	}
	intDigits, err := p.consumeSeparatedDigits()
	// Require at least one valid integer digit before optional decimal or exponent parts.
	if err != nil || intDigits == "" {
		return 0, fmt.Errorf("invalid numeric literal starting at %q", truncateSnippet(p.src[start:]))
	}
	clean.WriteString(intDigits)
	// Allow an optional fractional decimal part with strict digit-bounded underscores.
	if p.pos < len(p.src) && p.src[p.pos] == '.' {
		clean.WriteByte('.')
		p.pos++
		fracDigits, fracErr := p.consumeSeparatedDigits()
		// Reject dangling decimal points or separators immediately following `.` (such as `1._2`).
		if fracErr != nil || fracDigits == "" {
			return 0, fmt.Errorf("invalid numeric literal starting at %q", truncateSnippet(p.src[start:]))
		}
		clean.WriteString(fracDigits)
	}
	// Allow an optional JSON-compatible decimal exponent (`e`/`E` with optional `+`/`-` and digits).
	if p.pos < len(p.src) && (p.src[p.pos] == 'e' || p.src[p.pos] == 'E') {
		clean.WriteByte(p.src[p.pos])
		p.pos++
		if p.pos < len(p.src) && (p.src[p.pos] == '+' || p.src[p.pos] == '-') {
			clean.WriteByte(p.src[p.pos])
			p.pos++
		}
		expDigits, expErr := p.consumeSeparatedDigits()
		// Reject malformed exponents with zero digits or stray separators such as `1e` or `1e_2`.
		if expErr != nil || expDigits == "" {
			return 0, fmt.Errorf("invalid numeric literal starting at %q", truncateSnippet(p.src[start:]))
		}
		clean.WriteString(expDigits)
	}
	// Reject identifier suffixes attached to numeric tokens (such as `123abc` or trailing `10_`).
	if p.pos < len(p.src) && isJSIdentPart(p.src[p.pos]) {
		return 0, fmt.Errorf("invalid numeric literal starting at %q", truncateSnippet(p.src[start:]))
	}
	val, err := strconv.ParseFloat(clean.String(), 64)
	// Reject non-finite or unparseable numeric tokens fail-closed.
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("invalid numeric literal %q", p.src[start:p.pos])
	}
	return val, nil
}

// consumeSeparatedDigits reads decimal digits allowing single `_` separators strictly between two digits.
func (p *tsLiteralParser) consumeSeparatedDigits() (string, error) {
	var digits strings.Builder
	prevUnderscore := false
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		// Accumulate decimal digits directly into the normalized number string.
		if ch >= '0' && ch <= '9' {
			digits.WriteByte(ch)
			prevUnderscore = false
			p.pos++
			continue
		}
		// Admit a single `_` separator only between digits; reject leading, consecutive, or trailing underscores.
		if ch == '_' {
			if digits.Len() == 0 || prevUnderscore {
				return "", errors.New("invalid numeric separator")
			}
			prevUnderscore = true
			p.pos++
			continue
		}
		break
	}
	// Fail closed when a numeric literal ends directly with a dangling underscore (such as `10_`).
	if prevUnderscore {
		return "", errors.New("trailing numeric separator")
	}
	return digits.String(), nil
}

// consumeOptionalAsConst skips zero or more trailing `as const` assertions on a static value.
func (p *tsLiteralParser) consumeOptionalAsConst() error {
	for {
		saved := p.pos
		if err := p.skipWSAndComments(); err != nil {
			return err
		}
		// Stop cleanly when no identifier follows the value.
		if p.pos >= len(p.src) || !isJSIdentStart(p.src[p.pos]) {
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
	if isJSIdentStart(ch) {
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
	for p.pos < len(p.src) && isJSIdentPart(p.src[p.pos]) {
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
		// Propagate unterminated block comment errors fail-closed.
		if err != nil {
			return err
		}
		// Advance past consumed comments and keep looping for adjacent whitespace/comments.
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
		// Unclosed block comments leave subsequent tokens ambiguous and must fail closed.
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
	// Truncate long excerpts so parser diagnostics stay scannable.
	if len(s) > 32 {
		return s[:32] + "..."
	}
	return s
}
