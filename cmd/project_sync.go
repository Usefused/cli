package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/spf13/cobra"
)

const (
	contractsLockVersion      = 1
	generatedManifestVersion  = 1
	generatedManifestName     = "manifest.json"
	generatedCallMapName      = "call-map.json"
	generatedIndexName        = "index.d.ts"
	maxLocalSpecBytes         = 16 << 20
	maxGeneratedArtifactBytes = 16 << 20
)

// contractsLock records pinned versions and contract digests inside fused/contracts.lock.json.
type contractsLock struct {
	Version  int                         `json:"version"`
	Services map[string]lockedServicePin `json:"services"`
	Apps     map[string]lockedAppPin     `json:"apps"`
}

// lockedServicePin pins one activated service version and its operation/event names.
type lockedServicePin struct {
	ServiceID        string   `json:"service_id"`
	Version          string   `json:"version"`
	ServiceVersionID string   `json:"service_version_id,omitempty"`
	ContractDigest   string   `json:"contract_digest"`
	Operations       []string `json:"operations"`
	Events           []string `json:"events,omitempty"`
}

// lockedAppPin pins one promoted app version and its public-only export paths.
type lockedAppPin struct {
	AppFamilyID    string   `json:"app_family_id"`
	AppID          string   `json:"app_id"`
	Version        string   `json:"version"`
	Team           string   `json:"team,omitempty"`
	ContractDigest string   `json:"contract_digest"`
	Exports        []string `json:"exports"`
}

// generatedManifest tracks ONLY files created and owned by fused-cli sync.
type generatedManifest struct {
	Version     int                  `json:"version"`
	GeneratedBy string               `json:"generated_by"`
	Files       []generatedFileEntry `json:"files"`
}

// generatedFileEntry records one generated path relative to fused/generated/ and its content digest.
type generatedFileEntry struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// contractDiffEntry summarizes one pin or contract change between old and new lock state.
type contractDiffEntry struct {
	Kind    string   `json:"kind"`
	Name    string   `json:"name"`
	Change  string   `json:"change"`
	From    string   `json:"from,omitempty"`
	To      string   `json:"to,omitempty"`
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
}

// projectSyncReport is emitted in both human output and --json mode.
type projectSyncReport struct {
	Mode              string              `json:"mode"`
	InSync            bool                `json:"in_sync"`
	ImportsApplied    []string            `json:"imports_applied,omitempty"`
	GeneratedFiles    []string            `json:"generated_files"`
	RemovedFiles      []string            `json:"removed_files,omitempty"`
	PreservedPins     []string            `json:"preserved_pins,omitempty"`
	ContractDiff      []contractDiffEntry `json:"contract_diff,omitempty"`
	Drift             []string            `json:"drift,omitempty"`
}

// projectSyncOptions controls read-only checking, pin updates, and project root selection.
type projectSyncOptions struct {
	check   bool
	update  bool
	dir     string
	jsonOut bool
}

// newProjectSyncCommand creates the top-level `fused-cli sync` command.
func newProjectSyncCommand() *cobra.Command {
	opts := &projectSyncOptions{dir: "."}
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync Fused service and app contracts into fused/generated/ and contracts.lock.json",
		Long: `Discover v2 TypeScript entries under fused/apps/*.ts and fused/services/*.ts,
submit declared defineServiceSource contracts and compiled import overlays,
resolve visible activated service versions and promoted useApp public-export contracts,
and atomically materialize fused/generated/ and fused/contracts.lock.json.

Ordinary sync preserves existing lock pins. Pass --update to upgrade pins and print
the contract diff. Pass --check for a read-only drift check that exits nonzero on drift.`,
		Args: cobra.NoArgs,
		RunE: WithTelemetry("cli.project.sync", func(cmd *cobra.Command, _ []string) error {
			// Check and update are competing intents because --check must remain strictly read-only.
			if opts.check && opts.update {
				return errors.New("cannot combine --check and --update")
			}
			opts.jsonOut = wantsJSON(cmd)
			client, err := getAPIClient()
			// Valid management credentials are required before contacting Engine.
			if err != nil {
				return err
			}
			report, err := runProjectSync(client, *opts)
			// Report drift or sync failure before returning nonzero.
			if err != nil {
				return err
			}
			return renderProjectSyncReport(cmd.OutOrStdout(), report, opts.jsonOut)
		}),
	}
	cmd.Flags().BoolVar(&opts.check, "check", false, "Read-only drift check; exits nonzero if lockfile or generated files are stale")
	cmd.Flags().BoolVar(&opts.update, "update", false, "Allow updating existing version pins in fused/contracts.lock.json and print contract diff")
	cmd.Flags().StringVar(&opts.dir, "dir", ".", "Project root directory containing fused/")
	addJSONOutputFlag(cmd)
	return cmd
}

