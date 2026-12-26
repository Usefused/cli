package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/Usefused/cli/internal/pagination"
	"github.com/Usefused/cli/internal/ratelimitpolicy"
	"github.com/Usefused/cli/internal/retrypolicy"
	"github.com/Usefused/cli/internal/signaturepolicy"
	"github.com/charmbracelet/huh/spinner"
	"github.com/google/uuid"
)

// RegistryTargetHeader selects an explicit Registry target ('local' or 'cloud') on Hybrid Engines.
const RegistryTargetHeader = "X-Fused-Registry-Target"

// RegistrySourceHeader reports which Registry ('local' or 'cloud') fulfilled an Engine proxy call.
const RegistrySourceHeader = "X-Fused-Registry-Source"

type Client struct {
	BaseURL        string
	APIKey         string
	RegistryTarget string
	HTTP           *http.Client
	showProgress   bool
}

const DefaultTimeout = time.Minute

var (
	errGraphQLResponseMalformed = &APIError{Code: "graphql_response_malformed", Message: "Fused returned a malformed GraphQL response", Category: "dependency", Retryable: true, Remediation: "Retry or check Fused logs."}
	errGraphQLDependencyFailed  = &APIError{Code: "graphql_dependency_failed", Message: "Fused could not complete the GraphQL request", Category: "dependency", Retryable: true, Remediation: "Retry the command or check Fused availability and logs."}
	errGraphQLRequestRejected   = &APIError{Code: "graphql_request_rejected", Message: "Fused rejected the GraphQL request", Category: "validation", Remediation: "Check command inputs and workspace permissions."}
	errGraphQLDataMalformed     = &APIError{Code: "graphql_data_malformed", Message: "Fused returned malformed GraphQL data", Category: "dependency", Retryable: true, Remediation: "Retry or check Fused logs."}
	errGraphQLResourceNotFound  = &APIError{Code: "resource_not_found", Message: "resource was not found", Category: "not_found", Remediation: "Use its name, slug, email, or full UUID."}
	errGraphQLResourceAmbiguous = &APIError{Code: "resource_ambiguous", Message: "name exists as both an SDK and MCP server", Category: "validation", Remediation: "use the full UUID."}
)

const (
	graphQLCodeResourceNotFound      = "FUSED_RESOURCE_NOT_FOUND"
	graphQLCodeResourceAmbiguous     = "FUSED_RESOURCE_AMBIGUOUS"
	graphQLCodeInternalServer        = "INTERNAL_SERVER_ERROR"
	graphQLCodeServiceUnavailable    = "SERVICE_UNAVAILABLE"
	graphQLCodeDependencyUnavailable = "DEPENDENCY_UNAVAILABLE"
	graphQLCodeUpstreamError         = "UPSTREAM_ERROR"
	graphQLCodeGatewayTimeout        = "GATEWAY_TIMEOUT"
	graphQLCodeTimeout               = "TIMEOUT"
)

type ClientOptions struct {
	Context         context.Context
	Timeout         time.Duration
	RequestID       string
	DisableProgress bool
}

type requestTransport struct {
	base      http.RoundTripper
	ctx       context.Context
	requestID string
}

func (t *requestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cleanup := mergeRequestContext(req.Context(), t.ctx)
	request := req.Clone(ctx)
	if t.requestID != "" {
		request.Header.Set("X-Request-ID", t.requestID)
	}
	resp, err := t.base.RoundTrip(request)
	if err != nil {
		cleanup()
		return nil, err
	}
	// The request context must remain live while callers consume streaming
	// response bodies; closing the body is the HTTP lifecycle boundary.
	resp.Body = &cleanupReadCloser{ReadCloser: resp.Body, cleanup: cleanup}
	return resp, nil
}

type cleanupReadCloser struct {
	io.ReadCloser
	cleanup func()
}

func (c *cleanupReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cleanup()
	return err
}

