package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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
	Mode           string              `json:"mode"`
	InSync         bool                `json:"in_sync"`
	ImportsApplied []string            `json:"imports_applied,omitempty"`
	GeneratedFiles []string            `json:"generated_files"`
	RemovedFiles   []string            `json:"removed_files,omitempty"`
	PreservedPins  []string            `json:"preserved_pins,omitempty"`
	ContractDiff   []contractDiffEntry `json:"contract_diff,omitempty"`
	Drift          []string            `json:"drift,omitempty"`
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
	// Reject malformed, dynamic, conflicting, or templated-header defineServiceSource declarations in all modes.
	if err := configfile.ValidateServiceSourceDecls(sources); err != nil {
		return projectSyncReport{}, err
	}
	mode := "sync"
	// Surface the active execution mode accurately for both human and JSON reports.
	if opts.check {
		mode = "check"
	} else if opts.update {
		mode = "update"
	}
	report := projectSyncReport{Mode: mode}

	// Build and validate all local defineServiceSource requests and compiled overlays in every mode (including --check).
	preparedImports, err := prepareDefinedServiceSourceImports(absRoot, sources)
	if err != nil {
		return report, err
	}
	// Only mutating sync runs submit prepared defineServiceSource contracts to Registry.
	if !opts.check && len(preparedImports) > 0 {
		applied, err := submitPreparedServiceSources(client, preparedImports)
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

type preparedServiceSourceImport struct {
	name string
	req  api.SpecImportPlanRequest
	// attach holds A2A/MCP surface imports that land on the primary contract's version after it is applied.
	attach []api.SpecImportPlanRequest
}

// prepareDefinedServiceSourceImports validates local spec paths and compiles ImportOverlay v2 payloads read-only before network calls.
func prepareDefinedServiceSourceImports(absRoot string, sources []configfile.ProjectServiceSourceDecl) ([]preparedServiceSourceImport, error) {
	prepared := make([]preparedServiceSourceImport, 0, len(sources))
	for _, src := range sources {
		req, err := buildServiceSourceImportRequest(absRoot, src)
		// Fail closed locally when a spec path escapes root, is missing, or has invalid auth/security/headers.
		if err != nil {
			return nil, fmt.Errorf("defineServiceSource %q: %w", src.Name, err)
		}
		item := preparedServiceSourceImport{name: src.Name, req: req}
		for _, surface := range src.Attach {
			attachReq, err := buildServiceSourceAttachmentRequest(absRoot, src, surface)
			// Attachment specs are read and validated up front so a bad agent card never half-applies a sync.
			if err != nil {
				return nil, fmt.Errorf("defineServiceSource %q %s attachment: %w", src.Name, surface.Kind, err)
			}
			item.attach = append(item.attach, attachReq)
		}
		prepared = append(prepared, item)
	}
	return prepared, nil
}

// shouldApplySpecImportPlan reports whether a Registry import plan contains mutations that require apply.
func shouldApplySpecImportPlan(planResp *api.SpecImportPlanResponse) bool {
	// Missing responses or blank plan IDs cannot be submitted to the apply endpoint.
	if planResp == nil || strings.TrimSpace(planResp.PlanID) == "" {
		return false
	}
	// Dispatch on the trimmed Registry action so no-op outcomes never trigger redundant apply calls.
	switch action := strings.TrimSpace(planResp.Action); action {
	case "no_change", "noop", "unchanged":
		// Skip apply when Registry reports that the contract and overlay are already up to date.
		return false
	default:
		// Mutating plans (create_service, create_version, update_version, etc.) must be applied.
		return true
	}
}

// submitPreparedServiceSources submits pre-validated defineServiceSource import requests through Registry import plan/apply,
// then attaches any declared A2A/MCP surfaces onto the version the primary contract produced.
func submitPreparedServiceSources(client *api.Client, prepared []preparedServiceSourceImport) ([]string, error) {
	applied := make([]string, 0, len(prepared))
	for _, item := range prepared {
		planResp, err := planAndApplySpecImport(client, item.req)
		// Abort sync immediately on primary import failure so downstream contract resolution sees consistent state.
		if err != nil {
			return applied, fmt.Errorf("defineServiceSource %q: %w", item.name, err)
		}
		// Only multi-surface sources need the primary version identity for destination attachment.
		if len(item.attach) > 0 {
			if err := submitServiceSourceAttachments(client, item, planResp); err != nil {
				return applied, err
			}
		}
		applied = append(applied, item.name)
	}
	return applied, nil
}

// planAndApplySpecImport plans one Registry import and applies it only when the plan carries mutations.
func planAndApplySpecImport(client *api.Client, req api.SpecImportPlanRequest) (*api.SpecImportPlanResponse, error) {
	planResp, err := client.PlanSpecImport(req)
	// A failed import plan never proceeds to apply.
	if err != nil {
		return nil, fmt.Errorf("plan import: %w", err)
	}
	// Apply only when Registry produced a reviewable plan with mutations to commit.
	if shouldApplySpecImportPlan(planResp) {
		if _, err := client.ApplySpecImport(planResp.PlanID, planResp.ReviewHash); err != nil {
			return nil, fmt.Errorf("apply import: %w", err)
		}
	}
	return planResp, nil
}

// submitServiceSourceAttachments attaches each A2A/MCP surface onto the exact version the primary import targeted.
func submitServiceSourceAttachments(client *api.Client, item preparedServiceSourceImport, primary *api.SpecImportPlanResponse) error {
	destination := ""
	// Registry reports the created/updated version as target_version; it is the only safe attachment anchor.
	if primary != nil {
		destination = strings.TrimSpace(primary.TargetVersion)
	}
	// Guessing a version could attach an agent card onto the wrong revision, so fail closed instead.
	if destination == "" {
		return fmt.Errorf("defineServiceSource %q: Registry did not report the primary contract version; cannot attach %d surface(s)", item.name, len(item.attach))
	}
	for _, attachReq := range item.attach {
		attachReq.DestinationVersion = destination
		// Each surface is applied independently; a failure stops sync before lockfile materialization.
		if _, err := planAndApplySpecImport(client, attachReq); err != nil {
			return fmt.Errorf("defineServiceSource %q %s attachment onto %s: %w", item.name, attachReq.TargetType, destination, err)
		}
	}
	return nil
}

// buildServiceSourceAttachmentRequest builds an additive Registry import (target agent or mcp) for one attached surface.
// Auth and static headers stay on the primary overlay because they describe the shared service version.
func buildServiceSourceAttachmentRequest(absRoot string, src configfile.ProjectServiceSourceDecl, surface configfile.ServiceSourceSurface) (api.SpecImportPlanRequest, error) {
	sourceFormat, targetType, err := mapServiceSourceFormat(surface.Kind)
	// Only protocols with an additive Registry target (agent, mcp) can attach onto an existing version.
	if err != nil || (targetType != "agent" && targetType != "mcp") {
		return api.SpecImportPlanRequest{}, fmt.Errorf("unsupported attachment protocol %q", surface.Kind)
	}
	req := api.SpecImportPlanRequest{
		Name:         src.Name,
		Slug:         safeConfigFileName(src.Name),
		SourceFormat: sourceFormat,
		TargetType:   targetType,
	}
	req.SourceURL, req.SourceContent, err = readServiceSourceLocation(absRoot, src.SourceFile, surface.Location)
	return req, err
}

// readServiceSourceLocation returns either a pass-through HTTP(S) source URL or bounded local file content resolved
// relative to the declaring TypeScript file and confined to absRoot.
func readServiceSourceLocation(absRoot, sourceFile, rawLocation string) (string, string, error) {
	loc := strings.TrimSpace(rawLocation)
	// Remote HTTP(S) URLs pass through as source_url (via isURL -> configfile.IsHTTPURL); local files are read strictly within absRoot.
	if isURL(loc) {
		return loc, "", nil
	}
	// Reject backslashes before POSIX joining so cross-platform separators cannot obscure traversal.
	if strings.Contains(loc, "\\") {
		return "", "", fmt.Errorf("contract location %q must use POSIX '/' separators", loc)
	}
	// Local contract references must stay relative to the declaring source file inside absRoot,
	// rejecting Windows drive-letter prefixes before POSIX joining can disguise them as relative paths.
	if strings.HasPrefix(loc, "/") || filepath.IsAbs(loc) || configfile.IsWindowsAbsPath(loc) {
		return "", "", fmt.Errorf("contract location %q must be relative to the project", loc)
	}
	joined := path.Clean(path.Join(path.Dir(sourceFile), loc))
	relSpec, err := configfile.ValidatedRelPathWithinRoot(absRoot, joined)
	// Block escapes and any symlink ancestor or leaf inside absRoot before opening the spec file.
	if err != nil {
		return "", "", fmt.Errorf("contract location %q invalid: %w", loc, err)
	}
	specPath := filepath.Join(absRoot, filepath.FromSlash(relSpec))
	data, _, err := configfile.ReadRegularFileBounded(specPath, maxLocalSpecBytes)
	// Missing, symlinked, non-regular, unreadable, or oversized contract files fail before any import plan request.
	if err != nil {
		return "", "", fmt.Errorf("read contract %q: %w", loc, err)
	}
	return "", string(data), nil
}

// buildServiceSourceImportRequest translates a static defineServiceSource declaration into a SpecImportPlanRequest plus compiled ImportOverlay.
func buildServiceSourceImportRequest(absRoot string, src configfile.ProjectServiceSourceDecl) (api.SpecImportPlanRequest, error) {
	// Surface static parse or header validation failures captured during declaration scanning immediately.
	if src.ParseError != "" {
		return api.SpecImportPlanRequest{}, errors.New(src.ParseError)
	}
	slug := safeConfigFileName(src.Name)
	// Reject declarations without a usable service name or source location.
	if slug == "" || strings.TrimSpace(src.Location) == "" {
		return api.SpecImportPlanRequest{}, errors.New("requires a valid name and from.location")
	}
	sourceFormat, targetType, err := mapServiceSourceFormat(src.FromKind)
	// Reject unsupported or missing defineServiceSource protocol kinds before reading specs or contacting Registry.
	if err != nil {
		return api.SpecImportPlanRequest{}, err
	}
	req := api.SpecImportPlanRequest{
		Name:         src.Name,
		Slug:         slug,
		SourceFormat: sourceFormat,
		TargetType:   targetType,
	}
	req.SourceURL, req.SourceContent, err = readServiceSourceLocation(absRoot, src.SourceFile, src.Location)
	// Unreadable, escaping, or malformed contract locations fail before overlay compilation or network calls.
	if err != nil {
		return api.SpecImportPlanRequest{}, err
	}
	overlay, err := compileServiceSourceImportOverlay(src)
	// Overlay compilation errors reject malformed headers or auth declarations locally.
	if err != nil {
		return api.SpecImportPlanRequest{}, err
	}
	// Preserve compiled ImportOverlay v2 JSON across every protocol (including MCP and A2A) when auth or headers were declared.
	if overlay != nil {
		encoded, marshalErr := json.Marshal(overlay)
		// Propagate JSON encoding failures rather than submitting a request missing its auth or header overlay.
		if marshalErr != nil {
			return api.SpecImportPlanRequest{}, marshalErr
		}
		overlayStr := string(encoded)
		req.OverlayContent = &overlayStr
	}
	return req, nil
}

// mapServiceSourceFormat maps a defineServiceSource protocol kind to its canonical Registry source_format and target_type identifiers.
func mapServiceSourceFormat(fromKind string) (string, string, error) {
	// Map each supported authoring protocol onto its canonical Registry/Engine wire source_format and target_type tokens.
	switch kind := strings.TrimSpace(fromKind); kind {
	case "openapi", "graphql", "swagger2", "postman", "asyncapi":
		// Standard API and event specs omit target_type so Registry imports all discovered endpoints and webhooks.
		return kind, "", nil
	case "mcp":
		// Registry requires target_type "mcp" to run live MCP server discovery on source_url and validate MCP catalog snapshots.
		return "mcp", "mcp", nil
	case "a2a":
		// TypeScript authoring strictly admits "a2a" (matching execution/src/services.ts and supportedServiceSourceKinds),
		// mapping onto Registry's canonical a2a_agent_card source_format and "agent" target_type.
		return "a2a_agent_card", "agent", nil
	case "a2a_agent_card":
		// Defensive canonical wire-alias normalization for programmatic callers; TypeScript authoring remains strictly "a2a"
		// matching execution/src/services.ts and supportedServiceSourceKinds.
		return "a2a_agent_card", "agent", nil
	case "googleDiscovery":
		// TypeScript authoring strictly admits camelCase "googleDiscovery" (matching execution/src/services.ts and
		// supportedServiceSourceKinds), mapping onto Registry's snake_case google_discovery wire format.
		return "google_discovery", "", nil
	case "google_discovery":
		// Defensive canonical wire-alias normalization for programmatic callers; TypeScript authoring remains strictly
		// "googleDiscovery" matching execution/src/services.ts and supportedServiceSourceKinds.
		return "google_discovery", "", nil
	case "":
		// Reject blank protocol kinds rather than falling back to content sniffing.
		return "", "", errors.New("requires a valid from.kind protocol")
	default:
		// Fail closed on unrecognized protocol identifiers before reading local files or contacting Registry.
		return "", "", fmt.Errorf("unsupported defineServiceSource protocol %q", fromKind)
	}
}

// overlayOAuth2Flow mirrors Registry models.OAuth2FlowContract JSON wire fields.
type overlayOAuth2Flow struct {
	AuthorizationURL       string            `json:"authorization_url,omitempty"`
	DeviceAuthorizationURL string            `json:"device_authorization_url,omitempty"`
	TokenURL               string            `json:"token_url,omitempty"`
	RefreshURL             string            `json:"refresh_url,omitempty"`
	Scopes                 map[string]string `json:"scopes"`
}

// overlayAuthConfig mirrors Registry models.AuthConfig JSON wire fields accepted by importoverlay.Decode.
type overlayAuthConfig struct {
	Name                    string                       `json:"name"`
	Type                    string                       `json:"type"`
	Scheme                  string                       `json:"scheme,omitempty"`
	BasicPasswordMode       string                       `json:"basic_password_mode,omitempty"`
	Location                string                       `json:"location,omitempty"`
	KeyName                 string                       `json:"key_name,omitempty"`
	OpenIDConnectURL        string                       `json:"open_id_connect_url,omitempty"`
	OAuth2MetadataURL       string                       `json:"oauth2_metadata_url,omitempty"`
	OAuth2Flows             map[string]overlayOAuth2Flow `json:"oauth2_flows,omitempty"`
	PKCERequired            bool                         `json:"pkce_required,omitempty"`
	ScopesDelimiter         string                       `json:"scopes_delimiter,omitempty"`
	TokenEndpointAuthMethod string                       `json:"token_endpoint_auth_method,omitempty"`
}

// overlaySecurityRequirement mirrors Registry models.SecurityRequirement JSON wire fields.
type overlaySecurityRequirement struct {
	Scheme string   `json:"scheme"`
	Scopes []string `json:"scopes"`
}

// overlaySecurityAlternative mirrors Registry models.SecurityAlternative JSON wire fields.
type overlaySecurityAlternative struct {
	Schemes []overlaySecurityRequirement `json:"schemes"`
}

// importOverlayPayload mirrors backend/internal/registry/importoverlay ImportOverlay schema v2 fields needed for sync.
type importOverlayPayload struct {
	SchemaVersion          int                          `json:"schema_version"`
	DefaultHeaders         map[string]string            `json:"default_headers,omitempty"`
	OverrideDefaultHeaders bool                         `json:"override_default_headers,omitempty"`
	AuthConfigs            []overlayAuthConfig          `json:"auth_configs,omitempty"`
	SecurityRequirements   []overlaySecurityAlternative `json:"security_requirements,omitempty"`
}

// compileServiceSourceImportOverlay compiles static headers, auth schemes, and security tuples into ImportOverlay schema v2.
func compileServiceSourceImportOverlay(src configfile.ProjectServiceSourceDecl) (*importOverlayPayload, error) {
	// Propagate any parse error recorded during static TypeScript scanning.
	if src.ParseError != "" {
		return nil, errors.New(src.ParseError)
	}
	// Security tuples reference declared auth scheme names and cannot appear without an auth block.
	if src.HasSecurity && (!src.HasAuth || strings.TrimSpace(src.RawAuthSpec) == "") {
		return nil, errors.New("compile security overlay: security requires an auth declaration")
	}
	// Explicit auth flags with blank specs indicate malformed input rather than an omitted auth policy.
	if src.HasAuth && strings.TrimSpace(src.RawAuthSpec) == "" {
		return nil, errors.New("compile auth overlay: auth declaration cannot be empty")
	}
	// Return nil when neither auth, security, nor headers were declared so ordinary specs skip an empty overlay.
	if !src.HasAuth && !src.HasSecurity && !src.HasHeaders && len(src.Headers) == 0 {
		return nil, nil
	}
	overlay := &importOverlayPayload{SchemaVersion: 2}
	// Validate and copy static default headers using Registry's canonical default_headers rules.
	if src.HasHeaders || len(src.Headers) > 0 {
		// Reject malformed, protected, templated, or secret-shaped headers before emitting an overlay.
		if err := configfile.ValidateServiceSourceHeaders(src.Headers); err != nil {
			return nil, fmt.Errorf("compile headers overlay: %w", err)
		}
		// Only emit default_headers and opt into override_default_headers when at least one static header was declared.
		if len(src.Headers) > 0 {
			headers := make(map[string]string, len(src.Headers))
			for k, v := range src.Headers {
				headers[k] = v
			}
			overlay.DefaultHeaders = headers
			// Allow defineServiceSource headers to override source-declared headers during fused-cli sync.
			overlay.OverrideDefaultHeaders = true
		}
	}
	// Lower ergonomic TS auth declarations and security tuples into canonical Registry AuthConfigs + SecurityRequirements.
	if src.HasAuth {
		authConfigs, secReqs, err := lowerStaticAuthPolicyToOverlay(src.RawAuthSpec, src.HasSecurity, src.RawSecuritySpec)
		if err != nil {
			return nil, fmt.Errorf("compile auth overlay: %w", err)
		}
		overlay.AuthConfigs = authConfigs
		overlay.SecurityRequirements = secReqs
	}
	// Omit the overlay envelope completely if only an empty headers `{}` literal was supplied without auth.
	if len(overlay.DefaultHeaders) == 0 && len(overlay.AuthConfigs) == 0 && len(overlay.SecurityRequirements) == 0 {
		return nil, nil
	}
	return overlay, nil
}

type normalizedAuthEntry struct {
	defaultName     string
	explicitName    string
	hasExplicitName bool
	defaultIsAuto   bool
	kind            string
	obj             configfile.TSObject
}

// lowerStaticAuthPolicyToOverlay parses static TS auth and optional security literals into canonical ImportOverlay v2 structures.
func lowerStaticAuthPolicyToOverlay(rawAuth string, hasSecurity bool, rawSecurity string) ([]overlayAuthConfig, []overlaySecurityAlternative, error) {
	parsedAuth, err := configfile.ParseStaticTSLiteral(rawAuth)
	// Reject dynamic identifiers, function calls, template interpolations, or syntax errors in auth literals.
	if err != nil {
		return nil, nil, err
	}
	entries, err := normalizeAuthDeclarations(parsedAuth)
	if err != nil {
		return nil, nil, err
	}
	authConfigs := make([]overlayAuthConfig, 0, len(entries))
	configsByName := make(map[string]overlayAuthConfig, len(entries))
	for _, entry := range entries {
		cfg, lowerErr := lowerOneAuthEntry(entry)
		if lowerErr != nil {
			return nil, nil, lowerErr
		}
		// Reject duplicate scheme names so security requirement tuples stay unambiguous.
		if _, exists := configsByName[cfg.Name]; exists {
			return nil, nil, fmt.Errorf("duplicate auth scheme name %q", cfg.Name)
		}
		configsByName[cfg.Name] = cfg
		authConfigs = append(authConfigs, cfg)
	}
	// Default to OR across all declared auth schemes when explicit security tuples are omitted,
	// preventing formats without native auth metadata (GraphQL, MCP) from leaving operations anonymous.
	if !hasSecurity {
		reqs := make([]overlaySecurityAlternative, 0, len(authConfigs))
		for _, cfg := range authConfigs {
			reqs = append(reqs, overlaySecurityAlternative{
				Schemes: []overlaySecurityRequirement{
					{Scheme: cfg.Name, Scopes: []string{}},
				},
			})
		}
		return authConfigs, reqs, nil
	}
	// Explicit security matrices must be a static non-empty array of OR requirement tuples.
	if strings.TrimSpace(rawSecurity) == "" {
		return nil, nil, errors.New("security declaration cannot be empty")
	}
	parsedSec, err := configfile.ParseStaticTSLiteral(rawSecurity)
	if err != nil {
		return nil, nil, fmt.Errorf("security: %w", err)
	}
	secArr, ok := parsedSec.([]any)
	// Reject non-array security specifications (such as bare strings or objects) that violate OR-of-AND structure.
	if !ok {
		return nil, nil, errors.New("security must be a static array of requirement tuples")
	}
	// Forbid an empty `security: []` slice so omitempty never drops security_requirements silently.
	if len(secArr) == 0 {
		return nil, nil, errors.New("security must contain at least one requirement tuple")
	}
	reqs := make([]overlaySecurityAlternative, 0, len(secArr))
	for _, tuple := range secArr {
		alt, tupleErr := lowerSecurityTuple(tuple, configsByName)
		if tupleErr != nil {
			return nil, nil, tupleErr
		}
		reqs = append(reqs, alt)
	}
	return authConfigs, reqs, nil
}

// normalizeAuthDeclarations normalizes array, single tagged-object, and ergonomic keyed-map auth forms into ordered entries.
func normalizeAuthDeclarations(rawAuth any) ([]normalizedAuthEntry, error) {
	switch v := rawAuth.(type) {
	case []any:
		// Empty auth arrays leave authentication undefined and must fail loudly.
		if len(v) == 0 {
			return nil, errors.New("auth declaration requires at least one scheme")
		}
		out := make([]normalizedAuthEntry, 0, len(v))
		for idx, item := range v {
			obj, ok := item.(configfile.TSObject)
			// Every element of an auth array must be a tagged static object literal.
			if !ok {
				return nil, errors.New("auth array elements must be static object literals")
			}
			entry, err := normalizeTaggedAuthObject(obj, idx)
			if err != nil {
				return nil, err
			}
			out = append(out, entry)
		}
		return out, nil
	case configfile.TSObject:
		// Empty auth objects declare zero schemes and must fail rather than leaving operations anonymous.
		if len(v.Fields) == 0 {
			return nil, errors.New("auth declaration cannot be empty")
		}
		// Distinguish a single tagged object `{ type: "bearer", ... }` from a keyed auth map `{ bearer: { ... } }`.
		if typeField, hasTopType := v.Lookup("type"); hasTopType {
			// A non-object `type` value indicates a tagged auth object (or malformed `{ type: true }` to be rejected there).
			if _, typeValIsObj := typeField.Value.(configfile.TSObject); !typeValIsObj {
				entry, err := normalizeTaggedAuthObject(v, 0)
				if err != nil {
					return nil, err
				}
				return []normalizedAuthEntry{entry}, nil
			}
		}
		out := make([]normalizedAuthEntry, 0, len(v.Fields))
		for _, field := range v.Fields {
			entry, err := expandKeyedAuthField(field)
			if err != nil {
				return nil, err
			}
			out = append(out, entry)
		}
		return out, nil
	default:
		return nil, errors.New("auth declaration must be a static object or array literal")
	}
}

// normalizeTaggedAuthObject validates a single `{ type: "...", name?: "...", ... }` auth declaration.
func normalizeTaggedAuthObject(obj configfile.TSObject, index int) (normalizedAuthEntry, error) {
	typeField, ok := obj.Lookup("type")
	// Tagged auth objects require an explicit non-empty string discriminator.
	if !ok {
		return normalizedAuthEntry{}, errors.New("auth entry requires a non-empty static type string")
	}
	rawType, isStr := typeField.Value.(string)
	// Reject boolean, array, or blank `type` values so scheme dispatch stays deterministic.
	if !isStr || strings.TrimSpace(rawType) == "" {
		return normalizedAuthEntry{}, errors.New("auth entry requires a non-empty static type string")
	}
	rawType = strings.TrimSpace(rawType)
	kind, known := canonicalAuthKind(rawType)
	// Reject unrecognized scheme types before lowering into Registry models.AuthConfig.
	if !known {
		return normalizedAuthEntry{}, fmt.Errorf("unsupported auth type %q", rawType)
	}
	explicitName, hasExplicit, err := readOptionalAuthName(obj)
	if err != nil {
		return normalizedAuthEntry{}, err
	}
	return normalizedAuthEntry{
		defaultName:     fmt.Sprintf("%s_%d", rawType, index),
		explicitName:    explicitName,
		hasExplicitName: hasExplicit,
		defaultIsAuto:   true,
		kind:            kind,
		obj:             obj,
	}, nil
}

// expandKeyedAuthField expands one entry from an ergonomic keyed auth map such as `{ bearer: { scheme: "bearer" } }`.
func expandKeyedAuthField(field configfile.TSObjectField) (normalizedAuthEntry, error) {
	key := strings.TrimSpace(field.Key)
	// Reject blank map keys that cannot serve as scheme names.
	if key == "" {
		return normalizedAuthEntry{}, errors.New("auth map key must be non-empty")
	}
	keyKind, isKnownKind := canonicalAuthKind(key)
	// Support boolean shorthand `{ bearer: true }`, `{ basic: true }`, or `{ mtls: true }` for parameterless schemes.
	if boolVal, isBool := field.Value.(bool); isBool {
		if !isKnownKind || !boolVal {
			return normalizedAuthEntry{}, fmt.Errorf("unsupported boolean auth declaration entry %q", field.Key)
		}
		return normalizedAuthEntry{
			defaultName: key,
			kind:        keyKind,
			obj:         configfile.TSObject{},
		}, nil
	}
	obj, isObj := field.Value.(configfile.TSObject)
	// Non-boolean keyed auth entries must be static object literals.
	if !isObj {
		return normalizedAuthEntry{}, fmt.Errorf("unsupported auth declaration entry %q; expected an object or true", field.Key)
	}
	explicitName, hasExplicit, err := readOptionalAuthName(obj)
	if err != nil {
		return normalizedAuthEntry{}, err
	}
	// When the map key itself names a canonical auth kind (e.g. `bearer`, `apiKey`, `oauth2`), default `type` to that kind.
	if isKnownKind {
		if typeField, hasInnerType := obj.Lookup("type"); hasInnerType {
			innerType, isStr := typeField.Value.(string)
			// Reject non-string or blank inner `type` overrides on keyed auth entries.
			if !isStr || strings.TrimSpace(innerType) == "" {
				return normalizedAuthEntry{}, fmt.Errorf("auth entry %q type must be a non-empty string", key)
			}
			innerKind, innerKnown := canonicalAuthKind(strings.TrimSpace(innerType))
			// Reject unknown inner auth types rather than falling back to the outer map key.
			if !innerKnown {
				return normalizedAuthEntry{}, fmt.Errorf("unsupported auth type %q on entry %q", innerType, key)
			}
			// Reject contradictory keyed entries such as `{ bearer: { type: "oauth2" } }`.
			if !compatibleAuthKinds(keyKind, innerKind) {
				return normalizedAuthEntry{}, fmt.Errorf("auth entry %q conflicts with inner type %q", key, innerType)
			}
			keyKind = innerKind
		}
		return normalizedAuthEntry{
			defaultName:     key,
			explicitName:    explicitName,
			hasExplicitName: hasExplicit,
			kind:            keyKind,
			obj:             obj,
		}, nil
	}
	// Custom-named map entries like `{ primaryAuth: { type: "oauth2", ... } }` require an explicit inner `type`.
	typeField, hasInnerType := obj.Lookup("type")
	if !hasInnerType {
		return normalizedAuthEntry{}, fmt.Errorf("auth declaration entry %q requires a type field", key)
	}
	innerType, isStr := typeField.Value.(string)
	// Require a non-empty string `type` discriminator on custom-named auth entries.
	if !isStr || strings.TrimSpace(innerType) == "" {
		return normalizedAuthEntry{}, fmt.Errorf("auth entry %q requires a non-empty static type string", key)
	}
	innerKind, innerKnown := canonicalAuthKind(strings.TrimSpace(innerType))
	// Reject unrecognized auth scheme discriminators on custom-named map entries.
	if !innerKnown {
		return normalizedAuthEntry{}, fmt.Errorf("unsupported auth type %q on entry %q", innerType, key)
	}
	return normalizedAuthEntry{
		defaultName:     key,
		explicitName:    explicitName,
		hasExplicitName: hasExplicit,
		kind:            innerKind,
		obj:             obj,
	}, nil
}

// canonicalAuthKind maps authored TS/OpenAPI scheme discriminators onto the 6 canonical lowerer families (plus http).
func canonicalAuthKind(raw string) (string, bool) {
	// Normalize ergonomic camelCase, snake_case, and OpenAPI 3 securityScheme type aliases onto internal lowerer keys.
	switch raw {
	case "bearer":
		return "bearer", true
	case "basic":
		return "basic", true
	case "http":
		return "http", true
	case "apiKey", "api_key":
		return "apiKey", true
	case "oauth2":
		return "oauth2", true
	case "oidc", "openIdConnect", "open_id_connect":
		return "oidc", true
	case "mtls", "mutualTLS", "mutual_tls":
		return "mtls", true
	default:
		return "", false
	}
}

// compatibleAuthKinds reports whether a keyed map key kind and inner type kind agree.
func compatibleAuthKinds(keyKind, innerKind string) bool {
	// Exact family match is always consistent.
	if keyKind == innerKind {
		return true
	}
	// Allow `{ bearer: { type: "http", scheme: "bearer" } }` and `{ http: { type: "bearer" } }`.
	if (keyKind == "bearer" || keyKind == "basic") && innerKind == "http" {
		return true
	}
	if keyKind == "http" && (innerKind == "bearer" || innerKind == "basic") {
		return true
	}
	return false
}

// readOptionalAuthName reads and trims an optional `name` property on an auth object literal.
func readOptionalAuthName(obj configfile.TSObject) (string, bool, error) {
	field, ok := obj.Lookup("name")
	// Omitted `name` lets the caller apply the map key or positional default scheme name.
	if !ok {
		return "", false, nil
	}
	str, isStr := field.Value.(string)
	// Reject non-string or blank scheme names early.
	if !isStr || strings.TrimSpace(str) == "" {
		return "", false, errors.New("auth field \"name\" must be a non-empty string")
	}
	return strings.TrimSpace(str), true, nil
}

// resolveAuthSchemeName picks explicit `name` when present, otherwise falling back to the entry's default name.
func resolveAuthSchemeName(entry normalizedAuthEntry) string {
	// Explicit author scheme names override positional or keyed defaults so security tuples can reference them.
	if entry.hasExplicitName {
		return entry.explicitName
	}
	return entry.defaultName
}

// lowerOneAuthEntry dispatches a normalized auth entry to its scheme-specific canonical models.AuthConfig lowerer.
func lowerOneAuthEntry(entry normalizedAuthEntry) (overlayAuthConfig, error) {
	// Dispatch each normalized entry to the lowerer owning its canonical Registry models.AuthConfig fields.
	switch entry.kind {
	case "bearer":
		return lowerBearerAuthEntry(resolveAuthSchemeName(entry), entry.obj)
	case "basic":
		return lowerBasicAuthEntry(resolveAuthSchemeName(entry), entry.obj)
	case "http":
		return lowerHTTPAuthEntry(resolveAuthSchemeName(entry), entry.obj)
	case "apiKey":
		return lowerAPIKeyAuthEntry(entry)
	case "oauth2":
		return lowerOAuth2AuthEntry(resolveAuthSchemeName(entry), entry.obj)
	case "oidc":
		return lowerOIDCAuthEntry(resolveAuthSchemeName(entry), entry.obj)
	case "mtls":
		return lowerMTLSAuthEntry(resolveAuthSchemeName(entry), entry.obj)
	default:
		return overlayAuthConfig{}, fmt.Errorf("unsupported auth type %q", entry.kind)
	}
}

// ensureAllowedAuthFields rejects unknown properties on an auth object so typos or invalid fields fail closed.
func ensureAllowedAuthFields(schemeName string, obj configfile.TSObject, allowed map[string]bool) error {
	for _, f := range obj.Fields {
		// Reject any property outside the closed per-scheme vocabulary before emitting strict ImportOverlay JSON.
		if !allowed[f.Key] {
			return fmt.Errorf("unsupported property %q on auth scheme %q", f.Key, schemeName)
		}
	}
	return nil
}

var (
	allowedBearerFields = map[string]bool{
		"type": true, "name": true, "scheme": true, "bearerFormat": true, "bearer_format": true,
	}
	allowedBasicFields = map[string]bool{
		"type": true, "name": true, "scheme": true, "emptyPassword": true,
		"basicPasswordMode": true, "basic_password_mode": true,
	}
	allowedAPIKeyFields = map[string]bool{
		"type": true, "name": true, "in": true, "location": true,
		"paramName": true, "keyName": true, "key_name": true,
	}
	allowedOAuth2Fields = map[string]bool{
		"type": true, "name": true, "flows": true, "oauth2Flows": true, "oauth2_flows": true,
		"oauth2MetadataUrl": true, "oauth2_metadata_url": true,
		"tokenEndpointAuthMethod": true, "token_endpoint_auth_method": true,
		"pkceRequired": true, "pkce_required": true,
		"scopesDelimiter": true, "scopes_delimiter": true,
	}
	allowedOAuth2FlowFields = map[string]bool{
		"authorizationUrl": true, "authorization_url": true,
		"deviceAuthorizationUrl": true, "device_authorization_url": true,
		"tokenUrl": true, "token_url": true,
		"refreshUrl": true, "refresh_url": true,
		"scopes": true,
	}
	allowedOIDCFields = map[string]bool{
		"type": true, "name": true,
		"openIdConnectUrl": true, "open_id_connect_url": true,
		"discoveryUrl": true, "discovery_url": true, "url": true,
		"issuerUrl": true, "issuer_url": true,
	}
	allowedMTLSFields = map[string]bool{
		"type": true, "name": true,
	}
)

// lowerHTTPAuthEntry dispatches `{ type: "http", scheme: "bearer" | "basic" }` to the matching HTTP scheme lowerer.
func lowerHTTPAuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	scheme, hasScheme, err := readOptionalScalarAlias[string](obj, "string", "scheme")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// HTTP auth configs require an explicit "bearer" or "basic" scheme discriminator.
	if !hasScheme {
		return overlayAuthConfig{}, fmt.Errorf("http auth %q requires scheme \"bearer\" or \"basic\"", name)
	}
	// Route HTTP auth strictly to the supported bearer or basic transport scheme lowerers.
	switch scheme {
	case "bearer":
		return lowerBearerAuthEntry(name, obj)
	case "basic":
		return lowerBasicAuthEntry(name, obj)
	default:
		return overlayAuthConfig{}, fmt.Errorf("http auth %q scheme must be \"bearer\" or \"basic\", got %q", name, scheme)
	}
}

