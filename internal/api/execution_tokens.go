package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	executionTokensPath            = "/v1/tokens"
	maxExecutionTokenSecretBytes   = 8192
	maxExecutionTokenResponseBytes = 4 << 20
)

const executionGrantTokenGraphQLFields = `
	id name grant_id grant_rev parent_token_id default_bucket_id
	service_buckets webhook_buckets allowed_operations allowed_events
	allowed_transports version_pins binding_mode
	bindings { service_id auth_name auth_connection_id resource_id }
	can_delegate max_child_ttl_sec rate_limit_rpm concurrency_limit
	expires_at created_at last_used_at revoked_at
`

var (
	errRuntimeRedirectRejected = errors.New("runtime endpoint attempted an HTTP redirect")
	errExecutionTokenMalformed = &APIError{
		Code:        "execution_token_response_malformed",
		Message:     "Fused returned a malformed execution token response",
		Category:    "dependency",
		Retryable:   false,
		Remediation: "Verify Engine compatibility and retry.",
	}
)

// ExecutionTokenBindingInput is the HTTP wire format for pinning one fixed end-user OAuth connection.
type ExecutionTokenBindingInput struct {
	Service          string     `json:"service,omitempty"`
	ServiceSlug      string     `json:"service_slug,omitempty"`
	ServiceID        *uuid.UUID `json:"service_id,omitempty"`
	AuthName         string     `json:"auth_name"`
	EndUserRef       string     `json:"end_user_ref,omitempty"`
	AuthConnectionID *uuid.UUID `json:"auth_connection_id,omitempty"`
	ResourceID       *uuid.UUID `json:"resource_id,omitempty"`
}

// ExecutionTokenBinding exposes resolved fixed connection metadata returned by Engine without secrets.
type ExecutionTokenBinding struct {
	ServiceID        uuid.UUID  `json:"service_id"`
	AuthName         string     `json:"auth_name"`
	AuthConnectionID uuid.UUID  `json:"auth_connection_id"`
	ResourceID       *uuid.UUID `json:"resource_id,omitempty"`
}

// GrantStaticTokenIssueRequest is the control-plane payload for POST /v1/grants/{grant}/tokens.
type GrantStaticTokenIssueRequest struct {
	Name             string                       `json:"name,omitempty"`
	Allow            []string                     `json:"allow,omitempty"`
	VersionPins      map[string]string            `json:"version_pins,omitempty"`
	Events           []string                     `json:"events,omitempty"`
	Transports       []string                     `json:"transports,omitempty"`
	Bindings         []ExecutionTokenBindingInput `json:"bindings,omitempty"`
	CanDelegate      *bool                        `json:"can_delegate,omitempty"`
	MaxChildTTLSec   *int                         `json:"max_child_ttl_sec,omitempty"`
	RateLimitRPM     *int                         `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit *int                         `json:"concurrency_limit,omitempty"`
	ExpiresIn        *int64                       `json:"expires_in,omitempty"`
	ExpiresAt        *time.Time                   `json:"expires_at,omitempty"`
}

// ExecutionTokenResponse is the wire representation returned by Engine execution token endpoints.
// Token is populated once on static creation and omitted on all subsequent reads.
type ExecutionTokenResponse struct {
	ID                uuid.UUID               `json:"id"`
	Name              string                  `json:"name"`
	GrantID           *uuid.UUID              `json:"grant_id,omitempty"`
	GrantRev          *int64                  `json:"grant_rev,omitempty"`
	PolicyID          *uuid.UUID              `json:"policy_id,omitempty"`
	ParentTokenID     *uuid.UUID              `json:"parent_token_id,omitempty"`
	PrincipalID       uuid.UUID               `json:"principal_id"`
	DefaultBucketID   *uuid.UUID              `json:"default_bucket_id,omitempty"`
	ServiceBuckets    map[string]uuid.UUID    `json:"service_buckets"`
	WebhookBuckets    map[string]uuid.UUID    `json:"webhook_buckets"`
	Allow             []string                `json:"allow"`
	VersionPins       map[string]string       `json:"version_pins"`
	Events            []string                `json:"events"`
	Transports        []string                `json:"transports"`
	BindingMode       string                  `json:"binding_mode"`
	Bindings          []ExecutionTokenBinding `json:"bindings,omitempty"`
	CanDelegate       bool                    `json:"can_delegate"`
	MaxChildTTLSec    *int                    `json:"max_child_ttl_sec,omitempty"`
	RateLimitRPM      *int                    `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit  *int                    `json:"concurrency_limit,omitempty"`
	IssuedBySubjectID *uuid.UUID              `json:"issued_by_subject_id,omitempty"`
	ExpiresAt         *time.Time              `json:"expires_at,omitempty"`
	RevokedAt         *time.Time              `json:"revoked_at,omitempty"`
	LastUsedAt        *time.Time              `json:"last_used_at,omitempty"`
	CreatedAt         time.Time               `json:"created_at"`
	Token             string                  `json:"token,omitempty"`
}

