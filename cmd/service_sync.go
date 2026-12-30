package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// serviceSyncOptions holds validated options for pulling active Engine services into fused/services/*.ts.
type serviceSyncOptions struct {
	dir      string
	services []string
	check    bool
}

// serviceSyncReport is the structured JSON output returned by `fused-cli service sync --json`.
type serviceSyncReport struct {
	Added     []string `json:"added"`
	Updated   []string `json:"updated"`
	Unchanged []string `json:"unchanged"`
	Files     []string `json:"files"`
	Checked   bool     `json:"checked"`
}

// workspaceSyncSnapshot keeps one complete non-secret Engine read reusable across all synced service modules.
type workspaceSyncSnapshot struct {
	Services            []api.WorkspaceService
	Profiles            []api.WorkspaceConnectionProfile
	Visibility          map[string]api.ServiceVisibility
	VersionsByServiceID map[string][]api.ServiceVersion
}

// serviceSyncSelection pairs one selected remote service with whether explicit @<version> filters narrowed it.
type serviceSyncSelection struct {
	service        api.WorkspaceService
	pinnedVersions bool
}

// workspaceSyncServiceRequest aggregates repeated exact-version selectors before one service is projected.
type workspaceSyncServiceRequest struct {
	service     api.WorkspaceService
	allVersions bool
	versions    []string
	seenVersion map[string]bool
}

// existingServiceSyncFile holds one parsed TypeScript service module already on disk under fused/services/.
type existingServiceSyncFile struct {
	absPath string
	relPath string
	raw     []byte
	decl    configfile.ServiceSourceDecl
}

// preparedServiceSyncWrite captures one validated TypeScript module write and its pre-write diff classification.
type preparedServiceSyncWrite struct {
	key        string
	absPath    string
	relPath    string
	rendered   []byte
	status     serviceSyncChange
	existed    bool
	priorBytes []byte
	priorMode  os.FileMode
}

// serviceSyncChange classifies how a target fused/services/<slug>.ts file changes during sync.
type serviceSyncChange int

const (
	serviceSyncUnchanged serviceSyncChange = iota
	serviceSyncAdded
	serviceSyncUpdated
)

var serviceSyncCmd = &cobra.Command{
	Use:   "sync [service-slug...]",
	Short: "Pull active workspace services from Engine into fused/services/*.ts",
	Long: `Pulls active workspace services from Engine into declarative TypeScript modules
under fused/services/<slug>.ts without modifying Engine state or deleting local files.

Omit positional arguments ('fused-cli service sync') to pull all active workspace
services. Pass one or more service slugs or version selectors (for example
'fused-cli service sync stripe github' or 'fused-cli service sync stripe@2026-09-30.endive')
to pull only those active services.

When fused/services/<slug>.ts already exists, locally authored fields (spec 'from',
'auth', 'security', 'headers', 'cache', 'after', and 'deprecations') are preserved
while Engine-owned fields ('serviceId', 'version'/'versions', 'ownerTeam', 'public',
'executionPolicy', and 'connectionProfiles') are refreshed cleanly.`,
	Args: cobra.ArbitraryArgs,
	RunE: WithTelemetry("cli.service.sync", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return executeServiceSyncCommand(cmd, args)
	}),
}

// init registers action-local flags on `fused-cli service sync`.
func init() {
	serviceSyncCmd.Flags().String("dir", ".", "Project root directory containing fused/services/")
	serviceSyncCmd.Flags().Bool("check", false, "Report which fused/services/*.ts files would be added, updated, or unchanged without writing")
	addJSONOutputFlag(serviceSyncCmd)
}

// executeServiceSyncCommand reads flags, creates the Engine API client, runs sync, and formats output.
func executeServiceSyncCommand(cmd *cobra.Command, args []string) error {
	dir, err := cmd.Flags().GetString("dir")
	// Propagate flag read errors fail-closed.
	if err != nil {
		return err
	}
	checkOnly, err := cmd.Flags().GetBool("check")
	// Propagate flag read errors fail-closed.
	if err != nil {
		return err
	}
	// Reject blank --dir values instead of silently defaulting to an unexpected directory.
	if strings.TrimSpace(dir) == "" {
		return errors.New("--dir must be a non-empty directory path")
	}
	client, err := getAPIClient()
	// Require valid Engine credentials before inspecting or writing local service modules.
	if err != nil {
		return err
	}
	report, err := runServiceSync(cmd.Context(), client, serviceSyncOptions{
		dir:      dir,
		services: args,
		check:    checkOnly,
	})
	// Surface snapshot, selector, parse, or write failures directly with no partial writes.
	if err != nil {
		return err
	}
	// Emit structured JSON when --json was requested.
	if wantsJSON(cmd) {
		return writeJSON(cmd, report)
	}
	return printServiceSyncReport(cmd, report)
}

