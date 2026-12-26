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

	"gopkg.in/yaml.v3"
)

// LoadRun loads the config files required for a CLI run.
// If path is empty, it discovers from the .fused/ directory.
func LoadRun(path string) (*Run, error) {
	if path != "" {
		return loadSingleConfig(path)
	}
	return loadFusedDirectory()
}

// loadSingleConfig parses one explicit file and normalizes local-only document types for Engine routing.
func loadSingleConfig(path string) (*Run, error) {
	parsed, err := ParseFile(path)
	// A scoped services document must be normalized before it is sent through the workspace plan endpoint.
	if err != nil {
		return nil, err
	}
	if parsed.Kind == KindWorkspace && parsed.Workspace.Type == KindServices {
		parsed, err = mergeWorkspaceConfigs([]*ParsedConfig{parsed})
		// Normalization preserves the local source hash while removing the local-only document discriminator.
		if err != nil {
			return nil, err
		}
	}
	return &Run{Configs: []*ParsedConfig{parsed}}, nil
}

// loadFusedDirectory collects the supported local YAML and v2 TypeScript declarations into one planning run.
func loadFusedDirectory() (*Run, error) {
	fusedDir := ".fused"
	hasDotFused, err := directoryExists(fusedDir)
	// Surface unreadable .fused metadata instead of masking it as absence.
	if err != nil {
		return nil, fmt.Errorf("failed to access .fused directory: %w", err)
	}
	hasCodeDir, err := directoryExists("fused")
	// Surface unreadable fused/ metadata instead of skipping v2 projects silently.
	if err != nil {
		return nil, fmt.Errorf("failed to access fused directory: %w", err)
	}
	// Preserve the established diagnostic when neither config root exists.
	if !hasDotFused && !hasCodeDir {
		return nil, fmt.Errorf("no .fused directory found")
	}
	var projects []DiscoveredProject
	// Discover v2 service and app roots under fused/ once so services can be planned/published ahead of consumer apps.
	if hasCodeDir {
		projects, err = DiscoverProjectEntries(".")
		// Surface any graph, symlink, cycle, or v1 syntax error before planning begins.
		if err != nil {
			return nil, err
		}
	}
	run := &Run{}
	// Load workspace service allowlists first so newly activated parent contracts exist before service extensions or apps.
	if hasDotFused {
		if err := appendWorkspaceConfig(run, fusedDir); err != nil {
			return nil, err
		}
	}
	// Order shared v2 service(...) extensions ahead of apps so cross-repo/shared service defaults publish first.
	appendDiscoveredProjectsByKind(run, projects, ProjectRootService)
	// Continue loading YAML declarations from .fused/ for sdk, mcp, and webhook kinds.
	if hasDotFused {
		if err := appendDesiredConfigs(run, filepath.Join(fusedDir, "sdks"), KindSDK); err != nil {
			return nil, err
		}
		// Reject retired v1 Unified App declarations explicitly instead of planning them silently.
		if err := rejectLegacyUnifiedAppDir(filepath.Join(fusedDir, "unified_app")); err != nil {
			return nil, err
		}
		if err := appendDesiredConfigs(run, filepath.Join(fusedDir, "mcps"), KindMCP); err != nil {
			return nil, err
		}
		if err := appendDesiredConfigs(run, filepath.Join(fusedDir, "webhooks"), KindWebhook); err != nil {
			return nil, err
		}
	}
	// Append v2 app(...) roots after workspace and published service declarations while keeping helper modules excluded.
	appendDiscoveredProjectsByKind(run, projects, ProjectRootApp)
	return run, rejectDuplicateConfigIdentities(run.Configs)
}

// directoryExists reports whether path exists as a directory and fails if it exists as another file type.
func directoryExists(path string) (bool, error) {
	info, err := os.Stat(path)
	// Definite absence lets callers distinguish optional directories from access errors.
	if os.IsNotExist(err) {
		return false, nil
	}
	// Non-absence stat errors cannot be ignored safely.
	if err != nil {
		return false, err
	}
	// A regular file occupying a config root directory is a layout error.
	if !info.IsDir() {
		return false, fmt.Errorf("%s must be a directory", path)
	}
	return true, nil
}

// rejectLegacyUnifiedAppDir stops planning when retired .fused/unified_app files remain on disk.
func rejectLegacyUnifiedAppDir(dir string) error {
	exists, err := directoryExists(dir)
	// Missing legacy directory is the expected v2 state.
	if err != nil || !exists {
		return err
	}
	entries, err := os.ReadDir(dir)
	// Surface unreadable directories instead of assuming they are empty.
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", dir, err)
	}
	for _, entry := range entries {
		// Ignore directories and hidden state markers; flag any legacy config or source file.
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		return fmt.Errorf("v1 .fused/unified_app/%s is no longer supported; move your app to fused/apps/<name>.ts using export default app(...)", entry.Name())
	}
	return nil
}

