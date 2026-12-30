package configfile

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// YAMLNotSupportedMessage is the actionable fail-closed error emitted whenever a .yaml/.yml config file is passed.
const YAMLNotSupportedMessage = "YAML config files are not supported in Fused v1; use TypeScript modules under fused/services/*.ts, fused/apps/*.ts, or fused/grants/*.ts (run 'fused-cli service sync' to pull services into fused/services/)"

// LoadRun loads the TypeScript config modules required for a CLI run.
// If path is empty, it discovers from fused/{services,apps,grants}/.
func LoadRun(path string) (*Run, error) {
	// Route explicit file paths directly through single-file parsing.
	if path != "" {
		return loadSingleConfig(path)
	}
	return loadFusedDirectory()
}

// LoadServiceRun loads one explicit TypeScript service module or discovers all service modules under fused/services/*.ts.
func LoadServiceRun(path string) (*Run, error) {
	// Enforce service-only identity when an explicit file path is supplied.
	if path != "" {
		return loadSingleServiceConfig(path)
	}
	return loadServiceDirectories()
}

// LoadAppRun loads one explicit Fused App module or discovers all apps under fused/apps/*.ts without parsing unrelated service or grant files.
func LoadAppRun(path string) (*Run, error) {
	// Enforce Fused App identity when an explicit file path is supplied.
	if path != "" {
		parsed, err := ParseFile(path)
		// Propagate syntax and validation errors before checking config kind.
		if err != nil {
			return nil, err
		}
		// Reject service, workspace, or grant configs passed to app commands fail-closed.
		if parsed.Kind != KindUnifiedApp {
			return nil, fmt.Errorf("expected %s config in %s, got %s", KindUnifiedApp, path, parsed.Kind)
		}
		return &Run{Configs: []*ParsedConfig{parsed}, SourcePaths: []string{parsed.Path}}, nil
	}
	return loadAppDirectories()
}

// LoadGrantRun loads one explicit Execution Grant module or discovers all grants under fused/grants/*.ts without parsing unrelated service or app files.
func LoadGrantRun(path string) (*Run, error) {
	// Enforce Execution Grant identity when an explicit file path is supplied.
	if path != "" {
		parsed, err := ParseFile(path)
		// Propagate syntax and validation errors before checking config kind.
		if err != nil {
			return nil, err
		}
		// Reject service, workspace, or app configs passed to grant commands fail-closed.
		if parsed.Kind != KindGrant {
			return nil, fmt.Errorf("expected %s config in %s, got %s", KindGrant, path, parsed.Kind)
		}
		return &Run{Configs: []*ParsedConfig{parsed}, SourcePaths: []string{parsed.Path}}, nil
	}
	return loadGrantDirectory()
}

// loadSingleServiceConfig parses one explicit service config and rejects aggregate workspace or non-service kinds.
func loadSingleServiceConfig(path string) (*Run, error) {
	parsed, err := ParseFile(path)
	// Surface file read, syntax, or semantic validation errors immediately.
	if err != nil {
		return nil, err
	}
	// Reject non-workspace kinds (such as unified_app or grant) passed to service commands.
	if parsed.Kind != KindWorkspace {
		return nil, fmt.Errorf("expected service config in %s, got %s", path, parsed.Kind)
	}
	// Distinguish aggregate workspace documents from scoped service modules so only TypeScript service modules are accepted.
	if parsed.Workspace == nil || parsed.Workspace.Type != KindServices {
		return nil, fmt.Errorf("expected a service config in %s; declare a TypeScript service(...) module under fused/services/", path)
	}
	merged, err := mergeWorkspaceConfigs([]*ParsedConfig{parsed})
	// Normalization strips the local-only type: services discriminator while preserving the local source hash.
	if err != nil {
		return nil, err
	}
	return &Run{Configs: []*ParsedConfig{merged}, SourcePaths: []string{parsed.Path}}, nil
}

// loadServiceDirectories discovers and merges only fused/services/*.ts TypeScript service modules.
func loadServiceDirectories() (*Run, error) {
	tsServicesDir := filepath.Join("fused", "services")
	hasTSServices, err := inspectOptionalConfigDir(tsServicesDir)
	// Fail closed on permission errors or non-directory collisions at fused/services.
	if err != nil {
		return nil, err
	}
	// Return an empty run when no fused/services directory exists so callers emit a scoped diagnostic.
	if !hasTSServices {
		return &Run{}, nil
	}
	paths, err := discoverTypeScriptSourcePaths(tsServicesDir)
	// Traversal errors abort discovery so partial service sets are never planned.
	if err != nil {
		return nil, err
	}
	// Return an empty run when no service modules exist so callers emit a scoped diagnostic.
	if len(paths) == 0 {
		return &Run{}, nil
	}
	configs := make([]*ParsedConfig, 0, len(paths))
	for _, svcPath := range paths {
		parsed, parseErr := ParseFile(svcPath)
		// Reject any malformed service module before merging into a workspace plan.
		if parseErr != nil {
			return nil, parseErr
		}
		// Reject misplaced app or grant modules inside fused/services/ fail-closed.
		if parsed.Kind != KindWorkspace || parsed.Workspace == nil || parsed.Workspace.Type != KindServices {
			return nil, fmt.Errorf("expected service declaration in %s", svcPath)
		}
		configs = append(configs, parsed)
	}
	merged, err := mergeWorkspaceConfigs(configs)
	// Reject duplicate service, bucket, or deprecation ownership across service files fail-closed.
	if err != nil {
		return nil, err
	}
	return &Run{Configs: []*ParsedConfig{merged}, SourcePaths: paths}, nil
}

// LoadWorkspaceFromServiceDir parses and merges every `.ts` service module in dir, returning a canonical
// empty workspace config when dir has zero remaining service modules (used after deleting a final service file).
func LoadWorkspaceFromServiceDir(dir string) (*ParsedConfig, error) {
	hasDir, err := inspectOptionalConfigDir(dir)
	// Propagate permission or non-directory errors fail-closed.
	if err != nil {
		return nil, err
	}
	var paths []string
	// Collect remaining .ts service modules only when dir exists.
	if hasDir {
		paths, err = discoverTypeScriptSourcePaths(dir)
		// Traversal errors stop before planning a partial workspace state.
		if err != nil {
			return nil, err
		}
	}
	// Return a canonical empty workspace config when no service modules remain in dir.
	if len(paths) == 0 {
		emptyHash := sha256.Sum256([]byte("fused/v1:workspace:empty"))
		return &ParsedConfig{
			Kind:       KindWorkspace,
			Path:       dir,
			ConfigKey:  "workspace",
			SourceHash: fmt.Sprintf("sha256:%x", emptyHash),
			Workspace: &WorkspaceConfig{
				BaseConfig: BaseConfig{APIVersion: APIVersionV1, Kind: KindWorkspace},
				Services:   map[string]WorkspaceService{},
			},
		}, nil
	}
	configs := make([]*ParsedConfig, 0, len(paths))
	for _, svcPath := range paths {
		parsed, parseErr := ParseFile(svcPath)
		// Reject broken sibling service files before proposing a removal plan.
		if parseErr != nil {
			return nil, parseErr
		}
		// Skip non-service TypeScript files only if they aren't workspace kind; reject misplaced files fail-closed.
		if parsed.Kind != KindWorkspace || parsed.Workspace == nil {
			return nil, fmt.Errorf("expected service declaration in %s, got %s", svcPath, parsed.Kind)
		}
		configs = append(configs, parsed)
	}
	return mergeWorkspaceConfigs(configs)
}