// runServiceSync pulls selected (or all active) workspace services from Engine into fused/services/<slug>.ts.
func runServiceSync(ctx context.Context, client *api.Client, opts serviceSyncOptions) (serviceSyncReport, error) {
	report := serviceSyncReport{
		Added:     []string{},
		Updated:   []string{},
		Unchanged: []string{},
		Files:     []string{},
		Checked:   opts.check,
	}
	// Require a non-nil API client so callers cannot silently produce an empty report.
	if client == nil {
		return report, errors.New("service sync requires an authenticated Engine API client")
	}
	dir := strings.TrimSpace(opts.dir)
	// Default empty programmatic dir to the current working directory.
	if dir == "" {
		dir = "."
	}
	absRoot, err := filepath.Abs(dir)
	// Fail closed if the target project root cannot be canonicalized.
	if err != nil {
		return report, fmt.Errorf("resolve --dir %q: %w", opts.dir, err)
	}
	// Require an existing directory for --dir so typos do not materialize unexpected trees.
	if info, statErr := os.Stat(absRoot); statErr != nil {
		return report, fmt.Errorf("stat --dir %q: %w", opts.dir, statErr)
	} else if !info.IsDir() {
		return report, fmt.Errorf("--dir %q is not a directory", opts.dir)
	}

	existingFiles, err := discoverExistingServiceSyncFiles(absRoot)
	// Invalid or duplicate existing fused/services/*.ts files must be repaired before syncing.
	if err != nil {
		return report, err
	}
	snapshot, err := fetchWorkspaceSyncSnapshot(client)
	// Complete remote membership, profiles, visibility, and owned versions are required before rendering.
	if err != nil {
		return report, err
	}
	selections, err := selectServiceSyncTargets(opts.services, snapshot)
	// Reject inactive services, inactive versions, or ambiguous references fail-closed.
	if err != nil {
		return report, err
	}
	selectedServices := make([]api.WorkspaceService, 0, len(selections))
	for _, sel := range selections {
		selectedServices = append(selectedServices, sel.service)
	}
	profiles, err := workspaceProfilesForServices(snapshot.Profiles, selectedServices, snapshot.Services)
	// Preserve integrity validation for profiles referencing inactive versions.
	if err != nil {
		return report, err
	}
	writes, err := planServiceSyncWrites(absRoot, existingFiles, selections, snapshot, profiles)
	// Stop before writing any file if canonical keys, filenames, rendering, or round-trip validation fail.
	if err != nil {
		return report, err
	}

	for _, w := range writes {
		report.Files = append(report.Files, w.relPath)
		// Classify each target service deterministically by exact byte diff against existing content.
		switch w.status {
		case serviceSyncAdded:
			report.Added = append(report.Added, w.key)
		case serviceSyncUpdated:
			report.Updated = append(report.Updated, w.key)
		default:
			report.Unchanged = append(report.Unchanged, w.key)
		}
	}
	sort.Strings(report.Added)
	sort.Strings(report.Updated)
	sort.Strings(report.Unchanged)
	sort.Strings(report.Files)

	// Read-only --check mode reports planned changes without touching the filesystem.
	if opts.check {
		return report, nil
	}

	// Atomically write all added/updated service modules with rollback on any error.
	if err := commitServiceSyncWrites(writes); err != nil {
		return report, err
	}
	// Ensure fused/generated/services.d.ts and fused/tsconfig.json exist when at least one service was synced.
	if len(writes) > 0 {
		supportAnchor := filepath.Join(absRoot, "fused", "services", "index.ts")
		// Propagate support-file installation errors rather than leaving missing IDE types silently.
		if _, supportErr := ensureServiceSupportFiles(supportAnchor); supportErr != nil {
			return report, supportErr
		}
	}
	recordServiceSyncAudit(ctx, report, len(profiles))
	return report, nil
}

// discoverExistingServiceSyncFiles scans and validates every fused/services/**/*.ts module under absRoot.
func discoverExistingServiceSyncFiles(absRoot string) ([]existingServiceSyncFile, error) {
	servicesRoot := filepath.Join(absRoot, "fused", "services")
	info, err := os.Stat(servicesRoot)
	// Missing fused/services/ is valid for a fresh workspace sync.
	if os.IsNotExist(err) {
		return nil, nil
	}
	// Surface unreadable directory errors fail-closed.
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", servicesRoot, err)
	}
	// Reject a non-directory file occupying fused/services.
	if !info.IsDir() {
		return nil, fmt.Errorf("%s exists and is not a directory", servicesRoot)
	}
	var tsPaths []string
	walkErr := filepath.WalkDir(servicesRoot, func(p string, d fs.DirEntry, walkErr error) error {
		// Propagate directory traversal errors immediately.
		if walkErr != nil {
			return walkErr
		}
		// Skip nested directories while continuing recursion.
		if d.IsDir() {
			return nil
		}
		// Only inspect regular TypeScript modules (excluding declaration files).
		if strings.HasSuffix(strings.ToLower(d.Name()), ".ts") && !strings.HasSuffix(strings.ToLower(d.Name()), ".d.ts") {
			tsPaths = append(tsPaths, p)
		}
		return nil
	})
	if walkErr != nil {
		return nil, fmt.Errorf("walk %s: %w", servicesRoot, walkErr)
	}
	sort.Strings(tsPaths)

	files := make([]existingServiceSyncFile, 0, len(tsPaths))
	ownerBySlug := make(map[string]string, len(tsPaths))
	ownerByID := make(map[string]string, len(tsPaths))
	for _, absPath := range tsPaths {
		raw, readErr := os.ReadFile(absPath)
		// Reject unreadable local service files before syncing.
		if readErr != nil {
			return nil, fmt.Errorf("read %s: %w", absPath, readErr)
		}
		rel, relErr := filepath.Rel(absRoot, absPath)
		// Compute a clean slash-normalized path for diagnostics and report output.
		if relErr != nil {
			rel = absPath
		}
		rel = filepath.ToSlash(rel)
		// Validate full workspace lowering semantics on every existing service module.
		if _, parseErr := configfile.Parse(raw, rel); parseErr != nil {
			return nil, parseErr
		}
		decl, declErr := configfile.ParseServiceModuleDecl(raw, rel)
		// Propagate declaration syntax errors fail-closed.
		if declErr != nil {
			return nil, declErr
		}
		if decl.ParseError != "" {
			return nil, fmt.Errorf("%s: %s", rel, decl.ParseError)
		}
		slug := decl.EffectiveSlug()
		// Reject duplicate canonical slug ownership across local service modules before writing.
		if prev, dup := ownerBySlug[slug]; dup {
			return nil, fmt.Errorf("workspace service %s is declared in both %s and %s", slug, prev, rel)
		}
		ownerBySlug[slug] = rel
		// Reject duplicate immutable serviceId ownership across local service modules.
		if sid := strings.TrimSpace(decl.ServiceID); sid != "" {
			if prev, dup := ownerByID[sid]; dup {
				return nil, fmt.Errorf("workspace service %s (serviceId %s) is declared in both %s and %s", slug, sid, prev, rel)
			}
			ownerByID[sid] = rel
		}
		files = append(files, existingServiceSyncFile{
			absPath: absPath,
			relPath: rel,
			raw:     raw,
			decl:    decl,
		})
	}
	return files, nil
}

// selectServiceSyncTargets returns all active remote services when args is empty, or resolves named selectors fail-closed.
func selectServiceSyncTargets(refs []string, snapshot workspaceSyncSnapshot) ([]serviceSyncSelection, error) {
	// No positional arguments selects every active workspace service in deterministic canonical order.
	if len(refs) == 0 {
		selections := make([]serviceSyncSelection, 0, len(snapshot.Services))
		for _, svc := range snapshot.Services {
			selections = append(selections, serviceSyncSelection{service: svc, pinnedVersions: false})
		}
		return selections, nil
	}
	return resolveServiceSyncSelection(refs, snapshot)
}