// UnmarshalJSON decodes Engine execution token payloads accepting both compact (`allow`/`events`/`transports`)
// and explicit (`allowed_operations`/`allowed_events`/`allowed_transports`) scope field names.
func (r *ExecutionTokenResponse) UnmarshalJSON(data []byte) error {
	type executionTokenResponseAlias ExecutionTokenResponse
	var decoded struct {
		executionTokenResponseAlias
		AllowedOperations []string `json:"allowed_operations"`
		AllowedEvents     []string `json:"allowed_events"`
		AllowedTransports []string `json:"allowed_transports"`
	}
	// Fail closed on malformed execution token JSON payloads.
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*r = ExecutionTokenResponse(decoded.executionTokenResponseAlias)
	// Populate Allow from allowed_operations when Engine returns the explicit scope field name.
	if len(r.Allow) == 0 && len(decoded.AllowedOperations) > 0 {
		r.Allow = decoded.AllowedOperations
	}
	// Populate Events from allowed_events when Engine returns the explicit event field name.
	if len(r.Events) == 0 && len(decoded.AllowedEvents) > 0 {
		r.Events = decoded.AllowedEvents
	}
	// Populate Transports from allowed_transports when Engine returns the explicit transport field name.
	if len(r.Transports) == 0 && len(decoded.AllowedTransports) > 0 {
		r.Transports = decoded.AllowedTransports
	}
	return nil
}

// ExecutionTokenSummary represents one secret-free static execution token record listed under a Grant.
type ExecutionTokenSummary = ExecutionTokenResponse

