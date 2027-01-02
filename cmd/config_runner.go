package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// plannedServiceImport binds one non-mutating Registry spec import plan to a workspace plan receipt.
type plannedServiceImport struct {
	Name           string                       `json:"name"`
	Slug           string                       `json:"slug"`
	SourceFile     string                       `json:"source_file"`
	PlanID         string                       `json:"plan_id"`
	ReviewHash     string                       `json:"review_hash"`
	SpecSourceHash string                       `json:"spec_source_hash,omitempty"`
	Action         string                       `json:"action"`
	IsNewService   bool                         `json:"is_new_service,omitempty"`
	TargetVersion  string                       `json:"target_version,omitempty"`
	ShouldApply    bool                         `json:"should_apply,omitempty"`
	HasAttachments bool                         `json:"has_attachments,omitempty"`
	DiscoveryAuth  *api.SpecImportDiscoveryAuth `json:"discovery_auth,omitempty"`
}

// planReceipt binds one Engine-computed plan to the exact local config bytes, spec import hashes, and target Engine URL.
type planReceipt struct {
	ConfigKey             string                 `json:"config_key"`
	PlanID                string                 `json:"plan_id"`
	PlanRevision          int                    `json:"plan_revision,omitempty"`
	SourceHash            string                 `json:"source_hash"`
	RemoteSourceHash      string                 `json:"remote_source_hash,omitempty"`
	EngineURL             string                 `json:"engine_url,omitempty"`
	CreatedAt             string                 `json:"created_at,omitempty"`
	ServiceImports        []plannedServiceImport `json:"service_imports,omitempty"`
	DeferredWorkspacePlan bool                   `json:"deferred_workspace_plan,omitempty"`
}

// effectivePlanRevision returns the persisted Engine plan revision or defaults to 1 for receipts without revision metadata.
func (r planReceipt) effectivePlanRevision() int {
	// Default zero or negative revisions to 1 matching Engine's positive revision check.
	if r.PlanRevision <= 0 {
		return 1
	}
	return r.PlanRevision
}

// effectiveRemoteSourceHash returns Engine's canonical source_hash when recorded, falling back to the local file hash.
func (r planReceipt) effectiveRemoteSourceHash() string {
	// Prefer Engine's canonicalized source_hash for /unified-app-config/apply and /grant-config/apply parity.
	if strings.TrimSpace(r.RemoteSourceHash) != "" {
		return r.RemoteSourceHash
	}
	return r.SourceHash
}

// plannedConfig captures Engine's non-mutating plan response alongside its local receipt.
type plannedConfig struct {
	receipt             planReceipt
	summary             map[string]interface{}
	notifications       api.NotificationInbox
	requiredPermissions []api.PermissionRequirement
}

// planResultOutput formats one planned config entry for structured JSON automation output.
type planResultOutput struct {
	planReceipt
	Summary             map[string]interface{}      `json:"summary"`
	Notifications       api.NotificationInbox       `json:"notifications,omitempty"`
	RequiredPermissions []api.PermissionRequirement `json:"required_permissions"`
}

// configKindFilter scopes plan/apply execution to a specific v1 config kind.
type configKindFilter string

const (
	filterUnified   configKindFilter = "unified_app"
	filterWorkspace configKindFilter = "workspace"
	filterGrant     configKindFilter = "grant"
)

// planOptions controls target scope, filtering, receipt output, discovery overrides, and rendering for plan runs.
type planOptions struct {
	scope       configTargetScope
	targetFile  string
	filter      configKindFilter
	jsonOut     bool
	receiptOut  string
	discovery   discoveryCLIOptions
	output      io.Writer
	auditCtx    context.Context
	auditAction string
}

// applyOptions controls target scope, filtering, receipt selection, discovery overrides, and rendering for apply runs.
type applyOptions struct {
	scope       configTargetScope
	targetFile  string
	filter      configKindFilter
	jsonOut     bool
	planID      string
	receiptPath string
	discovery   discoveryCLIOptions
	output      io.Writer
	auditCtx    context.Context
	auditAction string
}

// workspaceApplyPayload carries apply-only resolved environment bindings, generic bucket secrets, and verified spec imports.
type workspaceApplyPayload struct {
	profileMaterials      map[string]api.ConnectMaterial
	bucketSecretMaterials map[string]string
	serviceImports        []preparedServiceSourceImport
}

// preparedConfigApply pairs one validated desired-state config with its verified plan receipt.
type preparedConfigApply struct {
	config           *configfile.ParsedConfig
	receipt          planReceipt
	workspacePayload *workspaceApplyPayload
}

// runConfigPlan loads and validates local desired state, requests Engine plans, and writes plan receipts.
func runConfigPlan(opts planOptions) error {
	run, err := loadConfigRunForScope(opts.scope, opts.targetFile)
	// Reject invalid local config files before contacting Engine.
	if err != nil {
		return err
	}
	configs := filteredConfigs(run.Configs, opts.filter)
	// Do not silently succeed when no configs match the requested scope.
	if len(configs) == 0 {
		return fmt.Errorf("no %s configs found", scopeDisplayLabel(opts.scope, opts.filter))
	}
	// Show resolved local paths during human planning runs.
	if !opts.jsonOut {
		printResolvedConfigPaths(opts.output, run, configs)
	}
	client, err := getAPIClient()
	// Planning requires valid Engine credentials.
	if err != nil {
		return err
	}
	engineURL, _ := GetEngineURL()
	var planned []plannedConfig
	for _, cfg := range configs {
		result, err := planOneConfigWithOptions(opts.auditCtx, client, cfg, engineURL, opts.discovery)
		// Abort planning on the first Engine rejection to preserve exact error context.
		if err != nil {
			return err
		}
		planned = append(planned, result)
		// Persist the receipt so subsequent apply runs can verify source hash and Engine URL.
		if err := maybeWritePlanReceipt(cfg, result.receipt, opts, len(configs)); err != nil {
			return err
		}
	}
	return printPlanResult(planned, opts.jsonOut, opts.output)
}

// planOneConfig sends one validated v1 config (workspace, unified_app, or grant) to its Engine plan endpoint.
func planOneConfig(ctx context.Context, client *api.Client, cfg *configfile.ParsedConfig, engineURL string) (plannedConfig, error) {
	return planOneConfigWithOptions(ctx, client, cfg, engineURL, discoveryCLIOptions{})
}

// planOneConfigWithOptions sends one validated v1 config to its Engine plan endpoint while forwarding workspace discovery overrides.
func planOneConfigWithOptions(ctx context.Context, client *api.Client, cfg *configfile.ParsedConfig, engineURL string, discovery discoveryCLIOptions) (plannedConfig, error) {
	// Dispatch strictly to the three supported v1 declarative config kinds.
	switch cfg.Kind {
	case configfile.KindWorkspace:
		return planWorkspaceConfigWithDiscovery(client, cfg, engineURL, discovery)
	case configfile.KindUnifiedApp:
		raw, _ := json.Marshal(cfg.UnifiedApp)
		resp, err := client.PlanUnifiedAppConfig(desiredConfigPlanIntent(cfg, raw))
		// Surface Engine compilation, validation, or permission rejections directly.
		if err != nil {
			return plannedConfig{}, fmt.Errorf("failed to plan Fused App %s: %w", cfg.UnifiedApp.Name, err)
		}
		return plannedConfig{
			receipt:             newPlanReceipt(resp.PlanID, resp.PlanRevision, cfg.ConfigKey, cfg.SourceHash, resp.SourceHash, engineURL),
			summary:             unifiedAppPlanSummaryMap(resp),
			notifications:       resp.Notifications,
			requiredPermissions: resp.RequiredPermissions,
		}, nil
	case configfile.KindGrant:
		raw, _ := json.Marshal(cfg.Grant)
		resp, err := client.PlanGrantConfig(ctx, api.GrantConfigPlanRequest{
			ConfigKey: cfg.ConfigKey,
			Config:    raw,
		})
		// Surface Engine grant validation, anti-confused-deputy, or permission rejections directly.
		if err != nil {
			return plannedConfig{}, fmt.Errorf("failed to plan Grant %s: %w", cfg.Grant.Name, err)
		}
		return plannedConfig{
			receipt:             newPlanReceipt(resp.PlanID, resp.PlanRevision, cfg.ConfigKey, cfg.SourceHash, resp.SourceHash, engineURL),
			summary:             grantPlanSummaryMap(resp),
			notifications:       resp.Notifications,
			requiredPermissions: resp.RequiredPermissions,
		}, nil
	default:
		return plannedConfig{}, fmt.Errorf("unsupported config kind %q", cfg.Kind)
	}
}

