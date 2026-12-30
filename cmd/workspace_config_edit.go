package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Usefused/cli/internal/configfile"
)

// workspaceServiceConfigAddition carries one resolved service addition for local TypeScript module editing.
type workspaceServiceConfigAddition struct {
	serviceName       string
	expectedServiceID string
	identityKeys      []string
	persistServiceID  string
	version           string
}

// workspaceConfigEditDir resolves the default TypeScript services directory or validates an explicit target path.
func workspaceConfigEditPath(path string) string {
	// An explicit path always wins; blank input defaults to fused/services.
	if strings.TrimSpace(path) != "" {
		return path
	}
	return filepath.Join("fused", "services")
}

// rejectYAMLConfigTarget rejects legacy .yaml/.yml config edit paths fail-closed.
func rejectYAMLConfigTarget(path string) error {
	// Fused v1 never reads or writes YAML config files under any edit command.
	if configfile.IsYAMLConfigPath(path) {
		return errors.New(configfile.YAMLNotSupportedMessage)
	}
	return nil
}

// isTSModulePath reports whether path names an explicit TypeScript module file.
func isTSModulePath(path string) bool {
	lower := strings.ToLower(strings.TrimSpace(path))
	return strings.HasSuffix(lower, ".ts") && !strings.HasSuffix(lower, ".d.ts")
}

// addWorkspaceServices creates or updates TypeScript fused/services/<slug>.ts modules atomically.
func addWorkspaceServices(path string, additions []workspaceServiceConfigAddition) error {
	path = workspaceConfigEditPath(path)
	// Reject legacy YAML config targets immediately before touching disk.
	if err := rejectYAMLConfigTarget(path); err != nil {
		return err
	}
	// Empty addition lists require no file changes.
	if len(additions) == 0 {
		return nil
	}
	// Single .ts file targets accept exactly one service module; multi-service adds require a directory.
	if isTSModulePath(path) {
		// Prevent silently overwriting or packing multiple services into one single-service TypeScript file.
		if len(additions) > 1 {
			return fmt.Errorf("cannot add multiple services to single TypeScript service module %s; pass a directory such as -f fused/services", path)
		}
		return addSingleServiceToTSFile(path, additions[0])
	}
	// Reject non-TypeScript existing regular files instead of treating them as directories.
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		return fmt.Errorf("unsupported config target %s: %s", path, configfile.YAMLNotSupportedMessage)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	return addServicesToTSDir(path, additions)
}

// addSingleServiceToTSFile creates or updates one explicit .ts service module with identity conflict checks.
func addSingleServiceToTSFile(filePath string, addition workspaceServiceConfigAddition) error {
	decl, existed, err := loadOptionalServiceModule(filePath)
	// Surface syntax or read errors before mutating the target module.
	if err != nil {
		return err
	}
	if existed {
		// Refuse to overwrite an existing .ts module belonging to a different service slug.
		if !serviceDeclMatchesAddition(decl, addition) {
			return fmt.Errorf("file %s declares service %q, not %q", filePath, decl.EffectiveSlug(), addition.serviceName)
		}
		// Refuse to repoint an existing persisted serviceId onto a different Registry service.
		if err := validateServiceDeclIdentity(decl, addition); err != nil {
			return err
		}
	} else {
		decl = newEngineServiceDecl(addition.serviceName)
	}
	applyServiceAdditionToDecl(&decl, addition)
	return writeServiceModuleFile(filePath, decl)
}