// appendDiscoveredProjectsByKind appends discovered v2 project roots matching targetKind in deterministic EntryPath order.
func appendDiscoveredProjectsByKind(run *Run, projects []DiscoveredProject, targetKind ProjectRootKind) {
	for i := range projects {
		proj := projects[i]
		// Filter strictly to the requested root kind so service extensions and app deployments preserve their phase ordering.
		if proj.Meta.Kind != targetKind {
			continue
		}
		run.Configs = append(run.Configs, newParsedProjectConfig(proj, proj.Envelope.EntryPath))
	}
}

// ensureFusedDirectory validates that a .fused directory path exists and is a directory.
func ensureFusedDirectory(fusedDir string) error {
	exists, err := directoryExists(fusedDir)
	// Propagate file-type or permission errors directly.
	if err != nil {
		return err
	}
	// Preserve the established missing-directory error message.
	if !exists {
		return fmt.Errorf("no .fused directory found")
	}
	return nil
}

// appendWorkspaceConfig composes optional aggregate and services documents into one sparse workspace request.
func appendWorkspaceConfig(run *Run, fusedDir string) error {
	paths, err := DiscoverWorkspaceConfigPaths(fusedDir)
	// An unreadable services directory cannot safely produce a partial workspace plan.
	if err != nil {
		return err
	}
	// Workspaces managed entirely through the UI need no local workspace document.
	if len(paths) == 0 {
		return nil
	}
	configs := make([]*ParsedConfig, 0, len(paths))
	for _, wsPath := range paths {
		parsed, parseErr := ParseFile(wsPath)
		// Every discovered file must be a complete document so it remains independently usable with --file.
		if parseErr != nil {
			return parseErr
		}
		// A misplaced app document must not silently join the sparse workspace request.
		if parsed.Kind != KindWorkspace {
			return fmt.Errorf("expected workspace config or services type in %s", wsPath)
		}
		isRoot := filepath.Clean(wsPath) == filepath.Clean(filepath.Join(fusedDir, "workspace.yaml"))
		// The conventional aggregate file retains kind: workspace for backward compatibility and explicit full imports.
		if isRoot && parsed.Workspace.Kind != KindWorkspace {
			return fmt.Errorf("expected kind: workspace in %s", wsPath)
		}
		// Files under .fused/services use the first-class type: services discriminator.
		if !isRoot && parsed.Workspace.Type != KindServices {
			return fmt.Errorf("expected type: services in %s", wsPath)
		}
		configs = append(configs, parsed)
	}
	merged, err := mergeWorkspaceConfigs(configs)
	// Duplicate ownership is ambiguous because two local documents cannot safely manage the same service or bucket.
	if err != nil {
		return err
	}
	run.Configs = append(run.Configs, merged)
	return nil
}

// DiscoverWorkspaceConfigPaths returns the optional aggregate file plus recursively discovered services documents in stable order.
func DiscoverWorkspaceConfigPaths(fusedDir string) ([]string, error) {
	paths := make([]string, 0)
	rootPath := filepath.Join(fusedDir, "workspace.yaml")
	// The aggregate workspace file remains an optional member of the sparse local declaration set.
	if info, err := os.Stat(rootPath); err == nil && !info.IsDir() {
		paths = append(paths, rootPath)
	} else if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to access %s: %w", rootPath, err)
	}
	servicesDir := filepath.Join(fusedDir, "services")
	// A missing services directory is valid for UI-only and aggregate-file workspaces.
	if _, err := os.Stat(servicesDir); os.IsNotExist(err) {
		sort.Strings(paths)
		return paths, nil
	} else if err != nil {
		return nil, fmt.Errorf("failed to access %s: %w", servicesDir, err)
	}
	err := filepath.WalkDir(servicesDir, func(path string, entry fs.DirEntry, walkErr error) error {
		// Filesystem traversal errors must stop discovery before any incomplete bundle is planned.
		if walkErr != nil {
			return walkErr
		}
		// Directories and non-YAML files are organizational details, not service declarations.
		if entry.IsDir() || !isYAMLFile(entry.Name()) {
			return nil
		}
		paths = append(paths, path)
		return nil
	})
	// Stable ordering makes the composite source hash independent of filesystem enumeration order.
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	return paths, nil
}

// ValidateWorkspaceConfigPaths preflights a selected workspace document set so sync cannot write through ambiguous ownership.
func ValidateWorkspaceConfigPaths(paths []string) error {
	configs := make([]*ParsedConfig, 0, len(paths))
	for _, path := range paths {
		parsed, err := ParseFile(path)
		// Every selected document must parse before aggregate ownership can be trusted.
		if err != nil {
			return err
		}
		// Non-workspace documents cannot participate in service ownership validation.
		if parsed.Kind != KindWorkspace {
			return fmt.Errorf("expected workspace config or services type in %s", path)
		}
		configs = append(configs, parsed)
	}
	// An empty local workspace has no ownership conflicts to validate.
	if len(configs) == 0 {
		return nil
	}
	_, err := mergeWorkspaceConfigs(configs)
	return err
}

