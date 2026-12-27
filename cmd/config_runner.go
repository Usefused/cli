package cmd

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"gopkg.in/yaml.v3"
)

type planReceipt struct {
	ConfigKey  string `json:"config_key"`
	PlanID     string `json:"plan_id"`
	SourceHash string `json:"source_hash"`
	EngineURL  string `json:"engine_url,omitempty"`
	CreatedAt  string `json:"created_at,omitempty"`
	// NoToken carries init's --no-token intent through to apply (and survives
	// a --no-apply receipt file, so a later `fused-cli apply` still honors
	// it): Engine must not auto-issue this app family's first execution
	// token, because the caller intends to mint their own separately via
	// `fused-cli app token generate`.
	NoToken bool `json:"no_token,omitempty"`
	// OwnerTeam preserves the reviewed owning team slug for stateless service(...) receipts across plan -> apply.
	OwnerTeam string `json:"owner_team,omitempty"`
	// Noop records that an immutable (service_ref, version, source_hash) was already published at plan time.
	Noop bool `json:"noop,omitempty"`
}

type plannedConfig struct {
	receipt          planReceipt
	displayConfigKey string
	summary          map[string]interface{}
	// diff holds Engine's top-level v2 review diff when it is returned outside summary.
	diff                map[string]interface{}
	denied              bool
	denials             []api.PlanDenial
	notifications       api.NotificationInbox
	credentialReadiness *api.CredentialReadiness
	requiredPermissions []api.PermissionRequirement
}

type planResultOutput struct {
	planReceipt
	Summary map[string]interface{} `json:"summary"`
	// Diff exposes Engine's top-level v2 review diff to structured --json plan consumers.
	Diff                map[string]interface{}      `json:"diff,omitempty"`
	Denied              bool                        `json:"denied,omitempty"`
	Denials             []api.PlanDenial            `json:"denials,omitempty"`
	Notifications       api.NotificationInbox       `json:"notifications,omitempty"`
	CredentialReadiness *api.CredentialReadiness    `json:"credential_readiness,omitempty"`
	RequiredPermissions []api.PermissionRequirement `json:"required_permissions"`
}

type configKindFilter string

const (
	filterAll              configKindFilter = ""
	filterSDK              configKindFilter = "sdk"
	filterUnified          configKindFilter = "unified_app"
	filterPublishedService configKindFilter = "published_service"
	filterMCP              configKindFilter = "mcp"
	filterWorkspace        configKindFilter = "workspace"
	filterWebhook          configKindFilter = "webhook"
)

type planOptions struct {
	filter            configKindFilter
	jsonOut           bool
	receiptOut        string
	ownerTeamSlug     string
	interactive       bool
	reviewCredentials bool
	output            io.Writer
	auditCtx          context.Context
	auditAction       string
}

type applyOptions struct {
	filter      configKindFilter
	download    bool
	jsonOut     bool
	planID      string
	receiptPath string
	output      io.Writer
	auditCtx    context.Context
	auditAction string
}

type sdkApplyOutput struct {
	ConfigKey        string                 `json:"config_key"`
	PlanID           string                 `json:"plan_id"`
	Status           string                 `json:"status"`
	SDKID            string                 `json:"sdk_id"`
	VersionID        string                 `json:"version_id"`
	ExecutionToken   string                 `json:"execution_token,omitempty"`
	HostedMCP        bool                   `json:"hosted_mcp,omitempty"`
	MCPTransportURLs *api.MCPTransportURLs  `json:"mcp_transport_urls,omitempty"`
	Generation       sdkApplyStageOutput    `json:"generation"`
	Download         sdkApplyDownloadOutput `json:"download"`
	SDKArtifacts     []api.AppSDKArtifact   `json:"sdk_artifacts,omitempty"`
}

type sdkApplyStageOutput struct {
	Status string `json:"status"`
	JobID  string `json:"job_id,omitempty"`
}

type sdkApplyDownloadOutput struct {
	Status string `json:"status"`
	Path   string `json:"path,omitempty"`
}

type sdkApplyStageError struct {
	Stage          string
	ResourceLabel  string
	SDKName        string
	SDKID          string
	VersionID      string
	JobID          string
	ExecutionToken string
	Err            error
}

const (
	// Polling uses short Engine-owned reads while leaving ample time for durable background generation.
	sdkGenerationPollInterval = time.Second
	sdkGenerationWaitTimeout  = 10 * time.Minute
)

// sdkApplyOutcomeUnknownError prevents a lost SDK/API apply response from being presented as a safely retryable dependency failure.
type sdkApplyOutcomeUnknownError struct {
	cause     error
	planID    string
	configKey string
	sdkName   string
	version   string
	resource  string
}

// Error explains the ambiguous mutation boundary and directs the operator to an exact read-only target.
func (err *sdkApplyOutcomeUnknownError) Error() string {
	label := normalizedSDKResourceLabel(err.resource)
	return fmt.Sprintf(
		"%s apply outcome is unknown for plan %s and target %s; the response did not prove whether the version committed. Do not retry this apply until inspecting state with `%s`.",
		label, safeWorkspaceOutcomeToken(err.planID, "unavailable"), safeSDKApplyRecoveryTarget(err.sdkName, err.version), err.recoveryCommand(),
	)
}

// Unwrap retains the transport or HTTP cause for logs without changing the non-retryable command contract.
func (err *sdkApplyOutcomeUnknownError) Unwrap() error {
	return err.cause
}

// recoveryCommand builds one inert shared-lifecycle state-inspection command for the immutable candidate version.
func (err *sdkApplyOutcomeUnknownError) recoveryCommand() string {
	return "fused-cli app show " + shellQuoteWorkspaceServiceArg(safeSDKApplyRecoveryTarget(err.sdkName, err.version))
}

// jsonDetails preserves the reviewed plan and local config identity needed to correlate an ambiguous apply.
func (err *sdkApplyOutcomeUnknownError) jsonDetails() map[string]any {
	return map[string]any{
		"plan_id": err.planID, "config_key": err.configKey,
		"sdk": err.sdkName, "version": err.version,
	}
}

var safeSDKApplyRecoveryPartPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// safeSDKApplyRecoveryTarget admits only app identity characters that cannot alter a copied shell command or target split.
func safeSDKApplyRecoveryTarget(name, version string) string {
	// Both identity parts must remain exact and unambiguous before they are included in recovery output.
	if !safeSDKApplyRecoveryPartPattern.MatchString(name) || !safeSDKApplyRecoveryPartPattern.MatchString(version) {
		return "<sdk-name>@<version>"
	}
	return name + "@" + version
}

// classifySDKApplyFailure upgrades only unproven SDK/API write-boundary failures while preserving authoritative commit evidence.
func classifySDKApplyFailure(cause error, cfg *configfile.ParsedConfig, receipt planReceipt) error {
	var apiErr *api.APIError
	// Non-API preparation failures happen before this classifier's known write boundary and retain their original local semantics.
	if !errors.As(cause, &apiErr) {
		return cause
	}
	// Only positive or negative commit proof is authoritative; an explicit unknown state still requires safe read-only recovery.
	if apiErr.CommitState == "committed" || apiErr.CommitState == "not_committed" {
		return cause
	}
	// A deadline, connection loss, or generic 5xx crossed the apply boundary without proving whether the immutable version exists.
	if apiErr.CommitState != "unknown" && apiErr.Code != "request_timed_out" && apiErr.Code != "request_cancelled" && apiErr.Code != "engine_unavailable" && apiErr.Code != "sdk_apply_response_invalid" && apiErr.HTTPStatus < 500 {
		return cause
	}
	return &sdkApplyOutcomeUnknownError{
		cause: cause, planID: receipt.PlanID, configKey: cfg.ConfigKey,
		sdkName: cfg.SDK.Name, version: cfg.SDK.Version, resource: sdkApplyResourceLabel(cfg.SDK),
	}
}

// Error reports the failed SDK/API lifecycle stage without discarding the Engine error.
func (err *sdkApplyStageError) Error() string {
	return fmt.Sprintf("%s %s stage failed for %s: %v", normalizedSDKResourceLabel(err.ResourceLabel), err.Stage, err.SDKName, err.Err)
}

// Unwrap exposes the underlying Engine or local filesystem failure.
func (err *sdkApplyStageError) Unwrap() error { return err.Err }

// jsonDetails returns stable stage context for the CLI JSON error envelope.
func (err *sdkApplyStageError) jsonDetails() map[string]any {
	details := map[string]any{"stage": err.Stage, "sdk": err.SDKName}
	// A post-commit JSON failure is the caller's only opportunity to recover the Engine's one-time plaintext token.
	if err.ExecutionToken != "" {
		details["execution_token"] = err.ExecutionToken
	}
	// Stable app identities let automation continue recovery without repeating the committed apply.
	if err.SDKID != "" {
		details["sdk_id"] = err.SDKID
	}
	if err.VersionID != "" {
		details["version_id"] = err.VersionID
	}
	if err.JobID != "" {
		details["job_id"] = err.JobID
	}
	return details
}

type workspaceApplyPayload struct {
	profileMaterials      map[string]api.ConnectMaterial
	bucketSecretMaterials map[string]string
}

type preparedConfigApply struct {
	config           *configfile.ParsedConfig
	receipt          planReceipt
	workspacePayload *workspaceApplyPayload
}

// runConfigPlan loads and validates local desired state before using the shared planner and optional SDK credential remediation.
func runConfigPlan(opts planOptions) error {
	run, err := configfile.LoadRun(effectiveConfigFile())
	if err != nil {
		return err
	}
	configs := filteredConfigs(run.Configs, opts.filter)
	if len(configs) == 0 {
		return fmt.Errorf("no %s configs found", configFilterName(opts.filter))
	}
	if !opts.jsonOut {
		printResolvedConfigPaths(configs)
	}
	client, err := getAPIClient()
	if err != nil {
		return err
	}
	engineURL, _ := GetEngineURL()
	var planned []plannedConfig
	for _, cfg := range configs {
		result, err := planConfigWithRemediation(client, cfg, engineURL, opts)
		if err != nil {
			return err
		}
		planned = append(planned, result)
		// Never write a plan receipt when authorization denied the plan.
		if result.denied || strings.TrimSpace(result.receipt.PlanID) == "" {
			continue
		}
		if err := maybeWritePlanReceipt(cfg, result.receipt, opts, len(configs)); err != nil {
			return err
		}
	}
	if err := printPlanResult(planned, opts.jsonOut); err != nil {
		return err
	}
	for _, result := range planned {
		// Denied plans still exit nonzero after rendering exact attribution in both human and JSON modes.
		if result.denied || len(result.denials) > 0 {
			return fmt.Errorf("plan denied for %s (no plan receipt written)", result.receipt.ConfigKey)
		}
	}
	return nil
}

