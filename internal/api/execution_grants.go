package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	executionGrantsBasePath = "/v1/grants"
	grantConfigPlanPath     = "/grant-config/plan"
	grantConfigApplyPath    = "/grant-config/apply"
)

const (
	executionGrantApprovalGraphQLFields = `
		id grant_id change_request_id service_id service_slug app_family_id app_slug
		approving_team_id approving_team_slug approving_team_name scope_digest status
		decided_by_subject decision_reason decided_at created_at
	`
	executionGrantChangeRequestGraphQLFields = `
		id grant_id base_grant_rev proposed_spec proposed_scope_digest status
		requested_by_subject created_at resolved_at
		approvals {` + executionGrantApprovalGraphQLFields + `}
	`
	executionGrantGraphQLFields = `
		id name principal_id grant_rev owner_subject_id owner_team_id default_bucket_id
		service_buckets webhook_buckets allowed_operations version_pins
		allowed_events allowed_transports binding_mode actor_mode
		default_ttl_sec max_ttl_sec cap_ttl_to_subject_exp
		allow_static_tokens allow_developer_mint can_delegate max_child_ttl_sec
		rate_limit_rpm concurrency_limit approval_status scope_digest
		revoked_at revoked_by_subject created_at updated_at
		oidc_bindings {
			id grant_id oidc_provider_id provider_name provider_issuer name
			claim_rules actor_provider_id actor_expected_audience
			actor_claim_rules actor_end_user_ref_claim max_ttl_override_sec enabled
			created_by_subject created_at updated_at
		}
		fixed_bindings {
			service_id auth_name auth_connection_id resource_id created_at
		}
		approvals {` + executionGrantApprovalGraphQLFields + `}
		pending_change_request {` + executionGrantChangeRequestGraphQLFields + `}
	`
)

var (
	errExecutionGrantNotFound = &APIError{
		Code:        "execution_grant_not_found",
		Message:     "The requested execution grant was not found",
		Category:    "not_found",
		Retryable:   false,
		Remediation: "Run `fused-cli grant list` to inspect available execution grants.",
	}
	errExecutionGrantMalformed = &APIError{
		Code:        "execution_grant_response_malformed",
		Message:     "Fused returned a malformed execution grant response",
		Category:    "dependency",
		Retryable:   false,
		Remediation: "Verify Engine compatibility and retry.",
	}
	errGrantConfigPlanMalformed = &APIError{
		Code:        "grant_config_plan_response_malformed",
		Message:     "Fused returned a malformed grant config plan response",
		Category:    "dependency",
		Retryable:   false,
		Remediation: "Verify Engine compatibility and retry.",
	}
	errGrantApprovalsMalformed = &APIError{
		Code:        "grant_approvals_response_malformed",
		Message:     "Fused returned a malformed grant approvals response",
		Category:    "dependency",
		Retryable:   false,
		Remediation: "Verify Engine compatibility and retry.",
	}
	errMintedTokenMalformed = &APIError{
		Code:        "minted_token_response_malformed",
		Message:     "Fused returned a malformed minted token response",
		Category:    "dependency",
		Retryable:   false,
		Remediation: "Verify Engine compatibility and retry.",
	}
)

// ClaimRule expresses one non-regex declarative JWT claim predicate attached to a Grant OIDC trust binding.
type ClaimRule struct {
	Claim  string   `json:"claim,omitempty"`
	Path   []string `json:"path,omitempty"`
	Op     string   `json:"op"`
	Value  any      `json:"value,omitempty"`
	Values []any    `json:"values,omitempty"`
}

// GrantFixedBinding pins one outbound OAuth connection (and optional active resource) on a fixed-mode Grant.
type GrantFixedBinding struct {
	GrantID          uuid.UUID  `json:"grant_id,omitempty"`
	ServiceID        uuid.UUID  `json:"service_id"`
	AuthName         string     `json:"auth_name"`
	AuthConnectionID uuid.UUID  `json:"auth_connection_id"`
	ResourceID       *uuid.UUID `json:"resource_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at,omitempty"`
}

// GrantOIDCBinding represents one OIDC workload/actor trust binding persisted on an Execution Grant.
type GrantOIDCBinding struct {
	ID                    uuid.UUID   `json:"id"`
	GrantID               uuid.UUID   `json:"grant_id"`
	OIDCProviderID        uuid.UUID   `json:"oidc_provider_id"`
	ProviderName          string      `json:"provider_name,omitempty"`
	ProviderIssuer        string      `json:"provider_issuer,omitempty"`
	Name                  string      `json:"name"`
	ClaimRules            []ClaimRule `json:"claim_rules"`
	ActorProviderID       *uuid.UUID  `json:"actor_provider_id,omitempty"`
	ActorProviderName     string      `json:"actor_provider_name,omitempty"`
	ActorExpectedAudience string      `json:"actor_expected_audience,omitempty"`
	ActorClaimRules       []ClaimRule `json:"actor_claim_rules,omitempty"`
	ActorEndUserRefClaim  string      `json:"actor_end_user_ref_claim"`
	MaxTTLOverrideSec     *int        `json:"max_ttl_override_sec,omitempty"`
	Enabled               bool        `json:"enabled"`
	CreatedBySubject      *uuid.UUID  `json:"created_by_subject,omitempty"`
	CreatedAt             time.Time   `json:"created_at"`
	UpdatedAt             time.Time   `json:"updated_at"`
}