// planWorkspaceConfig plans any spec-backed service imports read-only and either defers workspace planning
// for brand-new Registry services or explicitly pinned uncreated versions, or plans workspace policy alongside existing Registry services.
func planWorkspaceConfig(client *api.Client, cfg *configfile.ParsedConfig, engineURL string) (plannedConfig, error) {
	return planWorkspaceConfigWithDiscovery(client, cfg, engineURL, discoveryCLIOptions{})
}

// planWorkspaceConfigWithDiscovery plans spec-backed service imports (with optional authenticated URL discovery overrides)
// and workspace service policy without mutating Registry or Engine state.
func planWorkspaceConfigWithDiscovery(client *api.Client, cfg *configfile.ParsedConfig, engineURL string, discovery discoveryCLIOptions) (plannedConfig, error) {
	var imports []plannedServiceImport
	deferWorkspacePlan := false
	// Plan spec-backed service modules read-only before planning workspace services so authors review both together.
	if len(cfg.ServiceSources) > 0 {
		prepared, hashes, err := prepareWorkspaceServiceSourceImportsWithDiscovery(cfg.ServiceSources, discovery)
		// Local spec path, symlink, or overlay failures abort planning before contacting Registry or Engine.
		if err != nil {
			return plannedConfig{}, fmt.Errorf("failed to prepare service spec imports for %s: %w", cfg.ConfigKey, err)
		}
		imports = make([]plannedServiceImport, 0, len(prepared))
		for i, item := range prepared {
			importResp, err := client.PlanSpecImport(item.req)
			// Abort planning immediately if Registry rejects any spec import plan; plan never mutates Registry.
			if err != nil {
				return plannedConfig{}, fmt.Errorf("failed to plan service spec import %s: %w", item.name, err)
			}
			slug := strings.TrimSpace(importResp.Slug)
			// Fall back to the prepared request slug if Registry omitted slug in its plan response.
			if slug == "" {
				slug = item.req.Slug
			}
			planned := plannedServiceImport{
				Name:           item.name,
				Slug:           slug,
				SourceFile:     item.sourceFile,
				PlanID:         importResp.PlanID,
				ReviewHash:     importResp.ReviewHash,
				SpecSourceHash: hashes[i],
				Action:         importResp.Action,
				IsNewService:   importResp.IsNewService,
				TargetVersion:  strings.TrimSpace(importResp.TargetVersion),
				ShouldApply:    shouldApplySpecImportPlan(importResp),
				HasAttachments: len(item.attach) > 0,
				DiscoveryAuth:  cloneSpecImportDiscoveryAuth(item.discoveryAuth),
			}
			// Pre-plan A2A Agent Card attachments against Registry when the target service and destination version already exist,
			// catching schema errors during plan without failing brand-new service/version plans whose primary version is not committed yet.
			if len(item.attach) > 0 && serviceDestinationVersionExistsInRegistry(planned) {
				for _, attachReq := range item.attach {
					// Only plan A2A ("agent") attachments remotely during read-only plan; MCP URLs are validated locally to avoid live network discovery probes.
					if attachReq.TargetType != "agent" {
						continue
					}
					attachReq.DestinationVersion = planned.TargetVersion
					if _, attachErr := client.PlanSpecImport(attachReq); attachErr != nil {
						return plannedConfig{}, fmt.Errorf("failed to plan service %s %s attachment: %w", item.name, attachReq.TargetType, attachErr)
					}
				}
			}
			// Brand-new services and explicitly pinned uncreated versions do not exist in Registry yet,
			// so workspace config planning must wait until apply commits them.
			if planned.ShouldApply && (planned.IsNewService || targetsUncreatedPinnedVersion(cfg.Workspace, planned)) {
				deferWorkspacePlan = true
			}
			imports = append(imports, planned)
		}
	}

	// Defer workspace/config/plan when any spec import creates a new service or an explicitly pinned version so plan stays read-only.
	if deferWorkspacePlan {
		receipt := newPlanReceipt(deferredWorkspacePlanID(imports), 0, cfg.ConfigKey, cfg.SourceHash, "", engineURL)
		receipt.DeferredWorkspacePlan = true
		receipt.ServiceImports = imports
		summary := map[string]interface{}{
			"service_imports":             serviceImportSummaryItems(imports),
			"deferred_workspace_services": sortedWorkspaceServiceSlugs(cfg.Workspace),
		}
		return plannedConfig{
			receipt: receipt,
			summary: summary,
		}, nil
	}

	raw, err := json.Marshal(cfg.Workspace)
	// Reject serialization failures before contacting Engine's workspace plan endpoint.
	if err != nil {
		return plannedConfig{}, fmt.Errorf("failed to encode workspace %s: %w", cfg.ConfigKey, err)
	}
	resp, err := client.PlanWorkspaceConfig(cfg.SourceHash, cfg.ConfigKey, raw)
	// Surface Engine validation or authorization failures verbatim.
	if err != nil {
		return plannedConfig{}, fmt.Errorf("failed to plan workspace %s: %w", cfg.ConfigKey, err)
	}
	receipt := newPlanReceipt(resp.PlanID, 0, cfg.ConfigKey, cfg.SourceHash, "", engineURL)
	summary := resp.Summary
	// Attach planned spec imports to the receipt and build a clean summary copy whenever imports or attachments will run.
	if len(imports) > 0 {
		receipt.ServiceImports = imports
		// Include service_imports and post-import activation metadata whenever at least one spec or attachment will be applied.
		if anyPlannedServiceImportAction(imports) {
			summary = workspacePlanSummaryWithImports(resp.Summary, imports)
		}
	}
	return plannedConfig{
		receipt:             receipt,
		summary:             summary,
		notifications:       resp.Notifications,
		requiredPermissions: resp.RequiredPermissions,
	}, nil
}

// serviceDestinationVersionExistsInRegistry reports whether a planned primary import targets a service version already persisted in Registry.
func serviceDestinationVersionExistsInRegistry(planned plannedServiceImport) bool {
	// Brand-new services or missing target version labels cannot yet anchor an additive attachment plan in Registry.
	if planned.IsNewService || strings.TrimSpace(planned.TargetVersion) == "" {
		return false
	}
	action := strings.TrimSpace(planned.Action)
	// create_service and create_version only create the destination version at apply time; update_version and no_change target an existing version.
	return action != "create_service" && action != "create_version"
}

// targetsUncreatedPinnedVersion reports whether a workspace config explicitly pins the not-yet-created version
// that a mutating spec import will create, requiring workspace planning to defer until apply commits the version.
func targetsUncreatedPinnedVersion(ws *configfile.WorkspaceConfig, planned plannedServiceImport) bool {
	// Skip when no workspace services exist or the planned import does not mutate Registry.
	if ws == nil || len(ws.Services) == 0 || !planned.ShouldApply {
		return false
	}
	action := strings.TrimSpace(planned.Action)
	// Only create_version (and create_service as a safety guard) targets a version absent from Registry.
	if action != "create_version" && action != "create_service" {
		return false
	}
	targetVersion := strings.TrimSpace(planned.TargetVersion)
	// Without a reported target version label we cannot match an explicit version pin.
	if targetVersion == "" {
		return false
	}
	// Check both the declared workspace service key and Registry slug because scoped names may normalize.
	for _, key := range []string{strings.TrimSpace(planned.Name), strings.TrimSpace(planned.Slug)} {
		// Skip blank lookup keys.
		if key == "" {
			continue
		}
		svc, ok := ws.Services[key]
		// Ignore keys absent from the workspace service map.
		if !ok {
			continue
		}
		for _, v := range svc.Versions {
			// Defer workspace planning when an explicit pin references the version that does not exist in Registry yet.
			if strings.TrimSpace(v.Version) == targetVersion {
				return true
			}
		}
	}
	return false
}