func mergeRequestContext(requestCtx, executionCtx context.Context) (context.Context, func()) {
	if executionCtx == nil {
		return requestCtx, func() {}
	}
	ctx, cancel := context.WithCancel(requestCtx)
	stop := context.AfterFunc(executionCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// doRequest executes an HTTP request while showing a spinner to the user on stderr.
func (c *Client) doRequest(req *http.Request) (*http.Response, error) {
	var resp *http.Response
	var err error
	// Attach explicit Registry routing intent when the CLI command opted into --cloud or replayed a receipt target.
	if target := strings.TrimSpace(c.RegistryTarget); target != "" && req.Header.Get(RegistryTargetHeader) == "" {
		req.Header.Set(RegistryTargetHeader, target)
	}

	action := func() {
		resp, err = c.HTTP.Do(req)
	}

	fi, _ := os.Stderr.Stat()
	isTTY := (fi.Mode() & os.ModeCharDevice) != 0

	if c.showProgress && isTTY {
		// Interactive calls retain the existing progress indicator while sharing the
		// same transport-error projection as non-interactive control-plane calls.
		_ = spinner.New().Title("Working...").Output(os.Stderr).Action(action).Run()
	} else {
		// Automation avoids terminal rendering but must receive the same stable error.
		action()
	}

	// HTTP transport errors can embed the complete private Engine URL, so project
	// them into a typed public contract before any command renders the failure.
	if err != nil {
		return nil, safeControlPlaneTransportError(err)
	}
	return resp, nil
}

// safeControlPlaneTransportError hides transport internals while retaining the
// original cause for errors.Is cancellation and deadline checks.
func safeControlPlaneTransportError(cause error) error {
	apiErr := &APIError{Code: "engine_unavailable", Message: "Fused is unavailable", Category: "dependency", Retryable: true, Remediation: "Check Fused availability and retry.", cause: cause}
	// Cancellation is a caller decision rather than evidence of an Engine outage.
	if errors.Is(cause, context.Canceled) {
		apiErr.Code, apiErr.Message, apiErr.Category, apiErr.Retryable, apiErr.Remediation = "request_cancelled", "Fused request was cancelled", "cancellation", false, "Retry when ready."
		return apiErr
	}
	// Deadlines are retryable but need distinct automation semantics from a
	// connection failure, while the wrapped cause preserves errors.Is behavior.
	if errors.Is(cause, context.DeadlineExceeded) {
		apiErr.Code, apiErr.Message, apiErr.Category, apiErr.Remediation = "request_timed_out", "Fused request timed out", "timeout", "Check Fused availability and retry."
	}
	return apiErr
}

func NewClient(baseURL, apiKey string) *Client {
	return NewClientWithOptions(baseURL, apiKey, ClientOptions{})
}

func NewClientWithOptions(baseURL, apiKey string, opts ClientOptions) *Client {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		BaseURL:      baseURL,
		APIKey:       apiKey,
		showProgress: !opts.DisableProgress,
		HTTP: &http.Client{
			Timeout: timeout,
			Transport: &requestTransport{
				base:      http.DefaultTransport,
				ctx:       opts.Context,
				requestID: opts.RequestID,
			},
		},
	}
}

func (c *Client) GraphQL(query string, variables map[string]any, out any) error {
	return c.graphQLAt("/graphql", query, variables, out)
}

// EngineGraphQL calls the Engine-native GraphQL endpoint used by the UI for
// workspace reads. Keeping it separate from Registry GraphQL prevents CLI read
// commands from accidentally proxying Engine-owned bucket state through the
// catalogue surface.
func (c *Client) EngineGraphQL(query string, variables map[string]any, out any) error {
	return c.graphQLAt("/engine/graphql", query, variables, out)
}

// graphQLAt sends one GraphQL request and keeps HTTP and resolver failures on
// the shared bounded, typed error boundary.
func (c *Client) graphQLAt(path string, query string, variables map[string]any, out any) error {
	payload := map[string]any{
		"query":     query,
		"variables": variables,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequest("POST", c.BaseURL+path, bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		// Error envelopes are untrusted control-plane input and must remain bounded;
		// successful GraphQL data retains its ordinary response semantics below.
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return fmt.Errorf("graphql request failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}

	respBody, err := io.ReadAll(resp.Body)
	// A successful GraphQL response must be complete before its data is decoded.
	if err != nil {
		return err
	}

	return decodeGraphQLData(respBody, out)
}

// decodeGraphQLData preserves bounded resolver diagnostics while keeping response-shape failures stable.
func decodeGraphQLData(respBody []byte, out any) error {
	var graphqlResp struct {
		Data   json.RawMessage        `json:"data"`
		Errors []graphQLResolverError `json:"errors"`
	}
	// An undecodable envelope cannot safely expose any fragment of remote content.
	if err := json.Unmarshal(respBody, &graphqlResp); err != nil {
		return errGraphQLResponseMalformed
	}
	// GraphQL may report one failure per selected field, so retain every bounded
	// safe diagnostic while deriving one deterministic automation classifier.
	if len(graphqlResp.Errors) > 0 {
		return safeGraphQLRequestErrors(graphqlResp.Errors)
	}
	// A successful envelope with malformed data is an Engine dependency failure.
	if err := json.Unmarshal(graphqlResp.Data, out); err != nil {
		return errGraphQLDataMalformed
	}
	return nil
}

type graphQLResolverError struct {
	Message    string `json:"message"`
	Extensions struct {
		Code string `json:"code"`
	} `json:"extensions"`
}

// safeGraphQLRequestErrors selects classification by fixed local priority and
// aggregates resolver messages within the shared diagnostic bound.
func safeGraphQLRequestErrors(resolverErrors []graphQLResolverError) error {
	base := errGraphQLResourceNotFound
	priority := 0
	diagnostics := make([]string, 0, len(resolverErrors))
	seen := make(map[string]struct{}, len(resolverErrors))
	for _, resolverError := range resolverErrors {
		candidate, candidatePriority := graphQLRequestErrorClass(resolverError.Extensions.Code)
		// A fixed severity ordering makes classification independent of resolver order.
		if candidatePriority > priority {
			base, priority = candidate, candidatePriority
		}
		detail := safeServerDetail(resolverError.Message)
		// Empty or duplicate diagnostics add no actionable context and consume no bound.
		if detail == "" {
			continue
		}
		if _, duplicate := seen[detail]; duplicate {
			continue
		}
		seen[detail] = struct{}{}
		diagnostics = append(diagnostics, detail)
	}
	result := *base
	// The final pass enforces one aggregate bound even when many individually safe
	// resolver messages are returned in a single GraphQL response.
	result.Details.ServerDetail = safeServerDetail(strings.Join(diagnostics, "; "))
	return &result
}

// graphQLRequestErrorClass maps only reviewed resolver codes and returns a
// fixed priority used to classify multi-resolver failures deterministically.
func graphQLRequestErrorClass(code string) (*APIError, int) {
	// Dependency failures outrank input and lookup failures because retry policy
	// must not depend on the order of fields in a GraphQL selection.
	switch code {
	case "", graphQLCodeInternalServer, graphQLCodeServiceUnavailable,
		graphQLCodeDependencyUnavailable, graphQLCodeUpstreamError,
		graphQLCodeGatewayTimeout, graphQLCodeTimeout:
		return errGraphQLDependencyFailed, 4
	case graphQLCodeResourceAmbiguous:
		return errGraphQLResourceAmbiguous, 2
	case graphQLCodeResourceNotFound:
		return errGraphQLResourceNotFound, 1
	default:
		return errGraphQLRequestRejected, 3
	}
}

// safeGraphQLRequestError preserves actionable Engine detail without trusting it as telemetry identity.
func safeGraphQLRequestError(code, message string) error {
	resolverError := graphQLResolverError{Message: message}
	resolverError.Extensions.Code = code
	return safeGraphQLRequestErrors([]graphQLResolverError{resolverError})
}

type PermissionRequirement struct {
	Permission   string `json:"permission"`
	ResourceType string `json:"resource_type"`
	ResourceID   string `json:"resource_id"`
	DisplayName  string `json:"display_name,omitempty"`
}

type apiErrorPayload struct {
	Error json.RawMessage `json:"error"`
}

type APIError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Category  string `json:"category"`
	Retryable bool   `json:"retryable"`
	Details   struct {
		RequiredPermissions  []string                `json:"required_permissions,omitempty"`
		MissingPermissions   []PermissionRequirement `json:"missing,omitempty"`
		ServerDetail         string                  `json:"server_detail,omitempty"`
		ApplyLeaseExpiresAt  string                  `json:"apply_lease_expires_at,omitempty"`
		RetryAfterSeconds    int                     `json:"retry_after_seconds,omitempty"`
		Stage                string                  `json:"stage,omitempty"`
		DependencyHTTPStatus int                     `json:"http_status,omitempty"`
		ServiceID            string                  `json:"service_id,omitempty"`
		ServiceVersionID     string                  `json:"service_version_id,omitempty"`
		WorkspaceOutcome     string                  `json:"workspace_outcome,omitempty"`
	} `json:"details,omitempty"`
	Remediation string `json:"remediation,omitempty"`
	Phase       string `json:"phase,omitempty"`
	OperationID string `json:"operation_id,omitempty"`
	RequestID   string `json:"request_id,omitempty"`
	CommitState string `json:"commit_state,omitempty"`
	Recovery    string `json:"recovery,omitempty"`
	TraceID     string `json:"trace_id,omitempty"`
	HTTPStatus  int    `json:"-"`
	cause       error
}

// Unwrap retains local transport cancellation and deadline semantics without
// rendering a potentially secret-bearing request URL.
func (e *APIError) Unwrap() error {
	return e.cause
}

// MissingCredentialBucket is the exact Engine-owned target for interactive
// remediation. The ID is authoritative for writes while Name is safe display
// context resolved from the app's declarative bucket selection.
type MissingCredentialBucket struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// MissingCredentialRequirement describes value-free readiness metadata with
// exact Engine secret destinations for every supported authentication field.
type MissingCredentialRequirement struct {
	ServiceID         string                   `json:"service_id"`
	Service           string                   `json:"service,omitempty"`
	BucketID          string                   `json:"bucket_id,omitempty"`
	BucketName        string                   `json:"bucket_name,omitempty"`
	AuthType          string                   `json:"auth_type"`
	AuthName          string                   `json:"auth_name"`
	BasicPasswordMode BasicPasswordMode        `json:"basic_password_mode,omitempty"`
	RequiredFields    []MissingCredentialField `json:"required_fields"`
}

type MissingCredentialField struct {
	Name      string `json:"name"`
	SecretKey string `json:"secret_key,omitempty"`
}

// Error renders the complete reviewed Engine diagnostic contract for a human operator.
func (e *APIError) Error() string {
	// The detail is intentionally separate from the stable message so scripts can
	// branch on the contract while an Engine owner still sees the parser decision.
	message := e.Code + ": " + e.Message
	// Concrete missing grants remain distinct from provider credential readiness.
	if len(e.Details.RequiredPermissions) > 0 {
		message += " Required permissions: " + strings.Join(e.Details.RequiredPermissions, ", ") + "."
	}
	// Only reviewed server detail is carried through the shared parser.
	if e.Details.ServerDetail != "" {
		message += " Server detail: " + e.Details.ServerDetail
	}
	// Lease evidence explains when a conflicting apply can be retried.
	if e.Details.ApplyLeaseExpiresAt != "" {
		message += " Apply lease expires: " + e.Details.ApplyLeaseExpiresAt + "."
	}
	// Do not invent retry timing when Engine supplied no delay.
	if e.Details.RetryAfterSeconds > 0 {
		message += fmt.Sprintf(" Retry after %d seconds.", e.Details.RetryAfterSeconds)
	}
	message += formatAPIErrorContext(e)
	// Remediation is part of the stable Engine error contract, not a guessed command.
	if e.Remediation != "" {
		message += " " + e.Remediation
	}
	// Exact recovery commands are server-reviewed metadata, separate from
	// mutable remote detail that the shared parser deliberately suppresses.
	if e.Recovery != "" {
		message += " Recovery: `" + e.Recovery + "`."
	}
	// Correlation remains optional for older Engine versions.
	if e.TraceID != "" {
		message += " Trace: " + e.TraceID
	}
	return message
}

// formatAPIErrorContext appends the slim operation proof only when the Engine supplied each field.
func formatAPIErrorContext(apiError *APIError) string {
	var context strings.Builder
	// Phase distinguishes Registry mutation from Engine-local follow-up work.
	if apiError.Phase != "" {
		fmt.Fprintf(&context, " Phase: %s.", apiError.Phase)
	}
	// Commit state tells a human whether repeating the mutation can be safe.
	if apiError.CommitState != "" {
		fmt.Fprintf(&context, " Commit state: %s.", apiError.CommitState)
	}
	// Operation identity supports durable outcome recovery after apply.
	if apiError.OperationID != "" {
		fmt.Fprintf(&context, " Operation: %s.", apiError.OperationID)
	}
	// Request identity correlates this exact failed Engine attempt for debugging.
	if apiError.RequestID != "" {
		fmt.Fprintf(&context, " Request: %s.", apiError.RequestID)
	}
	return context.String()
}

// newHTTPError accepts only the current nested Engine error envelope and keeps every other body opaque.
func newHTTPError(status int, respBody []byte) error {
	var payload apiErrorPayload
	if err := json.Unmarshal(respBody, &payload); err == nil {
		if parsed := parsedHTTPError(status, payload); parsed != nil {
			return parsed
		}
	}
	// Non-current bodies may be proxy pages, removed contracts, or credential-bearing payloads.
	return genericHTTPError(status)
}

// safeServerDetail keeps terminal and JSON diagnostics useful without turning
// a remotely supplied error into an unbounded or credential-bearing payload.
func safeServerDetail(value string) string {
	value = redactServerDetail(value)
	for _, char := range value {
		// Non-whitespace controls can rewrite terminal output and therefore invalidate the complete remote diagnostic.
		if unicode.Is(unicode.Cf, char) || unicode.IsControl(char) && !unicode.IsSpace(char) {
			return ""
		}
	}
	// Private-key material is unsafe even when a malformed response omits its closing PEM delimiter.
	if strings.Contains(strings.ToLower(value), "-----begin ") {
		return ""
	}
	value = strings.Join(strings.Fields(value), " ")
	// Redaction may leave an empty diagnostic, which should not add presentation noise.
	if value == "" {
		return ""
	}
	const maxServerDetailRunes = 1024
	runes := []rune(value)
	// Bound after redaction so replacement text is included in the public limit.
	if len(runes) > maxServerDetailRunes {
		return string(runes[:maxServerDetailRunes]) + "…"
	}
	return value
}

var serverDetailRedactions = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{regexp.MustCompile(`(?i)\bbearer\s+[a-z0-9._~+/=-]+`), "Bearer [redacted]"},
	{regexp.MustCompile(`(?i)("?(?:access_token|refresh_token|token|client_secret|password|api_key|apikey|private_key|client_key|credential|secret|authorization)"?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;}\]]+)`), "${1}[redacted]"},
	{regexp.MustCompile(`(?i)\b(?:https?|postgres(?:ql)?):\/\/[^\s"'<>]+`), "[redacted URL]"},
	{regexp.MustCompile(`(?i)\bfsk_[a-z0-9._~-]+`), "[redacted token]"},
}

var errorMetadataTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_.:/+\-]+$`)

// redactServerDetail replaces only credential-bearing fragments so the
// surrounding Engine-authored diagnosis remains useful to an operator.
func redactServerDetail(value string) string {
	for _, redaction := range serverDetailRedactions {
		value = redaction.pattern.ReplaceAllString(value, redaction.replacement)
	}
	return value
}

// containsCredentialMaterial fails closed on common serialized credential
// markers while allowing field names in parser errors to remain actionable.
func containsCredentialMaterial(value string) bool {
	lower := strings.ToLower(value)
	markers := []string{
		"fsk_", "-----begin ", "authorization:", "authorization=",
		"http://", "https://", "postgres://", "postgresql://",
		"access_token=", `"access_token":`, "refresh_token=", `"refresh_token":`, "token=", `"token":`,
		"client_secret=", `"client_secret":`, "password=", `"password":`,
		"api_key=", `"api_key":`, "apikey=", `"apikey":`, "private_key=", `"private_key":`,
		"client_key=", `"client_key":`, "credential=", `"credential":`, "secret=", `"secret":`,
	}
	for _, marker := range markers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func parsedHTTPError(status int, payload apiErrorPayload) error {
	// Structured errors remain the preferred stable contract, but their optional
	// owner detail still passes through the same bounded credential-safety gate.
	var structured APIError
	if len(payload.Error) > 0 && json.Unmarshal(payload.Error, &structured) == nil && structured.Code != "" && structured.Message != "" {
		structured.Code = safeErrorMetadataToken(structured.Code)
		// A stable code is the admission key for the current envelope; unsafe identity text falls back to the local HTTP classifier.
		if structured.Code == "" {
			return nil
		}
		structured.HTTPStatus = status
		// Even reviewed envelope messages redact accidental credential assignments
		// fragment-by-fragment while preserving their surrounding diagnosis.
		structured.Message = safeServerDetail(structured.Message)
		// Whitespace-only remote messages fall back to local status copy instead of
		// producing a malformed-looking typed error.
		if structured.Message == "" {
			structured.Message = genericHTTPError(status).Message
		}
		// Structured Engine errors are the dedicated instance's reviewed public
		// contract. Preserve their bounded detail across dependency/conflict
		// statuses while retaining the local credential-material fail-closed gate.
		structured.Details.ServerDetail = safeServerDetail(structured.Details.ServerDetail)
		structured.Remediation = safeServerDetail(structured.Remediation)
		structured.Recovery = safeServerDetail(structured.Recovery)
		structured.Category = safeErrorMetadataToken(structured.Category)
		structured.Phase = safeErrorMetadataToken(structured.Phase)
		structured.OperationID = safeErrorMetadataToken(structured.OperationID)
		structured.RequestID = safeErrorMetadataToken(structured.RequestID)
		structured.CommitState = safeErrorMetadataToken(structured.CommitState)
		structured.TraceID = safeErrorMetadataToken(structured.TraceID)
		structured.Details.ApplyLeaseExpiresAt = safeErrorMetadataToken(structured.Details.ApplyLeaseExpiresAt)
		structured.Details.Stage = safeErrorMetadataToken(structured.Details.Stage)
		structured.Details.ServiceID = safeErrorMetadataToken(structured.Details.ServiceID)
		structured.Details.ServiceVersionID = safeErrorMetadataToken(structured.Details.ServiceVersionID)
		structured.Details.WorkspaceOutcome = safeErrorMetadataToken(structured.Details.WorkspaceOutcome)
		// Current authorization guidance is derived from typed missing grants below; arbitrary string lists are never reflected.
		structured.Details.RequiredPermissions = nil
		// Current authorization envelopes carry reviewed missing requirements under details.
		if structured.Code == "permission_denied" {
			missing := structured.Details.MissingPermissions
			structured.Message = formatPermissionDenied(missing)
			structured.Details.RequiredPermissions = safePermissionDescriptions(missing)
			structured.Details.MissingPermissions = nil
			// Owning-team membership has a distinct safe next step from ordinary grants.
			if containsPermission(missing, "access.manage") {
				structured.Remediation = "You may not be a member of the owning team; ask an access administrator to review membership."
			}
		}
		return &structured
	}
	return nil
}

// safeErrorMetadataToken admits only the compact token grammar used by error
// classifiers, correlation IDs, phases, timestamps, and immutable identities.
func safeErrorMetadataToken(value string) string {
	value = strings.TrimSpace(value)
	// Error metadata never needs prose, whitespace, URLs, or credential assignments.
	if value == "" || len(value) > 256 || containsCredentialMaterial(value) || !errorMetadataTokenPattern.MatchString(value) {
		return ""
	}
	return value
}

// genericHTTPError keeps stable error codes independent of mutable server text.
func genericHTTPError(status int) *APIError {
	apiErr := &APIError{HTTPStatus: status}
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		apiErr.Code, apiErr.Message, apiErr.Category, apiErr.Remediation = "request_rejected", "Fused rejected the request", "validation", "Check command inputs."
	case http.StatusUnauthorized:
		apiErr.Code, apiErr.Message, apiErr.Category, apiErr.Remediation = "authentication_failed", "authentication failed", "authentication", "Provide a valid Fused credential."
	case http.StatusForbidden:
		apiErr.Code, apiErr.Message, apiErr.Category, apiErr.Remediation = "request_forbidden", "the request is forbidden", "authorization", "Check workspace permissions."
	case http.StatusNotFound:
		apiErr.Code, apiErr.Message, apiErr.Category = "resource_not_found", "the requested resource was not found", "not_found"
	case http.StatusConflict:
		apiErr.Code, apiErr.Message, apiErr.Category, apiErr.Retryable, apiErr.Remediation = "request_conflict", "workspace state changed", "conflict", true, "Refresh and retry."
	case http.StatusTooManyRequests:
		apiErr.Code, apiErr.Message, apiErr.Category, apiErr.Retryable, apiErr.Remediation = "request_rate_limited", "request rate limited", "rate_limit", true, "Retry later."
	default:
		apiErr.Code, apiErr.Message, apiErr.Category, apiErr.Retryable, apiErr.Remediation = "engine_request_failed", "Fused request failed", "dependency", status >= 500, "Check Fused logs and retry."
	}
	return apiErr
}

// formatPermissionDenied recommends access changes only when the Engine
// identifies missing grants; an empty current details set does not prove a role problem.
func formatPermissionDenied(missing []PermissionRequirement) string {
	items := safePermissionDescriptions(missing)
	// Empty or malformed metadata is not evidence that the caller needs a role change.
	if len(items) == 0 {
		return "permission denied; Fused did not identify a missing permission. Check your identity with `fused-cli whoami`, and verify the selected workspace and config references"
	}
	// A concrete owning-team requirement has its own actionable access remedy.
	if containsPermission(missing, "access.manage") {
		return "permission denied; you are not a member of the owning team; join that team or ask an access administrator to perform this action"
	}
	return "permission denied; ask a workspace administrator to allow you to " + strings.Join(items, "; ")
}

func safePermissionDescriptions(requirements []PermissionRequirement) []string {
	items := make([]string, 0, len(requirements))
	for _, requirement := range requirements {
		if requirement.valid() {
			items = append(items, requirement.ProductDescription())
		}
	}
	return items
}

func containsPermission(requirements []PermissionRequirement, permission string) bool {
	for _, requirement := range requirements {
		if safeAuthorizationValue(requirement.Permission) == permission {
			return true
		}
	}
	return false
}

func (requirement PermissionRequirement) valid() bool {
	return safeAuthorizationValue(requirement.Permission) != "" &&
		safeAuthorizationValue(requirement.ResourceType) != "" &&
		safeAuthorizationValue(requirement.ResourceID) != ""
}

func (requirement PermissionRequirement) Description() string {
	resource := safeAuthorizationValue(requirement.ResourceType)
	if displayName := safeAuthorizationValue(requirement.DisplayName); displayName != "" {
		resource += fmt.Sprintf(" %q", displayName)
	}
	if resourceID := safeAuthorizationValue(requirement.ResourceID); resourceID != "" {
		resource += " (" + resourceID + ")"
	}
	return safeAuthorizationValue(requirement.Permission) + " on " + strings.TrimSpace(resource)
}

// ProductDescription is the normal CLI wording. Description retains the
// exact permission and resource IDs for JSON/advanced diagnostics only.
func (requirement PermissionRequirement) ProductDescription() string {
	return permissionAction(requirement.Permission) + " " + requirement.productResource()
}

// productResource identifies the app type without exposing resource IDs in normal CLI errors.
func (requirement PermissionRequirement) productResource() string {
	resourceType := safeAuthorizationValue(requirement.ResourceType)
	// Type-specific permissions give shared app resources their user-facing name.
	if resourceType == "app" {
		parts := strings.Split(requirement.Permission, ".")
		// Unknown legacy values keep a generic resource label instead of guessing a type.
		if len(parts) >= 3 {
			// Only supported app namespaces receive product labels.
			if label, ok := map[string]string{"sdk": "SDK", "mcp": "MCP server", "api": "REST API", "webhook": "webhook"}[parts[1]]; ok {
				resourceType = label
			}
		}
	}
	displayName := safeAuthorizationValue(requirement.DisplayName)
	if displayName != "" {
		return resourceType + " " + fmt.Sprintf("%q", displayName)
	}
	switch resourceType {
	case "workspace":
		return "this workspace"
	case "service", "bucket", "app", "SDK", "MCP server", "REST API", "webhook":
		return "the selected " + resourceType
	default:
		return "the requested resource"
	}
}

var productPermissionActions = map[string]string{
	"workspace.read":        "view",
	"workspace.update":      "change",
	"service.read":          "view",
	"service.consume":       "use",
	"service.manage":        "manage",
	"bucket.read":           "view",
	"bucket.values.read":    "view",
	"bucket.use":            "use",
	"bucket.manage":         "manage",
	"app.sdk.read":          "view",
	"app.sdk.use":           "use",
	"app.sdk.create":        "create SDKs in",
	"app.sdk.manage":        "manage",
	"app.sdk.tokens.manage": "manage execution tokens for",
	"app.mcp.read":          "view",
	"app.mcp.use":           "use",
	"app.mcp.create":        "create MCP servers in",
	"app.mcp.manage":        "manage",
	"app.mcp.tokens.manage": "manage execution tokens for",
	"app.api.read":          "view",
	"app.api.use":           "use",
	"app.api.create":        "create REST APIs in",
	"app.api.manage":        "manage",
	"app.api.tokens.manage": "manage execution tokens for",
	"app.webhook.read":      "view",
	"app.webhook.create":    "create webhooks in",
	"app.webhook.manage":    "manage",
	"connection.read":       "view connections in",
	"connection.manage":     "manage connections in",
	"access.read":           "view access activity for",
	"audit.read":            "view access activity for",
	"access.manage":         "manage team access for",
}

func permissionAction(permission string) string {
	if action := productPermissionActions[safeAuthorizationValue(permission)]; action != "" {
		return action
	}
	return "complete this action for"
}

func safeAuthorizationValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 128 || strings.Contains(strings.ToLower(value), "fsk_") {
		return ""
	}
	for _, char := range value {
		if unicode.IsControl(char) {
			return ""
		}
	}
	return value
}

// HealthStatus is the Engine's GET /health response shape.
type HealthStatus struct {
	Status      string `json:"status"`
	Plane       string `json:"plane"`
	Environment string `json:"environment"`
}

// Health calls the Engine's GET /health and returns its parsed status,
// including the --environment observability label (Task 8,
// engine_workspace_registration_plan.md) so callers like `workspace apply`'s
// production warning can react to it. Any error here (network failure,
// non-2xx, older Engine without the environment field decoding to "") is
// meant to be treated by callers as "couldn't determine environment" rather
// than a hard failure -- this is a plain health probe, not a critical path.
func (c *Client) Health() (*HealthStatus, error) {
	req, err := http.NewRequest("GET", c.BaseURL+"/health", nil)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return nil, fmt.Errorf("health check failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}

	var out HealthStatus
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Models

type Service struct {
	ID       string                   `json:"id"`
	Name     string                   `json:"name"`
	Slug     string                   `json:"slug"`
	Provider *ServiceProviderIdentity `json:"provider"`
	IsOwner  bool                     `json:"is_owner"`
	IsPublic bool                     `json:"is_public"`
}

// DisplaySlug returns the account-scoped reference accepted by subsequent
// CLI commands. A foreign public service must retain its provider qualifier;
// a service owned by the caller can use its bare slug.
func (s Service) DisplaySlug() string {
	if s.IsOwner || s.Provider == nil || s.Provider.Handle == "" {
		return s.Slug
	}
	return "@" + s.Provider.Handle + "/" + s.Slug
}

// ServiceProviderIdentity keeps the Registry's public ownership projection
// separate from its private account model. The CLI needs only the stable handle
// to construct an unambiguous service reference.
type ServiceProviderIdentity struct {
	Handle string `json:"handle"`
}

type ServiceVisibility struct {
	ServiceID string                   `json:"id"`
	IsOwner   bool                     `json:"is_owner"`
	IsPublic  bool                     `json:"is_public"`
	Slug      string                   `json:"slug"`
	Provider  *ServiceProviderIdentity `json:"provider"`
	// RateLimit/RetryConfig/Pagination/EventExtractionPath/IncomingWebhookConfig
	// are the provider-declared execution policy already published to the
	// Registry (via execution_policy.public: true), if any -- independent of
	// is_owner/is_public. Sync uses these together with IsOwner to round-trip
	// execution_policy.public back into workspace.yaml.
	RateLimit   *ServiceRateLimit   `json:"rate_limit"`
	RetryConfig *ServiceRetryConfig `json:"retry_config"`
	TimeoutMs   *int                `json:"timeout_ms"`
	Pagination  *ServicePagination  `json:"pagination"`
	// BaseURLOverride is nil unless this service's execution_policy has
	// published a base_url override -- distinct from the general "base_url"
	// GraphQL field (not fetched here) which merges override-if-set-else-spec-derived
	// and can't tell sync whether the value came from execution_policy.
	BaseURLOverride       *string                       `json:"base_url_override"`
	EventExtractionPath   *string                       `json:"event_extraction_path"`
	IncomingWebhookConfig *ServiceIncomingWebhookConfig `json:"incoming_webhook_config"`
}

type ServiceRateLimit = ratelimitpolicy.Config

const serviceRateLimitGraphQLFields = `
	version
	policies {
		name
		mode
		unit
		identity { inputs { kind binding name } }
		cost { default rules { operation cost } }
		algorithm
		fixed_window { limit duration_ms }
		rolling_window { limit duration_ms }
		token_bucket { capacity refill_units refill_interval_ms }
		concurrency { limit }
		response_signals {
			limit { source name path }
			remaining { source name path }
			reset { signal { source name path } format }
			cost { source name path }
		}
	}
	cooldown { statuses { min max } headers { name formats max_delay_ms } }
`

type ServiceRetryConfig = retrypolicy.Config

const serviceRetryGraphQLFields = `
	version
	rules {
		predicates {
			methods
			operation_kinds
			statuses { min max }
			errors
			body_replayability
			idempotency_key { requirement header }
			required_provider_headers
		}
		action {
			max_attempts
			max_elapsed_ms
			backoff { strategy base_delay_ms max_delay_ms jitter_ms }
			retry_after_headers { name formats max_delay_ms }
		}
	}
`

type ServicePagination = pagination.Config
type ServicePaginationRequestStep = pagination.RequestStep
type ServicePaginationResponsePlan = pagination.ResponsePlan
type ServicePaginationItemsSource = pagination.ItemsSource
type ServicePaginationResponseValue = pagination.ResponseValue
type ServicePaginationConditionalPath = pagination.ConditionalPath
type ServicePaginationRequestCondition = pagination.RequestCondition
type ServicePaginationItemSelector = pagination.ItemSelector
type ServicePaginationContinuationStep = pagination.ContinuationStep
type ServicePaginationOriginPolicy = pagination.OriginPolicy
type ServicePaginationTermination = pagination.Termination
type ServicePaginationShortPageTermination = pagination.ShortPageTermination
type ServicePaginationResponseCondition = pagination.ResponseCondition
type ServicePaginationGraphQLPlan = pagination.GraphQLPlan
type ServicePaginationGraphQLVariable = pagination.GraphQLVariable
type ServicePaginationGraphQLResultAlias = pagination.GraphQLResultAlias
type ServicePaginationIncrement = pagination.Increment
type ServicePaginationRequestTarget = pagination.RequestTarget
type ServicePaginationValueSource = pagination.ValueSource
type ServicePaginationScalar = pagination.Scalar
type ServicePaginationLimits = pagination.Limits

const servicePaginationGraphQLFields = `
	version
	request {
		state
		target { location name }
		value_type
		initial { type string integer boolean }
		constant { type string integer boolean }
		apply
	}
	response {
		items {
			path
			paths { path when { state operator value { type string integer boolean } } }
		}
		values {
			name
			source {
				location path name relation value_type
				paths { path when { state operator value { type string integer boolean } } }
				item { position path }
			}
		}
	}
	continuation {
		kind state response_value
		increment { mode value }
		origin { mode allowed_origins }
	}
	termination {
		stop_on_empty_items
		stop_on_short_page { request_state }
		stop_on_missing_values
		conditions { response_value state operator value { type string integer boolean } }
		repeated_value
	}
	graphql {
		variables { name state value_type }
		result_aliases { name alias }
		first_page_template
		subsequent_page_template
	}
	limits { max_pages max_items max_bytes max_duration_ms }
`

// ServiceIncomingWebhookConfig is the provider's webhook verification recipe
// -- auth mechanism + where to find the signature. It deliberately has no
// secret field: the Registry never publishes signing secrets (see
// plans/plan-service-config-restructure.md item 3), only the non-secret
// shape of how to verify a delivery.
type ServiceIncomingWebhookConfig struct {
	AuthType            string                  `json:"auth_type"`
	AuthLocation        string                  `json:"auth_location"`
	AuthKeyName         string                  `json:"auth_key_name"`
	SignatureHeader     string                  `json:"signature_header"`
	VerificationHeaders []string                `json:"verification_headers"`
	SignaturePolicy     *signaturepolicy.Config `json:"signature_policy,omitempty"`
}

const serviceSignaturePolicyGraphQLFields = `
	version
	rules {
		name kind
		response { value { location name path } body_field status_code }
		predicates { source { location name path } operator value }
		verification {
			kind
			signature {
				secret_ref
				signature { location name path }
				components { value kind names join algorithm encoding }
				timestamp { header max_age_ms max_future_ms }
				algorithm encoding comparison prefix component_separator
			}
			jwt { secret_ref token { location name path } algorithms issuer audience clock_skew_ms }
			challenge { value { location name path } body_field status_code }
		}
	}
`

// ConnectionProfileRevision is the immutable Registry result printed by the
// provider publication command. It intentionally excludes the profile body.
type ConnectionProfileRevision struct {
	ProfileID        string `json:"profile_id"`
	ServiceID        string `json:"service_id"`
	ServiceVersionID string `json:"service_version_id"`
	Revision         int    `json:"revision"`
	ProfileHash      string `json:"profile_hash"`
	Provenance       string `json:"provenance"`
}

type Integration struct {
	ID                   string                  `json:"id"`
	Name                 string                  `json:"name"`
	Path                 string                  `json:"path"`
	Method               string                  `json:"method"`
	Description          string                  `json:"description"`
	ServiceID            string                  `json:"service_id"`
	SecurityRequirements SecurityRequirements    `json:"security_requirements"`
	Documentation        *OperationDocumentation `json:"documentation,omitempty"`
}

// SecurityRequirements preserves Registry ordering because alternatives are
// tried in declaration order by the runtime. The CLI only transports and
// displays this shape; Registry and Engine remain its semantic authorities.
type SecurityRequirements []SecurityAlternative

type SecurityAlternative struct {
	Schemes         []SecurityRequirement    `json:"schemes"`
	ServerSelection *SecurityServerSelection `json:"server_selection,omitempty"`
}

type SecurityServerSelection struct {
	Scheme    string `json:"scheme"`
	ServerURL string `json:"server_url"`
}

type SecurityRequirement struct {
	Scheme string   `json:"scheme"`
	Scopes []string `json:"scopes"`
}

const securityRequirementsGraphQLFields = `
	security_requirements {
		schemes { scheme scopes }
		server_selection
	}
`

type WorkspaceService struct {
	ID               string                    `json:"id"`
	WorkspaceID      string                    `json:"workspace_id"`
	ServiceID        string                    `json:"service_id"`
	ServiceVersionID string                    `json:"service_version_id"`
	Version          string                    `json:"version"`
	EnabledVersions  []WorkspaceServiceVersion `json:"enabled_versions"`
	ServiceName      string                    `json:"service_name"`
	// ServiceSlug is what `service show <slug>` / `service operation list <slug>` actually expect -- the Engine resolves it fresh from the
	// Registry on every list call, so it may be empty if that lookup failed
	// (Registry unreachable), not just if the service genuinely has none.
	// Already provider-qualified ("@provider/slug") for services this
	// account doesn't own, since a bare slug is only unique per-account.
	ServiceSlug string `json:"service_slug"`
	AddedBy     string `json:"added_by"`
	CreatedAt   string `json:"created_at"`
}

type WorkspaceServiceVersion struct {
	ID               string `json:"id"`
	ServiceVersionID string `json:"service_version_id"`
	Version          string `json:"version"`
	Status           string `json:"status"`
	CreatedAt        string `json:"created_at"`
	EnabledAt        string `json:"enabled_at"`
}

// WorkspaceConnectionProfile is the secret-free routing snapshot returned for declarative reconstruction.
type WorkspaceConnectionProfile struct {
	ServiceID         string `json:"service_id"`
	ServiceVersionID  string `json:"service_version_id"`
	AuthType          string `json:"auth_type"`
	RegistryProfileID string `json:"registry_profile_id"`
	Provenance        string `json:"provenance"`
	// IsPublic mirrors whether this profile was published to the Registry via
	// connection_profiles[*].public: true, so sync can round-trip that intent
	// back into workspace.yaml instead of dropping it on the next sync.
	IsPublic bool           `json:"is_public"`
	Profile  map[string]any `json:"profile"`
}

type InjectionConfig struct {
	Value    string `json:"value"`
	Location string `json:"location"`
	Name     string `json:"name"`
	Mode     string `json:"mode,omitempty"`
}

// ListWorkspaceServices assembles a complete snapshot through Engine's bounded, authorized page resolver.
func (c *Client) ListWorkspaceServices(names ...string) ([]WorkspaceService, error) {
	return c.workspaceServicePages(names, "", false)
}

// ListWebhookWorkspaceServices lists only authorized workspace services whose active contract declares webhook events.
func (c *Client) ListWebhookWorkspaceServices(names ...string) ([]WorkspaceService, error) {
	return c.workspaceServicePages(names, "", true)
}

// SearchWorkspaceServices uses the same authorized free-text matching as the workspace UI.
func (c *Client) SearchWorkspaceServices(q string) ([]WorkspaceService, error) {
	return c.workspaceServicePages(nil, strings.TrimSpace(q), false)
}

// SearchWebhookWorkspaceServices searches only authorized workspace services that declare webhook events.
func (c *Client) SearchWebhookWorkspaceServices(q string) ([]WorkspaceService, error) {
	return c.workspaceServicePages(nil, strings.TrimSpace(q), true)
}

// workspaceServicePages shares bounded pagination while preserving exact-reference listing for config workflows.
func (c *Client) workspaceServicePages(names []string, search string, hasWebhooks bool) ([]WorkspaceService, error) {
	const pageSize = 100
	query := `
  query WorkspaceServices($names: [String], $limit: Int, $offset: Int) {
   workspaceServicePage(names: $names, limit: $limit, offset: $offset) {
    total
    data {
     id workspace_id service_id service_version_id version
     service_name service_slug added_by created_at
     enabled_versions { id service_version_id version status created_at enabled_at }
    }
   }
  }
 `
	// Only search callers require the q argument; ordinary listing remains compatible with older Engines.
	if search != "" {
		query = strings.Replace(query, "$names: [String],", "$q: String, $names: [String],", 1)
		query = strings.Replace(query, "workspaceServicePage(names:", "workspaceServicePage(q: $q, names:", 1)
	}
	// Only webhook-filtered callers pass has_webhooks so non-webhook commands stay compatible with older Engines.
	if hasWebhooks {
		query = strings.Replace(query, "$limit: Int,", "$hasWebhooks: Boolean, $limit: Int,", 1)
		query = strings.Replace(query, "limit: $limit,", "has_webhooks: $hasWebhooks, limit: $limit,", 1)
	}
	variables := map[string]any{"names": names, "limit": pageSize}
	// Exact-reference queries never acquire fuzzy semantics through an implicit fallback.
	if search != "" {
		variables["q"] = search
	}
	// Delegate webhook availability filtering to Engine's SQL query rather than filtering client-side.
	if hasWebhooks {
		variables["hasWebhooks"] = true
	}
	services := make([]WorkspaceService, 0)
	seen := make(map[string]bool)
	total := -1
	// Each successful page must advance toward the original total; incomplete snapshots must never reach sync.
	for offset := 0; ; offset += pageSize {
		var resp struct {
			Page *struct {
				Services *[]WorkspaceService `json:"data"`
				Total    *int                `json:"total"`
			} `json:"workspaceServicePage"`
		}
		// Reuse the same filters and credentials for every page of this snapshot.
		variables["offset"] = offset
		if err := c.EngineGraphQL(query, variables, &resp); err != nil {
			return nil, fmt.Errorf("list workspace services at offset %d: %w", offset, err)
		}
		// Missing metadata cannot prove an empty workspace or safe pagination completion.
		if resp.Page == nil || resp.Page.Services == nil || resp.Page.Total == nil || *resp.Page.Total < 0 {
			return nil, fmt.Errorf("incomplete workspace service page at offset %d", offset)
		}
		// Pin the advertised size so concurrent membership changes fail safely instead of producing a mixed snapshot.
		if total < 0 {
			total = *resp.Page.Total
		}
		// A changing total requires a fresh read rather than returning partially collected memberships.
		if *resp.Page.Total != total {
			return nil, fmt.Errorf("workspace service total changed during pagination")
		}
		expected := min(pageSize, total-offset)
		// A short or oversized page cannot satisfy the requested offset range and must not drive another iteration.
		if len(*resp.Page.Services) != expected {
			return nil, fmt.Errorf("incomplete workspace service page at offset %d: got %d services, expected %d", offset, len(*resp.Page.Services), expected)
		}
		// Repeated identities can reveal an offset shift even when concurrent changes preserve the total.
		for _, service := range *resp.Page.Services {
			// Refuse duplicate memberships so sync cannot silently lose one service while counting another twice.
			if seen[service.ServiceID] {
				return nil, fmt.Errorf("duplicate workspace service %q during pagination", service.ServiceID)
			}
			seen[service.ServiceID] = true
		}
		services = append(services, (*resp.Page.Services)...)
		// Return only after the full advertised snapshot has been collected, including a genuinely empty workspace.
		if len(services) == total {
			return services, nil
		}
	}
}

// ListWorkspaceConnectionProfiles reads routing policy without exposing or depending on bucket credentials.
func (c *Client) ListWorkspaceConnectionProfiles() ([]WorkspaceConnectionProfile, error) {
	query := `
		query WorkspaceConnectionProfiles {
			workspaceConnectionProfiles {
				service_id
				service_version_id
				auth_type
				registry_profile_id
				provenance
				is_public
				profile
			}
		}
	`
	var resp struct {
		Profiles []WorkspaceConnectionProfile `json:"workspaceConnectionProfiles"`
	}
	err := c.EngineGraphQL(query, nil, &resp)
	return resp.Profiles, err
}

// WorkspaceWebhook is one registered webhook for a workspace service --
// visibility-only (Task 8 of engine_owned_webhooks_plan.md), so it
// deliberately has no signing-secret field to decode into: the server never
// sends it back.
type WorkspaceWebhook struct {
	Label     string `json:"label"`
	Slug      string `json:"slug"`
	CreatedAt string `json:"created_at"`
	// Signature is "set" or "none" -- the server never returns the secret_ref
	// itself here, only whether one is configured (see webhookSignatureStatus,
	// engine-release/internal/engine/api/connect_graphql.go).
	Signature string `json:"signature"`
}

// ListWorkspaceWebhooks looks up every webhook registration for one workspace
// service, so a user can find a registration's URL again without re-running
// workspace apply just to see the printout it produced once at apply time.
func (c *Client) ListWorkspaceWebhooks(serviceID string) ([]WorkspaceWebhook, error) {
	query := `
		query WorkspaceWebhooks($serviceId: String!) {
			workspaceWebhooks(service_id: $serviceId) { label slug created_at signature }
		}
	`
	var resp struct {
		Webhooks []WorkspaceWebhook `json:"workspaceWebhooks"`
	}
	err := c.EngineGraphQL(query, map[string]any{"serviceId": serviceID}, &resp)
	return resp.Webhooks, err
}

type ConnectSessionStartResponse struct {
	AuthorizeURL string `json:"authorize_url"`
	ExpiresAt    string `json:"expires_at"`
}

type ConnectionResource struct {
	ID                 string   `json:"id"`
	ConnectionID       string   `json:"connection_id"`
	ServiceID          string   `json:"service_id"`
	ProviderResourceID string   `json:"provider_resource_id"`
	ResourceType       string   `json:"resource_type"`
	DisplayName        string   `json:"display_name"`
	BaseURL            string   `json:"base_url"`
	Scopes             []string `json:"scopes"`
	IsDefault          bool     `json:"is_default"`
	CreatedAt          string   `json:"created_at"`
	UpdatedAt          string   `json:"updated_at"`
}

// ListConnectionResources reads the already-filtered Engine resource list;
// provider discovery bodies and token material never reach the CLI.
func (c *Client) ListConnectionResources(connectionID string) ([]ConnectionResource, error) {
	query := `query ConnectionResources($connectionId: String!) {
		connectionResources(connection_id: $connectionId) {
			id connection_id service_id provider_resource_id resource_type display_name base_url scopes is_default created_at updated_at
		}
	}`
	var response struct {
		Resources []ConnectionResource `json:"connectionResources"`
	}
	err := c.EngineGraphQL(query, map[string]any{"connectionId": connectionID}, &response)
	return response.Resources, err
}

// SetDefaultConnectionResource uses the audited GraphQL mutation shared with
// UI so all user-triggered default changes follow one ownership path.
func (c *Client) SetDefaultConnectionResource(connectionID, resourceID string) (*ConnectionResource, error) {
	query := `mutation SetDefaultConnectionResource($connectionId: String!, $resourceId: String!) {
		setDefaultConnectionResource(connection_id: $connectionId, resource_id: $resourceId) {
			id connection_id service_id provider_resource_id resource_type display_name base_url scopes is_default created_at updated_at
		}
	}`
	var response struct {
		Resource ConnectionResource `json:"setDefaultConnectionResource"`
	}
	err := c.EngineGraphQL(query, map[string]any{"connectionId": connectionID, "resourceId": resourceID}, &response)
	if err != nil {
		return nil, err
	}
	return &response.Resource, nil
}

// RediscoverConnectionResources invokes the audited Engine lifecycle action and
// returns only the reconciled non-secret resource projection.
func (c *Client) RediscoverConnectionResources(connectionID string) ([]ConnectionResource, error) {
	query := `mutation RediscoverConnectionResources($connectionId: String!) {
		rediscoverConnectionResources(connection_id: $connectionId) {
			id connection_id service_id provider_resource_id resource_type display_name base_url scopes is_default created_at updated_at
		}
	}`
	var response struct {
		Resources []ConnectionResource `json:"rediscoverConnectionResources"`
	}
	err := c.EngineGraphQL(query, map[string]any{"connectionId": connectionID}, &response)
	return response.Resources, err
}

// StartConnectSession sends app-agnostic bucket routing separately from optional audit attribution.
func (c *Client) StartConnectSession(bucketID, serviceID, endUserRef, createdByAppID, authType, authName, authRef string, resourceInput map[string]string, scopes []string) (*ConnectSessionStartResponse, error) {
	query := `
		mutation StartConnectSession($bucketId: String!, $serviceId: String!, $endUserRef: String!, $createdByAppId: String, $authType: String, $authName: String, $authRef: String, $resourceInput: EngineJSON, $scopes: [String!]) {
			startConnectSession(bucket_id: $bucketId, service_id: $serviceId, end_user_ref: $endUserRef, created_by_app_id: $createdByAppId, auth_type: $authType, auth_name: $authName, auth_ref: $authRef, resource_input: $resourceInput, scopes: $scopes) {
				authorize_url
				expires_at
			}
		}
	`
	vars := map[string]any{
		"bucketId":   bucketID,
		"serviceId":  serviceID,
		"endUserRef": endUserRef,
	}
	if strings.TrimSpace(createdByAppID) != "" {
		vars["createdByAppId"] = createdByAppID
	}
	// Explicit selectors are sent together; omission lets Engine choose the sole OAuth/OIDC scheme.
	if strings.TrimSpace(authType) != "" || strings.TrimSpace(authName) != "" {
		vars["authType"] = authType
		vars["authName"] = authName
	}
	// The complete reference is forwarded as one value so the Engine owns grammar and source admission.
	if strings.TrimSpace(authRef) != "" {
		vars["authRef"] = authRef
	}
	if len(resourceInput) > 0 {
		vars["resourceInput"] = resourceInput
	}
	if len(scopes) > 0 {
		vars["scopes"] = scopes
	}

	var resp struct {
		StartConnectSession ConnectSessionStartResponse `json:"startConnectSession"`
	}

	err := c.EngineGraphQL(query, vars, &resp)
	if err != nil {
		return nil, err
	}

	return &resp.StartConnectSession, nil
}

func (c *Client) ServiceVisibilities(serviceIDs []string) (map[string]ServiceVisibility, error) {
	out := map[string]ServiceVisibility{}
	if len(serviceIDs) == 0 {
		return out, nil
	}
	query := `
		query ServiceVisibilities($serviceIds: [String!]!) {
			servicesByIds(serviceIds: $serviceIds) {
				id
				slug
					provider { handle }
				is_owner
				is_public
				rate_limit {` + serviceRateLimitGraphQLFields + `}
				retry_config {` + serviceRetryGraphQLFields + `}
				timeout_ms
				pagination {` + servicePaginationGraphQLFields + `}
				event_extraction_path
					incoming_webhook_config { auth_type auth_location auth_key_name signature_header verification_headers signature_policy {` + serviceSignaturePolicyGraphQLFields + `} }
					base_url_override
			}
		}
	`
	var resp struct {
		ServicesByIDs []ServiceVisibility `json:"servicesByIds"`
	}
	if err := c.GraphQL(query, map[string]any{"serviceIds": serviceIDs}, &resp); err != nil {
		return nil, err
	}
	for _, svc := range resp.ServicesByIDs {
		out[svc.ServiceID] = svc
	}
	return out, nil
}

type ServiceVersion struct {
	ExecutionContractEnvelope
	ID            string                `json:"id"`
	ServiceID     string                `json:"service_id"`
	Name          string                `json:"name"`
	Status        string                `json:"status"`
	CreatedAt     string                `json:"created_at"`
	Documentation *ServiceDocumentation `json:"documentation,omitempty"`
	// IsPublic/RateLimit/RetryConfig mirror ServiceVisibility's identically
	// named fields, but scoped to this one version rather than the service as
	// a whole. Sync uses these to round-trip version_policies[*].public and
	// version_policies[*].execution_policy back into workspace.yaml.
	IsPublic    bool                `json:"is_public"`
	RateLimit   *ServiceRateLimit   `json:"rate_limit"`
	RetryConfig *ServiceRetryConfig `json:"retry_config"`
	TimeoutMs   *int                `json:"timeout_ms"`
	Pagination  *ServicePagination  `json:"pagination"`
	// BaseURLOverride mirrors ServiceVisibility.BaseURLOverride, scoped to
	// this version.
	BaseURLOverride       *string                       `json:"base_url_override"`
	EventExtractionPath   *string                       `json:"event_extraction_path"`
	IncomingWebhookConfig *ServiceIncomingWebhookConfig `json:"incoming_webhook_config"`
}

// ServiceVersionSummary is the bounded list projection for identity and
// execution compatibility. Keeping it separate from ServiceVersion prevents a
// routine list from fetching documentation and complete policy JSON.
type ServiceVersionSummary struct {
	ExecutionContractEnvelope
	ID        string `json:"id"`
	ServiceID string `json:"service_id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
	IsPublic  bool   `json:"is_public"`
}