// mergeWorkspaceConfigs composes aggregate and services documents into one Engine workspace request without exposing local paths.
func mergeWorkspaceConfigs(configs []*ParsedConfig) (*ParsedConfig, error) {
	// A single aggregate document already has the Engine wire shape and retains conventional receipt behavior.
	if len(configs) == 1 && configs[0].Workspace.Type != KindServices {
		return configs[0], nil
	}
	mergedPath := filepath.Join(".fused", "workspace")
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
	}
	// Multi-document plans bind receipts to every local source; one-file plans retain the file's ordinary content hash.
	if len(configs) > 1 {
		mergedHash = fmt.Sprintf("sha256:%x", hasher.Sum(nil))
	}
	merged.SourceHash = mergedHash
	return merged, nil
}

// appendDesiredConfigs discovers one kind-specific directory without letting
// a misplaced document silently run through a different command surface.
func appendDesiredConfigs(run *Run, configDir string, expectedKind ConfigKind) error {
	if _, err := os.Stat(configDir); err != nil {
		return nil
	}
	return filepath.WalkDir(configDir, func(p string, d fs.DirEntry, err error) error {
		return appendDesiredConfig(run, p, d, err, expectedKind)
	})
}

// appendDesiredConfig admits only source-owned Unified Apps and preserves YAML discovery for other kinds.
func appendDesiredConfig(run *Run, p string, d fs.DirEntry, walkErr error, expectedKind ConfigKind) error {
	// Other resources still require YAML while Unified Apps require TypeScript.
	if walkErr != nil || d.IsDir() || (!isYAMLFile(d.Name()) && !(expectedKind == KindUnifiedApp && isTypeScriptFile(d.Name()))) {
		return walkErr
	}
	parsed, err := ParseFile(p)
	if err != nil {
		return err
	}
	if parsed.Kind != expectedKind {
		return fmt.Errorf("expected %s kind in %s, got %s", expectedKind, p, parsed.Kind)
	}
	run.Configs = append(run.Configs, parsed)
	return nil
}

func isYAMLFile(name string) bool {
	return strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")
}

// isTypeScriptFile limits source-owned declarations to the two hosted TypeScript extensions.
func isTypeScriptFile(name string) bool {
	return strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".tsx")
}

// rejectDuplicateConfigIdentities allows independently versioned apps and services while
// ensuring one desired-state file owns each immutable app, service extension, or webhook identity.
func rejectDuplicateConfigIdentities(configs []*ParsedConfig) error {
	seenKeys := make(map[string]string)
	for _, cfg := range configs {
		// Workspace configs are already merged into a single sparse intent before reaching this check.
		if cfg.Kind != KindSDK && cfg.Kind != KindMCP && cfg.Kind != KindUnifiedApp && cfg.Kind != KindPublishedService && cfg.Kind != KindWebhook {
			continue
		}
		// Reject competing files claiming the same immutable config_key before any network call is issued.
		if existingPath, ok := seenKeys[cfg.ConfigKey]; ok {
			return fmt.Errorf("duplicate config identity %q found in %s and %s", cfg.ConfigKey, existingPath, cfg.Path)
		}
		seenKeys[cfg.ConfigKey] = cfg.Path
	}
	return nil
}