// planConfigWithRemediation reviews init readiness or offers ordinary SDK-plan setup without changing automation behavior.
func planConfigWithRemediation(client *api.Client, cfg *configfile.ParsedConfig, engineURL string, opts planOptions) (plannedConfig, error) {
	result, err := planOneConfig(client, cfg, engineURL, opts.ownerTeamSlug)
	// A failed plan is authoritative and cannot be reinterpreted as mutable credential absence.
	if err != nil {
		return plannedConfig{}, err
	}
	// Automation never opens a browser, prompts, or writes secrets; ready plans need no review.
	if !opts.interactive || opts.jsonOut || result.credentialReadiness == nil || len(result.credentialReadiness.MissingCredentials) == 0 {
		return result, nil
	}
	// Init shares one explicit setup/proceed/cancel choice across SDK and MCP creation.
	if opts.reviewCredentials {
		return reviewInitCredentialReadiness(client, cfg, engineURL, result, opts)
	}
	// Standalone MCP planning retains its existing non-mutating readiness output.
	if cfg.Kind != configfile.KindSDK {
		return result, nil
	}
	remediationErr := remediateSDKPlanReadiness(client, cfg, result.credentialReadiness, opts)
	// Declining an optional convenience keeps the already-created valid plan.
	if errors.Is(remediationErr, errCredentialStorageDeclined) {
		fmt.Fprintln(opts.output, "Credential setup skipped; affected calls will return an actionable setup command until credentials are configured.")
		return result, nil
	}
	// Collection or mutation failures are real operator-visible failures rather than silent skips.
	if remediationErr != nil {
		return plannedConfig{}, remediationErr
	}
	// One bounded retry refreshes readiness after the optional write without creating a prompt loop.
	return planOneConfig(client, cfg, engineURL, opts.ownerTeamSlug)
}

// planOneConfig preserves each kind's Engine response, including app
// credential readiness, without performing any mutation itself.
func planOneConfig(client *api.Client, cfg *configfile.ParsedConfig, engineURL, ownerTeamSlug string) (plannedConfig, error) {
	// Drafts may be incomplete locally. Publishing selected services always needs a provider bucket.
	if app := readinessAppConfig(cfg); app != nil && len(app.Services) > 0 && strings.TrimSpace(app.Bucket) == "" {
		return plannedConfig{}, fmt.Errorf("%s config requires a bucket when services are selected", cfg.Kind)
	}
	// Agent-only plans use the ordinary transport without inventing a default credential binding.
	switch cfg.Kind {
	case configfile.KindWorkspace:
		raw, _ := json.Marshal(cfg.Workspace)
		resp, err := client.PlanWorkspaceConfig(cfg.SourceHash, cfg.ConfigKey, raw)
		if err != nil {
			return plannedConfig{}, fmt.Errorf("failed to plan workspace %s: %w", cfg.ConfigKey, err)
		}
		return plannedConfig{
			receipt:             newPlanReceipt(resp.PlanID, cfg.ConfigKey, cfg.SourceHash, engineURL),
			summary:             resp.Summary,
			notifications:       resp.Notifications,
			requiredPermissions: resp.RequiredPermissions,
		}, nil
	case configfile.KindSDK:
		raw, _ := json.Marshal(cfg.SDK)
		resp, err := client.PlanSDKConfig(desiredConfigPlanIntent(cfg, raw, ownerTeamSlug))
		// Package-free SDK configs are public APIs, even though they share the Engine adapter.
		if err != nil {
			return plannedConfig{}, fmt.Errorf("failed to plan %s %s: %w", sdkApplyResourceLabel(cfg.SDK), cfg.SDK.Name, err)
		}
		return plannedConfig{
			receipt:             newPlanReceipt(resp.PlanID, cfg.ConfigKey, cfg.SourceHash, engineURL),
			displayConfigKey:    sdkConfigDisplayKey(cfg.ConfigKey, cfg.SDK),
			summary:             resp.Summary,
			notifications:       resp.Notifications,
			credentialReadiness: resp.CredentialReadiness,
			requiredPermissions: resp.RequiredPermissions,
		}, nil
	case configfile.KindUnifiedApp:
		// v2 TypeScript projects send a mutually exclusive project envelope instead of inline config.
		if cfg.Project != nil {
			return planUnifiedAppProject(client, cfg, engineURL, ownerTeamSlug)
		}
		// Legacy struct path kept solely for direct non-project callers.
		raw, _ := json.Marshal(cfg.UnifiedApp)
		resp, err := client.PlanUnifiedAppConfig(desiredConfigPlanIntent(cfg, raw, ownerTeamSlug))
		if err != nil {
			return plannedConfig{}, fmt.Errorf("failed to plan Unified App %s: %w", cfg.UnifiedApp.Name, err)
		}
		return plannedConfig{
			receipt: newPlanReceipt(resp.PlanID, cfg.ConfigKey, cfg.SourceHash, engineURL),
			summary: resp.Summary, notifications: resp.Notifications,
			credentialReadiness: resp.CredentialReadiness, requiredPermissions: resp.RequiredPermissions,
		}, nil
	// v2 service(...) projects compile and preview cross-repo service defaults via POST /services/plan.
	case configfile.KindPublishedService:
		return planPublishedServiceProject(client, cfg, engineURL, ownerTeamSlug)
	case configfile.KindMCP:
		raw, _ := json.Marshal(cfg.MCP)
		resp, err := client.PlanMCPConfig(desiredConfigPlanIntent(cfg, raw, ownerTeamSlug))
		if err != nil {
			return plannedConfig{}, fmt.Errorf("failed to plan MCP %s: %w", cfg.MCP.Name, err)
		}
		return plannedConfig{
			receipt:             newPlanReceipt(resp.PlanID, cfg.ConfigKey, cfg.SourceHash, engineURL),
			summary:             resp.Summary,
			notifications:       resp.Notifications,
			credentialReadiness: resp.CredentialReadiness,
			requiredPermissions: resp.RequiredPermissions,
		}, nil
	case configfile.KindWebhook:
		raw, _ := json.Marshal(cfg.Webhook)
		resp, err := client.PlanWebhookConfig(desiredConfigPlanIntent(cfg, raw, ownerTeamSlug))
		if err != nil {
			return plannedConfig{}, fmt.Errorf("failed to plan webhook %s: %w", cfg.Webhook.Name, err)
		}
		// No notifications field -- kind: webhook never touches another
		// app's state, unlike workspace/SDK/MCP applies.
		return plannedConfig{
			receipt:             newPlanReceipt(resp.PlanID, cfg.ConfigKey, cfg.SourceHash, engineURL),
			summary:             resp.Summary,
			requiredPermissions: resp.RequiredPermissions,
		}, nil
	default:
		return plannedConfig{}, fmt.Errorf("unsupported config kind %q", cfg.Kind)
	}
}

// encodeProjectEnvelope validates and marshals the v2 TypeScript source envelope attached to cfg.
func encodeProjectEnvelope(cfg *configfile.ParsedConfig) (json.RawMessage, error) {
	// Reject configs missing a v2 project envelope before opening any network request.
	if cfg == nil || cfg.Project == nil {
		key := ""
		// Include the config key in diagnostics whenever a non-nil ParsedConfig shell is available.
		if cfg != nil {
			key = cfg.ConfigKey
		}
		return nil, fmt.Errorf("project config %s is missing its v2 project envelope", key)
	}
	rawProject, err := json.Marshal(cfg.Project)
	// Abort early if the local source envelope cannot be serialized cleanly.
	if err != nil {
		return nil, fmt.Errorf("encode project envelope for %s: %w", cfg.Path, err)
	}
	return rawProject, nil
}

// planUnifiedAppProject validates owner-team hints and previews a v2 app(...) project via POST /unified-app-config/plan.
func planUnifiedAppProject(client *api.Client, cfg *configfile.ParsedConfig, engineURL, ownerTeamSlug string) (plannedConfig, error) {
	// Catch --owner-team disagreement locally before making an authenticated plan request.
	if err := validateProjectPlanHints(cfg, ownerTeamSlug); err != nil {
		return plannedConfig{}, err
	}
	rawProject, err := encodeProjectEnvelope(cfg)
	// Encoding errors abort early so a malformed envelope is never sent to Engine.
	if err != nil {
		return plannedConfig{}, err
	}
	bucket := ""
	// Forward statically declared app({ bucket }) as the top-level Engine plan hint when present.
	if cfg.ProjectMeta != nil {
		bucket = strings.TrimSpace(cfg.ProjectMeta.Bucket)
	}
	resp, err := client.PlanUnifiedAppConfig(api.DesiredConfigPlanIntent{
		SourceHash:    cfg.Project.SourceHash,
		ConfigKey:     cfg.ConfigKey,
		OwnerTeamSlug: ownerTeamSlug,
		Bucket:        bucket,
		Project:       rawProject,
	})
	// Preserve Engine rejection details rather than rewriting them as local validation failures.
	if err != nil {
		return plannedConfig{}, fmt.Errorf("failed to plan Unified App project %s: %w", cfg.ConfigKey, err)
	}
	denials := extractPlanDenials(resp)
	denied := resp.Denied || len(denials) > 0 || summaryReportsDenied(resp.Summary)
	planID := resp.PlanID
	// Clear any plan ID on denied responses so receipts can never persist for rejected plans.
	if denied {
		planID = ""
	}
	return plannedConfig{
		receipt:             newPlanReceipt(planID, cfg.ConfigKey, cfg.Project.SourceHash, engineURL),
		summary:             resp.Summary,
		diff:                resp.Diff,
		denied:              denied,
		denials:             denials,
		notifications:       resp.Notifications,
		credentialReadiness: resp.CredentialReadiness,
		requiredPermissions: resp.RequiredPermissions,
	}, nil
}

// planPublishedServiceProject validates owner-team hints and previews a v2 service(...) project via POST /services/plan.
func planPublishedServiceProject(client *api.Client, cfg *configfile.ParsedConfig, engineURL, ownerTeamSlug string) (plannedConfig, error) {
	// Reject disagreement between --owner-team and service(..., { team }) locally before contacting Engine.
	if err := validateProjectPlanHints(cfg, ownerTeamSlug); err != nil {
		return plannedConfig{}, err
	}
	rawProject, err := encodeProjectEnvelope(cfg)
	// Abort early if the local envelope is absent or cannot be serialized cleanly.
	if err != nil {
		return plannedConfig{}, err
	}
	resp, err := client.PlanPublishedService(api.PublishedServicePlanRequest{
		ConfigKey:     cfg.ConfigKey,
		SourceHash:    cfg.Project.SourceHash,
		OwnerTeamSlug: strings.TrimSpace(ownerTeamSlug),
		Project:       rawProject,
	})
	// Preserve Engine diagnostics verbatim rather than wrapping them as local parse errors.
	if err != nil {
		return plannedConfig{}, fmt.Errorf("failed to plan service project %s: %w", cfg.ConfigKey, err)
	}
	planID := firstNonEmptyTrimmed(resp.PlanID, resp.PlanDigest, resp.Digest)
	// Fail closed if the server omitted every canonical receipt digest field.
	if planID == "" {
		return plannedConfig{}, fmt.Errorf("failed to plan service project %s: Engine returned an empty plan digest", cfg.ConfigKey)
	}
	receipt := newPlanReceipt(planID, cfg.ConfigKey, cfg.Project.SourceHash, engineURL)
	receipt.OwnerTeam = firstNonEmptyTrimmed(resp.OwnerTeam, ownerTeamSlug)
	receipt.Noop = resp.Noop
	return plannedConfig{
		receipt: receipt,
		summary: buildPublishedServicePlanSummary(resp),
	}, nil
}