type ServiceServer struct {
	URL         string           `json:"url"`
	Name        string           `json:"name,omitempty"`
	Description string           `json:"description,omitempty"`
	Environment string           `json:"environment,omitempty"`
	IsDefault   bool             `json:"is_default,omitempty"`
	Variables   []ServerVariable `json:"variables,omitempty"`
}

type ServerVariable struct {
	Name     string   `json:"name"`
	Default  *string  `json:"default,omitempty"`
	Enum     []string `json:"enum,omitempty"`
	Required bool     `json:"required"`
}

type AuthConfig struct {
	Name                    string                        `json:"name,omitempty"`
	Type                    string                        `json:"type"`
	Scheme                  string                        `json:"scheme,omitempty"`
	BasicPasswordMode       BasicPasswordMode             `json:"basic_password_mode,omitempty"`
	Location                string                        `json:"location,omitempty"`
	KeyName                 string                        `json:"key_name,omitempty"`
	TokenEndpointAuthMethod TokenEndpointAuthMethod       `json:"token_endpoint_auth_method,omitempty"`
	OpenIDConnectURL        string                        `json:"open_id_connect_url,omitempty"`
	OAuth2MetadataURL       string                        `json:"oauth2_metadata_url,omitempty"`
	Deprecated              *bool                         `json:"deprecated,omitempty"`
	PKCERequired            bool                          `json:"pkce_required,omitempty"`
	ScopesDelimiter         string                        `json:"scopes_delimiter,omitempty"`
	ExtraAuthParams         map[string]string             `json:"extra_auth_params,omitempty"`
	ExtraTokenParams        map[string]string             `json:"extra_token_params,omitempty"`
	RefreshTokenRequired    bool                          `json:"refresh_token_required,omitempty"`
	RefreshTokenRotates     bool                          `json:"refresh_token_rotates,omitempty"`
	OAuth2Flows             map[string]OAuth2FlowContract `json:"oauth2_flows,omitempty"`
	Strategy                *AuthRuntimeStrategy          `json:"strategy,omitempty"`
	PolicyProvenance        map[string]string             `json:"policy_provenance,omitempty"`
}