// ListGrantStaticTokens lists static break-glass execution tokens issued under a Grant via Engine GraphQL (`executionGrantTokens`).
// It requests include_revoked=true and include_expired=true so operators can inspect full token history and reuse saved mint configs.
func (c *Client) ListGrantStaticTokens(ctx context.Context, grantRef string) ([]ExecutionTokenSummary, error) {
	validGrant, err := validateControlPathRef("grant-name-or-id", grantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references before executing the query.
	if err != nil {
		return nil, err
	}
	const query = `query ListExecutionGrantTokens($grant: String!) {
		executionGrantTokens(grant: $grant, include_revoked: true, include_expired: true) {` + executionGrantTokenGraphQLFields + `}
	}`
	var resp struct {
		ExecutionGrantTokens []ExecutionTokenSummary `json:"executionGrantTokens"`
	}
	// Transport, redirect, resolver, or authorization failures must never render as an empty token inventory.
	if err := c.doEngineGraphQLControlRequest(ctx, query, map[string]any{"grant": validGrant}, &resp, "list grant static tokens"); err != nil {
		return nil, err
	}
	// Require an explicit non-nil executionGrantTokens slice so unrelated GraphQL objects fail closed.
	if resp.ExecutionGrantTokens == nil {
		return nil, errExecutionTokenMalformed
	}
	for i := range resp.ExecutionGrantTokens {
		// Every listed static token must carry a valid durable UUID.
		if resp.ExecutionGrantTokens[i].ID == uuid.Nil {
			return nil, errExecutionTokenMalformed
		}
	}
	return resp.ExecutionGrantTokens, nil
}

// IssueGrantStaticToken issues a break-glass static token bound to an approved Grant via POST /v1/grants/{grant}/tokens.
func (c *Client) IssueGrantStaticToken(ctx context.Context, grantRef string, input GrantStaticTokenIssueRequest) (*ExecutionTokenResponse, error) {
	validGrant, err := validateControlPathRef("grant-name-or-id", grantRef)
	// Reject blank, nil-UUID, or path-unsafe grant references locally.
	if err != nil {
		return nil, err
	}
	// Validate optional narrowing ceilings locally so non-positive limits fail fast.
	if err := validateGrantStaticTokenIssueRequest(input); err != nil {
		return nil, err
	}
	path := executionGrantsBasePath + "/" + url.PathEscape(validGrant) + "/tokens"
	raw, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodPost, path, input, "issue static grant token")
	// Propagate allow_static_tokens denials, approval errors, and transport failures directly.
	if err != nil {
		return nil, err
	}
	// Static token issuance returns 201 Created (or 200 OK); fail closed on empty 204 or unexpected 2xx codes.
	if status != http.StatusCreated && status != http.StatusOK {
		return nil, errExecutionTokenMalformed
	}
	var out ExecutionTokenResponse
	// Require both a durable token UUID and the one-time plaintext token secret on issuance.
	if err := json.Unmarshal(raw, &out); err != nil || out.ID == uuid.Nil || strings.TrimSpace(out.Token) == "" {
		return nil, errExecutionTokenMalformed
	}
	return &out, nil
}

// validateGrantStaticTokenIssueRequest checks optional positive TTL and quota limits locally before issuing a static token.
func validateGrantStaticTokenIssueRequest(input GrantStaticTokenIssueRequest) error {
	// Reject non-positive explicit lifetimes locally.
	if input.ExpiresIn != nil && *input.ExpiresIn <= 0 {
		return errors.New("expires_in must be a positive number of seconds")
	}
	// Reject non-positive explicit child TTL caps locally.
	if input.MaxChildTTLSec != nil && *input.MaxChildTTLSec <= 0 {
		return errors.New("max_child_ttl_sec must be a positive number of seconds")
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

// RevokeExecutionToken revokes one static token (and cascades children for root tokens) via DELETE /v1/tokens/{token_id}.
func (c *Client) RevokeExecutionToken(tokenID string) error {
	parsedID, err := parseNonNilTokenUUID(tokenID)
	// Require an exact non-nil UUID before issuing a destructive revocation mutation.
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodDelete, v1EndpointURL(c.BaseURL, executionTokensPath+"/"+parsedID.String()), nil)
	// Reject malformed Engine URLs before attempting revocation.
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	// Control-plane revocation authenticates with the workspace API key.
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequestWithoutRedirect(req)
	// Block redirects so x-api-key cannot cross origins and scrub credential reflections on transport failures.
	if err != nil {
		return scrubTokenFromError(err, c.APIKey)
	}
	defer resp.Body.Close()

	// Fail closed on any non-2xx status (including blocked 3xx redirects) while scrubbing x-api-key reflections.
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return fmt.Errorf("revoke execution token failed (HTTP %d): %w", resp.StatusCode, scrubTokenFromError(newHTTPError(resp.StatusCode, respBody), c.APIKey))
	}
	return nil
}

// v1EndpointURL joins the configured Engine origin and a v1 API path without duplicating slashes.
func v1EndpointURL(baseURL, path string) string {
	return strings.TrimRight(strings.TrimSpace(baseURL), "/") + path
}