// lowerBearerAuthEntry lowers a bearer auth spec into canonical `{ name, type: "http", scheme: "bearer" }`.
func lowerBearerAuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	if err := ensureAllowedAuthFields(name, obj, allowedBearerFields); err != nil {
		return overlayAuthConfig{}, err
	}
	// Reject contradictory explicit scheme hints such as `{ bearer: { scheme: "basic" } }`.
	if scheme, hasScheme, err := readOptionalScalarAlias[string](obj, "string", "scheme"); err != nil {
		return overlayAuthConfig{}, err
	} else if hasScheme && scheme != "bearer" {
		return overlayAuthConfig{}, fmt.Errorf("bearer auth %q scheme must be \"bearer\"", name)
	}
	// Validate optional bearerFormat as a string while omitting it from wire JSON because models.AuthConfig has no bearer_format field.
	if _, _, err := readOptionalScalarAlias[string](obj, "string", "bearerFormat", "bearer_format"); err != nil {
		return overlayAuthConfig{}, err
	}
	return overlayAuthConfig{
		Name:   name,
		Type:   "http",
		Scheme: "bearer",
	}, nil
}

// lowerBasicAuthEntry lowers a basic auth spec into canonical `{ name, type: "http", scheme: "basic", basic_password_mode? }`.
func lowerBasicAuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	if err := ensureAllowedAuthFields(name, obj, allowedBasicFields); err != nil {
		return overlayAuthConfig{}, err
	}
	// Reject contradictory explicit scheme hints on basic auth declarations.
	if scheme, hasScheme, err := readOptionalScalarAlias[string](obj, "string", "scheme"); err != nil {
		return overlayAuthConfig{}, err
	} else if hasScheme && scheme != "basic" {
		return overlayAuthConfig{}, fmt.Errorf("basic auth %q scheme must be \"basic\"", name)
	}
	emptyPwd, hasEmptyPwd, err := readOptionalScalarAlias[bool](obj, "boolean", "emptyPassword")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	mode, hasMode, err := readOptionalScalarAlias[string](obj, "string", "basicPasswordMode", "basic_password_mode")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// Validate explicit basic_password_mode against Registry's closed enum.
	if hasMode && mode != "empty" && mode != "required" && mode != "optional" {
		return overlayAuthConfig{}, fmt.Errorf("basic auth %q basic_password_mode %q must be required, optional, or empty", name, mode)
	}
	// Reject conflicting emptyPassword: true alongside basic_password_mode: "required"/"optional".
	if hasEmptyPwd && emptyPwd {
		if hasMode && mode != "empty" {
			return overlayAuthConfig{}, fmt.Errorf("basic auth %q emptyPassword conflicts with basic_password_mode %q", name, mode)
		}
		mode = "empty"
	}
	return overlayAuthConfig{
		Name:              name,
		Type:              "http",
		Scheme:            "basic",
		BasicPasswordMode: mode,
	}, nil
}