type OAuth2FlowContract struct {
	AuthorizationURL       string            `json:"authorization_url,omitempty"`
	DeviceAuthorizationURL string            `json:"device_authorization_url,omitempty"`
	TokenURL               string            `json:"token_url,omitempty"`
	RefreshURL             string            `json:"refresh_url,omitempty"`
	Scopes                 map[string]string `json:"scopes"`
}

type AuthRuntimeStrategy struct {
	Kind      string                 `json:"kind"`
	OAuth1    *OAuth1Strategy        `json:"oauth1,omitempty"`
	Challenge *HTTPChallengeStrategy `json:"challenge,omitempty"`
}

type OAuth1Strategy struct {
	SignatureMethod   string `json:"signature_method"`
	ParameterLocation string `json:"parameter_location"`
}

type HTTPChallengeStrategy struct {
	Scheme string `json:"scheme"`
}

// BasicPasswordMode is intentionally an unconstrained transport string here;
// Registry validates the frozen vocabulary and Engine applies its behavior.
type BasicPasswordMode string

// TokenEndpointAuthMethod mirrors Registry's validated, credential-free OAuth
// transport contract. The CLI carries it verbatim and does not infer provider behavior.
type TokenEndpointAuthMethod string

const (
	TokenEndpointAuthMethodClientSecretBasic TokenEndpointAuthMethod = "client_secret_basic"
	TokenEndpointAuthMethodClientSecretPost  TokenEndpointAuthMethod = "client_secret_post"
)

const serviceServerGraphQLFields = `
	url
	name
	description
	environment
	is_default
	variables { name default enum required }
`

const serviceAuthConfigGraphQLFields = `
	name
	type
	scheme
	basic_password_mode
	location
	key_name
	token_endpoint_auth_method
	open_id_connect_url
	oauth2_metadata_url
	deprecated
	pkce_required
	scopes_delimiter
	extra_auth_params
	extra_token_params
	refresh_token_required
	refresh_token_rotates
	oauth2_flows
	strategy
	policy_provenance
`

type ServiceInfo struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Slug        string          `json:"slug"`
	BaseURL     string          `json:"base_url"`
	Servers     []ServiceServer `json:"servers"`
	AuthConfigs []AuthConfig    `json:"auth_configs"`
	// Provider/IsOwner mirror ServiceVisibility -- Provider is only ever set
	// (by the Registry) for a service this account doesn't own. Slug is bare
	// regardless of ownership (slugs are only unique per-account), so
	// DisplaySlug is what callers should print back to a user, not Slug
	// directly.
	Provider *ServiceProviderIdentity `json:"provider"`
	IsOwner  bool                     `json:"is_owner"`
}

// DisplaySlug returns what a user should be shown/type back for this
// service: the bare slug if they own it, "@provider/slug" otherwise. Safe to
// call unconditionally here (unlike the Engine's workspace-service listing,
// which needs an explicit is_public check) because `service <slug> show`
// only ever returns a non-owned service when it's public in the first place
// -- the Registry's own resolveAccountScopedService already gates on that
// before this struct is ever populated.
func (s *ServiceInfo) DisplaySlug() string {
	if s.IsOwner || s.Provider == nil || s.Provider.Handle == "" {
		return s.Slug
	}
	return "@" + s.Provider.Handle + "/" + s.Slug
}

// GetServiceLatestVersion resolves one service reference without manufacturing an explicit empty provider identity.
func (c *Client) GetServiceLatestVersion(serviceSlug string) (string, error) {
	query := `
		query GetServiceLatestVersion($id: String!, $provider: String) {
			service(id: $id, provider: $provider) {
				service_versions(limit: 1) {
					name
				}
			}
		}
	`
	var resp struct {
		Service *struct {
			ServiceVersions []struct {
				Name string `json:"name"`
			} `json:"service_versions"`
		} `json:"service"`
	}
	vars := serviceReferenceGraphQLVariables("id", serviceSlug)
	if err := c.GraphQL(query, vars, &resp); err != nil {
		return "", err
	}
	if resp.Service == nil {
		return "", fmt.Errorf("service not found: %s", serviceSlug)
	}
	if len(resp.Service.ServiceVersions) == 0 {
		return "", fmt.Errorf("no versions found for service %s", serviceSlug)
	}
	return resp.Service.ServiceVersions[0].Name, nil
}