// runProjectSync orchestrates discovery, optional import submission, contract resolution, diffing, and atomic materialization.
func runProjectSync(client *api.Client, opts projectSyncOptions) (projectSyncReport, error) {
	absRoot, err := filepath.Abs(opts.dir)
	// Anchor all reads, writes, and source-location resolution to one absolute project root.
	if err != nil {
		return projectSyncReport{}, fmt.Errorf("resolve project root %q: %w", opts.dir, err)
	}
	projects, err := configfile.DiscoverProjectEntries(absRoot)
	// Structural or v1 syntax errors abort sync before any network call or file mutation.
	if err != nil {
		return projectSyncReport{}, err
	}
	allFiles := collectUniqueProjectFiles(projects)
	sources, svcRefs, appRefs := configfile.ExtractProjectDeclarations(allFiles)
	mode := "sync"
	// Surface the active execution mode accurately for both human and JSON reports.
	if opts.check {
		mode = "check"
	} else if opts.update {
		mode = "update"
	}
	report := projectSyncReport{Mode: mode}

	// Only mutating sync runs submit defineServiceSource contracts and compiled overlays.
	if !opts.check && len(sources) > 0 {
		applied, err := submitDefinedServiceSources(client, absRoot, sources)
		// Import failures abort before lockfile or generated declarations are updated.
		if err != nil {
			return report, err
		}
		report.ImportsApplied = applied
	}

	lockPath := filepath.Join(absRoot, filepath.FromSlash(configfile.ContractsLockRelPath))
	existingLock, err := readContractsLockFile(lockPath)
	// Malformed lockfiles must fail instead of silently resetting pinned versions.
	if err != nil {
		return report, err
	}

	// Ordinary sync and check preserve existing lock pins unless --update explicitly requests re-resolution.
	svcQueryRefs, appQueryRefs, err := buildSyncContractQueryRefs(svcRefs, appRefs, existingLock, opts.update)
	// Conflicting service or app version declarations must fail before querying Engine.
	if err != nil {
		return report, err
	}
	resolvedServices, err := client.ResolveProjectServiceContracts(svcQueryRefs)
	// Contract lookup failures cannot produce partial generated output.
	if err != nil {
		return report, err
	}
	resolvedApps, err := client.ResolveProjectAppContracts(appQueryRefs)
	// Promoted app resolution failures likewise abort before touching local files.
	if err != nil {
		return report, err
	}

	// Enforce lock preservation when not updating, computing any contract diff explicitly.
	nextLock, preserved, diff, err := buildNextContractsLock(existingLock, resolvedServices, resolvedApps, opts.update)
	// Digest marshaling or conflicting resolved entries abort before touching disk.
	if err != nil {
		return report, err
	}
	report.PreservedPins = preserved
	report.ContractDiff = diff

	desiredFiles, err := buildGeneratedArtifacts(resolvedServices, resolvedApps)
	// Validation ensures generated files remain well-formed and collision-free before any disk changes.
	if err != nil {
		return report, err
	}
	lockBytes, err := marshalContractsLock(nextLock)
	// Canonical lock serialization guarantees deterministic diffs and hashes.
	if err != nil {
		return report, err
	}
	report.GeneratedFiles = sortedMapKeys(desiredFiles)

	generatedDir := filepath.Join(absRoot, filepath.FromSlash(configfile.GeneratedDirRelPath))
	// Read-only drift check compares disk state against computed artifacts without writing anything.
	if opts.check {
		drift, err := detectProjectSyncDrift(generatedDir, lockPath, desiredFiles, lockBytes)
		if err != nil {
			return report, err
		}
		report.Drift = drift
		report.InSync = len(drift) == 0
		if !report.InSync {
			return report, fmt.Errorf("project contracts are out of sync (%d drift item(s)): %s; run `fused-cli sync` to update", len(drift), strings.Join(drift, "; "))
		}
		return report, nil
	}

	removed, err := materializeGeneratedAtomic(generatedDir, lockPath, desiredFiles, lockBytes)
	// Rollback guarantees either all generated artifacts and lockfile commit together or none do.
	if err != nil {
		return report, err
	}
	report.RemovedFiles = removed
	report.InSync = true
	return report, nil
}

// collectUniqueProjectFiles merges reachable files across all discovered app and service roots in deterministic order.
func collectUniqueProjectFiles(projects []configfile.DiscoveredProject) []configfile.ProjectSourceFile {
	byPath := make(map[string]configfile.ProjectSourceFile)
	for _, proj := range projects {
		for _, f := range proj.Envelope.Files {
			byPath[f.Path] = f
		}
	}
	out := make([]configfile.ProjectSourceFile, 0, len(byPath))
	for _, f := range byPath {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// submitDefinedServiceSources compiles ImportOverlay metadata and submits each declared source through import plan/apply.
func submitDefinedServiceSources(client *api.Client, absRoot string, sources []configfile.ProjectServiceSourceDecl) ([]string, error) {
	applied := make([]string, 0, len(sources))
	for _, src := range sources {
		req, err := buildServiceSourceImportRequest(absRoot, src)
		// Local source or overlay errors stop before contacting Registry.
		if err != nil {
			return applied, fmt.Errorf("defineServiceSource %q: %w", src.Name, err)
		}
		planResp, err := client.PlanSpecImport(req)
		// A failed import plan never proceeds to apply.
		if err != nil {
			return applied, fmt.Errorf("plan import for defineServiceSource %q: %w", src.Name, err)
		}
		// Apply only when Registry produced a reviewable plan with mutations to commit.
		if planResp.PlanID != "" && planResp.Action != "noop" && planResp.Action != "unchanged" {
			if _, err := client.ApplySpecImport(planResp.PlanID, planResp.ReviewHash); err != nil {
				return applied, fmt.Errorf("apply import for defineServiceSource %q: %w", src.Name, err)
			}
		}
		applied = append(applied, src.Name)
	}
	return applied, nil
}

// buildServiceSourceImportRequest translates a static defineServiceSource declaration into a SpecImportPlanRequest plus compiled ImportOverlay.
func buildServiceSourceImportRequest(absRoot string, src configfile.ProjectServiceSourceDecl) (api.SpecImportPlanRequest, error) {
	slug := safeConfigFileName(src.Name)
	// Reject declarations without a usable service name or source location.
	if slug == "" || strings.TrimSpace(src.Location) == "" {
		return api.SpecImportPlanRequest{}, errors.New("requires a valid name and from.location")
	}
	req := api.SpecImportPlanRequest{
		Name: src.Name,
		Slug: slug,
	}
	loc := strings.TrimSpace(src.Location)
	// Remote URLs pass through as source_url; local files are read strictly within absRoot.
	if strings.HasPrefix(loc, "http://") || strings.HasPrefix(loc, "https://") {
		req.SourceURL = loc
	} else {
		// Reject backslashes before POSIX joining so cross-platform separators cannot obscure traversal.
		if strings.Contains(loc, "\\") {
			return api.SpecImportPlanRequest{}, fmt.Errorf("contract location %q must use POSIX '/' separators", loc)
		}
		// Local contract references must stay relative to the declaring source file inside absRoot,
		// rejecting Windows drive-letter prefixes before POSIX joining can disguise them as relative paths.
		if strings.HasPrefix(loc, "/") || filepath.IsAbs(loc) || configfile.IsWindowsAbsPath(loc) {
			return api.SpecImportPlanRequest{}, fmt.Errorf("contract location %q must be relative to the project", loc)
		}
		joined := path.Clean(path.Join(path.Dir(src.SourceFile), loc))
		relSpec, err := configfile.ValidatedRelPathWithinRoot(absRoot, joined)
		// Block escapes and any symlink ancestor or leaf inside absRoot before opening the spec file.
		if err != nil {
			return api.SpecImportPlanRequest{}, fmt.Errorf("contract location %q invalid: %w", loc, err)
		}
		specPath := filepath.Join(absRoot, filepath.FromSlash(relSpec))
		data, _, err := configfile.ReadRegularFileBounded(specPath, maxLocalSpecBytes)
		// Missing, symlinked, non-regular, unreadable, or oversized contract files fail before any import plan request.
		if err != nil {
			return api.SpecImportPlanRequest{}, fmt.Errorf("read contract %q: %w", loc, err)
		}
		req.SourceContent = string(data)
	}
	overlay, err := compileServiceSourceImportOverlay(src)
	// Overlay compilation errors reject malformed headers or auth declarations locally.
	if err != nil {
		return api.SpecImportPlanRequest{}, err
	}
	if overlay != nil {
		encoded, marshalErr := json.Marshal(overlay)
		if marshalErr != nil {
			return api.SpecImportPlanRequest{}, marshalErr
		}
		overlayStr := string(encoded)
		req.OverlayContent = &overlayStr
	}
	return req, nil
}

// compileServiceSourceImportOverlay compiles auth and header declarations into ImportOverlay schema version 2.
func compileServiceSourceImportOverlay(src configfile.ProjectServiceSourceDecl) (*importOverlayPayload, error) {
	// Return nil when neither auth nor headers were declared so ordinary specs skip an empty overlay.
	if !src.HasAuth && !src.HasHeaders {
		return nil, nil
	}
	overlay := &importOverlayPayload{SchemaVersion: 2}
	// Compile static default headers using Registry's canonical default_headers shape.
	if src.HasHeaders && len(src.Headers) > 0 {
		headers := make(map[string]string, len(src.Headers))
		for k, v := range src.Headers {
			trimmedKey := strings.TrimSpace(k)
			if trimmedKey == "" {
				return nil, errors.New("header name must not be empty")
			}
			headers[trimmedKey] = v
		}
		overlay.DefaultHeaders = headers
	}
	// Compile literal auth object or array specs without executing TypeScript.
	if src.HasAuth && strings.TrimSpace(src.RawAuthSpec) != "" {
		authConfigs, err := parseStaticAuthSpecToOverlay(src.RawAuthSpec)
		if err != nil {
			return nil, fmt.Errorf("compile auth overlay: %w", err)
		}
		overlay.AuthConfigs = authConfigs
	}
	return overlay, nil
}

// importOverlayPayload mirrors backend/internal/registry/importoverlay ImportOverlay schema v2 fields needed for sync.
type importOverlayPayload struct {
	SchemaVersion  int               `json:"schema_version"`
	DefaultHeaders map[string]string `json:"default_headers,omitempty"`
	AuthConfigs    []map[string]any  `json:"auth_configs,omitempty"`
}

// parseStaticAuthSpecToOverlay extracts literal auth objects from TS syntax into ImportOverlay auth_configs entries.
func parseStaticAuthSpecToOverlay(raw string) ([]map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	// Support both single object `{ type: "bearer", ... }` and array `[{ ... }, ...]`.
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		inner := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
		if inner == "" {
			return nil, nil
		}
		return splitAuthObjectLiterals(inner)
	}
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		entry, err := parseSimpleTSObjectToMap(trimmed[1 : len(trimmed)-1])
		if err != nil {
			return nil, err
		}
		return []map[string]any{entry}, nil
	}
	return nil, fmt.Errorf("auth declaration must be a static object or array literal")
}