// GrantServiceApproval records one owning-team approval gate (for a locked service or Capability App) on an Execution Grant or staged change request.
type GrantServiceApproval struct {
	ID                uuid.UUID  `json:"id"`
	GrantID           uuid.UUID  `json:"grant_id"`
	ChangeRequestID   *uuid.UUID `json:"change_request_id,omitempty"`
	ServiceID         *uuid.UUID `json:"service_id,omitempty"`
	ServiceSlug       string     `json:"service_slug,omitempty"`
	AppFamilyID       *uuid.UUID `json:"app_family_id,omitempty"`
	AppSlug           string     `json:"app_slug,omitempty"`
	ApprovingTeamID   uuid.UUID  `json:"approving_team_id"`
	ApprovingTeamSlug string     `json:"approving_team_slug,omitempty"`
	ApprovingTeamName string     `json:"approving_team_name,omitempty"`
	ScopeDigest       string     `json:"scope_digest"`
	Status            string     `json:"status"`
	DecidedBySubject  *uuid.UUID `json:"decided_by_subject,omitempty"`
	DecisionReason    string     `json:"decision_reason,omitempty"`
	DecidedAt         *time.Time `json:"decided_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

// GrantChangeRequest represents one zero-downtime staged widening diff awaiting service-owner team approval.
type GrantChangeRequest struct {
	ID                  uuid.UUID              `json:"id"`
	GrantID             uuid.UUID              `json:"grant_id"`
	BaseGrantRev        int64                  `json:"base_grant_rev"`
	ProposedSpec        json.RawMessage        `json:"proposed_spec,omitempty"`
	ProposedScopeDigest string                 `json:"proposed_scope_digest,omitempty"`
	Status              string                 `json:"status"`
	RequestedBySubject  *uuid.UUID             `json:"requested_by_subject,omitempty"`
	CreatedAt           time.Time              `json:"created_at,omitempty"`
	ResolvedAt          *time.Time             `json:"resolved_at,omitempty"`
	Approvals           []GrantServiceApproval `json:"approvals,omitempty"`
}

// ExecutionGrant is the wire representation of a secret-free Fused Execution Grant matching store.ExecutionGrant.
type ExecutionGrant struct {
	ID                   uuid.UUID              `json:"id"`
	Name                 string                 `json:"name"`
	PrincipalID          uuid.UUID              `json:"principal_id"`
	GrantRev             int64                  `json:"grant_rev"`
	OwnerSubjectID       *uuid.UUID             `json:"owner_subject_id,omitempty"`
	OwnerTeamID          *uuid.UUID             `json:"owner_team_id,omitempty"`
	DefaultBucketID      *uuid.UUID             `json:"default_bucket_id,omitempty"`
	ServiceBuckets       map[string]string      `json:"service_buckets"`
	WebhookBuckets       map[string]string      `json:"webhook_buckets"`
	AllowedOperations    []string               `json:"allowed_operations"`
	VersionPins          map[string]string      `json:"version_pins"`
	AllowedEvents        []string               `json:"allowed_events"`
	AllowedTransports    []string               `json:"allowed_transports"`
	BindingMode          string                 `json:"binding_mode"`
	ActorMode            string                 `json:"actor_mode"`
	DefaultTTLSec        int                    `json:"default_ttl_sec"`
	MaxTTLSec            int                    `json:"max_ttl_sec"`
	CapTTLToSubjectExp   bool                   `json:"cap_ttl_to_subject_exp"`
	AllowStaticTokens    bool                   `json:"allow_static_tokens"`
	AllowDeveloperMint   bool                   `json:"allow_developer_mint"`
	CanDelegate          bool                   `json:"can_delegate"`
	MaxChildTTLSec       *int                   `json:"max_child_ttl_sec,omitempty"`
	RateLimitRPM         *int                   `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit     *int                   `json:"concurrency_limit,omitempty"`
	ApprovalStatus       string                 `json:"approval_status"`
	ScopeDigest          string                 `json:"scope_digest"`
	RevokedAt            *time.Time             `json:"revoked_at,omitempty"`
	RevokedBySubject     *uuid.UUID             `json:"revoked_by_subject,omitempty"`
	CreatedAt            time.Time              `json:"created_at"`
	UpdatedAt            time.Time              `json:"updated_at"`
	FixedBindings        []GrantFixedBinding    `json:"fixed_bindings,omitempty"`
	OIDCBindings         []GrantOIDCBinding     `json:"oidc_bindings"`
	Approvals            []GrantServiceApproval `json:"approvals"`
	PendingChangeRequest *GrantChangeRequest    `json:"pending_change_request,omitempty"`
}

// ExecutionGrantCreateRequest is the control-plane payload for POST /v1/grants matching Engine's ExecutionGrantWriteRequest.
type ExecutionGrantCreateRequest struct {
	Name               string                       `json:"name"`
	OwnerTeamID        string                       `json:"owner_team_id,omitempty"`
	DefaultBucketID    *uuid.UUID                   `json:"default_bucket_id,omitempty"`
	DefaultBucket      string                       `json:"default_bucket,omitempty"`
	ServiceBuckets     map[string]string            `json:"service_buckets,omitempty"`
	WebhookBuckets     map[string]string            `json:"webhook_buckets,omitempty"`
	Allow              []string                     `json:"allow,omitempty"`
	VersionPins        map[string]string            `json:"version_pins,omitempty"`
	Events             []string                     `json:"events,omitempty"`
	Transports         []string                     `json:"transports,omitempty"`
	BindingMode        string                       `json:"binding_mode,omitempty"`
	Bindings           []ExecutionTokenBindingInput `json:"bindings,omitempty"`
	ActorMode          string                       `json:"actor_mode,omitempty"`
	DefaultTTLSec      *int                         `json:"default_ttl_sec,omitempty"`
	MaxTTLSec          *int                         `json:"max_ttl_sec,omitempty"`
	CapTTLToSubjectExp *bool                        `json:"cap_ttl_to_subject_exp,omitempty"`
	AllowStaticTokens  *bool                        `json:"allow_static_tokens,omitempty"`
	AllowDeveloperMint *bool                        `json:"allow_developer_mint,omitempty"`
	CanDelegate        *bool                        `json:"can_delegate,omitempty"`
	MaxChildTTLSec     *int                         `json:"max_child_ttl_sec,omitempty"`
	RateLimitRPM       *int                         `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit   *int                         `json:"concurrency_limit,omitempty"`
}

// GrantOIDCBindingCreateRequest is the control-plane payload for POST /v1/grants/{id}/oidc-bindings.
type GrantOIDCBindingCreateRequest struct {
	Name                  string      `json:"name"`
	OIDCProviderID        string      `json:"oidc_provider_id"`
	ClaimRules            []ClaimRule `json:"claim_rules"`
	ActorProviderID       string      `json:"actor_provider_id,omitempty"`
	ActorExpectedAudience string      `json:"actor_expected_audience,omitempty"`
	ActorClaimRules       []ClaimRule `json:"actor_claim_rules,omitempty"`
	ActorEndUserRefClaim  string      `json:"actor_end_user_ref_claim,omitempty"`
	MaxTTLOverrideSec     *int        `json:"max_ttl_override_sec,omitempty"`
	Enabled               *bool       `json:"enabled,omitempty"`
}

// GrantOIDCBindingCreatedResponse is the HTTP 201 envelope returned by POST /v1/grants/{id}/oidc-bindings.
type GrantOIDCBindingCreatedResponse struct {
	Binding *GrantOIDCBinding `json:"binding"`
	Grant   *ExecutionGrant   `json:"grant"`
}

// GrantOIDCBindingPendingResponse is the HTTP 202 envelope returned when attaching an OIDC binding
// widens an approved locked-service Grant and requires staged team re-approval.
type GrantOIDCBindingPendingResponse struct {
	Status        string              `json:"status"`
	Staged        bool                `json:"staged,omitempty"`
	ChangeRequest *GrantChangeRequest `json:"change_request,omitempty"`
	Grant         *ExecutionGrant     `json:"grant,omitempty"`
}

// BindGrantOIDCResult distinguishes immediate OIDC binding attachment (HTTP 201)
// from staged widening approval requests (HTTP 202).
type BindGrantOIDCResult struct {
	Binding         *GrantOIDCBinding
	Grant           *ExecutionGrant
	ChangeRequest   *GrantChangeRequest
	PendingApproval bool
	Staged          bool
	Status          string
}

// GrantApprovalsResponse is the payload returned by GET /v1/grants/{id}/approvals.
type GrantApprovalsResponse struct {
	GrantID              uuid.UUID              `json:"grant_id"`
	GrantName            string                 `json:"grant_name,omitempty"`
	ApprovalStatus       string                 `json:"approval_status"`
	GrantRev             int64                  `json:"grant_rev,omitempty"`
	ScopeDigest          string                 `json:"scope_digest,omitempty"`
	Approvals            []GrantServiceApproval `json:"approvals"`
	PendingChangeRequest *GrantChangeRequest    `json:"pending_change_request,omitempty"`
}

// GrantApprovalDecisionRequest is the request body for approve/reject/revoke approval endpoints.
type GrantApprovalDecisionRequest struct {
	Service         string `json:"service,omitempty"`
	App             string `json:"app,omitempty"`
	Team            string `json:"team,omitempty"`
	Reason          string `json:"reason,omitempty"`
	ChangeRequestID string `json:"change_request_id,omitempty"`
}

// GrantConfigPlanRequest is the HTTP payload accepted by POST /grant-config/plan.
type GrantConfigPlanRequest struct {
	ConfigKey string          `json:"config_key,omitempty"`
	Config    json.RawMessage `json:"config"`
}

// GrantConfigPlanResponse is the JSON payload returned by POST /grant-config/plan.
type GrantConfigPlanResponse struct {
	PlanID                string                  `json:"plan_id"`
	PlanRevision          int                     `json:"plan_revision,omitempty"`
	ConfigKey             string                  `json:"config_key"`
	SourceHash            string                  `json:"source_hash"`
	BaseGeneration        int                     `json:"base_generation,omitempty"`
	Name                  string                  `json:"name,omitempty"`
	Action                string                  `json:"action,omitempty"`
	RequiresApprovalTeams []string                `json:"requires_approval_teams,omitempty"`
	Changes               []string                `json:"changes,omitempty"`
	Summary               map[string]any          `json:"summary,omitempty"`
	Actions               []map[string]any        `json:"actions,omitempty"`
	Warnings              []string                `json:"warnings,omitempty"`
	Blockers              []string                `json:"blockers,omitempty"`
	Notifications         NotificationInbox       `json:"notifications,omitempty"`
	RequiredPermissions   []PermissionRequirement `json:"required_permissions,omitempty"`
}

// GrantConfigApplyRequest is the HTTP payload accepted by POST /grant-config/apply.
type GrantConfigApplyRequest struct {
	PlanID       string `json:"plan_id"`
	PlanRevision int    `json:"plan_revision,omitempty"`
	SourceHash   string `json:"source_hash"`
}

// GrantConfigApplyResponse carries either an immediately applied Grant (HTTP 200/201)
// or a zero-downtime staged widening approval response (HTTP 202).
type GrantConfigApplyResponse struct {
	Status          string              `json:"status"`
	PlanID          string              `json:"plan_id,omitempty"`
	Staged          bool                `json:"staged,omitempty"`
	PendingApproval bool                `json:"pending_approval,omitempty"`
	Grant           *ExecutionGrant     `json:"grant,omitempty"`
	ChangeRequest   *GrantChangeRequest `json:"change_request,omitempty"`
	GrantID         string              `json:"grant_id,omitempty"`
	GrantName       string              `json:"grant_name,omitempty"`
}

// GrantMintRequest holds optional monotonic narrowing parameters sent to POST /v1/grants/{id}/mint.
type GrantMintRequest struct {
	Name             string            `json:"name,omitempty"`
	Allow            []string          `json:"allow,omitempty"`
	Events           []string          `json:"events,omitempty"`
	Transports       []string          `json:"transports,omitempty"`
	ExpiresIn        *int64            `json:"expires_in,omitempty"`
	RateLimitRPM     *int              `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit *int              `json:"concurrency_limit,omitempty"`
	VersionPins      map[string]string `json:"version_pins,omitempty"`
}