// GetServiceInfo preserves Registry's distinction between an omitted owner namespace and an explicit provider.
func (c *Client) GetServiceInfo(serviceSlug string) (*ServiceInfo, error) {
	query := `
		query GetServiceInfo($id: String!, $provider: String) {
			service(id: $id, provider: $provider) {
				id
				name
				description
				slug
				base_url
					provider { handle }
				is_owner
				servers {
					` + serviceServerGraphQLFields + `
				}
				auth_configs {
					` + serviceAuthConfigGraphQLFields + `
				}
			}
		}
	`
	var resp struct {
		Service *ServiceInfo `json:"service"`
	}
	err := c.GraphQL(query, serviceReferenceGraphQLVariables("id", serviceSlug), &resp)
	return resp.Service, err
}

// ServiceVersions requests the complete version contract for one owner-relative or provider-qualified service reference.
func (c *Client) ServiceVersions(serviceSlug string) ([]ServiceVersion, error) {
	query := `
		query ServiceVersions($serviceId: String!, $provider: String) {
			serviceVersions(serviceId: $serviceId, provider: $provider) {
				contract_version
				required_capabilities
				id
				service_id
				name
				status
				created_at
				documentation
				is_public
				rate_limit {` + serviceRateLimitGraphQLFields + `}
				retry_config {` + serviceRetryGraphQLFields + `}
				timeout_ms
				pagination {` + servicePaginationGraphQLFields + `}
				event_extraction_path
					incoming_webhook_config { auth_type auth_location auth_key_name signature_header verification_headers signature_policy {` + serviceSignaturePolicyGraphQLFields + `} }
					base_url_override
			}
		}
	`
	var resp struct {
		ServiceVersions []ServiceVersion `json:"serviceVersions"`
	}
	err := c.GraphQL(query, serviceReferenceGraphQLVariables("serviceId", serviceSlug), &resp)
	return resp.ServiceVersions, err
}

// ServiceVersionSummaries uses a deliberately lean GraphQL selection because
// version listing and target resolution never need documentation or policies.
func (c *Client) ServiceVersionSummaries(serviceSlug string) ([]ServiceVersionSummary, error) {
	query := `
		query ServiceVersionSummaries($serviceId: String!, $provider: String) {
			serviceVersions(serviceId: $serviceId, provider: $provider) {
				contract_version
				required_capabilities
				id
				service_id
				name
				status
				created_at
				is_public
			}
		}
	`
	var resp struct {
		ServiceVersions []ServiceVersionSummary `json:"serviceVersions"`
	}
	err := c.GraphQL(query, serviceReferenceGraphQLVariables("serviceId", serviceSlug), &resp)
	return resp.ServiceVersions, err
}

// SetConnectionProfile appends an owner-authorized immutable provider profile
// revision. Registry owns provenance, visibility, and stream identity.
func (c *Client) SetConnectionProfile(serviceID, serviceVersionID, name string, profile map[string]any) (*ConnectionProfileRevision, error) {
	query := `mutation SetConnectionProfile($serviceId: String!, $serviceVersionId: String!, $name: String!, $config: JSON!) {
		setConnectionProfile(service_id: $serviceId, service_version_id: $serviceVersionId, name: $name, config: $config) {
			profile_id service_id service_version_id revision profile_hash provenance
		}
	}`
	var response struct {
		Profile *ConnectionProfileRevision `json:"setConnectionProfile"`
	}
	if err := c.GraphQL(query, map[string]any{
		"serviceId": serviceID, "serviceVersionId": serviceVersionID, "name": name, "config": profile,
	}, &response); err != nil {
		return nil, err
	}
	return response.Profile, nil
}

// ServiceReference is the normalized provider-aware identity shared by Registry
// and Engine lookup callers. ProviderPrefixed lets identity-only callers reject
// malformed qualifiers while lexical search callers preserve them as text.
type ServiceReference struct {
	Raw              string
	Slug             string
	Provider         string
	ProviderPrefixed bool
	Qualified        bool
}

// ParseServiceReference recognizes only a complete @provider/slug identity so
// lexical-capable callers can retain incomplete qualifiers as ordinary text.
func ParseServiceReference(ref string) ServiceReference {
	raw := strings.TrimSpace(ref)
	rest, hasPrefix := strings.CutPrefix(raw, "@")
	// Ordinary search text never carries provider identity.
	if !hasPrefix {
		return ServiceReference{Raw: raw, Slug: raw}
	}
	provider, slug, hasSeparator := strings.Cut(rest, "/")
	// Empty or nested segments cannot be stable Registry identity, so preserve
	// the complete text for lexical search rather than partially interpreting it.
	if !hasSeparator || provider == "" || slug == "" || strings.Contains(slug, "/") ||
		strings.TrimSpace(provider) != provider || strings.TrimSpace(slug) != slug ||
		hasUnsafeServiceReferenceRune(provider+slug) {
		return ServiceReference{Raw: raw, Slug: raw, ProviderPrefixed: true}
	}
	return ServiceReference{Raw: raw, Slug: slug, Provider: provider, ProviderPrefixed: true, Qualified: true}
}

// hasUnsafeServiceReferenceRune rejects every whitespace or control rune so
// identity-only callers cannot pass terminal escapes hidden inside a qualifier.
func hasUnsafeServiceReferenceRune(value string) bool {
	return strings.IndexFunc(value, unsafeServiceReferenceRune) >= 0
}

// unsafeServiceReferenceRune defines the non-identity characters rejected by
// the shared provider-qualified parser.
func unsafeServiceReferenceRune(char rune) bool {
	return unicode.IsSpace(char) || unicode.IsControl(char)
}

// splitProviderQualifiedServiceRef retains the narrow tuple used by existing
// Registry queries while delegating all grammar decisions to the shared parser.
func splitProviderQualifiedServiceRef(ref string) (string, string) {
	parsed := ParseServiceReference(ref)
	return parsed.Slug, parsed.Provider
}

// serviceReferenceGraphQLVariables omits the optional provider for bare refs because Registry reserves omission for the caller-owned namespace.
func serviceReferenceGraphQLVariables(referenceArgument, ref string) map[string]any {
	slug, provider := splitProviderQualifiedServiceRef(ref)
	variables := map[string]any{referenceArgument: slug}
	// A provider variable is sent only when the user selected a qualified namespace; an empty value is intentionally invalid server input.
	if provider != "" {
		variables["provider"] = provider
	}
	return variables
}

// ServiceLookupName returns the service segment used by Engine's bounded name
// lookup while keeping qualified-reference parsing owned by the API package.
func ServiceLookupName(ref string) string {
	return ParseServiceReference(ref).Slug
}

const serviceSearchGraphQLFields = `
		id
		name
		slug
		provider { handle }
		is_owner
		is_public
`

// SearchServices performs the existing one-query Registry catalogue search.
func (c *Client) SearchServices(q string) ([]Service, error) {
	query := `
		query SearchServices($q: String!) {
			searchServices(q: $q) {
				` + serviceSearchGraphQLFields + `
			}
		}
	`
	var resp struct {
		SearchServices []Service `json:"searchServices"`
	}
	err := c.GraphQL(query, map[string]any{"q": q}, &resp)
	return resp.SearchServices, err
}

// SearchServicesBatch resolves independent service references through the
// Registry's set-based field so composite CLI commands avoid N+1 DB searches.
func (c *Client) SearchServicesBatch(queries []string) (map[string][]Service, error) {
	// An empty composite has no Registry work and must not issue a malformed
	// zero-field GraphQL operation.
	if len(queries) == 0 {
		return map[string][]Service{}, nil
	}

	query := `
		query ServiceCandidatesByRefs($refs: [String!]!, $limitPerRef: Int!) {
			serviceCandidatesByRefs(refs: $refs, limitPerRef: $limitPerRef) {
				ref
				candidates { ` + serviceSearchGraphQLFields + ` }
			}
		}
	`
	var response struct {
		Results []struct {
			Ref        string    `json:"ref"`
			Candidates []Service `json:"candidates"`
		} `json:"serviceCandidatesByRefs"`
	}
	if err := c.GraphQL(query, map[string]any{"refs": queries, "limitPerRef": 20}, &response); err != nil {
		return nil, err
	}

	results := make(map[string][]Service, len(queries))
	for _, result := range response.Results {
		results[result.Ref] = result.Candidates
	}
	return results, nil
}

func (c *Client) SearchEndpoints(serviceID, version, q string) ([]Integration, error) {
	return c.SearchEndpointsPage(serviceID, version, q, PageOptions{})
}

func (c *Client) SearchEndpointsPage(serviceID, version, q string, opts PageOptions) ([]Integration, error) {
	query := `
		query SearchEndpoints($serviceId: String!, $version: String, $q: String!, $limit: Int, $offset: Int) {
			searchEndpoints(serviceId: $serviceId, version: $version, q: $q, limit: $limit, offset: $offset) {
				id
				name
				path
				method
				description
				documentation
				service_id
				` + securityRequirementsGraphQLFields + `
			}
		}
	`
	var resp struct {
		SearchEndpoints []Integration `json:"searchEndpoints"`
	}
	err := c.GraphQL(query, map[string]any{"serviceId": serviceID, "version": version, "q": q, "limit": normalLimit(opts.Limit), "offset": normalOffset(opts.Offset)}, &resp)
	return resp.SearchEndpoints, err
}

func (c *Client) ServiceOperations(serviceID, version string) ([]Integration, error) {
	query := `
		query ServiceOperations($serviceId: String!, $version: String) {
			serviceOperations(serviceId: $serviceId, version: $version) {
				id
				name
				path
				method
				description
				documentation
				service_id
				` + securityRequirementsGraphQLFields + `
			}
		}
	`
	var resp struct {
		ServiceOperations []Integration `json:"serviceOperations"`
	}
	err := c.GraphQL(query, map[string]any{"serviceId": serviceID, "version": version}, &resp)
	return resp.ServiceOperations, err
}

type Webhook struct {
	ID          string                    `json:"id"`
	Name        string                    `json:"name"`
	Description string                    `json:"description"`
	Contract    *InboundOperationContract `json:"contract,omitempty"`
}

// FetchWebhooks reads the webhook catalogue from one exact immutable service version.
func (c *Client) FetchWebhooks(serviceID, version string) ([]Webhook, error) {
	query := `
		query FetchWebhooks($id: String!, $version: String) {
			service(id: $id, version: $version) {
				webhooks {
					id
					name
					description
					contract
				}
			}
		}
	`
	var resp struct {
		Service struct {
			Webhooks []Webhook `json:"webhooks"`
		} `json:"service"`
	}
	err := c.GraphQL(query, map[string]any{"id": serviceID, "version": version}, &resp)
	return resp.Service.Webhooks, err
}

type IntentService struct {
	Name                string   `json:"name"`
	EndpointQuery       string   `json:"endpoint_query"`
	EndpointQueries     []string `json:"endpoint_queries"`
	SelectAllOperations bool     `json:"select_all_operations"`
	EventQueries        []string `json:"event_queries"`
}

type IntentPayload struct {
	Clarification    string          `json:"clarification"`
	Action           string          `json:"action"`
	Target           string          `json:"target"`
	Sequential       bool            `json:"sequential"`
	Kind             string          `json:"kind"`
	Name             string          `json:"name"`
	Language         string          `json:"language"`
	Description      string          `json:"description"`
	WebhookRequested bool            `json:"webhook_requested"`
	Services         []IntentService `json:"services"`
}

