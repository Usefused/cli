package configfile

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// ProjectEnvelopeVersion identifies the v2 non-executing multi-file project payload.
	ProjectEnvelopeVersion = 2
	// MaxProjectFiles caps reachable source files per project envelope to match Engine bounds.
	MaxProjectFiles = 64
	// MaxProjectPathBytes bounds each normalized POSIX project-relative path.
	MaxProjectPathBytes = 256
	// MaxProjectGraphDepth bounds relative import nesting to prevent pathological graphs.
	MaxProjectGraphDepth = 16
	// MaxProjectTotalBytes matches Engine's 256 KiB aggregate source cap.
	MaxProjectTotalBytes = 256 * 1024
	// ContractsLockRelPath is the project-relative path of the dependency contract lockfile.
	ContractsLockRelPath = "fused/contracts.lock.json"
	// GeneratedDirRelPath is excluded from authored source bundles and owned by sync.
	GeneratedDirRelPath = "fused/generated"
	// MaxContractsLockBytes caps lockfile and manifest reads so a huge or special file cannot exhaust memory.
	MaxContractsLockBytes = 1024 * 1024
)

// ProjectRootKind distinguishes deployable apps from publishable cross-repo services.
type ProjectRootKind string

const (
	ProjectRootApp     ProjectRootKind = "app"
	ProjectRootService ProjectRootKind = "service"
)

// ProjectSourceFile carries one UTF-8 project-relative file inside a v2 envelope.
type ProjectSourceFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// ProjectSourceEnvelope is the canonical wire payload sent to Engine for v2 project plans.
type ProjectSourceEnvelope struct {
	Version    int                 `json:"version"`
	EntryPath  string              `json:"entry_path"`
	Files      []ProjectSourceFile `json:"files"`
	LockDigest string              `json:"lock_digest,omitempty"`
	SourceHash string              `json:"source_hash"`
}

// ProjectEntryMeta captures statically extracted identity hints without evaluating TypeScript.
type ProjectEntryMeta struct {
	Kind        ProjectRootKind
	Name        string
	Version     string
	Team        string
	Description string
	Bucket      string
}

// ProjectServiceSourceDecl captures a static defineServiceSource(...) declaration for sync.
type ProjectServiceSourceDecl struct {
	Name     string `json:"name"`
	FromKind string `json:"from_kind"`
	Location string `json:"location"`
	// Attach lists A2A/MCP surfaces (sorted by kind) attached onto the primary contract's version.
	Attach          []ServiceSourceSurface `json:"attach,omitempty"`
	AuthJSON        string                 `json:"auth_json,omitempty"`
	Headers         map[string]string      `json:"headers,omitempty"`
	SourceFile      string                 `json:"source_file"`
	HasAuth         bool                   `json:"has_auth,omitempty"`
	HasSecurity     bool                   `json:"has_security,omitempty"`
	HasHeaders      bool                   `json:"has_headers,omitempty"`
	RawAuthSpec     string                 `json:"-"`
	RawSecuritySpec string                 `json:"-"`
	ParseError      string                 `json:"-"`
}

// ProjectServiceRefDecl captures a static useService(...) reference for sync contract resolution.
type ProjectServiceRefDecl struct {
	Ref        string `json:"ref"`
	Version    string `json:"version,omitempty"`
	SourceFile string `json:"source_file"`
}

// ProjectAppRefDecl captures a static useApp(...) reference for sync public-export resolution.
type ProjectAppRefDecl struct {
	Name       string `json:"name"`
	Version    string `json:"version,omitempty"`
	Team       string `json:"team,omitempty"`
	SourceFile string `json:"source_file"`
}

// DiscoveredProject pairs a v2 entry envelope with metadata needed by CLI commands.
type DiscoveredProject struct {
	Meta     ProjectEntryMeta
	Envelope ProjectSourceEnvelope
}

// allowedProjectExternals restricts external imports strictly to pinned Fused and schema packages.
var allowedProjectExternals = map[string]bool{
	"@fused/unified-app": true,
	"@fused/services":    true,
	"@fused/operations":  true,
	"zod":                true,
	"zod/mini":           true,
}

var (
	v1BuildUnifiedAppPattern = regexp.MustCompile(`\bbuildUnifiedApp\s*\(`)
	v1FusedConfigPattern     = regexp.MustCompile(`(?m)^[ \t]*export[ \t]+const[ \t]+fusedConfig[ \t]*=`)
	exportDefaultAppPattern  = regexp.MustCompile(`\bexport\s+default\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`)
	importBindingsRe         = regexp.MustCompile(`(?s)\bimport\s*\{([^}]*)\}\s*from\s*["']([^"']+)["']`)
	safeConfigKeyPartPattern = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)
	// safeConfigKeyVersionPattern preserves '+' so SemVer build metadata (e.g. 1.0.0+build.1) matches Engine config_key.
	safeConfigKeyVersionPattern = regexp.MustCompile(`[^a-zA-Z0-9._+-]+`)
)

// IsAllowedProjectExternal reports whether a bare module specifier belongs to the pinned allowlist.
func IsAllowedProjectExternal(specifier string) bool {
	return allowedProjectExternals[specifier]
}

// DiscoverProjectEntries scans fused/apps/*.ts and fused/services/*.ts under rootDir.
// Helper modules without a default app(...) or service(...) export are skipped rather than treated as deployments.
func DiscoverProjectEntries(rootDir string) ([]DiscoveredProject, error) {
	absRoot, err := filepath.Abs(rootDir)
	// Absolute normalization ensures symlink checks and relative path derivation stay anchored.
	if err != nil {
		return nil, fmt.Errorf("resolve project root %q: %w", rootDir, err)
	}
	appsDir := filepath.Join(absRoot, "fused", "apps")
	servicesDir := filepath.Join(absRoot, "fused", "services")
	apps, err := discoverProjectKindDir(absRoot, appsDir, ProjectRootApp)
	// Surface structural errors immediately so partial discovery never feeds plan or sync.
	if err != nil {
		return nil, err
	}
	services, err := discoverProjectKindDir(absRoot, servicesDir, ProjectRootService)
	// Service root errors must stop discovery alongside app root errors.
	if err != nil {
		return nil, err
	}
	all := make([]DiscoveredProject, 0, len(apps)+len(services))
	all = append(all, apps...)
	all = append(all, services...)
	seenLower := make(map[string]string, len(all))
	for _, proj := range all {
		lower := strings.ToLower(proj.Envelope.EntryPath)
		// Reject case-colliding entries so behavior does not depend on host filesystem case sensitivity.
		if existing, exists := seenLower[lower]; exists && existing != proj.Envelope.EntryPath {
			return nil, fmt.Errorf("case-colliding project entry paths: %q and %q", existing, proj.Envelope.EntryPath)
		}
		seenLower[lower] = proj.Envelope.EntryPath
	}
	return all, nil
}

