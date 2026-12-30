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
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

const (
	oidcProvidersBasePath = "/v1/oidc-providers"
	engineGraphQLPath     = "/engine/graphql"
)

const oidcProviderGraphQLFields = `
	id name issuer jwks_uri discovery_uri usage expected_audience
	allowed_algs network_policy ca_bundle_pem static_jwks
	max_clock_skew_sec jwks_cache_ttl_sec max_assertion_ttl_sec
	enabled created_by_subject created_at updated_at
`

var (
	errOIDCProviderNotFound = &APIError{
		Code:        "oidc_provider_not_found",
		Message:     "The requested OIDC provider was not found",
		Category:    "not_found",
		Retryable:   false,
		Remediation: "Run `fused-cli grant provider list` to inspect configured OIDC providers.",
	}
	errOIDCProviderMalformed = &APIError{
		Code:        "oidc_provider_response_malformed",
		Message:     "Fused returned a malformed OIDC provider response",
		Category:    "dependency",
		Retryable:   false,
		Remediation: "Verify Engine compatibility and retry.",
	}
	errOIDCProviderTestMalformed = &APIError{
		Code:        "oidc_provider_test_response_malformed",
		Message:     "Fused returned a malformed OIDC provider test response",
		Category:    "dependency",
		Retryable:   false,
		Remediation: "Verify Engine compatibility and retry.",
	}
	allowedOIDCAsymmetricAlgs = map[string]struct{}{
		"RS256": {},
		"RS384": {},
		"RS512": {},
		"PS256": {},
		"PS384": {},
		"PS512": {},
		"ES256": {},
		"ES384": {},
		"ES512": {},
		"EdDSA": {},
	}
)

// OIDCProviderCreateRequest is the control-plane payload for POST /v1/oidc-providers.
type OIDCProviderCreateRequest struct {
	Name               string          `json:"name"`
	Issuer             string          `json:"issuer"`
	JWKSURI            string          `json:"jwks_uri,omitempty"`
	DiscoveryURI       string          `json:"discovery_uri,omitempty"`
	Usage              string          `json:"usage,omitempty"`
	ExpectedAudience   string          `json:"expected_audience,omitempty"`
	AllowedAlgs        []string        `json:"allowed_algs,omitempty"`
	NetworkPolicy      string          `json:"network_policy,omitempty"`
	CABundlePEM        string          `json:"ca_bundle_pem,omitempty"`
	StaticJWKS         json.RawMessage `json:"static_jwks,omitempty"`
	MaxClockSkewSec    *int            `json:"max_clock_skew_sec,omitempty"`
	JWKSCacheTTLSec    *int            `json:"jwks_cache_ttl_sec,omitempty"`
	MaxAssertionTTLSec *int            `json:"max_assertion_ttl_sec,omitempty"`
	Enabled            *bool           `json:"enabled,omitempty"`
}