// ParseFile reads a file and parses it into the appropriate config struct based on its kind.
func ParseFile(path string) (*ParsedConfig, error) {
	// TypeScript entries are parsed through the non-executing v2 project reader, which also rejects v1 buildUnifiedApp syntax.
	if isTypeScriptFile(path) {
		return ParseProjectEntryFile(path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file %q: %w", path, err)
	}

	return Parse(data, path)
}

// Parse parses YAML data into the appropriate config struct.
func Parse(data []byte, sourcePath string) (*ParsedConfig, error) {
	var base BaseConfig
	if err := yaml.Unmarshal(data, &base); err != nil {
		return nil, fmt.Errorf("failed to parse base config: %w", err)
	}

	if base.APIVersion == "" {
		return nil, fmt.Errorf("config apiVersion is required; use %q", APIVersionV1)
	}
	if base.APIVersion != APIVersionV1 {
		return nil, fmt.Errorf("unsupported config apiVersion %q; use %q", base.APIVersion, APIVersionV1)
	}
	kind, err := effectiveConfigKind(base)
	// The two discriminators are mutually exclusive so file identity cannot depend on precedence.
	if err != nil {
		return nil, err
	}
	// Unified App YAML is retired; direct users to v2 multi-file TypeScript projects.
	if kind == KindUnifiedApp {
		return nil, fmt.Errorf("Unified App YAML is no longer supported; define your app in fused/apps/<name>.ts using export default app(...)")
	}
	// Published service extensions are TypeScript-only roots under fused/services/*.ts.
	if kind == KindPublishedService {
		return nil, fmt.Errorf("Published service YAML is not supported; define your service in fused/services/<name>.ts using export default service(...)")
	}

	hash := sha256.Sum256(data)
	parsed := &ParsedConfig{
		Kind:       kind,
		Path:       sourcePath,
		SourceHash: fmt.Sprintf("sha256:%x", hash),
	}

	if err := parseTypedConfig(data, kind, parsed); err != nil {
		return nil, err
	}

	if err := validateConfig(parsed); err != nil {
		return nil, err
	}

	return parsed, nil
}

// effectiveConfigKind maps the local-only type: services discriminator onto the existing workspace execution path.
func effectiveConfigKind(base BaseConfig) (ConfigKind, error) {
	// A document cannot declare two competing top-level identities.
	if base.Kind != "" && base.Type != "" {
		return "", fmt.Errorf("config must set exactly one of kind or type")
	}
	// Scoped service files are planned as sparse workspace intent after local composition.
	if base.Kind == "" && base.Type == KindServices {
		return KindWorkspace, nil
	}
	// Unknown type values are diagnosed separately from established kind values.
	if base.Kind == "" && base.Type != "" {
		return "", fmt.Errorf("unknown config type: %q", base.Type)
	}
	return base.Kind, nil
}

// parseTypedConfig keeps kind-specific decoding explicit so retired fields
// cannot leak between workspace, SDK, and MCP documents.
func parseTypedConfig(data []byte, kind ConfigKind, parsed *ParsedConfig) error {
	switch kind {
	case KindWorkspace:
		var wsConfig WorkspaceConfig
		if err := strictUnmarshal(data, &wsConfig); err != nil {
			return fmt.Errorf("failed to parse workspace config: %w", err)
		}
		parsed.Workspace = &wsConfig
		parsed.ConfigKey = "workspace"
	case KindSDK:
		// App config keys include version so plan/apply receipts cannot cross
		// immutable releases that share a human-readable family name.
		var sdkConfig SDKConfig
		if err := strictUnmarshal(data, &sdkConfig); err != nil {
			return fmt.Errorf("failed to parse sdk config: %w", err)
		}
		parsed.SDK = &sdkConfig
		parsed.ConfigKey = appConfigKey(KindSDK, sdkConfig.Name, sdkConfig.Version)
	case KindMCP:
		// MCP and SDK share the app shape but keep distinct key prefixes so
		// Engine can route each desired state to its own executor without legacy targets.
		var mcpConfig MCPConfig
		if err := strictUnmarshal(data, &mcpConfig); err != nil {
			return fmt.Errorf("failed to parse mcp config: %w", err)
		}
		parsed.MCP = &mcpConfig
		parsed.ConfigKey = appConfigKey(KindMCP, mcpConfig.Name, mcpConfig.Version)
	case KindWebhook:
		// kind: webhook has no version -- unlike SDK/MCP it's not an
		// immutable release, it's a continuously-reconciled registration
		// bundle (like kind: workspace), so its config key is just its name.
		var webhookConfig WebhookConfig
		if err := strictUnmarshal(data, &webhookConfig); err != nil {
			return fmt.Errorf("failed to parse webhook config: %w", err)
		}
		parsed.Webhook = &webhookConfig
		parsed.ConfigKey = fmt.Sprintf("webhook:%s", webhookConfig.Name)
	default:
		return fmt.Errorf("unknown config kind: %q", kind)
	}
	return nil
}

// validateConfig performs basic semantic validation on the parsed config.
func validateConfig(parsed *ParsedConfig) error {
	switch parsed.Kind {
	case KindSDK:
		return validateSDKConfig(parsed.SDK)
	case KindUnifiedApp:
		return validateAppConfig(parsed.UnifiedApp, KindUnifiedApp)
	case KindMCP:
		return validateMCPConfig(parsed.MCP)
	case KindWorkspace:
		return validateWorkspaceConfig(parsed.Workspace)
	case KindWebhook:
		return validateWebhookConfig(parsed.Webhook)
	}
	return nil
}

// validateWebhookConfig validates kind: webhook structure, secret-ref grammar,
// and managed lifecycle options before hashing or sending the config to Engine.
func validateWebhookConfig(cfg *WebhookConfig) error {
	// Every kind: webhook bundle needs a non-empty registration identity name.
	if strings.TrimSpace(cfg.Name) == "" {
		return fmt.Errorf("webhook config requires a name")
	}
	// Empty webhook bundles cannot produce any registrations.
	if len(cfg.Services) == 0 {
		return fmt.Errorf("webhook config %q requires at least one service", cfg.Name)
	}
	for svcName, svc := range cfg.Services {
		// Validate managed lifecycle structure and mutual exclusion with relay before checking secrets.
		if err := validateWebhookServiceManaged(cfg.Name, svcName, svc); err != nil {
			return err
		}
		// Secret is optional for unsigned providers, relay sources, and managed webhooks.
		if strings.TrimSpace(svc.Secret) == "" {
			continue
		}
		if !isBucketSecretRef(svc.Secret) {
			return fmt.Errorf(`webhook config %q service %q secret must be "${bucket.<name>.secret.<key>}" or "${bucket.secret.<key>}"`, cfg.Name, svcName)
		}
	}
	return nil
}

// validateWebhookServiceManaged enforces structural invariants on services.<slug>.managed in CLI config files.
func validateWebhookServiceManaged(configName, svcName string, svc WebhookService) error {
	// Non-managed webhook services retain their existing manual or relay behavior.
	if svc.Managed == nil {
		return nil
	}
	// Relay sources already own remote registration through a broker, so managed and relay are mutually exclusive.
	if svc.Relay != nil {
		return fmt.Errorf("webhook config %q service %q cannot set both managed and relay", configName, svcName)
	}
	// Managed webhooks require an explicit bucket to source provider or OAuth credentials.
	if strings.TrimSpace(svc.Managed.Bucket) == "" {
		return fmt.Errorf("webhook config %q service %q managed.bucket is required", configName, svcName)
	}
	// An explicit managed.auth block must declare an auth type.
	if svc.Managed.Auth != nil && strings.TrimSpace(svc.Managed.Auth.Type) == "" {
		return fmt.Errorf("webhook config %q service %q managed.auth.type is required", configName, svcName)
	}
	// Reject blank event entries so provider subscription filters stay clean.
	for _, event := range svc.Managed.Events {
		if strings.TrimSpace(event) == "" {
			return fmt.Errorf("webhook config %q service %q managed.events cannot contain empty values", configName, svcName)
		}
	}
	// Reject blank parameter keys before Engine validates them against the service contract.
	for key := range svc.Managed.Params {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("webhook config %q service %q managed.params cannot contain an empty key", configName, svcName)
		}
	}
	return nil
}