// firstNonEmptyTrimmed returns the first non-blank trimmed string from candidates.
func firstNonEmptyTrimmed(candidates ...string) string {
	for _, c := range candidates {
		// Pick the first populated candidate so alias fields resolve deterministically.
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// buildPublishedServicePlanSummary projects a POST /services/plan response into a reviewable summary map.
func buildPublishedServicePlanSummary(resp *api.PublishedServicePlanResponse) map[string]interface{} {
	action := "publish"
	// Surface idempotent re-plans explicitly so operators and CI distinguish new publications from no-ops.
	if resp.Noop {
		action = "noop"
	}
	summary := map[string]interface{}{
		"action":      action,
		"noop":        resp.Noop,
		"service_ref": resp.ServiceRef,
		"version":     resp.Version,
		"owner_type":  resp.OwnerType,
	}
	// Include optional lineage, ownership, policy, and lifecycle hook fields only when populated.
	if resp.OwnerTeam != "" {
		summary["owner_team"] = resp.OwnerTeam
	}
	if resp.ParentServiceID != "" {
		summary["parent_service_id"] = resp.ParentServiceID
	}
	if resp.ParentServiceVersionID != "" {
		summary["parent_service_version_id"] = resp.ParentServiceVersionID
	}
	if len(resp.Hooks) > 0 {
		summary["hooks"] = resp.Hooks
	}
	if len(resp.DefaultHeaders) > 0 {
		summary["default_headers"] = resp.DefaultHeaders
	}
	if len(resp.DynamicHeaders) > 0 {
		summary["dynamic_headers"] = resp.DynamicHeaders
	}
	if len(resp.AuthPolicy) > 0 {
		summary["auth_policy"] = resp.AuthPolicy
	}
	if resp.RetryConfig != nil {
		summary["retry_config"] = resp.RetryConfig
	}
	if resp.TimeoutMs != nil {
		summary["timeout_ms"] = *resp.TimeoutMs
	}
	if len(resp.CachePolicy) > 0 {
		summary["cache_policy"] = resp.CachePolicy
	}
	if len(resp.OperationPolicies) > 0 {
		summary["operation_policies"] = resp.OperationPolicies
	}
	return summary
}

func desiredConfigPlanIntent(cfg *configfile.ParsedConfig, raw json.RawMessage, ownerTeamSlug string) api.DesiredConfigPlanIntent {
	return api.DesiredConfigPlanIntent{SourceHash: cfg.SourceHash, ConfigKey: cfg.ConfigKey, OwnerTeamSlug: ownerTeamSlug, Config: raw}
}

func newPlanReceipt(planID, configKey, sourceHash, engineURL string) planReceipt {
	return planReceipt{
		ConfigKey:  configKey,
		PlanID:     planID,
		SourceHash: sourceHash,
		EngineURL:  canonicalEngineURLOrRaw(engineURL),
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
	}
}

func maybeWritePlanReceipt(cfg *configfile.ParsedConfig, receipt planReceipt, opts planOptions, count int) error {
	if opts.receiptOut != "" {
		if count > 1 {
			return errors.New("--receipt-out can only be used with one config")
		}
		return writePlanReceiptFile(opts.receiptOut, receipt)
	}
	return writePlanReceiptFile(defaultReceiptPath(cfg.ConfigKey), receipt)
}

// printPlanResult renders complete human plan guidance or the equivalent stable structured receipt array.
func printPlanResult(planned []plannedConfig, jsonOut bool) error {
	return printPlanResultTo(os.Stdout, planned, jsonOut)
}

// printPlanResultTo writes human or structured plan output to out so rendering invariants are directly testable.
func printPlanResultTo(out io.Writer, planned []plannedConfig, jsonOut bool) error {
	// Structured output preserves canonical receipt fields for automation and backward compatibility.
	if jsonOut {
		return json.NewEncoder(out).Encode(planResultOutputs(planned))
	}
	for _, result := range planned {
		receipt := result.receipt
		displayConfigKey := result.displayConfigKey
		// Older and non-SDK planned results retain their canonical receipt identity when no presentation alias exists.
		if displayConfigKey == "" {
			displayConfigKey = receipt.ConfigKey
		}
		if result.denied {
			fmt.Fprintf(out, "Plan DENIED for %s (no plan receipt written)\n", displayConfigKey)
		} else {
			fmt.Fprintf(out, "Plan created for %s (Plan ID: %s)\n", displayConfigKey, receipt.PlanID)
			// Explicitly highlight idempotent service plans when the immutable version is already published.
			if receipt.Noop {
				fmt.Fprintln(out, "No changes required: published service version already matches this source hash.")
			}
		}
		summaryReview := extractReviewDiffMap(result.summary)
		var diffReview map[string]interface{}
		// Only inspect top-level diff when summary does not already carry structured review sections.
		if len(summaryReview) == 0 {
			diffReview = extractReviewDiffMap(result.diff)
		}
		// Skip the empty-summary no-change notice when top-level diff supplies review sections to avoid contradictory output.
		if len(result.summary) > 0 || len(diffReview) == 0 {
			// Summary rendering failures stop before later guidance produces an incomplete review.
			if err := printPlanSummaryWithReview(out, result.summary, summaryReview); err != nil {
				return err
			}
		}
		// v2 project plans return the structured review diff at top-level "diff" rather than inside "summary".
		if len(diffReview) > 0 {
			// Abort immediately on broken output streams so partial review diffs cannot authorize apply.
			if err := printReviewDiffSummary(out, diffReview); err != nil {
				return err
			}
		}
		printPlanDenials(out, result.denials)
		printPlannedSDKLanguages(out, result.summary, result.diff)
		printRequiredPermissions(out, result.requiredPermissions)
		printCredentialReadiness(out, displayConfigKey, result.credentialReadiness)
		printNotificationInbox(out, displayConfigKey, result.notifications)
	}
	return nil
}

// printPlannedSDKLanguages surfaces Engine-reported target SDK languages during plan review.
func printPlannedSDKLanguages(out io.Writer, summary, diff map[string]interface{}) {
	raw, ok := summary["sdk_languages"]
	// Fall back to top-level diff when v2 project plans place SDK metadata outside summary.
	if !ok || raw == nil {
		raw, ok = diff["sdk_languages"]
	}
	// Omit the heading when the plan does not declare any SDK language outputs.
	if !ok || raw == nil {
		return
	}
	var languages []string
	// Accept both native string slices and JSON-decoded arrays without panicking on unexpected shapes.
	switch typed := raw.(type) {
	// Direct Go callers pass typed slices when constructing plan metadata in memory.
	case []string:
		languages = append(languages, typed...)
	// Remote JSON plans decode string arrays as []interface{}, so filter out empty or non-string entries.
	case []interface{}:
		for _, item := range typed {
			// Skip blank or non-string items rather than rendering misleading empty entries.
			if lang, ok := item.(string); ok && strings.TrimSpace(lang) != "" {
				languages = append(languages, strings.TrimSpace(lang))
			}
		}
	}
	// Avoid rendering an empty label if the field was present as an empty array.
	if len(languages) == 0 {
		return
	}
	fmt.Fprintf(out, "Planned SDK languages: %s\n", strings.Join(languages, ", "))
}

// planResultOutputs keeps structured readiness beside the exact plan receipt
// so automation can configure credentials later without blocking publication.
func planResultOutputs(planned []plannedConfig) []planResultOutput {
	results := make([]planResultOutput, 0, len(planned))
	for _, result := range planned {
		results = append(results, planResultOutput{
			planReceipt:         result.receipt,
			Summary:             result.summary,
			Diff:                result.diff,
			Denied:              result.denied,
			Denials:             result.denials,
			Notifications:       result.notifications,
			CredentialReadiness: result.credentialReadiness,
			RequiredPermissions: result.requiredPermissions,
		})
	}
	return results
}

func printRequiredPermissions(out io.Writer, requirements []api.PermissionRequirement) {
	if len(requirements) == 0 {
		return
	}
	fmt.Fprintln(out, "Required permissions:")
	for _, requirement := range requirements {
		fmt.Fprintf(out, "- Ability to %s\n", requirement.ProductDescription())
	}
}

// printPlanSummary renders Engine-owned change data, formatting promoted-version review diffs deterministically.
func printPlanSummary(out io.Writer, summary map[string]interface{}) error {
	return printPlanSummaryWithReview(out, summary, extractReviewDiffMap(summary))
}

// printPlanSummaryWithReview renders a plan summary using a pre-extracted review diff to avoid duplicate scanning.
func printPlanSummaryWithReview(out io.Writer, summary, review map[string]interface{}) error {
	// Render structured promoted-version review sections when Engine returns v2 review diff fields.
	if len(review) > 0 {
		return printReviewDiffSummary(out, review)
	}
	// An empty Engine summary remains an explicit no-change statement, and writer failure must stop apply before mutation.
	if len(summary) == 0 {
		if _, err := fmt.Fprintln(out, "Plan summary: no changes reported."); err != nil {
			return fmt.Errorf("failed to render plan summary: %w", err)
		}
		return nil
	}
	data, err := json.MarshalIndent(summary, "  ", "  ")
	// Unsupported local values must fail before a misleading partial summary can authorize apply.
	if err != nil {
		return fmt.Errorf("failed to render plan summary: %w", err)
	}
	// Why: the Engine owns kind-specific summary fields. Rendering its full
	// JSON prevents new action details from being silently hidden while the
	// CLI evolves richer kind-specific presentation independently.
	if _, err := fmt.Fprintf(out, "Plan summary:\n  %s\n", data); err != nil {
		return fmt.Errorf("failed to render plan summary: %w", err)
	}
	return nil
}

// validateProjectPlanHints rejects disagreement between CLI owner-team flags and source-declared metadata.
func validateProjectPlanHints(cfg *configfile.ParsedConfig, ownerTeamSlug string) error {
	flagTeam := strings.TrimSpace(ownerTeamSlug)
	sourceTeam := ""
	if cfg.ProjectMeta != nil {
		sourceTeam = strings.TrimSpace(cfg.ProjectMeta.Team)
	}
	// Reject conflicting team ownership before any network request so authority stays unambiguous.
	if flagTeam != "" && sourceTeam != "" && flagTeam != sourceTeam {
		return fmt.Errorf("--owner-team %q disagrees with team %q declared in %s", flagTeam, sourceTeam, cfg.Project.EntryPath)
	}
	return nil
}

// extractPlanDenials collects denial records from either the top-level response or summary["denials"].
func extractPlanDenials(resp *api.SDKConfigPlanResponse) []api.PlanDenial {
	// Prefer the typed top-level denials field when newer Engines populate it directly.
	if len(resp.Denials) > 0 {
		return resp.Denials
	}
	// Absence of a summary leaves no fallback source for denial records.
	if resp.Summary == nil {
		return nil
	}
	raw, ok := resp.Summary["denials"]
	// Skip decoding when older or non-denied summaries omit the denials key.
	if !ok {
		return nil
	}
	data, err := json.Marshal(raw)
	// Ignore unencodable fallback shapes rather than failing denial rendering.
	if err != nil {
		return nil
	}
	var denials []api.PlanDenial
	// Ignore malformed nested payloads so summary printing can still report the denial status.
	if err := json.Unmarshal(data, &denials); err != nil {
		return nil
	}
	return denials
}

// summaryReportsDenied reports whether summary carries an explicit denied: true marker.
func summaryReportsDenied(summary map[string]interface{}) bool {
	// Missing summaries cannot signal denial.
	if summary == nil {
		return false
	}
	denied, _ := summary["denied"].(bool)
	return denied
}

// reviewDiffSections defines the canonical keys and display headings for promoted-version review diffs
// so extraction and rendering stay in sync and deterministic order.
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
		if _, err := fmt.Fprintf(out, "  %s:\n", sec.label); err != nil {
			return fmt.Errorf("failed to render plan summary: %w", err)
		}
		if err := printReviewSectionValue(out, val); err != nil {
			return fmt.Errorf("failed to render plan summary: %w", err)
		}
	}
	return nil
}