// MintedTokenResponse is the RFC 8693 compatible response returned by POST /v1/grants/{id}/mint.
type MintedTokenResponse struct {
	AccessToken     string    `json:"access_token"`
	IssuedTokenType string    `json:"issued_token_type,omitempty"`
	TokenType       string    `json:"token_type"`
	ExpiresIn       int64     `json:"expires_in"`
	ExpiresAt       time.Time `json:"expires_at"`
	Scope           string    `json:"scope,omitempty"`
	TokenID         uuid.UUID `json:"token_id"`
	GrantID         uuid.UUID `json:"grant_id"`
	GrantRev        int64     `json:"grant_rev"`
	PrincipalID     uuid.UUID `json:"principal_id"`
	CanDelegate     bool      `json:"can_delegate"`
}

// CreateExecutionGrant creates a secret-free Execution Grant via POST /v1/grants.
func (c *Client) CreateExecutionGrant(ctx context.Context, input ExecutionGrantCreateRequest) (*ExecutionGrant, error) {
	normalized, err := validateExecutionGrantCreateRequest(input)
	// Reject invalid grant names, empty scopes, actor/binding modes, or TTL inversions locally.
	if err != nil {
		return nil, err
	}

	raw, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodPost, executionGrantsBasePath, normalized, "create execution grant")
	// Propagate authorization, validation, and transport failures directly.
	if err != nil {
		return nil, err
	}
	// Creation returns 201 Created (or 200 OK); fail closed on empty 204 or unexpected 2xx codes.
	if status != http.StatusCreated && status != http.StatusOK {
		return nil, errExecutionGrantMalformed
	}
	return decodeExecutionGrant(raw)
}

// ListExecutionGrants lists workspace Execution Grants via Engine GraphQL (`executionGrants`).
func (c *Client) ListExecutionGrants(ctx context.Context) ([]ExecutionGrant, error) {
	const query = `query ListExecutionGrants { executionGrants {` + executionGrantGraphQLFields + `} }`
	var resp struct {
		ExecutionGrants []ExecutionGrant `json:"executionGrants"`
	}
	// Transport, redirect, resolver, or authorization failures must never render as an empty grant inventory.
	if err := c.doEngineGraphQLControlRequest(ctx, query, nil, &resp, "list execution grants"); err != nil {
		return nil, err
	}
	// Require an explicit non-nil executionGrants slice so unrelated GraphQL objects fail closed.
	if resp.ExecutionGrants == nil {
		return nil, errExecutionGrantMalformed
	}
	for i := range resp.ExecutionGrants {
		// Validate every decoded grant record before returning it to CLI renderers.
		if !validateExecutionGrant(&resp.ExecutionGrants[i]) {
			return nil, errExecutionGrantMalformed
		}
		normalizeExecutionGrant(&resp.ExecutionGrants[i])
	}
	return resp.ExecutionGrants, nil
}

// GetExecutionGrant loads one Execution Grant by name or UUID via Engine GraphQL (`executionGrant(ref: $ref)`).
func (c *Client) GetExecutionGrant(ctx context.Context, grantRef string) (*ExecutionGrant, error) {
	validRef, err := validateControlPathRef("grant-name-or-id", grantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references before executing the query.
	if err != nil {
		return nil, err
	}
	const query = `query GetExecutionGrant($ref: String!) { executionGrant(ref: $ref) {` + executionGrantGraphQLFields + `} }`
	var resp struct {
		ExecutionGrant json.RawMessage `json:"executionGrant"`
	}
	// Propagate not-found, authorization, redirect, and transport errors without fabricating metadata.
	if err := c.doEngineGraphQLControlRequest(ctx, query, map[string]any{"ref": validRef}, &resp, "get execution grant"); err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(resp.ExecutionGrant)
	// Missing field key in GraphQL data fails closed as a malformed response.
	if len(trimmed) == 0 {
		return nil, errExecutionGrantMalformed
	}
	// Engine resolves missing nullable single-grant lookups explicitly to GraphQL null.
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, errExecutionGrantNotFound
	}
	var grant ExecutionGrant
	// Require a valid ExecutionGrant document from the resolver.
	if err := json.Unmarshal(trimmed, &grant); err != nil || !validateExecutionGrant(&grant) {
		return nil, errExecutionGrantMalformed
	}
	normalizeExecutionGrant(&grant)
	return &grant, nil
}