// resolveServiceSyncSelection resolves named `<slug>[@<version>]` arguments against the active Engine snapshot.
func resolveServiceSyncSelection(refs []string, snapshot workspaceSyncSnapshot) ([]serviceSyncSelection, error) {
	requests := make(map[string]*workspaceSyncServiceRequest)
	order := make([]string, 0, len(refs))
	for _, rawRef := range refs {
		selector, selectorErr := parseServiceSelector(rawRef, false)
		// Validate selector syntax before comparing against remote services.
		if selectorErr != nil {
			return nil, selectorErr
		}
		ref := selector.name
		matches := make([]api.WorkspaceService, 0, 1)
		for _, service := range snapshot.Services {
			key, keyErr := workspaceServiceConfigKey(service, snapshot.Visibility)
			// Missing Registry slug identity is a snapshot integrity failure, not a non-match.
			if keyErr != nil {
				return nil, keyErr
			}
			// Match exact case-insensitive service ID, display name, ServiceSlug, or canonical Registry key.
			if strings.EqualFold(ref, service.ServiceID) ||
				strings.EqualFold(ref, service.ServiceName) ||
				strings.EqualFold(ref, service.ServiceSlug) ||
				strings.EqualFold(ref, key) {
				matches = append(matches, service)
			}
		}
		// Only active workspace services can be synced locally.
		if len(matches) == 0 {
			return nil, fmt.Errorf("workspace service %q is not active", ref)
		}
		// Ambiguous display names require a canonical slug or immutable service ID.
		if len(matches) > 1 {
			return nil, fmt.Errorf("workspace service %q is ambiguous; use a canonical slug or service ID", ref)
		}
		service := matches[0]
		request := requests[service.ServiceID]
		// Record first-seen ordering per unique remote service.
		if request == nil {
			request = &workspaceSyncServiceRequest{service: service, seenVersion: map[string]bool{}}
			requests[service.ServiceID] = request
			order = append(order, service.ServiceID)
		}
		// An unversioned selector widens scope to every active version of this service.
		if selector.version == "" {
			request.allVersions = true
			request.versions = nil
			continue
		}
		// Once all active versions are selected, narrower selectors cannot shrink scope.
		if request.allVersions {
			continue
		}
		// Deduplicate repeated exact version pins while preserving caller order.
		if !request.seenVersion[selector.version] {
			request.versions = append(request.versions, selector.version)
			request.seenVersion[selector.version] = true
		}
	}

	selected := make([]serviceSyncSelection, 0, len(order))
	for _, serviceID := range order {
		request := requests[serviceID]
		// Unversioned requests carry the complete active remote projection.
		if request.allVersions {
			selected = append(selected, serviceSyncSelection{service: request.service, pinnedVersions: false})
			continue
		}
		narrowed, err := selectWorkspaceServiceVersions(request.service, request.versions)
		// Reject inactive versions fail-closed.
		if err != nil {
			return nil, err
		}
		selected = append(selected, serviceSyncSelection{service: narrowed, pinnedVersions: true})
	}
	return selected, nil
}

// planServiceSyncWrites merges every selected service with any existing local TS module, renders, and validates round-trip parsing.
func planServiceSyncWrites(
	absRoot string,
	existingFiles []existingServiceSyncFile,
	selections []serviceSyncSelection,
	snapshot workspaceSyncSnapshot,
	profiles []api.WorkspaceConnectionProfile,
) ([]preparedServiceSyncWrite, error) {
	byID := make(map[string]existingServiceSyncFile, len(existingFiles))
	bySlug := make(map[string]existingServiceSyncFile, len(existingFiles))
	occupiedPaths := make(map[string]string, len(existingFiles))
	for _, f := range existingFiles {
		slug := f.decl.EffectiveSlug()
		bySlug[slug] = f
		occupiedPaths[filepath.Clean(f.absPath)] = slug
		// Prefer immutable serviceId matching when populated on disk.
		if sid := strings.TrimSpace(f.decl.ServiceID); sid != "" {
			byID[sid] = f
		}
	}

	selectedServicesByID := make(map[string]api.WorkspaceService, len(selections))
	serviceKeysByID := make(map[string]string, len(selections))
	keys := make([]string, len(selections))
	for i, sel := range selections {
		key, err := workspaceServiceConfigKey(sel.service, snapshot.Visibility)
		// Require canonical slug identity before deriving filenames or merging modules.
		if err != nil {
			return nil, err
		}
		keys[i] = key
		selectedServicesByID[sel.service.ServiceID] = sel.service
		serviceKeysByID[sel.service.ServiceID] = key
	}

	groupedProfiles, err := workspaceConnectionProfilesByServiceVersion(selectedServicesByID, serviceKeysByID, profiles)
	// Reject invalid profile ownership or inactive version bindings before rendering any module.
	if err != nil {
		return nil, err
	}

	claimedPaths := make(map[string]string, len(selections))
	writes := make([]preparedServiceSyncWrite, 0, len(selections))
	for i, sel := range selections {
		key := keys[i]
		existing, hasExisting := findExistingServiceSyncOwner(sel.service.ServiceID, key, byID, bySlug)

		var targetAbs, targetRel string
		// Preserve the exact existing file path when updating an already-tracked service module.
		if hasExisting {
			targetAbs = existing.absPath
			targetRel = existing.relPath
			claimedPaths[filepath.Clean(targetAbs)] = sel.service.ServiceID
		} else {
			derivedAbs, derivedRel, pathErr := deriveNewServiceSyncPath(absRoot, key, sel.service.ServiceID, claimedPaths, occupiedPaths)
			// Fail closed if no safe collision-free filename can be derived.
			if pathErr != nil {
				return nil, pathErr
			}
			targetAbs = derivedAbs
			targetRel = derivedRel
		}

		merged := mergeRemoteServiceIntoDecl(
			key,
			sel,
			existing.decl,
			hasExisting,
			snapshot,
			groupedProfiles[sel.service.ServiceID],
		)
		rendered, renderErr := renderServiceSourceDecl(merged)
		// Stop before touching disk if TypeScript rendering fails.
		if renderErr != nil {
			return nil, fmt.Errorf("render service %q: %w", key, renderErr)
		}
		// Prove every rendered service module round-trips cleanly through configfile.Parse and ParseServiceModuleDecl.
		if valErr := validateRenderedServiceModule(targetRel)(rendered); valErr != nil {
			return nil, fmt.Errorf("validate rendered %s: %w", targetRel, valErr)
		}

		write := preparedServiceSyncWrite{
			key:      key,
			absPath:  targetAbs,
			relPath:  targetRel,
			rendered: rendered,
			status:   serviceSyncAdded,
		}
		// Classify existing files as updated or unchanged based on exact rendered bytes.
		if hasExisting {
			write.existed = true
			write.priorBytes = existing.raw
			write.priorMode = 0o644
			if info, statErr := os.Stat(targetAbs); statErr == nil {
				write.priorMode = info.Mode().Perm()
			}
			if bytes.Equal(existing.raw, rendered) {
				write.status = serviceSyncUnchanged
			} else {
				write.status = serviceSyncUpdated
			}
		}
		writes = append(writes, write)
	}
	sort.Slice(writes, func(i, j int) bool {
		return writes[i].relPath < writes[j].relPath
	})
	return writes, nil
}