// splitAuthObjectLiterals splits top-level object literals inside an auth array declaration while skipping strings.
func splitAuthObjectLiterals(inner string) ([]map[string]any, error) {
	var out []map[string]any
	depth := 0
	start := -1
	inQuote := byte(0)
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		// Ignore braces and commas embedded inside quoted literals so string values cannot corrupt object boundaries.
		if inQuote != 0 {
			if ch == '\\' && i+1 < len(inner) {
				i++
				continue
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			inQuote = ch
			continue
		}
		if ch == '{' {
			if depth == 0 {
				start = i
			}
			depth++
			continue
		}
		if ch == '}' {
			depth--
			// Reject stray closing braces rather than silently accepting malformed auth arrays.
			if depth < 0 {
				return nil, errors.New("unbalanced braces in auth array literal")
			}
			if depth == 0 && start >= 0 {
				entry, err := parseSimpleTSObjectToMap(inner[start+1 : i])
				if err != nil {
					return nil, err
				}
				out = append(out, entry)
				start = -1
			}
			continue
		}
		// Outside object literals only whitespace and separating commas are valid array elements.
		if depth == 0 && ch != ',' && ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' {
			return nil, fmt.Errorf("auth array elements must be static object literals (unexpected %q)", ch)
		}
	}
	// Fail closed on unclosed strings or braces.
	if inQuote != 0 {
		return nil, errors.New("unterminated string literal in auth array literal")
	}
	if depth != 0 {
		return nil, errors.New("unbalanced braces in auth array literal")
	}
	return out, nil
}

// parseSimpleTSObjectToMap converts static string/boolean key-value pairs inside a TS auth object literal,
// failing closed on unsupported expression shapes so fields are never silently dropped.
func parseSimpleTSObjectToMap(body string) (map[string]any, error) {
	result := make(map[string]any)
	// Split top-level comma-separated members while respecting quoted values and nested braces.
	parts := splitTopLevelComma(body)
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		colonIdx := indexTopLevelColon(part)
		// Reject shorthand properties, spreads, and malformed members instead of dropping them silently.
		if colonIdx <= 0 {
			return nil, fmt.Errorf("unsupported auth entry member %q; use static key: value pairs", part)
		}
		rawKey := strings.TrimSpace(part[:colonIdx])
		key, err := parseTSObjectKey(rawKey)
		if err != nil {
			return nil, fmt.Errorf("invalid auth entry key %q: %w", rawKey, err)
		}
		val := strings.TrimSpace(part[colonIdx+1:])
		// Accept only unescaped static string literals and booleans; fail closed on expressions or nested objects.
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			unquoted, uErr := unquoteTSStringLiteral(val)
			if uErr != nil {
				return nil, fmt.Errorf("invalid string value for auth field %q: %w", key, uErr)
			}
			result[key] = unquoted
		} else if val == "true" {
			result[key] = true
		} else if val == "false" {
			result[key] = false
		} else {
			return nil, fmt.Errorf("unsupported value %q for auth field %q; only static strings and booleans are supported", val, key)
		}
	}
	// Every auth config entry must specify an explicit non-empty type string rather than a boolean or blank value.
	typeVal, ok := result["type"].(string)
	if !ok || strings.TrimSpace(typeVal) == "" {
		return nil, errors.New("auth entry requires a non-empty static type string")
	}
	return result, nil
}

// indexTopLevelColon locates the first ':' outside quoted key strings.
func indexTopLevelColon(s string) int {
	inQuote := byte(0)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		// Skip escaped characters and literal contents inside quoted property keys.
		if inQuote != 0 {
			if ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			inQuote = ch
			continue
		}
		if ch == ':' {
			return i
		}
	}
	return -1
}