// DeleteExecutionGrant deletes one Execution Grant by name or UUID via DELETE /v1/grants/{id}.
func (c *Client) DeleteExecutionGrant(ctx context.Context, grantRef string) error {
	validRef, err := validateControlPathRef("grant-name-or-id", grantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references before issuing a destructive mutation.
	if err != nil {
		return err
	}
	path := executionGrantsBasePath + "/" + url.PathEscape(validRef)
	_, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodDelete, path, nil, "delete execution grant")
	// Transport or HTTP errors mean deletion cannot be treated as committed.
	if err != nil {
		return err
	}
	// Engine returns 200 OK (or 204 No Content) on deletion; fail closed otherwise.
	if status != http.StatusOK && status != http.StatusNoContent {
		return errExecutionGrantMalformed
	}
	return nil
}

// RevokeExecutionGrant revokes one Execution Grant (bumping grant_rev and terminating live sessions) via POST /v1/grants/{id}/revoke.
func (c *Client) RevokeExecutionGrant(ctx context.Context, grantRef string) (*ExecutionGrant, error) {
	validRef, err := validateControlPathRef("grant-name-or-id", grantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally.
	if err != nil {
		return nil, err
	}
	path := executionGrantsBasePath + "/" + url.PathEscape(validRef) + "/revoke"
	raw, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodPost, path, nil, "revoke execution grant")
	// Propagate revocation failures so operators never assume live sessions were terminated.
	if err != nil {
		return nil, err
	}
	// Grant revocation returns 200 OK with the updated revoked ExecutionGrant record.
	if status != http.StatusOK {
		return nil, errExecutionGrantMalformed
	}
	return decodeExecutionGrant(raw)
}

// BindGrantOIDC attaches an OIDC workload/actor trust binding via POST /v1/grants/{id}/oidc-bindings.
// It distinguishes immediate attachment (HTTP 201) from staged widening re-approval (HTTP 202).
func (c *Client) BindGrantOIDC(ctx context.Context, grantRef string, input GrantOIDCBindingCreateRequest) (*BindGrantOIDCResult, error) {
	validGrant, err := validateControlPathRef("grant-name-or-id", grantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally.
	if err != nil {
		return nil, err
	}
	normalized, err := validateGrantOIDCBindingCreateRequest(input)
	// Enforce non-empty claim rules and valid provider/actor fields fail-closed before dialing Engine.
	if err != nil {
		return nil, err
	}

	path := executionGrantsBasePath + "/" + url.PathEscape(validGrant) + "/oidc-bindings"
	raw, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodPost, path, normalized, "bind OIDC provider to grant")
	// Propagate validation, confused-deputy rejection, authorization, and transport errors directly.
	if err != nil {
		return nil, err
	}

	// Distinguish immediate binding creation (201/200) from staged locked-service widening (202).
	switch status {
	case http.StatusAccepted:
		return decodePendingGrantOIDCBinding(raw)
	case http.StatusCreated, http.StatusOK:
		return decodeCreatedGrantOIDCBinding(raw)
	default:
		return nil, errExecutionGrantMalformed
	}
}

// UnbindGrantOIDC removes one OIDC trust binding via DELETE /v1/grants/{id}/oidc-bindings/{binding_id}.
func (c *Client) UnbindGrantOIDC(ctx context.Context, grantRef, bindingRef string) error {
	validGrant, err := validateControlPathRef("grant-name-or-id", grantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references before mutating trust bindings.
	if err != nil {
		return err
	}
	validBinding, err := validateControlPathRef("binding-id", bindingRef)
	// Reject blank, nil-UUID, or path-unsafe binding identifiers locally.
	if err != nil {
		return err
	}

	path := executionGrantsBasePath + "/" + url.PathEscape(validGrant) + "/oidc-bindings/" + url.PathEscape(validBinding)
	_, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodDelete, path, nil, "unbind OIDC provider from grant")
	// Transport or HTTP errors mean the trust binding may still be active.
	if err != nil {
		return err
	}
	// Engine returns 200 OK (or 204 No Content) on removal; fail closed otherwise.
	if status != http.StatusOK && status != http.StatusNoContent {
		return errExecutionGrantMalformed
	}
	return nil
}

// GetGrantApprovals fetches per-service approval gates and any pending widening change request via Engine GraphQL (`executionGrantApprovals`).
func (c *Client) GetGrantApprovals(ctx context.Context, grantRef string) (*GrantApprovalsResponse, error) {
	validGrant, err := validateControlPathRef("grant-name-or-id", grantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally.
	if err != nil {
		return nil, err
	}
	const query = `query GetExecutionGrantApprovals($grant: String!) {
		executionGrantApprovals(grant: $grant) {
			grant_id grant_name grant_rev approval_status scope_digest
			approvals {` + executionGrantApprovalGraphQLFields + `}
			pending_change_request {` + executionGrantChangeRequestGraphQLFields + `}
		}
	}`
	var resp struct {
		ExecutionGrantApprovals *GrantApprovalsResponse `json:"executionGrantApprovals"`
	}
	// Propagate lookup, authorization, redirect, and transport failures directly.
	if err := c.doEngineGraphQLControlRequest(ctx, query, map[string]any{"grant": validGrant}, &resp, "get grant approvals"); err != nil {
		return nil, err
	}
	return validateGrantApprovalsResponse(resp.ExecutionGrantApprovals)
}

// ApproveGrantService records a service-owner approval via POST /v1/grants/{id}/approvals/{service_id}/approve.
func (c *Client) ApproveGrantService(ctx context.Context, grantRef, serviceRef string, input GrantApprovalDecisionRequest) (*ExecutionGrant, error) {
	input.Service = serviceRef
	return c.ApproveGrant(ctx, grantRef, input)
}

// RejectGrantService records a service-owner rejection via POST /v1/grants/{id}/approvals/{service_id}/reject.
func (c *Client) RejectGrantService(ctx context.Context, grantRef, serviceRef string, input GrantApprovalDecisionRequest) (*ExecutionGrant, error) {
	input.Service = serviceRef
	return c.RejectGrant(ctx, grantRef, input)
}

// RevokeGrantServiceApproval withdraws a service-owner approval (instant kill) via POST /v1/grants/{id}/approvals/{service_id}/revoke.
func (c *Client) RevokeGrantServiceApproval(ctx context.Context, grantRef, serviceRef, reason string) (*ExecutionGrant, error) {
	return c.RevokeGrantApproval(ctx, grantRef, GrantApprovalDecisionRequest{
		Service: serviceRef,
		Reason:  strings.TrimSpace(reason),
	})
}

// ApproveGrant records an approval via the per-service route (when only Service is set) or POST /v1/grants/{id}/approvals/approve.
func (c *Client) ApproveGrant(ctx context.Context, grantRef string, input GrantApprovalDecisionRequest) (*ExecutionGrant, error) {
	return c.decideGrantApproval(ctx, grantRef, "approve", input)
}

// RejectGrant records a rejection via the per-service route (when only Service is set) or POST /v1/grants/{id}/approvals/reject.
func (c *Client) RejectGrant(ctx context.Context, grantRef string, input GrantApprovalDecisionRequest) (*ExecutionGrant, error) {
	return c.decideGrantApproval(ctx, grantRef, "reject", input)
}

// RevokeGrantApproval withdraws approval (instant kill) via the per-service route (when only Service is set) or POST /v1/grants/{id}/approvals/revoke.
func (c *Client) RevokeGrantApproval(ctx context.Context, grantRef string, input GrantApprovalDecisionRequest) (*ExecutionGrant, error) {
	return c.decideGrantApproval(ctx, grantRef, "revoke", input)
}

// PlanGrantConfig validates and plans a declarative Execution Grant via POST /grant-config/plan without following redirects.
func (c *Client) PlanGrantConfig(ctx context.Context, req GrantConfigPlanRequest) (*GrantConfigPlanResponse, error) {
	trimmedCfg := strings.TrimSpace(string(req.Config))
	// Reject empty or null config documents locally before contacting Engine.
	if trimmedCfg == "" || trimmedCfg == "null" {
		return nil, errors.New("grant config document is required")
	}
	payload := GrantConfigPlanRequest{
		ConfigKey: strings.TrimSpace(req.ConfigKey),
		Config:    req.Config,
	}
	raw, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodPost, grantConfigPlanPath, payload, "plan grant config")
	// Propagate validation, authorization, and transport failures directly with x-api-key scrubbed.
	if err != nil {
		return nil, err
	}
	// Grant planning requires 200 OK (or 201 Created) with a non-empty plan_id.
	if status != http.StatusOK && status != http.StatusCreated {
		return nil, errGrantConfigPlanMalformed
	}
	var out GrantConfigPlanResponse
	// Fail closed if Engine returns malformed JSON or omits the durable plan_id.
	if err := json.Unmarshal(raw, &out); err != nil || strings.TrimSpace(out.PlanID) == "" {
		return nil, errGrantConfigPlanMalformed
	}
	return &out, nil
}