// workspacePlanSummaryWithImports copies Engine's summary without mutating it in place, drops confusing nil-only
// placeholder keys (`actions: null`, `unmanaged_services: null`), and attaches planned service import metadata.
func workspacePlanSummaryWithImports(engineSummary map[string]interface{}, imports []plannedServiceImport) map[string]interface{} {
	summary := make(map[string]interface{}, len(engineSummary)+3)
	for k, v := range engineSummary {
		// Drop Engine's nil-only placeholder slices when service_imports are attached so the plan does not look like a no-op.
		if v == nil && (k == "actions" || k == "unmanaged_services") {
			continue
		}
		summary[k] = v
	}
	summary["service_imports"] = serviceImportSummaryItems(imports)
	// Advertise that apply will re-plan and activate imported versions whenever at least one spec import will mutate Registry.
	if anyPlannedServiceImportShouldApply(imports) {
		summary["workspace_replan_after_import"] = true
		// Include explicit `<slug>@<target_version>` entries so reviewers see exactly which service versions will activate on apply.
		if pending := pendingWorkspaceActivationTargets(imports); len(pending) > 0 {
			summary["pending_workspace_activation"] = pending
		}
	}
	return summary
}

// anyPlannedServiceImportShouldApply reports whether at least one planned spec import will commit primary spec mutations.
func anyPlannedServiceImportShouldApply(imports []plannedServiceImport) bool {
	for _, imp := range imports {
		// Primary spec mutations trigger post-import workspace re-planning and activation during apply.
		if imp.ShouldApply {
			return true
		}
	}
	return false
}

// pendingWorkspaceActivationTargets formats `<slug>@<target_version>` entries for mutating spec imports that apply will activate.
func pendingWorkspaceActivationTargets(imports []plannedServiceImport) []string {
	var targets []string
	for _, imp := range imports {
		// Only mutating spec imports await post-import workspace activation.
		if !imp.ShouldApply {
			continue
		}
		label := plannedImportLabel(imp)
		// Skip entries without any usable service identifier.
		if label == "" {
			continue
		}
		// Qualify with @<target_version> whenever Registry reported the version that will be created or updated.
		if ver := strings.TrimSpace(imp.TargetVersion); ver != "" {
			label += "@" + ver
		}
		targets = append(targets, label)
	}
	return targets
}

// plannedImportLabel returns the canonical Registry slug for a planned spec import, falling back to its local service name.
func plannedImportLabel(imp plannedServiceImport) string {
	// Prefer Registry's normalized slug when present on the plan receipt.
	if slug := strings.TrimSpace(imp.Slug); slug != "" {
		return slug
	}
	return strings.TrimSpace(imp.Name)
}

// deferredWorkspacePlanID derives a deterministic non-empty synthetic receipt PlanID for deferred workspace plans.
func deferredWorkspacePlanID(imports []plannedServiceImport) string {
	// Anchor the deferred receipt ID to the first planned import ID when present.
	if len(imports) > 0 && strings.TrimSpace(imports[0].PlanID) != "" {
		return "deferred:" + strings.TrimSpace(imports[0].PlanID)
	}
	for _, imp := range imports {
		// Fall back to the first non-empty import plan ID if the leading import had no ID.
		if strings.TrimSpace(imp.PlanID) != "" {
			return "deferred:" + strings.TrimSpace(imp.PlanID)
		}
	}
	return "deferred:import"
}

// anyPlannedServiceImportAction reports whether any planned spec import requires primary apply or attachment submission.
func anyPlannedServiceImportAction(imports []plannedServiceImport) bool {
	for _, imp := range imports {
		// Surface imports that mutate primary specs or carry additive A2A/MCP attachments.
		if imp.ShouldApply || imp.HasAttachments {
			return true
		}
	}
	return false
}

// serviceImportSummaryItems projects planned spec imports into concise review summary objects.
func serviceImportSummaryItems(imports []plannedServiceImport) []map[string]interface{} {
	items := make([]map[string]interface{}, 0, len(imports))
	for _, imp := range imports {
		items = append(items, map[string]interface{}{
			"name":            imp.Name,
			"slug":            imp.Slug,
			"action":          imp.Action,
			"is_new_service":  imp.IsNewService,
			"target_version":  imp.TargetVersion,
			"should_apply":    imp.ShouldApply,
			"has_attachments": imp.HasAttachments,
		})
	}
	return items
}