// lowerAPIKeyAuthEntry lowers an apiKey auth spec into canonical `{ name, type: "apiKey", location, key_name }`.
func lowerAPIKeyAuthEntry(entry normalizedAuthEntry) (overlayAuthConfig, error) {
	schemeName := resolveAuthSchemeName(entry)
	if err := ensureAllowedAuthFields(schemeName, entry.obj, allowedAPIKeyFields); err != nil {
		return overlayAuthConfig{}, err
	}
	loc, hasLoc, err := readOptionalScalarAlias[string](entry.obj, "string", "in", "location")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// Restrict API key transport strictly to header, query, or cookie locations.
	if !hasLoc || (loc != "header" && loc != "query" && loc != "cookie") {
		return overlayAuthConfig{}, fmt.Errorf("apiKey auth %q requires in/location: \"header\" | \"query\" | \"cookie\"", schemeName)
	}
	keyName, hasKeyName, err := readOptionalScalarAlias[string](entry.obj, "string", "paramName", "keyName", "key_name")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// When paramName/keyName is omitted, fall back to an explicit OpenAPI-style `name` field for key_name.
	if !hasKeyName || strings.TrimSpace(keyName) == "" {
		if entry.hasExplicitName {
			keyName = entry.explicitName
			// Preserve the outer keyed-map key as the scheme name when `name` supplied the header/query parameter name.
			if !entry.defaultIsAuto {
				schemeName = entry.defaultName
			}
		} else {
			return overlayAuthConfig{}, fmt.Errorf("apiKey auth %q requires a non-empty paramName", schemeName)
		}
	}
	return overlayAuthConfig{
		Name:     schemeName,
		Type:     "apiKey",
		Location: loc,
		KeyName:  strings.TrimSpace(keyName),
	}, nil
}