// findExistingServiceSyncOwner matches an existing local TS file first by serviceId, then by canonical slug.
func findExistingServiceSyncOwner(serviceID, key string, byID, bySlug map[string]existingServiceSyncFile) (existingServiceSyncFile, bool) {
	// Immutable serviceId takes precedence so Registry slug renames update the existing module in place.
	if strings.TrimSpace(serviceID) != "" {
		if existing, ok := byID[serviceID]; ok {
			return existing, true
		}
	}
	if existing, ok := bySlug[key]; ok {
		return existing, true
	}
	return existingServiceSyncFile{}, false
}

// deriveNewServiceSyncPath chooses `<absRoot>/fused/services/<slug>.ts`, disambiguating collisions with serviceId.
func deriveNewServiceSyncPath(absRoot, key, serviceID string, claimed, occupied map[string]string) (string, string, error) {
	fileName := safeConfigFileName(strings.TrimPrefix(key, "@"))
	// Reject keys that cannot produce a safe local filename component.
	if fileName == "" {
		return "", "", fmt.Errorf("workspace service %s has no safe local filename", serviceID)
	}
	rel := filepath.ToSlash(filepath.Join("fused", "services", fileName+".ts"))
	abs := filepath.Clean(filepath.Join(absRoot, "fused", "services", fileName+".ts"))
	collides := (claimed[abs] != "" && claimed[abs] != serviceID) || occupied[abs] != ""
	// Disambiguate colliding sanitized names (for example @org/stripe vs stripe) with stable serviceId.
	if collides {
		suffix := safeConfigFileName(serviceID)
		// Require a safe suffix before falling back to an identity-qualified filename.
		if suffix == "" {
			return "", "", fmt.Errorf("workspace service %s has no safe local filename suffix", serviceID)
		}
		rel = filepath.ToSlash(filepath.Join("fused", "services", fileName+"-"+suffix+".ts"))
		abs = filepath.Clean(filepath.Join(absRoot, "fused", "services", fileName+"-"+suffix+".ts"))
		// Refuse secondary collisions rather than overwriting an unrelated service module.
		if (claimed[abs] != "" && claimed[abs] != serviceID) || occupied[abs] != "" {
			return "", "", fmt.Errorf("workspace service %s collides with an existing file at %s", serviceID, rel)
		}
	}
	claimed[abs] = serviceID
	return abs, rel, nil
}

// mergeRemoteServiceIntoDecl combines Engine-owned remote state with locally authored TypeScript fields safely.
func mergeRemoteServiceIntoDecl(
	key string,
	sel serviceSyncSelection,
	local configfile.ServiceSourceDecl,
	hasLocal bool,
	snapshot workspaceSyncSnapshot,
	remoteProfilesByVersionID map[string][]map[string]interface{},
) configfile.ServiceSourceDecl {
	remoteWS := workspaceServiceFromRemote(sel.service, snapshot.Visibility, snapshot.VersionsByServiceID)

	// Start from a clean Engine-backed declaration when creating a brand-new fused/services/<slug>.ts file.
	if !hasLocal {
		merged := configfile.ServiceSourceDecl{
			Name:             key,
			ServiceID:        sel.service.ServiceID,
			FromKind:         configfile.ServiceSourceKindEngine,
			Location:         key,
			EngineTargetSlug: key,
			Public:           remoteWS.Public,
			ExecutionPolicy:  remoteWS.ExecutionPolicy,
			Versions:         attachRemoteProfilesToVersions(remoteWS.Versions, remoteProfilesByVersionID),
		}
		// Capture remote ownerTeam when supplied by Engine.
		if owner := strings.TrimSpace(sel.service.OwnerTeam); owner != "" {
			merged.OwnerTeam = &owner
		}
		return merged
	}

	merged := local
	merged.ServiceID = sel.service.ServiceID
	// Update Engine-backed identity targets while leaving spec-backed `from` (`openapi`, `a2a`, `mcp`, etc.) untouched.
	if local.IsEngineExtension() {
		// Preserve custom local alias names when the author explicitly bound `from: { engine: "..." }`.
		if !local.ExplicitFrom {
			merged.Name = key
		}
		merged.EngineTargetSlug = key
		merged.EngineTargetVersion = ""
		merged.Location = key
	}

	// Refresh ownerTeam from Engine when returned; otherwise preserve any locally authored ownerTeam.
	if owner := strings.TrimSpace(sel.service.OwnerTeam); owner != "" {
		merged.OwnerTeam = &owner
	}
	// Refresh top-level visibility from Registry for owned services; preserve local setting otherwise.
	if vis, ok := snapshot.Visibility[sel.service.ServiceID]; ok && vis.IsOwner {
		merged.Public = boolPtr(vis.IsPublic)
	}
	// Refresh published service-level ExecutionPolicy while preserving local ServerVariables or unpublished local policies.
	merged.ExecutionPolicy = mergeServiceExecutionPolicy(remoteWS.ExecutionPolicy, local.ExecutionPolicy, len(local.AfterHooks) > 0)

	// Merge remote active versions and connection profiles with local per-version overrides.
	merged.Versions = mergeServiceDeclVersions(
		local,
		remoteWS.Versions,
		remoteProfilesByVersionID,
		sel.pinnedVersions,
	)
	merged.Version = ""
	// Clear top-level connectionProfiles once per-version entries carry profiles so lowering never conflicts.
	if versionsCarryConnectionProfiles(merged.Versions) {
		merged.ConnectionProfiles = nil
	}
	return merged
}

// mergeServiceExecutionPolicy refreshes remote published policy while preserving unpublished local policy and serverVariables.
func mergeServiceExecutionPolicy(remote, local *configfile.ExecutionPolicy, hasTopLevelAfter bool) *configfile.ExecutionPolicy {
	// Keep locally authored unpublished executionPolicy when Registry has no published policy.
	if remote == nil {
		return local
	}
	merged := *remote
	// Preserve local serverVariables because Registry visibility projections do not carry workspace serverVariables.
	if local != nil && len(local.ServerVariables) > 0 && len(merged.ServerVariables) == 0 {
		merged.ServerVariables = copyStringMap(local.ServerVariables)
	}
	// Preserve local executionPolicy.afterHooks only when not already represented by top-level after().
	if !hasTopLevelAfter && local != nil && len(local.AfterHooks) > 0 && len(merged.AfterHooks) == 0 {
		merged.AfterHooks = append([]configfile.AfterHookPolicy(nil), local.AfterHooks...)
	}
	return &merged
}