// sortedWorkspaceServiceSlugs returns the sorted workspace service keys for deterministic deferred plan summaries.
func sortedWorkspaceServiceSlugs(ws *configfile.WorkspaceConfig) []string {
	// Return an empty slice when no workspace service map is present.
	if ws == nil || len(ws.Services) == 0 {
		return []string{}
	}
	slugs := make([]string, 0, len(ws.Services))
	for slug := range ws.Services {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	return slugs
}

// verifyPlannedServiceImports re-prepares local spec sources and proves they still match the reviewed plan receipt fail-closed.
func verifyPlannedServiceImports(sources []configfile.ServiceSourceDecl, planned []plannedServiceImport) ([]preparedServiceSourceImport, error) {
	return verifyPlannedServiceImportsWithDiscovery(sources, planned, discoveryCLIOptions{})
}

// verifyPlannedServiceImportsWithDiscovery re-prepares local spec sources with any CLI discovery overrides,
// verifies hashes against the reviewed plan receipt, and preserves receipt DiscoveryAuth for remote attachments when omitted on apply.
func verifyPlannedServiceImportsWithDiscovery(sources []configfile.ServiceSourceDecl, planned []plannedServiceImport, discovery discoveryCLIOptions) ([]preparedServiceSourceImport, error) {
	prepared, hashes, err := prepareWorkspaceServiceSourceImportsWithDiscovery(sources, discovery)
	// Reject missing, escaping, symlinked, or invalid local spec files before any apply mutation starts.
	if err != nil {
		return nil, fmt.Errorf("failed to verify planned service spec imports: %w", err)
	}
	// Fail closed when the number of spec-backed service declarations changed since plan ran.
	if len(prepared) != len(planned) {
		return nil, fmt.Errorf("service spec sources changed since plan was created (%d vs %d); run plan again", len(prepared), len(planned))
	}
	for i, imp := range planned {
		// Fail closed if service slug order or identity drifted relative to the saved receipt.
		if prepared[i].req.Slug != imp.Slug || prepared[i].name != imp.Name {
			return nil, fmt.Errorf("service spec source %q does not match planned import %q; run plan again", prepared[i].name, imp.Name)
		}
		// Fail closed if any local spec file, attachment, or overlay byte changed after plan created the receipt.
		if strings.TrimSpace(imp.SpecSourceHash) == "" || hashes[i] != imp.SpecSourceHash {
			return nil, fmt.Errorf("local spec content for service %q changed since plan was created; run plan again", prepared[i].name)
		}
		// Fail closed if attachment presence diverged from the planned receipt.
		if (len(prepared[i].attach) > 0) != imp.HasAttachments {
			return nil, fmt.Errorf("service attachments for %q changed since plan was created; run plan again", prepared[i].name)
		}
		// Replay receipt DiscoveryAuth onto remote attachments when apply omitted --discovery-* flags so plan-time CLI overrides persist to apply.
		applyHasCLIDiscovery := discovery.secretChanged || discovery.bucketChanged || discovery.headerChanged
		if !applyHasCLIDiscovery && imp.DiscoveryAuth != nil {
			for j := range prepared[i].attach {
				// Only remote URL attachment requests receive discovery_auth; local file attachments never fetch remote URLs.
				if prepared[i].attach[j].SourceURL != "" && prepared[i].attach[j].SourceContent == "" {
					prepared[i].attach[j].DiscoveryAuth = cloneSpecImportDiscoveryAuth(imp.DiscoveryAuth)
				}
			}
		}
	}
	return prepared, nil
}

// unifiedAppPlanSummaryMap returns Engine's summary map or projects v1 Fused App diff fields when summary is omitted.
func unifiedAppPlanSummaryMap(resp *api.SDKConfigPlanResponse) map[string]any {
	// Prefer Engine's explicit summary map when populated.
	if len(resp.Summary) > 0 {
		return resp.Summary
	}
	summary := make(map[string]any)
	// Include immutable compiled bundle digest when returned by Engine.
	if strings.TrimSpace(resp.BundleDigest) != "" {
		summary["bundle_digest"] = resp.BundleDigest
	}
	// Include exported Fused App function entries when returned by Engine.
	if len(resp.Entries) > 0 {
		summary["entries"] = resp.Entries
	}
	// Include structured planned actions when returned directly by Engine.
	if len(resp.Actions) > 0 {
		summary["actions"] = resp.Actions
	}
	// Include warnings when returned directly by Engine.
	if len(resp.Warnings) > 0 {
		summary["warnings"] = resp.Warnings
	}
	// Include blockers when returned directly by Engine.
	if len(resp.Blockers) > 0 {
		summary["blockers"] = resp.Blockers
	}
	return summary
}

// grantPlanSummaryMap returns Engine's summary map or projects action, changes, approving teams, warnings, and blockers when summary is omitted.
func grantPlanSummaryMap(resp *api.GrantConfigPlanResponse) map[string]any {
	// Prefer Engine's explicit summary object when populated.
	if len(resp.Summary) > 0 {
		return resp.Summary
	}
	summary := make(map[string]any)
	// Include the planned grant mutation action (create, update, noop, stage_widening) when provided by Engine.
	if strings.TrimSpace(resp.Action) != "" {
		summary["action"] = resp.Action
	}
	// Include human-readable planned change lines when returned by Engine.
	if len(resp.Changes) > 0 {
		summary["changes"] = resp.Changes
	}
	// Include owning teams whose approval is required before activation or promotion.
	if len(resp.RequiresApprovalTeams) > 0 {
		summary["requires_approval_teams"] = resp.RequiresApprovalTeams
	}
	// Include structured planned actions when returned directly by Engine.
	if len(resp.Actions) > 0 {
		summary["actions"] = resp.Actions
	}
	// Include warnings when returned directly by Engine.
	if len(resp.Warnings) > 0 {
		summary["warnings"] = resp.Warnings
	}
	// Include blockers when returned directly by Engine.
	if len(resp.Blockers) > 0 {
		summary["blockers"] = resp.Blockers
	}
	return summary
}

// desiredConfigPlanIntent packages config key and raw Fused App JSON for Engine's strict plan envelope.
func desiredConfigPlanIntent(cfg *configfile.ParsedConfig, raw json.RawMessage) api.DesiredConfigPlanIntent {
	return api.DesiredConfigPlanIntent{ConfigKey: cfg.ConfigKey, Config: raw}
}

// newPlanReceipt constructs a timestamped receipt bound to the canonicalized target Engine URL and optional remote revision/hash.
func newPlanReceipt(planID string, planRevision int, configKey, localSourceHash, remoteSourceHash, engineURL string) planReceipt {
	// Omit redundant remote_source_hash when identical to the local file hash.
	if remoteSourceHash == localSourceHash {
		remoteSourceHash = ""
	}
	return planReceipt{
		ConfigKey:        configKey,
		PlanID:           planID,
		PlanRevision:     planRevision,
		SourceHash:       localSourceHash,
		RemoteSourceHash: remoteSourceHash,
		EngineURL:        canonicalEngineURLOrRaw(engineURL),
		CreatedAt:        time.Now().UTC().Format(time.RFC3339),
	}
}

// maybeWritePlanReceipt writes either the caller-specified receipt file or the default .fused/.state receipt path.
func maybeWritePlanReceipt(cfg *configfile.ParsedConfig, receipt planReceipt, opts planOptions, count int) error {
	// An explicit receipt path can only bind one config deterministically.
	if opts.receiptOut != "" {
		if count > 1 {
			return errors.New("--receipt-out can only be used with one config")
		}
		return writePlanReceiptFile(opts.receiptOut, receipt)
	}
	return writePlanReceiptFile(defaultReceiptPath(cfg.ConfigKey), receipt)
}

// printPlanResult renders complete human plan guidance or the equivalent stable structured receipt array.
func printPlanResult(planned []plannedConfig, jsonOut bool, out io.Writer) error {
	// Default direct helper callers to stdout when no explicit writer was provided.
	if out == nil {
		out = os.Stdout
	}
	// Structured output preserves canonical receipt fields for automation.
	if jsonOut {
		return json.NewEncoder(out).Encode(planResultOutputs(planned))
	}
	for _, result := range planned {
		receipt := result.receipt
		fmt.Fprintf(out, "Plan created for %s (Plan ID: %s)\n", receipt.ConfigKey, receipt.PlanID)
		// Summary rendering failures stop before later guidance produces an incomplete review.
		if err := printPlanSummary(out, result.summary); err != nil {
			return err
		}
		printRequiredPermissions(out, result.requiredPermissions)
		printNotificationInbox(out, receipt.ConfigKey, result.notifications)
	}
	return nil
}

// planResultOutputs projects planned configs into the stable JSON receipt array schema.
func planResultOutputs(planned []plannedConfig) []planResultOutput {
	results := make([]planResultOutput, 0, len(planned))
	for _, result := range planned {
		results = append(results, planResultOutput{
			planReceipt:         result.receipt,
			Summary:             result.summary,
			Notifications:       result.notifications,
			RequiredPermissions: result.requiredPermissions,
		})
	}
	return results
}

// printRequiredPermissions lists human-readable permissions required to apply the reviewed plan.
func printRequiredPermissions(out io.Writer, requirements []api.PermissionRequirement) {
	// Omit the section entirely when Engine reported no required permissions.
	if len(requirements) == 0 {
		return
	}
	fmt.Fprintln(out, "Required permissions:")
	for _, requirement := range requirements {
		fmt.Fprintf(out, "- Ability to %s\n", requirement.ProductDescription())
	}
}

// reviewDiffSections defines the canonical keys and display headings for promoted-version review diffs.
var reviewDiffSections = []struct {
	key   string
	label string
}{
	{"public_operations", "Public operations"},
	{"internal_access", "Internal access"},
	{"background_access", "Background access"},
	{"policy", "Policy"},
	{"hidden_from_direct_callers", "Hidden from direct callers"},
	{"removals", "Removals"},
	{"schema_breaks", "Schema breaks"},
	{"version_pins", "Version pins"},
}

// printPlanSummary renders Engine-owned change data (using structured review diff sections when present)
// and treats output failure as a pre-apply stop condition.
func printPlanSummary(out io.Writer, summary map[string]interface{}) error {
	// Render structured promoted-version review sections when Engine returns review diff fields.
	if review := extractReviewDiffMap(summary); len(review) > 0 {
		return printReviewDiffSummary(out, review)
	}
	// An empty Engine summary remains an explicit no-change statement, and writer failure must stop apply before mutation.
	if len(summary) == 0 {
		if _, err := fmt.Fprintln(out, "Plan summary: no changes reported."); err != nil {
			return fmt.Errorf("failed to render plan summary: %w", err)
		}
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// Disable HTML escaping so human-readable plan diffs print "->" cleanly instead of "-\u003e".
	enc.SetEscapeHTML(false)
	enc.SetIndent("  ", "  ")
	// Unsupported local values must fail before a misleading partial summary can authorize apply.
	if err := enc.Encode(summary); err != nil {
		return fmt.Errorf("failed to render plan summary: %w", err)
	}
	// Render Engine's full structured summary so new action details are never silently hidden.
	if _, err := fmt.Fprintf(out, "Plan summary:\n  %s", buf.String()); err != nil {
		return fmt.Errorf("failed to render plan summary: %w", err)
	}
	return nil
}

// extractReviewDiffMap selects structured review diff fields from summary["review"] or top-level summary keys.
func extractReviewDiffMap(summary map[string]interface{}) map[string]interface{} {
	// Prefer nested review object when Engine returns grouped review metadata.
	if nested, ok := summary["review"].(map[string]interface{}); ok && len(nested) > 0 {
		return nested
	}
	found := make(map[string]interface{})
	for _, sec := range reviewDiffSections {
		// Collect recognized top-level review fields when no nested review map exists.
		if val, ok := summary[sec.key]; ok {
			found[sec.key] = val
		}
	}
	return found
}

// printReviewDiffSummary renders promoted-version review sections in deterministic order.
func printReviewDiffSummary(out io.Writer, review map[string]interface{}) error {
	// Abort immediately on broken output streams so partial review diffs cannot authorize apply.
	if _, err := fmt.Fprintln(out, "Review diff:"); err != nil {
		return fmt.Errorf("failed to render plan summary: %w", err)
	}
	for _, sec := range reviewDiffSections {
		val, ok := review[sec.key]
		// Omit absent or nil sections to keep review diffs concise.
		if !ok || val == nil {
			continue
		}
		// Abort before printing section items when the heading cannot be written.
		if _, err := fmt.Fprintf(out, "  %s:\n", sec.label); err != nil {
			return fmt.Errorf("failed to render plan summary: %w", err)
		}
		// Propagate section rendering write errors so truncated review diffs never look complete.
		if err := printReviewSectionValue(out, val); err != nil {
			return fmt.Errorf("failed to render plan summary: %w", err)
		}
	}
	return nil
}

// printReviewSectionValue formats arrays, maps, and scalars cleanly beneath a review diff heading.
func printReviewSectionValue(out io.Writer, val interface{}) error {
	// Render list items as bullets and scalar/object values indented directly under the section label.
	switch typed := val.(type) {
	case []interface{}:
		// Render an explicit empty marker so reviewers can distinguish empty sections from omitted ones.
		if len(typed) == 0 {
			_, err := fmt.Fprintln(out, "    (none)")
			return err
		}
		for _, item := range typed {
			// Stop immediately on broken output writers.
			if _, err := fmt.Fprintf(out, "    - %v\n", formatCompactReviewItem(item)); err != nil {
				return err
			}
		}
		return nil
	default:
		_, err := fmt.Fprintf(out, "    %v\n", formatCompactReviewItem(typed))
		return err
	}
}

// formatCompactReviewItem renders structured items as compact JSON while formatting plain strings and internal_access rows cleanly.
func formatCompactReviewItem(item interface{}) string {
	// Plain strings avoid redundant JSON quoting in human-readable review output.
	if s, ok := item.(string); ok {
		return s
	}
	// Engine internal_access rows read better as "+ entry → ops" arrows matching the documented review layout.
	if row, ok := item.(map[string]interface{}); ok {
		// Delegate recognized entry-access rows before falling back to compact JSON.
		if rendered, ok := formatEntryAccessReviewItem(row); ok {
			return rendered
		}
	}
	data, err := json.Marshal(item)
	// Fall back to Go formatting if an unexpected value cannot be marshaled.
	if err != nil {
		return fmt.Sprintf("%v", item)
	}
	return string(data)
}

// formatEntryAccessReviewItem renders one Engine planEntryAccess row (entry_id + change with added/removed
// operation and app-export lists) as a compact arrow line; ok=false leaves other shapes to JSON rendering.
func formatEntryAccessReviewItem(row map[string]interface{}) (string, bool) {
	entryID, hasEntry := row["entry_id"].(string)
	change, hasChange := row["change"].(string)
	// Only rows carrying both identity and change kind are entry-access rows; anything else stays JSON.
	if !hasEntry || !hasChange || entryID == "" {
		return "", false
	}
	prefix := map[string]string{"added": "+", "removed": "-", "changed": "~"}[change]
	// Unknown change kinds keep their literal name so new Engine values are never silently mislabeled.
	if prefix == "" {
		prefix = change
	}
	var targets []string
	for _, spec := range []struct {
		key  string
		sign string
		kind string
	}{{"added_ops", "+", ""}, {"removed_ops", "-", ""}, {"added_apps", "+", "app:"}, {"removed_apps", "-", "app:"}} {
		values, _ := row[spec.key].([]interface{})
		for _, value := range values {
			name := fmt.Sprintf("%s%v", spec.kind, value)
			// Only changed rows mix additions and removals, so per-target signs are needed only there.
			if change == "changed" {
				name = spec.sign + name
			}
			targets = append(targets, name)
		}
	}
	// Entries without provider or app access (pure functions, removed entries) render as the bare entry.
	if len(targets) == 0 {
		return fmt.Sprintf("%s %s", prefix, entryID), true
	}
	return fmt.Sprintf("%s %s → %s", prefix, entryID, strings.Join(targets, ", ")), true
}

// printNotificationInbox renders the Engine-filtered workspace notification set to the caller's selected output stream.
func printNotificationInbox(out io.Writer, configKey string, inbox api.NotificationInbox) {
	// An empty inbox should not add a heading to otherwise concise plan output.
	if len(inbox.Items) == 0 && len(inbox.Warnings) == 0 {
		return
	}
	fmt.Fprintf(out, "Workspace notifications for %s\n", configKey)
	for _, item := range inbox.Items {
		target := notificationTarget(item)
		// Targeted notifications identify the exact affected config or service version instead of a generic event type.
		if target != "" {
			fmt.Fprintf(out, "- %s %s %s: %s\n", item.Severity, item.Source, target, item.Message)
			continue
		}
		fmt.Fprintf(out, "- %s %s %s: %s\n", item.Severity, item.Source, item.Type, item.Message)
	}
	for _, warning := range inbox.Warnings {
		fmt.Fprintf(out, "- warning: %s\n", warning)
	}
}

// notificationTarget selects the most specific affected identifier on a notification item.
func notificationTarget(item api.NotificationItem) string {
	// Prefer exact config key, then service@version, then service ID, falling back to event type.
	if item.ConfigKey != "" {
		return item.ConfigKey
	}
	if item.Version != "" && item.ServiceID != "" {
		return item.ServiceID + "@" + item.Version
	}
	if item.ServiceID != "" {
		return item.ServiceID
	}
	return item.Type
}

// runConfigApply loads, validates, prepares receipts, and commits reviewed v1 workspace, service, Fused App, or Grant plans.
func runConfigApply(opts applyOptions) error {
	run, err := loadConfigRunForScope(opts.scope, opts.targetFile)
	// Reject invalid local config files before reading receipts or calling Engine.
	if err != nil {
		return err
	}
	configs := filteredConfigs(run.Configs, opts.filter)
	// Reject empty config sets or ambiguous multi-config receipt flags locally.
	if err := validateApplyOptions(opts, len(configs)); err != nil {
		return err
	}
	// Show resolved local paths during human apply runs.
	if !opts.jsonOut {
		printResolvedConfigPaths(opts.output, run, configs)
	}
	client, err := getAPIClient()
	// Apply requires valid control-plane authentication.
	if err != nil {
		return err
	}
	return applyConfigs(client, configs, opts)
}

// validateApplyOptions rejects empty target sets and ambiguous single-config flags on multi-config runs.
func validateApplyOptions(opts applyOptions, configCount int) error {
	// Never silently succeed when zero configs match the filter.
	if configCount == 0 {
		return fmt.Errorf("no %s configs found", scopeDisplayLabel(opts.scope, opts.filter))
	}
	// Explicit plan IDs cannot safely apply across multiple distinct configs.
	if opts.planID != "" && configCount != 1 {
		return errors.New("--plan-id can only be used with one config")
	}
	// Explicit receipt paths cannot safely apply across multiple distinct configs.
	if opts.receiptPath != "" && configCount != 1 {
		return errors.New("--receipt can only be used with one config")
	}
	return nil
}

// applyConfigs dispatches prepared receipts by kind without replaying a failed mutation.
func applyConfigs(client *api.Client, configs []*configfile.ParsedConfig, opts applyOptions) error {
	prepared, err := prepareConfigApplies(configs, opts, client.BaseURL)
	// Fail before any remote mutation if any receipt or local env binding fails validation.
	if err != nil {
		return err
	}
	// Structured JSON output is supported for Fused App and Grant applies.
	if opts.jsonOut {
		// Dispatch grant-only structured apply separately from Fused App structured apply.
		if opts.filter == filterGrant {
			return applyGrantConfigsJSON(client, prepared, opts)
		}
		return applyUnifiedAppConfigsJSON(client, prepared, opts)
	}
	for _, item := range prepared {
		// Stop immediately on failure and never auto-replay uncertain mutations.
		if err := applyPreparedConfig(opts.auditCtx, client, item, opts.output); err != nil {
			return err
		}
		recordAppliedChange(opts.auditCtx, opts.auditAction, string(item.config.Kind))
	}
	return nil
}

// prepareConfigApplies verifies every receipt and workspace payload before any apply mutation starts.
func prepareConfigApplies(configs []*configfile.ParsedConfig, opts applyOptions, engineURL string) ([]preparedConfigApply, error) {
	prepared := make([]preparedConfigApply, 0, len(configs))
	for _, cfg := range configs {
		item, err := prepareConfigApply(cfg, opts, engineURL)
		// All-or-nothing local preflight prevents half-prepared batch runs from mutating Engine.
		if err != nil {
			return nil, err
		}
		prepared = append(prepared, item)
	}
	return prepared, nil
}

// prepareConfigApply verifies one plan receipt and resolves apply-only workspace env material when needed.
func prepareConfigApply(cfg *configfile.ParsedConfig, opts applyOptions, engineURL string) (preparedConfigApply, error) {
	receipt, err := receiptForApply(cfg, opts, engineURL)
	// Missing, stale, or cross-workspace receipts must stop apply locally.
	if err != nil {
		return preparedConfigApply{}, err
	}
	item := preparedConfigApply{config: cfg, receipt: receipt}
	// Only workspace configs resolve out-of-band profile bindings and generic bucket secret refs.
	if cfg.Kind != configfile.KindWorkspace {
		return item, nil
	}
	payload, err := prepareWorkspaceApplyPayload(cfg)
	// Missing local env variables must fail before Engine receives an apply call.
	if err != nil {
		return preparedConfigApply{}, err
	}
	// Reject deferred receipts that lack planned spec imports before starting any remote mutation.
	if receipt.DeferredWorkspacePlan && len(receipt.ServiceImports) == 0 {
		return preparedConfigApply{}, errors.New("deferred workspace plan receipt is missing planned service imports; run plan again")
	}
	// Re-hash local spec files against the receipt before any apply mutation starts so spec drift fails closed locally.
	if len(receipt.ServiceImports) > 0 {
		preparedImports, importErr := verifyPlannedServiceImportsWithDiscovery(cfg.ServiceSources, receipt.ServiceImports, opts.discovery)
		// Abort apply preflight on any local spec edit or service source mismatch.
		if importErr != nil {
			return preparedConfigApply{}, importErr
		}
		payload.serviceImports = preparedImports
	}
	item.workspacePayload = payload
	return item, nil
}

// prepareWorkspaceApplyPayload resolves profile bindings and generic bucket secrets outside YAML.
func prepareWorkspaceApplyPayload(cfg *configfile.ParsedConfig) (*workspaceApplyPayload, error) {
	profileMaterials, err := workspaceProfileMaterials(cfg)
	// Binding resolution must complete before any apply request is sent.
	if err != nil {
		return nil, err
	}
	bucketSecretMaterials, err := cfg.WorkspaceBucketSecretMaterials()
	// Generic bucket secrets share the same all-or-nothing local preparation boundary.
	if err != nil {
		return nil, err
	}
	return &workspaceApplyPayload{
		profileMaterials:      profileMaterials,
		bucketSecretMaterials: bucketSecretMaterials,
	}, nil
}

// printResolvedConfigPaths prints each local desired-state file path included in the current run.
func printResolvedConfigPaths(out io.Writer, run *configfile.Run, configs []*configfile.ParsedConfig) {
	// Default direct helper invocations to stdout when no custom writer was supplied.
	if out == nil {
		out = os.Stdout
	}
	// Print every underlying source path for multi-file merged service runs so authors see each file included.
	if run != nil && len(run.SourcePaths) > 0 && len(configs) == 1 && configs[0].Kind == configfile.KindWorkspace {
		for _, path := range run.SourcePaths {
			// Skip blank entries defensively.
			if path == "" {
				continue
			}
			fmt.Fprintf(out, "Using config: %s\n", path)
		}
		return
	}
	for _, cfg := range configs {
		// Skip synthetic in-memory configs with no filesystem path.
		if cfg.Path == "" {
			continue
		}
		fmt.Fprintf(out, "Using config: %s\n", cfg.Path)
	}
}

// receiptForApply resolves and validates the plan receipt matching one local config and active Engine URL.
func receiptForApply(cfg *configfile.ParsedConfig, opts applyOptions, engineURL string) (planReceipt, error) {
	// Explicit --plan-id synthesizes a receipt directly from the active config hash and Engine target.
	if opts.planID != "" {
		return planReceipt{
			ConfigKey:  cfg.ConfigKey,
			PlanID:     opts.planID,
			SourceHash: cfg.SourceHash,
			EngineURL:  canonicalEngineURLOrRaw(engineURL),
		}, nil
	}
	path := opts.receiptPath
	// Use the deterministic .fused/.state receipt path when --receipt is omitted.
	if path == "" {
		path = defaultReceiptPath(cfg.ConfigKey)
	}
	receipt, err := readPlanReceiptFile(path)
	// Missing or corrupted receipt files stop apply before contacting Engine.
	if err != nil {
		return receipt, err
	}
	// Prevent applying one resource's receipt to a different config identity.
	if receipt.ConfigKey != cfg.ConfigKey {
		return receipt, fmt.Errorf("receipt config_key %q does not match %q", receipt.ConfigKey, cfg.ConfigKey)
	}
	// Prevent applying a stale plan after local desired state has changed.
	if receipt.SourceHash != cfg.SourceHash {
		return receipt, fmt.Errorf("config changed since plan was created for %s", cfg.ConfigKey)
	}
	// Prevent replaying a plan receipt created against a different Engine workspace.
	if err := validateReceiptEngineURL(receipt.EngineURL, engineURL); err != nil {
		return receipt, fmt.Errorf("receipt target invalid for %s: %w", cfg.ConfigKey, err)
	}
	return receipt, nil
}

// canonicalEngineURLOrRaw returns a normalized http(s) Engine URL or falls back to trimmed raw text.
func canonicalEngineURLOrRaw(raw string) string {
	canonical, err := canonicalEngineURL(raw)
	// Preserve trimmed input when callers supply a synthetic non-HTTP URL in tests.
	if err != nil {
		return strings.TrimSpace(raw)
	}
	return canonical
}

// canonicalEngineURL normalizes workspace addresses before comparing a receipt with the selected target.
func canonicalEngineURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	// Malformed targets cannot participate in receipt identity checks.
	if err != nil {
		return "", fmt.Errorf("invalid Fused URL %q: %w", raw, err)
	}
	// Relative URLs cannot identify a deployment independently of the caller.
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid Fused URL %q: absolute http(s) URL required", raw)
	}
	// Receipt targets must use a supported HTTP transport.
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("invalid Fused URL %q: http(s) URL required", raw)
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = strings.TrimRight(parsed.RawPath, "/")
	parsed.Fragment = ""
	return parsed.String(), nil
}