func validateSDKConfig(cfg *SDKConfig) error {
	if cfg.Name == "" {
		return fmt.Errorf("sdk config requires a name")
	}
	if err := validateAppConfig(cfg, KindSDK); err != nil {
		return err
	}
	return nil
}

// validateMCPConfig reuses the app rules while preserving MCP-specific
// language and webhook restrictions.
func validateMCPConfig(cfg *MCPConfig) error { return validateAppConfig(cfg, KindMCP) }

// validateAppConfig centralizes shared identity, selection, and auth
// policy checks so SDK and MCP files cannot drift.
func validateAppConfig(cfg *AppConfig, kind ConfigKind) error {
	// Every app identity needs a stable human-readable name before deeper validation.
	if cfg.Name == "" {
		return fmt.Errorf("%s config requires a name", kind)
	}
	// Immutable app versions must remain compatible with Registry SemVer identity.
	if !appVersionPattern.MatchString(cfg.Version) {
		return fmt.Errorf("%s config requires a SemVer-compatible version", kind)
	}
	// SDK and MCP kind-specific fields are checked separately to keep shared selection logic small.
	if err := validateAppKindFields(cfg, kind); err != nil {
		return err
	}
	// Runtime bucket authority must be explicit before a config can be hashed or sent.
	if err := validateRuntimeBucketConfig(cfg, kind); err != nil {
		return err
	}
	// Hosted references grant only the explicitly named and versioned capabilities.
	if err := validateUnifiedAppReferences(cfg, kind); err != nil {
		return err
	}
	// Local capabilities must include immutable catalogue pins before planning.
	if err := validateBridgeReferences(cfg); err != nil {
		return err
	}
	// Empty consumers cannot publish a runtime with no selected capabilities.
	// Whole-agent selections are validated independently from provider operations.
	if err := validateAgentReferences(cfg, kind); err != nil {
		return err
	}
	if len(cfg.Services) == 0 && len(cfg.UnifiedApps) == 0 && len(cfg.Bridges) == 0 && len(cfg.Agents) == 0 {
		return fmt.Errorf("%s config requires at least one service", kind)
	}
	// Per-service validation owns webhook and selection invariants for both app kinds.
	if err := validateAppServices(cfg.Services, kind, cfg.WebhookAttachment); err != nil {
		return err
	}
	return nil
}

// validateAppKindFields enforces the small set of SDK- and MCP-specific
// package fields before shared service and Unified App attachment validation.
func validateAppKindFields(cfg *AppConfig, kind ConfigKind) error {
	// Kind-specific helpers keep this shared boundary below the complexity budget as the contracts diverge.
	if kind == KindSDK {
		return validateSDKKindFields(cfg)
	}
	// Authored code is admitted only for the distinct hosted Unified App kind.
	if kind == KindUnifiedApp {
		return validateUnifiedAppKindFields(cfg)
	}
	// MCP is the only remaining app kind with hosted-runtime-only fields.
	if kind == KindMCP {
		return validateMCPKindFields(cfg)
	}
	return nil
}