// parseTSObjectKey accepts either a quoted literal key (unescaped) or a simple identifier key.
func parseTSObjectKey(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("empty key")
	}
	if len(raw) >= 2 && ((raw[0] == '"' && raw[len(raw)-1] == '"') || (raw[0] == '\'' && raw[len(raw)-1] == '\'')) {
		return unquoteTSStringLiteral(raw)
	}
	return raw, nil
}

// unquoteTSStringLiteral strips matching single or double quotes and decodes common backslash escapes.
func unquoteTSStringLiteral(raw string) (string, error) {
	// Require matching opener and closer quotes.
	if len(raw) < 2 || raw[0] != raw[len(raw)-1] || (raw[0] != '"' && raw[0] != '\'') {
		return "", errors.New("expected matching single or double quotes")
	}
	quote := raw[0]
	var b strings.Builder
	for i := 1; i < len(raw)-1; i++ {
		ch := raw[i]
		// Reject unescaped matching quotes inside the literal body.
		if ch == quote {
			return "", errors.New("unescaped quote inside string literal")
		}
		if ch == '\\' {
			// Trailing backslash before closing quote is malformed.
			if i+1 >= len(raw)-1 {
				return "", errors.New("trailing escape in string literal")
			}
			i++
			switch raw[i] {
			case '\\', '"', '\'':
				b.WriteByte(raw[i])
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				return "", fmt.Errorf("unsupported escape sequence \\%c", raw[i])
			}
			continue
		}
		b.WriteByte(ch)
	}
	return b.String(), nil
}