// validateReceiptEngineURL prevents applying a reviewed receipt to a different workspace.
func validateReceiptEngineURL(receiptURL, engineURL string) error {
	// An unbound receipt must be replanned before any remote mutation.
	if strings.TrimSpace(receiptURL) == "" {
		return errors.New("receipt has no engine_url; run plan again against the intended Fused workspace")
	}
	receiptTarget, err := canonicalEngineURL(receiptURL)
	// Reject malformed persisted receipt URLs fail-closed.
	if err != nil {
		return err
	}
	activeTarget, err := canonicalEngineURL(engineURL)
	// Reject malformed active Engine URLs fail-closed.
	if err != nil {
		return err
	}
	// A reviewed plan cannot be applied to another workspace.
	if receiptTarget != activeTarget {
		return fmt.Errorf("receipt targets %s, active Fused URL is %s; run plan again", receiptTarget, activeTarget)
	}
	return nil
}

// applyPreparedConfig commits one verified workspace, Fused App, or Grant plan receipt.
func applyPreparedConfig(ctx context.Context, client *api.Client, item preparedConfigApply, out io.Writer) error {
	cfg, receipt := item.config, item.receipt
	// Route strictly to the three supported v1 declarative config kinds.
	switch cfg.Kind {
	case configfile.KindWorkspace:
		return applyWorkspaceConfig(client, cfg, receipt, item.workspacePayload, out)
	case configfile.KindUnifiedApp:
		return applyPreparedExecution(client, cfg, receipt)
	case configfile.KindGrant:
		return applyPreparedGrant(ctx, client, cfg, receipt, out)
	default:
		return fmt.Errorf("unsupported config kind %q", cfg.Kind)
	}
}