// isValidHTTPSAuthURL mirrors Registry securitycontract.validHTTPSURL (absolute https:// URL with host and no userinfo).
func isValidHTTPSAuthURL(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	return err == nil && parsed.Scheme == "https" && parsed.Host != "" && parsed.User == nil
}

// lowerOAuth2AuthEntry lowers an oauth2 auth spec and nested flows into canonical Registry models.AuthConfig shape.
func lowerOAuth2AuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	if err := ensureAllowedAuthFields(name, obj, allowedOAuth2Fields); err != nil {
		return overlayAuthConfig{}, err
	}
	flowsObj, err := readRequiredObjectAlias(obj, name, "flows", "oauth2Flows", "oauth2_flows")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// Require at least one flow definition so OAuth2 policies remain actionable.
	if len(flowsObj.Fields) == 0 {
		return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q requires at least one flow definition", name)
	}
	rawMetadataURL, _, err := readOptionalScalarAlias[string](obj, "string", "oauth2MetadataUrl", "oauth2_metadata_url")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	metadataURL := strings.TrimSpace(rawMetadataURL)
	// Enforce Registry securitycontract's HTTPS-without-userinfo rule on oauth2_metadata_url pre-flight.
	if metadataURL != "" && !isValidHTTPSAuthURL(metadataURL) {
		return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q oauth2_metadata_url must be an absolute HTTPS URL without credentials", name)
	}
	rawTokenAuthMethod, _, err := readOptionalScalarAlias[string](obj, "string", "tokenEndpointAuthMethod", "token_endpoint_auth_method")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	tokenAuthMethod := strings.TrimSpace(rawTokenAuthMethod)
	// Enforce Registry securitycontract's closed TokenEndpointAuthMethod enum pre-flight.
	if tokenAuthMethod != "" && tokenAuthMethod != "client_secret_basic" && tokenAuthMethod != "client_secret_post" {
		return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q token_endpoint_auth_method must be \"client_secret_basic\" or \"client_secret_post\"", name)
	}
	pkceRequired, _, err := readOptionalScalarAlias[bool](obj, "boolean", "pkceRequired", "pkce_required")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	scopesDelim, hasDelim, err := readOptionalScalarAlias[string](obj, "string", "scopesDelimiter", "scopes_delimiter")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// Registry securitycontract accepts only "space" or "comma" for scopes_delimiter.
	if hasDelim && scopesDelim != "space" && scopesDelim != "comma" {
		return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q scopesDelimiter must be \"space\" or \"comma\"", name)
	}
	flows := make(map[string]overlayOAuth2Flow, len(flowsObj.Fields))
	for _, ff := range flowsObj.Fields {
		canonFlowName, ok := canonicalOAuth2FlowName(ff.Key)
		// Reject unrecognized flow identifiers before emitting overlay JSON.
		if !ok {
			return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q has unsupported flow %q", name, ff.Key)
		}
		// Prevent camelCase and snake_case spellings of the same flow from colliding silently.
		if _, dup := flows[canonFlowName]; dup {
			return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q has duplicate flow %q", name, canonFlowName)
		}
		flowSpec, isObj := ff.Value.(configfile.TSObject)
		// Each flow entry under `flows` must be a static object literal containing URLs and optional scopes.
		if !isObj {
			return overlayAuthConfig{}, fmt.Errorf("oauth2 flow %q on %q must be an object", ff.Key, name)
		}
		loweredFlow, flowErr := lowerOneOAuth2Flow(name, canonFlowName, flowSpec)
		if flowErr != nil {
			return overlayAuthConfig{}, flowErr
		}
		flows[canonFlowName] = loweredFlow
	}
	// Mirror Registry securitycontract.validateOAuthFlowPolicy: pkce_required unconditionally requires authorizationCode with authorization_url.
	if pkceRequired {
		authCodeFlow, ok := flows["authorizationCode"]
		if !ok || authCodeFlow.AuthorizationURL == "" {
			return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q pkce_required requires an authorizationCode flow with authorization_url", name)
		}
	}
	return overlayAuthConfig{
		Name:                    name,
		Type:                    "oauth2",
		OAuth2MetadataURL:       metadataURL,
		OAuth2Flows:             flows,
		PKCERequired:            pkceRequired,
		ScopesDelimiter:         scopesDelim,
		TokenEndpointAuthMethod: tokenAuthMethod,
	}, nil
}