// loadAppDirectories discovers all Fused App TypeScript modules under fused/apps/.
func loadAppDirectories() (*Run, error) {
	tsAppsDir := filepath.Join("fused", "apps")
	hasTSApps, err := inspectOptionalConfigDir(tsAppsDir)
	// Fail closed on permission errors or non-directory collisions at fused/apps.
	if err != nil {
		return nil, err
	}
	run := &Run{}
	// Include canonical TypeScript Fused Apps under fused/apps/ when present.
	if hasTSApps {
		if err := appendCapabilityAppSources(run, tsAppsDir); err != nil {
			return nil, err
		}
	}
	// Reject duplicate name@version identities across discovered app files.
	if err := rejectDuplicateConfigIdentities(run.Configs); err != nil {
		return nil, err
	}
	populateRunSourcePaths(run)
	return run, nil
}

// loadGrantDirectory discovers all Execution Grant configs under fused/grants/.
func loadGrantDirectory() (*Run, error) {
	grantsDir := filepath.Join("fused", "grants")
	hasGrants, err := inspectOptionalConfigDir(grantsDir)
	// Fail closed on permission errors or non-directory collisions at fused/grants.
	if err != nil {
		return nil, err
	}
	run := &Run{}
	// Discover standalone .ts grant modules when fused/grants/ exists.
	if hasGrants {
		if err := appendGrantSources(run, grantsDir); err != nil {
			return nil, err
		}
	}
	// Reject duplicate grant names across discovered grant files.
	if err := rejectDuplicateConfigIdentities(run.Configs); err != nil {
		return nil, err
	}
	populateRunSourcePaths(run)
	return run, nil
}

// populateRunSourcePaths records each non-empty parsed config path on run for diagnostic display and counts.
func populateRunSourcePaths(run *Run) {
	run.SourcePaths = make([]string, 0, len(run.Configs))
	for _, cfg := range run.Configs {
		// Skip synthetic in-memory configs without a filesystem path.
		if cfg.Path != "" {
			run.SourcePaths = append(run.SourcePaths, cfg.Path)
		}
	}
}

// loadSingleConfig parses one explicit file and normalizes local-only document types for Engine routing.
func loadSingleConfig(path string) (*Run, error) {
	parsed, err := ParseFile(path)
	// A scoped services document must be normalized before it is sent through the workspace plan endpoint.
	if err != nil {
		return nil, err
	}
	// Normalize local type: services files into Engine's kind: workspace payload shape.
	if parsed.Kind == KindWorkspace && parsed.Workspace.Type == KindServices {
		parsed, err = mergeWorkspaceConfigs([]*ParsedConfig{parsed})
		// Normalization preserves the local source hash while removing the local-only document discriminator.
		if err != nil {
			return nil, err
		}
	}
	return &Run{Configs: []*ParsedConfig{parsed}, SourcePaths: []string{parsed.Path}}, nil
}

// loadFusedDirectory collects TypeScript service, Capability App, and Grant modules strictly from fused/{services,apps,grants}/.
func loadFusedDirectory() (*Run, error) {
	servicesDir := filepath.Join("fused", "services")
	appsDir := filepath.Join("fused", "apps")
	grantsDir := filepath.Join("fused", "grants")

	hasServices, err := inspectOptionalConfigDir(servicesDir)
	// Surface permission errors or non-directory collisions on fused/services fail-closed.
	if err != nil {
		return nil, err
	}
	hasApps, err := inspectOptionalConfigDir(appsDir)
	// Surface permission errors or non-directory collisions on fused/apps fail-closed.
	if err != nil {
		return nil, err
	}
	hasGrants, err := inspectOptionalConfigDir(grantsDir)
	// Surface permission errors or non-directory collisions on fused/grants fail-closed.
	if err != nil {
		return nil, err
	}
	// Fail closed when no conventional TypeScript declarative discovery root exists in the current project.
	if !hasServices && !hasApps && !hasGrants {
		return nil, fmt.Errorf("no fused/{services,apps,grants} directory found")
	}

	run := &Run{}
	// 1. Service modules (fused/services/*.ts) always plan first as one composed workspace config.
	if hasServices {
		if err := appendServiceModuleConfigs(run, servicesDir); err != nil {
			return nil, err
		}
	}
	// 2. Capability Apps (fused/apps/*.ts) plan after workspace services.
	if hasApps {
		// Propagate invalid, misplaced, or retired TypeScript app errors before duplicate identity checks.
		if err := appendCapabilityAppSources(run, appsDir); err != nil {
			return nil, err
		}
	}
	// 3. Execution Grants (fused/grants/*.ts) plan AFTER services and apps because grants reference both.
	if hasGrants {
		// Propagate invalid or misplaced Grant declaration errors before duplicate identity checks.
		if err := appendGrantSources(run, grantsDir); err != nil {
			return nil, err
		}
	}
	// Reject duplicate immutable app or grant identities across discovered files.
	if err := rejectDuplicateConfigIdentities(run.Configs); err != nil {
		return nil, err
	}
	// Preserve individual source paths when only apps/grants were loaded alongside composed service files.
	if len(run.SourcePaths) == 0 {
		populateRunSourcePaths(run)
	}
	return run, nil
}

// inspectOptionalConfigDir reports whether dir exists as a directory and fails closed on non-directory paths or stat errors.
func inspectOptionalConfigDir(dir string) (bool, error) {
	info, err := os.Stat(dir)
	// Absence is normal when a project uses only a subset of fused/{services,apps,grants}/.
	if os.IsNotExist(err) {
		return false, nil
	}
	// Propagate filesystem permission or I/O failures immediately.
	if err != nil {
		return false, fmt.Errorf("failed to access %s directory: %w", dir, err)
	}
	// A regular file where a config directory is expected cannot be silently skipped.
	if !info.IsDir() {
		return false, fmt.Errorf("%s must be a directory", dir)
	}
	return true, nil
}

// appendServiceModuleConfigs composes all fused/services/*.ts modules into one workspace request.
func appendServiceModuleConfigs(run *Run, servicesTSDir string) error {
	paths, err := discoverTypeScriptSourcePaths(servicesTSDir)
	// Propagate filesystem traversal errors fail-closed.
	if err != nil {
		return err
	}
	// Workspaces with an empty fused/services directory need no local workspace plan payload.
	if len(paths) == 0 {
		return nil
	}
	configs := make([]*ParsedConfig, 0, len(paths))
	for _, svcPath := range paths {
		parsed, parseErr := ParseFile(svcPath)
		// Every discovered service module must parse cleanly before merging.
		if parseErr != nil {
			return parseErr
		}
		// Reject misplaced app or grant modules inside fused/services/ fail-closed.
		if parsed.Kind != KindWorkspace || parsed.Workspace == nil || parsed.Workspace.Type != KindServices {
			return fmt.Errorf("expected service declaration in %s, got %s", svcPath, parsed.Kind)
		}
		configs = append(configs, parsed)
	}
	merged, err := mergeWorkspaceConfigs(configs)
	// Duplicate ownership is ambiguous because two local modules cannot safely manage the same service.
	if err != nil {
		return err
	}
	run.Configs = append(run.Configs, merged)
	run.SourcePaths = append(run.SourcePaths, paths...)
	return nil
}

// discoverTypeScriptSourcePaths returns recursively discovered .ts source files (excluding .d.ts) in stable sorted order.
func discoverTypeScriptSourcePaths(dir string) ([]string, error) {
	paths := make([]string, 0)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		// Propagate traversal errors and skip directories or non-.ts / .d.ts files.
		if walkErr != nil || d.IsDir() || !IsCapabilityAppSourcePath(d.Name()) {
			return walkErr
		}
		paths = append(paths, p)
		return nil
	})
	// Fail closed on filesystem read errors before building a partial config list.
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	return paths, nil
}