// grantApplyOutput reports structured grant apply results for `grant apply --json`.
type grantApplyOutput struct {
	ConfigKey       string                  `json:"config_key"`
	PlanID          string                  `json:"plan_id"`
	Status          string                  `json:"status"`
	Staged          bool                    `json:"staged,omitempty"`
	PendingApproval bool                    `json:"pending_approval,omitempty"`
	Grant           *api.ExecutionGrant     `json:"grant,omitempty"`
	ChangeRequest   *api.GrantChangeRequest `json:"change_request,omitempty"`
}

// applyGrantVersion commits one planned Execution Grant and preserves both immediate apply and staged widening responses.
func applyGrantVersion(ctx context.Context, client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt) (grantApplyOutput, error) {
	resp, err := client.ApplyGrantConfig(ctx, api.GrantConfigApplyRequest{
		PlanID:       receipt.PlanID,
		PlanRevision: receipt.effectivePlanRevision(),
		SourceHash:   receipt.effectiveRemoteSourceHash(),
	})
	// Propagate apply rejections without retrying an uncertain mutation.
	if err != nil {
		return grantApplyOutput{}, fmt.Errorf("failed to apply Grant %s: %w", cfg.Grant.Name, err)
	}
	planID := resp.PlanID
	// Engine's /grant-config/apply omits plan_id, so preserve the applied receipt's PlanID in structured output.
	if planID == "" {
		planID = receipt.PlanID
	}
	return grantApplyOutput{
		ConfigKey:       cfg.ConfigKey,
		PlanID:          planID,
		Status:          resp.Status,
		Staged:          resp.Staged,
		PendingApproval: resp.PendingApproval,
		Grant:           resp.Grant,
		ChangeRequest:   resp.ChangeRequest,
	}, nil
}