// canonicalOAuth2FlowName normalizes TS/wire flow names onto Registry securitycontract's exact flow keys.
func canonicalOAuth2FlowName(raw string) (string, bool) {
	// Map both camelCase and snake_case OAuth2 grant names onto Registry securitycontract's accepted flow keys.
	switch strings.TrimSpace(raw) {
	case "authorizationCode", "authorization_code":
		return "authorizationCode", true
	case "clientCredentials", "client_credentials":
		return "clientCredentials", true
	case "deviceAuthorization", "device_authorization", "deviceCode", "device_code":
		return "deviceAuthorization", true
	case "implicit":
		return "implicit", true
	case "password":
		return "password", true
	default:
		return "", false
	}
}

// lowerOneOAuth2Flow lowers one OAuth2 flow object with snake_case URLs, endpoint validation, and a non-nil scopes map.
func lowerOneOAuth2Flow(schemeName, flowName string, obj configfile.TSObject) (overlayOAuth2Flow, error) {
	if err := ensureAllowedAuthFields(schemeName+"."+flowName, obj, allowedOAuth2FlowFields); err != nil {
		return overlayOAuth2Flow{}, err
	}
	rawAuthURL, _, err := readOptionalScalarAlias[string](obj, "string", "authorizationUrl", "authorization_url")
	if err != nil {
		return overlayOAuth2Flow{}, err
	}
	rawDeviceURL, _, err := readOptionalScalarAlias[string](obj, "string", "deviceAuthorizationUrl", "device_authorization_url")
	if err != nil {
		return overlayOAuth2Flow{}, err
	}
	rawTokenURL, _, err := readOptionalScalarAlias[string](obj, "string", "tokenUrl", "token_url")
	if err != nil {
		return overlayOAuth2Flow{}, err
	}
	rawRefreshURL, _, err := readOptionalScalarAlias[string](obj, "string", "refreshUrl", "refresh_url")
	if err != nil {
		return overlayOAuth2Flow{}, err
	}
	authURL := strings.TrimSpace(rawAuthURL)
	deviceURL := strings.TrimSpace(rawDeviceURL)
	tokenURL := strings.TrimSpace(rawTokenURL)
	refreshURL := strings.TrimSpace(rawRefreshURL)
	// Enforce HTTPS-without-userinfo whenever a device_authorization_url is supplied on any flow.
	if deviceURL != "" && !isValidHTTPSAuthURL(deviceURL) {
		return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q on %q requires an HTTPS device_authorization_url without credentials", flowName, schemeName)
	}
	// Browser-redirect flows (implicit and authorizationCode) unconditionally require authorization_url in Registry securitycontract.
	if (flowName == "implicit" || flowName == "authorizationCode") && authURL == "" {
		return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q on %q requires authorization_url", flowName, schemeName)
	}
	// Token-exchanging flows (all grants except implicit) unconditionally require token_url in Registry securitycontract.
	if flowName != "implicit" && tokenURL == "" {
		return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q on %q requires token_url", flowName, schemeName)
	}
	// Device authorization flows unconditionally require an HTTPS device_authorization_url without embedded credentials.
	if flowName == "deviceAuthorization" && !isValidHTTPSAuthURL(deviceURL) {
		return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q on %q requires an HTTPS device_authorization_url", flowName, schemeName)
	}
	// Registry securitycontract requires scopes to serialize as a non-nil JSON object `{}` on every OAuth2 flow.
	scopes := make(map[string]string)
	if scopesField, hasScopes := obj.Lookup("scopes"); hasScopes {
		scopesObj, isObj := scopesField.Value.(configfile.TSObject)
		// Reject array or primitive `scopes` values because OpenAPI/Registry flows map scope names to descriptions.
		if !isObj {
			return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q scopes on %q must be an object", flowName, schemeName)
		}
		for _, sf := range scopesObj.Fields {
			desc, isStr := sf.Value.(string)
			// Every scope description in the map must be a static string literal.
			if !isStr {
				return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q scope %q description must be a string", flowName, sf.Key)
			}
			scopes[sf.Key] = desc
		}
	}
	return overlayOAuth2Flow{
		AuthorizationURL:       authURL,
		DeviceAuthorizationURL: deviceURL,
		TokenURL:               tokenURL,
		RefreshURL:             refreshURL,
		Scopes:                 scopes,
	}, nil
}