// mergeWorkspaceConfigs composes aggregate and services documents into one Engine workspace request without exposing local paths.
func mergeWorkspaceConfigs(configs []*ParsedConfig) (*ParsedConfig, error) {
	// A single aggregate document already has the Engine wire shape and retains conventional receipt behavior.
	if len(configs) == 1 && configs[0].Workspace.Type != KindServices {
		return configs[0], nil
	}
	mergedPath := filepath.Join("fused", "services")
	mergedHash := ""
	// A directly selected services file keeps its source identity even though its wire document is normalized.
	if len(configs) == 1 {
		mergedPath = configs[0].Path
		mergedHash = configs[0].SourceHash
	}
	merged := &ParsedConfig{
		Kind:      KindWorkspace,
		Path:      mergedPath,
		ConfigKey: "workspace",
		Workspace: &WorkspaceConfig{
			BaseConfig: BaseConfig{APIVersion: APIVersionV1, Kind: KindWorkspace},
			Services:   map[string]WorkspaceService{},
			Buckets:    map[string]WorkspaceBucket{},
		},
	}
	serviceOwners := make(map[string]string)
	serviceIDOwners := make(map[string]string)
	bucketOwners := make(map[string]string)
	deprecationOwners := make(map[string]string)
	hasher := sha256.New()
	for _, config := range configs {
		// Composite receipts bind only source contents; local paths remain process-local and never influence Engine-visible data.
		if len(configs) > 1 {
			_, _ = hasher.Write([]byte(config.SourceHash + "\x00"))
		}
		for serviceName, service := range config.Workspace.Services {
			// Exact service-key ownership prevents document order from deciding which policy wins.
			if owner, exists := serviceOwners[serviceName]; exists {
				return nil, fmt.Errorf("workspace service %q is declared in both %s and %s", serviceName, owner, config.Path)
			}
			serviceOwners[serviceName] = config.Path
			serviceID := strings.TrimSpace(service.ServiceID)
			// Stable identity also prevents aliases in separate files from managing the same Registry service twice.
			if serviceID != "" {
				if owner, exists := serviceIDOwners[serviceID]; exists {
					return nil, fmt.Errorf("workspace service_id %q is declared in both %s and %s", serviceID, owner, config.Path)
				}
				serviceIDOwners[serviceID] = config.Path
			}
			merged.Workspace.Services[serviceName] = service
		}
		for bucketName, bucket := range config.Workspace.Buckets {
			// Bucket material is scoped by name, so duplicate names cannot be merged safely.
			if owner, exists := bucketOwners[bucketName]; exists {
				return nil, fmt.Errorf("workspace bucket %q is declared in both %s and %s", bucketName, owner, config.Path)
			}
			bucketOwners[bucketName] = config.Path
			merged.Workspace.Buckets[bucketName] = bucket
		}
		for _, deprecation := range config.Workspace.Deprecations {
			identity := strings.TrimSpace(deprecation.ServiceID) + "\x00" + strings.TrimSpace(deprecation.Version)
			// One document owns each lifecycle directive so repeated applies remain deterministic.
			if owner, exists := deprecationOwners[identity]; exists {
				return nil, fmt.Errorf("workspace deprecation for service %q version %q is declared in both %s and %s", deprecation.ServiceID, deprecation.Version, owner, config.Path)
			}
			deprecationOwners[identity] = config.Path
			merged.Workspace.Deprecations = append(merged.Workspace.Deprecations, deprecation)
		}
		// Preserve spec-backed TypeScript service sources across merged configs so plan/apply imports them automatically.
		if len(config.ServiceSources) > 0 {
			merged.ServiceSources = append(merged.ServiceSources, config.ServiceSources...)
		}
	}
	// Sort merged service sources deterministically by slug then source path so import planning order is stable.
	if len(merged.ServiceSources) > 1 {
		sort.Slice(merged.ServiceSources, func(i, j int) bool {
			// Order primarily by service slug, breaking ties by source file path.
			if merged.ServiceSources[i].Name != merged.ServiceSources[j].Name {
				return merged.ServiceSources[i].Name < merged.ServiceSources[j].Name
			}
			return merged.ServiceSources[i].SourceFile < merged.ServiceSources[j].SourceFile
		})
	}
	// Multi-document plans bind receipts to every local source; one-file plans retain the file's ordinary content hash.
	if len(configs) > 1 {
		mergedHash = fmt.Sprintf("sha256:%x", hasher.Sum(nil))
	}
	merged.SourceHash = mergedHash
	return merged, nil
}

// appendCapabilityAppSources discovers standalone .ts Capability App files under fused/apps/.
func appendCapabilityAppSources(run *Run, appsDir string) error {
	paths, err := discoverTypeScriptSourcePaths(appsDir)
	// Surface traversal errors before parsing any discovered app file.
	if err != nil {
		return err
	}
	for _, p := range paths {
		parsed, parseErr := ParseFile(p)
		// Reject invalid or retired-syntax TypeScript apps before planning begins.
		if parseErr != nil {
			return parseErr
		}
		// Prevent misplaced service or grant modules from silently entering fused/apps/.
		if parsed.Kind != KindUnifiedApp {
			return fmt.Errorf("expected %s kind in %s, got %s", KindUnifiedApp, p, parsed.Kind)
		}
		run.Configs = append(run.Configs, parsed)
		run.SourcePaths = append(run.SourcePaths, p)
	}
	return nil
}

// appendGrantSources discovers standalone .ts Execution Grant files under fused/grants/.
func appendGrantSources(run *Run, grantsDir string) error {
	paths, err := discoverTypeScriptSourcePaths(grantsDir)
	// Surface traversal errors before parsing any discovered grant file.
	if err != nil {
		return err
	}
	for _, p := range paths {
		parsed, parseErr := ParseFile(p)
		// Reject invalid Grant syntax or unsafe trust predicates before planning begins.
		if parseErr != nil {
			return parseErr
		}
		// Prevent misplaced service or app modules from silently entering fused/grants/.
		if parsed.Kind != KindGrant {
			return fmt.Errorf("expected %s kind in %s, got %s", KindGrant, p, parsed.Kind)
		}
		run.Configs = append(run.Configs, parsed)
		run.SourcePaths = append(run.SourcePaths, p)
	}
	return nil
}

// IsYAMLConfigPath reports whether path carries a .yaml or .yml extension (case-insensitive).
func IsYAMLConfigPath(path string) bool {
	lower := strings.ToLower(strings.TrimSpace(path))
	return strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml")
}

// rejectDuplicateConfigIdentities allows independently versioned Capability Apps and named Grants while
// ensuring one desired-state file owns each unique identity.
func rejectDuplicateConfigIdentities(configs []*ParsedConfig) error {
	seenKeys := make(map[string]string)
	for _, cfg := range configs {
		// Workspace documents are already merged into one unique config key.
		if cfg.Kind != KindUnifiedApp && cfg.Kind != KindGrant {
			continue
		}
		// Reject duplicate immutable app or grant identities across files before contacting Engine.
		if existingPath, ok := seenKeys[cfg.ConfigKey]; ok {
			return fmt.Errorf("duplicate config identity %q found in %s and %s", cfg.ConfigKey, existingPath, cfg.Path)
		}
		seenKeys[cfg.ConfigKey] = cfg.Path
	}
	return nil
}