// printReviewSectionValue formats arrays, maps, and scalars cleanly beneath a review diff heading.
func printReviewSectionValue(out io.Writer, val interface{}) error {
	switch typed := val.(type) {
	case []interface{}:
		// Render an explicit empty marker so reviewers can distinguish empty sections from omitted ones.
		if len(typed) == 0 {
			_, err := fmt.Fprintln(out, "    (none)")
			return err
		}
		for _, item := range typed {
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

// formatCompactReviewItem renders structured items as compact JSON while keeping strings plain.
func formatCompactReviewItem(item interface{}) string {
	// Plain strings avoid redundant JSON quoting in human-readable review output.
	if s, ok := item.(string); ok {
		return s
	}
	// Engine internal_access rows read better as "+ entry → ops" arrows matching the documented review layout.
	if row, ok := item.(map[string]interface{}); ok {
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

// printPlanDenials prints exact denial attribution for each rejected operation/grant.
func printPlanDenials(out io.Writer, denials []api.PlanDenial) {
	// Skip the heading when the plan has no denial entries.
	if len(denials) == 0 {
		return
	}
	fmt.Fprintln(out, "Denials:")
	for _, d := range denials {
		// Fall back from operation to entry to service so every denial names its most specific subject.
		target := d.Operation
		if target == "" {
			target = d.Entry
		}
		if target == "" {
			target = d.Service
		}
		principal := d.Principal
		// Render team ownership explicitly when no narrower principal is supplied.
		if principal == "" && d.Team != "" {
			principal = "team:" + d.Team
		}
		fmt.Fprintf(out, "  - %s", target)
		if principal != "" {
			fmt.Fprintf(out, " (principal: %s)", principal)
		}
		fmt.Fprintf(out, ": %s", d.Reason)
		if d.MissingGrant != "" {
			fmt.Fprintf(out, " [missing grant: %s]", d.MissingGrant)
		}
		fmt.Fprintln(out)
	}
}

// printCredentialReadiness makes successful-but-not-callable app plans visible without blocking publication.
func printCredentialReadiness(out io.Writer, configKey string, readiness *api.CredentialReadiness) {
	// Absence and an empty requirement list both mean there is no actionable credential warning to render.
	if readiness == nil || len(readiness.MissingCredentials) == 0 {
		return
	}
	fmt.Fprintf(out, "Credential readiness for %s: %d authentication requirement(s) are missing.\n", configKey, len(readiness.MissingCredentials))
	for _, requirement := range readiness.MissingCredentials {
		bucket := readinessDisplayBucket(readiness, requirement)
		fmt.Fprintf(out, "- %q · %q (%q) · bucket %q\n", credentialServiceDisplay(requirement), requirement.AuthName, requirement.AuthType, bucket.Name)
		// Malformed remote metadata may be shown as escaped text but cannot become a copy-ready write command.
		if safeWorkspaceServiceID(requirement.ServiceID) == workspaceServiceSafeID || safeWorkspaceServiceID(bucket.ID) == workspaceServiceSafeID || validateMissingCredentialRequirement(requirement) != nil {
			continue
		}
		service := readinessCommandName(requirement.Service, requirement.ServiceID)
		bucketName := readinessCommandName(bucket.Name, bucket.ID)
		fmt.Fprintf(out, "  fused-cli connect %s --bucket %s --type %s", shellQuoteWorkspaceServiceArg(service), shellQuoteWorkspaceServiceArg(bucketName), shellQuoteWorkspaceServiceArg(requirement.AuthType))
		// Named alternatives must remain exact when several schemes share one auth type.
		if requirement.AuthName != "" {
			fmt.Fprintf(out, " --auth-name %s", shellQuoteWorkspaceServiceArg(requirement.AuthName))
		}
		fmt.Fprintln(out)
	}
	fmt.Fprintln(out, "Publication can continue, but affected calls will fail until credentials are set.")
}

// readinessDisplayBucket renders both current multi-bucket and legacy single-bucket metadata without inferring a write destination.
func readinessDisplayBucket(readiness *api.CredentialReadiness, requirement api.MissingCredentialRequirement) api.MissingCredentialBucket {
	// Current Engine metadata pins the requirement directly to its resolved bucket.
	if requirement.BucketID != "" {
		for _, bucket := range readiness.Buckets {
			if bucket.ID == requirement.BucketID {
				return bucket
			}
		}
		return api.MissingCredentialBucket{ID: requirement.BucketID, Name: requirement.BucketName}
	}
	// Older Engines supplied a single family-default bucket for every requirement.
	if readiness.Bucket != nil {
		return *readiness.Bucket
	}
	return api.MissingCredentialBucket{Name: "selected bucket"}
}

// readinessCommandName favors readable service/bucket names while rejecting terminal control characters.
func readinessCommandName(name, fallback string) string {
	name = strings.TrimSpace(name)
	// Invalid display names must never split a printed shell command across terminal lines.
	if name == "" || strings.ContainsFunc(name, func(r rune) bool { return r < 32 || r == 127 }) {
		return fallback
	}
	return name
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

func notificationTarget(item api.NotificationItem) string {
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

func runConfigApply(opts applyOptions) error {
	run, err := configfile.LoadRun(effectiveConfigFile())
	if err != nil {
		return err
	}
	configs := filteredConfigs(run.Configs, opts.filter)
	if err := validateApplyOptions(opts, len(configs)); err != nil {
		return err
	}
	if err := validateDownloadableConfigs(configs, opts.download); err != nil {
		return err
	}
	if !opts.jsonOut {
		printResolvedConfigPaths(configs)
	}
	client, err := getAPIClient()
	if err != nil {
		return err
	}
	return applyConfigs(client, configs, opts)
}

func validateApplyOptions(opts applyOptions, configCount int) error {
	if configCount == 0 {
		return fmt.Errorf("no %s configs found", configFilterName(opts.filter))
	}
	if opts.planID != "" && configCount != 1 {
		return errors.New("--plan-id can only be used with one config")
	}
	if opts.receiptPath != "" && configCount != 1 {
		return errors.New("--receipt can only be used with one config")
	}
	return nil
}

// validateDownloadableConfigs rejects --download against a config that asked
// for no package, before anything is applied. Letting the apply through and
// failing at the transfer would leave a published version behind a command the
// user has to reason about twice.
func validateDownloadableConfigs(configs []*configfile.ParsedConfig, download bool) error {
	if !download {
		return nil
	}
	for _, cfg := range configs {
		if cfg.Kind != configfile.KindSDK || cfg.SDK == nil || sdkGeneratesPackage(cfg.SDK) {
			continue
		}
		return fmt.Errorf(
			"%s sets generate: false, so no package is built and --download has nothing to fetch; drop --download, or set generate: true and bump the version",
			cfg.SDK.Name,
		)
	}
	return nil
}

// sdkGeneratesPackage reports whether this config builds a downloadable
// package. Absent means yes, preserving the behaviour of every config written
// before generate: existed.
func sdkGeneratesPackage(cfg *configfile.SDKConfig) bool {
	return cfg.Generate == nil || *cfg.Generate
}

// applyConfigs dispatches prepared receipts by kind without replaying a failed mutation.
func applyConfigs(client *api.Client, configs []*configfile.ParsedConfig, opts applyOptions) error {
	prepared, err := prepareConfigApplies(configs, opts, client.BaseURL)
	if err != nil {
		return err
	}
	if opts.jsonOut {
		// Execution receipts use App identity labels rather than SDK package labels.
		if len(prepared) > 0 && prepared[0].config.Kind == configfile.KindUnifiedApp {
			return applyUnifiedAppConfigsJSON(client, prepared, opts)
		}
		// Published service receipts report immutable service_ref, version, lineage, and no-op status.
		if len(prepared) > 0 && prepared[0].config.Kind == configfile.KindPublishedService {
			return applyPublishedServiceConfigsJSON(client, prepared, opts)
		}
		if len(prepared) > 0 && prepared[0].config.Kind == configfile.KindMCP {
			return applyMCPConfigsJSON(client, prepared, opts)
		} // MCP receipts retain transport and one-time token metadata.
		return applySDKConfigsJSON(client, prepared, opts)
	}
	for _, item := range prepared {
		if err := applyPreparedConfig(client, item, opts.download); err != nil {
			return err
		}
		// Record audit mutations only when the apply was not an idempotent published-service no-op.
		recordAppliedChangeIf(opts.auditCtx, opts.auditAction, string(item.config.Kind), !item.receipt.Noop)
	}
	return nil
}

// applyPreparedConfigsJSON applies a homogeneous batch of prepared configs and encodes one JSON receipt array.
func applyPreparedConfigsJSON[T any](
	prepared []preparedConfigApply,
	opts applyOptions,
	expectedKind configfile.ConfigKind,
	mismatchErr string,
	applyOne func(preparedConfigApply) (T, bool, error),
) error {
	results := make([]T, 0, len(prepared))
	for _, item := range prepared {
		// Prevent mixed-kind batches from silently serializing under another resource kind's JSON schema.
		if item.config.Kind != expectedKind {
			return errors.New(mismatchErr)
		}
		result, changed, err := applyOne(item)
		// Stop immediately on apply failure without replaying committed or uncertain mutations.
		if err != nil {
			return err
		}
		results = append(results, result)
		recordAppliedChangeIf(opts.auditCtx, opts.auditAction, string(item.config.Kind), changed)
	}
	output := opts.output
	// Default to process stdout when direct callers omit an explicit output writer.
	if output == nil {
		output = os.Stdout
	}
	return json.NewEncoder(output).Encode(results)
}

// applySDKConfigsJSON applies SDK configs and emits one stable JSON result array.
func applySDKConfigsJSON(client *api.Client, prepared []preparedConfigApply, opts applyOptions) error {
	return applyPreparedConfigsJSON(prepared, opts, configfile.KindSDK, "structured apply output is currently available only for app apply", func(item preparedConfigApply) (sdkApplyOutput, bool, error) {
		result, err := applyPreparedSDKJSON(client, item.config, item.receipt, opts.download)
		return result, true, err
	})
}

// applyPreparedSDKJSON preserves apply identity and one-time token data across later stages.
func applyPreparedSDKJSON(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt, download bool) (sdkApplyOutput, error) {
	resp, err := client.ApplySDKConfig(receipt.PlanID, receipt.SourceHash, receipt.NoToken)
	// SDK/API apply is a one-shot mutation boundary, so ambiguous failures need read-only recovery rather than generic retry guidance.
	if err != nil {
		classified := classifySDKApplyFailure(err, cfg, receipt)
		var unknown *sdkApplyOutcomeUnknownError
		// Returning the outcome-specific error directly keeps its plan and commit metadata at the top-level JSON boundary.
		if errors.As(classified, &unknown) {
			return sdkApplyOutput{}, classified
		}
		return sdkApplyOutput{}, &sdkApplyStageError{Stage: "apply", ResourceLabel: sdkApplyResourceLabel(cfg.SDK), SDKName: cfg.SDK.Name, Err: classified}
	}
	result := sdkApplyOutput{
		ConfigKey: cfg.ConfigKey, PlanID: resp.PlanID, Status: resp.Status,
		SDKID: resp.AppFamilyID, VersionID: resp.AppID, ExecutionToken: resp.ExecutionToken,
		// Engine distinguishes a durable queue from an immediate cache-hit completion.
		Generation:   sdkApplyStageOutput{Status: sdkApplyGenerationStageStatus(resp, sdkGeneratesPackage(cfg.SDK)), JobID: resp.JobID},
		Download:     sdkApplyDownloadOutput{Status: "not_requested"},
		SDKArtifacts: resp.SDKArtifacts,
	}
	// Structured output binds hosted endpoints to the same immutable SDK-kind App version.
	if resp.HostedMCP {
		result.HostedMCP = true
		result.MCPTransportURLs = &resp.MCPTransportURLs
	}
	// generate: false publishes the version without building a package, so
	// there is no job to wait on and nothing to download. --download is already
	// rejected for this config before apply runs.
	if !sdkGeneratesPackage(cfg.SDK) {
		result.Generation.Status = "skipped"
		result.Generation.JobID = ""
		return result, nil
	}
	if !download {
		return result, nil
	}
	generation, err := waitForSDKGeneration(client, resp.AppID)
	// Preserve the latest Engine job identity even when generation fails after apply committed.
	if generation != nil && strings.TrimSpace(generation.JobID) != "" {
		result.Generation.JobID = generation.JobID
	}
	// Generation is a separate post-commit stage, so its failure retains the successful app identity and one-time token response semantics.
	if err != nil {
		return sdkApplyOutput{}, &sdkApplyStageError{
			Stage: "generation", ResourceLabel: sdkApplyResourceLabel(cfg.SDK), SDKName: cfg.SDK.Name, SDKID: resp.AppFamilyID,
			VersionID: resp.AppID, JobID: result.Generation.JobID,
			ExecutionToken: resp.ExecutionToken, Err: err,
		}
	}
	result.Generation.Status = "completed"
	if err := downloadSDKByIDQuiet(client, resp.AppID, cfg.SDK.Name, "."); err != nil {
		return sdkApplyOutput{}, &sdkApplyStageError{
			Stage: "download", ResourceLabel: sdkApplyResourceLabel(cfg.SDK), SDKName: cfg.SDK.Name, SDKID: resp.AppFamilyID,
			VersionID: resp.AppID, JobID: resp.JobID,
			ExecutionToken: resp.ExecutionToken, Err: err,
		}
	}
	result.Download = sdkApplyDownloadOutput{Status: "completed", Path: filepath.Join("fused-sdks", cfg.SDK.Name)}
	return result, nil
}

func prepareConfigApplies(configs []*configfile.ParsedConfig, opts applyOptions, engineURL string) ([]preparedConfigApply, error) {
	prepared := make([]preparedConfigApply, 0, len(configs))
	for _, cfg := range configs {
		item, err := prepareConfigApply(cfg, opts, engineURL)
		if err != nil {
			return nil, err
		}
		prepared = append(prepared, item)
	}
	return prepared, nil
}

func prepareConfigApply(cfg *configfile.ParsedConfig, opts applyOptions, engineURL string) (preparedConfigApply, error) {
	receipt, err := receiptForApply(cfg, opts, engineURL)
	if err != nil {
		return preparedConfigApply{}, err
	}
	item := preparedConfigApply{config: cfg, receipt: receipt}
	if cfg.Kind != configfile.KindWorkspace {
		return item, nil
	}
	payload, err := prepareWorkspaceApplyPayload(cfg)
	if err != nil {
		return preparedConfigApply{}, err
	}
	item.workspacePayload = payload
	return item, nil
}

// prepareWorkspaceApplyPayload resolves profile bindings and generic webhook-style secrets outside YAML.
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

func effectiveConfigFile() string {
	if ConfigFile == "" {
		return ""
	}
	if _, err := os.Stat(ConfigFile); err == nil {
		return ConfigFile
	}
	if resolved := resolveFusedConfigShortcut(ConfigFile); resolved != "" {
		return resolved
	}
	if _, err := os.Stat(".fused"); err == nil {
		return ""
	}
	return ConfigFile
}

// resolveFusedConfigShortcut expands short -f filenames into legacy .fused/ or v2 fused/ subdirectories when present.
func resolveFusedConfigShortcut(path string) string {
	_, dotErr := os.Stat(".fused")
	_, codeErr := os.Stat("fused")
	// Resolve short -f names when either legacy .fused/ or v2 fused/ exists.
	if dotErr == nil || codeErr == nil {
		candidates := fusedConfigShortcutCandidates(path)
		for _, candidate := range candidates {
			// Return the first matching candidate so directory precedence stays deterministic.
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}
	return ""
}

// fusedConfigShortcutCandidates lists conventional .fused/ and v2 fused/ locations searched for a short -f basename.
func fusedConfigShortcutCandidates(path string) []string {
	name := filepath.Base(path)
	// A short -f value is common during local work; resolve it into both the
	// declarative .fused layout and the v2 fused/apps|services layout.
	return []string{
		filepath.Join(".fused", name),
		filepath.Join(".fused", "sdks", name),
		filepath.Join(".fused", "mcps", name),
		filepath.Join(".fused", "webhooks", name),
		filepath.Join("fused", "apps", name),
		filepath.Join("fused", "services", name),
	}
}

func printResolvedConfigPaths(configs []*configfile.ParsedConfig) {
	for _, cfg := range configs {
		if cfg.Path == "" {
			continue
		}
		fmt.Printf("Using config: %s\n", cfg.Path)
	}
}

// receiptForApply loads and validates the reviewed plan receipt (or synthesizes one from --plan-id) for cfg.
func receiptForApply(cfg *configfile.ParsedConfig, opts applyOptions, engineURL string) (planReceipt, error) {
	// Direct --plan-id mode binds the caller-supplied plan ID to the current local source hash and active target URL.
	if opts.planID != "" {
		ownerTeam := ""
		// Carry authored service({ team }) when applying a stateless published-service plan by direct --plan-id.
		if cfg.Kind == configfile.KindPublishedService && cfg.ProjectMeta != nil {
			ownerTeam = strings.TrimSpace(cfg.ProjectMeta.Team)
		}
		return planReceipt{
			ConfigKey:  cfg.ConfigKey,
			PlanID:     opts.planID,
			SourceHash: cfg.SourceHash,
			EngineURL:  canonicalEngineURLOrRaw(engineURL),
			OwnerTeam:  ownerTeam,
		}, nil
	}
	path := opts.receiptPath
	// Fall back to the conventional .fused/.state receipt path when --receipt was omitted.
	if path == "" {
		path = defaultReceiptPath(cfg.ConfigKey)
	}
	receipt, err := readPlanReceiptFile(path)
	// Surface missing or malformed receipt files before attempting any mutation.
	if err != nil {
		return receipt, err
	}
	// Reject receipts created for a different logical resource identity.
	if receipt.ConfigKey != cfg.ConfigKey {
		return receipt, fmt.Errorf("receipt config_key %q does not match %q", receipt.ConfigKey, cfg.ConfigKey)
	}
	// Fail closed whenever local source files changed after the receipt was reviewed.
	if receipt.SourceHash != cfg.SourceHash {
		return receipt, fmt.Errorf("config changed since plan was created for %s", cfg.ConfigKey)
	}
	// Prevent replaying a reviewed receipt against a different Fused Engine URL.
	if err := validateReceiptEngineURL(receipt.EngineURL, engineURL); err != nil {
		return receipt, fmt.Errorf("receipt target invalid for %s: %w", cfg.ConfigKey, err)
	}
	return receipt, nil
}

func canonicalEngineURLOrRaw(raw string) string {
	canonical, err := canonicalEngineURL(raw)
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
	if err != nil {
		return err
	}
	activeTarget, err := canonicalEngineURL(engineURL)
	if err != nil {
		return err
	}
	// A reviewed plan cannot be applied to another workspace.
	if receiptTarget != activeTarget {
		return fmt.Errorf("receipt targets %s, active Fused URL is %s; run plan again", receiptTarget, activeTarget)
	}
	return nil
}

// applyPreparedConfig dispatches one receipt-verified configuration to its kind-specific Engine apply handler.
func applyPreparedConfig(client *api.Client, item preparedConfigApply, download bool) error {
	cfg, receipt := item.config, item.receipt
	// Route each validated config kind to its dedicated control-plane mutation endpoint.
	switch cfg.Kind {
	case configfile.KindWorkspace:
		return applyWorkspaceConfig(client, cfg, receipt, item.workspacePayload)
	case configfile.KindSDK:
		return applyPreparedSDK(client, cfg, receipt, download)
	case configfile.KindUnifiedApp:
		return applyPreparedExecution(client, cfg, receipt)
	// Publish immutable v2 service(...) extensions via POST /services/publish with receipt digest verification.
	case configfile.KindPublishedService:
		return applyPreparedPublishedService(client, cfg, receipt)
	case configfile.KindMCP:
		return applyPreparedMCP(client, cfg, receipt)
	case configfile.KindWebhook:
		return applyPreparedWebhook(client, cfg, receipt)
	}
	return nil
}

// applyPreparedSDK publishes one immutable SDK/API version through the shared lifecycle and preserves the existing error-only caller contract.
func applyPreparedSDK(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt, download bool) error {
	_, err := applyPreparedSDKWithResult(client, cfg, receipt, download)
	return err
}

// applyPreparedSDKWithResult publishes one immutable SDK/API version while retaining apply-returned identity for composed workflows.
func applyPreparedSDKWithResult(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt, download bool) (sdkApplyOutput, error) {
	resp, err := client.ApplySDKConfig(receipt.PlanID, receipt.SourceHash, receipt.NoToken)
	// Human apply output shares the same ambiguity classifier as structured automation.
	if err != nil {
		return sdkApplyOutput{}, fmt.Errorf("failed to apply %s %s: %w", sdkApplyResourceLabel(cfg.SDK), cfg.SDK.Name, classifySDKApplyFailure(err, cfg, receipt))
	}
	result := sdkApplyOutput{
		ConfigKey: cfg.ConfigKey, PlanID: resp.PlanID, Status: resp.Status,
		SDKID: resp.AppFamilyID, VersionID: resp.AppID, ExecutionToken: resp.ExecutionToken,
		Generation:   sdkApplyStageOutput{Status: sdkApplyGenerationStageStatus(resp, sdkGeneratesPackage(cfg.SDK)), JobID: resp.JobID},
		Download:     sdkApplyDownloadOutput{Status: "not_requested"},
		SDKArtifacts: resp.SDKArtifacts,
	}
	// One apply receipt carries all delivery endpoints and one family token.
	if resp.HostedMCP {
		result.HostedMCP = true
		result.MCPTransportURLs = &resp.MCPTransportURLs
	}
	label := sdkApplyResourceLabel(cfg.SDK)
	fmt.Printf("Successfully applied %s %s\n", label, cfg.SDK.Name)
	fmt.Printf("  %s ID: %s\n  Version ID: %s\n", label, resp.AppFamilyID, resp.AppID)
	// Engine cannot recover the plaintext token later, so surface it on the
	// successful response path without copying it into CLI state or logs.
	if resp.ExecutionToken != "" {
		fmt.Printf("  %s token (shown once): %s\n", label, resp.ExecutionToken)
	} else if receipt.NoToken {
		fmt.Printf("  Token creation skipped (--no-token); run 'fused-cli app token generate %s <token-name>' to create one.\n", cfg.SDK.Name)
	}
	// The stable route is advertised now and becomes callable when generation completes.
	if resp.HostedMCP {
		fmt.Printf("  MCP stable URL: %s\n  MCP version URL: %s\n", resp.MCPTransportURLs.StreamableHTTP, resp.MCPTransportURLs.VersionedStreamableHTTP)
		fmt.Printf("  REST and MCP use the same App ID and execution token.\n")
	}
	// A direct API has no package job or download stage, but its exact identity remains useful to unified init.
	if !sdkGeneratesPackage(cfg.SDK) {
		result.Generation.JobID = ""
		fmt.Printf("  Package: not built (generate: false) -- call it over REST, or describe it with 'fused-cli app openapi %s@%s'\n", cfg.SDK.Name, cfg.SDK.Version)
		return result, nil
	}
	// A normal apply returns after durable publication and reports whether generation queued or completed immediately.
	if !download {
		fmt.Printf("  Package generation: %s\n", sdkApplyGenerationStageStatus(resp, true))
		// Display per-language build states when Engine returns multi-language artifact metadata.
		if len(resp.SDKArtifacts) > 0 {
			printAppSDKArtifacts(os.Stdout, resp.SDKArtifacts)
		}
		return result, nil
	}
	generation, err := waitForSDKGeneration(client, resp.AppID)
	// Polling may return a more precise durable job identity than the initial apply response.
	if generation != nil && strings.TrimSpace(generation.JobID) != "" {
		result.Generation.JobID = generation.JobID
	}
	// Package transfer starts only after Engine reports the immutable version ready.
	if err != nil {
		return sdkApplyOutput{}, fmt.Errorf("failed to generate SDK %s: %w", cfg.SDK.Name, err)
	}
	result.Generation.Status = "completed"
	// A completed generation is not a completed apply workflow until the requested package transfer also succeeds.
	if err := downloadSDKByID(client, resp.AppID, cfg.SDK.Name, "."); err != nil {
		return sdkApplyOutput{}, err
	}
	result.Download = sdkApplyDownloadOutput{Status: "completed", Path: filepath.Join("fused-sdks", cfg.SDK.Name)}
	return result, nil
}

// sdkApplyResourceLabel presents package-free SDK configs as APIs without creating a competing lifecycle kind.
func sdkApplyResourceLabel(cfg *configfile.SDKConfig) string {
	// The generate flag is the single authored distinction between a direct API and a downloadable SDK.
	if !sdkGeneratesPackage(cfg) {
		return "API"
	}
	return "SDK"
}

// normalizedSDKResourceLabel keeps legacy constructed errors SDK-labelled
// while allowing generate:false workflows to identify themselves as APIs.
func normalizedSDKResourceLabel(label string) string {
	// API is the only public alias for the shared SDK lifecycle.
	if label == "API" {
		return label
	}
	return "SDK"
}

// sdkConfigDisplayKey aliases only package-free SDK keys for human output;
// receipts and Engine requests continue to use the canonical sdk prefix.
func sdkConfigDisplayKey(configKey string, cfg *configfile.SDKConfig) string {
	// Generated SDKs and malformed nil fixtures retain the canonical key.
	if cfg == nil || sdkGeneratesPackage(cfg) {
		return configKey
	}
	suffix, found := strings.CutPrefix(configKey, string(configfile.KindSDK)+":")
	// An unexpected key cannot be safely rewritten as a related API identity.
	if !found {
		return configKey
	}
	return "api:" + suffix
}

// sdkApplyGenerationStageStatus maps Engine lifecycle state into stable CLI stage vocabulary while preserving older Engine compatibility.
func sdkApplyGenerationStageStatus(resp *api.SDKConfigApplyResponse, generatesPackage bool) string {
	// A package-free SDK has no asynchronous work regardless of response version.
	if !generatesPackage {
		return "skipped"
	}
	// Current Engines explicitly report the Registry-owned terminal or pending state.
	switch strings.TrimSpace(resp.GenerationStatus) {
	case "complete":
		return "completed"
	case "skipped":
		return "skipped"
	case "pending":
		return "queued"
	}
	// Older Engines used top-level pending for queued work and applied only after generation completed.
	if strings.TrimSpace(resp.Status) == "pending" {
		return "queued"
	}
	return "completed"
}

// applyPreparedMCP publishes one immutable version and surfaces its stable and pinned connection routes.
func applyPreparedMCP(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt) error {
	// Receipt-based apply must disclose remote processing even when planning happened in another invocation.
	if cfg.MCP.FusedIntelligentClassifier {
		fmt.Fprintln(os.Stderr, "Intelligent search sends search intent and authorized operation names and descriptions to AI providers through Fused. No additional API key is required.")
	}
	resp, err := client.ApplyMCPConfig(receipt.PlanID, receipt.SourceHash, receipt.NoToken)
	if err != nil {
		return fmt.Errorf("failed to apply MCP %s: %w", cfg.MCP.Name, err)
	}
	fmt.Printf("Successfully applied MCP %s@%s\n", cfg.MCP.Name, cfg.MCP.Version)
	// Engine owns public URL projection so reverse-proxy origins and transport
	// recommendations stay identical across apply, GraphQL, UI, and CLI.
	fmt.Printf("  MCP ID: %s\n  Version ID: %s\n  Default transport: %s\n", resp.AppFamilyID, resp.AppID, resp.DefaultTransport)
	fmt.Printf("  Streamable HTTP (stable, recommended): %s\n", resp.TransportURLs.StreamableHTTP)
	fmt.Printf("  Streamable HTTP (version-pinned): %s\n", resp.TransportURLs.VersionedStreamableHTTP)
	fmt.Printf("  SSE (stable, legacy): %s\n  SSE (version-pinned, legacy): %s\n", resp.TransportURLs.SSE, resp.TransportURLs.VersionedSSE)
	if resp.ExecutionToken != "" {
		fmt.Printf("  Token (shown once): %s\n", resp.ExecutionToken)
	} else if receipt.NoToken {
		fmt.Printf("  Token creation skipped (--no-token); run 'fused-cli app token generate %s <token-name>' to create one.\n", cfg.MCP.Name)
	}
	return nil
}

func applyPreparedWebhook(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt) error {
	resp, err := client.ApplyWebhookConfig(receipt.PlanID, receipt.SourceHash)
	if err != nil {
		return fmt.Errorf("failed to apply webhook %s: %w", cfg.Webhook.Name, err)
	}
	fmt.Printf("Successfully applied webhook %s\n", resp.Name)
	printAppliedWebhookRegistrations(client.BaseURL, resp.Name, resp.Registrations)
	return nil
}

// printAppliedWebhookRegistrations prints each reconciled webhook's authoritative public URL from Engine when returned, falling back to baseURL reconstruction for older Engines.
func printAppliedWebhookRegistrations(baseURL, label string, registrations []api.WebhookConfigRegistration) {
	for _, reg := range registrations {
		destination := reg.CallbackURL
		// Older Engines or deployments without a configured public URL omit callback_url and fall back to CLI baseURL reconstruction.
		if destination == "" {
			destination = webhookRegistrationURL(baseURL, label, reg.Service, reg.Slug)
		}
		fmt.Printf("  webhook %q service %q -> %s\n", label, reg.Service, destination)
	}
}

// applyWorkspaceConfig sends apply-only materials out of band and distinguishes partial receipts from completed applies.
func applyWorkspaceConfig(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt, payload *workspaceApplyPayload) error {
	// A missing prepared payload is a local invariant failure, so it must not be
	// presented as an Engine rejection with remote recovery metadata.
	if payload == nil {
		return errors.New("workspace apply payload was not prepared")
	}
	resp, err := client.ApplyWorkspaceConfig(
		receipt.PlanID,
		receipt.SourceHash,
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
		recovery := "rerun workspace apply with the same receipt to resume"
		for _, service := range resp.Services {
			fmt.Printf("  %s: %s", safeWorkspaceRecoveryValue(service.Key), safeWorkspaceOutcomeToken(service.Status, "unknown"))
			// Recovery codes distinguish a retryable local failure from an uncertain external write.
			if service.ErrorCode != "" {
				fmt.Printf(" (%s)", safeWorkspaceOutcomeToken(service.ErrorCode, "unknown"))
			}
			fmt.Println()
			// A rejected visibility change can be replanned, while an ambiguous dispatch needs verification first.
			if service.Key == "registry" && service.Status == "failed" && service.ErrorCode == "visibility_rejected" {
				recovery = "correct the Registry rejection and run workspace plan again"
			} else if service.Key == "registry" && service.Status == "running" {
				// Old Engines also report this state, so avoid promising an automatic retry.
				recovery = "verify the reviewed Registry changes before resuming with the same receipt"
			}
		}
		// Display bounded machine fields only, never upstream error prose or a response body.
		if failure := resp.Error; failure != nil && failure.Phase != "" {
			phase, reason, requestID := failure.DiagnosticTokens()
			fmt.Printf("  Registry action %s failed (%s)\n", safeWorkspaceOutcomeToken(phase, "unknown"), safeWorkspaceOutcomeToken(reason, "unknown"))
			// Link the partial response to its audit entry when the Engine supplies a safe identifier.
			if requestID != "" {
				fmt.Printf("  Request %s\n", requestID)
			}
			// UUIDs identify the exact reviewed service even in a large batch.
			if failure.Details.ServiceID != "" {
				fmt.Printf("  Service %s\n", safeWorkspaceServiceID(failure.Details.ServiceID))
			}
			// A version-specific failure has its own immutable identity.
			if failure.Details.ServiceVersionID != "" {
				fmt.Printf("  Version %s\n", safeWorkspaceServiceID(failure.Details.ServiceVersionID))
			}
		}
		return fmt.Errorf("workspace partially applied (plan %s). %s", receipt.PlanID, recovery)
	}
	// Unknown success shapes must not be mistaken for a completed plan.
	if resp.Status != "applied" {
		return fmt.Errorf("workspace apply returned unconfirmed status %q", safeWorkspaceOutcomeToken(resp.Status, "unknown"))
	}
	fmt.Printf("Successfully applied workspace config\n")
	printAppliedWebhooks(client.BaseURL, resp.Webhooks)
	return nil
}

// workspaceProfileMaterials carries dynamic binding values separately from
// workspace YAML because profiles are service-scoped policy rather than credentials.
func workspaceProfileMaterials(cfg *configfile.ParsedConfig) (map[string]api.ConnectMaterial, error) {
	materials, err := cfg.WorkspaceProfileMaterials()
	if err != nil {
		return nil, err
	}
	out := make(map[string]api.ConnectMaterial, len(materials))
	for key, material := range materials {
		out[key] = api.ConnectMaterial{BindingValues: material.BindingValues}
	}
	return out, nil
}

// printAppliedWebhooks surfaces each webhook registration's URL right after
// a workspace apply so a user setting one up for the first time doesn't need
// a separate lookup command just to find the address they have to paste into
// the provider's dashboard. baseURL is the Engine host the CLI just talked
// to; the server only returns the opaque slug and service key, not a full
// URL, since it has no reason to know which host-facing address the caller
// used to reach it.
func printAppliedWebhooks(baseURL string, webhooks []api.AppliedWebhookConfig) {
	for _, w := range webhooks {
		fmt.Printf("  webhook %q -> %s\n", w.Label, appliedWebhookURL(baseURL, w))
	}
}

func appliedWebhookURL(baseURL string, w api.AppliedWebhookConfig) string {
	return webhookRegistrationURL(baseURL, w.Label, w.ServiceKey, w.Slug)
}

// defaultWebhookName is the reserved label whose registration uses the predictable /webhook/svc/{service} route.
const defaultWebhookName = "default"

// webhookRegistrationURL reconstructs the full display URL from the opaque slug
// and label. The reserved default label maps to the predictable
// /webhook/svc/{service} URL; every other label keeps the opaque token form.
func webhookRegistrationURL(baseURL, label, service, slug string) string {
	if label == defaultWebhookName {
		return strings.TrimRight(baseURL, "/") + "/webhook/svc/" + service
	}
	return strings.TrimRight(baseURL, "/") + "/webhook/" + slug + "-" + service
}

// waitForSDKGeneration follows Engine-owned generation state for one immutable SDK version.
func waitForSDKGeneration(client *api.Client, appID string) (*api.SDKGenerationStatusResponse, error) {
	return waitForSDKGenerationWithTiming(client, appID, sdkGenerationPollInterval, sdkGenerationWaitTimeout)
}

// waitForSDKGenerationWithTiming keeps polling deterministic and independently testable without exposing timing flags to users.
func waitForSDKGenerationWithTiming(client *api.Client, appID string, pollInterval, timeout time.Duration) (*api.SDKGenerationStatusResponse, error) {
	appID = strings.TrimSpace(appID)
	// Apply must return an immutable version identity before CLI can safely observe its background work.
	if appID == "" {
		return nil, errors.New("SDK apply response omitted the Version ID required to follow generation")
	}
	// Non-positive test or caller timing would otherwise create a tight polling loop.
	if pollInterval <= 0 {
		return nil, errors.New("SDK generation poll interval must be positive")
	}
	// A bounded wait keeps --download interruptible even if a background worker is unavailable.
	if timeout <= 0 {
		return nil, errors.New("SDK generation wait timeout must be positive")
	}
	return pollSDKGeneration(client, appID, pollInterval, timeout)
}

// pollSDKGeneration performs immediate and interval reads until Engine proves one terminal version state.
func pollSDKGeneration(client *api.Client, appID string, pollInterval, timeout time.Duration) (*api.SDKGenerationStatusResponse, error) {
	pollTimer := time.NewTicker(pollInterval)
	defer pollTimer.Stop()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		status, err := client.GetSDKGenerationStatus(appID)
		// Transient status-read failures do not prove generation failure, so retry them without replaying apply.
		if err != nil {
			// Authoritative client and authorization errors cannot improve by polling the same target.
			if !retryableSDKGenerationStatusRead(err) {
				return nil, err
			}
			select {
			// A later local read may observe progress after a proxy or restart interruption.
			case <-pollTimer.C:
				continue
			// The bounded timeout reports the last read failure without changing committed app state.
			case <-deadline.C:
				return nil, fmt.Errorf("timed out reading SDK generation status: %w", err)
			}
		}
		// Engine must echo the exact immutable identity to prevent readiness from crossing versions.
		if strings.TrimSpace(status.AppID) != appID {
			return status, fmt.Errorf("Fused returned SDK generation status for unexpected Version ID %q", status.AppID)
		}
		switch status.Status {
		// Pending work remains durable in Engine; wait before the next bounded read.
		case "pending":
			select {
			// The next read occurs only after the configured interval to avoid busy-polling Engine.
			case <-pollTimer.C:
				continue
			// Timing out never replays apply because its commit already succeeded.
			case <-deadline.C:
				return status, fmt.Errorf("timed out waiting for SDK generation; inspect `%s`", "fused-cli app show "+appID)
			}
		// Complete and skipped are the only terminal states safe for the download stage to consume.
		case "complete", "skipped":
			return status, nil
		// Failed is terminal but Engine deliberately exposes no upstream error prose at this boundary.
		case "failed":
			return status, fmt.Errorf("Fused reported SDK generation failed; inspect `%s` before retrying package download", "fused-cli app show "+appID)
		// Unknown states fail closed so CLI never downloads a package whose readiness it cannot prove.
		default:
			return status, fmt.Errorf("Fused returned invalid SDK generation status %q", status.Status)
		}
	}
}

// retryableSDKGenerationStatusRead distinguishes transient Engine availability from authoritative request rejection.
func retryableSDKGenerationStatusRead(err error) bool {
	var apiErr *api.APIError
	// Network and malformed-success errors have no authoritative 4xx proof and may recover on the next local read.
	if !errors.As(err, &apiErr) {
		return true
	}
	// Explicit retryability and server failures are safe to poll because apply is never replayed.
	return apiErr.Retryable || apiErr.HTTPStatus == 0 || apiErr.HTTPStatus >= http.StatusInternalServerError
}

// downloadSDKByID downloads, extracts, and prints the exact extracted path for one SDK version.
func downloadSDKByID(client *api.Client, appID, sdkName, outDir string, language ...string) error {
	extractDir, err := downloadAndExtractSDK(client, appID, sdkName, outDir, optionalLanguageArg(language))
	// Abort before printing success so stdout never reports a path that was not extracted.
	if err != nil {
		return err
	}
	fmt.Printf("Downloaded and extracted sdk:%s to %s\n", sdkName, extractDir)
	return nil
}

// downloadSDKByIDQuiet downloads and extracts an exact SDK version without human output.
func downloadSDKByIDQuiet(client *api.Client, appID, sdkName, outDir string, language ...string) error {
	_, err := downloadAndExtractSDK(client, appID, sdkName, outDir, optionalLanguageArg(language))
	return err
}

// downloadAndExtractSDK centralizes language validation, archive transfer, and safe extraction
// so sdk download, app download, and apply --download share one code path.
func downloadAndExtractSDK(client *api.Client, appID, sdkName, outDir, language string) (string, error) {
	// Require an immutable version ID before hitting Engine download endpoints.
	if strings.TrimSpace(appID) == "" {
		return "", fmt.Errorf("sdk ID is required for download")
	}
	normalizedLanguage, err := normalizeSDKDownloadLanguage(language)
	// Reject invalid or traversal-shaped language selectors before network transfer or path construction.
	if err != nil {
		return "", err
	}
	extractDir, err := sdkExtractDir(outDir, sdkName, normalizedLanguage)
	// Validate the destination directory before downloading so invalid names fail fast with no wasted transfer.
	if err != nil {
		return "", &sdkApplyStageError{Stage: "extract", SDKName: sdkName, VersionID: appID, Err: err}
	}
	data, err := client.DownloadSDK(appID, normalizedLanguage)
	// Tag transfer failures with the download stage so structured JSON errors identify the failing phase.
	if err != nil {
		return "", &sdkApplyStageError{Stage: "download", SDKName: sdkName, VersionID: appID, Err: fmt.Errorf("failed to download sdk:%s: %w", sdkName, err)}
	}
	// Tag archive failures with the extract stage so callers distinguish corrupt archives from transfer failures.
	if err := extractSDKZip(data, extractDir); err != nil {
		return "", &sdkApplyStageError{Stage: "extract", SDKName: sdkName, VersionID: appID, Err: fmt.Errorf("failed to extract sdk:%s: %w", sdkName, err)}
	}
	return extractDir, nil
}

// optionalLanguageArg extracts one trimmed optional language selector from variadic download helpers.
func optionalLanguageArg(language []string) string {
	// Absent arguments preserve single-language archive URLs and extraction paths.
	if len(language) == 0 {
		return ""
	}
	return strings.TrimSpace(language[0])
}

func extractSDKZip(zipData []byte, outDir string) error {
	zipReader, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil {
		return fmt.Errorf("read zip: %w", err)
	}
	skillName, hasRootSkill, err := generatedSDKSkillName(zipReader)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0755); err != nil {
		return fmt.Errorf("create extract dir: %w", err)
	}

	for _, f := range zipReader.File {
		fpath := filepath.Join(outDir, f.Name)

		if !strings.HasPrefix(fpath, filepath.Clean(outDir)+string(os.PathSeparator)) {
			continue
		}

		if f.FileInfo().IsDir() {
			os.MkdirAll(fpath, os.ModePerm)
			continue
		}

		if err := os.MkdirAll(filepath.Dir(fpath), os.ModePerm); err != nil {
			return err
		}

		outFile, err := os.OpenFile(fpath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, f.Mode())
		if err != nil {
			return err
		}

		rc, err := f.Open()
		if err != nil {
			outFile.Close()
			return err
		}

		_, err = io.Copy(outFile, rc)
		outFile.Close()
		rc.Close()
		if err != nil {
			return err
		}
	}
	if hasRootSkill {
		if err := installExtractedSDKSkill(outDir, skillName); err != nil {
			return err
		}
	}
	return nil
}

const maxGeneratedSDKSkillBytes = 1 << 20

var generatedSDKSkillNamePattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// generatedSDKSkillName validates the package-root Agent Skill before any
// archive content is extracted. This prevents malformed frontmatter from
// selecting a path outside the shared SDK skill directory.
func generatedSDKSkillName(reader *zip.Reader) (string, bool, error) {
	var foundName string
	found := false
	for _, file := range reader.File {
		name := strings.TrimPrefix(path.Clean(filepath.ToSlash(file.Name)), "/")
		if name != "SKILL.md" || file.FileInfo().IsDir() {
			continue
		}
		if found {
			return "", true, errors.New("generated SDK archive contains multiple root SKILL.md files")
		}
		found = true
		if file.UncompressedSize64 > maxGeneratedSDKSkillBytes {
			return "", true, fmt.Errorf("generated SDK SKILL.md exceeds %d bytes", maxGeneratedSDKSkillBytes)
		}
		rc, err := file.Open()
		if err != nil {
			return "", true, fmt.Errorf("open generated SDK SKILL.md: %w", err)
		}
		content, readErr := io.ReadAll(io.LimitReader(rc, maxGeneratedSDKSkillBytes+1))
		closeErr := rc.Close()
		if readErr != nil {
			return "", true, fmt.Errorf("read generated SDK SKILL.md: %w", readErr)
		}
		if closeErr != nil {
			return "", true, fmt.Errorf("close generated SDK SKILL.md: %w", closeErr)
		}
		if len(content) > maxGeneratedSDKSkillBytes {
			return "", true, fmt.Errorf("generated SDK SKILL.md exceeds %d bytes", maxGeneratedSDKSkillBytes)
		}
		skillName, err := parseGeneratedSDKSkillName(content)
		if err != nil {
			return "", true, err
		}
		foundName = skillName
	}
	return foundName, found, nil
}

func parseGeneratedSDKSkillName(content []byte) (string, error) {
	normalized := strings.ReplaceAll(string(content), "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) < 3 || lines[0] != "---" {
		return "", errors.New("generated SDK SKILL.md is missing YAML frontmatter")
	}
	closing := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			closing = i
			break
		}
	}
	if closing < 2 {
		return "", errors.New("generated SDK SKILL.md has malformed YAML frontmatter")
	}
	var frontmatter struct {
		Name string `yaml:"name"`
	}
	if err := yaml.Unmarshal([]byte(strings.Join(lines[1:closing], "\n")), &frontmatter); err != nil {
		return "", fmt.Errorf("parse generated SDK SKILL.md frontmatter: %w", err)
	}
	name := frontmatter.Name
	if name != strings.TrimSpace(name) || len(name) == 0 || len(name) > 64 || !generatedSDKSkillNamePattern.MatchString(name) {
		return "", fmt.Errorf("generated SDK SKILL.md has unsafe name %q", name)
	}
	return name, nil
}

func installExtractedSDKSkill(sdkDir, skillName string) error {
	source := filepath.Join(sdkDir, "SKILL.md")
	info, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("locate extracted generated SDK Agent Skill: %w", err)
	}
	content, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("read extracted generated SDK Agent Skill: %w", err)
	}
	skillDir := filepath.Join(filepath.Dir(sdkDir), ".agents", "skills", skillName)
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		return fmt.Errorf("create generated SDK Agent Skill directory: %w", err)
	}
	destination := filepath.Join(skillDir, "SKILL.md")
	if err := atomicWriteFile(destination, content, info.Mode().Perm(), nil); err != nil {
		return fmt.Errorf("install generated SDK Agent Skill: %w", err)
	}
	if err := os.Remove(source); err != nil {
		return fmt.Errorf("remove package-root generated SDK Agent Skill: %w", err)
	}
	return nil
}

func filteredConfigs(configs []*configfile.ParsedConfig, filter configKindFilter) []*configfile.ParsedConfig {
	var out []*configfile.ParsedConfig
	for _, cfg := range configs {
		if filter == "" || string(cfg.Kind) == string(filter) {
			out = append(out, cfg)
		}
	}
	return out
}

func configFilterName(filter configKindFilter) string {
	if filter == "" {
		return "fused"
	}
	return string(filter)
}

// defaultReceiptPath maps a config key to a deterministic receipt path under .fused/.state;
// ':' becomes '.' while SemVer '+' build metadata remains safe in POSIX and Windows filenames.
func defaultReceiptPath(configKey string) string {
	name := strings.ReplaceAll(configKey, ":", ".")
	return filepath.Join(".fused", ".state", name+".plan.json")
}

// writePlanReceiptFile atomically publishes the canonical bytes shared by normal plan and unified-init rollback tracking.
func writePlanReceiptFile(path string, receipt planReceipt) error {
	data, err := marshalPlanReceipt(receipt)
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0644, validateJSONContent)
}