// lowerOIDCAuthEntry lowers an OIDC auth spec into canonical `{ name, type: "openIdConnect", open_id_connect_url? }`.
func lowerOIDCAuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	if err := ensureAllowedAuthFields(name, obj, allowedOIDCFields); err != nil {
		return overlayAuthConfig{}, err
	}
	discoveryURL, hasDiscovery, err := readOptionalScalarAlias[string](obj, "string", "openIdConnectUrl", "open_id_connect_url", "discoveryUrl", "discovery_url", "url")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	issuerURL, hasIssuer, err := readOptionalScalarAlias[string](obj, "string", "issuerUrl", "issuer_url")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	cfg := overlayAuthConfig{
		Name: name,
		Type: "openIdConnect",
	}
	// Prefer an explicit discovery document URL; otherwise derive standard OIDC discovery from issuerUrl.
	if hasDiscovery && strings.TrimSpace(discoveryURL) != "" {
		cfg.OpenIDConnectURL = strings.TrimSpace(discoveryURL)
	} else if hasIssuer && strings.TrimSpace(issuerURL) != "" {
		cfg.OpenIDConnectURL = strings.TrimRight(strings.TrimSpace(issuerURL), "/") + "/.well-known/openid-configuration"
	}
	return cfg, nil
}

// lowerMTLSAuthEntry lowers an mTLS auth spec into canonical `{ name, type: "mutualTLS" }`.
func lowerMTLSAuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	if err := ensureAllowedAuthFields(name, obj, allowedMTLSFields); err != nil {
		return overlayAuthConfig{}, err
	}
	return overlayAuthConfig{
		Name: name,
		Type: "mutualTLS",
	}, nil
}

// lowerSecurityTuple converts one OR-branch tuple (string array or scheme->scopes object) into an AND requirement list.
func lowerSecurityTuple(tuple any, configsByName map[string]overlayAuthConfig) (overlaySecurityAlternative, error) {
	switch v := tuple.(type) {
	case []any:
		schemes := make([]overlaySecurityRequirement, 0, len(v))
		seen := make(map[string]bool, len(v))
		for _, item := range v {
			scheme, ok := item.(string)
			scheme = strings.TrimSpace(scheme)
			// Every tuple element must reference a declared auth config name.
			if !ok || scheme == "" {
				return overlaySecurityAlternative{}, fmt.Errorf("security requirement references unknown auth scheme %q", fmt.Sprint(item))
			}
			if _, exists := configsByName[scheme]; !exists {
				return overlaySecurityAlternative{}, fmt.Errorf("security requirement references unknown auth scheme %q", scheme)
			}
			// Reject duplicate scheme names inside the same AND requirement alternative.
			if seen[scheme] {
				return overlaySecurityAlternative{}, fmt.Errorf("duplicate requirement scheme %q in security tuple", scheme)
			}
			seen[scheme] = true
			schemes = append(schemes, overlaySecurityRequirement{Scheme: scheme, Scopes: []string{}})
		}
		return overlaySecurityAlternative{Schemes: schemes}, nil
	case configfile.TSObject:
		schemes := make([]overlaySecurityRequirement, 0, len(v.Fields))
		seen := make(map[string]bool, len(v.Fields))
		for _, field := range v.Fields {
			scheme := strings.TrimSpace(field.Key)
			cfg, exists := configsByName[scheme]
			// Reject dangling scheme references before emitting ImportOverlay JSON.
			if scheme == "" || !exists {
				return overlaySecurityAlternative{}, fmt.Errorf("security requirement references unknown auth scheme %q", field.Key)
			}
			// Reject duplicate scheme entries within the same AND alternative.
			if seen[scheme] {
				return overlaySecurityAlternative{}, fmt.Errorf("duplicate requirement scheme %q in security tuple", scheme)
			}
			seen[scheme] = true
			rawScopes, isArr := field.Value.([]any)
			// Scopes must be a static string array so downstream Registry scope validation remains typed.
			if !isArr {
				return overlaySecurityAlternative{}, fmt.Errorf("security scopes for %q must be a string array", scheme)
			}
			scopes := make([]string, 0, len(rawScopes))
			for _, rs := range rawScopes {
				s, isStr := rs.(string)
				// Reject non-string scope elements inside a scheme's scope list.
				if !isStr {
					return overlaySecurityAlternative{}, fmt.Errorf("security scopes for %q must be strings", scheme)
				}
				// Mirror Registry securitycontract by rejecting empty or whitespace-only scope tokens.
				if strings.TrimSpace(s) == "" {
					return overlaySecurityAlternative{}, fmt.Errorf("security scopes for %q cannot contain an empty scope", scheme)
				}
				scopes = append(scopes, s)
			}
			// Validate scope compatibility against the referenced scheme type and declared OAuth2 flows.
			if err := validateSecurityRequirementScopes(scheme, scopes, cfg); err != nil {
				return overlaySecurityAlternative{}, err
			}
			schemes = append(schemes, overlaySecurityRequirement{Scheme: scheme, Scopes: scopes})
		}
		return overlaySecurityAlternative{Schemes: schemes}, nil
	default:
		return overlaySecurityAlternative{}, errors.New("security requirement tuple must be an array or object")
	}
}

// validateSecurityRequirementScopes mirrors Registry securitycontract.validateRequirementScopes pre-flight checks.
func validateSecurityRequirementScopes(scheme string, scopes []string, cfg overlayAuthConfig) error {
	// Empty scope lists are valid across all auth scheme types.
	if len(scopes) == 0 {
		return nil
	}
	// Only oauth2 and openIdConnect schemes accept non-empty security scopes in Registry securitycontract.
	if cfg.Type != "oauth2" && cfg.Type != "openIdConnect" {
		return fmt.Errorf("auth scheme %q (type %q) does not accept security scopes", scheme, cfg.Type)
	}
	// OpenIdConnect discovers supported scopes dynamically; OAuth2 always checks declared flow scopes regardless of oauth2_metadata_url.
	if cfg.Type != "oauth2" {
		return nil
	}
	declared := make(map[string]bool)
	for _, flow := range cfg.OAuth2Flows {
		for scopeName := range flow.Scopes {
			declared[scopeName] = true
		}
	}
	for _, s := range scopes {
		// Every required OAuth2 scope must be declared in at least one static flow's scopes map.
		if !declared[s] {
			return fmt.Errorf("auth scheme %q does not declare required security scope %q", scheme, s)
		}
	}
	return nil
}

// readOptionalScalarAlias reads at most one matching scalar field of type T among aliases, rejecting type mismatches and conflicting duplicates.
func readOptionalScalarAlias[T comparable](obj configfile.TSObject, typeLabel string, aliases ...string) (T, bool, error) {
	var zero T
	var foundVal T
	var foundKey string
	for _, key := range aliases {
		field, ok := obj.Lookup(key)
		// Skip alias spellings absent from this object literal.
		if !ok {
			continue
		}
		typed, isTyped := field.Value.(T)
		// Enforce expected scalar type so booleans or nested objects cannot masquerade as strings (or vice versa).
		if !isTyped {
			return zero, false, fmt.Errorf("auth field %q must be a %s", key, typeLabel)
		}
		// Reject conflicting values when both camelCase and snake_case aliases are supplied on one object.
		if foundKey != "" && typed != foundVal {
			return zero, false, fmt.Errorf("conflicting values for %q and %q", foundKey, key)
		}
		foundKey = key
		foundVal = typed
	}
	return foundVal, foundKey != "", nil
}