// ParseSDKIntent retains the original SDK-only projection for compatibility with the dormant cart workflow.
func (c *Client) ParseSDKIntent(q string) (*IntentPayload, error) {
	query := `
		query ParseSDKIntent($q: String!) {
			parseSDKIntent(q: $q) {
				services {
					name
					endpoint_query
				}
			}
		}
	`
	var resp struct {
		ParseSDKIntent IntentPayload `json:"parseSDKIntent"`
	}
	err := c.GraphQL(query, map[string]any{"q": q}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp.ParseSDKIntent, nil
}

// ParsePromptIntent preserves the context-free entry point for app discovery.
func (c *Client) ParsePromptIntent(q string) (*IntentPayload, error) {
	return c.ParsePromptIntentWithContext(q, "")
}

// ParsePromptIntentWithContext supplies only app identity and service names when interpreting an existing app update.
func (c *Client) ParsePromptIntentWithContext(q, appContext string) (*IntentPayload, error) {
	query := `
		query ParsePromptIntent($q: String!, $appContext: String!) {
			parseSDKIntent(q: $q, appContext: $appContext) {
				clarification
				action
				target
				sequential
				kind
				name
				language
				description
				webhook_requested
				services {
					name
					endpoint_query
					endpoint_queries
					select_all_operations
					event_queries
				}
			}
		}
	`
	var resp struct {
		ParsePromptIntent IntentPayload `json:"parseSDKIntent"`
	}
	err := c.GraphQL(query, map[string]any{"q": q, "appContext": appContext}, &resp)
	// Registry parsing failures must remain distinguishable from a valid empty intent.
	if err != nil {
		return nil, err
	}
	return &resp.ParsePromptIntent, nil
}

// DownloadSDK fetches a generated package archive, optionally scoped to one target language.
// It leaves successful package bytes uncapped while bounding only an Engine error response before parsing it.
func (c *Client) DownloadSDK(appID string, language ...string) ([]byte, error) {
	endpoint := c.BaseURL + "/sdks/" + url.PathEscape(appID) + "/download"
	// Append the optional language selector only when explicitly requested so legacy single-language URLs stay unchanged.
	if len(language) > 0 {
		if lang := strings.TrimSpace(language[0]); lang != "" {
			endpoint += "?language=" + url.QueryEscape(lang)
		}
	}
	req, err := http.NewRequest("GET", endpoint, nil)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return nil, fmt.Errorf("download failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}

	return io.ReadAll(resp.Body)
}

// PlanDenial records exact denial attribution returned when a v2 project plan fails authorization.
type PlanDenial struct {
	Operation    string `json:"operation,omitempty"`
	Entry        string `json:"entry,omitempty"`
	Principal    string `json:"principal,omitempty"`
	Team         string `json:"team,omitempty"`
	Service      string `json:"service,omitempty"`
	Reason       string `json:"reason"`
	MissingGrant string `json:"missing_grant,omitempty"`
}

type SDKConfigPlanResponse struct {
	PlanID     string         `json:"plan_id"`
	OwnerType  string         `json:"owner_type"`
	ConfigKey  string         `json:"config_key"`
	SourceHash string         `json:"source_hash"`
	Summary    map[string]any `json:"summary"`
	// Diff carries Engine's structured v2 review diff returned separately from summary counts.
	Diff                map[string]any          `json:"diff,omitempty"`
	Denied              bool                    `json:"denied,omitempty"`
	Denials             []PlanDenial            `json:"denials,omitempty"`
	Notifications       NotificationInbox       `json:"notifications"`
	CredentialReadiness *CredentialReadiness    `json:"credential_readiness,omitempty"`
	RequiredPermissions []PermissionRequirement `json:"required_permissions"`
}

// CredentialReadiness describes mutable provider material that is absent but
// no longer blocks publication of an otherwise valid app plan.
type CredentialReadiness struct {
	// Bucket accepts older Engine responses; current Engines resolve a bucket per requirement.
	Bucket             *MissingCredentialBucket       `json:"bucket,omitempty"`
	Buckets            []MissingCredentialBucket      `json:"buckets,omitempty"`
	MissingCredentials []MissingCredentialRequirement `json:"missing_credentials"`
}

type NotificationInbox struct {
	Items    []NotificationItem `json:"items"`
	Warnings []string           `json:"warnings"`
}

type NotificationItem struct {
	ID                  string `json:"id"`
	Source              string `json:"source"`
	Type                string `json:"type"`
	Severity            string `json:"severity"`
	Status              string `json:"status"`
	ServiceID           string `json:"service_id"`
	Version             string `json:"version"`
	ConfigKey           string `json:"config_key"`
	Message             string `json:"message"`
	IntegrationObjectID string `json:"integration_object_id"`
	WebhookObjectID     string `json:"webhook_object_id"`
	DetectedAt          string `json:"detected_at"`
	Diff                []any  `json:"diff"`
}

type ConfigPlanResponse struct {
	PlanID              string                  `json:"plan_id"`
	ConfigKey           string                  `json:"config_key"`
	SourceHash          string                  `json:"source_hash"`
	Summary             map[string]any          `json:"summary"`
	RequiredPermissions []PermissionRequirement `json:"required_permissions"`
	// Notifications was previously absent from this struct -- kind: workspace
	// was the one plan response missing it entirely, unlike SDKConfigPlanResponse
	// (sdk/mcp) above. WorkspaceConfigPlanHandler now returns the same
	// "notifications" key, filtered to the services/versions this workspace
	// config declares (see plans/plan-service-changelog.md's "## Phase 4").
	Notifications NotificationInbox `json:"notifications"`
}

// WorkspaceApplyServiceResult reports Engine-owned receipts without inferring success from transport status.
type WorkspaceApplyServiceResult struct {
	Key       string `json:"key"`
	Status    string `json:"status"`
	ErrorCode string `json:"error_code,omitempty"`
}

// WorkspaceApplyFailure retains only diagnostic identifiers and excludes arbitrary upstream messages.
type WorkspaceApplyFailure struct {
	Phase     string `json:"phase"`
	RequestID string `json:"request_id"`
	Details   struct {
		Reason           string `json:"reason"`
		ServiceID        string `json:"service_id"`
		ServiceVersionID string `json:"service_version_id"`
	} `json:"details"`
}

// DiagnosticTokens filters remote values before printing, including the slash in Engine-generated request IDs.
func (f *WorkspaceApplyFailure) DiagnosticTokens() (phase, reason, requestID string) {
	return safeErrorMetadataToken(f.Phase), safeErrorMetadataToken(f.Details.Reason), safeErrorMetadataToken(f.RequestID)
}

type ConfigApplyResponse struct {
	Error    *WorkspaceApplyFailure        `json:"error,omitempty"`
	Services []WorkspaceApplyServiceResult `json:"services,omitempty"`
	Status   string                        `json:"status"`
	PlanID   string                        `json:"plan_id"`
	Webhooks []AppliedWebhookConfig        `json:"webhooks,omitempty"`
}

type ConnectMaterial struct {
	BindingValues map[string]string `json:"binding_values,omitempty"`
}

// AppliedWebhookConfig is one webhook registration the apply just created or
// refreshed. Slug is the opaque path segment only -- the CLI builds the full
// display URL itself (base URL + "/webhook/" + Slug + "-" + ServiceKey)
// since it already knows which Engine host it just called.
type AppliedWebhookConfig struct {
	ServiceKey string `json:"service_key"`
	Label      string `json:"label"`
	Slug       string `json:"slug"`
}

type DesiredConfigPlanIntent struct {
	SourceHash    string
	ConfigKey     string
	OwnerTeamSlug string
	// Bucket forwards the optional v2 project bucket hint; omitted on legacy config requests.
	Bucket  string
	Config  json.RawMessage
	Project json.RawMessage
}

// PlanSDKConfig sends SDK/API desired state through the shared app plan client
// while preserving the SDK-specific Engine route.
func (c *Client) PlanSDKConfig(intent DesiredConfigPlanIntent) (*SDKConfigPlanResponse, error) {
	return c.planDesiredConfig("sdk", intent)
}

// PlanUnifiedAppConfig pins hosted TypeScript provenance through the distinct Unified App route.
func (c *Client) PlanUnifiedAppConfig(intent DesiredConfigPlanIntent) (*SDKConfigPlanResponse, error) {
	// The HTTP route uses a hyphen while the persisted config kind uses an underscore.
	return c.planDesiredConfig("unified-app", intent)
}

// PlanMCPConfig plans an Engine runtime without invoking Registry generation.
func (c *Client) PlanMCPConfig(intent DesiredConfigPlanIntent) (*SDKConfigPlanResponse, error) {
	return c.planDesiredConfig("mcp", intent)
}

// PlanWebhookConfig plans a kind: webhook config through the same shared
// route pattern SDK/MCP use ("/webhook-config/plan"). The response has no
// notifications field (only workspace/SDK/MCP applies can affect other
// apps) -- SDKConfigPlanResponse.Notifications just decodes to its zero
// value, same as reusing this helper already does for any response shape
// that omits a field the shared struct declares.
func (c *Client) PlanWebhookConfig(intent DesiredConfigPlanIntent) (*SDKConfigPlanResponse, error) {
	return c.planDesiredConfig("webhook", intent)
}

// planDesiredConfig keeps SDK and MCP command behavior identical while the
// Engine routes each kind to its distinct executor.
func (c *Client) planDesiredConfig(kind string, intent DesiredConfigPlanIntent) (*SDKConfigPlanResponse, error) {
	hasConfig := len(bytes.TrimSpace(intent.Config)) > 0
	hasProject := len(bytes.TrimSpace(intent.Project)) > 0
	// A plan request must never send competing config and project authorities simultaneously.
	if hasConfig && hasProject {
		return nil, errors.New("plan request cannot include both config and project envelopes")
	}
	reqBody := map[string]any{
		"source_hash": intent.SourceHash,
		"config_key":  intent.ConfigKey,
	}
	// Mutually exclusive wire field: v2 projects send project and omit config.
	if hasProject {
		reqBody["project"] = intent.Project
		// UnifiedAppPlanRequest accepts a top-level bucket hint; legacy SDKConfigPlanRequest rejects unknown fields.
		if bucket := strings.TrimSpace(intent.Bucket); bucket != "" {
			reqBody["bucket"] = bucket
		}
	} else {
		reqBody["config"] = intent.Config
	}
	// Omission makes the authenticated subject the owner. A team is only
	// selected explicitly, by stable slug, and apply never accepts an override.
	if intent.OwnerTeamSlug != "" {
		reqBody["owner_team"] = intent.OwnerTeamSlug
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest("POST", c.BaseURL+"/"+kind+"-config/plan", bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		failureResource := kind
		// The SDK route carries both generated SDKs and direct APIs, so its transport context must not claim either public mode.
		if kind == "sdk" {
			failureResource = "app"
		}
		// Surface an explicit upgrade error when older Engines reject the v2 project envelope.
		if hasProject && isUnsupportedProjectPlanResponse(resp.StatusCode, respBody) {
			return nil, fmt.Errorf("this Fused server does not support v2 project plans (POST /%s-config/plan with project envelope); upgrade Fused Engine to plan fused/apps/*.ts projects (HTTP %d): %w", failureResource, resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
		}
		return nil, fmt.Errorf("plan %s config failed (HTTP %d): %w", failureResource, resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}

	var out SDKConfigPlanResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// isUnsupportedProjectPlanResponse detects older Engines that lack project-envelope handling on unified-app-config/plan.
func isUnsupportedProjectPlanResponse(status int, body []byte) bool {
	// Missing/unimplemented routes unambiguously indicate an older server binary.
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented {
		return true
	}
	// Only inspect structured validation responses for legacy missing-config or unknown-project diagnostics.
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "project_plan_unsupported") ||
		strings.Contains(lower, "unknown field \"project\"") ||
		strings.Contains(lower, "unknown field 'project'") ||
		strings.Contains(lower, "config is required") ||
		strings.Contains(lower, "missing config") ||
		strings.Contains(lower, "unsupported project")
}

// PublishedServiceHookDecl summarizes one compiled useConnect or useWebhook lifecycle hook on a published service.
type PublishedServiceHookDecl struct {
	Phase      string   `json:"phase"`
	Operations []string `json:"operations,omitempty"`
}

// PublishedServiceSourceFile carries one validated UTF-8 source module inside a published service hook bundle.
type PublishedServiceSourceFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// PublishedServiceHookBundle mirrors Engine's persisted lifecycle hook bundle for cross-repo service extensions.
type PublishedServiceHookBundle struct {
	EntryPath        string                       `json:"entry_path"`
	ParentServiceRef string                       `json:"parent_service_ref,omitempty"`
	RootLine         int                          `json:"root_line,omitempty"`
	RootColumn       int                          `json:"root_column,omitempty"`
	Files            []PublishedServiceSourceFile `json:"files,omitempty"`
	Declarations     []PublishedServiceHookDecl   `json:"declarations"`
}

// PublishedServicePlanRequest mirrors Engine's POST /services/plan JSON wire payload 1-for-1.
type PublishedServicePlanRequest struct {
	ConfigKey              string          `json:"config_key,omitempty"`
	ServiceRef             string          `json:"service_ref,omitempty"`
	Version                string          `json:"version,omitempty"`
	OwnerTeamSlug          string          `json:"owner_team,omitempty"`
	ParentServiceID        string          `json:"parent_service_id,omitempty"`
	ParentServiceVersionID string          `json:"parent_service_version_id,omitempty"`
	DisabledFeatures       []string        `json:"disabled_features,omitempty"`
	SourceHash             string          `json:"source_hash,omitempty"`
	Project                json.RawMessage `json:"project,omitempty"`
}

// PublishedServicePlanResponse mirrors Engine's POST /services/plan JSON wire response 1-for-1.
type PublishedServicePlanResponse struct {
	PlanID                 string                     `json:"plan_id"`
	Digest                 string                     `json:"digest"`
	PlanDigest             string                     `json:"plan_digest"`
	Noop                   bool                       `json:"noop"`
	OwnerType              string                     `json:"owner_type"`
	OwnerTeam              string                     `json:"owner_team,omitempty"`
	ServiceRef             string                     `json:"service_ref"`
	Version                string                     `json:"version"`
	SourceHash             string                     `json:"source_hash"`
	ParentServiceID        string                     `json:"parent_service_id"`
	ParentServiceVersionID string                     `json:"parent_service_version_id"`
	Hooks                  []PublishedServiceHookDecl `json:"hooks"`
	DefaultHeaders         map[string]string          `json:"default_headers,omitempty"`
	DynamicHeaders         map[string]string          `json:"dynamic_headers,omitempty"`
	AuthPolicy             map[string]any             `json:"auth_policy,omitempty"`
	RetryConfig            *retrypolicy.Config        `json:"retry_config,omitempty"`
	TimeoutMs              *int                       `json:"timeout_ms,omitempty"`
	CachePolicy            map[string]any             `json:"cache_policy,omitempty"`
	OperationPolicies      map[string]map[string]any  `json:"operation_policies,omitempty"`
}

// PublishServiceRequest mirrors Engine's POST /services/publish JSON wire payload 1-for-1.
type PublishServiceRequest struct {
	ConfigKey              string                      `json:"config_key,omitempty"`
	ServiceRef             string                      `json:"service_ref,omitempty"`
	Version                string                      `json:"version,omitempty"`
	OwnerTeamSlug          string                      `json:"owner_team,omitempty"`
	ParentServiceID        string                      `json:"parent_service_id,omitempty"`
	ParentServiceVersionID string                      `json:"parent_service_version_id,omitempty"`
	DefaultHeaders         map[string]string           `json:"default_headers,omitempty"`
	DynamicHeaders         map[string]string           `json:"dynamic_headers,omitempty"`
	AuthPolicy             map[string]any              `json:"auth_policy,omitempty"`
	RetryConfig            *retrypolicy.Config         `json:"retry_config,omitempty"`
	TimeoutMs              *int                        `json:"timeout_ms,omitempty"`
	CachePolicy            map[string]any              `json:"cache_policy,omitempty"`
	OperationPolicies      map[string]map[string]any   `json:"operation_policies,omitempty"`
	HookBundle             *PublishedServiceHookBundle `json:"hook_bundle,omitempty"`
	DisabledFeatures       []string                    `json:"disabled_features,omitempty"`
	PlanID                 string                      `json:"plan_id,omitempty"`
	PlanDigest             string                      `json:"plan_digest,omitempty"`
	Digest                 string                      `json:"digest,omitempty"`
	SourceHash             string                      `json:"source_hash,omitempty"`
	Project                json.RawMessage             `json:"project,omitempty"`
}

// PublishedServiceResponse mirrors Engine's POST /services/publish response (store.PublishedService) 1-for-1.
type PublishedServiceResponse struct {
	ServiceRef             string                      `json:"service_ref"`
	Version                string                      `json:"version"`
	OwnerTeamID            string                      `json:"owner_team_id,omitempty"`
	OwnerSubjectID         string                      `json:"owner_subject_id,omitempty"`
	ParentServiceID        string                      `json:"parent_service_id"`
	ParentServiceVersionID string                      `json:"parent_service_version_id"`
	DefaultHeaders         map[string]string           `json:"default_headers,omitempty"`
	DynamicHeaders         map[string]string           `json:"dynamic_headers,omitempty"`
	AuthPolicy             map[string]any              `json:"auth_policy,omitempty"`
	RetryConfig            *retrypolicy.Config         `json:"retry_config,omitempty"`
	TimeoutMs              *int                        `json:"timeout_ms,omitempty"`
	CachePolicy            map[string]any              `json:"cache_policy,omitempty"`
	OperationPolicies      map[string]map[string]any   `json:"operation_policies,omitempty"`
	HookBundle             *PublishedServiceHookBundle `json:"hook_bundle,omitempty"`
	SourceHash             string                      `json:"source_hash"`
	CreatedAt              string                      `json:"created_at,omitempty"`
}

// PlanPublishedService compiles and previews a v2 service(...) project envelope via POST /services/plan.
func (c *Client) PlanPublishedService(intent PublishedServicePlanRequest) (*PublishedServicePlanResponse, error) {
	// Require a non-empty v2 project source envelope before contacting Engine.
	if len(bytes.TrimSpace(intent.Project)) == 0 {
		return nil, errors.New("project envelope is required for service plan")
	}
	var out PublishedServicePlanResponse
	// Propagate control-plane transport, missing-route upgrade, or validation errors directly.
	if err := c.postPublishedServiceJSON("/services/plan", "plan published service", intent, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

// PublishService persists an immutable cross-repo service extension via POST /services/publish.
func (c *Client) PublishService(intent PublishServiceRequest) (*PublishedServiceResponse, error) {
	hasProject := len(bytes.TrimSpace(intent.Project)) > 0
	// Reject ambiguous requests mixing a v2 project envelope with raw inline policy fields locally as well as remotely.
	if hasProject && hasDirectPublishServicePolicyFields(intent) {
		return nil, errors.New("project envelope and inline policy fields are mutually exclusive")
	}
	var out PublishedServiceResponse
	// Propagate control-plane conflict, receipt digest mismatch, or validation errors directly.
	if err := c.postPublishedServiceJSON("/services/publish", "publish service", intent, &out, false); err != nil {
		return nil, err
	}
	return &out, nil
}

// hasDirectPublishServicePolicyFields reports whether a PublishServiceRequest sets raw inline policy or hook fields.
func hasDirectPublishServicePolicyFields(req PublishServiceRequest) bool {
	return len(req.DefaultHeaders) > 0 ||
		len(req.DynamicHeaders) > 0 ||
		len(req.AuthPolicy) > 0 ||
		req.RetryConfig != nil ||
		req.TimeoutMs != nil ||
		len(req.CachePolicy) > 0 ||
		len(req.OperationPolicies) > 0 ||
		req.HookBundle != nil
}

// postPublishedServiceJSON marshals and posts a JSON payload to a /services/* control-plane endpoint with shared error handling.
func (c *Client) postPublishedServiceJSON(endpoint, actionLabel string, payload any, out any, isPlan bool) error {
	body, err := json.Marshal(payload)
	// Fail before opening any connection if the request cannot be serialized.
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, c.BaseURL+endpoint, bytes.NewBuffer(body))
	// Reject malformed base URLs prior to dispatching over the client transport.
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// Attach workspace management credentials when configured on the client.
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}
	resp, err := c.doRequest(req)
	// Transport errors are already sanitized by doRequest.
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Project non-2xx responses through the bounded Fused error contract.
	if resp.StatusCode >= 400 {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		// Surface an explicit upgrade diagnostic when an older Engine lacks the /services/plan route entirely.
		if isPlan && isMissingServicePlanRoute(resp.StatusCode, respBody) {
			return fmt.Errorf("this Fused server does not support v2 service plans (POST %s with project envelope); upgrade Fused Engine to plan fused/services/*.ts projects (HTTP %d): %w", endpoint, resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
		}
		return fmt.Errorf("%s failed (HTTP %d): %w", actionLabel, resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}
	// Fail closed if the Engine returned an invalid JSON success body.
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s response: %w", actionLabel, err)
	}
	return nil
}

// isMissingServicePlanRoute distinguishes an unimplemented /services/plan HTTP route from structured 404 resource errors.
func isMissingServicePlanRoute(status int, body []byte) bool {
	// Method-not-allowed and not-implemented statuses unambiguously indicate an older server binary.
	if status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented {
		return true
	}
	// Treat 404 as a missing route only when the body is not a structured Fused API error envelope.
	if status != http.StatusNotFound {
		return false
	}
	var payload apiErrorPayload
	// Structured Fused error envelopes prove the /services/plan handler exists and rejected a missing resource.
	if err := json.Unmarshal(body, &payload); err == nil && parsedHTTPError(status, payload) != nil {
		return false
	}
	return true
}

// WorkspaceRemovalTarget carries explicit destructive scope into workspace plan review.
type WorkspaceRemovalTarget struct {
	ServiceID string `json:"service_id"`
	Version   string `json:"version,omitempty"`
}

// PlanWorkspaceConfig requests a non-mutating workspace plan without explicit removal targets.
func (c *Client) PlanWorkspaceConfig(sourceHash, configKey string, config json.RawMessage) (*ConfigPlanResponse, error) {
	return c.PlanWorkspaceConfigWithRemovals(sourceHash, configKey, config, nil)
}

// PlanWorkspaceConfigWithRemovals requests one auditable plan for declarative changes and exact destructive targets.
func (c *Client) PlanWorkspaceConfigWithRemovals(sourceHash, configKey string, config json.RawMessage, removeTargets []WorkspaceRemovalTarget) (*ConfigPlanResponse, error) {
	reqBody := map[string]any{
		"source_hash": sourceHash,
		"config_key":  configKey,
		"config":      config,
	}
	// Omit empty scope so older non-removal callers retain their existing wire contract.
	if len(removeTargets) > 0 {
		reqBody["remove_targets"] = removeTargets
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest("POST", c.BaseURL+"/workspace/config/plan", bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return nil, fmt.Errorf("plan workspace config failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}

	var out ConfigPlanResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

type SDKConfigApplyResponse struct {
	Status           string           `json:"status"`
	GenerationStatus string           `json:"generation_status"`
	PlanID           string           `json:"plan_id"`
	AppFamilyID      string           `json:"app_family_id"`
	AppID            string           `json:"app_id"`
	JobID            string           `json:"job_id"`
	ExecutionToken   string           `json:"execution_token"`
	HostedMCP        bool             `json:"hosted_mcp,omitempty"`
	MCPTransportURLs MCPTransportURLs `json:"mcp_transport_urls,omitempty"`
	// SDKArtifacts reports per-language generation status when returned by Engine apply.
	SDKArtifacts []AppSDKArtifact `json:"sdk_artifacts,omitempty"`
}

// SDKGenerationStatusResponse reports Engine-owned progress for one immutable SDK version.
type SDKGenerationStatusResponse struct {
	Status      string `json:"status"`
	AppID       string `json:"app_id"`
	AppFamilyID string `json:"app_family_id"`
	JobID       string `json:"job_id"`
}

// GetSDKGenerationStatus reads generation progress from Engine so callers never depend on a Registry job stream.
func (c *Client) GetSDKGenerationStatus(appID string) (*SDKGenerationStatusResponse, error) {
	appID = strings.TrimSpace(appID)
	// A missing immutable version identity cannot address an Engine-owned generation.
	if appID == "" {
		return nil, errors.New("SDK version ID is required")
	}
	req, err := http.NewRequest(http.MethodGet, c.BaseURL+"/sdk-config/generation/"+url.PathEscape(appID), nil)
	// Request construction failures happen before any status read reaches Engine.
	if err != nil {
		return nil, err
	}
	// Generation status is protected by the same control credential as SDK apply.
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}
	resp, err := c.doRequest(req)
	// Transport failures remain distinguishable from a terminal generation failure.
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Engine's bounded error envelope remains authoritative for status-read failures.
	if resp.StatusCode >= 400 {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return nil, fmt.Errorf("get SDK generation status failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}
	var out SDKGenerationStatusResponse
	// A malformed success cannot prove package readiness and must fail closed.
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode SDK generation status: %w", err)
	}
	return &out, nil
}

type MCPConfigApplyResponse struct {
	Status           string           `json:"status"`
	PlanID           string           `json:"plan_id"`
	ConfigKey        string           `json:"config_key"`
	AppFamilyID      string           `json:"app_family_id"`
	AppID            string           `json:"app_id"`
	DefaultTransport string           `json:"default_transport"`
	TransportURLs    MCPTransportURLs `json:"transport_urls"`
	Stable           bool             `json:"stable"`
	StableVersionID  string           `json:"stable_version_id"`
	ExecutionToken   string           `json:"execution_token"`
}

// WebhookConfigApplyResponse mirrors webhookConfigApplyResponse
// (engine-release/internal/engine/api/webhook_config_handlers.go) -- kind: webhook
// produces no runtime/package/token, just the set of registrations it
// reconciled.
type WebhookConfigApplyResponse struct {
	Status        string                      `json:"status"`
	PlanID        string                      `json:"plan_id"`
	ConfigKey     string                      `json:"config_key"`
	Name          string                      `json:"name"`
	Registrations []WebhookConfigRegistration `json:"registrations"`
}

type WebhookConfigRegistration struct {
	Service     string `json:"service"`
	Slug        string `json:"slug"`
	CallbackURL string `json:"callback_url,omitempty"`
}

// ApplySDKConfig may return a plaintext execution token only when Engine first
// creates the SDK/API family. Callers must surface it without retaining it.
// skipToken tells Engine not to auto-issue that first token at all, for
// callers who intend to mint their own via GenerateAppToken.
func (c *Client) ApplySDKConfig(planID, sourceHash string, skipToken bool) (*SDKConfigApplyResponse, error) {
	return c.applyAppConfig("sdk", planID, sourceHash, skipToken)
}

// ApplyUnifiedAppConfig publishes one hosted App version without requesting Registry SDK generation.
func (c *Client) ApplyUnifiedAppConfig(planID, sourceHash string, skipToken bool) (*SDKConfigApplyResponse, error) {
	// Apply must address the same named route used when the plan was created.
	return c.applyAppConfig("unified-app", planID, sourceHash, skipToken)
}

// applyAppConfig sends the same immutable plan receipt to its kind-specific Engine route.
func (c *Client) applyAppConfig(kind, planID, sourceHash string, skipToken bool) (*SDKConfigApplyResponse, error) {
	reqBody := map[string]any{
		"plan_id":     planID,
		"source_hash": sourceHash,
	}
	if skipToken {
		reqBody["skip_token"] = true
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest("POST", c.BaseURL+"/"+kind+"-config/apply", bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return nil, fmt.Errorf("apply app config failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}

	var out SDKConfigApplyResponse
	// A malformed success body arrives after Engine accepted the mutation request, so decoding failure cannot prove non-commit.
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, &APIError{
			Code: "sdk_apply_response_invalid", Message: "Fused returned an invalid app apply response",
			Category: "indeterminate", Retryable: false, Phase: "apply",
			OperationID: safeErrorMetadataToken(planID), CommitState: "unknown", cause: err,
		}
	}
	return &out, nil
}

// ApplyMCPConfig activates the resolved Engine scope and returns its plaintext
// execution token only when the runtime is first created. skipToken tells
// Engine not to auto-issue that first token at all, for callers who intend
// to mint their own via GenerateAppToken.
func (c *Client) ApplyMCPConfig(planID, sourceHash string, skipToken bool) (*MCPConfigApplyResponse, error) {
	reqBody := map[string]any{"plan_id": planID, "source_hash": sourceHash}
	if skipToken {
		reqBody["skip_token"] = true
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", c.BaseURL+"/mcp-config/apply", bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}
	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return nil, fmt.Errorf("apply mcp config failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}
	var out MCPConfigApplyResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ApplyWebhookConfig reconciles a kind: webhook config's registrations.
// Unlike SDK/MCP there is no generated package or token -- the response is
// just the set of (service, slug) rows the Engine just wrote.
func (c *Client) ApplyWebhookConfig(planID, sourceHash string) (*WebhookConfigApplyResponse, error) {
	reqBody := map[string]any{"plan_id": planID, "source_hash": sourceHash}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", c.BaseURL+"/webhook-config/apply", bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}
	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return nil, fmt.Errorf("apply webhook config failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}
	var out WebhookConfigApplyResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ApplyWorkspaceConfig commits a reviewed plan with profile bindings and generic bucket secrets only.
func (c *Client) ApplyWorkspaceConfig(planID, sourceHash string, profileMaterials map[string]ConnectMaterial, bucketSecretMaterials map[string]string) (*ConfigApplyResponse, error) {
	reqBody := map[string]any{
		"plan_id":     planID,
		"source_hash": sourceHash,
	}
	// Profile environment bindings remain out-of-band while bucket credentials use operational APIs.
	if len(profileMaterials) > 0 {
		reqBody["profile_materials"] = profileMaterials
	}
	// Generic named secrets remain apply-only for webhook and similar consumers.
	if len(bucketSecretMaterials) > 0 {
		reqBody["bucket_secret_materials"] = bucketSecretMaterials
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest("POST", c.BaseURL+"/workspace/config/apply", bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Partial results deliberately use HTTP 409 so older clients cannot print unconditional success.
	if resp.StatusCode >= 400 {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		var partial ConfigApplyResponse
		// Only a matching, structured Engine receipt is usable as a partial result.
		if resp.StatusCode == http.StatusConflict && json.Unmarshal(respBody, &partial) == nil && partial.Status == "partially_applied" && partial.PlanID == planID && len(partial.Services) > 0 {
			return &partial, nil
		}
		return nil, fmt.Errorf("apply workspace config failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}

	var out ConfigApplyResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateWorkspacePlanAction records one reviewed plan decision and safely
// projects any control-plane rejection.
func (c *Client) UpdateWorkspacePlanAction(planID string, actions []map[string]any, actionID, decision string) error {
	updated := false
	for i := range actions {
		if actions[i]["id"] == actionID {
			actions[i]["decision"] = decision
			updated = true
			break
		}
	}
	if !updated {
		return fmt.Errorf("plan action %s not found", actionID)
	}
	reqBody := map[string]any{"actions": actions}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPatch, fmt.Sprintf("%s/config/plans/%s/actions", c.BaseURL, planID), bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return fmt.Errorf("update workspace plan action failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}

	return nil
}

// ─── Non-interactive spec import (fused import plan/apply) ─────────────────
//
// Unlike the sdk-config/workspace-config plan/apply pair above, these two
// hit the Registry's /integrations/import/* endpoints directly rather than
// an Engine-owned config endpoint -- but they still go through the same
// BaseURL (the Engine), since the Engine already proxies every
// /integrations/* path straight through to the Registry unchanged
// (RESTProxyMountPaths), so the CLI needs no separate Registry URL concept.

type SpecImportPlanRequest struct {
	RepairMode         string  `json:"repair_mode,omitempty"`
	Name               string  `json:"name"`
	Slug               string  `json:"slug"`
	Version            string  `json:"version,omitempty"`
	DestinationVersion string  `json:"destination_version,omitempty"`
	SourceFormat       string  `json:"source_format,omitempty"`
	SourceURL          string  `json:"source_url,omitempty"`
	SourceContent      string  `json:"source_content,omitempty"`
	OverlayContent     *string `json:"overlay_content,omitempty"`
	// IsPublic is omitted from the request entirely when --public was not
	// passed, so the Registry can default it differently depending on
	// whether this targets a new service or a new version of an existing
	// one -- see resolveImportPlanIsPublic on the Registry side.
	IsPublic   *bool  `json:"is_public,omitempty"`
	TargetType string `json:"target_type,omitempty"`
	Category   string `json:"category,omitempty"`
	Strict     bool   `json:"strict,omitempty"`
}

type SpecImportDiff struct {
	SettingsChanged bool     `json:"settings_changed,omitempty"`
	Added           int      `json:"added"`
	Changed         int      `json:"changed"`
	Removed         int      `json:"removed"`
	ChangedNames    []string `json:"changed_names"`
	RemovedNames    []string `json:"removed_names"`
}

type SpecImportSDKUsage struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Version             string `json:"version"`
	UsesChangedEndpoint bool   `json:"uses_changed_endpoint"`
}

type SpecImportWorkspaceUsage struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type SpecImportUsage struct {
	SDKs       []SpecImportSDKUsage       `json:"sdks"`
	Workspaces []SpecImportWorkspaceUsage `json:"workspaces"`
}

// SpecImportCorrection mirrors Registry's hash-only evidence for an applied source correction.
type SpecImportCorrection struct {
	Rule       string `json:"rule"`
	Version    string `json:"version"`
	BeforeHash string `json:"before_hash"`
	AfterHash  string `json:"after_hash"`
}

type SpecImportDiagnostic struct {
	Correction         *SpecImportCorrection `json:"correction,omitempty"`
	Severity           string                `json:"severity"`
	Code               string                `json:"code"`
	Scope              string                `json:"scope"`
	Method             string                `json:"method,omitempty"`
	Path               string                `json:"path,omitempty"`
	OperationID        string                `json:"operation_id,omitempty"`
	Message            string                `json:"message"`
	Detail             string                `json:"detail,omitempty"`
	Recommendation     string                `json:"recommendation,omitempty"`
	Source             string                `json:"source,omitempty"`
	SourceFormat       string                `json:"source_format,omitempty"`
	SourceVersion      string                `json:"source_version,omitempty"`
	Pointer            string                `json:"pointer,omitempty"`
	Service            string                `json:"service,omitempty"`
	Disposition        string                `json:"disposition,omitempty"`
	RequiredCapability string                `json:"required_capability,omitempty"`
	Provenance         string                `json:"provenance,omitempty"`
	Confidence         *float64              `json:"confidence,omitempty"`
}

type SpecImportStrictError struct {
	HTTPStatus  int
	Code        string
	Message     string
	Diagnostics []SpecImportDiagnostic
}

func (e *SpecImportStrictError) Error() string {
	message := strings.Join(strings.Fields(e.Message), " ")
	if message == "" {
		message = "strict import rejected provider contract diagnostics"
	}
	return fmt.Sprintf("plan spec import failed (HTTP %d): %s: %s", e.HTTPStatus, e.Code, message)
}

type SpecImportPlanResponse struct {
	RepairMode               string                 `json:"repair_mode"`
	SourceExtensionInventory json.RawMessage        `json:"source_extension_inventory,omitempty"`
	ExpectedTarget           json.RawMessage        `json:"expected_target,omitempty"`
	WebhookDraft             json.RawMessage        `json:"webhook_draft,omitempty"`
	PlanID                   string                 `json:"plan_id"`
	SourceHash               string                 `json:"source_hash"`
	OverlayPresent           bool                   `json:"overlay_present"`
	OverlayHash              string                 `json:"overlay_hash,omitempty"`
	SourceBundleHash         string                 `json:"source_bundle_hash"`
	ReviewHash               string                 `json:"review_hash"`
	SourceFormat             string                 `json:"source_format"`
	AdapterVersion           string                 `json:"adapter_version"`
	ServiceID                string                 `json:"service_id"`
	Slug                     string                 `json:"slug"`
	Name                     string                 `json:"name"`
	IsNewService             bool                   `json:"is_new_service"`
	SourceVersion            string                 `json:"source_version,omitempty"`
	TargetVersion            string                 `json:"target_version"`
	DestinationVersion       string                 `json:"destination_version,omitempty"`
	TargetType               string                 `json:"target_type"`
	Action                   string                 `json:"action"`
	Diff                     SpecImportDiff         `json:"diff"`
	Usage                    *SpecImportUsage       `json:"usage,omitempty"`
	Diagnostics              []SpecImportDiagnostic `json:"diagnostics,omitempty"`
	RegistrySource           string                 `json:"-"`
}

type SpecImportApplyRequest struct {
	PlanID     string `json:"plan_id"`
	ReviewHash string `json:"review_hash"`
}

type SpecImportApplyResponse struct {
	Status           string `json:"status"`
	PlanID           string `json:"plan_id"`
	OperationID      string `json:"operation_id"`
	Phase            string `json:"phase"`
	CommitState      string `json:"commit_state"`
	ServiceID        string `json:"service_id"`
	ServiceVersionID string `json:"service_version_id"`
	Slug             string `json:"slug"`
	IsNewService     bool   `json:"is_new_service"`
	Action           string `json:"action"`
	Version          string `json:"version"`
	Revision         int    `json:"revision"`
}

// SpecImportApplyOutcomeUnknownError marks a POST whose transport or response
// cannot prove either failure or the exact committed Registry result.
type SpecImportApplyOutcomeUnknownError struct {
	cause error
}

// Error stays bounded because transport errors can contain private Engine URLs.
func (e *SpecImportApplyOutcomeUnknownError) Error() string {
	return "import apply response did not prove the mutation outcome"
}

// Unwrap retains the local cause for timeout/reset classification without rendering it.
func (e *SpecImportApplyOutcomeUnknownError) Unwrap() error {
	return e.cause
}

// SpecImportStatusResponse is the durable, read-only recovery view for one
// reviewed import operation.
type SpecImportStatusResponse struct {
	Status           string `json:"status"`
	OperationID      string `json:"operation_id"`
	Phase            string `json:"phase"`
	CommitState      string `json:"commit_state"`
	ServiceID        string `json:"service_id,omitempty"`
	ServiceVersionID string `json:"service_version_id,omitempty"`
	Slug             string `json:"slug,omitempty"`
	Version          string `json:"version,omitempty"`
	Revision         int    `json:"revision,omitempty"`
	Code             string `json:"code,omitempty"`
	Recovery         string `json:"recovery,omitempty"`
	Guidance         string `json:"guidance,omitempty"`
}

// PlanSpecImport computes (but does not commit) a non-interactive spec
// import -- see Registry's importPlanHandler for what it parses/diffs/
// resolves.
func (c *Client) PlanSpecImport(req SpecImportPlanRequest) (*SpecImportPlanResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequest("POST", c.BaseURL+"/integrations/import/plan", bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		httpReq.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequest(httpReq)
	// Planning is read-only, so it uses the shared secret-safe transport contract;
	// the strict import rejection decoder below still owns response classification.
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Import review errors can contain one diagnostic per operation and use their own bounded envelope.
	if resp.StatusCode >= 400 {
		respBody := readImportReviewError(resp.Body)
		if strictError := decodeSpecImportStrictError(resp.StatusCode, respBody); strictError != nil {
			return nil, strictError
		}
		return nil, fmt.Errorf("plan spec import failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, respBody))
	}

	var out SpecImportPlanResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	out.RegistrySource = strings.ToLower(strings.TrimSpace(resp.Header.Get(RegistrySourceHeader)))
	return &out, nil
}

// decodeSpecImportStrictError admits only the current nested strict-import
// and report-only rejections while leaving unrelated 422 shapes opaque.
func decodeSpecImportStrictError(status int, body []byte) *SpecImportStrictError {
	// The purpose-specific diagnostic contract is valid only for strict import rejection status.
	if status != http.StatusUnprocessableEntity {
		return nil
	}
	var response struct {
		Error struct {
			Code        string                 `json:"code"`
			Message     string                 `json:"message"`
			Diagnostics []SpecImportDiagnostic `json:"diagnostics"`
		} `json:"error"`
	}
	// Exact code admission prevents another nested validation response from being misclassified as strict diagnostics.
	if err := json.Unmarshal(body, &response); err != nil || (response.Error.Code != "strict_import_rejected" && response.Error.Code != "import_repairs_required") {
		return nil
	}
	return &SpecImportStrictError{
		HTTPStatus: status, Code: response.Error.Code, Message: safeServerDetail(response.Error.Message),
		Diagnostics: safeSpecImportDiagnostics(response.Error.Diagnostics),
	}
}

// safeSpecImportDiagnostics detaches and sanitizes the bounded diagnostic
// collection before command JSON can render Registry-controlled fields.
func safeSpecImportDiagnostics(diagnostics []SpecImportDiagnostic) []SpecImportDiagnostic {
	result := make([]SpecImportDiagnostic, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		result = append(result, safeSpecImportDiagnostic(diagnostic))
	}
	return result
}

// safeSpecImportDiagnostic applies prose and metadata guards without changing
// the diagnostic's reviewed structure or numeric confidence evidence.
func safeSpecImportDiagnostic(diagnostic SpecImportDiagnostic) SpecImportDiagnostic {
	diagnostic.Severity = safeErrorMetadataToken(diagnostic.Severity)
	diagnostic.Code = safeErrorMetadataToken(diagnostic.Code)
	diagnostic.Scope = safeErrorMetadataToken(diagnostic.Scope)
	diagnostic.Method = safeErrorMetadataToken(diagnostic.Method)
	diagnostic.Path = safeCredentialMetadata(diagnostic.Path)
	diagnostic.OperationID = safeCredentialMetadata(diagnostic.OperationID)
	diagnostic.Message = safeServerDetail(diagnostic.Message)
	diagnostic.Detail = safeServerDetail(diagnostic.Detail)
	diagnostic.Recommendation = safeServerDetail(diagnostic.Recommendation)
	diagnostic.Source = safeCredentialMetadata(diagnostic.Source)
	diagnostic.SourceFormat = safeErrorMetadataToken(diagnostic.SourceFormat)
	diagnostic.SourceVersion = safeCredentialMetadata(diagnostic.SourceVersion)
	diagnostic.Pointer = safeCredentialMetadata(diagnostic.Pointer)
	diagnostic.Service = safeCredentialMetadata(diagnostic.Service)
	diagnostic.Disposition = safeErrorMetadataToken(diagnostic.Disposition)
	diagnostic.RequiredCapability = safeErrorMetadataToken(diagnostic.RequiredCapability)
	diagnostic.Provenance = safeCredentialMetadata(diagnostic.Provenance)
	// Detached metadata preserves the reviewed record while excluding terminal control characters.
	if diagnostic.Correction != nil {
		correction := *diagnostic.Correction
		correction.Rule = safeErrorMetadataToken(correction.Rule)
		correction.Version = safeErrorMetadataToken(correction.Version)
		correction.BeforeHash = safeErrorMetadataToken(correction.BeforeHash)
		correction.AfterHash = safeErrorMetadataToken(correction.AfterHash)
		diagnostic.Correction = &correction
	}
	return diagnostic
}

// ApplySpecImport commits the exact source and overlay reviewed by Registry.
// reviewHash is opaque to the CLI so canonicalization has one owner.
func (c *Client) ApplySpecImport(planID, reviewHash string) (*SpecImportApplyResponse, error) {
	reqBody := SpecImportApplyRequest{PlanID: planID, ReviewHash: reviewHash}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest("POST", c.BaseURL+"/integrations/import/apply", bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequest(req)
	// Once the POST is handed to HTTP, transport failure cannot prove whether Registry committed.
	if err != nil {
		return nil, newSpecImportApplyOutcomeUnknownError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody, truncated, readErr := readBoundedCLIHTTPBody(resp.Body)
		// Only a complete structured safe envelope authoritatively classifies POST failure.
		if readErr != nil || truncated {
			return nil, newSpecImportApplyOutcomeUnknownError(readErr)
		}
		return nil, classifySpecImportApplyHTTPError(resp.StatusCode, respBody)
	}
	return decodeSpecImportApplyProof(resp.Body, planID)
}

// newSpecImportApplyOutcomeUnknownError centralizes the bounded uncertainty marker.
func newSpecImportApplyOutcomeUnknownError(cause error) error {
	// A missing read error still needs a local cause for errors.Is/errors.As traversal.
	if cause == nil {
		cause = errors.New("import apply response was incomplete")
	}
	return &SpecImportApplyOutcomeUnknownError{cause: cause}
}

// classifySpecImportApplyHTTPError accepts only the slim server-owned error
// contract; proxy pages and generic status bodies cannot prove mutation state.
func classifySpecImportApplyHTTPError(status int, body []byte) error {
	err := newHTTPError(status, body)
	var apiErr *APIError
	// A proven pre-commit rejection needs no replay command; unknown or committed
	// outcomes still require server-owned recovery before the CLI can trust them.
	if errors.As(err, &apiErr) && apiErr.Phase != "" && validImportCommitState(apiErr.CommitState) && (apiErr.CommitState == "not_committed" || apiErr.Recovery != "") {
		return fmt.Errorf("apply spec import failed (HTTP %d): %w", status, apiErr)
	}
	return newSpecImportApplyOutcomeUnknownError(err)
}

// decodeSpecImportApplyProof admits one bounded JSON object and validates every
// identity/result field before the CLI records a successful mutation.
func decodeSpecImportApplyProof(body io.Reader, planID string) (*SpecImportApplyResponse, error) {
	payload, truncated, err := readBoundedCLIHTTPBody(body)
	// Read failure or size truncation leaves the POST outcome unknown.
	if err != nil || truncated {
		return nil, newSpecImportApplyOutcomeUnknownError(err)
	}
	var result SpecImportApplyResponse
	// json.Unmarshal rejects empty, malformed, truncated, and trailing non-whitespace bodies.
	if err := json.Unmarshal(payload, &result); err != nil {
		return nil, newSpecImportApplyOutcomeUnknownError(err)
	}
	// A syntactically valid body is still non-authoritative until its durable proof matches the receipt.
	if err := validateSpecImportApplyProof(result, planID); err != nil {
		return nil, newSpecImportApplyOutcomeUnknownError(err)
	}
	return &result, nil
}

// validateSpecImportApplyProof binds success to the requested operation and the
// complete result invariant persisted atomically by Registry.
func validateSpecImportApplyProof(result SpecImportApplyResponse, planID string) error {
	// Identity, terminal state, and durable result are independent proof obligations.
	if err := validateSpecImportApplyIdentity(result, planID); err != nil {
		return err
	}
	// A matching operation is not successful until Registry reports committed completion.
	if result.Status != "applied" || result.Phase != "complete" || result.CommitState != "committed" {
		return errors.New("import apply response was not a committed completion")
	}
	return validateSpecImportApplyResult(result)
}

// validateSpecImportApplyIdentity proves both response aliases name the exact receipt operation.
func validateSpecImportApplyIdentity(result SpecImportApplyResponse, planID string) error {
	requestedID, requestedErr := uuid.Parse(strings.TrimSpace(planID))
	planProofID, planErr := uuid.Parse(strings.TrimSpace(result.PlanID))
	operationID, operationErr := uuid.Parse(strings.TrimSpace(result.OperationID))
	// Both response identities must be canonical aliases of the requested receipt operation.
	if requestedErr != nil || planErr != nil || operationErr != nil || requestedID != planProofID || requestedID != operationID {
		return errors.New("import apply operation proof did not match the receipt")
	}
	return nil
}

// validateSpecImportApplyResult enforces the same complete result invariant Registry persists atomically.
func validateSpecImportApplyResult(result SpecImportApplyResponse) error {
	_, serviceErr := uuid.Parse(result.ServiceID)
	_, versionErr := uuid.Parse(result.ServiceVersionID)
	// Every atomically stored result field is required to reproduce the committed success exactly.
	if serviceErr != nil || versionErr != nil || strings.TrimSpace(result.Slug) == "" || strings.TrimSpace(result.Version) == "" || result.Revision <= 0 {
		return errors.New("import apply response omitted committed result proof")
	}
	return nil
}

// validImportCommitState admits the complete stable safe-error vocabulary.
func validImportCommitState(value string) bool {
	switch value {
	case "not_committed", "committed", "unknown":
		return true
	default:
		return false
	}
}

// GetSpecImportStatus reads the existing Registry operation ledger without
// retrying or otherwise mutating the reviewed import.
func (c *Client) GetSpecImportStatus(operationID string) (*SpecImportStatusResponse, error) {
	operationID = strings.TrimSpace(operationID)
	req, err := http.NewRequest(http.MethodGet, c.BaseURL+"/integrations/import/operations/"+operationID, nil)
	// Request construction failures happen before any remote status read.
	if err != nil {
		return nil, err
	}
	// Authentication matches plan/apply because status is account-scoped.
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}
	resp, err := c.doRequest(req)
	// Transport failures retain the shared client's safe error semantics.
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Structured Registry errors flow through the existing bounded parser.
	if resp.StatusCode >= 400 {
		body := readBoundedHTTPErrorBody(resp.Body)
		return nil, fmt.Errorf("get import status failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, body))
	}
	var result SpecImportStatusResponse
	// Malformed success bodies cannot be treated as a known operation outcome.
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

// DeactivateApp disables one exact app version and bounds Engine error payloads.
func (c *Client) DeactivateApp(appID string) error {
	req, err := http.NewRequest(http.MethodDelete, c.BaseURL+"/apps/"+appID+"/", nil)
	if err != nil {
		return err
	}
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}
	resp, err := c.doRequest(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		b := readBoundedHTTPErrorBody(resp.Body)
		return fmt.Errorf("deactivate failed (HTTP %d): %w", resp.StatusCode, newHTTPError(resp.StatusCode, b))
	}
	return nil
}