// marshalPlanReceipt produces one deterministic representation so rollback can prove ownership of the receipt it is about to replace.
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
	if err != nil {
		return receipt, fmt.Errorf("failed to read plan receipt %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		return receipt, fmt.Errorf("failed to parse plan receipt %s: %w", path, err)
	}
	return receipt, nil
}

// applyMCPConfigsJSON emits structured MCP receipts without losing one-time token or connection metadata.
func applyMCPConfigsJSON(client *api.Client, prepared []preparedConfigApply, opts applyOptions) error {
	return applyPreparedConfigsJSON(prepared, opts, configfile.KindMCP, "structured MCP apply requires only MCP configs", func(item preparedConfigApply) (*api.MCPConfigApplyResponse, bool, error) {
		resp, err := client.ApplyMCPConfig(item.receipt.PlanID, item.receipt.SourceHash, item.receipt.NoToken)
		return resp, true, err
	})
}

// publishedServiceApplyOutput reports immutable published service identity, lineage, and no-op status for structured apply callers.
type publishedServiceApplyOutput struct {
	ConfigKey              string `json:"config_key"`
	PlanID                 string `json:"plan_id"`
	Status                 string `json:"status"`
	Noop                   bool   `json:"noop,omitempty"`
	ServiceRef             string `json:"service_ref"`
	Version                string `json:"version"`
	ParentServiceID        string `json:"parent_service_id,omitempty"`
	ParentServiceVersionID string `json:"parent_service_version_id,omitempty"`
	SourceHash             string `json:"source_hash"`
}