// ParseFile reads a TypeScript config module and parses it into the appropriate typed config struct.
func ParseFile(path string) (*ParsedConfig, error) {
	// Reject YAML config files fail-closed before reading disk so even missing or unreadable .yaml targets get the migration diagnostic.
	if IsYAMLConfigPath(path) {
		return nil, fmt.Errorf("%s (got %s)", YAMLNotSupportedMessage, path)
	}
	data, err := os.ReadFile(path)
	// Surface unreadable config files without attempting empty parsing.
	if err != nil {
		return nil, fmt.Errorf("failed to read config file %q: %w", path, err)
	}
	return Parse(data, path)
}

// Parse parses a standalone `.ts` Fused module (service, app, or grant) into its typed config struct and rejects YAML or non-TS inputs fail-closed.
func Parse(data []byte, sourcePath string) (*ParsedConfig, error) {
	// Reject .yaml and .yml config files explicitly with actionable migration guidance.
	if IsYAMLConfigPath(sourcePath) {
		return nil, fmt.Errorf("%s (got %s)", YAMLNotSupportedMessage, sourcePath)
	}
	// Admit only standalone TypeScript source modules (.ts, excluding .d.ts).
	if !IsCapabilityAppSourcePath(sourcePath) {
		return nil, fmt.Errorf("unsupported config file %q: Fused v1 configs must be TypeScript modules (.ts) under fused/services/*.ts, fused/apps/*.ts, or fused/grants/*.ts", sourcePath)
	}
	return parseTypeScriptConfig(data, sourcePath)
}

// parseTypeScriptConfig dispatches a standalone .ts file to the Capability App, Service, or Grant static parser.
func parseTypeScriptConfig(data []byte, sourcePath string) (*ParsedConfig, error) {
	// Scan non-empty bounded sources once to detect which `export default <builder>(` declaration is present.
	if len(strings.TrimSpace(string(data))) > 0 && len(data) <= maxCapabilityAppSourceBytes {
		if _, codeOnly, err := scanTypeScript(string(data)); err == nil {
			hasApp := hasExportDefaultCall(codeOnly, "app")
			hasService := hasExportDefaultCall(codeOnly, "service")
			hasGrant := hasExportDefaultCall(codeOnly, "grant")
			// Fail closed if a single file attempts to declare competing default export builders.
			if boolCount(hasApp, hasService, hasGrant) > 1 {
				return nil, fmt.Errorf("TypeScript config %s declares multiple export default builders", sourcePath)
			}
			// Dispatch directly based on the unambiguous export default builder found in real code.
			switch {
			case hasService:
				return parseServiceSource(data, sourcePath)
			case hasGrant:
				return parseGrantSource(data, sourcePath)
			case hasApp:
				return parseCapabilityAppSource(data, sourcePath)
			}
		}
	}
	// When no recognized builder matched (or on scan/size errors), pick the error domain from the conventional directory.
	slashed := "/" + strings.TrimPrefix(filepath.ToSlash(sourcePath), "./")
	switch {
	case strings.Contains(slashed, "/fused/services/"):
		return parseServiceSource(data, sourcePath)
	case strings.Contains(slashed, "/fused/grants/"):
		return parseGrantSource(data, sourcePath)
	default:
		return parseCapabilityAppSource(data, sourcePath)
	}
}

// boolCount returns the number of true boolean flags passed by the caller.
func boolCount(values ...bool) int {
	n := 0
	for _, v := range values {
		// Increment count for each active flag.
		if v {
			n++
		}
	}
	return n
}

// validateConfig performs semantic validation on the parsed config.
func validateConfig(parsed *ParsedConfig) error {
	// Dispatch to the exact validator for each supported v1 kind.
	switch parsed.Kind {
	case KindUnifiedApp:
		return validateAppConfig(parsed.UnifiedApp, KindUnifiedApp)
	case KindWorkspace:
		return validateWorkspaceConfig(parsed.Workspace)
	case KindGrant:
		return validateGrantConfig(parsed.Grant)
	}
	return nil
}

// validateAppConfig centralizes Capability App identity, source, selection, and auth checks.
func validateAppConfig(cfg *AppConfig, kind ConfigKind) error {
	// Every app identity needs a stable human-readable name before deeper validation.
	if strings.TrimSpace(cfg.Name) == "" {
		return fmt.Errorf("%s config requires a name", kind)
	}
	// Immutable app versions must remain compatible with Registry SemVer identity.
	if !appVersionPattern.MatchString(cfg.Version) {
		return fmt.Errorf("%s config requires a SemVer-compatible version", kind)
	}
	// Validate optional owning team slug so invalid team references fail before planning.
	if cfg.OwnerTeam != "" && !ValidTeamSlug(cfg.OwnerTeam) {
		return fmt.Errorf("%s config owner_team %q must match ^[a-z0-9]+(?:-[a-z0-9]+)*$ (max %d chars)", kind, cfg.OwnerTeam, maxTeamSlugLength)
	}
	// Validate hosted TypeScript source and description bounds for Capability Apps.
	if err := validateUnifiedAppKindFields(cfg); err != nil {
		return err
	}
	// Per-service validation checks operation and auth invariants.
	if err := validateAppServices(cfg.Services, kind); err != nil {
		return err
	}
	return nil
}

// validateUnifiedAppKindFields enforces TypeScript source-only admission and metadata bounds under kind: unified_app.
func validateUnifiedAppKindFields(cfg *AppConfig) error {
	// Fused Apps compile strictly from TypeScript source on Engine.
	if cfg.Language != "" && cfg.Language != "typescript" {
		return fmt.Errorf("Fused App config supports only TypeScript")
	}
	// Require inline TypeScript source unconditionally; external precompiled bundles are not supported.
	if err := validateExecutionCodeSource(cfg); err != nil {
		return err
	}
	// Keep optional human-readable summaries bounded like other app metadata.
	if len(cfg.Description) > maxAppDescriptionLength {
		return fmt.Errorf("Fused App description must be at most %d bytes", maxAppDescriptionLength)
	}
	return validateExecutionOperationScope(cfg.Services, true)
}

// validateExecutionCodeSource requires non-empty bounded TypeScript source for authoritative Engine compilation.
func validateExecutionCodeSource(cfg *AppConfig) error {
	// Inline source must be non-empty and bounded before any plan request allocates compiler resources.
	if strings.TrimSpace(cfg.Source) == "" || len(cfg.Source) > 256*1024 {
		return fmt.Errorf("Fused App config requires non-empty TypeScript source (at most 256 KiB)")
	}
	return nil
}

// validateExecutionOperationScope mirrors Engine's finite manifest cap while permitting AST-inferred source-only apps.
func validateExecutionOperationScope(services map[string]AppService, hasSource bool) error {
	operationCount := 0
	for _, service := range services {
		// Explicit operation lists prevent shadowing reserved entry names.
		if service.SelectAll {
			return fmt.Errorf("Fused App config requires explicit operations instead of select_all")
		}
		for _, operation := range service.Operations {
			// The execute name is reserved and cannot be selected as a raw provider operation.
			if operation == "execute" {
				return fmt.Errorf("Fused App config reserves raw operation execute")
			}
			operationCount++
		}
	}
	// Bound explicit operation selections while allowing pure source-inferred apps.
	if operationCount > 64 || (operationCount == 0 && !hasSource) {
		return fmt.Errorf("Fused App config requires source or 1 to 64 selected operations")
	}
	return nil
}