// discoverProjectKindDir reads direct *.ts candidates inside one root directory and skips helper modules.
func discoverProjectKindDir(absRoot, dir string, expectedKind ProjectRootKind) ([]DiscoveredProject, error) {
	// Reject a symlinked or non-directory fused/ parent before inspecting nested apps/ or services/.
	if ok, err := checkFusedDir(absRoot); err != nil {
		return nil, err
	} else if !ok {
		return nil, nil
	}
	// Reject a symlinked or non-directory apps/ or services/ root before reading entries.
	if ok, err := CheckNonSymlinkDir(dir, "project directory"); err != nil {
		return nil, err
	} else if !ok {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	// Enumeration errors must fail closed rather than omitting deployable roots.
	if err != nil {
		return nil, fmt.Errorf("read directory %q: %w", dir, err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var projects []DiscoveredProject
	for _, entry := range entries {
		name := entry.Name()
		// Skip subdirectories; only direct *.ts entries under fused/apps or fused/services are root candidates.
		if entry.IsDir() {
			continue
		}
		// Reject symlinks directly inside discovery roots before reading any content.
		if entry.Type()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("project file %q must not be a symlink", filepath.Join(dir, name))
		}
		// Ignore non-TypeScript files and declaration stubs so generated metadata cannot masquerade as roots.
		if !strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".d.ts") {
			continue
		}
		fullPath := filepath.Join(dir, name)
		data, _, readErr := ReadRegularFileBounded(fullPath, MaxProjectTotalBytes)
		// Unreadable, non-regular, or oversized candidate files stop discovery so broken roots are never skipped silently.
		if readErr != nil {
			return nil, fmt.Errorf("read %q: %w", fullPath, readErr)
		}
		// Reject retired v1 buildUnifiedApp / fusedConfig syntax explicitly with migration guidance.
		if err := rejectLegacyV1UnifiedAppSyntax(data, fullPath); err != nil {
			return nil, err
		}
		rootKind, ok := detectDefaultProjectRootKind(data)
		// Helper modules without a default app(...) or service(...) export are intentionally skipped as standalone roots.
		if !ok {
			continue
		}
		// Keep app and service roots strictly in their canonical directories.
		if rootKind != expectedKind {
			return nil, fmt.Errorf("file %q exports default %s(...), expected %s(...) in this directory", fullPath, rootKind, expectedKind)
		}
		proj, buildErr := ReadProjectFromEntry(absRoot, fullPath)
		// Graph validation errors must surface immediately during discovery.
		if buildErr != nil {
			return nil, buildErr
		}
		projects = append(projects, *proj)
	}
	return projects, nil
}

// ParseProjectEntryFile infers the project root from a file path and parses it into a ParsedConfig carrying a v2 envelope.
func ParseProjectEntryFile(entryPath string) (*ParsedConfig, error) {
	absEntry, err := filepath.Abs(entryPath)
	// Resolve relative CLI arguments before checking symlink ancestry and locating the project root.
	if err != nil {
		return nil, fmt.Errorf("resolve entry path %q: %w", entryPath, err)
	}
	// Reject retired .tsx entry files cleanly with guidance toward v2 .ts roots.
	if strings.HasSuffix(strings.ToLower(absEntry), ".tsx") {
		data, _, readErr := ReadRegularFileBounded(absEntry, MaxProjectTotalBytes)
		// Preserve the specific v1 migration hint whenever the regular file uses legacy buildUnifiedApp syntax.
		if readErr == nil {
			if v1Err := rejectLegacyV1UnifiedAppSyntax(data, entryPath); v1Err != nil {
				return nil, v1Err
			}
		}
		return nil, fmt.Errorf("unexpected extension in %q: v2 Fused projects use .ts files under fused/apps/*.ts (export default app(...)) or fused/services/*.ts (export default service(...))", entryPath)
	}
	rootDir := inferProjectRoot(absEntry)
	proj, err := ReadProjectFromEntry(rootDir, absEntry)
	// Bubble reader validation failures directly so plan/validate fail before any network request.
	if err != nil {
		return nil, err
	}
	return newParsedProjectConfig(*proj, entryPath), nil
}

// newParsedProjectConfig wraps a discovered v2 TypeScript project entry into a ParsedConfig preserving its root kind and digests.
func newParsedProjectConfig(proj DiscoveredProject, configPath string) *ParsedConfig {
	meta := proj.Meta
	env := proj.Envelope
	return &ParsedConfig{
		Kind:        projectConfigKind(meta.Kind),
		Path:        configPath,
		ConfigKey:   projectConfigKey(meta, env.EntryPath),
		SourceHash:  env.SourceHash,
		Project:     &env,
		ProjectMeta: &meta,
	}
}

// projectConfigKind maps a discovered TypeScript root kind onto its CLI config routing kind.
func projectConfigKind(rootKind ProjectRootKind) ConfigKind {
	// Route service(...) roots to published-service plan/publish endpoints rather than Unified App endpoints.
	if rootKind == ProjectRootService {
		return KindPublishedService
	}
	return KindUnifiedApp
}

// inferProjectRoot locates the enclosing project directory containing a fused/ folder, defaulting to the entry file's parent.
func inferProjectRoot(absEntry string) string {
	dir := filepath.Dir(absEntry)
	for {
		// Standard layout places entries at <root>/fused/apps/<name>.ts or <root>/fused/services/<name>.ts.
		if filepath.Base(dir) == "fused" {
			return filepath.Dir(dir)
		}
		// Stop walking when a directory already contains a fused/ child so nested standalone projects remain bounded.
		if info, err := os.Stat(filepath.Join(dir, "fused")); err == nil && info.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		// Filesystem root terminates upward search without looping.
		if parent == dir {
			return filepath.Dir(absEntry)
		}
		dir = parent
	}
}

// ReadProjectFromEntry statically collects an entry file and ONLY its reachable relative imports under rootDir.
func ReadProjectFromEntry(rootDir, entryPath string) (*DiscoveredProject, error) {
	absRoot, err := filepath.Abs(rootDir)
	// Normalize root before any prefix comparison or symlink walk.
	if err != nil {
		return nil, fmt.Errorf("resolve project root %q: %w", rootDir, err)
	}
	absEntry, err := filepath.Abs(entryPath)
	// Normalize entry path consistently with rootDir.
	if err != nil {
		return nil, fmt.Errorf("resolve entry path %q: %w", entryPath, err)
	}
	relEntry, err := validatedTargetWithinRoot(absRoot, absEntry)
	// Entry files must remain strictly inside rootDir without symlink traversal.
	if err != nil {
		return nil, err
	}
	// Enforce excluded directory/file rules on the entry itself as well as transitive imports.
	if isExcludedProjectPath(relEntry) {
		return nil, fmt.Errorf("entry file %q is in an excluded path", relEntry)
	}
	// Enforce allowed source extension on the entry file.
	if !isAllowedProjectSourceExt(relEntry) {
		return nil, fmt.Errorf("unexpected extension for project entry %q; use .ts", relEntry)
	}
	entryData, _, err := ReadRegularFileBounded(absEntry, MaxProjectTotalBytes)
	// Unreadable, non-regular, or oversized entry files cannot yield a valid project envelope.
	if err != nil {
		return nil, fmt.Errorf("read entry %q: %w", relEntry, err)
	}
	// Reject retired v1 buildUnifiedApp / fusedConfig syntax before graph walking.
	if err := rejectLegacyV1UnifiedAppSyntax(entryData, relEntry); err != nil {
		return nil, err
	}
	kind, ok := detectDefaultProjectRootKind(entryData)
	// Direct entry parsing requires a default app(...) or service(...) declaration so helpers cannot deploy alone.
	if !ok {
		return nil, fmt.Errorf("entry file %q must export default app(...) or export default service(...); helper modules cannot be deployed standalone", relEntry)
	}
	// Enforce canonical root directory ownership on explicit -f paths to match directory discovery invariants.
	if strings.HasPrefix(relEntry, "fused/apps/") && kind != ProjectRootApp {
		return nil, fmt.Errorf("file %q exports default %s(...), expected %s(...) in this directory", relEntry, kind, ProjectRootApp)
	}
	// Prevent app(...) roots inside fused/services/ from bypassing directory validation when selected via -f.
	if strings.HasPrefix(relEntry, "fused/services/") && kind != ProjectRootService {
		return nil, fmt.Errorf("file %q exports default %s(...), expected %s(...) in this directory", relEntry, kind, ProjectRootService)
	}
	collector := &projectCollector{
		absRoot:   absRoot,
		files:     make(map[string]string),
		lowerSeen: make(map[string]string),
		state:     make(map[string]visitState),
	}
	// Walk reachable relative imports depth-first with cycle, symlink, extension, and bound checks.
	if err := collector.visit(relEntry, 0, nil); err != nil {
		return nil, err
	}
	files := make([]ProjectSourceFile, 0, len(collector.files))
	for p, content := range collector.files {
		files = append(files, ProjectSourceFile{Path: p, Content: content})
	}
	// Strict UTF-8 path sorting makes the envelope and digest independent of filesystem order.
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	lockDigest, err := readContractsLockDigest(absRoot)
	// Surface malformed/symlinked lockfiles instead of silently dropping lock pinning from sibling LockDigest.
	if err != nil {
		return nil, err
	}
	meta := extractProjectEntryMeta(entryData, kind)
	envelope := ProjectSourceEnvelope{
		Version:    ProjectEnvelopeVersion,
		EntryPath:  relEntry,
		Files:      files,
		LockDigest: lockDigest,
		SourceHash: ComputeProjectSourceHash(ProjectEnvelopeVersion, relEntry, lockDigest, files),
	}
	return &DiscoveredProject{Meta: meta, Envelope: envelope}, nil
}

type visitState uint8

const (
	visitUnvisited visitState = iota
	visitVisiting
	visitDone
)

type projectCollector struct {
	absRoot    string
	files      map[string]string
	lowerSeen  map[string]string
	state      map[string]visitState
	totalBytes int
}

// visit reads one validated project file, records it, and recursively follows its static relative imports.
func (c *projectCollector) visit(relPath string, depth int, stack []string) error {
	// Guard graph depth to bound recursion and compiler work.
	if depth > MaxProjectGraphDepth {
		return fmt.Errorf("project import graph exceeds maximum depth of %d at %q", MaxProjectGraphDepth, relPath)
	}
	// Cycle detection catches self-imports and mutual cycles before sending anything to Engine.
	if c.state[relPath] == visitVisiting {
		cycle := append(append([]string(nil), stack...), relPath)
		return fmt.Errorf("import cycle detected: %s", strings.Join(cycle, " -> "))
	}
	// Already validated modules need not be re-read across diamond import graphs.
	if c.state[relPath] == visitDone {
		return nil
	}
	// Reject non-UTF-8 paths before case-folding, sorting, hashing, or JSON serialization.
	if !utf8.ValidString(relPath) {
		return fmt.Errorf("project file path %q must be valid UTF-8", relPath)
	}
	// Reject path lengths exceeding Engine's envelope constraint.
	if len(relPath) > MaxProjectPathBytes {
		return fmt.Errorf("project file path %q exceeds maximum length of %d bytes", relPath, MaxProjectPathBytes)
	}
	// Enforce excluded directories and credential filenames before opening the file.
	if isExcludedProjectPath(relPath) {
		return fmt.Errorf("import target %q is excluded from project source bundles", relPath)
	}
	// Guard against case collisions across platforms.
	lower := strings.ToLower(relPath)
	if existing, exists := c.lowerSeen[lower]; exists && existing != relPath {
		return fmt.Errorf("case collision detected between %q and %q", existing, relPath)
	}
	c.lowerSeen[lower] = relPath
	// Enforce maximum file count before allocating buffers.
	if len(c.files) >= MaxProjectFiles {
		return fmt.Errorf("project exceeds maximum of %d reachable files", MaxProjectFiles)
	}
	// Confirm every ancestor and leaf component is a non-symlink strictly inside absRoot.
	validatedRel, err := ValidatedRelPathWithinRoot(c.absRoot, relPath)
	if err != nil {
		return err
	}
	absPath := filepath.Join(c.absRoot, filepath.FromSlash(validatedRel))
	// Bound the read strictly to the remaining aggregate byte budget so oversized files cannot spike memory.
	remaining := int64(MaxProjectTotalBytes - c.totalBytes)
	data, _, err := ReadRegularFileBounded(absPath, remaining)
	// Surface missing, symlinked, non-regular, or oversize files explicitly without producing a partial envelope.
	if err != nil {
		// Map the aggregate-size sentinel to the existing user-facing error phrasing.
		if errors.Is(err, errFileExceedsMaxBytes) {
			return fmt.Errorf("project exceeds maximum aggregate size of %d bytes", MaxProjectTotalBytes)
		}
		return fmt.Errorf("read %q: %w", relPath, err)
	}
	// Only valid UTF-8 without NUL bytes may travel inside JSON project envelopes.
	if !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0 {
		return fmt.Errorf("project source %q must be valid UTF-8 text without NUL bytes", relPath)
	}
	// Enforce the 256 KiB aggregate byte cap matching Engine before upload.
	if c.totalBytes+len(data) > MaxProjectTotalBytes {
		return fmt.Errorf("project exceeds maximum aggregate size of %d bytes", MaxProjectTotalBytes)
	}
	// Reject retired v1 syntax in any reachable module as well as the entry.
	if err := rejectLegacyV1UnifiedAppSyntax(data, relPath); err != nil {
		return err
	}
	specifiers, err := scanStaticImports(data, relPath)
	// Dynamic imports or malformed import syntax fail closed.
	if err != nil {
		return err
	}
	c.totalBytes += len(data)
	c.files[relPath] = string(data)
	c.state[relPath] = visitVisiting
	nextStack := append(stack, relPath)
	for _, spec := range specifiers {
		resolved, isExternal, resolveErr := c.resolveSpecifier(relPath, spec)
		// Any disallowed external package, escape, symlink, or unexpected extension aborts collection.
		if resolveErr != nil {
			return resolveErr
		}
		// Pinned external modules are supplied by Engine rather than bundled from disk.
		if isExternal {
			continue
		}
		// Recursively validate and include reachable local TypeScript modules.
		if err := c.visit(resolved, depth+1, nextStack); err != nil {
			return err
		}
	}
	c.state[relPath] = visitDone
	return nil
}

// resolveSpecifier validates one import/export specifier as either a pinned external or an in-root .ts file.
func (c *projectCollector) resolveSpecifier(containingRel, spec string) (resolvedRel string, isExternal bool, err error) {
	// Reject empty specifiers and embedded control/NUL bytes immediately.
	if spec == "" || strings.ContainsAny(spec, "\x00\r\n") {
		return "", false, fmt.Errorf("invalid import specifier %q in %q", spec, containingRel)
	}
	// Reject URL schemes such as file:// or https:// so remote code cannot be referenced.
	if strings.Contains(spec, "://") || strings.HasPrefix(spec, "node:") {
		return "", false, fmt.Errorf("disallowed import specifier %q in %q", spec, containingRel)
	}
	// Reject backslashes to avoid cross-platform separator confusion or traversal smuggling.
	if strings.Contains(spec, "\\") {
		return "", false, fmt.Errorf("import specifier %q in %q must use POSIX '/' separators", spec, containingRel)
	}
	// Reject absolute filesystem paths immediately.
	if strings.HasPrefix(spec, "/") || IsWindowsAbsPath(spec) {
		return "", false, fmt.Errorf("absolute import path %q in %q is not allowed", spec, containingRel)
	}
	// Relative imports are resolved against the containing file inside the project root.
	if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") {
		return c.resolveRelativeImport(containingRel, spec)
	}
	// Bare specifiers are allowed ONLY when matching the pinned Fused/zod module list.
	if !IsAllowedProjectExternal(spec) {
		return "", false, fmt.Errorf("disallowed external import %q in %q; allowed modules: @fused/unified-app, @fused/services, @fused/operations, zod, zod/mini", spec, containingRel)
	}
	return "", true, nil
}