// validateSDKKindFields admits only fields that influence generated SDK output.
func validateSDKKindFields(cfg *AppConfig) error {
	// Remote discovery is meaningful only for hosted MCP versions.
	if cfg.FusedIntelligentClassifier {
		return fmt.Errorf("sdk config must not set fused-intelligent-classifier")
	}
	// SDK generation supports only Registry-owned emitters.
	if !isSDKLanguage(cfg.Language) {
		return fmt.Errorf("invalid language %q", cfg.Language)
	}
	// The compiler identity has its own admission rule so package validation remains bounded.
	if err := validateSDKBundleDigest(cfg); err != nil {
		return err
	}
	// Server identity prose belongs only to MCP; accepting it on SDK would mutate source state without changing output.
	if strings.TrimSpace(cfg.Description) != "" {
		return fmt.Errorf("sdk config must not set description")
	}
	// Hosted MCP delivery requires an authored server summary within the Engine's bounded initialize contract.
	if cfg.MCP != nil {
		if strings.TrimSpace(cfg.MCP.Description) == "" || len(cfg.MCP.Description) > maxMCPServerDescriptionLength {
			return fmt.Errorf("sdk mcp description is required and must be at most %d bytes", maxMCPServerDescriptionLength)
		}
		for name, service := range cfg.Services {
			// MCP event resources need an explicit finite set even when SDK generation can select all.
			if service.WebhooksSelectAll {
				return fmt.Errorf("sdk mcp service %q must select explicit webhook events instead of webhooks_select_all", name)
			}
		}
	}
	return nil
}

// validateSDKBundleDigest binds authored code only to the supported runtime and exact compiler bytes.
func validateSDKBundleDigest(cfg *AppConfig) error {
	// SDK package identity never owns a compiler bundle; that is a separate App family kind.
	if cfg.BundleDigest != "" || cfg.Source != "" {
		return fmt.Errorf("source and bundle_digest require kind: unified_app")
	}
	return nil
}

// validateUnifiedAppKindFields admits inline TypeScript source under its own hosted App kind.
func validateUnifiedAppKindFields(cfg *AppConfig) error {
	// The runtime is TypeScript by kind, including normalized source-owned declarations.
	if cfg.Language != "" && cfg.Language != "typescript" {
		return fmt.Errorf("Unified App config supports only TypeScript")
	}
	// Unified Apps never emit SDK packages, so an explicit true would promise unsupported output.
	if cfg.Generate != nil && *cfg.Generate {
		return fmt.Errorf("Unified App config cannot generate an SDK package")
	}
	if err := validateExecutionCodeSource(cfg); err != nil {
		return err
	}
	// Classifier consent has no effect on authored execution and must not enter its immutable state.
	if cfg.FusedIntelligentClassifier {
		return fmt.Errorf("Unified App config must not set MCP-only discovery fields")
	}
	// The browser editor includes a human-readable summary; keep it bounded like other app metadata.
	if len(cfg.Description) > maxMCPServerDescriptionLength {
		return fmt.Errorf("Unified App description must be at most %d bytes", maxMCPServerDescriptionLength)
	}
	if err := validateExecutionDeliveryFields(cfg); err != nil {
		return err
	}
	return validateExecutionOperationScope(cfg.Services, len(cfg.UnifiedApps)+len(cfg.Bridges)+len(cfg.Agents))
}

// validateExecutionCodeSource requires bounded inline source and rejects caller-supplied bundle digests.
func validateExecutionCodeSource(cfg *AppConfig) error {
	// Precompiled bundle attachment is removed; Unified Apps must let Engine compile inline source.
	if cfg.BundleDigest != "" {
		return fmt.Errorf("Unified App config must not set bundle_digest")
	}
	// Inline source is required and bounded before any plan request allocates compiler resources.
	if strings.TrimSpace(cfg.Source) == "" || len(cfg.Source) > MaxProjectTotalBytes {
		return fmt.Errorf("execution source must be nonempty and at most 256 KiB")
	}
	return nil
}

// validateExecutionDeliveryFields requires a bucket and bounded MCP metadata for optional transport.
func validateExecutionDeliveryFields(cfg *AppConfig) error {
	// Provider credentials remain scoped to one declared bucket.
	if strings.TrimSpace(cfg.Bucket) == "" {
		return fmt.Errorf("Unified App config requires a bucket")
	}
	// Optional MCP delivery reuses the existing server metadata contract.
	if cfg.MCP != nil && (strings.TrimSpace(cfg.MCP.Description) == "" || len(cfg.MCP.Description) > maxMCPServerDescriptionLength) {
		return fmt.Errorf("execution mcp description is required and must be at most %d bytes", maxMCPServerDescriptionLength)
	}
	return nil
}