// validateAppServices checks every declared service entry on a Capability App config.
func validateAppServices(services map[string]AppService, kind ConfigKind) error {
	for svcName, svc := range services {
		// Enforce per-service operation and auth invariants before planning.
		if err := validateAppService(svcName, svc, kind); err != nil {
			return err
		}
	}
	return nil
}

var appVersionPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

const maxAppDescriptionLength = 1024

// appConfigKey includes version because app releases are immutable
// desired-state identities rather than revisions of one mutable row.
func appConfigKey(kind ConfigKind, name, version string) string {
	return fmt.Sprintf("%s:%s:%s", kind, name, version)
}

// validateAppService checks capability selection and exact auth intent on a Capability App service entry.
func validateAppService(name string, svc AppService, kind ConfigKind) error {
	// Reject empty service blocks that declare neither operations nor select_all.
	if len(svc.Operations) == 0 && !svc.SelectAll {
		return fmt.Errorf("%s service %q requires at least one operation", kind, name)
	}
	// Explicit operation IDs and select-all are competing authorities.
	if len(svc.Operations) > 0 && svc.SelectAll {
		return fmt.Errorf("%s service %q must select exactly one of operations or select_all: true", kind, name)
	}
	return validateAppAuth(name, svc.Auth, kind)
}

// validateAppAuth admits ordinary scheme selection and the narrower OAuth/OIDC credential-family reference.
func validateAppAuth(serviceName string, auth *AppAuth, kind ConfigKind) error {
	// Services without an explicit selector retain Engine's reviewed requirement resolution.
	if auth == nil {
		return nil
	}
	authType := strings.ToLower(strings.TrimSpace(auth.Type))
	// A present selector must always identify one supported public auth family.
	if authType == "" {
		return fmt.Errorf("%s service %q auth requires type", kind, serviceName)
	}
	if !isAppAuthType(authType) {
		return fmt.Errorf("%s service %q auth type must be one of basic, bearer, api_key, oauth, oidc, or mtls", kind, serviceName)
	}
	// Ordinary direct selectors need no credential-family reference validation.
	if auth.Ref == "" {
		return nil
	}
	// Only OAuth/OIDC application pairs are compatible with cross-service reuse.
	if authType != "oauth" && authType != "oidc" {
		return fmt.Errorf("%s service %q auth ref requires type oauth or oidc", kind, serviceName)
	}
	// The destination scheme is exact so Engine never guesses among same-family schemes.
	if strings.TrimSpace(auth.Name) == "" || auth.Name != strings.TrimSpace(auth.Name) {
		return fmt.Errorf("%s service %q auth ref requires an exact name", kind, serviceName)
	}
	return validateAppAuthRef(serviceName, auth.Ref, kind)
}

// validateAppAuthRef admits local and managed application references while Engine owns source availability and compatibility.
func validateAppAuthRef(serviceName, value string, kind ConfigKind) error {
	prefix := "${bucket.auth."
	// Only the reserved managed auth namespace may select a broker-owned application.
	if strings.HasPrefix(value, "${fused.bucket.auth.") {
		prefix = "${fused.bucket.auth."
	}
	// The reference must be the complete field value so interpolation cannot alter source identity.
	if value != strings.TrimSpace(value) || !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, "}") {
		return fmt.Errorf("%s service %q auth ref must use ${bucket.auth.<source-service>.<source-authName>} or ${fused.bucket.auth.<service>.<authName>}", kind, serviceName)
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(value, prefix), "}"), ".")
	// Exact arity keeps the source service and auth name unambiguous across plan and runtime.
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(strings.Join(parts, ""), " \t\r\n{}$") {
		return fmt.Errorf("%s service %q auth ref must name one source service and auth scheme", kind, serviceName)
	}
	return nil
}

// isAppAuthType mirrors Engine validation using the public Fused auth
// vocabulary rather than raw OpenAPI scheme shapes.
func isAppAuthType(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "basic", "bearer", "api_key", "oauth", "oidc", "mtls":
		return true
	default:
		return false
	}
}

// validateWorkspaceConfig checks workspace services, generic bucket secrets, and deprecation directives.
func validateWorkspaceConfig(cfg *WorkspaceConfig) error {
	// Service policy is validated independently from generic bucket-secret declarations.
	for name, svc := range cfg.Services {
		if err := validateWorkspaceService(name, svc); err != nil {
			return err
		}
	}
	// Workspace buckets may carry webhook-style named secrets, but never provider auth configuration.
	for bucketName, bucket := range cfg.Buckets {
		if err := validateWorkspaceBucket(bucketName, bucket); err != nil {
			return err
		}
	}
	// Deprecations require both durable identity and scheduling information.
	for _, deprecation := range cfg.Deprecations {
		if deprecation.ServiceID == "" || deprecation.EffectiveAt == "" {
			return fmt.Errorf("workspace deprecations require service_id and effective_at")
		}
	}
	return nil
}

// validateWorkspaceBucket restricts workspace YAML buckets to generic, env-backed named secrets.
func validateWorkspaceBucket(bucketName string, bucket WorkspaceBucket) error {
	// Empty bucket names cannot form stable apply-material keys.
	if strings.TrimSpace(bucketName) == "" {
		return fmt.Errorf("workspace bucket name is required")
	}
	return validateWorkspaceBucketSecrets(bucketName, bucket.Secrets)
}

// validateWorkspaceBucketSecrets prevents plaintext generic secrets from entering a shareable workspace file.
func validateWorkspaceBucketSecrets(bucketName string, secrets map[string]string) error {
	for key, value := range secrets {
		// Each secret needs a stable, non-empty lookup key.
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("workspace bucket %q has a secret with an empty key name", bucketName)
		}
		// Apply resolves only explicit environment references, never inline secret values.
		if strings.TrimSpace(value) == "" || !IsEnvironmentReference(value) {
			return fmt.Errorf("workspace bucket %q secret %q requires a $ENV reference", bucketName, key)
		}
	}
	return nil
}

// validateWorkspaceService enforces owning-team slug syntax, execution policy bounds, and version uniqueness on one service entry.
func validateWorkspaceService(name string, svc WorkspaceService) error {
	// Validate optional owning team slug when non-empty; explicit empty string ("") clears an existing team lock on Engine.
	if svc.OwnerTeam != nil && *svc.OwnerTeam != "" && !ValidTeamSlug(*svc.OwnerTeam) {
		return fmt.Errorf("workspace service %q owner_team %q must match ^[a-z0-9]+(?:-[a-z0-9]+)*$ (max %d chars)", name, *svc.OwnerTeam, maxTeamSlugLength)
	}
	// Validate the service-level default policy first, independent of any
	// per-version entries below -- it's legal for a service to set only this
	// and have every version inherit it with no override of its own.
	if err := validateWorkspaceExecutionPolicy(name, "", svc.ExecutionPolicy); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, version := range svc.Versions {
		v := strings.TrimSpace(version.Version)
		if v == "" {
			// An entry with no version string can't be matched against
			// anything (not Registry identity, not a later add/remove), so
			// reject it here rather than letting it silently no-op downstream.
			return fmt.Errorf("workspace service %q versions entry requires a version", name)
		}
		if seen[v] {
			// Two entries for the same version would make "which override
			// applies" ambiguous -- nesting means there's no longer a
			// separate list where this could accidentally happen per field,
			// so catch it once here for the whole entry.
			return fmt.Errorf("workspace service %q has duplicate version %s", name, v)
		}
		seen[v] = true
		// A version's own ExecutionPolicy is optional -- only validate it when
		// actually set, since nil just means "inherit the service default".
		if version.ExecutionPolicy != nil {
			if err := validateWorkspaceExecutionPolicy(name, v, version.ExecutionPolicy); err != nil {
				return err
			}
		}
		if err := validateWorkspaceConnectionProfiles(name, version.ConnectionProfiles); err != nil {
			return err
		}
	}
	return nil
}