// resolveRelativeImport resolves a relative specifier to one existing non-symlink .ts file inside absRoot.
func (c *projectCollector) resolveRelativeImport(containingRel, spec string) (string, bool, error) {
	baseDir := path.Dir(containingRel)
	joined := path.Clean(path.Join(baseDir, spec))
	// Reject escapes outside the project root after POSIX cleaning.
	if joined == "." || joined == ".." || strings.HasPrefix(joined, "../") || strings.HasPrefix(joined, "/") {
		return "", false, fmt.Errorf("relative import %q in %q escapes project root", spec, containingRel)
	}
	// Reject excluded targets such as node_modules, fused/generated, and credential files explicitly.
	if isExcludedProjectPath(joined) {
		return "", false, fmt.Errorf("relative import %q in %q references excluded path %q", spec, containingRel, joined)
	}
	// Reject explicit non-.ts extensions (including .js, .mjs, .cjs, .json, .tsx, .d.ts).
	if hasUnexpectedExplicitExtension(joined) {
		return "", false, fmt.Errorf("unexpected extension in import %q from %q; only .ts modules are allowed", spec, containingRel)
	}
	candidates := []string{joined}
	// Allow extensionless relative imports resolving to .ts or /index.ts only.
	if !strings.HasSuffix(joined, ".ts") {
		candidates = []string{joined + ".ts", joined + "/index.ts"}
	}
	for _, candidate := range candidates {
		absCandidate := filepath.Join(c.absRoot, filepath.FromSlash(candidate))
		// Validate symlink ancestry before accepting any matching candidate.
		info, err := os.Lstat(absCandidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", false, fmt.Errorf("inspect import %q from %q: %w", spec, containingRel, err)
		}
		// Reject symlinked import targets instead of following them outside the root.
		if info.Mode()&os.ModeSymlink != 0 {
			return "", false, fmt.Errorf("import target %q from %q must not be a symlink", candidate, containingRel)
		}
		// Skip directories when checking an extensionless candidate so /index.ts is tried next.
		if info.IsDir() {
			continue
		}
		// Double-check excluded paths after extension resolution (e.g. .d.ts or generated file).
		if isExcludedProjectPath(candidate) {
			return "", false, fmt.Errorf("relative import %q in %q references excluded path %q", spec, containingRel, candidate)
		}
		// Confirm the resolved path remains strictly within absRoot with zero symlink ancestors.
		if _, err := ValidatedRelPathWithinRoot(c.absRoot, candidate); err != nil {
			return "", false, err
		}
		return candidate, false, nil
	}
	return "", false, fmt.Errorf("unresolved relative import %q in %q", spec, containingRel)
}

// errFileExceedsMaxBytes marks a bounded read that crossed its caller-provided byte ceiling.
var errFileExceedsMaxBytes = errors.New("file exceeds maximum allowed size")