// mergeServiceDeclVersions merges remote version entries and connection profiles with local version declarations.
func mergeServiceDeclVersions(
	local configfile.ServiceSourceDecl,
	remoteVersions []configfile.WorkspaceServiceVersion,
	remoteProfilesByVersionID map[string][]map[string]interface{},
	preserveLocalSiblings bool,
) []configfile.WorkspaceServiceVersion {
	localList := normalizedLocalDeclVersions(local)
	localByVersion := make(map[string]configfile.WorkspaceServiceVersion, len(localList))
	for _, lv := range localList {
		localByVersion[lv.Version] = lv
	}

	merged := make([]configfile.WorkspaceServiceVersion, 0, len(remoteVersions)+len(localList))
	remoteSeen := make(map[string]bool, len(remoteVersions))
	for _, rv := range remoteVersions {
		remoteSeen[rv.Version] = true
		entry := rv
		// Attach authoritative remote connection profiles when returned for this immutable version ID.
		if profs := remoteProfilesByVersionID[rv.ServiceVersionID]; len(profs) > 0 {
			entry.ConnectionProfiles = profs
		}
		if lv, exists := localByVersion[rv.Version]; exists {
			// Refresh published remote version policy while retaining local serverVariables or unpublished local overrides.
			entry.ExecutionPolicy = mergeServiceExecutionPolicy(entry.ExecutionPolicy, lv.ExecutionPolicy, false)
			// Retain local version connectionProfiles when Engine returned no remote profile rows for this version.
			if len(entry.ConnectionProfiles) == 0 && len(lv.ConnectionProfiles) > 0 {
				entry.ConnectionProfiles = lv.ConnectionProfiles
			}
		}
		merged = append(merged, entry)
	}
	// When syncing a single @<version> pin, retain unrelated sibling versions already declared locally.
	if preserveLocalSiblings {
		for _, lv := range localList {
			// Skip versions already refreshed from the remote selection.
			if remoteSeen[lv.Version] {
				continue
			}
			merged = append(merged, lv)
		}
	}
	return merged
}

// normalizedLocalDeclVersions converts scalar `version` or `from.engine` @version into structured version entries for merging.
func normalizedLocalDeclVersions(local configfile.ServiceSourceDecl) []configfile.WorkspaceServiceVersion {
	// Return structured versions verbatim when already present.
	if len(local.Versions) > 0 {
		return local.Versions
	}
	ver := strings.TrimSpace(local.Version)
	// Fall back to an inline engine target version pin when scalar version is absent.
	if ver == "" {
		ver = strings.TrimSpace(local.EngineTargetVersion)
	}
	// Return nil when the existing local declaration pinned no version.
	if ver == "" {
		return nil
	}
	return []configfile.WorkspaceServiceVersion{{
		Version:            ver,
		ConnectionProfiles: local.ConnectionProfiles,
	}}
}

// attachRemoteProfilesToVersions attaches grouped remote profile rows onto freshly projected remote versions.
func attachRemoteProfilesToVersions(
	versions []configfile.WorkspaceServiceVersion,
	byVersionID map[string][]map[string]interface{},
) []configfile.WorkspaceServiceVersion {
	out := make([]configfile.WorkspaceServiceVersion, len(versions))
	for i, v := range versions {
		out[i] = v
		// Attach matching remote profiles keyed by immutable ServiceVersionID.
		if profs := byVersionID[v.ServiceVersionID]; len(profs) > 0 {
			out[i].ConnectionProfiles = profs
		}
	}
	return out
}

// versionsCarryConnectionProfiles reports whether any structured version entry carries connectionProfiles.
func versionsCarryConnectionProfiles(versions []configfile.WorkspaceServiceVersion) bool {
	for _, v := range versions {
		if len(v.ConnectionProfiles) > 0 {
			return true
		}
	}
	return false
}

// copyStringMap clones a non-nil string map so merged policy structs never alias local maps.
func copyStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// commitServiceSyncWrites atomically publishes all changed service modules and rolls back prior writes on failure.
func commitServiceSyncWrites(writes []preparedServiceSyncWrite) error {
	written := make([]preparedServiceSyncWrite, 0, len(writes))
	for _, w := range writes {
		// Leave identical files untouched so mtimes and git diffs stay clean.
		if w.status == serviceSyncUnchanged {
			continue
		}
		mode := w.priorMode
		// Default newly created service modules to standard readable permissions.
		if mode == 0 {
			mode = 0o644
		}
		// Atomically replace each file after verifying round-trip TypeScript parsing.
		if err := atomicWriteFile(w.absPath, w.rendered, mode, validateRenderedServiceModule(w.relPath)); err != nil {
			rollbackErr := rollbackServiceSyncWrites(written)
			// Preserve both triggering and rollback errors so operators can inspect recovery state.
			if rollbackErr != nil {
				return fmt.Errorf("service sync write %s failed: %w; rollback failed: %v", w.relPath, err, rollbackErr)
			}
			return fmt.Errorf("service sync write %s failed: %w", w.relPath, err)
		}
		written = append(written, w)
	}
	return nil
}

// rollbackServiceSyncWrites restores previously modified or created files in reverse order.
func rollbackServiceSyncWrites(written []preparedServiceSyncWrite) error {
	var firstErr error
	for i := len(written) - 1; i >= 0; i-- {
		w := written[i]
		var err error
		// Restore exact previous bytes for updated files and remove newly created files.
		if w.existed {
			err = atomicWriteFile(w.absPath, w.priorBytes, w.priorMode, nil)
		} else {
			err = os.Remove(w.absPath)
			// Missing newly created file already satisfies rollback absence.
			if os.IsNotExist(err) {
				err = nil
			}
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// printServiceSyncReport emits concise human-readable sync output for both write and --check runs.
func printServiceSyncReport(cmd *cobra.Command, report serviceSyncReport) error {
	// Report empty active workspaces cleanly.
	if len(report.Added) == 0 && len(report.Updated) == 0 && len(report.Unchanged) == 0 {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "No active workspace services to sync.")
		return err
	}
	// Report clean no-op runs concisely.
	if len(report.Added) == 0 && len(report.Updated) == 0 {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "Service configs already in sync.")
		return err
	}
	addPrefix, updatePrefix := "+ added", "~ updated"
	// Distinguish read-only dry-run output in --check mode.
	if report.Checked {
		addPrefix, updatePrefix = "+ would add", "~ would update"
	}
	for _, slug := range report.Added {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", addPrefix, slug); err != nil {
			return err
		}
	}
	for _, slug := range report.Updated {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", updatePrefix, slug); err != nil {
			return err
		}
	}
	return nil
}