// workspaceVersionNames projects a service's nested Versions into the bare
// string list callers that only care about identity (not overrides/profiles)
// still need, e.g. deprecation/version-existence checks.
func workspaceVersionNames(versions []WorkspaceServiceVersion) []string {
	names := make([]string, 0, len(versions))
	for _, version := range versions {
		names = append(names, version.Version)
	}
	return names
}

// validateWorkspaceExecutionPolicy checks transport overrides, workspace-local after_hooks, and reset exclusivity.
func validateWorkspaceExecutionPolicy(name, version string, policy *ExecutionPolicy) error {
	// Absent policy blocks inherit defaults or remain untouched.
	if policy == nil {
		return nil
	}
	retry, err := workspaceExecutionPolicyRetry(policy)
	// Reject conflicting retry aliases before inspecting remaining policy fields.
	if err != nil {
		return workspaceExecutionPolicyValidationError(name, version, err.Error())
	}
	// Enforce timeout bounds matching Engine runtime limits.
	if err := validateWorkspaceExecutionPolicyTimeout(policy.TimeoutMs); err != nil {
		return workspaceExecutionPolicyValidationError(name, version, err.Error())
	}
	// Validate OpenAPI server-template variable keys and values locally.
	if err := validateWorkspaceServerVariables(policy.ServerVariables); err != nil {
		return workspaceExecutionPolicyValidationError(name, version, err.Error())
	}
	// Reset must be exclusive so clearing overrides cannot silently apply new fields in the same step.
	if policy.Reset {
		// Reject reset combined with public visibility or any configured override field (including after_hooks).
		if err := validateWorkspaceExecutionPolicyReset(policy, retry); err != nil {
			return workspaceExecutionPolicyValidationError(name, version, err.Error())
		}
		return nil
	}
	// Validate workspace-local post-call hooks (for example PII tokenization) fail-closed before planning.
	if err := validateWorkspaceAfterHooks(policy.AfterHooks); err != nil {
		return workspaceExecutionPolicyValidationError(name, version, err.Error())
	}
	// rate_limit/retry are no longer individually mandatory -- base_url,
	// pagination, event_extraction_path, incoming_webhook_config, and
	// after_hooks are all legitimate to set on their own. Still reject a
	// genuinely empty block -- one with none of the configurable fields set --
	// since that's never a meaningful policy.
	if workspaceExecutionPolicyEmpty(policy, retry) {
		return workspaceExecutionPolicyValidationError(name, version,
			"requires at least one of rate_limit, retry, timeout_ms, pagination, base_url, server_variables, event_extraction_path, incoming_webhook_config, or after_hooks")
	}
	return nil
}

// workspaceExecutionPolicyEmpty reports whether policy configures no override fields.
func workspaceExecutionPolicyEmpty(policy *ExecutionPolicy, retry *RetryConfig) bool {
	// A small presence scan keeps validation maintainable as independent policy
	// fields are added without turning the caller into a high-complexity guard.
	present := []bool{
		policy.RateLimit != nil, retry != nil, policy.TimeoutMs != nil, policy.Pagination != nil,
		policy.BaseURL != nil, len(policy.ServerVariables) > 0, policy.EventExtractionPath != nil,
		policy.IncomingWebhookConfig != nil, len(policy.AfterHooks) > 0,
	}
	for _, configured := range present {
		// Any configured override field means the execution_policy block carries concrete intent.
		if configured {
			return false
		}
	}
	return true
}

const (
	maxWorkspaceAfterHooks     = 16
	maxAfterHookFields         = 128
	maxAfterHookJSONPathLength = 256
)

// validateWorkspaceAfterHooks validates workspace-local post-call hooks fail-closed before Engine plan.
func validateWorkspaceAfterHooks(hooks []AfterHookPolicy) error {
	// Omitting after_hooks leaves post-call response processing disabled.
	if len(hooks) == 0 {
		return nil
	}
	// Cap stacked hook depth so per-call response evaluation remains bounded.
	if len(hooks) > maxWorkspaceAfterHooks {
		return fmt.Errorf("after_hooks may contain at most %d entries", maxWorkspaceAfterHooks)
	}
	for i, hook := range hooks {
		// Validate each ordered hook independently and surface its exact slot index on failure.
		if err := validateWorkspaceAfterHook(i, hook); err != nil {
			return err
		}
	}
	return nil
}