// addServicesToTSDir validates and writes one or more TypeScript service modules inside dir atomically.
func addServicesToTSDir(dir string, additions []workspaceServiceConfigAddition) error {
	existing, err := scanServiceModulesInDir(dir)
	// Corrupt existing modules in the target directory must be repaired before adding services.
	if err != nil {
		return err
	}
	bySlug := make(map[string]scannedServiceModule, len(existing))
	for _, mod := range existing {
		bySlug[mod.decl.EffectiveSlug()] = mod
		// Also index by raw declared name when aliased via from.engine.
		if mod.decl.Name != "" && mod.decl.Name != mod.decl.EffectiveSlug() {
			bySlug[mod.decl.Name] = mod
		}
	}

	writes := make([]preparedServiceSyncWrite, 0, len(additions))
	pendingByPath := make(map[string]*preparedServiceSyncWrite, len(additions))
	declsByPath := make(map[string]configfile.ServiceSourceDecl, len(additions))
	for _, addition := range additions {
		// Validate every requested alias key against existing local declarations before mutating anything.
		if err := validateDirAdditionIdentity(bySlug, addition); err != nil {
			return err
		}
		targetPath, existingMod, found := findTargetModuleInDir(dir, bySlug, addition)
		// Reject unusable filenames that cannot produce a safe path inside dir.
		if targetPath == "" {
			return fmt.Errorf("service %q cannot be mapped to a safe TypeScript filename", addition.serviceName)
		}
		cleanPath := filepath.Clean(targetPath)
		decl, inBatch := declsByPath[cleanPath]
		// Reuse in-batch updates when multiple args resolve to the same service; otherwise start from disk or fresh decl.
		if !inBatch {
			if found {
				decl = existingMod.decl
			} else {
				decl = newEngineServiceDecl(addition.serviceName)
			}
		}
		applyServiceAdditionToDecl(&decl, addition)
		declsByPath[cleanPath] = decl

		rendered, renderErr := renderServiceSourceDecl(decl)
		// Reject rendering errors before any file is written.
		if renderErr != nil {
			return renderErr
		}
		// Prove rendered bytes round-trip cleanly through configfile.Parse before committing.
		if valErr := validateRenderedServiceModule(targetPath)(rendered); valErr != nil {
			return valErr
		}
		if prev, exists := pendingByPath[cleanPath]; exists {
			prev.rendered = rendered
			continue
		}
		write := preparedServiceSyncWrite{
			key:      addition.serviceName,
			absPath:  targetPath,
			relPath:  targetPath,
			rendered: rendered,
			status:   serviceSyncAdded,
		}
		if found {
			write.existed = true
			write.priorBytes = existingMod.raw
			write.priorMode = existingMod.mode
			write.status = serviceSyncUpdated
		}
		writes = append(writes, write)
		pendingByPath[cleanPath] = &writes[len(writes)-1]
	}
	return commitServiceSyncWrites(writes)
}

// removeWorkspaceService deletes the TypeScript module owning serviceName.
func removeWorkspaceService(path, serviceName string) error {
	targetPath, _, err := resolveExistingServiceModule(path, serviceName)
	// Reject YAML targets, missing services, or mismatched explicit .ts files fail-closed.
	if err != nil {
		return err
	}
	return os.Remove(targetPath)
}

// addWorkspaceVersion adds version to the TypeScript module owning serviceName idempotently.
func addWorkspaceVersion(path, serviceName, version string) error {
	targetPath, decl, err := resolveExistingServiceModule(path, serviceName)
	// Reject YAML targets or missing service declarations fail-closed.
	if err != nil {
		return err
	}
	versions := normalizedLocalDeclVersions(decl)
	// Adding an already-present version is an idempotent no-op rather than duplicating entries.
	if !versionsContainName(versions, version) {
		versions = append(versions, configfile.WorkspaceServiceVersion{Version: version})
	}
	decl.Versions = versions
	decl.Version = ""
	decl.EngineTargetVersion = ""
	return writeServiceModuleFile(targetPath, decl)
}