// CheckNonSymlinkDir verifies that dir, when present, is a real non-symlink directory.
// It returns (false, nil) when dir is absent so callers can treat optional directories as empty.
func CheckNonSymlinkDir(dir, label string) (bool, error) {
	info, err := os.Lstat(dir)
	// Absent directories are valid for optional project or generated roots.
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

// checkFusedDir verifies that <absRoot>/fused, when present, is a real non-symlink directory.
func checkFusedDir(absRoot string) (bool, error) {
	return CheckNonSymlinkDir(filepath.Join(absRoot, "fused"), "project directory")
}

// ReadRegularFileBounded verifies filePath is a regular non-symlink file and reads at most maxBytes+1 bytes,
// returning the file contents and Lstat metadata so callers avoid redundant stat calls.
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
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	openedInfo, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	// Re-verify the opened descriptor matches the Lstat inode and remains a regular file to narrow TOCTOU races.
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		return nil, nil, fmt.Errorf("%q changed during inspection or is not a regular file", filePath)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	// Exceeding maxBytes signals an oversized file without having buffered its full contents.
	if int64(len(data)) > maxBytes {
		return nil, nil, fmt.Errorf("%w (%d bytes)", errFileExceedsMaxBytes, maxBytes)
	}
	return data, info, nil
}

// validatedTargetWithinRoot converts absTarget into a root-relative POSIX path and delegates symlink checks.
func validatedTargetWithinRoot(absRoot, absTarget string) (string, error) {
	cleanRoot := filepath.Clean(absRoot)
	cleanTarget := filepath.Clean(absTarget)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	// Reject targets that cannot be expressed relative to the project root.
	if err != nil {
		return "", fmt.Errorf("path %q is outside project root %q", absTarget, absRoot)
	}
	// Reject the root itself or any upward traversal segment before converting to POSIX format.
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path %q escapes project root %q", absTarget, absRoot)
	}
	return ValidatedRelPathWithinRoot(cleanRoot, filepath.ToSlash(rel))
}

// ValidatedRelPathWithinRoot verifies rel is a clean, non-escaping relative POSIX path inside root
// with no symlink ancestor or leaf components. Missing leaf/subdirectories are allowed so callers
// can validate destination paths before creating them; callers reading existing files should also
// check regularity via os.Lstat or ReadRegularFileBounded.
func ValidatedRelPathWithinRoot(root, rel string) (string, error) {
	// Reject empty strings, non-UTF-8 sequences, and embedded NUL bytes to match JSON and hash invariants.
	if strings.TrimSpace(rel) == "" || !utf8.ValidString(rel) || strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("invalid empty, non-UTF-8, or NUL-containing relative path %q", rel)
	}
	// Reject backslashes so Windows-style separators cannot smuggle traversal segments past POSIX cleaning.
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

// isAllowedProjectSourceExt accepts plain .ts files while rejecting .d.ts and every other extension.
func isAllowedProjectSourceExt(relPath string) bool {
	return strings.HasSuffix(relPath, ".ts") && !strings.HasSuffix(relPath, ".d.ts")
}

// hasUnexpectedExplicitExtension flags explicit non-.ts extensions (and .d.ts) on import specifiers.
func hasUnexpectedExplicitExtension(joined string) bool {
	base := path.Base(joined)
	// Declaration files are ambient types, never executable project modules.
	if strings.HasSuffix(base, ".d.ts") {
		return true
	}
	ext := path.Ext(base)
	// Extensionless imports resolve later to .ts or /index.ts.
	if ext == "" || ext == ".ts" {
		return false
	}
	return true
}

// IsWindowsAbsPath rejects drive-letter absolute paths like C:/foo or C:\foo even on Unix hosts.
func IsWindowsAbsPath(spec string) bool {
	return len(spec) >= 3 && ((spec[0] >= 'a' && spec[0] <= 'z') || (spec[0] >= 'A' && spec[0] <= 'Z')) && spec[1] == ':' && (spec[2] == '/' || spec[2] == '\\')
}

// isExcludedProjectPath blocks generated artifacts, dependencies, git metadata, and credential files from envelopes.
func isExcludedProjectPath(relPath string) bool {
	normalized := strings.ToLower(path.Clean(relPath))
	// Exclude fused/generated and anything underneath it because sync owns those artifacts.
	if normalized == GeneratedDirRelPath || strings.HasPrefix(normalized, GeneratedDirRelPath+"/") {
		return true
	}
	segments := strings.Split(normalized, "/")
	for _, seg := range segments {
		// Dependencies and VCS directories never belong in uploaded source bundles.
		if seg == "node_modules" || seg == ".git" {
			return true
		}
	}
	base := path.Base(normalized)
	// Exclude common secret and credential file patterns so secrets cannot leak into Engine plans.
	if base == ".env" || strings.HasPrefix(base, ".env.") ||
		strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key") ||
		strings.HasSuffix(base, ".p12") || strings.HasSuffix(base, ".pfx") ||
		strings.HasSuffix(base, ".jks") ||
		base == "credentials.json" || base == "secrets.json" ||
		base == "secrets.yaml" || base == "secrets.yml" ||
		strings.HasPrefix(base, "fused.credentials") {
		return true
	}
	return false
}