// ApplyGrantConfig commits a reviewed declarative Grant plan via POST /grant-config/apply without following redirects,
// supporting both immediate application (HTTP 200/201) and staged widening approval (HTTP 202).
func (c *Client) ApplyGrantConfig(ctx context.Context, req GrantConfigApplyRequest) (*GrantConfigApplyResponse, error) {
	planID := strings.TrimSpace(req.PlanID)
	sourceHash := strings.TrimSpace(req.SourceHash)
	// Require explicit plan_id and source_hash locally before dispatching a mutation.
	if planID == "" || sourceHash == "" {
		return nil, errors.New("plan_id and source_hash are required to apply a grant plan")
	}
	planRevision := req.PlanRevision
	// Default missing plan revision to 1 matching Engine's strict positive revision check.
	if planRevision <= 0 {
		planRevision = 1
	}
	payload := GrantConfigApplyRequest{
		PlanID:       planID,
		PlanRevision: planRevision,
		SourceHash:   sourceHash,
	}

	raw, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodPost, grantConfigApplyPath, payload, "apply grant config")
	// Propagate authorization, conflict, and transport errors without retrying an uncertain mutation.
	if err != nil {
		return nil, err
	}
	// Admit only immediate application (200/201) or staged widening (202); fail closed on empty 204 or unknown 2xx codes.
	if status != http.StatusOK && status != http.StatusCreated && status != http.StatusAccepted {
		return nil, &APIError{
			Code: "grant_apply_response_invalid", Message: "Fused returned an unexpected grant apply status",
			Category: "indeterminate", Retryable: false, Phase: "apply",
			OperationID: safeErrorMetadataToken(planID), CommitState: "unknown",
		}
	}
	return decodeGrantConfigApplyResponse(raw, status, planID)
}

// decodeGrantConfigApplyResponse validates 200/201 applied and 202 staged widening grant apply envelopes fail-closed.
func decodeGrantConfigApplyResponse(raw []byte, status int, planID string) (*GrantConfigApplyResponse, error) {
	var out GrantConfigApplyResponse
	// Malformed JSON after Engine accepted an apply request leaves commit state indeterminate.
	if err := json.Unmarshal(raw, &out); err != nil || strings.TrimSpace(out.Status) == "" {
		return nil, &APIError{
			Code: "grant_apply_response_invalid", Message: "Fused returned an invalid grant apply response",
			Category: "indeterminate", Retryable: false, Phase: "apply",
			OperationID: safeErrorMetadataToken(planID), CommitState: "unknown", cause: err,
		}
	}
	// Validate optional embedded Grant metadata when Engine returned the persisted Grant record.
	if out.Grant != nil {
		// Reject corrupted or nil-UUID grant snapshots inside apply receipts.
		if !validateExecutionGrant(out.Grant) {
			return nil, errExecutionGrantMalformed
		}
		normalizeExecutionGrant(out.Grant)
	}
	// Reject explicit all-zero nil UUIDs on staged change requests.
	if out.ChangeRequest != nil && out.ChangeRequest.ID == uuid.Nil {
		return nil, errExecutionGrantMalformed
	}
	// Preserve submitted plan_id when Engine omits plan_id from its apply envelope.
	if out.PlanID == "" {
		out.PlanID = planID
	}
	// Mark pending_approval explicitly on HTTP 202 staged widening responses or pending_approval status.
	if status == http.StatusAccepted || out.Status == "pending_approval" {
		out.PendingApproval = true
	}
	return &out, nil
}

// MintGrantToken mints a short-lived Ed25519 runtime JWT for an approved Grant via POST /v1/grants/{id}/mint.
func (c *Client) MintGrantToken(ctx context.Context, grantRef string, input GrantMintRequest) (*MintedTokenResponse, error) {
	validGrant, err := validateControlPathRef("grant-name-or-id", grantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references before minting.
	if err != nil {
		return nil, err
	}
	// Validate optional narrowing ceilings locally so non-positive limits fail fast.
	if err := validateGrantMintRequest(input); err != nil {
		return nil, err
	}

	path := executionGrantsBasePath + "/" + url.PathEscape(validGrant) + "/mint"
	raw, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodPost, path, input, "mint grant token")
	// Propagate developer-mint denials, unapproved grant errors, and transport failures fail-closed.
	if err != nil {
		return nil, err
	}
	// Minting returns 200 OK (or 201 Created) with a signed runtime access_token envelope.
	if status != http.StatusOK && status != http.StatusCreated {
		return nil, errMintedTokenMalformed
	}
	return decodeMintedTokenResponse(raw)
}