// readRequiredObjectAlias locates one required nested TSObject among aliases.
func readRequiredObjectAlias(obj configfile.TSObject, schemeName string, aliases ...string) (configfile.TSObject, error) {
	var found configfile.TSObject
	var foundKey string
	for _, key := range aliases {
		field, ok := obj.Lookup(key)
		// Skip alias spellings absent from this object literal.
		if !ok {
			continue
		}
		nested, isObj := field.Value.(configfile.TSObject)
		// Require a nested static object literal for structured properties such as `flows`.
		if !isObj {
			return configfile.TSObject{}, fmt.Errorf("auth field %q on %q must be an object", key, schemeName)
		}
		// Forbid supplying multiple alias spellings of the same required nested object simultaneously.
		if foundKey != "" {
			return configfile.TSObject{}, fmt.Errorf("duplicate flow fields %q and %q on %q", foundKey, key, schemeName)
		}
		foundKey = key
		found = nested
	}
	// Fail closed when none of the accepted alias names were declared.
	if foundKey == "" {
		return configfile.TSObject{}, fmt.Errorf("oauth2 auth %q requires a %s object", schemeName, aliases[0])
	}
	return found, nil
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
	usedServicePrefixes := make(map[string]int, len(sortedServices))
	usedAppPrefixes := make(map[string]int, len(sortedApps))

	for _, svc := range sortedServices {
		base, err := validateGeneratedBaseName("service", svc.Slug)
		if err != nil {
			return nil, err
		}
		fileName := base + ".d.ts"
		prefix := uniquePascalPrefix(usedServicePrefixes, pascalCaseIdent(svc.Slug))
		if err := registerFile(fileName, "service:"+svc.Slug, renderServiceDTSWithPrefix(svc, prefix)); err != nil {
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
		prefix := uniquePascalPrefix(usedAppPrefixes, pascalCaseIdent(app.Name))
		if err := registerFile(rel, "app:"+app.Name, renderAppDTSWithPrefix(app, prefix)); err != nil {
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

var (
	// dtsAlnumWordsPattern splits provider operation IDs into ASCII alphanumeric words for camelCase alias derivation.
	dtsAlnumWordsPattern = regexp.MustCompile(`[A-Za-z0-9]+`)
	// dtsSemverMajorPattern extracts the leading major SemVer component (with optional leading 'v') for @major overload emission.
	dtsSemverMajorPattern = regexp.MustCompile(`^(v)?(0|[1-9][0-9]*)\.`)
	// dtsServiceRefOwnKeys lists own ServiceRef metadata properties that must never be overwritten by operation declarations.
	dtsServiceRefOwnKeys = map[string]bool{
		"kind": true, "ref": true, "version": true, "bucket": true, "policies": true, "operationPolicies": true,
	}
	// dtsServiceRefReservedKeys lists JS/prototype keys blocked from synthesized camelCase operation aliases on ServiceRef proxies.
	dtsServiceRefReservedKeys = map[string]bool{
		"then": true, "toJSON": true, "__proto__": true, "constructor": true, "prototype": true,
		"toString": true, "valueOf": true, "hasOwnProperty": true, "isPrototypeOf": true,
		"propertyIsEnumerable": true, "toLocaleString": true,
		"__defineGetter__": true, "__defineSetter__": true, "__lookupGetter__": true, "__lookupSetter__": true,
	}
	// dtsAppRefOwnKeys lists own AppDependencyHandle metadata properties that must remain intact on generated App interfaces.
	dtsAppRefOwnKeys = map[string]bool{
		"kind": true, "name": true, "version": true, "team": true, "localId": true,
	}
)

// uniquePascalPrefix disambiguates PascalCase interface prefixes so re-exports in index.d.ts never collide.
func uniquePascalPrefix(seen map[string]int, candidate string) string {
	seen[candidate]++
	// Preserve the clean base identifier on first occurrence and append a numeric suffix only when needed.
	if seen[candidate] == 1 {
		return candidate
	}
	return fmt.Sprintf("%s%d", candidate, seen[candidate])
}

// renderServiceDTS emits TypeScript declarations for one service version's operations, .use(...) handles, and useService overloads.
func renderServiceDTS(svc api.SyncServiceContract) []byte {
	return renderServiceDTSWithPrefix(svc, pascalCaseIdent(svc.Slug))
}

// renderServiceDTSWithPrefix emits callable NativeOperationRef handles, .use(...policies) signatures, and module augmentations.
func renderServiceDTSWithPrefix(svc api.SyncServiceContract, prefix string) []byte {
	var b strings.Builder
	cleanSlug := strings.TrimSpace(sanitizeDTSLine(svc.Slug))
	cleanVer := strings.TrimSpace(sanitizeDTSLine(svc.Version))
	header := fmt.Sprintf("Generated by fused-cli sync for service %s@%s. Do not edit manually.", cleanSlug, cleanVer)
	fmt.Fprintf(&b, "// %s\n", sanitizeDTSLine(header))
	b.WriteString("import type {\n")
	b.WriteString("  NativeOperationCallOptions,\n")
	b.WriteString("  NativeOperationRef,\n")
	b.WriteString("  ServicePolicy,\n")
	b.WriteString("  ServiceRef,\n")
	b.WriteString("  UseServiceOptions,\n")
	b.WriteString("} from \"@fused/services\";\n\n")

	svcIface := prefix + "Service"
	reqHandle := svcIface + "OperationHandle"
	optHandle := svcIface + "OptionalOperationHandle"

	writeServiceOperationHandleDTS(&b, reqHandle, false)
	writeServiceOperationHandleDTS(&b, optHandle, true)

	methods := collectServiceDTSMethods(svc.Operations)
	fmt.Fprintf(&b, "export interface %s extends ServiceRef {\n", svcIface)
	for _, m := range methods {
		inType := fallbackTSType(m.inputType)
		outType := fallbackTSType(m.outputType)
		handleName := optHandle
		// Require an explicit input argument whenever the input type declares at least one required field.
		if inputTypeRequiresArg(inType) {
			handleName = reqHandle
		}
		fmt.Fprintf(&b, "  readonly %s: %s<%s, %s>;\n", strconv.Quote(sanitizeDTSLine(m.name)), handleName, inType, outType)
	}
	b.WriteString("}\n")

	events := collectServiceDTSEvents(svc.Events)
	eventsIface := svcIface + "Events"
	// Emit typed event payload declarations when the synced service contract includes inbound webhook events.
	if len(events) > 0 {
		fmt.Fprintf(&b, "\nexport interface %s {\n", eventsIface)
		for _, ev := range events {
			fmt.Fprintf(&b, "  readonly %s: %s;\n", strconv.Quote(sanitizeDTSLine(ev.Name)), fallbackTSType(ev.PayloadType))
		}
		b.WriteString("}\n")
	}

	selectors := versionSelectorVariants(cleanSlug, cleanVer)
	b.WriteString("\ndeclare module \"@fused/services\" {\n")
	for _, sel := range selectors {
		fmt.Fprintf(&b, "  export function useService(ref: %s, opts?: UseServiceOptions): %s;\n", strconv.Quote(sel), svcIface)
	}
	fmt.Fprintf(&b, "  export function useService(ref: %s, opts?: UseServiceOptions): %s;\n", svcIface, svcIface)
	b.WriteString("}\n")

	// Augment @fused/unified-app useEvent overloads only when typed webhook events exist on this service.
	if len(events) > 0 {
		b.WriteString("\ndeclare module \"@fused/unified-app\" {\n")
		fmt.Fprintf(&b, "  export function useEvent<K extends keyof %s & string>(serviceRef: %s, eventName: K, handler: (event: %s[K]) => unknown): void;\n", eventsIface, svcIface, eventsIface)
		fmt.Fprintf(&b, "  export function useEvent<K extends keyof %s & string>(serviceRef: %s, eventName: K, opts: { id: string }, handler: (event: %s[K]) => unknown): void;\n", eventsIface, svcIface, eventsIface)
		b.WriteString("}\n")
	}
	return []byte(b.String())
}

// writeServiceOperationHandleDTS emits a typed callable NativeOperationRef interface with required or optional input.
func writeServiceOperationHandleDTS(b *strings.Builder, handleName string, optionalInput bool) {
	paramOpt := ""
	// Allow zero-argument calls when the operation contract has no required input fields.
	if optionalInput {
		paramOpt = "?"
	}
	fmt.Fprintf(b, "export interface %s<TInput = Record<string, unknown>, TOutput = unknown> extends NativeOperationRef {\n", handleName)
	fmt.Fprintf(b, "  (input%s: TInput, callOpts?: NativeOperationCallOptions): Promise<TOutput>;\n", paramOpt)
	b.WriteString("  readonly serviceLocalId: string;\n")
	b.WriteString("  readonly policies: readonly ServicePolicy[];\n")
	fmt.Fprintf(b, "  use(...policies: ServicePolicy[]): %s<TInput, TOutput>;\n", handleName)
	b.WriteString("}\n\n")
}

// collectServiceDTSMethods returns sorted exact provider operation bindings plus unambiguous camelCase handle aliases.
func collectServiceDTSMethods(ops []api.SyncOperationContract) []dtsMethod {
	exactNames := make(map[string]bool, len(ops))
	var methods []dtsMethod
	aliasCandidates := make(map[string][]dtsMethod)

	for _, op := range ops {
		name := strings.TrimSpace(sanitizeDTSLine(op.OperationID))
		// Skip blank operation IDs and own ServiceRef metadata properties so interface inheritance stays valid.
		if name == "" || dtsServiceRefOwnKeys[name] {
			continue
		}
		// Deduplicate repeated exact operation names deterministically.
		if !exactNames[name] {
			exactNames[name] = true
			methods = append(methods, dtsMethod{name: name, inputType: op.InputType, outputType: op.OutputType})
		}
		alias := dtsCamelCaseOperationAlias(name)
		// Queue distinct, non-reserved camelCase aliases for collision filtering below.
		if alias != name && !dtsServiceRefOwnKeys[alias] && !dtsServiceRefReservedKeys[alias] {
			aliasCandidates[alias] = append(aliasCandidates[alias], dtsMethod{name: alias, inputType: op.InputType, outputType: op.OutputType})
		}
	}

	for alias, list := range aliasCandidates {
		// Emit a camelCase alias only when it does not shadow an exact operation name or another operation's alias.
		if len(list) == 1 && !exactNames[alias] {
			methods = append(methods, list[0])
		}
	}
	sort.Slice(methods, func(i, j int) bool { return methods[i].name < methods[j].name })
	return methods
}

// collectServiceDTSEvents returns deduplicated, lexicographically sorted webhook event contracts.
func collectServiceDTSEvents(events []api.SyncEventContract) []api.SyncEventContract {
	seen := make(map[string]bool, len(events))
	out := make([]api.SyncEventContract, 0, len(events))
	for _, ev := range events {
		name := strings.TrimSpace(sanitizeDTSLine(ev.Name))
		// Ignore empty or duplicate event names so generated event interfaces never contain invalid keys.
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, api.SyncEventContract{Name: name, Description: ev.Description, PayloadType: ev.PayloadType})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// dtsCamelCaseOperationAlias mirrors Engine's camelCaseOperationAlias so ServiceRef dot-access types match runtime resolution.
func dtsCamelCaseOperationAlias(value string) string {
	words := dtsAlnumWordsPattern.FindAllString(value, -1)
	// Match operationIdentifier(value, "op") fallback when no ASCII alphanumerics exist.
	if len(words) == 0 {
		return "op"
	}
	var b strings.Builder
	for i, w := range words {
		// Lowercase the leading character of the first word and uppercase subsequent word boundaries.
		if i == 0 {
			b.WriteString(strings.ToLower(w[:1]))
		} else {
			b.WriteString(strings.ToUpper(w[:1]))
		}
		b.WriteString(w[1:])
	}
	out := b.String()
	// Prefix leading digits so the synthesized alias remains dot-accessible in TypeScript.
	if out[0] >= '0' && out[0] <= '9' {
		return "op" + out
	}
	return out
}

// appDTSNamespaceTree organizes dotted cross-app public export paths into nested namespace objects and callable leaves.
type appDTSNamespaceTree struct {
	leaves   map[string]dtsMethod
	children map[string]*appDTSNamespaceTree
}

// newAppDTSNamespaceTree constructs an empty namespace tree node.
func newAppDTSNamespaceTree() *appDTSNamespaceTree {
	return &appDTSNamespaceTree{
		leaves:   make(map[string]dtsMethod),
		children: make(map[string]*appDTSNamespaceTree),
	}
}

// renderAppDTS emits TypeScript declarations strictly for a promoted app's public exports and useApp overloads.
func renderAppDTS(app api.SyncAppContract) []byte {
	return renderAppDTSWithPrefix(app, pascalCaseIdent(app.Name))
}

// renderAppDTSWithPrefix renders nested + flat callable public export methods and @fused/unified-app useApp overloads.
func renderAppDTSWithPrefix(app api.SyncAppContract, prefix string) []byte {
	var b strings.Builder
	cleanName := strings.TrimSpace(sanitizeDTSLine(app.Name))
	cleanVer := strings.TrimSpace(sanitizeDTSLine(app.Version))
	header := fmt.Sprintf("Generated by fused-cli sync for promoted app %s@%s (public exports only). Do not edit manually.", cleanName, cleanVer)
	fmt.Fprintf(&b, "// %s\n", sanitizeDTSLine(header))
	b.WriteString("import type { AppRefOptions } from \"@fused/unified-app\";\n\n")

	appIface := prefix + "App"
	tree := newAppDTSNamespaceTree()
	var flatDotted []dtsMethod
	seenExports := make(map[string]bool, len(app.Exports))

	sortedExports := append([]api.SyncAppExportContract(nil), app.Exports...)
	sort.Slice(sortedExports, func(i, j int) bool { return sortedExports[i].ExportPath < sortedExports[j].ExportPath })
	for _, ex := range sortedExports {
		exportPath := strings.TrimSpace(sanitizeDTSLine(ex.ExportPath))
		// Skip empty or duplicate export paths to keep interface members well-formed.
		if exportPath == "" || seenExports[exportPath] {
			continue
		}
		seenExports[exportPath] = true
		m := dtsMethod{name: exportPath, inputType: ex.InputType, outputType: ex.OutputType}
		segments := strings.Split(exportPath, ".")
		// Retain flat dotted bracket access alongside nested namespace objects for multi-segment export paths.
		if len(segments) > 1 && !dtsAppRefOwnKeys[exportPath] {
			flatDotted = append(flatDotted, m)
		}
		// Avoid overwriting own AppDependencyHandle metadata fields at the root level.
		if dtsAppRefOwnKeys[segments[0]] {
			continue
		}
		insertAppDTSExport(tree, segments, m)
	}

	fmt.Fprintf(&b, "export interface %s {\n", appIface)
	b.WriteString("  readonly kind: \"app_ref\";\n")
	b.WriteString("  readonly name: string;\n")
	b.WriteString("  readonly version?: string;\n")
	b.WriteString("  readonly team?: string;\n")
	b.WriteString("  readonly localId?: string;\n")
	writeAppDTSNamespaceMembers(&b, tree, "  ")
	for _, flat := range flatDotted {
		writeCallableDTSMethod(&b, "  ", flat)
	}
	b.WriteString("}\n")

	selectors := versionSelectorVariants(cleanName, cleanVer)
	// Emit typed useApp overloads only when the app contract provides a non-empty app name.
	if len(selectors) > 0 {
		b.WriteString("\ndeclare module \"@fused/unified-app\" {\n")
		for _, sel := range selectors {
			fmt.Fprintf(&b, "  export function useApp(ref: %s, opts?: Omit<AppRefOptions, \"name\">): %s;\n", strconv.Quote(sel), appIface)
		}
		fmt.Fprintf(&b, "  export function useApp(ref: { readonly name: %s; readonly version?: string; readonly team?: string }): %s;\n", strconv.Quote(cleanName), appIface)
		b.WriteString("}\n")
	}
	return []byte(b.String())
}

// insertAppDTSExport inserts one segmented export path into a nested namespace tree while avoiding leaf/namespace collisions.
func insertAppDTSExport(root *appDTSNamespaceTree, segments []string, method dtsMethod) {
	cursor := root
	for i := 0; i < len(segments)-1; i++ {
		seg := segments[i]
		// Refuse to overwrite an existing callable leaf with a conflicting sub-namespace object.
		if _, hasLeaf := cursor.leaves[seg]; hasLeaf {
			return
		}
		child, exists := cursor.children[seg]
		// Allocate intermediate namespace nodes on first encounter.
		if !exists {
			child = newAppDTSNamespaceTree()
			cursor.children[seg] = child
		}
		cursor = child
	}
	leaf := segments[len(segments)-1]
	// Refuse to overwrite an existing sub-namespace object with a conflicting callable leaf.
	if _, hasChild := cursor.children[leaf]; hasChild {
		return
	}
	cursor.leaves[leaf] = dtsMethod{name: leaf, inputType: method.inputType, outputType: method.outputType}
}

// writeAppDTSNamespaceMembers renders sorted callable leaves and nested readonly namespace objects at the given indent.
func writeAppDTSNamespaceMembers(b *strings.Builder, node *appDTSNamespaceTree, indent string) {
	for _, k := range sortedMapKeys(node.leaves) {
		writeCallableDTSMethod(b, indent, node.leaves[k])
	}
	for _, k := range sortedMapKeys(node.children) {
		fmt.Fprintf(b, "%sreadonly %s: {\n", indent, strconv.Quote(sanitizeDTSLine(k)))
		writeAppDTSNamespaceMembers(b, node.children[k], indent+"  ")
		fmt.Fprintf(b, "%s};\n", indent)
	}
}

// writeCallableDTSMethod writes one quoted callable async method signature onto b, making input optional when no fields are required.
func writeCallableDTSMethod(b *strings.Builder, indent string, m dtsMethod) {
	inType := fallbackTSType(m.inputType)
	outType := fallbackTSType(m.outputType)
	paramOpt := "?"
	// Mark input required whenever at least one top-level field or non-void contract requires an argument.
	if inputTypeRequiresArg(inType) {
		paramOpt = ""
	}
	fmt.Fprintf(b, "%s%s(input%s: %s): Promise<%s>;\n", indent, strconv.Quote(sanitizeDTSLine(m.name)), paramOpt, inType, outType)
}

// inputTypeRequiresArg reports whether a rendered TypeScript input type requires callers to pass an argument.
func inputTypeRequiresArg(tsType string) bool {
	t := fallbackTSType(tsType)
	// Open parameterless record bags and void/unknown fallbacks accept zero-argument calls.
	switch t {
	case "unknown", "void", "undefined", "never", "Record<string, unknown>":
		return false
	}
	// Inspect top-level properties of object type literals `{ a: string; b?: number }` at container depth 1.
	if strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
		depth := 0
		for i := 0; i < len(t); i++ {
			ch := t[i]
			// Skip quoted property names or string literal types so embedded colons/braces cannot skew depth.
			if ch == '"' || ch == '\'' {
				quote := ch
				i++
				for i < len(t) && t[i] != quote {
					// Step past backslash-escaped characters so escaped quotes do not terminate string scanning early.
					if t[i] == '\\' && i+1 < len(t) {
						i++
					}
					i++
				}
				continue
			}
			// Track nested container depth so only top-level object fields at depth 1 determine parameter optionality.
			switch ch {
			case '{', '(', '[', '<':
				depth++
			case '}', ')', ']', '>':
				// Ignore '=>' arrow tokens in function type signatures so they never decrement container depth.
				if ch == '>' && i > 0 && t[i-1] == '=' {
					break
				}
				// Guard against malformed closing delimiters underflowing container depth below zero.
				if depth > 0 {
					depth--
				}
			case ':':
				// Only colons at brace depth 1 separate top-level object property keys from their types.
				if depth == 1 {
					prev := i - 1
					for prev >= 0 && t[prev] == ' ' {
						prev--
					}
					// Any top-level property lacking a trailing '?' marker makes the input object required.
					if prev >= 0 && t[prev] != '?' {
						return true
					}
				}
			}
		}
		return false
	}
	// Unions explicitly permitting undefined or void can be invoked without an argument.
	if strings.Contains(t, "| undefined") || strings.Contains(t, "| void") {
		return false
	}
	return true
}

// versionSelectorVariants builds sorted deduplicated ref strings ("name", "name@major", "name@x.y.z") for overload matching.
func versionSelectorVariants(base, version string) []string {
	base = strings.TrimSpace(sanitizeDTSLine(base))
	version = strings.TrimSpace(sanitizeDTSLine(version))
	// Cannot synthesize valid overload string literals without a non-empty target name.
	if base == "" {
		return nil
	}
	seen := map[string]bool{base: true}
	// Add exact version and SemVer @major shorthands when a concrete version label is present.
	if version != "" {
		seen[base+"@"+version] = true
		if m := dtsSemverMajorPattern.FindStringSubmatch(version); m != nil {
			seen[base+"@"+m[2]] = true
			// Also support "@v<major>" when the synced version label carries a leading 'v' prefix.
			if m[1] == "v" {
				seen[base+"@v"+m[2]] = true
			}
		}
	}
	return sortedMapKeys(seen)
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
	// Default empty schema projections to unknown rather than emitting invalid syntax.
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
	// Fall back to a valid identifier when a raw slug contains no ASCII alphanumeric runes.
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
	out := b.String()
	// Prefix leading digits so the generated TypeScript interface name is always syntactically valid.
	if out[0] >= '0' && out[0] <= '9' {
		return "Generated" + out
	}
	return out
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

// sortedMapKeys returns string map keys sorted lexicographically for deterministic file writes, types, and reports.
func sortedMapKeys[V any](m map[string]V) []string {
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