// validateWorkspaceAfterHook enforces kind, selector/service presence, JSONPath syntax, catalog reference grammar, and failure mode on one hook.
func validateWorkspaceAfterHook(index int, hook AfterHookPolicy) error {
	// Currently only PII tokenization hooks are admitted in workspace execution_policy.after_hooks.
	if hook.Kind != "pii" {
		return fmt.Errorf("after_hooks[%d].kind must be \"pii\"", index)
	}
	// Require at least one field selector or an Engine-registered PII service so no-op hooks fail closed.
	if len(hook.Fields) == 0 && hook.Service == "" {
		return fmt.Errorf("after_hooks[%d] requires non-empty fields or service", index)
	}
	// Validate manual JSONPath field marks when declared.
	if len(hook.Fields) > 0 {
		// Bound field map cardinality per hook to prevent oversized runtime selector tables.
		if len(hook.Fields) > maxAfterHookFields {
			return fmt.Errorf("after_hooks[%d].fields may contain at most %d entries", index, maxAfterHookFields)
		}
		paths := make([]string, 0, len(hook.Fields))
		for path := range hook.Fields {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		for _, path := range paths {
			// Every field selector must match Fused's bounded JSONPath subset supported by Engine.
			if !isValidAfterHookJSONPath(path) {
				return fmt.Errorf("after_hooks[%d].fields path %q is not a valid JSONPath", index, path)
			}
		}
	}
	// Validate custom PII plugin service references strictly as Engine-registered Fused flat-catalog operations.
	if hook.Service != "" {
		// Reject external URLs, wildcards, whitespace, or malformed service/version/operation syntax.
		if err := validateAfterHookServiceRef(hook.Service); err != nil {
			return fmt.Errorf("after_hooks[%d].service: %w", index, err)
		}
	}
	// Admit only omitted (Engine defaults to block), "block", or "passthrough" failure policies.
	if hook.OnFailure != "" && hook.OnFailure != "block" && hook.OnFailure != "passthrough" {
		return fmt.Errorf("after_hooks[%d].on_failure must be \"block\" or \"passthrough\"", index)
	}
	return nil
}

// isValidAfterHookJSONPath reports whether path is a bounded JSONPath supporting $, .prop, ..prop, [*], and [<index>].
func isValidAfterHookJSONPath(path string) bool {
	// Require non-empty bounded length rooted at '$' before scanning segments.
	if len(path) == 0 || len(path) > maxAfterHookJSONPathLength || path[0] != '$' {
		return false
	}
	for _, r := range path {
		// Reject spaces and control runes that could split or corrupt selector expressions.
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	for pos := 1; pos < len(path); {
		// Dispatch strictly to dot/recursive-descent segments or bracket index/wildcard segments.
		switch path[pos] {
		case '.':
			next, ok := consumeJSONPathDotSegment(path, pos)
			// Fail closed on trailing dots, triple dots, or invalid property characters.
			if !ok {
				return false
			}
			pos = next
		case '[':
			next, ok := consumeJSONPathBracketSegment(path, pos)
			// Fail closed on unclosed brackets, negative indices, filters, or unknown selectors.
			if !ok {
				return false
			}
			pos = next
		default:
			return false
		}
	}
	return true
}

// consumeJSONPathDotSegment consumes `.prop` or `..prop` starting at start and returns the next index.
func consumeJSONPathDotSegment(path string, start int) (int, bool) {
	pos := start + 1
	// Permit one optional second dot for recursive-descent `..prop` selectors.
	if pos < len(path) && path[pos] == '.' {
		pos++
	}
	propStart := pos
	for pos < len(path) && isJSONPathPropByte(path[pos]) {
		pos++
	}
	// Require at least one valid property byte so `$.`, `$..`, and `$...a` fail closed.
	if pos == propStart {
		return 0, false
	}
	return pos, true
}

// consumeJSONPathBracketSegment consumes `[*]` or `[<index>]` starting at start and returns the next index.
func consumeJSONPathBracketSegment(path string, start int) (int, bool) {
	pos := start + 1
	// Admit wildcard array traversal `[*]`.
	if pos+1 < len(path) && path[pos] == '*' && path[pos+1] == ']' {
		return pos + 2, true
	}
	digitStart := pos
	for pos < len(path) && path[pos] >= '0' && path[pos] <= '9' {
		pos++
	}
	// Require 1..9 ASCII digits (bounded non-negative index) immediately closed by `]`.
	if pos == digitStart || pos-digitStart > 9 || pos >= len(path) || path[pos] != ']' {
		return 0, false
	}
	return pos + 1, true
}

// isJSONPathPropByte reports whether b is allowed in an unquoted dot property name.
func isJSONPathPropByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-' || b == '$'
}

// validateAfterHookServiceRef enforces Fused's flat-catalog reference grammar `<service-slug>[@<version>]:<operation>`.
func validateAfterHookServiceRef(ref string) error {
	// Reject empty service references before syntax checks.
	if ref == "" {
		return fmt.Errorf("service reference must not be empty")
	}
	for _, r := range ref {
		// Reject whitespace and control characters anywhere in the catalog reference.
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("service reference %q must not contain whitespace or control characters", ref)
		}
	}
	lower := strings.ToLower(ref)
	// Reject external URLs fail-closed; custom PII hooks must target an Engine-registered Fused service.
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.Contains(ref, "://") {
		return fmt.Errorf("service reference %q must be an Engine-registered Fused service (<service-slug>[@<version>]:<operation>), not a URL", ref)
	}
	// Reject wildcards because post-call hooks must invoke one concrete operation.
	if strings.Contains(ref, "*") {
		return fmt.Errorf("service reference %q must not contain wildcards", ref)
	}
	servicePart, operation, hasColon := strings.Cut(ref, ":")
	// Require the `<service>[@<version>]:<operation>` separator and a valid concrete operation name.
	if !hasColon || !isValidAfterHookOperation(operation) {
		return fmt.Errorf("service reference %q must match <service-slug>[@<version>]:<operation>", ref)
	}
	slug, version, hasVersion := splitAfterHookServiceVersion(servicePart)
	// Enforce Fused's canonical lowercase service slug syntax (plain or @scope/name).
	if !ValidServiceSlug(slug) {
		return fmt.Errorf("service reference %q has invalid service slug %q", ref, slug)
	}
	// When `@<version>` is specified, require a non-empty bounded version without extra `@` delimiters.
	if hasVersion && (!isValidServiceVersion(version) || strings.Contains(version, "@")) {
		return fmt.Errorf("service reference %q has invalid version %q", ref, version)
	}
	return nil
}

// splitAfterHookServiceVersion splits `<service-slug>[@<version>]` while preserving a leading `@scope/` prefix.
func splitAfterHookServiceVersion(servicePart string) (slug string, version string, hasVersion bool) {
	// Scoped service slugs start with `@scope/name`, so any `@<version>` suffix begins after index 0.
	if strings.HasPrefix(servicePart, "@") {
		atIdx := strings.IndexByte(servicePart[1:], '@')
		// Absence of a second `@` means the scoped slug has no version pin.
		if atIdx < 0 {
			return servicePart, "", false
		}
		return servicePart[:atIdx+1], servicePart[atIdx+2:], true
	}
	return strings.Cut(servicePart, "@")
}

// isValidAfterHookOperation reports whether op is a concrete catalog operation name on the right side of `:`.
func isValidAfterHookOperation(op string) bool {
	// Bound operation length to match Engine's flat-catalog activity rules.
	if len(op) == 0 || len(op) > maxServiceVersionLength {
		return false
	}
	// Require an alphanumeric leading character so colons, slashes, or punctuation fail closed.
	if !((op[0] >= 'a' && op[0] <= 'z') || (op[0] >= 'A' && op[0] <= 'Z') || (op[0] >= '0' && op[0] <= '9')) {
		return false
	}
	for i := 1; i < len(op); i++ {
		c := op[i]
		// Restrict remaining operation bytes to catalog-safe ASCII tokens without colons or wildcards.
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '/') {
			return false
		}
	}
	return true
}