// FetchGrantCatalog fetches the grant-scoped flat catalog via GET /v1/grants/{id}/catalog
// authenticated with control-plane credentials (enabling zero-static-token `fused-cli sync --grant`).
func (c *Client) FetchGrantCatalog(ctx context.Context, grantRef string) (*CatalogResponse, error) {
	validGrant, err := validateControlPathRef("grant-name-or-id", grantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally.
	if err != nil {
		return nil, err
	}
	path := executionGrantsBasePath + "/" + url.PathEscape(validGrant) + "/catalog"
	raw, status, err := c.doControlPlaneJSONRequestWithLimit(ctx, http.MethodGet, path, nil, "fetch grant catalog", maxRuntimeCatalogResponseBytes)
	// Propagate authorization, lookup, and transport errors without fabricating an empty catalog.
	if err != nil {
		return nil, err
	}
	// Grant catalog discovery requires 200 OK carrying the exact CatalogResponse contract.
	if status != http.StatusOK {
		return nil, errCatalogResponseMalformed
	}
	var catalog CatalogResponse
	// Reuse CatalogResponse's strict dual-case schema validation fail-closed.
	if err := json.Unmarshal(raw, &catalog); err != nil {
		return nil, errCatalogResponseMalformed
	}
	return &catalog, nil
}

// decideGrantApproval validates target selectors and dispatches approve, reject, or revoke mutations to either
// the per-service route (when only Service is given) or the unified /v1/grants/{id}/approvals/{action} route.
func (c *Client) decideGrantApproval(ctx context.Context, grantRef, action string, input GrantApprovalDecisionRequest) (*ExecutionGrant, error) {
	validGrant, err := validateControlPathRef("grant-name-or-id", grantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references before mutating approval state.
	if err != nil {
		return nil, err
	}

	var validService, validApp, validTeam string
	// Validate optional service selector locally when supplied.
	if strings.TrimSpace(input.Service) != "" {
		validService, err = validateServiceOwnerRef(input.Service)
		// Reject nil UUIDs or path-unsafe service references locally.
		if err != nil {
			return nil, err
		}
	}
	// Validate optional app selector locally when supplied.
	if strings.TrimSpace(input.App) != "" {
		validApp, err = validateControlPathRef("app", input.App)
		// Reject nil UUIDs or path-unsafe app references locally.
		if err != nil {
			return nil, err
		}
	}
	// Validate optional team selector locally when supplied.
	if strings.TrimSpace(input.Team) != "" {
		validTeam, err = validateTeamRef("team", input.Team)
		// Reject nil UUIDs or whitespace-bearing team references locally.
		if err != nil {
			return nil, err
		}
	}

	payload := GrantApprovalDecisionRequest{
		Reason: strings.TrimSpace(input.Reason),
	}
	// Validate optional change_request_id strictly as a non-nil UUID when provided.
	if trimmedCR := strings.TrimSpace(input.ChangeRequestID); trimmedCR != "" {
		parsedCR, crErr := uuid.Parse(trimmedCR)
		// Reject malformed or nil change request UUIDs locally before dispatching.
		if crErr != nil || parsedCR == uuid.Nil {
			return nil, errors.New("change_request_id must be a valid non-nil UUID")
		}
		payload.ChangeRequestID = parsedCR.String()
	}

	// Use the per-service path only for single-segment service refs when targeting one service exclusively;
	// provider-qualified @provider/slug refs contain '/' and travel in the JSON body on the unified route so URL routing stays unambiguous.
	var path string
	if validService != "" && !strings.Contains(validService, "/") && validApp == "" && validTeam == "" {
		path = executionGrantsBasePath + "/" + url.PathEscape(validGrant) + "/approvals/" + url.PathEscape(validService) + "/" + action
	} else {
		payload.Service = validService
		payload.App = validApp
		payload.Team = validTeam
		path = executionGrantsBasePath + "/" + url.PathEscape(validGrant) + "/approvals/" + action
	}

	raw, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodPost, path, payload, action+" grant approval")
	// Propagate approval mutation errors so operators never assume state transitioned.
	if err != nil {
		return nil, err
	}
	// Approval decisions return 200 OK with the updated ExecutionGrant state.
	if status != http.StatusOK {
		return nil, errExecutionGrantMalformed
	}
	return decodeExecutionGrant(raw)
}

// ValidateGrantActorMode validates actor_mode against Engine's closed enum {none, optional, required}.
func ValidateGrantActorMode(raw string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	// Restrict actor_mode strictly to Engine's three supported end-user actor_token enforcement modes.
	switch normalized {
	case "none", "optional", "required":
		return normalized, nil
	default:
		return "", fmt.Errorf("unsupported actor_mode %q: choose none, optional, or required", raw)
	}
}

// ValidateGrantBindingMode validates binding_mode against Engine's closed enum {dynamic, fixed}.
func ValidateGrantBindingMode(raw string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	// Admit only dynamic and fixed connection binding modes.
	switch normalized {
	case "dynamic", "fixed":
		return normalized, nil
	default:
		return "", fmt.Errorf("unsupported binding_mode %q: choose dynamic or fixed", raw)
	}
}

// ValidateClaimRule enforces Fused's non-regex declarative claim predicate invariants locally.
func ValidateClaimRule(rule ClaimRule) error {
	hasClaim := strings.TrimSpace(rule.Claim) != ""
	hasPath := len(rule.Path) > 0
	// Require exactly one of top-level literal claim key or nested path segments to prevent ambiguity.
	if hasClaim == hasPath {
		return errors.New("each claim rule must specify exactly one of claim or path")
	}
	// Reject empty or control-character path segments when using nested path traversal.
	if hasPath {
		for i, seg := range rule.Path {
			// Every nested path segment must be a non-empty key without control runes.
			if strings.TrimSpace(seg) == "" || containsSpaceOrControl(seg) {
				return fmt.Errorf("claim rule path segment %d must be non-empty", i+1)
			}
		}
	}
	// Reject control runes inside literal top-level claim keys.
	if hasClaim && containsSpaceOrControl(rule.Claim) {
		return errors.New("claim rule key must not contain whitespace or control characters")
	}
	// Enforce the closed non-Turing-complete operator set and operator-specific operands.
	switch strings.ToLower(strings.TrimSpace(rule.Op)) {
	case "eq", "contains":
		// Equality and membership containment require a concrete non-nil scalar value.
		if rule.Value == nil {
			return fmt.Errorf("claim rule op %q requires a value", rule.Op)
		}
		// Reject empty string scalar values for eq/contains so blank claims cannot slip through.
		if strVal, ok := rule.Value.(string); ok && strings.TrimSpace(strVal) == "" {
			return fmt.Errorf("claim rule op %q requires a non-empty value", rule.Op)
		}
	case "prefix":
		strVal, ok := rule.Value.(string)
		// Prefix predicates require a non-empty string value.
		if !ok || strings.TrimSpace(strVal) == "" {
			return errors.New(`claim rule op "prefix" requires a non-empty string value`)
		}
	case "in":
		// Set membership requires at least one candidate value and respects Engine's 64-literal bound.
		if len(rule.Values) == 0 || len(rule.Values) > 64 {
			return errors.New(`claim rule op "in" requires between 1 and 64 values`)
		}
	case "exists":
		// Existence checks take no value operand.
		return nil
	default:
		return fmt.Errorf("unsupported claim rule op %q: choose eq, in, contains, prefix, or exists", rule.Op)
	}
	return nil
}

// validateExecutionGrantCreateRequest validates required fields and bounds on POST /v1/grants payloads.
func validateExecutionGrantCreateRequest(input ExecutionGrantCreateRequest) (ExecutionGrantCreateRequest, error) {
	out := input
	out.Name = strings.TrimSpace(input.Name)
	// Every Execution Grant requires a unique non-empty name without whitespace or path delimiters.
	if out.Name == "" || containsSpaceOrControl(out.Name) || strings.ContainsAny(out.Name, "/\\?#") {
		return ExecutionGrantCreateRequest{}, errors.New("grant name must be a non-empty identifier without whitespace or path separators")
	}
	// Grants must authorize at least one operation or webhook event so dead empty grants fail fast.
	if len(out.Allow) == 0 && len(out.Events) == 0 {
		return ExecutionGrantCreateRequest{}, errors.New("at least one allowed operation or event is required")
	}
	// Validate optional owner_team_id as a team slug or non-nil UUID when provided.
	if strings.TrimSpace(input.OwnerTeamID) != "" {
		validTeam, err := validateTeamRef("owner_team_id", input.OwnerTeamID)
		// Reject nil UUIDs or whitespace-bearing team identifiers locally.
		if err != nil {
			return ExecutionGrantCreateRequest{}, err
		}
		out.OwnerTeamID = validTeam
	}
	// Validate optional default_bucket_id UUID and default_bucket slug cleanly, rejecting nil UUIDs and conflicting dual selectors.
	if input.DefaultBucketID != nil {
		// Reject all-zero nil bucket UUIDs locally.
		if *input.DefaultBucketID == uuid.Nil {
			return ExecutionGrantCreateRequest{}, errors.New("default_bucket_id cannot be the nil UUID")
		}
		// Refuse conflicting default_bucket_id and default_bucket values on the same request.
		if strings.TrimSpace(input.DefaultBucket) != "" {
			return ExecutionGrantCreateRequest{}, errors.New("default_bucket_id and default_bucket cannot both be set")
		}
	}
	// Validate optional default_bucket slug when provided.
	if strings.TrimSpace(input.DefaultBucket) != "" {
		validBucket, err := validateControlPathRef("default_bucket", input.DefaultBucket)
		// Reject whitespace or path-unsafe bucket names locally.
		if err != nil {
			return ExecutionGrantCreateRequest{}, err
		}
		out.DefaultBucket = validBucket
	}
	// Validate optional actor_mode against {none, optional, required}.
	if strings.TrimSpace(input.ActorMode) != "" {
		validActor, err := ValidateGrantActorMode(input.ActorMode)
		// Reject unknown actor verification modes fail-closed.
		if err != nil {
			return ExecutionGrantCreateRequest{}, err
		}
		out.ActorMode = validActor
	}
	// Validate optional binding_mode against {dynamic, fixed}.
	if strings.TrimSpace(input.BindingMode) != "" {
		validBinding, err := ValidateGrantBindingMode(input.BindingMode)
		// Reject unknown binding modes fail-closed.
		if err != nil {
			return ExecutionGrantCreateRequest{}, err
		}
		out.BindingMode = validBinding
	}
	// Validate explicit TTL bounds and verify default_ttl_sec never exceeds max_ttl_sec.
	if err := validateGrantCreateBounds(out); err != nil {
		return ExecutionGrantCreateRequest{}, err
	}
	return out, nil
}

// validateGrantCreateBounds checks positive TTL and quota ceilings on Grant creation payloads.
func validateGrantCreateBounds(input ExecutionGrantCreateRequest) error {
	// Reject non-positive explicit default TTL values.
	if input.DefaultTTLSec != nil && *input.DefaultTTLSec <= 0 {
		return errors.New("default_ttl_sec must be a positive number of seconds")
	}
	// Reject non-positive explicit max TTL values.
	if input.MaxTTLSec != nil && *input.MaxTTLSec <= 0 {
		return errors.New("max_ttl_sec must be a positive number of seconds")
	}
	// Enforce default_ttl_sec <= max_ttl_sec locally when both are explicitly specified.
	if input.DefaultTTLSec != nil && input.MaxTTLSec != nil && *input.DefaultTTLSec > *input.MaxTTLSec {
		return errors.New("default_ttl_sec cannot exceed max_ttl_sec")
	}
	// Reject non-positive explicit child TTL caps.
	if input.MaxChildTTLSec != nil && *input.MaxChildTTLSec <= 0 {
		return errors.New("max_child_ttl_sec must be a positive number of seconds")
	}
	// Reject non-positive explicit RPM limits.
	if input.RateLimitRPM != nil && *input.RateLimitRPM <= 0 {
		return errors.New("rate_limit_rpm must be a positive integer")
	}
	// Reject non-positive explicit concurrency limits.
	if input.ConcurrencyLimit != nil && *input.ConcurrencyLimit <= 0 {
		return errors.New("concurrency_limit must be a positive integer")
	}
	return nil
}

// validateGrantOIDCBindingCreateRequest checks binding name, provider references, and claim predicates locally.
func validateGrantOIDCBindingCreateRequest(input GrantOIDCBindingCreateRequest) (GrantOIDCBindingCreateRequest, error) {
	out := input
	out.Name = strings.TrimSpace(input.Name)
	// Every OIDC trust binding requires a unique non-empty name on its parent Grant.
	if out.Name == "" || containsSpaceOrControl(out.Name) {
		return GrantOIDCBindingCreateRequest{}, errors.New("binding name must be a non-empty identifier without whitespace")
	}
	validProvider, err := validateControlPathRef("oidc_provider_id", input.OIDCProviderID)
	// Require an explicit non-empty workload OIDC provider name or non-nil UUID.
	if err != nil {
		return GrantOIDCBindingCreateRequest{}, err
	}
	out.OIDCProviderID = validProvider
	// Enforce Engine's mandatory non-empty claim_rules ceiling (1..32 rules) against confused-deputy bindings.
	if len(input.ClaimRules) == 0 || len(input.ClaimRules) > 32 {
		return GrantOIDCBindingCreateRequest{}, errors.New("claim_rules must contain between 1 and 32 predicates")
	}
	for i, rule := range input.ClaimRules {
		// Validate every workload claim predicate before contacting Engine.
		if err := ValidateClaimRule(rule); err != nil {
			return GrantOIDCBindingCreateRequest{}, fmt.Errorf("claim_rules[%d]: %w", i, err)
		}
	}
	// Validate optional actor_provider_id when end-user actor_token verification is configured.
	if strings.TrimSpace(input.ActorProviderID) != "" {
		validActorProvider, actorErr := validateControlPathRef("actor_provider_id", input.ActorProviderID)
		// Reject nil UUIDs or malformed actor provider references locally.
		if actorErr != nil {
			return GrantOIDCBindingCreateRequest{}, actorErr
		}
		out.ActorProviderID = validActorProvider
	}
	// Validate optional actor claim rules up to Engine's 32-rule bound.
	if len(input.ActorClaimRules) > 32 {
		return GrantOIDCBindingCreateRequest{}, errors.New("actor_claim_rules cannot exceed 32 predicates")
	}
	for i, rule := range input.ActorClaimRules {
		// Validate every actor claim predicate fail-closed.
		if err := ValidateClaimRule(rule); err != nil {
			return GrantOIDCBindingCreateRequest{}, fmt.Errorf("actor_claim_rules[%d]: %w", i, err)
		}
	}
	out.ActorExpectedAudience = strings.TrimSpace(input.ActorExpectedAudience)
	out.ActorEndUserRefClaim = strings.TrimSpace(input.ActorEndUserRefClaim)
	// Reject non-positive explicit max_ttl_override_sec values locally.
	if input.MaxTTLOverrideSec != nil && *input.MaxTTLOverrideSec <= 0 {
		return GrantOIDCBindingCreateRequest{}, errors.New("max_ttl_override_sec must be a positive number of seconds")
	}
	return out, nil
}

// validateGrantMintRequest validates optional narrowing ceilings before sending POST /v1/grants/{id}/mint.
func validateGrantMintRequest(input GrantMintRequest) error {
	// Reject non-positive explicit token lifetimes locally.
	if input.ExpiresIn != nil && *input.ExpiresIn <= 0 {
		return errors.New("expires_in must be a positive number of seconds")
	}
	// Reject non-positive explicit RPM limits locally.
	if input.RateLimitRPM != nil && *input.RateLimitRPM <= 0 {
		return errors.New("rate_limit_rpm must be a positive integer")
	}
	// Reject non-positive explicit concurrency limits locally.
	if input.ConcurrencyLimit != nil && *input.ConcurrencyLimit <= 0 {
		return errors.New("concurrency_limit must be a positive integer")
	}
	return nil
}

// decodeExecutionGrant decodes Engine's canonical {"grant": <ExecutionGrant>} envelope fail-closed.
func decodeExecutionGrant(payload []byte) (*ExecutionGrant, error) {
	var envelope struct {
		Grant *ExecutionGrant `json:"grant"`
	}
	// Engine wraps single-grant responses in {"grant": ...}; reject absent or malformed grant objects fail-closed.
	if err := json.Unmarshal(payload, &envelope); err != nil || !validateExecutionGrant(envelope.Grant) {
		return nil, errExecutionGrantMalformed
	}
	normalizeExecutionGrant(envelope.Grant)
	return envelope.Grant, nil
}

// validateExecutionGrant checks required identity, revision, and non-nil pointer invariants on an ExecutionGrant.
func validateExecutionGrant(grant *ExecutionGrant) bool {
	// Every persisted Execution Grant must carry valid ID, PrincipalID, Name, and positive revision.
	if grant == nil || grant.ID == uuid.Nil || grant.PrincipalID == uuid.Nil || strings.TrimSpace(grant.Name) == "" || grant.GrantRev < 1 {
		return false
	}
	// Reject explicit nil UUID pointers on optional team or bucket references.
	if (grant.OwnerTeamID != nil && *grant.OwnerTeamID == uuid.Nil) || (grant.DefaultBucketID != nil && *grant.DefaultBucketID == uuid.Nil) {
		return false
	}
	return true
}

// normalizeExecutionGrant replaces nil slices and maps with empty collections so JSON output stays predictable.
func normalizeExecutionGrant(grant *ExecutionGrant) {
	// Normalize allowed_operations to an empty slice rather than null.
	if grant.AllowedOperations == nil {
		grant.AllowedOperations = []string{}
	}
	// Normalize allowed_events to an empty slice rather than null.
	if grant.AllowedEvents == nil {
		grant.AllowedEvents = []string{}
	}
	// Normalize allowed_transports to an empty slice rather than null.
	if grant.AllowedTransports == nil {
		grant.AllowedTransports = []string{}
	}
	// Normalize service_buckets to an empty map rather than null.
	if grant.ServiceBuckets == nil {
		grant.ServiceBuckets = map[string]string{}
	}
	// Normalize webhook_buckets to an empty map rather than null.
	if grant.WebhookBuckets == nil {
		grant.WebhookBuckets = map[string]string{}
	}
	// Normalize version_pins to an empty map rather than null.
	if grant.VersionPins == nil {
		grant.VersionPins = map[string]string{}
	}
	// Normalize oidc_bindings and each binding's claim_rules to non-nil slices.
	if grant.OIDCBindings == nil {
		grant.OIDCBindings = []GrantOIDCBinding{}
	}
	for i := range grant.OIDCBindings {
		// Normalize nested claim_rules to [] instead of null.
		if grant.OIDCBindings[i].ClaimRules == nil {
			grant.OIDCBindings[i].ClaimRules = []ClaimRule{}
		}
	}
	// Normalize approvals to an empty slice rather than null.
	if grant.Approvals == nil {
		grant.Approvals = []GrantServiceApproval{}
	}
}

// decodeCreatedGrantOIDCBinding decodes Engine's HTTP 201 {"binding": <GrantOIDCBinding>, "grant": <ExecutionGrant>} envelope fail-closed.
func decodeCreatedGrantOIDCBinding(payload []byte) (*BindGrantOIDCResult, error) {
	var envelope GrantOIDCBindingCreatedResponse
	// Require a valid binding record and updated grant object inside Engine's canonical 201 envelope.
	if err := json.Unmarshal(payload, &envelope); err != nil ||
		envelope.Binding == nil ||
		envelope.Binding.ID == uuid.Nil ||
		envelope.Binding.OIDCProviderID == uuid.Nil ||
		strings.TrimSpace(envelope.Binding.Name) == "" ||
		!validateExecutionGrant(envelope.Grant) {
		return nil, errExecutionGrantMalformed
	}
	// Normalize binding claim_rules to [] instead of null for downstream JSON consumers.
	if envelope.Binding.ClaimRules == nil {
		envelope.Binding.ClaimRules = []ClaimRule{}
	}
	normalizeExecutionGrant(envelope.Grant)
	return &BindGrantOIDCResult{
		Binding: envelope.Binding,
		Grant:   envelope.Grant,
		Status:  "created",
	}, nil
}

// decodePendingGrantOIDCBinding decodes an HTTP 202 pending_approval envelope from POST /v1/grants/{id}/oidc-bindings.
func decodePendingGrantOIDCBinding(payload []byte) (*BindGrantOIDCResult, error) {
	var pending GrantOIDCBindingPendingResponse
	// Require status=="pending_approval" and at least a valid change_request or grant snapshot.
	if err := json.Unmarshal(payload, &pending); err != nil || pending.Status != "pending_approval" {
		return nil, errExecutionGrantMalformed
	}
	// Validate embedded change_request ID when present so nil UUIDs fail closed.
	if pending.ChangeRequest != nil && pending.ChangeRequest.ID == uuid.Nil {
		return nil, errExecutionGrantMalformed
	}
	// Validate embedded grant snapshot when present and normalize its collections.
	if pending.Grant != nil {
		// Reject malformed grant metadata inside a 202 pending envelope.
		if !validateExecutionGrant(pending.Grant) {
			return nil, errExecutionGrantMalformed
		}
		normalizeExecutionGrant(pending.Grant)
	}
	// Fail closed when a 202 response contains neither a change_request nor a grant payload.
	if pending.ChangeRequest == nil && pending.Grant == nil {
		return nil, errExecutionGrantMalformed
	}
	return &BindGrantOIDCResult{
		Grant:           pending.Grant,
		ChangeRequest:   pending.ChangeRequest,
		PendingApproval: true,
		Staged:          pending.Staged,
		Status:          pending.Status,
	}, nil
}

// validateGrantApprovalsResponse validates a decoded GrantApprovalsResponse fail-closed.
func validateGrantApprovalsResponse(out *GrantApprovalsResponse) (*GrantApprovalsResponse, error) {
	// Require a non-nil envelope carrying valid grant_id, non-empty approval_status, and an explicit approvals array.
	if out == nil || out.GrantID == uuid.Nil || strings.TrimSpace(out.ApprovalStatus) == "" || out.Approvals == nil {
		return nil, errGrantApprovalsMalformed
	}
	// Reject an embedded pending_change_request carrying the all-zero nil UUID.
	if out.PendingChangeRequest != nil && out.PendingChangeRequest.ID == uuid.Nil {
		return nil, errGrantApprovalsMalformed
	}
	return out, nil
}

// decodeMintedTokenResponse validates the RFC 8693 minted JWT envelope returned by POST /v1/grants/{id}/mint.
func decodeMintedTokenResponse(payload []byte) (*MintedTokenResponse, error) {
	var out MintedTokenResponse
	// Require valid JSON, safe printable-ASCII access_token, Bearer token_type, positive expires_in, and non-nil IDs.
	if err := json.Unmarshal(payload, &out); err != nil {
		return nil, errMintedTokenMalformed
	}
	// Verify the returned access_token is safe printable ASCII within the 8192-byte runtime wire limit.
	if _, err := validateBearerExecutionToken(out.AccessToken); err != nil {
		return nil, errMintedTokenMalformed
	}
	// Enforce RFC 8693 Bearer token semantics and valid positive expiry and lineage identifiers.
	if !strings.EqualFold(strings.TrimSpace(out.TokenType), "Bearer") ||
		out.ExpiresIn <= 0 ||
		out.TokenID == uuid.Nil ||
		out.GrantID == uuid.Nil ||
		out.PrincipalID == uuid.Nil ||
		out.GrantRev < 1 {
		return nil, errMintedTokenMalformed
	}
	return &out, nil
}