// parseNonNilTokenUUID validates a path-bound execution token UUID before constructing a route.
func parseNonNilTokenUUID(raw string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(raw)
	parsed, err := uuid.Parse(trimmed)
	// Reject malformed or nil UUIDs locally so path parameters remain strictly typed.
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, errors.New("token-id must be a valid non-nil UUID")
	}
	return parsed, nil
}

// validateBearerExecutionToken verifies a bearer Execution Token is safe printable ASCII without echoing it.
func validateBearerExecutionToken(token string) (string, error) {
	// Reject empty or oversized secrets before touching HTTP headers.
	if len(token) == 0 || len(token) > maxExecutionTokenSecretBytes {
		return "", errors.New("a valid Fused execution token is required")
	}
	for i := 0; i < len(token); i++ {
		b := token[i]
		// Restrict bearer credentials to printable non-whitespace ASCII so header injection is impossible.
		if b < 0x21 || b > 0x7e {
			return "", errors.New("a valid Fused execution token is required")
		}
	}
	return token, nil
}

// doRuntimeBearerRequest executes a runtime HTTP request authenticated strictly with a Bearer Execution Token.
// It strips control-plane headers (X-API-Key, Registry target) and blocks HTTP redirects fail-closed.
func (c *Client) doRuntimeBearerRequest(req *http.Request, bearerToken string) (*http.Response, error) {
	// Never forward control-plane API keys or Registry routing headers on runtime bearer endpoints.
	req.Header.Del("x-api-key")
	req.Header.Del("X-API-Key")
	req.Header.Del(RegistryTargetHeader)
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	req.Header.Set("Accept", "application/json")

	httpClient := runtimeHTTPClient(c.HTTP)
	resp, err := httpClient.Do(req)
	// Map redirect rejections and transport errors without leaking the Engine URL or bearer secret.
	if err != nil {
		// Distinguish deliberate redirect blocking from transient network errors so callers do not retry blindly.
		if errors.Is(err, errRuntimeRedirectRejected) {
			return nil, &APIError{
				Code:        "runtime_redirect_rejected",
				Message:     "Fused runtime endpoint attempted an HTTP redirect",
				Category:    "dependency",
				Retryable:   false,
				Remediation: "Verify --engine-url points directly to your Fused Engine origin.",
			}
		}
		return nil, safeControlPlaneTransportError(err)
	}
	// Reject 3xx responses returned directly by custom transports so redirects never silently succeed.
	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
		_ = resp.Body.Close()
		return nil, &APIError{
			Code:        "runtime_redirect_rejected",
			Message:     "Fused runtime endpoint attempted an HTTP redirect",
			Category:    "dependency",
			Retryable:   false,
			Remediation: "Verify --engine-url points directly to your Fused Engine origin.",
		}
	}
	return resp, nil
}

// runtimeHTTPClient clones transport and timeout settings while unconditionally rejecting HTTP redirects.
func runtimeHTTPClient(base *http.Client) *http.Client {
	transport := http.DefaultTransport
	timeout := DefaultTimeout
	// Preserve caller-configured transports and deadlines (for tracing, cancellation, and test stubs).
	if base != nil {
		// Reuse custom transports (e.g. requestTransport or test mocks) while overriding redirect policy.
		if base.Transport != nil {
			transport = base.Transport
		}
		// Retain caller-supplied timeouts instead of reverting to the package default.
		if base.Timeout > 0 {
			timeout = base.Timeout
		}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			// Blocking automatic redirects prevents forwarding Authorization: Bearer across origins or schemes.
			return errRuntimeRedirectRejected
		},
	}
}