// recordServiceSyncAudit attaches secret-free summary counts to the active OTEL span.
func recordServiceSyncAudit(ctx context.Context, report serviceSyncReport, profileCount int) {
	span := trace.SpanFromContext(ctx)
	changed := len(report.Added)+len(report.Updated) > 0
	span.SetAttributes(
		attribute.String("user_action", "service.sync"),
		attribute.Bool("config_changed", changed),
		attribute.Int("service_added_count", len(report.Added)),
		attribute.Int("service_updated_count", len(report.Updated)),
		attribute.Int("service_unchanged_count", len(report.Unchanged)),
		attribute.Int("connection_profile_count", profileCount),
	)
	// Emit an audit event only when files on disk actually changed.
	if changed {
		span.AddEvent("service_config_written")
	}
}

// fetchWorkspaceSyncSnapshot reads every non-secret Engine/Registry source needed to project active workspace services.
func fetchWorkspaceSyncSnapshot(client *api.Client) (workspaceSyncSnapshot, error) {
	remote, err := client.ListWorkspaceServices()
	// An incomplete membership page cannot safely drive local service sync decisions.
	if err != nil {
		return workspaceSyncSnapshot{}, err
	}
	profiles, err := client.ListWorkspaceConnectionProfiles()
	// Connection profiles must accompany their services so sync never drops routing intent.
	if err != nil {
		return workspaceSyncSnapshot{}, err
	}
	visibility, err := client.ServiceVisibilities(serviceIDsFromWorkspaceServices(remote))
	// Provider ownership controls which visibility and execution policy fields round-trip locally.
	if err != nil {
		return workspaceSyncSnapshot{}, err
	}
	versionsByServiceID, err := fetchOwnedServiceVersions(client, remote, visibility)
	// Owned version policy is required for complete per-version policy projection.
	if err != nil {
		return workspaceSyncSnapshot{}, err
	}
	return workspaceSyncSnapshot{
		Services:            remote,
		Profiles:            profiles,
		Visibility:          visibility,
		VersionsByServiceID: versionsByServiceID,
	}, nil
}

// fetchOwnedServiceVersions batches one ServiceVersions call per owned service so per-version policies round-trip cleanly.
func fetchOwnedServiceVersions(client *api.Client, remote []api.WorkspaceService, visibility map[string]api.ServiceVisibility) (map[string][]api.ServiceVersion, error) {
	out := map[string][]api.ServiceVersion{}
	for _, svc := range remote {
		// Skip duplicate service IDs in the same snapshot.
		if _, done := out[svc.ServiceID]; done {
			continue
		}
		vis, ok := visibility[svc.ServiceID]
		// Only owned services carry publishable per-version visibility and execution policy overrides.
		if !ok || !vis.IsOwner || strings.TrimSpace(vis.Slug) == "" {
			continue
		}
		versions, err := client.ServiceVersions(vis.Slug)
		// Propagate Registry version listing failures fail-closed.
		if err != nil {
			return nil, err
		}
		out[svc.ServiceID] = versions
	}
	return out, nil
}

// serviceIDsFromWorkspaceServices collects non-empty service IDs for a single batched Registry visibility lookup.
func serviceIDsFromWorkspaceServices(services []api.WorkspaceService) []string {
	out := make([]string, 0, len(services))
	for _, svc := range services {
		// Omit empty IDs to keep GraphQL batch variables valid.
		if svc.ServiceID != "" {
			out = append(out, svc.ServiceID)
		}
	}
	return out
}

// workspaceServiceConfigKey resolves the canonical Registry slug key (provider-qualified for foreign services).
func workspaceServiceConfigKey(svc api.WorkspaceService, visibility map[string]api.ServiceVisibility) (string, error) {
	if vis, ok := visibility[svc.ServiceID]; ok {
		provider := ""
		// Qualify foreign slugs by provider handle while keeping owned slugs concise.
		if !vis.IsOwner {
			provider = providerHandle(vis.Provider)
		}
		if ref := serviceConfigRef(vis.Slug, provider); ref != "" {
			return ref, nil
		}
	}
	// Fall back to Engine-projected ServiceSlug when visibility metadata omitted the slug.
	if fallback := strings.TrimSpace(svc.ServiceSlug); fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("service sync missing service slug for service_id %s", svc.ServiceID)
}

// providerHandle returns the Registry provider handle when present.
func providerHandle(provider *api.ServiceProviderIdentity) string {
	// Guard nil provider metadata cleanly.
	if provider == nil {
		return ""
	}
	return provider.Handle
}

// serviceConfigRef formats an owned slug or `@provider/slug` foreign service reference.
func serviceConfigRef(slug, provider string) string {
	slug = strings.TrimSpace(slug)
	provider = strings.TrimSpace(provider)
	// Reject blank slugs so callers never emit empty keys.
	if slug == "" {
		return ""
	}
	// Omit provider prefix for owned services.
	if provider == "" {
		return slug
	}
	return "@" + provider + "/" + slug
}

// workspaceServiceFromRemote projects Engine/Registry-owned fields for one active workspace service.
func workspaceServiceFromRemote(svc api.WorkspaceService, visibility map[string]api.ServiceVisibility, versionsByServiceID map[string][]api.ServiceVersion) configfile.WorkspaceService {
	entry := configfile.WorkspaceService{
		ServiceID: svc.ServiceID,
		Versions:  workspaceServiceVersionsFromRemote(svc, visibility, versionsByServiceID),
	}
	// Only owned services expose authoritative Registry visibility and published execution policy.
	if vis, ok := visibility[svc.ServiceID]; ok && vis.IsOwner {
		entry.Public = boolPtr(vis.IsPublic)
		entry.ExecutionPolicy = workspaceExecutionPolicyFromRemote(vis)
	}
	return entry
}