// splitTopLevelComma splits a JS object body on commas outside quotes and nested delimiters.
func splitTopLevelComma(s string) []string {
	var parts []string
	depth := 0
	inQuote := byte(0)
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inQuote != 0 {
			if ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			inQuote = ch
			continue
		}
		switch ch {
		case '{', '[', '(':
			depth++
		case '}', ']', ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	if start < len(s) {
		parts = append(parts, s[start:])
	}
	return parts
}

// readContractsLockFile loads an existing lockfile or returns an empty v1 lock when absent.
func readContractsLockFile(lockPath string) (contractsLock, error) {
	lock := contractsLock{
		Version:  contractsLockVersion,
		Services: make(map[string]lockedServicePin),
		Apps:     make(map[string]lockedAppPin),
	}
	data, _, err := configfile.ReadRegularFileBounded(lockPath, configfile.MaxContractsLockBytes)
	// Missing lockfile is normal before the first sync.
	if errors.Is(err, os.ErrNotExist) {
		return lock, nil
	}
	// Reject symlinks, non-regular files, oversized lockfiles, and read errors instead of resetting pins.
	if err != nil {
		return lock, fmt.Errorf("read %s: %w", lockPath, err)
	}
	if err := json.Unmarshal(data, &lock); err != nil {
		return lock, fmt.Errorf("parse %s: %w", lockPath, err)
	}
	if lock.Version == 0 {
		lock.Version = contractsLockVersion
	}
	if lock.Services == nil {
		lock.Services = make(map[string]lockedServicePin)
	}
	if lock.Apps == nil {
		lock.Apps = make(map[string]lockedAppPin)
	}
	return lock, nil
}

// buildSyncContractQueryRefs preserves existing lock pins on ordinary sync, omits them on --update,
// and rejects conflicting version selectors for the same service or app slug.
func buildSyncContractQueryRefs(svcRefs []configfile.ProjectServiceRefDecl, appRefs []configfile.ProjectAppRefDecl, lock contractsLock, update bool) ([]api.ProjectServiceContractRef, []api.ProjectAppContractRef, error) {
	svcOut := make([]api.ProjectServiceContractRef, 0, len(svcRefs))
	seenSvcVer := make(map[string]string, len(svcRefs))
	for _, ref := range svcRefs {
		ver := ref.Version
		// Preserve the lockfile pin on ordinary sync/check when the source did not explicitly override it.
		if !update && ver == "" {
			if pinned, ok := lock.Services[ref.Ref]; ok {
				ver = pinned.Version
			}
		}
		// Reject duplicate useService references that resolve to conflicting versions.
		if prevVer, seen := seenSvcVer[ref.Ref]; seen {
			if prevVer != ver {
				return nil, nil, fmt.Errorf("conflicting useService versions for %q: %q vs %q", ref.Ref, prevVer, ver)
			}
			continue
		}
		seenSvcVer[ref.Ref] = ver
		svcOut = append(svcOut, api.ProjectServiceContractRef{Ref: ref.Ref, Version: ver})
	}
	appOut := make([]api.ProjectAppContractRef, 0, len(appRefs))
	seenAppVer := make(map[string]string, len(appRefs))
	for _, ref := range appRefs {
		ver := ref.Version
		// Preserve promoted app pins unless --update explicitly requests newer versions.
		if !update && ver == "" {
			if pinned, ok := lock.Apps[ref.Name]; ok {
				ver = pinned.Version
			}
		}
		// Reject duplicate useApp references that resolve to conflicting versions.
		if prevVer, seen := seenAppVer[ref.Name]; seen {
			if prevVer != ver {
				return nil, nil, fmt.Errorf("conflicting useApp versions for %q: %q vs %q", ref.Name, prevVer, ver)
			}
			continue
		}
		seenAppVer[ref.Name] = ver
		appOut = append(appOut, api.ProjectAppContractRef{Name: ref.Name, Version: ver, Team: ref.Team})
	}
	return svcOut, appOut, nil
}

// pinMeta extracts uniform version, digest, and diffable item lists for lock reconciliation.
type pinMeta[T any] struct {
	pin     T
	version string
	digest  string
	items   []string
}

// reconcilePinMap merges candidate pins into next while preserving existing pins unless update is true.
func reconcilePinMap[T any](
	kind string,
	existing map[string]T,
	candidates map[string]pinMeta[T],
	metaOf func(T) (version, digest string, items []string),
	update bool,
) (map[string]T, []string, []contractDiffEntry) {
	next := make(map[string]T, len(candidates))
	var preserved []string
	var diff []contractDiffEntry

	for name, cand := range candidates {
		prev, existed := existing[name]
		if existed {
			prevVer, prevDigest, prevItems := metaOf(prev)
			// Without --update, retain an existing pin verbatim even if the server returned a different version or digest.
			if !update && (prevVer != cand.version || prevDigest != cand.digest) {
				next[name] = prev
				preserved = append(preserved, fmt.Sprintf("%s:%s@%s (available: %s)", kind, name, prevVer, cand.version))
				continue
			}
			next[name] = cand.pin
			// Emit an update diff only when version or digest changed so unchanged pins stay out of the diff report.
			if prevVer != cand.version || prevDigest != cand.digest {
				added, removed := diffStringSlices(prevItems, cand.items)
				diff = append(diff, contractDiffEntry{Kind: kind, Name: name, Change: "updated", From: prevVer, To: cand.version, Added: added, Removed: removed})
			}
			continue
		}
		next[name] = cand.pin
		diff = append(diff, contractDiffEntry{Kind: kind, Name: name, Change: "added", To: cand.version, Added: cand.items})
	}

	// Report removed pins only when --update is set; ordinary sync keeps unreferenced pins intact.
	for name, prev := range existing {
		if _, ok := next[name]; ok {
			continue
		}
		if !update {
			next[name] = prev
		} else {
			prevVer, _, prevItems := metaOf(prev)
			diff = append(diff, contractDiffEntry{Kind: kind, Name: name, Change: "removed", From: prevVer, Removed: prevItems})
		}
	}
	return next, preserved, diff
}

// servicePinItems merges operation IDs and tagged event names so event-only contract changes appear in diffs.
func servicePinItems(ops, events []string) []string {
	out := make([]string, 0, len(ops)+len(events))
	out = append(out, ops...)
	// Prefix event names so added/removed events stay distinguishable from operation IDs.
	for _, ev := range events {
		out = append(out, "event:"+ev)
	}
	return out
}

// buildNextContractsLock merges resolved contracts while preserving existing pins unless --update is set.
func buildNextContractsLock(existing contractsLock, services []api.SyncServiceContract, apps []api.SyncAppContract, update bool) (contractsLock, []string, []contractDiffEntry, error) {
	svcCandidates := make(map[string]pinMeta[lockedServicePin], len(services))
	for _, svc := range services {
		// Guard against duplicate server entries for the same slug with conflicting versions.
		if prev, dup := svcCandidates[svc.Slug]; dup && prev.version != svc.Version {
			return contractsLock{}, nil, nil, fmt.Errorf("conflicting resolved versions for service %q: %q vs %q", svc.Slug, prev.version, svc.Version)
		}
		pin, err := computeLockedServicePin(svc)
		if err != nil {
			return contractsLock{}, nil, nil, fmt.Errorf("hash service contract %q: %w", svc.Slug, err)
		}
		svcCandidates[svc.Slug] = pinMeta[lockedServicePin]{
			pin:     pin,
			version: pin.Version,
			digest:  pin.ContractDigest,
			items:   servicePinItems(pin.Operations, pin.Events),
		}
	}

	appCandidates := make(map[string]pinMeta[lockedAppPin], len(apps))
	for _, app := range apps {
		// Guard against duplicate server entries for the same app name with conflicting versions.
		if prev, dup := appCandidates[app.Name]; dup && prev.version != app.Version {
			return contractsLock{}, nil, nil, fmt.Errorf("conflicting resolved versions for app %q: %q vs %q", app.Name, prev.version, app.Version)
		}
		pin, err := computeLockedAppPin(app)
		if err != nil {
			return contractsLock{}, nil, nil, fmt.Errorf("hash app contract %q: %w", app.Name, err)
		}
		appCandidates[app.Name] = pinMeta[lockedAppPin]{
			pin:     pin,
			version: pin.Version,
			digest:  pin.ContractDigest,
			items:   pin.Exports,
		}
	}

	nextServices, svcPreserved, svcDiff := reconcilePinMap("service", existing.Services, svcCandidates, func(p lockedServicePin) (string, string, []string) {
		return p.Version, p.ContractDigest, servicePinItems(p.Operations, p.Events)
	}, update)
	nextApps, appPreserved, appDiff := reconcilePinMap("app", existing.Apps, appCandidates, func(p lockedAppPin) (string, string, []string) {
		return p.Version, p.ContractDigest, p.Exports
	}, update)

	preserved := append(svcPreserved, appPreserved...)
	diff := append(svcDiff, appDiff...)
	sort.Strings(preserved)
	sort.Slice(diff, func(i, j int) bool {
		if diff[i].Kind != diff[j].Kind {
			return diff[i].Kind < diff[j].Kind
		}
		return diff[i].Name < diff[j].Name
	})
	next := contractsLock{
		Version:  contractsLockVersion,
		Services: nextServices,
		Apps:     nextApps,
	}
	return next, preserved, diff, nil
}

// computeContractDigest marshals a contract payload and returns its canonical SHA-256 hex digest.
func computeContractDigest(v any) (string, error) {
	raw, err := json.Marshal(v)
	// Surface serialization errors rather than hashing empty bytes silently.
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// computeLockedServicePin computes a deterministic pin and SHA-256 digest over a service contract.
func computeLockedServicePin(svc api.SyncServiceContract) (lockedServicePin, error) {
	ops := make([]string, 0, len(svc.Operations))
	for _, op := range svc.Operations {
		ops = append(ops, op.OperationID)
	}
	sort.Strings(ops)
	events := make([]string, 0, len(svc.Events))
	for _, ev := range svc.Events {
		events = append(events, ev.Name)
	}
	sort.Strings(events)
	digest, err := computeContractDigest(svc)
	if err != nil {
		return lockedServicePin{}, err
	}
	return lockedServicePin{
		ServiceID:        svc.ServiceID,
		Version:          svc.Version,
		ServiceVersionID: svc.ServiceVersionID,
		ContractDigest:   digest,
		Operations:       ops,
		Events:           events,
	}, nil
}

// computeLockedAppPin computes a deterministic pin and SHA-256 digest over public-only app exports.
func computeLockedAppPin(app api.SyncAppContract) (lockedAppPin, error) {
	exports := make([]string, 0, len(app.Exports))
	for _, ex := range app.Exports {
		exports = append(exports, ex.ExportPath)
	}
	sort.Strings(exports)
	digest, err := computeContractDigest(app)
	if err != nil {
		return lockedAppPin{}, err
	}
	return lockedAppPin{
		AppFamilyID:    app.AppFamilyID,
		AppID:          app.AppID,
		Version:        app.Version,
		Team:           app.Team,
		ContractDigest: digest,
		Exports:        exports,
	}, nil
}

// diffStringSlices returns sorted added and removed elements between two string slices.
func diffStringSlices(prev, next []string) (added, removed []string) {
	prevSet := make(map[string]bool, len(prev))
	nextSet := make(map[string]bool, len(next))
	for _, v := range prev {
		prevSet[v] = true
	}
	for _, v := range next {
		nextSet[v] = true
	}
	for _, v := range next {
		if !prevSet[v] {
			added = append(added, v)
		}
	}
	for _, v := range prev {
		if !nextSet[v] {
			removed = append(removed, v)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}

// validateGeneratedBaseName rejects empty or reserved sanitized filenames so generated files never collide with control files.
func validateGeneratedBaseName(kind, rawName string) (string, error) {
	base := safeConfigFileName(rawName)
	// Empty sanitized stems would produce ".d.ts".
	if base == "" {
		return "", fmt.Errorf("%s %q produces an empty generated filename", kind, rawName)
	}
	// Reserve index across both service and app declaration folders so barrels are never clobbered.
	if strings.EqualFold(base, "index") {
		return "", fmt.Errorf("%s %q maps to reserved generated filename %q", kind, rawName, base)
	}
	return base, nil
}

// buildGeneratedArtifacts renders *.d.ts declarations, call-map.json, index.d.ts, and manifest.json deterministically.
func buildGeneratedArtifacts(services []api.SyncServiceContract, apps []api.SyncAppContract) (map[string][]byte, error) {
	files := make(map[string][]byte)
	seenLower := make(map[string]string)
	registerFile := func(rel, owner string, content []byte) error {
		lower := strings.ToLower(rel)
		// Reject case-insensitive filename collisions before writing so behavior never depends on host FS semantics.
		if prev, exists := seenLower[lower]; exists {
			return fmt.Errorf("generated filename collision for %q between %s and %s", rel, prev, owner)
		}
		seenLower[lower] = owner
		files[rel] = content
		return nil
	}

	sortedServices := append([]api.SyncServiceContract(nil), services...)
	sort.Slice(sortedServices, func(i, j int) bool { return sortedServices[i].Slug < sortedServices[j].Slug })
	sortedApps := append([]api.SyncAppContract(nil), apps...)
	sort.Slice(sortedApps, func(i, j int) bool { return sortedApps[i].Name < sortedApps[j].Name })

	var indexLines []string
	indexLines = append(indexLines, "// Generated by fused-cli sync. Do not edit manually.")

	callMap := map[string]any{
		"version":  1,
		"services": map[string]any{},
		"apps":     map[string]any{},
	}
	svcCallMap := callMap["services"].(map[string]any)
	appCallMap := callMap["apps"].(map[string]any)

	for _, svc := range sortedServices {
		base, err := validateGeneratedBaseName("service", svc.Slug)
		if err != nil {
			return nil, err
		}
		fileName := base + ".d.ts"
		if err := registerFile(fileName, "service:"+svc.Slug, renderServiceDTS(svc)); err != nil {
			return nil, err
		}
		indexLines = append(indexLines, fmt.Sprintf(`export * from "./%s";`, base))
		opsMap := make(map[string]any, len(svc.Operations))
		for _, op := range svc.Operations {
			opsMap[op.OperationID] = map[string]string{
				"service_id":           svc.ServiceID,
				"service_version_id":   svc.ServiceVersionID,
				"version":              svc.Version,
				"operation_id":         op.OperationID,
				"stable_operation_key": op.StableOperationKey,
			}
		}
		svcCallMap[svc.Slug] = map[string]any{
			"service_id": svc.ServiceID,
			"version":    svc.Version,
			"operations": opsMap,
		}
	}

	for _, app := range sortedApps {
		base, err := validateGeneratedBaseName("app", app.Name)
		if err != nil {
			return nil, err
		}
		rel := "apps/" + base + ".d.ts"
		if err := registerFile(rel, "app:"+app.Name, renderAppDTS(app)); err != nil {
			return nil, err
		}
		indexLines = append(indexLines, fmt.Sprintf(`export * from "./apps/%s";`, base))
		exportsMap := make(map[string]any, len(app.Exports))
		// Emit ONLY public exports so internal functions are never exposed to consumers.
		for _, ex := range app.Exports {
			exportsMap[ex.ExportPath] = map[string]string{
				"app_family_id": app.AppFamilyID,
				"app_id":        app.AppID,
				"version":       app.Version,
				"export_path":   ex.ExportPath,
			}
		}
		appCallMap[app.Name] = map[string]any{
			"app_family_id": app.AppFamilyID,
			"app_id":        app.AppID,
			"version":       app.Version,
			"exports":       exportsMap,
		}
	}

	callMapBytes, err := json.MarshalIndent(callMap, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := registerFile(generatedCallMapName, "call-map", append(callMapBytes, '\n')); err != nil {
		return nil, err
	}
	if err := registerFile(generatedIndexName, "index", []byte(strings.Join(indexLines, "\n")+"\n")); err != nil {
		return nil, err
	}

	manifest := generatedManifest{
		Version:     generatedManifestVersion,
		GeneratedBy: "fused-cli",
		Files:       make([]generatedFileEntry, 0, len(files)),
	}
	for _, rel := range sortedMapKeys(files) {
		sum := sha256.Sum256(files[rel])
		manifest.Files = append(manifest.Files, generatedFileEntry{Path: rel, SHA256: "sha256:" + hex.EncodeToString(sum[:])})
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := registerFile(generatedManifestName, "manifest", append(manifestBytes, '\n')); err != nil {
		return nil, err
	}
	return files, nil
}

// dtsMethod represents one typed async method signature inside a generated TypeScript interface.
type dtsMethod struct {
	name       string
	inputType  string
	outputType string
}

// renderInterfaceDTS emits a deterministic TypeScript interface declaration with single-line sanitized header comments.
func renderInterfaceDTS(header, iface string, methods []dtsMethod) []byte {
	var b strings.Builder
	sorted := append([]dtsMethod(nil), methods...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].name < sorted[j].name })
	fmt.Fprintf(&b, "// %s\n", sanitizeDTSLine(header))
	fmt.Fprintf(&b, "export interface %s {\n", iface)
	for _, m := range sorted {
		fmt.Fprintf(&b, "  %q(input: %s): Promise<%s>;\n", m.name, fallbackTSType(m.inputType), fallbackTSType(m.outputType))
	}
	b.WriteString("}\n")
	return []byte(b.String())
}

// renderServiceDTS emits TypeScript declarations for one service version's operations.
func renderServiceDTS(svc api.SyncServiceContract) []byte {
	methods := make([]dtsMethod, 0, len(svc.Operations))
	for _, op := range svc.Operations {
		methods = append(methods, dtsMethod{name: op.OperationID, inputType: op.InputType, outputType: op.OutputType})
	}
	header := fmt.Sprintf("Generated by fused-cli sync for service %s@%s. Do not edit manually.", sanitizeDTSLine(svc.Slug), sanitizeDTSLine(svc.Version))
	return renderInterfaceDTS(header, pascalCaseIdent(svc.Slug)+"Service", methods)
}

// renderAppDTS emits TypeScript declarations strictly for a promoted app's public exports.
func renderAppDTS(app api.SyncAppContract) []byte {
	methods := make([]dtsMethod, 0, len(app.Exports))
	for _, ex := range app.Exports {
		methods = append(methods, dtsMethod{name: ex.ExportPath, inputType: ex.InputType, outputType: ex.OutputType})
	}
	header := fmt.Sprintf("Generated by fused-cli sync for promoted app %s@%s (public exports only). Do not edit manually.", sanitizeDTSLine(app.Name), sanitizeDTSLine(app.Version))
	return renderInterfaceDTS(header, pascalCaseIdent(app.Name)+"App", methods)
}

// sanitizeDTSLine collapses CR/LF characters so untrusted contract names cannot break out of single-line .d.ts comments or types.
func sanitizeDTSLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

// fallbackTSType defaults missing contract type strings to unknown and strips newlines for strict safety.
func fallbackTSType(t string) string {
	t = strings.TrimSpace(sanitizeDTSLine(t))
	if t == "" {
		return "unknown"
	}
	return t
}

// pascalCaseIdent converts a slug or name into a deterministic PascalCase TypeScript identifier.
func pascalCaseIdent(raw string) string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	})
	if len(parts) == 0 {
		return "Generated"
	}
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(strings.ToUpper(p[:1]))
		if len(p) > 1 {
			b.WriteString(p[1:])
		}
	}
	return b.String()
}