var (
	workspaceServerVariableNamePattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)
	workspaceServerVariableValuePattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,512}$`)
)

func validateWorkspaceServerVariables(variables map[string]string) error {
	if len(variables) > 128 {
		return fmt.Errorf("server_variables may contain at most 128 entries")
	}
	names := make([]string, 0, len(variables))
	for name := range variables {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !workspaceServerVariableNamePattern.MatchString(name) {
			return fmt.Errorf("server_variables name %q is invalid", name)
		}
		if !workspaceServerVariableValuePattern.MatchString(variables[name]) {
			return fmt.Errorf("server_variables value for %q is invalid", name)
		}
	}
	return nil
}

func workspaceExecutionPolicyRetry(policy *ExecutionPolicy) (*RetryConfig, error) {
	if policy.Retry != nil && policy.RetryConfig != nil {
		return nil, fmt.Errorf("retry and retry_config cannot both be set")
	}
	if policy.Retry != nil {
		return policy.Retry, nil
	}
	return policy.RetryConfig, nil
}

func validateWorkspaceExecutionPolicyReset(policy *ExecutionPolicy, retry *RetryConfig) error {
	if policy.Public != nil || !workspaceExecutionPolicyEmpty(policy, retry) {
		return fmt.Errorf("reset cannot include other execution policy fields")
	}
	return nil
}

const maxWorkspaceExecutionTimeoutMs = 24 * 60 * 60 * 1000

func validateWorkspaceExecutionPolicyTimeout(timeoutMs *int) error {
	if timeoutMs == nil || (*timeoutMs >= 1 && *timeoutMs <= maxWorkspaceExecutionTimeoutMs) {
		return nil
	}
	return fmt.Errorf("timeout_ms must be between 1 and %d", maxWorkspaceExecutionTimeoutMs)
}

func workspaceExecutionPolicyValidationError(name, version, message string) error {
	if strings.TrimSpace(version) == "" {
		return fmt.Errorf("workspace service %q execution_policy %s", name, message)
	}
	return fmt.Errorf("workspace service %q versions entry %s execution_policy %s", name, version, message)
}

// validateWorkspaceConnectionProfiles catches semantic contradictions the raw
// CLI profile shape cannot express in types while leaving full schema/contract
// validation to the Engine.
func validateWorkspaceConnectionProfiles(name string, profiles []map[string]interface{}) error {
	for _, profile := range profiles {
		if err := validateWorkspaceOAuth2Flow(name, profile); err != nil {
			return err
		}
		reset, _ := profile["reset"].(bool)
		if !reset {
			continue
		}
		profileID, _ := profile["profile_id"].(string)
		if profile["profile"] != nil || strings.TrimSpace(profileID) != "" {
			return fmt.Errorf("workspace service %q connection_profiles reset cannot include profile or profile_id", name)
		}
	}
	return nil
}

func validateWorkspaceOAuth2Flow(name string, entry map[string]interface{}) error {
	profile, _ := entry["profile"].(map[string]interface{})
	if profile == nil || profile["oauth2_flow"] == nil {
		return nil
	}
	flow, ok := profile["oauth2_flow"].(string)
	if !ok || strings.TrimSpace(flow) == "" {
		return fmt.Errorf("workspace service %q connection profile oauth2_flow must be a string", name)
	}
	authType, _ := entry["auth_type"].(string)
	if authType != "oauth" && authType != "oauth2" {
		return fmt.Errorf("workspace service %q connection profile oauth2_flow requires auth_type oauth", name)
	}
	if !isOAuth2FlowName(flow) {
		return fmt.Errorf("workspace service %q connection profile oauth2_flow is not supported", name)
	}
	return nil
}

func isOAuth2FlowName(flow string) bool {
	switch strings.TrimSpace(flow) {
	case "implicit", "password", "clientCredentials", "authorizationCode":
		return true
	default:
		return false
	}
}

// WorkspaceProfileMaterials resolves only profile binding env refs; generic
// bucket secrets use a separate envelope and provider credentials use APIs.
func (p *ParsedConfig) WorkspaceProfileMaterials() (map[string]ConnectMaterial, error) {
	if p.Workspace == nil {
		return nil, fmt.Errorf("parsed config is not a workspace")
	}
	materials := map[string]ConnectMaterial{}
	for key, svc := range p.Workspace.Services {
		material, ok, err := workspaceServiceProfileMaterial(key, svc)
		if err != nil {
			return nil, err
		}
		if ok {
			materials[key] = material
		}
	}
	return materials, nil
}

// WorkspaceBucketSecretMaterials resolves generic bucket-secret env refs only during apply.
func (p *ParsedConfig) WorkspaceBucketSecretMaterials() (map[string]string, error) {
	// Only workspace configs can declare generic bucket-secret material.
	if p.Workspace == nil {
		return nil, fmt.Errorf("parsed config is not a workspace")
	}
	materials := map[string]string{}
	for bucketName, bucket := range p.Workspace.Buckets {
		for key, ref := range bucket.Secrets {
			value, err := resolveMaybeEnv(ref)
			// Keep the bucket and key in local resolution errors without exposing the value.
			if err != nil {
				return nil, fmt.Errorf("workspace bucket %q secret %q: %w", workspaceBucketName(bucketName), key, err)
			}
			materials[workspaceBucketMaterialKey(bucketName, key)] = value
		}
	}
	return materials, nil
}

// workspaceServiceProfileMaterial resolves dynamic binding refs separately so
// service-level profile policy can be reviewed without exposing local values.
func workspaceServiceProfileMaterial(name string, svc WorkspaceService) (ConnectMaterial, bool, error) {
	for _, profile := range workspaceConnectionProfileMaps(svc) {
		bindingValues, err := workspaceProfileBindingValues(name, profile)
		if err != nil {
			return ConnectMaterial{}, false, err
		}
		if len(bindingValues) > 0 {
			return ConnectMaterial{BindingValues: bindingValues}, true, nil
		}
	}
	return ConnectMaterial{}, false, nil
}

// workspaceConnectionProfileMaps reads inline profiles without re-marshalling
// so unknown-but-valid profile fields survive CLI pass-through validation.
func workspaceConnectionProfileMaps(svc WorkspaceService) []map[string]interface{} {
	var out []map[string]interface{}
	for _, version := range svc.Versions {
		for _, item := range version.ConnectionProfiles {
			profile, _ := item["profile"].(map[string]interface{})
			if profile != nil {
				out = append(out, profile)
			}
		}
	}
	return out
}

// workspaceBucketMaterialKey preserves bucket scope when generic secret maps cross the apply boundary.
func workspaceBucketMaterialKey(bucketName, secretKey string) string {
	return workspaceBucketName(bucketName) + "\x00" + secretKey
}

// workspaceBucketName mirrors Engine's default-bucket fallback for apply material keys.
func workspaceBucketName(bucketName string) string {
	name := strings.TrimSpace(bucketName)
	// An omitted logical name maps to Engine's stable default bucket identity.
	if name == "" {
		return "default"
	}
	return name
}

// workspaceProfileBindingValues resolves only declared binding references so
// unrelated process environment values can never cross the apply boundary.
func workspaceProfileBindingValues(serviceName string, profile map[string]interface{}) (map[string]string, error) {
	bindings, _ := profile["bindings"].([]interface{})
	values := map[string]string{}
	for _, raw := range bindings {
		binding, _ := raw.(map[string]interface{})
		name := envRefName(fmt.Sprint(binding["value"]))
		if name == "" {
			continue
		}
		value, ok := os.LookupEnv(name)
		if !ok {
			return nil, fmt.Errorf("workspace service %q profile binding environment variable %s is not set", serviceName, name)
		}
		values[name] = value
	}
	return values, nil
}

func resolveMaybeEnv(value string) (string, error) {
	if value = strings.TrimSpace(value); value != "" {
		envRef := envRefName(value)
		if envRef == "" {
			return value, nil
		}
		// `$VAR` in config is a pointer to operator-local secret material; only
		// resolve it during apply so plan/state can remain shareable.
		return lookupRequiredEnv(envRef)
	}
	return "", nil
}

// lookupRequiredEnv fails closed so an unset local secret cannot silently apply empty credential material.
func lookupRequiredEnv(envName string) (string, error) {
	resolved := os.Getenv(envName)
	if strings.TrimSpace(resolved) == "" {
		return "", fmt.Errorf("%s is not set", envName)
	}
	return resolved, nil
}

// IsEnvironmentReference exposes the parser's canonical whole-value $ENV
// check so sync can preserve safe references without duplicating its grammar.
func IsEnvironmentReference(value string) bool {
	return envRefName(value) != ""
}

// envRefName accepts whole-value $VAR, ${VAR}, or ${env.VAR} references so plan
// documents keep a clear "this value comes from local env" shape without shell expansion.
func envRefName(value string) string {
	value = strings.TrimSpace(value)
	// Support braced ${VAR} and ${env.VAR} references alongside unbraced $VAR.
	if strings.HasPrefix(value, "${") && strings.HasSuffix(value, "}") {
		inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(value, "${"), "}"))
		// Allow explicit ${env.VAR} namespace used in TypeScript connection profile bindings.
		if strings.HasPrefix(inner, "env.") {
			inner = strings.TrimPrefix(inner, "env.")
		}
		return validEnvName(inner)
	}
	// Support unbraced $VAR environment references.
	if strings.HasPrefix(value, "$") {
		return validEnvName(strings.TrimPrefix(value, "$"))
	}
	return ""
}

// validEnvName mirrors shell-style env identifiers closely enough for config
// validation without expanding arbitrary shell syntax.
func validEnvName(name string) string {
	if name == "" {
		return ""
	}
	for i, r := range name {
		if validEnvNameRune(i, r) {
			continue
		}
		return ""
	}
	return name
}

// validEnvNameRune deliberately avoids shell expansion semantics; config may
// name an env var, but it should not execute or interpolate shell syntax.
func validEnvNameRune(index int, r rune) bool {
	return r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || index > 0 && r >= '0' && r <= '9'
}