// workspaceServiceVersionsFromRemote projects enabled versions with immutable IDs and owner-only per-version overrides.
func workspaceServiceVersionsFromRemote(svc api.WorkspaceService, visibility map[string]api.ServiceVisibility, versionsByServiceID map[string][]api.ServiceVersion) []configfile.WorkspaceServiceVersion {
	byName, order := workspaceEnabledVersionsByName(svc)
	attachWorkspaceVersionPolicyOverrides(svc, visibility, versionsByServiceID, byName)
	out := make([]configfile.WorkspaceServiceVersion, 0, len(order))
	for _, name := range order {
		out = append(out, *byName[name])
	}
	return out
}

// workspaceEnabledVersionsByName seeds ordered version identities from EnabledVersions with active Version fallback.
func workspaceEnabledVersionsByName(svc api.WorkspaceService) (map[string]*configfile.WorkspaceServiceVersion, []string) {
	byName := map[string]*configfile.WorkspaceServiceVersion{}
	order := make([]string, 0, len(svc.EnabledVersions)+1)
	ensure := func(name string) *configfile.WorkspaceServiceVersion {
		// Reuse existing entry so repeated version labels update in place without duplication.
		if v, ok := byName[name]; ok {
			return v
		}
		v := &configfile.WorkspaceServiceVersion{Version: name}
		byName[name] = v
		order = append(order, name)
		return v
	}
	for _, ev := range svc.EnabledVersions {
		v := ensure(ev.Version)
		// Preserve immutable ServiceVersionID whenever Engine supplies it.
		if ev.ServiceVersionID != "" {
			v.ServiceVersionID = ev.ServiceVersionID
		}
	}
	// Ensure the primary active version appears even if EnabledVersions omitted it.
	if svc.Version != "" {
		v := ensure(svc.Version)
		if v.ServiceVersionID == "" && svc.ServiceVersionID != "" {
			v.ServiceVersionID = svc.ServiceVersionID
		}
	}
	return byName, order
}

// attachWorkspaceVersionPolicyOverrides layers owner-only per-version visibility and execution policy onto enabled versions.
func attachWorkspaceVersionPolicyOverrides(svc api.WorkspaceService, visibility map[string]api.ServiceVisibility, versionsByServiceID map[string][]api.ServiceVersion, byName map[string]*configfile.WorkspaceServiceVersion) {
	vis, ok := visibility[svc.ServiceID]
	// Only owned services carry publishable per-version visibility and execution policy overrides.
	if !ok || !vis.IsOwner {
		return
	}
	for _, remoteVersion := range versionsByServiceID[svc.ServiceID] {
		v, enabled := byName[remoteVersion.Name]
		// Attach policy overrides only to versions actually enabled in this workspace.
		if !enabled {
			continue
		}
		// Only record non-default private version visibility to avoid boilerplate on public versions.
		if !remoteVersion.IsPublic {
			v.Public = boolPtr(false)
		}
		// Attach published per-version execution policy when configured on Registry.
		if ep := workspaceVersionExecutionPolicyFromRemote(remoteVersion); ep != nil {
			v.ExecutionPolicy = ep
		}
	}
}

// mapExecRateLimit passes through the shared canonical v3 rate-limit contract without local reinterpretation.
func mapExecRateLimit(rl *api.ServiceRateLimit) *configfile.RateLimitConfig {
	return rl
}

// mapExecRetry passes through the shared canonical v3 retry contract without local reinterpretation.
func mapExecRetry(rc *api.ServiceRetryConfig) *configfile.RetryConfig {
	return rc
}

// mapExecPagination passes through the shared composable pagination contract without local reinterpretation.
func mapExecPagination(p *api.ServicePagination) *configfile.PaginationConfig {
	return p
}

// mapExecWebhookConfig converts Registry webhook verification metadata into secret-free configfile form.
func mapExecWebhookConfig(w *api.ServiceIncomingWebhookConfig) *configfile.WebhookVerify {
	// Return nil when no incoming webhook verification recipe was published.
	if w == nil {
		return nil
	}
	return &configfile.WebhookVerify{
		AuthType:            w.AuthType,
		AuthLocation:        w.AuthLocation,
		AuthKeyName:         w.AuthKeyName,
		SignatureHeader:     w.SignatureHeader,
		VerificationHeaders: w.VerificationHeaders,
	}
}

// workspaceVersionExecutionPolicyFromRemote maps one owned version's published Registry execution policy.
func workspaceVersionExecutionPolicyFromRemote(v api.ServiceVersion) *configfile.ExecutionPolicy {
	// Omit executionPolicy when Registry holds no policy overrides for this version.
	if v.RateLimit == nil && v.RetryConfig == nil && v.TimeoutMs == nil && v.Pagination == nil && v.IncomingWebhookConfig == nil && v.BaseURLOverride == nil && v.EventExtractionPath == nil {
		return nil
	}
	return &configfile.ExecutionPolicy{
		Public:                boolPtr(true),
		RateLimit:             mapExecRateLimit(v.RateLimit),
		Retry:                 mapExecRetry(v.RetryConfig),
		TimeoutMs:             v.TimeoutMs,
		Pagination:            mapExecPagination(v.Pagination),
		BaseURL:               v.BaseURLOverride,
		EventExtractionPath:   v.EventExtractionPath,
		IncomingWebhookConfig: mapExecWebhookConfig(v.IncomingWebhookConfig),
	}
}

// workspaceExecutionPolicyFromRemote maps one owned service's published Registry execution policy.
func workspaceExecutionPolicyFromRemote(vis api.ServiceVisibility) *configfile.ExecutionPolicy {
	// Omit executionPolicy when Registry holds no service-wide published policy.
	if vis.RateLimit == nil && vis.RetryConfig == nil && vis.TimeoutMs == nil && vis.Pagination == nil && vis.IncomingWebhookConfig == nil && vis.BaseURLOverride == nil && vis.EventExtractionPath == nil {
		return nil
	}
	return &configfile.ExecutionPolicy{
		Public:                boolPtr(true),
		RateLimit:             mapExecRateLimit(vis.RateLimit),
		Retry:                 mapExecRetry(vis.RetryConfig),
		TimeoutMs:             vis.TimeoutMs,
		Pagination:            mapExecPagination(vis.Pagination),
		BaseURL:               vis.BaseURLOverride,
		EventExtractionPath:   vis.EventExtractionPath,
		IncomingWebhookConfig: mapExecWebhookConfig(vis.IncomingWebhookConfig),
	}
}

// workspaceEnabledVersionIDs indexes immutable ServiceVersionIDs enabled on one workspace service.
func workspaceEnabledVersionIDs(service api.WorkspaceService) map[string]bool {
	ids := make(map[string]bool, len(service.EnabledVersions)+1)
	for _, version := range service.EnabledVersions {
		// Record every non-empty immutable version ID from EnabledVersions.
		if version.ServiceVersionID != "" {
			ids[version.ServiceVersionID] = true
		}
	}
	// Include the primary active ServiceVersionID as a fallback.
	if service.ServiceVersionID != "" {
		ids[service.ServiceVersionID] = true
	}
	return ids
}