// removeWorkspaceVersion removes version from the TypeScript module owning serviceName, deleting the file if it was the final version.
func removeWorkspaceVersion(path, serviceName, version string) error {
	targetPath, decl, err := resolveExistingServiceModule(path, serviceName)
	// Reject YAML targets or missing service declarations fail-closed.
	if err != nil {
		return err
	}
	versions := normalizedLocalDeclVersions(decl)
	// Reject stale or mistyped version names before touching disk.
	if !versionsContainName(versions, version) {
		return fmt.Errorf("version %s of service %s is not in this workspace config", version, serviceName)
	}
	remaining := removeWorkspaceServiceVersion(versions, version)
	// Removing the final declared version removes the service module itself so Engine plans service removal cleanly.
	if len(remaining) == 0 {
		return os.Remove(targetPath)
	}
	decl.Versions = remaining
	decl.Version = ""
	decl.EngineTargetVersion = ""
	return writeServiceModuleFile(targetPath, decl)
}

// addWorkspaceDeprecation appends one deprecation directive to the TypeScript module owning serviceName.
func addWorkspaceDeprecation(path, serviceName, version, effectiveAt, reason string) error {
	targetPath, decl, err := resolveExistingServiceModule(path, serviceName)
	// Reject YAML targets or missing service declarations fail-closed.
	if err != nil {
		return err
	}
	decl.Deprecations = append(decl.Deprecations, configfile.WorkspaceDeprecationDirective{
		ServiceID:   decl.ServiceID,
		Version:     version,
		EffectiveAt: effectiveAt,
		Reason:      reason,
	})
	return writeServiceModuleFile(targetPath, decl)
}

// scannedServiceModule stores one parsed TypeScript service module found inside a directory.
type scannedServiceModule struct {
	path string
	raw  []byte
	mode os.FileMode
	decl configfile.ServiceSourceDecl
}

// resolveExistingServiceModule locates and parses the exact .ts module declaring serviceName under path.
func resolveExistingServiceModule(path, serviceName string) (string, configfile.ServiceSourceDecl, error) {
	path = workspaceConfigEditPath(path)
	// Reject legacy YAML targets immediately.
	if err := rejectYAMLConfigTarget(path); err != nil {
		return "", configfile.ServiceSourceDecl{}, err
	}
	// Explicit .ts file paths must exist and declare serviceName.
	if isTSModulePath(path) {
		decl, existed, err := loadOptionalServiceModule(path)
		if err != nil {
			return "", configfile.ServiceSourceDecl{}, err
		}
		// Surface os.ErrNotExist when the explicitly named .ts file does not exist.
		if !existed {
			return "", configfile.ServiceSourceDecl{}, &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
		}
		// Refuse to edit a .ts module belonging to a different service.
		if !serviceDeclMatchesName(decl, serviceName) {
			return "", configfile.ServiceSourceDecl{}, fmt.Errorf("service %s is not in this workspace config", serviceName)
		}
		return path, decl, nil
	}
	modules, err := scanServiceModulesInDir(path)
	// Propagate parse or I/O failures from existing modules fail-closed.
	if err != nil {
		return "", configfile.ServiceSourceDecl{}, err
	}
	for _, mod := range modules {
		// Match by effective slug, declared name, or immutable serviceId.
		if serviceDeclMatchesName(mod.decl, serviceName) {
			return mod.path, mod.decl, nil
		}
	}
	return "", configfile.ServiceSourceDecl{}, fmt.Errorf("service %s is not in this workspace config", serviceName)
}

// loadOptionalServiceModule reads and parses one .ts service module when present, returning existed=false on absence.
func loadOptionalServiceModule(filePath string) (configfile.ServiceSourceDecl, bool, error) {
	raw, err := os.ReadFile(filePath)
	// Absence is valid for create-or-update commands like `service add -f`.
	if os.IsNotExist(err) {
		return configfile.ServiceSourceDecl{}, false, nil
	}
	// Propagate permission or I/O errors immediately.
	if err != nil {
		return configfile.ServiceSourceDecl{}, false, err
	}
	// Validate full workspace lowering rules before allowing local edits.
	if _, err := configfile.Parse(raw, filePath); err != nil {
		return configfile.ServiceSourceDecl{}, false, err
	}
	decl, err := configfile.ParseServiceModuleDecl(raw, filePath)
	// Propagate static declaration scan failures fail-closed.
	if err != nil {
		return configfile.ServiceSourceDecl{}, false, err
	}
	if decl.ParseError != "" {
		return configfile.ServiceSourceDecl{}, false, fmt.Errorf("%s: %s", filePath, decl.ParseError)
	}
	return decl, true, nil
}