// applyPublishedServiceVersion publishes a reviewed v2 service(...) envelope via POST /services/publish with receipt digest binding.
func applyPublishedServiceVersion(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt) (publishedServiceApplyOutput, error) {
	rawProject, err := encodeProjectEnvelope(cfg)
	// Fail before opening any network request if the v2 project envelope is missing or unencodable.
	if err != nil {
		return publishedServiceApplyOutput{}, err
	}
	name, ver := unifiedAppIdentity(cfg)
	resp, err := client.PublishService(api.PublishServiceRequest{
		ConfigKey:     cfg.ConfigKey,
		OwnerTeamSlug: strings.TrimSpace(receipt.OwnerTeam),
		PlanID:        receipt.PlanID,
		PlanDigest:    receipt.PlanID,
		SourceHash:    receipt.SourceHash,
		Project:       rawProject,
	})
	// Surface authoritative Engine conflict/digest/validation rejections directly.
	if err != nil {
		return publishedServiceApplyOutput{}, fmt.Errorf("failed to publish service %s: %w", firstNonEmptyTrimmed(name, cfg.ConfigKey), err)
	}
	status := "published"
	// Preserve plan-proven idempotent no-op status when the exact immutable release already existed.
	if receipt.Noop {
		status = "noop"
	}
	return publishedServiceApplyOutput{
		ConfigKey:              cfg.ConfigKey,
		PlanID:                 receipt.PlanID,
		Status:                 status,
		Noop:                   receipt.Noop,
		ServiceRef:             firstNonEmptyTrimmed(resp.ServiceRef, name),
		Version:                firstNonEmptyTrimmed(resp.Version, ver),
		ParentServiceID:        resp.ParentServiceID,
		ParentServiceVersionID: resp.ParentServiceVersionID,
		SourceHash:             firstNonEmptyTrimmed(resp.SourceHash, receipt.SourceHash),
	}, nil
}