// validateExecutionOperationScope mirrors Engine's finite manifest cap and event-only trigger rule.
func validateExecutionOperationScope(services map[string]AppService, attachmentCount int) error {
	operationCount := 0
	eventCount := 0
	for _, service := range services {
		// The authored operation owns the public execute name across REST and MCP.
		if service.SelectAll {
			return fmt.Errorf("Unified App config requires explicit operations so execute cannot be selected as a raw operation")
		}
		for _, operation := range service.Operations {
			// The entry point name cannot be shadowed by a provider operation.
			if operation == "execute" {
				return fmt.Errorf("Unified App config reserves raw operation execute")
			}
			operationCount++
		}
		eventCount += len(service.Webhooks)
		// An explicit all-event selector is sufficient evidence for an event-only app.
		if service.WebhooksSelectAll {
			eventCount++
		}
	}
	// Hosted dependencies and inbound events can supply the entire app capability surface.
	if operationCount > 64 || (operationCount == 0 && eventCount == 0 && attachmentCount == 0) {
		return fmt.Errorf("Unified App config requires an attached app, an event, or 1 to 64 selected operations")
	}
	return nil
}

// validateMCPKindFields admits only fields consumed by the hosted MCP runtime.
func validateMCPKindFields(cfg *AppConfig) error {
	// Authored execution code belongs to the separate hosted App family kind.
	if cfg.Source != "" {
		return fmt.Errorf("source requires kind: unified_app")
	}
	// A standalone MCP config cannot recursively request another hosted delivery.
	if cfg.MCP != nil {
		return fmt.Errorf("mcp config must not set nested mcp delivery")
	}
	// MCP apps are hosted by Engine and therefore do not choose a package language.
	if strings.TrimSpace(cfg.Language) != "" {
		return fmt.Errorf("mcp config must not set language")
	}
	// generate: only describes whether a downloadable package is built, which
	// has no meaning for an Engine-hosted MCP server. AppConfig is shared
	// between the two kinds, so reject it here rather than letting it decode
	// silently into a field nothing reads.
	if cfg.Generate != nil {
		return fmt.Errorf("mcp config must not set generate")
	}
	// Standalone MCP declarations cannot attach hosted SDK compiler output.
	if cfg.BundleDigest != "" {
		return fmt.Errorf("mcp config must not set bundle_digest")
	}
	// MCP hosts need a useful server-level routing signal before clients decide which connector to invoke.
	if strings.TrimSpace(cfg.Description) == "" {
		return fmt.Errorf("mcp config requires a server description")
	}
	// The initialize response is model context, so bound authored prose independently from operation documentation.
	if len(cfg.Description) > maxMCPServerDescriptionLength {
		return fmt.Errorf("mcp config description must be at most %d bytes", maxMCPServerDescriptionLength)
	}
	return nil
}

// validateAppServices keeps shared operation and event selection rules at the app boundary.
func validateAppServices(services map[string]SDKService, kind ConfigKind, webhookAttachment string) error {
	for svcName, svc := range services {
		// Kind-specific diagnostics keep shared validation actionable for both app kinds.
		if err := validateAppService(svcName, svc, kind); err != nil {
			return err
		}
		// The first MCP notification surface uses exact event resources; an unbounded selector cannot be represented safely yet.
		if kind == KindMCP && svc.WebhooksSelectAll {
			return fmt.Errorf("mcp service %q must select explicit webhook events instead of webhooks_select_all", svcName)
		}
		if (len(svc.Webhooks) > 0 || svc.WebhooksSelectAll) && strings.TrimSpace(webhookAttachment) == "" {
			return fmt.Errorf("%s service %q selects webhook events but the app has no webhook_attachment", kind, svcName)
		}
	}
	return nil
}

var appVersionPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

const maxMCPServerDescriptionLength = 1024

// isSDKLanguage limits package generation to emitters the Registry owns.
func isSDKLanguage(language string) bool {
	return language == "typescript" || language == "go" || language == "python"
}

// appConfigKey includes version because app releases are immutable
// desired-state identities rather than revisions of one mutable row.
func appConfigKey(kind ConfigKind, name, version string) string {
	return fmt.Sprintf("%s:%s:%s", kind, name, version)
}

// strictUnmarshal makes misspelled config fields actionable instead of
// silently dropping security or selection policy.
func strictUnmarshal(data []byte, target any) error {
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	return decoder.Decode(target)
}