// readContractsLockDigest computes the SHA-256 digest of fused/contracts.lock.json when present.
func readContractsLockDigest(absRoot string) (string, error) {
	// Reject a symlinked or non-directory fused/ parent before inspecting the lockfile beneath it.
	if ok, err := checkFusedDir(absRoot); err != nil {
		return "", err
	} else if !ok {
		return "", nil
	}
	lockPath := filepath.Join(absRoot, filepath.FromSlash(ContractsLockRelPath))
	data, _, err := ReadRegularFileBounded(lockPath, MaxContractsLockBytes)
	// Projects that have not yet run fused-cli sync may omit the lockfile.
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	// Surface symlinked, non-regular, unreadable, or oversized lockfiles rather than silently dropping pin integrity.
	if err != nil {
		return "", fmt.Errorf("read %s: %w", ContractsLockRelPath, err)
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ComputeProjectSourceHash returns the canonical SHA-256 source-set digest matching
// execution/src/virtual_fs.ts (computeSourceSetDigest) and Engine's
// ComputeCanonicalProjectSourceHash byte-for-byte. Envelope metadata (version, entryPath,
// and lockDigest) are accepted for signature compatibility and intentionally excluded
// because they travel as sibling fields on ProjectSourceEnvelope rather than inside the
// source-set hash.
func ComputeProjectSourceHash(version int, entryPath, lockDigest string, files []ProjectSourceFile) string {
	_ = version
	_ = entryPath
	_ = lockDigest
	sorted := append([]ProjectSourceFile(nil), files...)
	// Go compares strings lexicographically by raw UTF-8 bytes, matching compareUtf8 for valid UTF-8 paths.
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	h := sha256.New()
	for _, f := range sorted {
		// Go's len returns UTF-8 byte length, matching Node's Buffer.byteLength so multi-byte boundaries never collide.
		_, _ = fmt.Fprintf(h, "%d:%s\n%d:%s\n", len(f.Path), f.Path, len(f.Content), f.Content)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// rejectLegacyV1UnifiedAppSyntax rejects v1 buildUnifiedApp and fusedConfig files with a v2 migration hint.
func rejectLegacyV1UnifiedAppSyntax(source []byte, relPath string) error {
	masked := maskTypeScript(source, true)
	// Retired fusedConfig exports are replaced by v2 app(...) declarations under fused/apps/*.ts.
	if v1FusedConfigPattern.Match(masked) {
		return fmt.Errorf("v1 fusedConfig in %q is no longer supported; move your app to fused/apps/<name>.ts using export default app(...)", relPath)
	}
	// Retired buildUnifiedApp calls are replaced by v2 app(...) declarations under fused/apps/*.ts.
	if v1BuildUnifiedAppPattern.Match(masked) {
		return fmt.Errorf("v1 buildUnifiedApp({ config }) in %q is no longer supported; move your app to fused/apps/<name>.ts using export default app(...)", relPath)
	}
	return nil
}

// detectDefaultProjectRootKind identifies export default app(...) or service(...) on comment/string-masked source.
// It also honors simple local aliases imported from @fused/unified-app or @fused/services.
func detectDefaultProjectRootKind(source []byte) (ProjectRootKind, bool) {
	masked := maskTypeScript(source, true)
	matches := exportDefaultAppPattern.FindAllSubmatch(masked, -1)
	// Zero or ambiguous default exports cannot form a standalone deployment root.
	if len(matches) != 1 {
		return "", false
	}
	callee := string(matches[0][1])
	// Direct canonical names match even in minimal snippets without explicit import lines.
	if callee == "app" {
		return ProjectRootApp, true
	}
	if callee == "service" {
		return ProjectRootService, true
	}
	// Also support aliased imports such as `import { app as myApp } from "@fused/unified-app"`.
	if kind, ok := findAliasedRootImport(source, callee); ok {
		return kind, true
	}
	return "", false
}

// findAliasedRootImport maps a local identifier to app or service when imported from the corresponding pinned module.
func findAliasedRootImport(source []byte, localName string) (ProjectRootKind, bool) {
	imports := parseImportBindings(source)
	for _, b := range imports {
		// Only exact matches from the pinned Fused modules confer root identity.
		if b.local != localName {
			continue
		}
		if b.pkg == "@fused/unified-app" && b.imported == "app" {
			return ProjectRootApp, true
		}
		if b.pkg == "@fused/services" && b.imported == "service" {
			return ProjectRootService, true
		}
	}
	return "", false
}

type importBinding struct {
	pkg      string
	imported string
	local    string
}

// parseImportBindings extracts named import bindings from @fused/unified-app and @fused/services statically.
func parseImportBindings(source []byte) []importBinding {
	var out []importBinding
	for _, m := range importBindingsRe.FindAllSubmatch(maskTypeScript(source, false), -1) {
		pkg := string(m[2])
		// Ignore unrelated packages when resolving Fused root aliases.
		if pkg != "@fused/unified-app" && pkg != "@fused/services" {
			continue
		}
		for _, part := range strings.Split(string(m[1]), ",") {
			part = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(part), "type "))
			if part == "" {
				continue
			}
			fields := strings.Fields(part)
			// Handle `imported as local` as well as bare `imported`.
			if len(fields) == 3 && fields[1] == "as" {
				out = append(out, importBinding{pkg: pkg, imported: fields[0], local: fields[2]})
			} else if len(fields) == 1 {
				out = append(out, importBinding{pkg: pkg, imported: fields[0], local: fields[0]})
			}
		}
	}
	return out
}

// regexPrecedingKeywords lists JS/TS keywords after which a leading '/' begins a regex literal rather than division.
var regexPrecedingKeywords = map[string]bool{
	"return": true, "throw": true, "case": true, "default": true,
	"typeof": true, "void": true, "delete": true, "in": true,
	"instanceof": true, "new": true, "of": true, "yield": true,
	"await": true, "else": true, "do": true, "export": true,
}

// maskTypeScript blanks comments and regex literals while optionally blanking string/template literal text.
// Template interpolation expressions (${...}) always remain live code so dynamic imports or nested syntax
// inside template literals are never hidden from static security scans.
func maskTypeScript(source []byte, maskStrings bool) []byte {
	out := append([]byte(nil), source...)
	const (
		lexCode = iota
		lexLineComment
		lexBlockComment
		lexSingleQuote
		lexDoubleQuote
		lexTemplate
		lexRegex
	)
	state := lexCode
	// Track nested '{' depth inside each active template interpolation so matching '}' returns to lexTemplate.
	var templateExprBraces []int
	// Track whether '/' in lexCode starts a regex literal instead of a division operator.
	regexAllowed := true
	inRegexCharClass := false

	for i := 0; i < len(source); i++ {
		ch := source[i]
		switch state {
		case lexCode:
			// Line and block comments are always blanked while preserving byte offsets and newlines.
			if ch == '/' && i+1 < len(source) && source[i+1] == '/' {
				state = lexLineComment
				out[i], out[i+1] = ' ', ' '
				i++
				continue
			}
			if ch == '/' && i+1 < len(source) && source[i+1] == '*' {
				state = lexBlockComment
				out[i], out[i+1] = ' ', ' '
				i++
				continue
			}
			// Distinguish regex literals from division using the preceding token class.
			if ch == '/' && regexAllowed {
				state = lexRegex
				inRegexCharClass = false
				out[i] = ' '
				continue
			}
			// Enter quoted or template string states, blanking delimiter bytes only when maskStrings is requested.
			if ch == '\'' || ch == '"' || ch == '`' {
				if maskStrings {
					out[i] = ' '
				}
				switch ch {
				case '\'':
					state = lexSingleQuote
				case '"':
					state = lexDoubleQuote
				case '`':
					state = lexTemplate
				}
				continue
			}
			// Keep whitespace transparent to regexAllowed so `return /a/` matches properly.
			if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
				continue
			}
			// Track object braces nested inside template `${...}` expressions.
			if ch == '{' {
				if len(templateExprBraces) > 0 {
					templateExprBraces[len(templateExprBraces)-1]++
				}
				regexAllowed = true
				continue
			}
			if ch == '}' {
				// Return to lexTemplate when closing the outermost brace of a `${...}` interpolation.
				if len(templateExprBraces) > 0 {
					if templateExprBraces[len(templateExprBraces)-1] == 0 {
						templateExprBraces = templateExprBraces[:len(templateExprBraces)-1]
						if maskStrings {
							out[i] = ' '
						}
						state = lexTemplate
						continue
					}
					templateExprBraces[len(templateExprBraces)-1]--
				}
				regexAllowed = true
				continue
			}
			// Identifiers update regexAllowed based on whether they are expression-preceding keywords.
			if isIdentStart(ch) {
				start := i
				for i+1 < len(source) && isIdentPart(source[i+1]) {
					i++
				}
				regexAllowed = regexPrecedingKeywords[string(source[start:i+1])]
				continue
			}
			// Numeric literals can only be followed by division, never a regex literal.
			if ch >= '0' && ch <= '9' {
				for i+1 < len(source) && (isIdentPart(source[i+1]) || source[i+1] == '.') {
					i++
				}
				regexAllowed = false
				continue
			}
			// Closing grouping delimiters generally precede binary operators rather than regex literals.
			if ch == ')' || ch == ']' {
				regexAllowed = false
				continue
			}
			// Operators and statement punctuation allow a following regex literal.
			regexAllowed = true

		case lexLineComment:
			// Preserve newlines so line-anchored checks keep accurate coordinates.
			if ch == '\n' {
				state = lexCode
			} else {
				out[i] = ' '
			}

		case lexBlockComment:
			// Close block comments only on matching `*/` so `/*/` cannot self-close.
			if ch == '*' && i+1 < len(source) && source[i+1] == '/' {
				out[i], out[i+1] = ' ', ' '
				i++
				state = lexCode
			} else if ch != '\n' {
				out[i] = ' '
			}

		case lexRegex:
			// Unescaped newlines cannot occur inside a JS regex literal; recover defensively to lexCode.
			if ch == '\n' || ch == '\r' {
				state = lexCode
				regexAllowed = true
				continue
			}
			out[i] = ' '
			// Skip escaped characters so `\/`, `\[`, and `\\` never prematurely terminate the literal.
			if ch == '\\' && i+1 < len(source) && source[i+1] != '\n' && source[i+1] != '\r' {
				i++
				out[i] = ' '
				continue
			}
			// Slashes inside `[...]` character classes do not terminate the regex literal.
			if ch == '[' {
				inRegexCharClass = true
			} else if ch == ']' {
				inRegexCharClass = false
			} else if ch == '/' && !inRegexCharClass {
				state = lexCode
				regexAllowed = false
			}

		case lexSingleQuote, lexDoubleQuote:
			if maskStrings {
				out[i] = ' '
			}
			// Keep escaped delimiters inside their enclosing string literal.
			if ch == '\\' && i+1 < len(source) {
				i++
				if maskStrings {
					out[i] = ' '
				}
				continue
			}
			if (state == lexSingleQuote && ch == '\'') || (state == lexDoubleQuote && ch == '"') {
				state = lexCode
				regexAllowed = false
			}

		case lexTemplate:
			// Enter live-code mode on `${` so interpolated expressions are scanned instead of masked.
			if ch == '$' && i+1 < len(source) && source[i+1] == '{' {
				if maskStrings {
					out[i], out[i+1] = ' ', ' '
				}
				i++
				templateExprBraces = append(templateExprBraces, 0)
				state = lexCode
				regexAllowed = true
				continue
			}
			if maskStrings {
				out[i] = ' '
			}
			// Preserve escaped backticks and escaped `${` sequences inside template text.
			if ch == '\\' && i+1 < len(source) {
				i++
				if maskStrings {
					out[i] = ' '
				}
				continue
			}
			if ch == '`' {
				state = lexCode
				regexAllowed = false
			}
		}
	}
	return out
}

var (
	dynamicImportRe       = regexp.MustCompile(`\bimport\s*\(`)
	requireCallRe         = regexp.MustCompile(`\brequire\s*\(`)
	exportDefaultHeaderRe = regexp.MustCompile(`(?s)\bexport\s+default\s+(?:app|service|[A-Za-z_$][A-Za-z0-9_$]*)\s*\(\s*["']([^"']+)["']\s*,\s*\{`)
)

// scanStaticImports rejects dynamic import()/require() and extracts static import/export module specifiers.
func scanStaticImports(source []byte, relPath string) ([]string, error) {
	masked := maskTypeScript(source, true)
	// Reject dynamic import() calls anywhere in live code (ignoring property accesses like foo.import()).
	for _, match := range dynamicImportRe.FindAllIndex(masked, -1) {
		if isPropertyAccess(masked, match[0]) {
			continue
		}
		return nil, fmt.Errorf("dynamic import() is not allowed in %q", relPath)
	}
	// Reject CommonJS require() calls because v2 projects use static ESM imports only.
	for _, match := range requireCallRe.FindAllIndex(masked, -1) {
		if isPropertyAccess(masked, match[0]) {
			continue
		}
		return nil, fmt.Errorf("require() is not allowed in %q; use static ESM imports", relPath)
	}
	// Extract static ESM specifiers from comment- and regex-stripped source with string literals preserved.
	stripped := maskTypeScript(source, false)
	// Use a statement-aware token scanner so `import ... from "x"`, `import "x"`, and `export ... from "x"` match without crossing ASI boundaries.
	var specifiers []string
	seen := make(map[string]bool)
	for _, m := range scanESMModuleSpecifiers(stripped) {
		if !seen[m] {
			seen[m] = true
			specifiers = append(specifiers, m)
		}
	}
	return specifiers, nil
}

// isPropertyAccess reports whether the identifier starting at idx is preceded by a dot member operator.
func isPropertyAccess(masked []byte, idx int) bool {
	j := idx - 1
	for j >= 0 && (masked[j] == ' ' || masked[j] == '\t' || masked[j] == '\n' || masked[j] == '\r') {
		j--
	}
	return j >= 0 && masked[j] == '.'
}

// scanESMModuleSpecifiers tokenizes import/export statements without executing code or confusing string contents.
func scanESMModuleSpecifiers(stripped []byte) []string {
	var specs []string
	n := len(stripped)
	i := 0
	for i < n {
		// Skip string literals outside import/export headers so quoted code examples cannot introduce dependencies.
		if stripped[i] == '\'' || stripped[i] == '"' || stripped[i] == '`' {
			i = skipQuotedLiteral(stripped, i)
			continue
		}
		if isIdentStart(stripped[i]) {
			start := i
			for i < n && isIdentPart(stripped[i]) {
				i++
			}
			word := string(stripped[start:i])
			// Only top-level/statement import and export keywords can introduce static module specifiers.
			if (word == "import" || word == "export") && !isPropertyAccess(stripped, start) {
				if spec, next, ok := readImportExportSpecifier(stripped, i, word == "import"); ok {
					specs = append(specs, spec)
					i = next
					continue
				}
			}
			continue
		}
		i++
	}
	return specs
}

// readImportExportSpecifier parses a single static import or re-export declaration without crossing statement boundaries.
func readImportExportSpecifier(src []byte, pos int, isImport bool) (string, int, bool) {
	// Re-exports only accept `export [type] { ... } from "..."` and `export [type] * [as id] from "..."`.
	// Tight matching prevents ASI statements like `export const x = 1\nimport "lodash"` from swallowing the next line.
	if !isImport {
		return readReExportSpecifier(src, pos)
	}
	return readImportSpecifier(src, pos)
}

// readReExportSpecifier matches strictly `export [type] * [as name] from "spec"` or `export [type] { ... } from "spec"`.
func readReExportSpecifier(src []byte, pos int) (string, int, bool) {
	pos = skipWS(src, pos)
	// Skip optional `type` modifier in `export type { ... } from "..."` or `export type * from "..."`.
	if word, next, ok := readIdentAt(src, pos); ok && word == "type" {
		pos = skipWS(src, next)
	}
	// Re-exports permit bare `export * from "..."`, so namespace aliases remain optional.
	return readModuleClauseAndFrom(src, pos, false)
}

// readImportSpecifier matches valid static ESM import forms without crossing into following statements.
func readImportSpecifier(src []byte, pos int) (string, int, bool) {
	n := len(src)
	pos = skipWS(src, pos)
	// Side-effect import: `import "./setup"`.
	if pos < n && (src[pos] == '"' || src[pos] == '\'') {
		return readStringLiteral(src, pos)
	}
	// Handle optional `type` modifier when followed by a clause rather than `from`.
	if word, next, ok := readIdentAt(src, pos); ok && word == "type" {
		afterType := skipWS(src, next)
		// Preserve `type` as a default binding identifier when written `import type from "mod"`.
		if afterType < n {
			nextWord, _, nextIsIdent := readIdentAt(src, afterType)
			// Only consume `type` as a modifier when the following token is not the `from` keyword.
			if !nextIsIdent || nextWord != "from" {
				pos = afterType
			}
		}
	}
	// Parse at most: [defaultIdent] [',' (* as ns | { ... })] 'from' "spec".
	if word, next, ok := readIdentAt(src, pos); ok && word != "from" {
		pos = skipWS(src, next)
		// A trailing comma chains a namespace or named binding clause after the default import.
		if pos < n && src[pos] == ',' {
			pos = skipWS(src, pos+1)
		} else {
			return readFromStringSpecifier(src, pos)
		}
	}
	// Static imports require an explicit `as <alias>` on namespace `*` clauses.
	return readModuleClauseAndFrom(src, pos, true)
}

// readModuleClauseAndFrom parses either a namespace (`* [as id]`) or named (`{ ... }`) ESM clause
// followed by `from "spec"`. Callers set requireAlias=true for imports because bare `*` is valid only in re-exports.
func readModuleClauseAndFrom(src []byte, pos int, requireAlias bool) (string, int, bool) {
	// Reject EOF before a namespace star or named specifier block begins.
	if pos >= len(src) {
		return "", pos, false
	}
	switch src[pos] {
	case '*':
		pos = skipWS(src, pos+1)
		word, next, ok := readIdentAt(src, pos)
		// Parse optional (for export) or mandatory (for import) `as <alias>` namespace binding.
		if ok && word == "as" {
			pos = skipWS(src, next)
			// Reject dangling `as` keywords without an alias identifier.
			if _, idEnd, idOK := readIdentAt(src, pos); !idOK {
				return "", pos, false
			} else {
				pos = skipWS(src, idEnd)
			}
		} else if requireAlias {
			// Static ESM forbids bare `import * from "mod"` without an `as` namespace binding.
			return "", pos, false
		}
		return readFromStringSpecifier(src, pos)
	case '{':
		closePos, ok := skipBalancedBraceClause(src, pos)
		// Abort on unclosed specifier blocks so scanning cannot spill past the current statement.
		if !ok {
			return "", pos, false
		}
		return readFromStringSpecifier(src, skipWS(src, closePos))
	default:
		// Reject any clause that does not begin with a namespace or named binding block before `from`.
		return "", pos, false
	}
}

// readIdentAt reads one ASCII/JS identifier starting at pos without consuming surrounding whitespace.
func readIdentAt(src []byte, pos int) (string, int, bool) {
	if pos >= len(src) || !isIdentStart(src[pos]) {
		return "", pos, false
	}
	end := pos + 1
	for end < len(src) && isIdentPart(src[end]) {
		end++
	}
	return string(src[pos:end]), end, true
}

// readFromStringSpecifier expects the keyword `from` immediately followed by a single- or double-quoted specifier.
func readFromStringSpecifier(src []byte, pos int) (string, int, bool) {
	word, next, ok := readIdentAt(src, pos)
	// Reject clauses that do not proceed directly to `from` so scanning cannot cross statement boundaries.
	if !ok || word != "from" {
		return "", pos, false
	}
	specPos := skipWS(src, next)
	// Static ESM module specifiers must be single- or double-quoted literals, never expressions or templates.
	if specPos < len(src) && (src[specPos] == '"' || src[specPos] == '\'') {
		return readStringLiteral(src, specPos)
	}
	return "", specPos, false
}

// skipBalancedBraceClause advances past a balanced `{ ... }` import/export specifier block, respecting quotes.
func skipBalancedBraceClause(src []byte, pos int) (int, bool) {
	if pos >= len(src) || src[pos] != '{' {
		return pos, false
	}
	depth := 0
	for pos < len(src) {
		ch := src[pos]
		// Skip quoted strings inside specifier lists so braces inside string literals do not affect depth.
		if ch == '\'' || ch == '"' || ch == '`' {
			pos = skipQuotedLiteral(src, pos)
			continue
		}
		if ch == '{' {
			depth++
		} else if ch == '}' {
			depth--
			if depth == 0 {
				return pos + 1, true
			}
		}
		pos++
	}
	return pos, false
}

// skipQuotedLiteral advances past a single-, double-, or backtick-quoted string literal respecting escapes and `${...}`.
func skipQuotedLiteral(src []byte, pos int) int {
	end, _ := skipQuotedLiteralClosed(src, pos)
	return end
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

// readStringLiteral decodes a single- or double-quoted JS/TS string literal via the shared escape-aware literal decoder.
func readStringLiteral(src []byte, pos int) (string, int, bool) {
	return decodeQuotedTSString(src, pos)
}

// skipWS advances past ASCII whitespace characters.
func skipWS(src []byte, pos int) int {
	for pos < len(src) && (src[pos] == ' ' || src[pos] == '\t' || src[pos] == '\n' || src[pos] == '\r') {
		pos++
	}
	return pos
}

// isIdentStart reports whether b can begin a TypeScript identifier.
func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$'
}

// isIdentPart reports whether b can continue a TypeScript identifier.
func isIdentPart(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

// extractProjectEntryMeta statically reads identity fields from `export default app("name", { ... }, ...)`.
func extractProjectEntryMeta(source []byte, kind ProjectRootKind) ProjectEntryMeta {
	meta := ProjectEntryMeta{Kind: kind}
	stripped := maskTypeScript(source, false)
	match := exportDefaultHeaderRe.FindSubmatchIndex(stripped)
	// Keep minimal metadata when an entry uses a non-literal options object; Engine validates full semantics.
	if match == nil {
		return meta
	}
	meta.Name = string(stripped[match[2]:match[3]])
	optsStart := match[1] - 1
	optsEnd := matchingBraceEnd(maskTypeScript(source, true), optsStart)
	// Limit option scanning strictly to the direct options object literal so nested properties cannot override identity.
	if optsEnd <= optsStart {
		return meta
	}
	optsText := stripped[optsStart+1 : optsEnd]
	for _, m := range findTopLevelObjectStringFields(optsText) {
		switch m.key {
		case "version":
			meta.Version = m.value
		case "team":
			meta.Team = m.value
		case "description":
			meta.Description = m.value
		case "bucket":
			meta.Bucket = m.value
		}
	}
	return meta
}

type objectStringField struct {
	key   string
	value string
}

// readObjectStringValue reads `: "value"` immediately following a top-level object property key.
func readObjectStringValue(objBody []byte, afterKey int) (string, int, bool) {
	n := len(objBody)
	after := skipWS(objBody, afterKey)
	// Only direct colon-separated literal strings match; computed or non-string values are skipped.
	if after >= n || objBody[after] != ':' {
		return "", afterKey, false
	}
	valStart := skipWS(objBody, after+1)
	if valStart >= n || (objBody[valStart] != '\'' && objBody[valStart] != '"') {
		return "", afterKey, false
	}
	return readStringLiteral(objBody, valStart)
}

// findTopLevelObjectStringFields extracts direct `key: "value"` pairs at brace depth 0.
func findTopLevelObjectStringFields(objBody []byte) []objectStringField {
	var fields []objectStringField
	depth := 0
	i := 0
	n := len(objBody)
	for i < n {
		ch := objBody[i]
		if ch == '\'' || ch == '"' || ch == '`' {
			// At depth 0, quoted property names may start a top-level string field.
			if depth == 0 && (ch == '\'' || ch == '"') {
				if key, next, ok := readStringLiteral(objBody, i); ok {
					if val, end, valOK := readObjectStringValue(objBody, next); valOK {
						fields = append(fields, objectStringField{key: key, value: val})
						i = end
						continue
					}
				}
			}
			i = skipQuotedLiteral(objBody, i)
			continue
		}
		switch ch {
		case '{', '[', '(':
			depth++
			i++
		case '}', ']', ')':
			if depth > 0 {
				depth--
			}
			i++
		default:
			if depth == 0 && isIdentStart(ch) {
				start := i
				for i < n && isIdentPart(objBody[i]) {
					i++
				}
				key := string(objBody[start:i])
				if val, end, valOK := readObjectStringValue(objBody, i); valOK {
					fields = append(fields, objectStringField{key: key, value: val})
					i = end
					continue
				}
				continue
			}
			i++
		}
	}
	return fields
}

// matchingBraceEnd finds the closing brace index matching openIdx on masked source bytes.
func matchingBraceEnd(masked []byte, openIdx int) int {
	if openIdx < 0 || openIdx >= len(masked) || masked[openIdx] != '{' {
		return -1
	}
	depth := 0
	for i := openIdx; i < len(masked); i++ {
		switch masked[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// projectConfigKey builds a deterministic receipt identity safe for .fused/.state filenames.
func projectConfigKey(meta ProjectEntryMeta, entryPath string) string {
	name := strings.TrimSpace(meta.Name)
	// Fallback to the entry filename stem when name is not a static literal.
	if name == "" {
		base := strings.TrimSuffix(path.Base(entryPath), ".ts")
		name = safeConfigKeyPartPattern.ReplaceAllString(base, "-")
	} else {
		name = safeConfigKeyPartPattern.ReplaceAllString(name, "-")
	}
	prefix := string(KindUnifiedApp)
	// Distinguish publishable service roots from deployable app roots.
	if meta.Kind == ProjectRootService {
		prefix = "service"
	}
	// Preserve SemVer '+' build metadata so config_key matches Engine while remaining safe for receipt filenames.
	if ver := strings.TrimSpace(meta.Version); ver != "" {
		return fmt.Sprintf("%s:%s:%s", prefix, name, safeConfigKeyVersionPattern.ReplaceAllString(ver, "-"))
	}
	return fmt.Sprintf("%s:%s", prefix, name)
}

var (
	useServiceRe = regexp.MustCompile(`\buseService\s*\(\s*["']([^"']+)["']`)
	useAppRe     = regexp.MustCompile(`\buseApp\s*\(\s*["']([^"']+)["']`)
)

// ExtractAndValidateProjectDeclarations extracts defineServiceSource, useService, and useApp declarations
// and fails closed if any defineServiceSource call contains invalid protocols, templated headers, or dynamic expressions.
func ExtractAndValidateProjectDeclarations(files []ProjectSourceFile) ([]ProjectServiceSourceDecl, []ProjectServiceRefDecl, []ProjectAppRefDecl, error) {
	sources, svcRefs, appRefs := ExtractProjectDeclarations(files)
	// Reject malformed, dynamic, conflicting, or template-header service source declarations immediately.
	if err := ValidateServiceSourceDecls(sources); err != nil {
		return nil, nil, nil, err
	}
	return sources, svcRefs, appRefs, nil
}

// ExtractProjectDeclarations statically scans project files for defineServiceSource, useService, and useApp references.
func ExtractProjectDeclarations(files []ProjectSourceFile) ([]ProjectServiceSourceDecl, []ProjectServiceRefDecl, []ProjectAppRefDecl) {
	var sources []ProjectServiceSourceDecl
	var serviceRefs []ProjectServiceRefDecl
	var appRefs []ProjectAppRefDecl
	seenSourceFingerprint := make(map[string]string)
	seenSvc := make(map[string]bool)
	seenApp := make(map[string]bool)

	for _, f := range files {
		rawBytes := []byte(f.Content)
		stripped := maskTypeScript(rawBytes, false)
		masked := maskTypeScript(rawBytes, true)

		// Extract defineServiceSource("name", { from, auth?, security?, headers? }) across both full and shorthand forms.
		for _, decl := range extractFileServiceSources(rawBytes, stripped, masked, f.Path) {
			// Retain invalid declarations verbatim so downstream validation surfaces their exact ParseError.
			if decl.ParseError != "" {
				sources = append(sources, decl)
				continue
			}
			fingerprint := serviceSourceFingerprint(decl)
			// Flag conflicting definitions under the same name (across resolved location, headers, auth, or security)
			// instead of silently dropping the second declaration.
			if prev, exists := seenSourceFingerprint[decl.Name]; exists {
				if prev != fingerprint {
					decl.ParseError = fmt.Sprintf("conflicting defineServiceSource definition for %q", decl.Name)
					sources = append(sources, decl)
				}
				continue
			}
			seenSourceFingerprint[decl.Name] = fingerprint
			sources = append(sources, decl)
		}

		// Extract useService("ref" | "ref@version", { version?: "..." }).
		for _, m := range useServiceRe.FindAllSubmatchIndex(stripped, -1) {
			ref, inlineVer := splitInlineVersionedRef(string(stripped[m[2]:m[3]]))
			explicitVer := extractOptionalSecondArgVersion(stripped, masked, m[1])
			for _, version := range effectiveRefVersions(inlineVer, explicitVer) {
				key := ref + "\x00" + version
				// Deduplicate identical (ref, version) pairs across repeated useService calls in the project.
				if !seenSvc[key] {
					seenSvc[key] = true
					serviceRefs = append(serviceRefs, ProjectServiceRefDecl{Ref: ref, Version: version, SourceFile: f.Path})
				}
			}
		}

		// Extract useApp("name" | "name@version", { version?: "...", team?: "..." }).
		for _, m := range useAppRe.FindAllSubmatchIndex(stripped, -1) {
			name, inlineVer := splitInlineVersionedRef(string(stripped[m[2]:m[3]]))
			explicitVer, team := extractOptionalSecondArgVersionTeam(stripped, masked, m[1])
			for _, version := range effectiveRefVersions(inlineVer, explicitVer) {
				key := name + "\x00" + version + "\x00" + team
				// Deduplicate identical (name, version, team) tuples across repeated useApp calls in the project.
				if !seenApp[key] {
					seenApp[key] = true
					appRefs = append(appRefs, ProjectAppRefDecl{Name: name, Version: version, Team: team, SourceFile: f.Path})
				}
			}
		}
	}

	sort.Slice(sources, func(i, j int) bool {
		// Sort primarily by service source name, breaking ties deterministically by declaring file path.
		if sources[i].Name != sources[j].Name {
			return sources[i].Name < sources[j].Name
		}
		return sources[i].SourceFile < sources[j].SourceFile
	})
	sort.Slice(serviceRefs, func(i, j int) bool {
		// Sort service refs deterministically by ref and version for stable GraphQL queries.
		if serviceRefs[i].Ref != serviceRefs[j].Ref {
			return serviceRefs[i].Ref < serviceRefs[j].Ref
		}
		return serviceRefs[i].Version < serviceRefs[j].Version
	})
	sort.Slice(appRefs, func(i, j int) bool {
		// Sort app refs deterministically by name and version for stable GraphQL queries.
		if appRefs[i].Name != appRefs[j].Name {
			return appRefs[i].Name < appRefs[j].Name
		}
		return appRefs[i].Version < appRefs[j].Version
	})
	return sources, serviceRefs, appRefs
}

// splitInlineVersionedRef splits an optional trailing "@version" selector while preserving leading "@scope/name".
func splitInlineVersionedRef(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	at := strings.LastIndex(trimmed, "@")
	// Ignore missing or leading '@' characters so scoped names like "@acme/jira" stay intact when unversioned.
	if at <= 0 {
		return trimmed, ""
	}
	base := strings.TrimSpace(trimmed[:at])
	ver := strings.TrimSpace(trimmed[at+1:])
	// Keep malformed dangling '@' references whole so downstream validation rejects them explicitly.
	if base == "" || ver == "" {
		return trimmed, ""
	}
	return base, ver
}

// effectiveRefVersions merges inline "@version" and explicit `{ version }` pins, preserving conflicts so sync rejects them.
func effectiveRefVersions(inlineVer, explicitVer string) []string {
	// Return both versions when inline and explicit pins disagree so sync's conflict check fails closed.
	if inlineVer != "" && explicitVer != "" && inlineVer != explicitVer {
		return []string{inlineVer, explicitVer}
	}
	// Prefer the populated pin when at most one version source was specified.
	if inlineVer != "" {
		return []string{inlineVer}
	}
	return []string{explicitVer}
}

// extractFileServiceSources scans one comment/string-masked TypeScript file for defineServiceSource(...) calls.
func extractFileServiceSources(rawSource, stripped, masked []byte, filePath string) []ProjectServiceSourceDecl {
	callees := resolveDefineServiceSourceCallees(rawSource)
	var out []ProjectServiceSourceDecl
	n := len(masked)
	for i := 0; i < n; i++ {
		// Skip non-identifier bytes when scanning for defineServiceSource call sites.
		if !isIdentStart(masked[i]) {
			continue
		}
		// Avoid matching substrings inside a longer identifier token.
		if i > 0 && isIdentPart(masked[i-1]) {
			continue
		}
		ident, identEnd, ok := readIdentAt(masked, i)
		// Skip positions that failed to form a complete identifier token.
		if !ok {
			continue
		}
		// Advance the outer loop cursor to the end of the current identifier token.
		start := i
		i = identEnd - 1
		// Ignore unrelated identifiers that are not bound to defineServiceSource.
		if !callees[ident] {
			continue
		}
		// Ignore member calls such as `registry.defineServiceSource(...)` and local `function defineServiceSource(...)` defs.
		if isPropertyAccess(masked, start) || isPrecededByKeyword(masked, start, "function") {
			continue
		}
		openParen := skipWS(masked, identEnd)
		// Ignore bare identifier references (such as imports or re-exports) that are not call expressions.
		if openParen >= n || masked[openParen] != '(' {
			continue
		}
		// Ignore `import { defineServiceSource }` or type signatures where `(` is absent; here `(` starts a call.
		closeParen := matchingParenEnd(stripped, openParen)
		// Record unterminated call expressions explicitly so sync fails closed rather than skipping them.
		if closeParen <= openParen {
			out = append(out, ProjectServiceSourceDecl{
				SourceFile: filePath,
				ParseError: "unterminated defineServiceSource(...) call",
			})
			break
		}
		rawArgs := string(stripped[openParen+1 : closeParen])
		out = append(out, parseDefineServiceSourceCall(rawArgs, filePath))
		i = closeParen
	}
	return out
}

// resolveDefineServiceSourceCallees returns local identifier names bound to defineServiceSource from @fused/services.
func resolveDefineServiceSourceCallees(rawSource []byte) map[string]bool {
	callees := map[string]bool{"defineServiceSource": true}
	for _, b := range parseImportBindings(rawSource) {
		// Honor aliased imports like `import { defineServiceSource as defSrc } from "@fused/services"`.
		if b.pkg == "@fused/services" && b.imported == "defineServiceSource" && b.local != "" {
			callees[b.local] = true
		}
	}
	return callees
}

// isPrecededByKeyword reports whether the token at idx is immediately preceded by the given ASCII keyword.
func isPrecededByKeyword(masked []byte, idx int, keyword string) bool {
	end := idx
	for end > 0 && (masked[end-1] == ' ' || masked[end-1] == '\t' || masked[end-1] == '\n' || masked[end-1] == '\r') {
		end--
	}
	start := end - len(keyword)
	// Reject when there are too few preceding bytes or when the keyword is part of a longer identifier.
	if start < 0 || (start > 0 && isIdentPart(masked[start-1])) {
		return false
	}
	return string(masked[start:end]) == keyword
}

// matchingParenEnd finds the closing ')' index matching openIdx on comment-stripped source bytes while skipping strings.
func matchingParenEnd(stripped []byte, openIdx int) int {
	// Require openIdx to point directly at '(' before counting nested parentheses.
	if openIdx < 0 || openIdx >= len(stripped) || stripped[openIdx] != '(' {
		return -1
	}
	depth := 0
	for i := openIdx; i < len(stripped); i++ {
		ch := stripped[i]
		// Skip quoted and template literals so embedded parentheses never skew call boundary detection.
		if ch == '\'' || ch == '"' || ch == '`' {
			end, closed := skipQuotedLiteralClosed(stripped, i)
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

// extractOptionalSecondArgVersion reads an optional literal version from `, { version: "..." })`.
func extractOptionalSecondArgVersion(stripped, masked []byte, afterFirstArg int) string {
	v, _ := extractOptionalSecondArgVersionTeam(stripped, masked, afterFirstArg)
	return v
}

// extractOptionalSecondArgVersionTeam reads optional literal version and team fields from the second options argument.
func extractOptionalSecondArgVersionTeam(stripped, masked []byte, afterFirstArg int) (string, string) {
	pos := skipWS(stripped, afterFirstArg)
	if pos >= len(stripped) || stripped[pos] != ',' {
		return "", ""
	}
	pos = skipWS(stripped, pos+1)
	if pos >= len(stripped) || stripped[pos] != '{' {
		return "", ""
	}
	end := matchingBraceEnd(masked, pos)
	if end <= pos {
		return "", ""
	}
	var version, team string
	for _, kv := range findTopLevelObjectStringFields(stripped[pos+1 : end]) {
		if kv.key == "version" {
			version = kv.value
		} else if kv.key == "team" {
			team = kv.value
		}
	}
	return version, team
}