// readBoundedSuccessBody reads an HTTP response body up to limit bytes and fails closed on overflow.
func readBoundedSuccessBody(body io.Reader, limit int64) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(body, limit+1))
	// Surface stream read errors instead of attempting to decode truncated bytes.
	if err != nil {
		return nil, safeControlPlaneTransportError(err)
	}
	// Fail closed when a server exceeds the maximum safe JSON response size.
	if int64(len(payload)) > limit {
		return nil, &APIError{
			Code:        "response_too_large",
			Message:     "Fused returned a response larger than the CLI safety limit",
			Category:    "dependency",
			Retryable:   false,
			Remediation: "Narrow the token scope or inspect Engine logs.",
		}
	}
	return payload, nil
}

// scrubTokenFromError removes any literal reflection of secret from every field of a structured APIError
// so neither CLI diagnostics nor OTEL error.code attributes can leak the presented bearer credential.
func scrubTokenFromError(err error, secret string) error {
	// Skip scrubbing when there is no error or no secret string to redact.
	if err == nil || secret == "" {
		return err
	}
	var apiErr *APIError
	// Only APIError carries server-sourced text fields; transport errors are already secret-free.
	if !errors.As(err, &apiErr) {
		return err
	}
	cleaned := *apiErr
	// Replace error codes containing the secret with a static code so OTEL error.code never leaks credentials.
	if strings.Contains(cleaned.Code, secret) {
		cleaned.Code = "runtime_request_failed"
	}
	cleaned.Message = scrubSecretString(cleaned.Message, secret)
	cleaned.Category = scrubSecretString(cleaned.Category, secret)
	cleaned.Phase = scrubSecretString(cleaned.Phase, secret)
	cleaned.OperationID = scrubSecretString(cleaned.OperationID, secret)
	cleaned.RequestID = scrubSecretString(cleaned.RequestID, secret)
	cleaned.CommitState = scrubSecretString(cleaned.CommitState, secret)
	cleaned.TraceID = scrubSecretString(cleaned.TraceID, secret)
	cleaned.Remediation = scrubSecretString(cleaned.Remediation, secret)
	cleaned.Recovery = scrubSecretString(cleaned.Recovery, secret)
	cleaned.Details.ServerDetail = scrubSecretString(cleaned.Details.ServerDetail, secret)
	cleaned.Details.ApplyLeaseExpiresAt = scrubSecretString(cleaned.Details.ApplyLeaseExpiresAt, secret)
	cleaned.Details.Stage = scrubSecretString(cleaned.Details.Stage, secret)
	cleaned.Details.ServiceID = scrubSecretString(cleaned.Details.ServiceID, secret)
	cleaned.Details.ServiceVersionID = scrubSecretString(cleaned.Details.ServiceVersionID, secret)
	cleaned.Details.WorkspaceOutcome = scrubSecretString(cleaned.Details.WorkspaceOutcome, secret)
	// Clone and scrub required permission strings so caller slices are never mutated in place.
	if len(cleaned.Details.RequiredPermissions) > 0 {
		perms := make([]string, len(cleaned.Details.RequiredPermissions))
		for i, perm := range cleaned.Details.RequiredPermissions {
			perms[i] = scrubSecretString(perm, secret)
		}
		cleaned.Details.RequiredPermissions = perms
	}
	// Defensively clone and scrub any retained missing-permission metadata entries as well.
	if len(cleaned.Details.MissingPermissions) > 0 {
		missing := make([]PermissionRequirement, len(cleaned.Details.MissingPermissions))
		for i, req := range cleaned.Details.MissingPermissions {
			req.Permission = scrubSecretString(req.Permission, secret)
			req.ResourceType = scrubSecretString(req.ResourceType, secret)
			req.ResourceID = scrubSecretString(req.ResourceID, secret)
			req.DisplayName = scrubSecretString(req.DisplayName, secret)
			missing[i] = req
		}
		cleaned.Details.MissingPermissions = missing
	}
	return &cleaned
}

// scrubSecretString replaces every literal occurrence of secret with a static redaction marker.
func scrubSecretString(value, secret string) string {
	return strings.ReplaceAll(value, secret, "[redacted token]")
}
