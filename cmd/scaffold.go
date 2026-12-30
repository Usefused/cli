package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/spf13/cobra"
)

const defaultScaffoldVersion = "1.0.0"

// scaffoldService identifies one parsed <service>[@<version>] selector.
type scaffoldService struct {
	name    string
	version string
}

// scaffoldResult reports the local file transition produced by Fused App, Service, or Execution Grant scaffolding.
type scaffoldResult struct {
	Action       string                `json:"action"`
	Kind         configfile.ConfigKind `json:"kind"`
	Path         string                `json:"path"`
	TypesPath    string                `json:"types_path,omitempty"`
	TSConfigPath string                `json:"tsconfig_path,omitempty"`
	Changed      bool                  `json:"changed"`
}

// scaffoldTargetPath resolves the conventional fused/<kind>/ TypeScript destination while respecting an explicit -f path.
func scaffoldTargetPath(kind configfile.ConfigKind, name, explicit string) (string, error) {
	// An explicit path always wins over conventional directory defaults.
	if strings.TrimSpace(explicit) != "" {
		return explicit, nil
	}
	fileName := safeConfigFileName(name)
	// A missing safe name cannot select an implicit output file.
	if fileName == "" {
		return "", fmt.Errorf("%s config requires a valid name or -f", kind)
	}
	// Route declarative TypeScript scaffolds strictly to their conventional fused/<kind>/ directories.
	switch kind {
	case configfile.KindServices:
		return filepath.Join("fused", "services", fileName+".ts"), nil
	case configfile.KindUnifiedApp:
		return filepath.Join("fused", "apps", fileName+".ts"), nil
	case configfile.KindGrant:
		return filepath.Join("fused", "grants", fileName+".ts"), nil
	default:
		return "", fmt.Errorf("unsupported scaffold kind %q", kind)
	}
}

// safeConfigFileName sanitizes an app or service name into a portable path-free filename stem.
func safeConfigFileName(value string) string {
	value = strings.TrimSpace(value)
	value = strings.NewReplacer("/", "-", "\\", "-", " ", "-").Replace(value)
	return strings.Trim(value, ".")
}

// containsString reports whether items contains an exact match for wanted.
func containsString(items []string, wanted string) bool {
	for _, item := range items {
		// Exact match avoids false positives across prefix-related identifiers.
		if item == wanted {
			return true
		}
	}
	return false
}

// parseScaffoldServices converts multi-value service flags into normalized service/version selections.
func parseScaffoldServices(values []string, requireVersion bool) ([]scaffoldService, error) {
	services := make([]scaffoldService, 0, len(values))
	for _, value := range values {
		service, err := parseServiceSelector(value, requireVersion)
		// One malformed item rejects the complete multi-service request before any config is written.
		if err != nil {
			return nil, err
		}
		services = append(services, service)
	}
	return services, nil
}

// parseServiceSelector binds an optional canonical version suffix while preserving a leading provider qualifier.
func parseServiceSelector(value string, requireVersion bool) (scaffoldService, error) {
	raw := strings.TrimSpace(value)
	name := raw
	version := ""
	hasVersion := false
	// Equals belongs to operation selectors and must not remain as an ambiguous service-version spelling.
	if strings.Contains(raw, "=") {
		return scaffoldService{}, fmt.Errorf("--service %q must use <service>@<version>", raw)
	}
	// The final at-sign binds version while a leading at-sign remains part of a provider-qualified service.
	if separator := strings.LastIndex(raw, "@"); separator > 0 {
		// Splitting on the final at-sign preserves a leading provider qualifier such as @google/drive.
		name, version, hasVersion = raw[:separator], raw[separator+1:], true
	}
	name, version = strings.TrimSpace(name), strings.TrimSpace(version)
	// An empty service cannot be resolved or represented as a stable config key.
	if name == "" {
		return scaffoldService{}, fmt.Errorf("--service requires <service>[@<version>]")
	}
	// Only one leading at-sign may remain in a provider-qualified service after the version suffix is removed.
	if strings.Contains(name, "@") && (!strings.HasPrefix(name, "@") || strings.Count(name, "@") != 1) {
		return scaffoldService{}, fmt.Errorf("--service %q must use <service>@<version>", raw)
	}
	// An explicit separator must never silently fall back to command-specific latest-version behavior.
	if hasVersion && version == "" {
		return scaffoldService{}, fmt.Errorf("--service %q requires a version after @", name)
	}
	// Callers requiring immutable pins reject unversioned selectors locally.
	if requireVersion && !hasVersion {
		return scaffoldService{}, fmt.Errorf("--service %q requires a version as <service>@<version>", name)
	}
	return scaffoldService{name: name, version: version}, nil
}

// printScaffoldResult formats structured or human output for scaffold commands.
func printScaffoldResult(cmd *cobra.Command, result scaffoldResult) error {
	// Emit structured JSON output when requested by automation callers.
	if wantsJSON(cmd) {
		return writeJSON(cmd, result)
	}
	// Describe the exact filesystem transition in human-readable form.
	switch result.Action {
	case "created":
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Created %s config skeleton at %s.\n", result.Kind, result.Path)
		return err
	case "extended":
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Extended %s config at %s.\n", result.Kind, result.Path)
		return err
	default:
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "No changes needed in %s.\n", result.Path)
		return err
	}
}

// ensureInitTargetAbsent rejects existing files, directories, or symlinks before creating a new config.
func ensureInitTargetAbsent(path string) error {
	_, err := os.Lstat(path)
	// Never overwrite an existing path during create-only initialization.
	if err == nil {
		return fmt.Errorf("config %s already exists: %w", path, os.ErrExist)
	}
	// Only definite absence authorizes creating a fresh config file.
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect config target %s: %w", path, err)
	}
	return nil
}