// marshalContractsLock formats the lockfile deterministically for stable diffs and SHA-256 digests.
func marshalContractsLock(lock contractsLock) ([]byte, error) {
	data, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// validateGeneratedDir ensures generatedDir, when present, is a real non-symlink directory.
func validateGeneratedDir(generatedDir string) error {
	_, err := configfile.CheckNonSymlinkDir(generatedDir, "generated directory")
	return err
}

// readGeneratedManifest loads and validates the previously recorded owned-file manifest when present.
func readGeneratedManifest(generatedDir string) (generatedManifest, error) {
	var manifest generatedManifest
	if err := validateGeneratedDir(generatedDir); err != nil {
		return manifest, err
	}
	relManifest, err := configfile.ValidatedRelPathWithinRoot(generatedDir, generatedManifestName)
	// Reject symlinked manifest.json before reading it.
	if err != nil {
		return manifest, fmt.Errorf("invalid generated manifest path: %w", err)
	}
	manifestPath := filepath.Join(generatedDir, filepath.FromSlash(relManifest))
	data, _, err := configfile.ReadRegularFileBounded(manifestPath, configfile.MaxContractsLockBytes)
	// Absence simply means no files are currently owned by sync.
	if errors.Is(err, os.ErrNotExist) {
		return manifest, nil
	}
	// Reject symlinks, non-regular files, oversized manifests, and read errors before planning removals.
	if err != nil {
		return manifest, fmt.Errorf("read generated manifest: %w", err)
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, fmt.Errorf("parse generated manifest: %w", err)
	}
	// Validate every recorded owned path immediately so traversal, symlink, or manifest.json entries never reach backup/write/delete.
	for i := range manifest.Files {
		validatedRel, vErr := configfile.ValidatedRelPathWithinRoot(generatedDir, manifest.Files[i].Path)
		if vErr != nil {
			return manifest, fmt.Errorf("invalid path %q in generated manifest: %w", manifest.Files[i].Path, vErr)
		}
		if validatedRel == generatedManifestName {
			return manifest, fmt.Errorf("generated manifest must not list %q as a removable owned file", generatedManifestName)
		}
		manifest.Files[i].Path = validatedRel
	}
	return manifest, nil
}

// detectProjectSyncDrift compares on-disk lock and generated files against expected bytes without mutating disk.
func detectProjectSyncDrift(generatedDir, lockPath string, desired map[string][]byte, lockBytes []byte) ([]string, error) {
	var drift []string
	diskLock, _, err := configfile.ReadRegularFileBounded(lockPath, configfile.MaxContractsLockBytes)
	// Missing or modified lockfiles count as drift; symlinks, non-regular files, and oversized reads fail closed.
	if errors.Is(err, os.ErrNotExist) {
		drift = append(drift, "missing fused/contracts.lock.json")
	} else if err != nil {
		return nil, fmt.Errorf("read %s: %w", configfile.ContractsLockRelPath, err)
	} else if !bytes.Equal(diskLock, lockBytes) {
		drift = append(drift, "fused/contracts.lock.json out of date")
	}

	prevManifest, err := readGeneratedManifest(generatedDir)
	if err != nil {
		return nil, err
	}
	for _, rel := range sortedMapKeys(desired) {
		// Validate every desired path against generatedDir to block symlinks and traversal before reading.
		validatedRel, vErr := configfile.ValidatedRelPathWithinRoot(generatedDir, rel)
		if vErr != nil {
			return nil, fmt.Errorf("invalid desired generated path %q: %w", rel, vErr)
		}
		targetPath := filepath.Join(generatedDir, filepath.FromSlash(validatedRel))
		diskBytes, _, err := configfile.ReadRegularFileBounded(targetPath, maxGeneratedArtifactBytes)
		// Missing or modified artifacts report drift; symlinks, non-regular files, or oversized reads abort drift check.
		if errors.Is(err, os.ErrNotExist) {
			drift = append(drift, "missing fused/generated/"+validatedRel)
		} else if err != nil {
			return nil, fmt.Errorf("read fused/generated/%s: %w", validatedRel, err)
		} else if !bytes.Equal(diskBytes, desired[rel]) {
			drift = append(drift, "modified fused/generated/"+validatedRel)
		}
	}
	for _, entry := range prevManifest.Files {
		if _, keep := desired[entry.Path]; !keep {
			drift = append(drift, "obsolete fused/generated/"+entry.Path)
		}
	}
	return drift, nil
}

// materializeGeneratedAtomic stages all artifacts in a sibling temp dir under fused/ and commits them
// file-by-file via os.Rename with reverse-order backup/rollback so unowned user files in fused/generated/ survive.
func materializeGeneratedAtomic(generatedDir, lockPath string, desired map[string][]byte, lockBytes []byte) ([]string, error) {
	if err := validateGeneratedDir(generatedDir); err != nil {
		return nil, err
	}
	prevManifest, err := readGeneratedManifest(generatedDir)
	// Refuse to delete/overwrite blindly when an existing manifest cannot be parsed or contains unsafe paths.
	if err != nil {
		return nil, err
	}
	orderedWrites := sortedMapKeys(desired)
	// Validate every desired relative path against generatedDir before staging, backing up, or creating directories.
	for _, rel := range orderedWrites {
		if _, vErr := configfile.ValidatedRelPathWithinRoot(generatedDir, rel); vErr != nil {
			return nil, fmt.Errorf("invalid desired generated path %q: %w", rel, vErr)
		}
	}
	// Identify obsolete files strictly from the validated previous owned-file manifest so user files are never removed.
	var obsolete []string
	for _, prev := range prevManifest.Files {
		if _, keep := desired[prev.Path]; !keep && prev.Path != generatedManifestName {
			obsolete = append(obsolete, prev.Path)
		}
	}
	sort.Strings(obsolete)

	fusedDir := filepath.Dir(generatedDir)
	if err := os.MkdirAll(fusedDir, 0o755); err != nil {
		return nil, fmt.Errorf("create fused directory: %w", err)
	}
	// Stage every generated artifact in a sibling temp directory so staging failures never touch live files.
	stageDir, err := os.MkdirTemp(fusedDir, ".generated-tmp-*")
	if err != nil {
		return nil, fmt.Errorf("create staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()
	for _, rel := range orderedWrites {
		stagedPath := filepath.Join(stageDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(stagedPath), 0o755); err != nil {
			return nil, fmt.Errorf("prepare staged dir for %s: %w", rel, err)
		}
		if err := os.WriteFile(stagedPath, desired[rel], 0o644); err != nil {
			return nil, fmt.Errorf("write staged %s: %w", rel, err)
		}
	}

	// Build exact Lstat-checked backups of every target before creating generatedDir so rollback can prune empty new dirs.
	var backups []fileBackup
	for _, rel := range orderedWrites {
		targetPath := filepath.Join(generatedDir, filepath.FromSlash(rel))
		backup, err := captureFileBackup(targetPath)
		if err != nil {
			return nil, err
		}
		backups = append(backups, backup)
	}
	lockBackup, err := captureFileBackup(lockPath)
	if err != nil {
		return nil, err
	}
	backups = append(backups, lockBackup)
	for _, rel := range obsolete {
		targetPath := filepath.Join(generatedDir, filepath.FromSlash(rel))
		backup, err := captureFileBackup(targetPath)
		if err != nil {
			return nil, err
		}
		backups = append(backups, backup)
	}

	// Create generatedDir only after all validations and backups succeed.
	if err := os.MkdirAll(generatedDir, 0o755); err != nil {
		return nil, wrapRollbackError(backups, fmt.Errorf("create generated directory: %w", err))
	}

	// Commit staged generated files, lockfile, and obsolete removals file-by-file with reverse-order rollback on error.
	for _, rel := range orderedWrites {
		targetPath := filepath.Join(generatedDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return nil, wrapRollbackError(backups, fmt.Errorf("create dir for %s: %w", rel, err))
		}
		stagedPath := filepath.Join(stageDir, filepath.FromSlash(rel))
		if err := os.Rename(stagedPath, targetPath); err != nil {
			return nil, wrapRollbackError(backups, fmt.Errorf("commit generated %s: %w", rel, err))
		}
	}
	if err := atomicWriteFile(lockPath, lockBytes, 0o644, validateJSONContent); err != nil {
		return nil, wrapRollbackError(backups, fmt.Errorf("commit %s: %w", configfile.ContractsLockRelPath, err))
	}
	var removed []string
	for _, rel := range obsolete {
		targetPath := filepath.Join(generatedDir, filepath.FromSlash(rel))
		if err := os.Remove(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, wrapRollbackError(backups, fmt.Errorf("remove obsolete generated %s: %w", rel, err))
		}
		removed = append(removed, rel)
	}
	return removed, nil
}

// wrapRollbackError restores all backed-up files/dirs via the shared rollback helper and attaches any rollback error.
func wrapRollbackError(backups []fileBackup, cause error) error {
	if rbErr := rollbackFileBackups(backups); rbErr != nil {
		return fmt.Errorf("%w (rollback errors: %v)", cause, rbErr)
	}
	return cause
}

// renderProjectSyncReport outputs deterministic human or JSON results for sync, --update, and --check.
func renderProjectSyncReport(out io.Writer, report projectSyncReport, jsonOut bool) error {
	if jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	if report.Mode == "check" {
		fmt.Fprintln(out, "Project contracts are in sync.")
		return nil
	}
	fmt.Fprintf(out, "Synced %d generated file(s).\n", len(report.GeneratedFiles))
	if len(report.ImportsApplied) > 0 {
		fmt.Fprintf(out, "Applied service source imports: %s\n", strings.Join(report.ImportsApplied, ", "))
	}
	if len(report.RemovedFiles) > 0 {
		fmt.Fprintf(out, "Removed obsolete generated file(s): %s\n", strings.Join(report.RemovedFiles, ", "))
	}
	if len(report.PreservedPins) > 0 {
		fmt.Fprintln(out, "Preserved existing lock pins (pass --update to upgrade):")
		for _, p := range report.PreservedPins {
			fmt.Fprintf(out, "  - %s\n", p)
		}
	}
	if len(report.ContractDiff) > 0 {
		fmt.Fprintln(out, "Contract diff:")
		for _, d := range report.ContractDiff {
			if d.From != "" && d.To != "" {
				fmt.Fprintf(out, "  ~ %s %s: %s -> %s", d.Kind, d.Name, d.From, d.To)
			} else if d.To != "" {
				fmt.Fprintf(out, "  + %s %s: %s", d.Kind, d.Name, d.To)
			} else {
				fmt.Fprintf(out, "  - %s %s: %s", d.Kind, d.Name, d.From)
			}
			if len(d.Added) > 0 {
				fmt.Fprintf(out, " (+%s)", strings.Join(d.Added, ","))
			}
			if len(d.Removed) > 0 {
				fmt.Fprintf(out, " (-%s)", strings.Join(d.Removed, ","))
			}
			fmt.Fprintln(out)
		}
	}
	return nil
}

// sortedMapKeys returns map keys sorted lexicographically for deterministic file writes and reports.
func sortedMapKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// init registers the top-level `fused-cli sync` command.
func init() {
	RootCmd.AddCommand(newProjectSyncCommand())
}