// validateAppService checks capability selection and exact auth intent shared by SDK and MCP configs.
func validateAppService(name string, svc SDKService, kind ConfigKind) error {
	// An event-only service is a complete receive capability for both SDK and MCP apps.
	if len(svc.Operations) == 0 && !svc.SelectAll && len(svc.Webhooks) == 0 && !svc.WebhooksSelectAll && svc.MCP == nil {
		return fmt.Errorf("%s service %q requires at least one operation, webhook, or imported MCP capability", kind, name)
	}
	// Explicit operation IDs and select-all are competing authorities, so accepting
	// both would make the generated surface depend on downstream precedence.
	if len(svc.Operations) > 0 && svc.SelectAll {
		return fmt.Errorf("%s service %q must select exactly one of operations or select_all: true", kind, name)
	}
	// Imported selections must be useful, explicit, and limited to the MCP runtime.
	if err := ValidateImportedMCP(svc.MCP, kind); err != nil {
		return fmt.Errorf("service %q: %w", name, err)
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

func validateWorkspaceService(name string, svc WorkspaceService) error {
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

// isBucketSecretRef matches exactly the forms internal/shared/secretref
// accepts on the Engine: an explicit "${bucket.<name>.secret.<key>}" or the
// default-bucket shorthand "${bucket.secret.<key>}" (the CLI never needs to
// author the "env" counterpart here -- a webhook secret ref is always meant
// to be a secret -- but syntax validation still accepts it so a config that
// is merely the wrong kind fails at apply time with Engine's clearer error
// instead of a generic CLI parse rejection). This module can't import Engine
// internals directly (separate Go module), so it's kept in sync by hand --
// see secretref.Parse/SingleTag for the source of truth.
func isBucketSecretRef(value string) bool {
	inner, ok := bucketRefTagContents(value)
	if !ok {
		return false
	}
	return isBucketRefPath(inner)
}

// bucketRefTagContents accepts value only when it is exactly one ${...} tag,
// matching secretref.SingleTag's whole-value-only rule.
func bucketRefTagContents(value string) (string, bool) {
	if !strings.HasPrefix(value, "${") || !strings.HasSuffix(value, "}") {
		return "", false
	}
	inner := value[2 : len(value)-1]
	return inner, inner != ""
}

// isBucketRefPath classifies the already-extracted tag contents.
func isBucketRefPath(path string) bool {
	parts := strings.Split(path, ".")
	switch {
	case len(parts) == 4 && parts[0] == "bucket" && isBucketRefKindWord(parts[2]):
		return parts[1] != "" && parts[3] != ""
	case len(parts) == 3 && parts[0] == "bucket" && isBucketRefKindWord(parts[1]):
		return parts[2] != ""
	default:
		return false
	}
}

// isBucketRefKindWord accepts the same two kind words secretref.Kind does.
func isBucketRefKindWord(word string) bool {
	return word == "env" || word == "secret"
}

func validateWorkspaceExecutionPolicy(name, version string, policy *ExecutionPolicy) error {
	if policy == nil {
		return nil
	}
	retry, err := workspaceExecutionPolicyRetry(policy)
	if err != nil {
		return workspaceExecutionPolicyValidationError(name, version, err.Error())
	}
	if err := validateWorkspaceExecutionPolicyTimeout(policy.TimeoutMs); err != nil {
		return workspaceExecutionPolicyValidationError(name, version, err.Error())
	}
	if err := validateWorkspaceServerVariables(policy.ServerVariables); err != nil {
		return workspaceExecutionPolicyValidationError(name, version, err.Error())
	}
	if policy.Reset {
		if err := validateWorkspaceExecutionPolicyReset(policy, retry); err != nil {
			return workspaceExecutionPolicyValidationError(name, version, err.Error())
		}
		return nil
	}
	// rate_limit/retry are no longer individually mandatory -- base_url,
	// pagination, event_extraction_path, and incoming_webhook_config are all
	// legitimate to set on their own (workspaceExecutionPolicyFromRemote/
	// workspaceVersionExecutionPolicyFromRemote in cmd/workspace_sync.go
	// already round-trip pagination-only or base_url-only policies from the
	// Registry, so requiring rate_limit/retry here rejected the CLI's own
	// sync output). Still reject a genuinely empty block -- one with none of
	// the configurable fields set -- since that's never a meaningful policy.
	if workspaceExecutionPolicyEmpty(policy, retry) {
		return workspaceExecutionPolicyValidationError(name, version,
			"requires at least one of rate_limit, retry, timeout_ms, pagination, base_url, server_variables, event_extraction_path, or incoming_webhook_config")
	}
	return nil
}

func workspaceExecutionPolicyEmpty(policy *ExecutionPolicy, retry *RetryConfig) bool {
	// A small presence scan keeps validation maintainable as independent policy
	// fields are added without turning the caller into a high-complexity guard.
	present := []bool{
		policy.RateLimit != nil, retry != nil, policy.TimeoutMs != nil, policy.Pagination != nil,
		policy.BaseURL != nil, len(policy.ServerVariables) > 0, policy.EventExtractionPath != nil,
		policy.IncomingWebhookConfig != nil,
	}
	for _, configured := range present {
		if configured {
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

// envRefName accepts only whole-value env refs, not interpolation, so plan
// documents keep a clear "this value comes from local env" shape.
func envRefName(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "${") && strings.HasSuffix(value, "}") {
		return validEnvName(strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(value, "${"), "}")))
	}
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