// applyPreparedPublishedService publishes one v2 service(...) root and prints human-readable confirmation.
func applyPreparedPublishedService(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt) error {
	result, err := applyPublishedServiceVersion(client, cfg, receipt)
	// Abort before printing confirmation whenever Engine rejects publication.
	if err != nil {
		return err
	}
	printPublishedServiceApplyResult(os.Stdout, result)
	return nil
}

// printPublishedServiceApplyResult renders human-readable published service metadata and distinguishes idempotent no-ops.
func printPublishedServiceApplyResult(out io.Writer, result publishedServiceApplyOutput) {
	// Distinguish idempotent re-applies from newly persisted service extensions in human output.
	if result.Noop {
		fmt.Fprintf(out, "Published service %s (version %s) is already up to date (no changes).\n", result.ServiceRef, result.Version)
	} else {
		fmt.Fprintf(out, "Published service %s (version %s).\n", result.ServiceRef, result.Version)
	}
	// Display parent service lineage when returned by Engine.
	if result.ParentServiceID != "" {
		fmt.Fprintf(out, "  Parent service ID: %s (version %s)\n", result.ParentServiceID, result.ParentServiceVersionID)
	}
	// Display the immutable source digest pinned on the published extension.
	if result.SourceHash != "" {
		fmt.Fprintf(out, "  Source hash: %s\n", result.SourceHash)
	}
}

// applyPublishedServiceConfigsJSON publishes service(...) configs and emits a structured JSON receipt array.
func applyPublishedServiceConfigsJSON(client *api.Client, prepared []preparedConfigApply, opts applyOptions) error {
	return applyPreparedConfigsJSON(prepared, opts, configfile.KindPublishedService, "structured service apply requires only published_service configs", func(item preparedConfigApply) (publishedServiceApplyOutput, bool, error) {
		result, err := applyPublishedServiceVersion(client, item.config, item.receipt)
		return result, !item.receipt.Noop, err
	})
}