// applyPreparedGrant prints human confirmation or staged team-approval guidance after committing a Grant plan.
func applyPreparedGrant(ctx context.Context, client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt, out io.Writer) error {
	result, err := applyGrantVersion(ctx, client, cfg, receipt)
	// Abort before printing confirmation when Engine rejected the apply.
	if err != nil {
		return err
	}
	// Default direct helper invocations to stdout when no custom writer was supplied.
	if out == nil {
		out = os.Stdout
	}
	// Surface zero-downtime staged widening approval guidance clearly on HTTP 202 / pending_approval.
	if result.PendingApproval {
		fmt.Fprintf(out, "Grant %s staged for team approval (status: %s).\n", cfg.Grant.Name, result.Status)
		// Print change request ID and exact approval command when Engine supplied a staged change request.
		if result.ChangeRequest != nil {
			fmt.Fprintf(out, "  Change request ID: %s\n", result.ChangeRequest.ID)
			fmt.Fprintf(out, "  Approve with 'fused-cli grant approve %s --change-request %s'.\n", cfg.Grant.Name, result.ChangeRequest.ID)
		} else {
			fmt.Fprintf(out, "  Inspect pending gates with 'fused-cli grant show %s --approvals'.\n", cfg.Grant.Name)
		}
		return nil
	}
	fmt.Fprintf(out, "Applied Execution Grant %s (status: %s).\n", cfg.Grant.Name, result.Status)
	// Print durable Grant identity and revision when returned by Engine.
	if result.Grant != nil {
		fmt.Fprintf(out, "  Grant ID: %s\n  Revision: %d\n", result.Grant.ID, result.Grant.GrantRev)
	}
	fmt.Fprintf(out, "  Mint a short-lived runtime JWT with 'fused-cli grant mint %s'.\n", cfg.Grant.Name)
	return nil
}

// applyGrantConfigsJSON emits a structured deployment receipt array for `grant apply --json`.
func applyGrantConfigsJSON(client *api.Client, prepared []preparedConfigApply, opts applyOptions) error {
	results := make([]grantApplyOutput, 0, len(prepared))
	for _, item := range prepared {
		// Reject mixed config kinds rather than emitting mismatched JSON schemas.
		if item.config.Kind != configfile.KindGrant {
			return fmt.Errorf("structured grant apply requires only grant configs")
		}
		result, err := applyGrantVersion(opts.auditCtx, client, item.config, item.receipt)
		// Abort immediately on failed apply so prior audit events reflect only confirmed mutations.
		if err != nil {
			return err
		}
		results = append(results, result)
		recordAppliedChange(opts.auditCtx, opts.auditAction, string(item.config.Kind))
	}
	output := opts.output
	// Default direct helper invocations to stdout when no custom writer was supplied.
	if output == nil {
		output = os.Stdout
	}
	return json.NewEncoder(output).Encode(results)
}

// applyWorkspaceConfig commits any planned spec imports, refreshes deferred or post-import workspace plans,
// sends apply-only materials out of band, prints concise phase progress, and distinguishes partial receipts from completed applies.
func applyWorkspaceConfig(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt, payload *workspaceApplyPayload, out io.Writer) error {
	// Default direct helper invocations to stdout when no custom writer was supplied.
	if out == nil {
		out = os.Stdout
	}
	// A missing prepared payload is a local invariant failure, so it must not be
	// presented as an Engine rejection with remote recovery metadata.
	if payload == nil {
		return errors.New("workspace apply payload was not prepared")
	}
	// Reject deferred receipts that carry no planned service imports to commit.
	if receipt.DeferredWorkspacePlan && len(receipt.ServiceImports) == 0 {
		return errors.New("deferred workspace plan receipt is missing planned service imports; run plan again")
	}

	appliedAnyImport := false
	// Verify and commit planned Registry spec imports before applying workspace policy referencing those services.
	if len(receipt.ServiceImports) > 0 {
		preparedImports := payload.serviceImports
		// Re-verify spec hashes when applyWorkspaceConfig is invoked directly without prepareConfigApply preflight.
		if len(preparedImports) != len(receipt.ServiceImports) {
			var verifyErr error
			preparedImports, verifyErr = verifyPlannedServiceImports(cfg.ServiceSources, receipt.ServiceImports)
			// Stop before sending any import apply request if local spec contents drifted since plan.
			if verifyErr != nil {
				return verifyErr
			}
		}
		for i, imp := range receipt.ServiceImports {
			serviceLabel := safeWorkspaceRecoveryValue(plannedImportLabel(imp))
			targetVersion := strings.TrimSpace(imp.TargetVersion)
			// Commit primary spec changes only when Registry's import plan carried mutations.
			if imp.ShouldApply {
				// Announce the primary spec import before calling Registry so multi-second specs never look hung.
				if targetVersion != "" {
					fmt.Fprintf(out, "Importing service spec %s (%s)...\n", serviceLabel, safeWorkspaceRecoveryValue(targetVersion))
				} else {
					fmt.Fprintf(out, "Importing service spec %s...\n", serviceLabel)
				}
				applyResp, err := client.ApplySpecImport(imp.PlanID, imp.ReviewHash)
				// Abort immediately on spec import commit failure so workspace policy never targets missing services.
				if err != nil {
					return fmt.Errorf("failed to apply service spec import %s: %w", imp.Name, err)
				}
				appliedAnyImport = true
				// Prefer Registry's exact committed version over the planned target version when attaching surfaces.
				if applyResp != nil && strings.TrimSpace(applyResp.Version) != "" {
					targetVersion = strings.TrimSpace(applyResp.Version)
				}
				// Confirm completion of the committed service version immediately before any attachment or replan phase.
				if targetVersion != "" {
					fmt.Fprintf(out, "Imported service %s@%s.\n", serviceLabel, safeWorkspaceRecoveryValue(targetVersion))
				} else {
					fmt.Fprintf(out, "Imported service %s.\n", serviceLabel)
				}
			}
			// Attach any declared A2A/MCP surfaces onto the exact committed or existing primary target version.
			if imp.HasAttachments {
				fmt.Fprintf(out, "Attaching surfaces to %s...\n", serviceLabel)
				attached, err := submitServiceSourceAttachments(client, preparedImports[i], &api.SpecImportPlanResponse{
					TargetVersion: targetVersion,
				})
				// Surface attachment failures immediately without proceeding to workspace policy apply.
				if err != nil {
					return fmt.Errorf("failed to apply service spec attachments for %s: %w", imp.Name, err)
				}
				// Mark import mutation when any attachment actually changed Registry state.
				if len(attached) > 0 {
					appliedAnyImport = true
				}
			}
		}
	}

	planID := receipt.PlanID
	sourceHash := receipt.SourceHash
	// Re-plan workspace policy whenever planning was deferred for a brand-new service/version or an import mutated Registry.
	if receipt.DeferredWorkspacePlan || appliedAnyImport {
		fmt.Fprintln(out, "Planning workspace changes after service import...")
		raw, err := json.Marshal(cfg.Workspace)
		// Reject workspace serialization errors before calling Engine's plan endpoint.
		if err != nil {
			return fmt.Errorf("failed to encode workspace %s: %w", cfg.ConfigKey, err)
		}
		// Prefer the active parsed config hash when available so plan and apply share identical source hashes.
		if strings.TrimSpace(cfg.SourceHash) != "" {
			sourceHash = cfg.SourceHash
		}
		wsPlan, err := client.PlanWorkspaceConfig(sourceHash, cfg.ConfigKey, raw)
		// Abort apply if Engine rejects workspace policy against the newly committed Registry services.
		if err != nil {
			return fmt.Errorf("failed to plan workspace %s after spec import: %w", cfg.ConfigKey, err)
		}
		planID = wsPlan.PlanID
	}

	// Print the workspace apply transition when spec imports ran so multi-phase progress stays continuous.
	if len(receipt.ServiceImports) > 0 {
		fmt.Fprintln(out, "Applying workspace configuration...")
	}
	resp, err := client.ApplyWorkspaceConfig(
		planID,
		sourceHash,
		payload.profileMaterials,
		payload.bucketSecretMaterials,
	)
	// Engine errors remain authoritative because CLI no longer owns workspace credential recovery.
	if err != nil {
		return fmt.Errorf("failed to apply workspace %s: %w", cfg.ConfigKey, err)
	}
	// The Engine owns per-service completion; a decoded HTTP result is not itself proof of full success.
	if resp.Status == "partially_applied" {
		// Local rollbacks can resume with the current receipt unless the Registry step needs intervention.
		recovery := "rerun service apply with the same receipt to resume"
		for _, service := range resp.Services {
			fmt.Fprintf(out, "  %s: %s", safeWorkspaceRecoveryValue(service.Key), safeWorkspaceOutcomeToken(service.Status, "unknown"))
			// Recovery codes distinguish a retryable local failure from an uncertain external write.
			if service.ErrorCode != "" {
				fmt.Fprintf(out, " (%s)", safeWorkspaceOutcomeToken(service.ErrorCode, "unknown"))
			}
			fmt.Fprintln(out)
			// A rejected visibility change can be replanned, while an ambiguous dispatch needs verification first.
			if service.Key == "registry" && service.Status == "failed" && service.ErrorCode == "visibility_rejected" {
				recovery = "correct the Registry rejection and run service plan again"
			} else if service.Key == "registry" && service.Status == "running" {
				// Old Engines also report this state, so avoid promising an automatic retry.
				recovery = "verify the reviewed Registry changes before resuming with the same receipt"
			}
		}
		// Display bounded machine fields only, never upstream error prose or a response body.
		if failure := resp.Error; failure != nil && failure.Phase != "" {
			phase, reason, requestID := failure.DiagnosticTokens()
			fmt.Fprintf(out, "  Registry action %s failed (%s)\n", safeWorkspaceOutcomeToken(phase, "unknown"), safeWorkspaceOutcomeToken(reason, "unknown"))
			// Link the partial response to its audit entry when the Engine supplies a safe identifier.
			if requestID != "" {
				fmt.Fprintf(out, "  Request %s\n", requestID)
			}
			// UUIDs identify the exact reviewed service even in a large batch.
			if failure.Details.ServiceID != "" {
				fmt.Fprintf(out, "  Service %s\n", safeWorkspaceServiceID(failure.Details.ServiceID))
			}
			// A version-specific failure has its own immutable identity.
			if failure.Details.ServiceVersionID != "" {
				fmt.Fprintf(out, "  Version %s\n", safeWorkspaceServiceID(failure.Details.ServiceVersionID))
			}
		}
		return fmt.Errorf("workspace partially applied (plan %s). %s", planID, recovery)
	}
	// Unknown success shapes must not be mistaken for a completed plan.
	if resp.Status != "applied" {
		return fmt.Errorf("workspace apply returned unconfirmed status %q", safeWorkspaceOutcomeToken(resp.Status, "unknown"))
	}
	fmt.Fprintf(out, "Successfully applied workspace config\n")
	printAppliedWebhooks(out, client.BaseURL, resp.Webhooks)
	return nil
}