// OIDCProvider represents one trusted external OIDC provider configured in Fused.
type OIDCProvider struct {
	ID                 uuid.UUID       `json:"id"`
	Name               string          `json:"name"`
	Issuer             string          `json:"issuer"`
	JWKSURI            string          `json:"jwks_uri"`
	DiscoveryURI       string          `json:"discovery_uri,omitempty"`
	Usage              string          `json:"usage"`
	ExpectedAudience   string          `json:"expected_audience"`
	AllowedAlgs        []string        `json:"allowed_algs"`
	NetworkPolicy      string          `json:"network_policy"`
	CABundlePEM        string          `json:"ca_bundle_pem,omitempty"`
	StaticJWKS         json.RawMessage `json:"static_jwks,omitempty"`
	MaxClockSkewSec    int             `json:"max_clock_skew_sec"`
	JWKSCacheTTLSec    int             `json:"jwks_cache_ttl_sec"`
	MaxAssertionTTLSec int             `json:"max_assertion_ttl_sec"`
	Enabled            bool            `json:"enabled"`
	CreatedBySubject   *uuid.UUID      `json:"created_by_subject,omitempty"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

// OIDCProviderTestResult reports the SSRF-safe JWKS verification dry-run returned by POST /v1/oidc-providers/{id}/test.
type OIDCProviderTestResult struct {
	OK       bool     `json:"ok"`
	Issuer   string   `json:"issuer,omitempty"`
	JWKSURI  string   `json:"jwks_uri,omitempty"`
	KeyCount int      `json:"key_count"`
	Kids     []string `json:"kids"`
}

// CreateOIDCProvider registers one trusted OIDC provider via POST /v1/oidc-providers.
func (c *Client) CreateOIDCProvider(ctx context.Context, input OIDCProviderCreateRequest) (*OIDCProvider, error) {
	normalized, err := validateOIDCProviderCreateRequest(input)
	// Reject invalid issuer, usage, algorithm, network policy, or JWKS JSON inputs locally before dialing Engine.
	if err != nil {
		return nil, err
	}

	raw, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodPost, oidcProvidersBasePath, normalized, "create OIDC provider")
	// Propagate transport and HTTP failures without fabricating a provider record.
	if err != nil {
		return nil, err
	}
	// Creation endpoints return 201 Created (or 200 OK); fail closed on empty 204 or unexpected 2xx codes.
	if status != http.StatusCreated && status != http.StatusOK {
		return nil, errOIDCProviderMalformed
	}
	return decodeOIDCProvider(raw)
}

// ListOIDCProviders returns all configured workspace OIDC providers via Engine GraphQL (`oidcProviders`).
func (c *Client) ListOIDCProviders(ctx context.Context) ([]OIDCProvider, error) {
	const query = `query ListOIDCProviders { oidcProviders {` + oidcProviderGraphQLFields + `} }`
	var resp struct {
		OIDCProviders []OIDCProvider `json:"oidcProviders"`
	}
	// Transport, redirect, resolver, or authorization errors must never appear as an empty provider list.
	if err := c.doEngineGraphQLControlRequest(ctx, query, nil, &resp, "list OIDC providers"); err != nil {
		return nil, err
	}
	// Require a non-nil providers array so unrelated GraphQL data objects fail closed.
	if resp.OIDCProviders == nil {
		return nil, errOIDCProviderMalformed
	}
	for i := range resp.OIDCProviders {
		// Validate every returned provider record before exposing it to callers.
		if !validateOIDCProvider(&resp.OIDCProviders[i]) {
			return nil, errOIDCProviderMalformed
		}
		normalizeOIDCProvider(&resp.OIDCProviders[i])
	}
	return resp.OIDCProviders, nil
}

// GetOIDCProvider inspects one OIDC provider by name or UUID via Engine GraphQL (`oidcProvider(ref: $ref)`).
func (c *Client) GetOIDCProvider(ctx context.Context, providerRef string) (*OIDCProvider, error) {
	validRef, err := validateControlPathRef("provider-name-or-id", providerRef)
	// Reject blank, nil-UUID, or path-unsafe provider identifiers before executing the query.
	if err != nil {
		return nil, err
	}
	const query = `query GetOIDCProvider($ref: String!) { oidcProvider(ref: $ref) {` + oidcProviderGraphQLFields + `} }`
	var resp struct {
		OIDCProvider json.RawMessage `json:"oidcProvider"`
	}
	// Propagate not-found, authorization, redirect, and transport errors directly.
	if err := c.doEngineGraphQLControlRequest(ctx, query, map[string]any{"ref": validRef}, &resp, "get OIDC provider"); err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(resp.OIDCProvider)
	// Missing field key in GraphQL data fails closed as a malformed response.
	if len(trimmed) == 0 {
		return nil, errOIDCProviderMalformed
	}
	// Engine resolves missing nullable single-provider lookups explicitly to GraphQL null.
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, errOIDCProviderNotFound
	}
	var provider OIDCProvider
	// Single-provider reads require a valid OIDCProvider record.
	if err := json.Unmarshal(trimmed, &provider); err != nil || !validateOIDCProvider(&provider) {
		return nil, errOIDCProviderMalformed
	}
	normalizeOIDCProvider(&provider)
	return &provider, nil
}

// DeleteOIDCProvider removes one OIDC provider by name or UUID via DELETE /v1/oidc-providers/{id}.
func (c *Client) DeleteOIDCProvider(ctx context.Context, providerRef string) error {
	validRef, err := validateControlPathRef("provider-name-or-id", providerRef)
	// Reject blank, nil-UUID, or path-unsafe provider identifiers before issuing a destructive mutation.
	if err != nil {
		return err
	}
	path := oidcProvidersBasePath + "/" + url.PathEscape(validRef)
	_, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodDelete, path, nil, "delete OIDC provider")
	// Transport or HTTP errors mean deletion cannot be treated as committed.
	if err != nil {
		return err
	}
	// Engine returns 200 OK (or 204 No Content) on successful deletion; fail closed otherwise.
	if status != http.StatusOK && status != http.StatusNoContent {
		return errOIDCProviderMalformed
	}
	return nil
}

// TestOIDCProvider executes an SSRF-safe JWKS discovery dry-run via POST /v1/oidc-providers/{id}/test.
func (c *Client) TestOIDCProvider(ctx context.Context, providerRef string) (*OIDCProviderTestResult, error) {
	validRef, err := validateControlPathRef("provider-name-or-id", providerRef)
	// Reject blank, nil-UUID, or path-unsafe provider identifiers locally.
	if err != nil {
		return nil, err
	}
	path := oidcProvidersBasePath + "/" + url.PathEscape(validRef) + "/test"
	raw, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodPost, path, nil, "test OIDC provider")
	// Propagate JWKS fetch failures, authorization denials, and transport errors fail-closed.
	if err != nil {
		return nil, err
	}
	// Dry-run verification requires 200 OK with a structured key summary.
	if status != http.StatusOK {
		return nil, errOIDCProviderTestMalformed
	}
	return decodeOIDCProviderTestResult(raw)
}

// ValidateOIDCUsage verifies that usage is one of workload, actor, or both.
func ValidateOIDCUsage(raw string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	// Restrict provider usage strictly to Engine's closed enum so workload and actor issuers stay segregated.
	switch normalized {
	case "workload", "actor", "both":
		return normalized, nil
	default:
		return "", fmt.Errorf("unsupported OIDC provider usage %q: choose workload, actor, or both", raw)
	}
}

// ValidateOIDCNetworkPolicy verifies that policy is one of public_only, pinned_ca_private, or static_jwks.
func ValidateOIDCNetworkPolicy(raw string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	// Admit only the three explicit SSRF network policies supported by Fused Engine.
	switch normalized {
	case "public_only", "pinned_ca_private", "static_jwks":
		return normalized, nil
	default:
		return "", fmt.Errorf("unsupported OIDC network policy %q: choose public_only, pinned_ca_private, or static_jwks", raw)
	}
}

// ValidateOIDCAllowedAlgs enforces Engine's asymmetric-only JWS algorithm allowlist and forbids none/HMAC algorithms.
func ValidateOIDCAllowedAlgs(algs []string) ([]string, error) {
	// Require at least one algorithm when an explicit override list is supplied.
	if len(algs) == 0 {
		return nil, errors.New("allowed_algs must contain at least one asymmetric JWS algorithm")
	}
	seen := make(map[string]struct{}, len(algs))
	out := make([]string, 0, len(algs))
	for _, raw := range algs {
		alg := strings.TrimSpace(raw)
		// Unconditionally reject empty, none, symmetric HMAC, or unknown algorithms fail-closed.
		if _, ok := allowedOIDCAsymmetricAlgs[alg]; !ok {
			return nil, fmt.Errorf("unsupported JWS algorithm %q: only asymmetric algorithms (RS256/384/512, PS256/384/512, ES256/384/512, EdDSA) are allowed", raw)
		}
		// Deduplicate repeated algorithms while preserving deterministic order.
		if _, dup := seen[alg]; dup {
			continue
		}
		seen[alg] = struct{}{}
		out = append(out, alg)
	}
	return out, nil
}

// ValidateOIDCStaticJWKS validates that raw bytes decode to a JSON object suitable for static_jwks.
func ValidateOIDCStaticJWKS(raw []byte) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	// Reject empty static JWKS payloads before sending them to Engine.
	if len(trimmed) == 0 {
		return nil, errors.New("static_jwks must be a non-empty JSON object")
	}
	var obj map[string]json.RawMessage
	// Enforce top-level JSON object shape matching Engine's jsonb_typeof(static_jwks) = 'object' constraint.
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, errors.New("static_jwks must be a valid JSON object")
	}
	return json.RawMessage(trimmed), nil
}

// validateOIDCProviderCreateRequest checks required and optional fields before sending POST /v1/oidc-providers.
func validateOIDCProviderCreateRequest(input OIDCProviderCreateRequest) (OIDCProviderCreateRequest, error) {
	out := input
	out.Name = strings.TrimSpace(input.Name)
	// Every OIDC provider requires a unique non-empty name without whitespace or control characters.
	if out.Name == "" || containsSpaceOrControl(out.Name) {
		return OIDCProviderCreateRequest{}, errors.New("provider name must be a non-empty identifier without whitespace")
	}
	validIssuer, err := validateOIDCEndpointURL("issuer", input.Issuer)
	// Every OIDC provider requires a clean http(s) issuer URL without userinfo, query, or fragment.
	if err != nil {
		return OIDCProviderCreateRequest{}, err
	}
	out.Issuer = validIssuer
	// Validate optional jwks_uri strictly when supplied.
	if strings.TrimSpace(input.JWKSURI) != "" {
		validJWKS, jwksErr := validateOIDCEndpointURL("jwks_uri", input.JWKSURI)
		// Reject malformed or credential-bearing JWKS URLs locally.
		if jwksErr != nil {
			return OIDCProviderCreateRequest{}, jwksErr
		}
		out.JWKSURI = validJWKS
	}
	// Validate optional discovery_uri strictly when supplied.
	if strings.TrimSpace(input.DiscoveryURI) != "" {
		validDiscovery, discErr := validateOIDCEndpointURL("discovery_uri", input.DiscoveryURI)
		// Reject malformed or credential-bearing discovery URLs locally.
		if discErr != nil {
			return OIDCProviderCreateRequest{}, discErr
		}
		out.DiscoveryURI = validDiscovery
	}
	// Validate optional usage against Engine's closed workload/actor/both enum.
	if strings.TrimSpace(input.Usage) != "" {
		validUsage, usageErr := ValidateOIDCUsage(input.Usage)
		// Reject unknown usage modes before contacting Engine.
		if usageErr != nil {
			return OIDCProviderCreateRequest{}, usageErr
		}
		out.Usage = validUsage
	}
	// Validate optional allowed_algs strictly against asymmetric JWS algorithms.
	if len(input.AllowedAlgs) > 0 {
		validAlgs, algsErr := ValidateOIDCAllowedAlgs(input.AllowedAlgs)
		// Forbid alg=none and symmetric HMAC algorithms locally.
		if algsErr != nil {
			return OIDCProviderCreateRequest{}, algsErr
		}
		out.AllowedAlgs = validAlgs
	}
	// Validate optional network_policy against Engine's closed SSRF policy enum.
	if strings.TrimSpace(input.NetworkPolicy) != "" {
		validPolicy, policyErr := ValidateOIDCNetworkPolicy(input.NetworkPolicy)
		// Reject unknown network policies fail-closed.
		if policyErr != nil {
			return OIDCProviderCreateRequest{}, policyErr
		}
		out.NetworkPolicy = validPolicy
	}
	// Validate static_jwks JSON object structure whenever provided.
	if len(input.StaticJWKS) > 0 {
		validStatic, staticErr := ValidateOIDCStaticJWKS(input.StaticJWKS)
		// Reject non-object or invalid JSON static JWKS payloads locally.
		if staticErr != nil {
			return OIDCProviderCreateRequest{}, staticErr
		}
		out.StaticJWKS = validStatic
	}
	out.ExpectedAudience = strings.TrimSpace(input.ExpectedAudience)
	return out, nil
}

// validateOIDCEndpointURL enforces clean http(s) URL syntax without userinfo, query parameters, or fragments.
func validateOIDCEndpointURL(fieldName, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	// Reject empty or control-character endpoint URLs immediately.
	if trimmed == "" || containsSpaceOrControl(trimmed) {
		return "", fmt.Errorf("%s must be a valid URL", fieldName)
	}
	parsed, err := url.Parse(trimmed)
	// Enforce http(s) scheme, explicit host, and no embedded userinfo, query strings, or fragments.
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%s must be a clean https:// (or development http://) URL without credentials, query, or fragment", fieldName)
	}
	return trimmed, nil
}

// decodeOIDCProvider decodes Engine's canonical {"provider": <OIDCProvider>} JSON envelope fail-closed.
func decodeOIDCProvider(payload []byte) (*OIDCProvider, error) {
	var envelope struct {
		Provider *OIDCProvider `json:"provider"`
	}
	// Engine wraps single-provider responses in {"provider": ...}; reject missing or invalid provider objects fail-closed.
	if err := json.Unmarshal(payload, &envelope); err != nil || !validateOIDCProvider(envelope.Provider) {
		return nil, errOIDCProviderMalformed
	}
	normalizeOIDCProvider(envelope.Provider)
	return envelope.Provider, nil
}

// validateOIDCProvider verifies mandatory identity invariants on a decoded OIDCProvider.
func validateOIDCProvider(provider *OIDCProvider) bool {
	// Every persisted OIDC provider must carry a non-nil ID, non-empty name, and non-empty issuer.
	if provider == nil || provider.ID == uuid.Nil || strings.TrimSpace(provider.Name) == "" || strings.TrimSpace(provider.Issuer) == "" {
		return false
	}
	return true
}

// normalizeOIDCProvider replaces nil slice fields with empty slices so JSON output never emits null arrays.
func normalizeOIDCProvider(provider *OIDCProvider) {
	// Normalize allowed_algs to an empty slice when omitted so automation sees [] instead of null.
	if provider.AllowedAlgs == nil {
		provider.AllowedAlgs = []string{}
	}
}

// decodeOIDCProviderTestResult decodes and validates POST /v1/oidc-providers/{id}/test responses fail-closed.
func decodeOIDCProviderTestResult(payload []byte) (*OIDCProviderTestResult, error) {
	var raw map[string]json.RawMessage
	// Require an explicit JSON object containing the "ok" boolean field so empty or unrelated objects fail closed.
	if err := json.Unmarshal(payload, &raw); err != nil || raw == nil {
		return nil, errOIDCProviderTestMalformed
	}
	// Ensure the server explicitly asserted the "ok" status field rather than defaulting to false on unrelated JSON.
	if _, hasOK := raw["ok"]; !hasOK {
		return nil, errOIDCProviderTestMalformed
	}
	var out OIDCProviderTestResult
	// Reject malformed JSON fields or negative key counts fail-closed.
	if err := json.Unmarshal(payload, &out); err != nil || out.KeyCount < 0 {
		return nil, errOIDCProviderTestMalformed
	}
	// Normalize omitted kids arrays to [] so JSON automation stays predictable.
	if out.Kids == nil {
		out.Kids = []string{}
	}
	return &out, nil
}

// validateControlPathRef validates a single name-or-UUID path segment against traversal, nil UUIDs, and control runes.
func validateControlPathRef(fieldName, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	// Reject empty path identifiers before building any Engine route.
	if trimmed == "" {
		return "", fmt.Errorf("%s is required", fieldName)
	}
	// Canonicalize valid UUIDs and explicitly reject the all-zero nil UUID.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		// Nil UUIDs never identify a persisted Fused resource.
		if parsed == uuid.Nil {
			return "", fmt.Errorf("%s cannot be the nil UUID", fieldName)
		}
		return parsed.String(), nil
	}
	// Reject traversal tokens, path/query/fragment delimiters, whitespace, and control runes fail-closed.
	if trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "/\\?#") || containsSpaceOrControl(trimmed) {
		return "", fmt.Errorf("%s must be a valid name or non-nil UUID", fieldName)
	}
	return trimmed, nil
}

// doEngineGraphQLControlRequest executes one redirect-blocked GraphQL query against Engine's /engine/graphql endpoint
// authenticated with x-api-key, enforcing response bounds and scrubbing control credentials from every error.
func (c *Client) doEngineGraphQLControlRequest(ctx context.Context, query string, variables map[string]any, out any, action string) error {
	payload := map[string]any{
		"query":     query,
		"variables": variables,
	}
	raw, status, err := c.doControlPlaneJSONRequest(ctx, http.MethodPost, engineGraphQLPath, payload, action)
	// Propagate transport, redirect, HTTP status, and credential-scrubbed errors directly.
	if err != nil {
		return err
	}
	// GraphQL queries must return 200 OK with a complete JSON envelope; fail closed on 204 or other 2xx codes.
	if status != http.StatusOK {
		return errGraphQLResponseMalformed
	}
	// Decode GraphQL data/errors through the shared bounded classifier and scrub any reflected API key from diagnostics.
	if err := decodeGraphQLData(raw, out); err != nil {
		return scrubTokenFromError(err, c.APIKey)
	}
	return nil
}

// doControlPlaneJSONRequest executes one redirect-blocked control-plane request authenticated with x-api-key,
// failing closed on non-2xx statuses and reading bounded response bytes safely.
func (c *Client) doControlPlaneJSONRequest(ctx context.Context, method, path string, payload any, action string) ([]byte, int, error) {
	return c.doControlPlaneJSONRequestWithLimit(ctx, method, path, payload, action, maxExecutionTokenResponseBytes)
}

// doControlPlaneJSONRequestWithLimit executes one redirect-blocked control-plane request with an explicit response byte cap.
func (c *Client) doControlPlaneJSONRequestWithLimit(ctx context.Context, method, path string, payload any, action string, maxBytes int64) ([]byte, int, error) {
	var bodyReader io.Reader
	// Serialize JSON payloads only when the caller provided a request body.
	if payload != nil {
		encoded, marshalErr := json.Marshal(payload)
		// Refuse to dispatch a request when local JSON serialization fails.
		if marshalErr != nil {
			return nil, 0, marshalErr
		}
		bodyReader = bytes.NewReader(encoded)
	}

	endpoint := v1EndpointURL(c.BaseURL, path)
	req, err := http.NewRequestWithContext(normalizeRequestContext(ctx), method, endpoint, bodyReader)
	// Reject malformed Engine URLs before any network activity.
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	// Attach Content-Type only when sending a JSON payload.
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Control-plane routes authenticate strictly with the local workspace credential.
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}

	resp, err := c.doRequestWithoutRedirect(req)
	// Scrub the presented control credential from any error returned across the HTTP boundary.
	if err != nil {
		return nil, 0, scrubTokenFromError(err, c.APIKey)
	}
	defer resp.Body.Close()

	// Fail closed on any non-2xx response (including 3xx redirects blocked by doRequestWithoutRedirect).
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return nil, resp.StatusCode, fmt.Errorf("%s failed (HTTP %d): %w", action, resp.StatusCode, scrubTokenFromError(newHTTPError(resp.StatusCode, respBody), c.APIKey))
	}

	// Skip body decoding on 204 No Content responses while confirming the stream closes cleanly.
	if resp.StatusCode == http.StatusNoContent {
		return nil, resp.StatusCode, nil
	}
	raw, err := readBoundedSuccessBody(resp.Body, maxBytes)
	// Reject truncated or oversized responses instead of returning partial control-plane state.
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return raw, resp.StatusCode, nil
}

// validateServiceOwnerRef validates a plain service slug, provider-qualified @provider/slug, or non-nil UUID.
func validateServiceOwnerRef(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	// Every service-targeted operation requires a non-empty service identifier.
	if trimmed == "" {
		return "", errors.New("service-slug-or-id is required")
	}
	// Canonicalize valid UUIDs and reject the all-zero nil UUID explicitly.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		// Nil UUIDs never identify a persisted service.
		if parsed == uuid.Nil {
			return "", errors.New("service-slug-or-id cannot be the nil UUID")
		}
		return parsed.String(), nil
	}
	// Reject path traversal, backslashes, query/fragment delimiters, whitespace, and control characters unconditionally.
	if trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "\\?#") || containsSpaceOrControl(trimmed) {
		return "", errors.New("service-slug-or-id must be a valid service slug, @provider/slug, or non-nil UUID")
	}
	// Admit '/' only inside a canonical single-slash @provider/slug reference.
	if strings.Contains(trimmed, "/") {
		// Require a leading '@' followed by two non-empty, slash-free, '@' -free segments.
		if !isCanonicalScopedServiceRef(trimmed) {
			return "", errors.New("service-slug-or-id must be a valid service slug, @provider/slug, or non-nil UUID")
		}
		return trimmed, nil
	}
	return trimmed, nil
}

// isCanonicalScopedServiceRef reports whether trimmed matches a safe two-segment `@provider/slug` identifier.
func isCanonicalScopedServiceRef(trimmed string) bool {
	// Provider-qualified service refs must begin with '@'.
	if !strings.HasPrefix(trimmed, "@") {
		return false
	}
	provider, slug, hasSlash := strings.Cut(trimmed[1:], "/")
	// Require exactly one slash separating non-empty provider and slug segments without nested slashes or extra '@'.
	if !hasSlash || provider == "" || slug == "" || strings.Contains(slug, "/") || strings.Contains(provider, "@") || strings.Contains(slug, "@") {
		return false
	}
	// Reject dot-only segments even when prefixed with '@'.
	if provider == "." || provider == ".." || slug == "." || slug == ".." {
		return false
	}
	return true
}

// validateTeamRef validates a team slug or non-nil UUID used in ownership assignments and approval filters.
func validateTeamRef(fieldName, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	// Reject empty team references so required fields and explicit filters fail closed.
	if trimmed == "" {
		return "", fmt.Errorf("%s is required", fieldName)
	}
	// Canonicalize valid UUIDs and reject the all-zero nil UUID explicitly.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		// Nil UUIDs never identify a persisted workspace team.
		if parsed == uuid.Nil {
			return "", fmt.Errorf("%s cannot be the nil UUID", fieldName)
		}
		return parsed.String(), nil
	}
	// Reject whitespace and control characters so team slugs remain safe in JSON bodies and query params.
	if containsSpaceOrControl(trimmed) {
		return "", fmt.Errorf("%s must be a valid team slug or non-nil UUID", fieldName)
	}
	return trimmed, nil
}

// containsSpaceOrControl reports whether value contains any Unicode whitespace or control rune.
func containsSpaceOrControl(value string) bool {
	for _, r := range value {
		// Reject whitespace and non-printable control runes fail-closed.
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// normalizeRequestContext returns a non-nil context so http.NewRequestWithContext never panics.
func normalizeRequestContext(ctx context.Context) context.Context {
	// Default nil contexts from legacy callers or tests to context.Background().
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