// workspaceProfilesForServices filters the global profile snapshot to selected service versions while checking integrity.
func workspaceProfilesForServices(profiles []api.WorkspaceConnectionProfile, services, activeServices []api.WorkspaceService) ([]api.WorkspaceConnectionProfile, error) {
	selectedIDs := make(map[string]bool, len(services))
	selectedVersionIDs := make(map[string]map[string]bool, len(services))
	for _, service := range services {
		selectedIDs[service.ServiceID] = true
		selectedVersionIDs[service.ServiceID] = workspaceEnabledVersionIDs(service)
	}
	activeVersionIDs := make(map[string]map[string]bool, len(activeServices))
	for _, service := range activeServices {
		activeVersionIDs[service.ServiceID] = workspaceEnabledVersionIDs(service)
	}
	out := make([]api.WorkspaceConnectionProfile, 0)
	for _, profile := range profiles {
		// Skip profiles belonging to unselected services cleanly.
		if !selectedIDs[profile.ServiceID] {
			continue
		}
		// Skip profiles belonging to active sibling versions outside a narrowed @<version> selection.
		if !selectedVersionIDs[profile.ServiceID][profile.ServiceVersionID] && activeVersionIDs[profile.ServiceID][profile.ServiceVersionID] {
			continue
		}
		// Reject profiles attached to versions absent from the active snapshot fail-closed.
		if !activeVersionIDs[profile.ServiceID][profile.ServiceVersionID] {
			return nil, fmt.Errorf("service sync received a connection profile for an inactive version of service_id %s", profile.ServiceID)
		}
		out = append(out, profile)
	}
	return out, nil
}

// workspaceConnectionProfilesByServiceVersion validates profile ownership and groups intent maps by service and version ID.
func workspaceConnectionProfilesByServiceVersion(
	services map[string]api.WorkspaceService,
	serviceKeys map[string]string,
	profiles []api.WorkspaceConnectionProfile,
) (map[string]map[string][]map[string]interface{}, error) {
	grouped := map[string]map[string][]map[string]interface{}{}
	seen := map[string]bool{}
	for _, profile := range profiles {
		// Reject profiles whose service is absent from the authoritative selection.
		if serviceKeys[profile.ServiceID] == "" {
			return nil, fmt.Errorf("service sync received a connection profile for inactive service_id %s", profile.ServiceID)
		}
		enabledVersionIDs := workspaceEnabledVersionIDs(services[profile.ServiceID])
		// Reject profiles targeting an inactive immutable version ID.
		if !enabledVersionIDs[profile.ServiceVersionID] {
			return nil, fmt.Errorf("service sync received a connection profile for an inactive version of service_id %s", profile.ServiceID)
		}
		dedupeKey := profile.ServiceID + "\x00" + profile.ServiceVersionID + "\x00" + profile.AuthType + "\x00" + workspaceConnectionProfileAuthName(profile)
		// Deduplicate identical effective profile rows so output arrays remain deterministic.
		if seen[dedupeKey] {
			continue
		}
		seen[dedupeKey] = true
		if grouped[profile.ServiceID] == nil {
			grouped[profile.ServiceID] = map[string][]map[string]interface{}{}
		}
		grouped[profile.ServiceID][profile.ServiceVersionID] = append(
			grouped[profile.ServiceID][profile.ServiceVersionID],
			workspaceConnectionProfileIntent(profile),
		)
	}
	return grouped, nil
}

// workspaceConnectionProfileIntent converts a safe Engine profile snapshot into declarative connectionProfiles intent.
func workspaceConnectionProfileIntent(profile api.WorkspaceConnectionProfile) map[string]interface{} {
	intent := map[string]interface{}{"auth_type": profile.AuthType}
	// Preserve outer auth_name selector when present so Engine resolves the exact named scheme.
	if authName := workspaceConnectionProfileAuthName(profile); authName != "" {
		intent["auth_name"] = authName
	}
	// Preserve Registry publish intent when the profile was published publicly.
	if profile.IsPublic {
		intent["public"] = true
	}
	// Reference published Registry profiles by immutable profile_id; inline workspace-local profiles directly.
	if id := strings.TrimSpace(profile.RegistryProfileID); id != "" {
		intent["profile_id"] = id
		return intent
	}
	intent["profile"] = profile.Profile
	return intent
}

// workspaceConnectionProfileAuthName recovers auth_name from a safe profile snapshot map.
func workspaceConnectionProfileAuthName(profile api.WorkspaceConnectionProfile) string {
	authName, _ := profile.Profile["auth_name"].(string)
	return strings.TrimSpace(authName)
}

// selectWorkspaceServiceVersions narrows one remote service projection to requested active versions fail-closed.
func selectWorkspaceServiceVersions(service api.WorkspaceService, requested []string) (api.WorkspaceService, error) {
	// Require at least one explicitly requested version to prevent accidental full-service expansion.
	if len(requested) == 0 {
		return api.WorkspaceService{}, fmt.Errorf("workspace service %q requires at least one selected version", service.ServiceName)
	}
	wanted := make(map[string]bool, len(requested))
	for _, version := range requested {
		wanted[version] = true
	}
	selected := make([]api.WorkspaceServiceVersion, 0, len(requested))
	seen := make(map[string]bool, len(requested))
	for _, version := range service.EnabledVersions {
		// Retain only requested versions in authoritative remote order.
		if wanted[version.Version] {
			selected = append(selected, version)
			seen[version.Version] = true
		}
	}
	// Support Engine projections exposing primary Version outside EnabledVersions.
	if wanted[service.Version] && !seen[service.Version] {
		selected = append(selected, api.WorkspaceServiceVersion{Version: service.Version, ServiceVersionID: service.ServiceVersionID})
		seen[service.Version] = true
	}
	for _, version := range requested {
		// Fail closed if any requested version is not active in the workspace.
		if !seen[version] {
			return api.WorkspaceService{}, fmt.Errorf("workspace service %q version %q is not active", service.ServiceName, version)
		}
	}
	service.EnabledVersions = selected
	service.Version = selected[0].Version
	service.ServiceVersionID = selected[0].ServiceVersionID
	return service, nil
}

// boolPtr returns a heap pointer to value for optional boolean config fields.
func boolPtr(value bool) *bool {
	return &value
}