// workspaceProfileMaterials carries dynamic binding values separately from
// workspace YAML because profiles are service-scoped policy rather than credentials.
func workspaceProfileMaterials(cfg *configfile.ParsedConfig) (map[string]api.ConnectMaterial, error) {
	materials, err := cfg.WorkspaceProfileMaterials()
	// Propagate missing local env reference errors before apply starts.
	if err != nil {
		return nil, err
	}
	out := make(map[string]api.ConnectMaterial, len(materials))
	for key, material := range materials {
		out[key] = api.ConnectMaterial{BindingValues: material.BindingValues}
	}
	return out, nil
}

// printAppliedWebhooks prints webhook ingress URLs returned by Engine after a workspace apply.
func printAppliedWebhooks(out io.Writer, baseURL string, webhooks []api.AppliedWebhookConfig) {
	// Default direct helper invocations to stdout when no custom writer was supplied.
	if out == nil {
		out = os.Stdout
	}
	for _, w := range webhooks {
		fmt.Fprintf(out, "  webhook %q -> %s\n", w.Label, appliedWebhookURL(baseURL, w))
	}
}

// appliedWebhookURL constructs the callback display URL for one applied webhook entry.
func appliedWebhookURL(baseURL string, w api.AppliedWebhookConfig) string {
	return webhookRegistrationURL(baseURL, w.Label, w.ServiceKey, w.Slug)
}

// defaultWebhookName is the reserved label whose registration uses the predictable /webhook/svc/{service} route.
const defaultWebhookName = "default"

// webhookRegistrationURL reconstructs the full display URL from the opaque slug and label.
func webhookRegistrationURL(baseURL, label, service, slug string) string {
	// The reserved default label maps to /webhook/svc/{service}; named labels include their opaque slug.
	if label == defaultWebhookName {
		return strings.TrimRight(baseURL, "/") + "/webhook/svc/" + service
	}
	return strings.TrimRight(baseURL, "/") + "/webhook/" + slug + "-" + service
}

// filteredConfigs selects only configs matching filter, or all configs when filter is empty.
func filteredConfigs(configs []*configfile.ParsedConfig, filter configKindFilter) []*configfile.ParsedConfig {
	var out []*configfile.ParsedConfig
	for _, cfg := range configs {
		// Admit either unfiltered runs or exact kind matches.
		if filter == "" || string(cfg.Kind) == string(filter) {
			out = append(out, cfg)
		}
	}
	return out
}

// configFilterName returns a human-readable resource label for empty-filter diagnostics.
func configFilterName(filter configKindFilter) string {
	// Report generic "fused" when no specific kind filter was active.
	if filter == "" {
		return "fused"
	}
	return string(filter)
}

// defaultReceiptPath maps a config key to its deterministic .fused/.state receipt path.
func defaultReceiptPath(configKey string) string {
	name := strings.ReplaceAll(configKey, ":", ".")
	return filepath.Join(".fused", ".state", name+".plan.json")
}

// writePlanReceiptFile atomically publishes the canonical plan receipt JSON bytes.
func writePlanReceiptFile(path string, receipt planReceipt) error {
	data, err := marshalPlanReceipt(receipt)
	// Do not write to disk if receipt marshaling fails.
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0644, validateJSONContent)
}

// marshalPlanReceipt produces deterministic indented JSON for receipt files.
func marshalPlanReceipt(receipt planReceipt) ([]byte, error) {
	data, err := json.MarshalIndent(receipt, "", "  ")
	// Serialization failure must occur before any receipt path is changed.
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// readPlanReceiptFile loads a saved receipt so apply can verify the reviewed source and Engine.
func readPlanReceiptFile(path string) (planReceipt, error) {
	var receipt planReceipt
	data, err := os.ReadFile(path)
	// Missing or unreadable receipts cannot authorize an Engine apply.
	if err != nil {
		return receipt, fmt.Errorf("failed to read plan receipt %s: %w", path, err)
	}
	// Reject malformed JSON receipts fail-closed.
	if err := json.Unmarshal(data, &receipt); err != nil {
		return receipt, fmt.Errorf("failed to parse plan receipt %s: %w", path, err)
	}
	return receipt, nil
}

// validateSDKInvokeEngineURL rejects authority credentials and request-specific URL components on runtime calls.
func validateSDKInvokeEngineURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	// Execution targets must not carry credentials or ambiguous URL suffixes.
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", errors.New("Fused URL must be an absolute http or https URL without credentials, query, or fragment")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = strings.TrimRight(parsed.RawPath, "/")
	return strings.TrimRight(parsed.String(), "/"), nil
}

// optionalTokenTimeDisplay formats an optional token timestamp or returns "never" when unset.
func optionalTokenTimeDisplay(value *time.Time) string {
	// A missing usage timestamp means the credential has never executed an operation.
	if value == nil {
		return "never"
	}
	return value.Format(time.RFC3339)
}