// scanServiceModulesInDir discovers and parses every regular .ts service module inside dir.
func scanServiceModulesInDir(dir string) ([]scannedServiceModule, error) {
	info, err := os.Stat(dir)
	// A missing services directory simply means zero existing modules.
	if os.IsNotExist(err) {
		return nil, nil
	}
	// Propagate unexpected stat failures fail-closed.
	if err != nil {
		return nil, err
	}
	// Non-directory non-.ts targets are invalid for directory editing.
	if !info.IsDir() {
		return nil, fmt.Errorf("config target %s must be a .ts file or directory", dir)
	}
	var paths []string
	walkErr := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		// Propagate directory read errors immediately.
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if isTSModulePath(d.Name()) {
			paths = append(paths, p)
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	sort.Strings(paths)

	modules := make([]scannedServiceModule, 0, len(paths))
	for _, p := range paths {
		raw, readErr := os.ReadFile(p)
		if readErr != nil {
			return nil, readErr
		}
		// Validate every existing module fail-closed before editing any sibling.
		if _, parseErr := configfile.Parse(raw, p); parseErr != nil {
			return nil, parseErr
		}
		decl, declErr := configfile.ParseServiceModuleDecl(raw, p)
		if declErr != nil {
			return nil, declErr
		}
		if decl.ParseError != "" {
			return nil, fmt.Errorf("%s: %s", p, decl.ParseError)
		}
		mode := os.FileMode(0o644)
		if st, stErr := os.Stat(p); stErr == nil {
			mode = st.Mode().Perm()
		}
		modules = append(modules, scannedServiceModule{path: p, raw: raw, mode: mode, decl: decl})
	}
	return modules, nil
}

// newEngineServiceDecl initializes a clean Engine-backed ServiceSourceDecl for a newly added service.
func newEngineServiceDecl(serviceName string) configfile.ServiceSourceDecl {
	return configfile.ServiceSourceDecl{
		Name:             serviceName,
		FromKind:         configfile.ServiceSourceKindEngine,
		Location:         serviceName,
		EngineTargetSlug: serviceName,
	}
}

// applyServiceAdditionToDecl applies optional persisted serviceId and version pin onto decl without dropping policy.
func applyServiceAdditionToDecl(decl *configfile.ServiceSourceDecl, addition workspaceServiceConfigAddition) {
	// Persist explicit UUID additions while leaving slug-resolved services free of hardcoded IDs.
	if strings.TrimSpace(addition.persistServiceID) != "" {
		decl.ServiceID = strings.TrimSpace(addition.persistServiceID)
	}
	// Append requested version pin idempotently without removing existing versions or policy overrides.
	if strings.TrimSpace(addition.version) != "" {
		versions := normalizedLocalDeclVersions(*decl)
		if !versionsContainName(versions, addition.version) {
			versions = append(versions, configfile.WorkspaceServiceVersion{Version: addition.version})
		}
		decl.Versions = versions
		decl.Version = ""
		decl.EngineTargetVersion = ""
	}
}

// serviceDeclMatchesName reports whether decl represents serviceName by effective slug, declared name, or serviceId.
func serviceDeclMatchesName(decl configfile.ServiceSourceDecl, serviceName string) bool {
	target := strings.TrimSpace(serviceName)
	return decl.EffectiveSlug() == target || decl.Name == target || (decl.ServiceID != "" && decl.ServiceID == target)
}

// serviceDeclMatchesAddition reports whether decl matches addition's canonical name or any discovery alias.
func serviceDeclMatchesAddition(decl configfile.ServiceSourceDecl, addition workspaceServiceConfigAddition) bool {
	if serviceDeclMatchesName(decl, addition.serviceName) {
		return true
	}
	for _, key := range addition.identityKeys {
		if serviceDeclMatchesName(decl, key) {
			return true
		}
	}
	return false
}

// validateServiceDeclIdentity prevents repointing a persisted serviceId to a different Registry service.
func validateServiceDeclIdentity(decl configfile.ServiceSourceDecl, addition workspaceServiceConfigAddition) error {
	// Existing persisted serviceId is authoritative and cannot be repointed silently.
	if addition.expectedServiceID != "" && decl.ServiceID != "" && decl.ServiceID != addition.expectedServiceID {
		return fmt.Errorf("service %s already has service_id %s; refusing to resolve or activate it as %s", decl.EffectiveSlug(), decl.ServiceID, addition.expectedServiceID)
	}
	return nil
}

// validateDirAdditionIdentity checks every alias key against existing service modules in dir before writing.
func validateDirAdditionIdentity(bySlug map[string]scannedServiceModule, addition workspaceServiceConfigAddition) error {
	keys := addition.identityKeys
	// Always protect the canonical serviceName even when no discovery aliases were recorded.
	if len(keys) == 0 {
		keys = []string{addition.serviceName}
	}
	for _, key := range keys {
		mod, exists := bySlug[key]
		if !exists {
			continue
		}
		if addition.expectedServiceID != "" && mod.decl.ServiceID != "" && mod.decl.ServiceID != addition.expectedServiceID {
			return fmt.Errorf("service %s already has service_id %s; refusing to resolve or activate it as %s", key, mod.decl.ServiceID, addition.expectedServiceID)
		}
	}
	return nil
}

// findTargetModuleInDir returns the existing module owning addition or derives `<dir>/<slug>.ts` for a new file.
func findTargetModuleInDir(dir string, bySlug map[string]scannedServiceModule, addition workspaceServiceConfigAddition) (string, scannedServiceModule, bool) {
	if mod, ok := bySlug[addition.serviceName]; ok {
		return mod.path, mod, true
	}
	for _, key := range addition.identityKeys {
		if mod, ok := bySlug[key]; ok {
			return mod.path, mod, true
		}
	}
	stem := safeConfigFileName(strings.TrimPrefix(addition.serviceName, "@"))
	// Reject empty sanitized stems rather than writing a hidden `.ts` filename.
	if stem == "" {
		return "", scannedServiceModule{}, false
	}
	return filepath.Join(dir, stem+".ts"), scannedServiceModule{}, false
}

// writeServiceModuleFile renders, validates, and atomically writes one TypeScript service module.
func writeServiceModuleFile(path string, decl configfile.ServiceSourceDecl) error {
	rendered, err := renderServiceSourceDecl(decl)
	// Reject rendering failures before touching disk.
	if err != nil {
		return err
	}
	return atomicWriteFile(path, rendered, 0o644, validateRenderedServiceModule(path))
}

// versionsContainName reports whether versions already contains an entry matching version.
func versionsContainName(versions []configfile.WorkspaceServiceVersion, version string) bool {
	for _, v := range versions {
		// Compare strictly by version display string.
		if v.Version == version {
			return true
		}
	}
	return false
}

// removeWorkspaceServiceVersion returns a fresh slice excluding the entry matching version.
func removeWorkspaceServiceVersion(versions []configfile.WorkspaceServiceVersion, version string) []configfile.WorkspaceServiceVersion {
	// Allocate a new backing array so failed downstream writes never mutate caller slices in place.
	out := versions[:0:0]
	for _, v := range versions {
		if v.Version == version {
			continue
		}
		out = append(out, v)
	}
	return out
}
