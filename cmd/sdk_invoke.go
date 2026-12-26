package cmd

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
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

const (
	defaultSDKTokenEnvironment = "FUSED_APP_TOKEN"
	maxSDKInvokeInputBytes     = 1 << 20
	maxSDKInvokeSelectorBytes  = 256
	maxSDKInvokeResponseBytes  = 17 * maxSDKInvokeInputBytes
)

var (
	sdkInvokeParams         string
	sdkInvokeTokenEnv       string
	sdkInvokeTokenStdin     bool
	sdkInvokeEnvironment    string
	sdkInvokeIdempotencyKey string
	sdkInvokeSelector       string
	sdkInvokeMaxPages       int
)

var sdkInvokeCmd = &cobra.Command{
	Use:   "invoke <sdk-name@version-or-version-id> <operation>",
	Short: "Invoke one JSON operation through the Fused execution API",
	Args: func(cmd *cobra.Command, args []string) error {
		if err := cobra.ExactArgs(2)(cmd, args); err != nil {
			return err
		}
		return validateExactAppReference(args[0], "app invoke")
	},
	RunE: WithTelemetry("cli.sdk.invoke", func(cmd *cobra.Command, args []string) error {
		return runSDKInvoke(cmd, downloadTargetFromName(args[0]), args[1])
	}),
}

type sdkInvokeSelectorValue struct {
	Environment string `json:"environment,omitempty"`
	EndUserRef  string `json:"end_user_ref,omitempty"`
	AuthType    string `json:"auth_type,omitempty"`
	AuthName    string `json:"auth_name,omitempty"`
	ResourceID  string `json:"resource_id,omitempty"`
}

// sdkInvokePaginationValue encodes caller-bounded pagination controls for Engine REST execution.
type sdkInvokePaginationValue struct {
	MaxPages int `json:"max_pages"`
}

type sdkInvokeRequest struct {
	ExpectedAppID string                    `json:"expected_app_id,omitempty"`
	BucketID      string                    `json:"bucket_id,omitempty"`
	Operation     string                    `json:"operation"`
	Input         json.RawMessage           `json:"input"`
	Selector      *sdkInvokeSelectorValue   `json:"selector,omitempty"`
	Pagination    *sdkInvokePaginationValue `json:"pagination,omitempty"`
}

type preparedSDKInvocation struct {
	EngineURL      string
	AppID          string
	Token          string
	IdempotencyKey string
	Request        sdkInvokeRequest
}

type sdkInvokeHTTPResponse struct {
	AppID      string `json:"app_id"`
	Operation  string `json:"operation"`
	Kind       string `json:"kind"`
	StatusCode int    `json:"status_code,omitempty"`
	Results    []any  `json:"results"`
}

type sdkInvokeOutput struct {
	AppID          string  `json:"app_id"`
	Operation      string  `json:"operation"`
	Kind           string  `json:"kind"`
	StatusCode     int     `json:"status_code,omitempty"`
	Results        []any   `json:"results,omitempty"`
	ElapsedMS      float64 `json:"elapsed_ms"`
	EngineEndpoint string  `json:"engine_endpoint"`
}

type sdkInvokeError struct {
	code     string
	message  string
	category string
	details  map[string]any
	cause    error
}

type sdkInvokeErrorEnvelope struct {
	Error sdkInvokeErrorResponse `json:"error"`
}

type sdkInvokeErrorResponse struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// Error returns the bounded Engine or transport message and reconstructs only
// a validated value-free credential command from structured routing details.
func (err *sdkInvokeError) Error() string {
	command := sdkInvokeCredentialCommand(err.code, err.details)
	// Other failures retain their existing compact message without trusting arbitrary detail as terminal text.
	if command == "" {
		return err.message
	}
	return err.message + "\nRun: " + command
}

// sdkInvokeCredentialCommand validates UUID and auth metadata before producing
// a local copyable remediation, preferring quoted readable targets over UUIDs.
func sdkInvokeCredentialCommand(code string, details map[string]any) string {
	// Connected-user failures have a distinct safe command whose arguments come only from UUID fields.
	if code == "connection_required" {
		return sdkInvokeConnectionCommand(details)
	}
	// Only the dedicated static/application credential code authorizes secret mutation guidance.
	if code != "bucket_credentials_missing" {
		return ""
	}
	serviceID, serviceOK := details["service_id"].(string)
	bucketID, bucketOK := details["bucket_id"].(string)
	authType, typeOK := details["auth_type"].(string)
	authName, nameOK := details["auth_name"].(string)
	canonicalServiceID, serviceUUID := canonicalSDKInvokeUUID(serviceID)
	canonicalBucketID, bucketUUID := canonicalSDKInvokeUUID(bucketID)
	// Closed identity and auth-family checks prevent malformed response metadata from becoming shell guidance.
	if !serviceOK || !bucketOK || !typeOK || !nameOK || !serviceUUID || !bucketUUID || !sdkInvokeConfigurableAuthType(authType) || invalidSDKInvokeAuthName(authName) {
		return ""
	}
	// Friendly names are presentation metadata; invalid or absent values retain the verified UUID fallback.
	if slug, ok := details["service_slug"].(string); ok && !invalidSDKInvokeAuthName(slug) && !strings.HasPrefix(slug, "-") {
		canonicalServiceID = shellQuoteSDKInvokeArgument(slug)
	}
	// Quote the bucket name locally rather than executing a server-provided command string.
	if name, ok := details["bucket_name"].(string); ok && !invalidSDKInvokeAuthName(name) && !strings.HasPrefix(name, "-") {
		canonicalBucketID = shellQuoteSDKInvokeArgument(name)
	}
	return fmt.Sprintf("fused-cli connect %s --bucket %s --type %s --auth-name %s",
		canonicalServiceID, canonicalBucketID, shellQuoteSDKInvokeArgument(authType), shellQuoteSDKInvokeArgument(authName))
}

// sdkInvokeConnectionCommand reconstructs one standalone consent command from
// exact Engine identities while keeping the user reference caller-owned.
func sdkInvokeConnectionCommand(details map[string]any) string {
	serviceID, serviceOK := details["service_id"].(string)
	bucketID, bucketOK := details["bucket_id"].(string)
	endUserRef, userOK := details["end_user_ref"].(string)
	canonicalServiceID, serviceUUID := canonicalSDKInvokeUUID(serviceID)
	canonicalBucketID, bucketUUID := canonicalSDKInvokeUUID(bucketID)
	// All expected fields must have their reviewed types before any response metadata enters shell guidance.
	if !serviceOK || !bucketOK || !userOK || !serviceUUID || !bucketUUID {
		return ""
	}
	userArgument := "YOUR_USER_REFERENCE"
	// A caller-selected reference can be reused only when it remains one bounded shell word; the empty live case keeps an explicit placeholder.
	if endUserRef != "" {
		if invalidSDKInvokeUserReference(endUserRef) {
			return ""
		}
		userArgument = shellQuoteSDKInvokeArgument(endUserRef)
	}
	return fmt.Sprintf(
		"fused-cli service connect %s --bucket %s --user-ref %s",
		canonicalServiceID, canonicalBucketID, userArgument,
	)
}

// canonicalSDKInvokeUUID admits only canonical UUID text before placing an
// Engine detail into a local shell command.
func canonicalSDKInvokeUUID(value string) (string, bool) {
	parsed, err := uuid.Parse(value)
	// Alternate UUID encodings are unnecessary Engine output and stay inert rather than being normalized into guidance.
	if err != nil || parsed.String() != strings.ToLower(value) {
		return "", false
	}
	return parsed.String(), true
}

// invalidSDKInvokeUserReference rejects control text, surrounding whitespace,
// and oversized routing identity before local shell quoting.
func invalidSDKInvokeUserReference(value string) bool {
	trimmed := strings.TrimSpace(value)
	// Stable user references must survive copying without normalization or hidden terminal control.
	return trimmed == "" || trimmed != value || len(value) > maxSDKInvokeSelectorBytes || strings.ContainsAny(value, "\r\n\x00")
}

// sdkInvokeConfigurableAuthType admits only credential families whose values
// can be collected safely by the shared connect command.
func sdkInvokeConfigurableAuthType(value string) bool {
	switch value {
	case "api_key", "bearer", "basic", "mtls", "oauth", "oidc":
		return true
	default:
		return false
	}
}

// invalidSDKInvokeAuthName rejects control text and excessive metadata before
// the remaining value is safely quoted as one shell word.
func invalidSDKInvokeAuthName(value string) bool {
	trimmed := strings.TrimSpace(value)
	// Empty, changed-by-trimming, or control-bearing names cannot identify the exact imported family safely.
	return trimmed == "" || trimmed != value || len(value) > 256 || strings.ContainsAny(value, "\r\n\x00")
}

// shellQuoteSDKInvokeArgument produces one POSIX shell word without permitting
// substitutions, separators, or additional flags from imported metadata.
func shellQuoteSDKInvokeArgument(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

// Unwrap exposes the underlying HTTP or context failure when one exists.
func (err *sdkInvokeError) Unwrap() error { return err.cause }

// init registers exact-version REST execution and its credential-safe flags.
func init() {
	sdkCmd.AddCommand(sdkInvokeCmd)
	addJSONOutputFlag(sdkInvokeCmd)
	sdkInvokeCmd.Flags().StringVar(&sdkInvokeParams, "params", "{}", "JSON value, @file, or - for stdin (physical operations require an object)")
	sdkInvokeCmd.Flags().StringVar(&sdkInvokeTokenEnv, "token-env", defaultSDKTokenEnvironment, "Environment variable containing the SDK execution token")
	sdkInvokeCmd.Flags().BoolVar(&sdkInvokeTokenStdin, "token-stdin", false, "Read the SDK execution token from stdin")
	sdkInvokeCmd.Flags().StringVar(&sdkInvokeEnvironment, "environment", "", "Physical operation environment selector")
	sdkInvokeCmd.Flags().StringVar(&sdkInvokeIdempotencyKey, "idempotency-key", "", "Stable logical-request idempotency key (generated when omitted)")
	sdkInvokeCmd.Flags().StringVar(&sdkInvokeSelector, "selector", "", "Physical execution selector as a strict JSON object or @file")
	sdkInvokeCmd.Flags().IntVar(&sdkInvokeMaxPages, "max-pages", 0, "Maximum pages to fetch for paginated native operations")
}

// runSDKInvoke performs one measured physical REST execution and renders its response.
func runSDKInvoke(cmd *cobra.Command, target sdkDownloadTarget, operation string) error {
	operation = strings.TrimSpace(operation)
	if operation == "" {
		return errors.New("operation is required")
	}
	prepared, err := prepareSDKInvocation(cmd, target, operation)
	if err != nil {
		return err
	}
	started := time.Now()
	response, endpoint, err := executeSDKInvocation(cmd.Context(), prepared)
	if err != nil {
		return err
	}
	output := sdkInvokeOutput{
		AppID: prepared.AppID, Operation: operation, Kind: response.Kind,
		StatusCode: response.StatusCode, Results: response.Results,
		ElapsedMS: float64(time.Since(started).Microseconds()) / 1000, EngineEndpoint: endpoint,
	}
	return writeSDKInvocationOutput(cmd, output)
}

// prepareSDKInvocation resolves exact app identity separately from the execution-token REST request.
func prepareSDKInvocation(cmd *cobra.Command, target sdkDownloadTarget, operation string) (preparedSDKInvocation, error) {
	request, err := buildSDKInvokeRequestForCommand(cmd, operation)
	if err != nil {
		return preparedSDKInvocation{}, err
	}
	token, err := readSDKInvokeToken(cmd.InOrStdin())
	if err != nil {
		return preparedSDKInvocation{}, err
	}
	engineURL, err := resolveSDKInvokeEngineURL()
	if err != nil {
		return preparedSDKInvocation{}, err
	}
	client, err := getAPIClient()
	if err != nil {
		return preparedSDKInvocation{}, err
	}
	appID, err := client.ResolveSDKAppReference(target.Name, target.Version)
	if err != nil {
		return preparedSDKInvocation{}, fmt.Errorf("resolve SDK version: %w", err)
	}
	return preparedSDKInvocation{
		EngineURL: engineURL, AppID: appID, Token: token,
		IdempotencyKey: effectiveSDKInvokeIdempotencyKey(), Request: request,
	}, nil
}

// buildSDKInvokeRequestForCommand reads command flags alongside stdin so explicit --max-pages=0 is rejected.
func buildSDKInvokeRequestForCommand(cmd *cobra.Command, operation string) (sdkInvokeRequest, error) {
	flag := cmd.Flags().Lookup("max-pages")
	// Track explicit flag presence so callers passing --max-pages=0 fail validation instead of silently omitting pagination.
	explicitMaxPages := flag != nil && flag.Changed
	return buildSDKInvokeRequestWithPagination(operation, cmd.InOrStdin(), explicitMaxPages)
}

// buildSDKInvokeRequest admits the execution fields supported by Engine REST for direct helper callers.
func buildSDKInvokeRequest(operation string, stdin io.Reader) (sdkInvokeRequest, error) {
	return buildSDKInvokeRequestWithPagination(operation, stdin, false)
}

// buildSDKInvokeRequestWithPagination validates params, selector, and optional pagination controls.
func buildSDKInvokeRequestWithPagination(operation string, stdin io.Reader, explicitMaxPages bool) (sdkInvokeRequest, error) {
	input, err := readSDKInvokeParams(sdkInvokeParams, sdkInvokeTokenStdin, stdin)
	// Reject malformed JSON params before sending an execution request.
	if err != nil {
		return sdkInvokeRequest{}, err
	}
	selector, err := readSDKInvokeSelector(sdkInvokeSelector)
	// Reject invalid selector fields before invoking Engine.
	if err != nil {
		return sdkInvokeRequest{}, err
	}
	selector, err = mergeSDKInvokeEnvironment(selector, sdkInvokeEnvironment)
	// Reject conflicting environment selectors before building the final request payload.
	if err != nil {
		return sdkInvokeRequest{}, err
	}
	pagination, err := buildSDKInvokePagination(sdkInvokeMaxPages, explicitMaxPages)
	// Fail fast on non-positive page bounds before making any network call.
	if err != nil {
		return sdkInvokeRequest{}, err
	}
	return sdkInvokeRequest{Operation: operation, Input: input, Selector: selector, Pagination: pagination}, nil
}

// buildSDKInvokePagination omits pagination when unset and rejects non-positive page bounds locally.
func buildSDKInvokePagination(maxPages int, explicitlySet bool) (*sdkInvokePaginationValue, error) {
	// Keep request payloads unchanged when the caller did not specify --max-pages.
	if !explicitlySet && maxPages == 0 {
		return nil, nil
	}
	// Reject zero or negative limits locally before sending a request that Engine must reject.
	if maxPages < 1 {
		return nil, errors.New("--max-pages must be a positive integer")
	}
	return &sdkInvokePaginationValue{MaxPages: maxPages}, nil
}

// readSDKInvokeSelector decodes the closed physical selector vocabulary.
func readSDKInvokeSelector(raw string) (*sdkInvokeSelectorValue, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	data, err := loadSDKInvokeJSONOption(raw)
	if err != nil {
		return nil, fmt.Errorf("read --selector: %w", err)
	}
	var selector sdkInvokeSelectorValue
	if err := decodeStrictSDKInvokeJSON(data, &selector); err != nil {
		return nil, fmt.Errorf("--selector must contain one safe selector object: %w", err)
	}
	if err := validateSDKInvokeSelector(selector); err != nil {
		return nil, err
	}
	return &selector, nil
}

// validateSDKInvokeSelector bounds every non-secret routing selector before transport.
func validateSDKInvokeSelector(selector sdkInvokeSelectorValue) error {
	values := []string{selector.Environment, selector.EndUserRef, selector.AuthName, selector.ResourceID}
	for _, value := range values {
		if len(value) > maxSDKInvokeSelectorBytes {
			return fmt.Errorf("selector values cannot exceed %d bytes", maxSDKInvokeSelectorBytes)
		}
	}
	if selector.AuthType == "" {
		return nil
	}
	for _, allowed := range []string{"basic", "bearer", "api_key", "oauth", "oidc", "mtls"} {
		if selector.AuthType == allowed {
			return nil
		}
	}
	return errors.New("selector auth_type is unsupported")
}

// mergeSDKInvokeEnvironment preserves --environment as selector sugar without overriding JSON.
func mergeSDKInvokeEnvironment(selector *sdkInvokeSelectorValue, raw string) (*sdkInvokeSelectorValue, error) {
	environment := strings.TrimSpace(raw)
	if environment == "" {
		return selector, nil
	}
	if len(environment) > maxSDKInvokeSelectorBytes {
		return nil, fmt.Errorf("--environment cannot exceed %d bytes", maxSDKInvokeSelectorBytes)
	}
	if selector == nil {
		return &sdkInvokeSelectorValue{Environment: environment}, nil
	}
	if selector.Environment != "" && selector.Environment != environment {
		return nil, errors.New("--environment conflicts with --selector environment")
	}
	selector.Environment = environment
	return selector, nil
}

// loadSDKInvokeJSONOption reads an inline object or bounded @file without claiming stdin.
func loadSDKInvokeJSONOption(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "@") {
		return []byte(raw), nil
	}
	file, err := os.Open(strings.TrimPrefix(raw, "@"))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readBoundedSDKInvokeInput(file)
}

// decodeStrictSDKInvokeJSON rejects unknown fields and trailing JSON values.
func decodeStrictSDKInvokeJSON(data []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	// Why: provider identifiers and counters may exceed IEEE-754 precision and must survive CLI JSON round trips.
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	return ensureJSONEOF(decoder)
}

// effectiveSDKInvokeIdempotencyKey generates one header value when the caller omitted it.
func effectiveSDKInvokeIdempotencyKey() string {
	if value := strings.TrimSpace(sdkInvokeIdempotencyKey); value != "" {
		return value
	}
	return uuid.NewString()
}

// resolveSDKInvokeEngineURL selects and validates the global Engine REST endpoint.
func resolveSDKInvokeEngineURL() (string, error) {
	raw, err := GetEngineURL()
	if err != nil {
		return "", err
	}
	return validateSDKInvokeEngineURL(raw)
}

// validateSDKInvokeEngineURL rejects authority credentials and request-specific URL components.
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

// sdkInvokeEndpoint appends the exact app execution route to the configured Engine base.
func sdkInvokeEndpoint(engineURL, appID string) string {
	return strings.TrimRight(engineURL, "/") + "/v1/apps/" + url.PathEscape(appID) + "/executions"
}

// executeSDKInvocation sends the runtime token only as Bearer authorization to Engine REST.
func executeSDKInvocation(ctx context.Context, prepared preparedSDKInvocation) (sdkInvokeHTTPResponse, string, error) {
	if ctx == nil {
		// Why: direct command helpers and tests may not have passed through Cobra's Execute context initialization.
		ctx = context.Background()
	}
	request, endpoint, err := newSDKInvokeHTTPRequest(ctx, prepared)
	if err != nil {
		return sdkInvokeHTTPResponse{}, endpoint, err
	}
	client := &http.Client{Timeout: RequestTimeout, CheckRedirect: rejectSDKInvokeRedirect}
	response, err := client.Do(request)
	if err != nil {
		return sdkInvokeHTTPResponse{}, endpoint, sdkInvokeTransportError(err)
	}
	defer response.Body.Close()
	responseBody, err := readBoundedSDKInvokeResponse(response.Body)
	if err != nil {
		return sdkInvokeHTTPResponse{}, endpoint, err
	}
	decoded, err := decodeSDKInvokeHTTPResult(response.StatusCode, responseBody, prepared)
	return decoded, endpoint, err
}

// newSDKInvokeHTTPRequest builds the approved route and its execution-only headers.
func newSDKInvokeHTTPRequest(ctx context.Context, prepared preparedSDKInvocation) (*http.Request, string, error) {
	body, err := json.Marshal(prepared.Request)
	if err != nil {
		return nil, "", err
	}
	endpoint := sdkInvokeEndpoint(prepared.EngineURL, prepared.AppID)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, endpoint, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+prepared.Token)
	request.Header.Set("Idempotency-Key", prepared.IdempotencyKey)
	if RequestID != "" {
		request.Header.Set("X-Request-ID", RequestID)
	}
	return request, endpoint, nil
}

// sdkInvokeTransportError hides transport implementation detail behind one stable CLI error.
func sdkInvokeTransportError(cause error) error {
	return &sdkInvokeError{
		code: "sdk_execution_request_failed", message: "could not reach the Fused execution endpoint",
		category: "dependency", cause: cause, details: map[string]any{"stage": "execute"},
	}
}

// decodeSDKInvokeHTTPResult verifies that the physical response matches the selected app and operation.
func decodeSDKInvokeHTTPResult(statusCode int, body []byte, prepared preparedSDKInvocation) (sdkInvokeHTTPResponse, error) {
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return sdkInvokeHTTPResponse{}, decodeSDKInvokeHTTPError(statusCode, body)
	}
	decoded, err := decodeSDKInvokeHTTPResponse(body)
	if err != nil {
		return sdkInvokeHTTPResponse{}, err
	}
	// The response identity must match the exact SDK version resolved before transport.
	if decoded.AppID != prepared.AppID || decoded.Operation != prepared.Request.Operation {
		return sdkInvokeHTTPResponse{}, invalidSDKInvokeHTTPResponse("Fused returned mismatched execution identity", nil)
	}
	return decoded, nil
}

// rejectSDKInvokeRedirect prevents a family execution token from crossing to another route or origin.
func rejectSDKInvokeRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// readBoundedSDKInvokeResponse preserves the existing result allowance while bounding CLI memory.
func readBoundedSDKInvokeResponse(reader io.Reader) ([]byte, error) {
	// Physical provider results can exceed input size, so retain the established response cap.
	data, err := io.ReadAll(io.LimitReader(reader, maxSDKInvokeResponseBytes+1))
	if err != nil {
		return nil, err
	}
	// Bound response memory before decoding untrusted execution output.
	if len(data) > maxSDKInvokeResponseBytes {
		return nil, errors.New("Fused execution response is too large")
	}
	return data, nil
}

// decodeSDKInvokeHTTPResponse validates provider and Bridge unary execution envelopes.
func decodeSDKInvokeHTTPResponse(data []byte) (sdkInvokeHTTPResponse, error) {
	var response sdkInvokeHTTPResponse
	// Malformed response bodies must not be reported as successful execution.
	if err := decodeStrictSDKInvokeJSON(data, &response); err != nil {
		return sdkInvokeHTTPResponse{}, invalidSDKInvokeHTTPResponse("Fused returned an invalid execution response", err)
	}
	// Execution receipts require a concrete app, operation, and result collection.
	if _, err := uuid.Parse(response.AppID); err != nil || strings.TrimSpace(response.Operation) == "" || response.Results == nil {
		return sdkInvokeHTTPResponse{}, invalidSDKInvokeHTTPResponse("Fused returned an incomplete execution response", nil)
	}
	// Only known unary execution kinds can satisfy the shared result contract.
	if response.Kind != "physical" && response.Kind != "bridge" {
		return sdkInvokeHTTPResponse{}, invalidSDKInvokeHTTPResponse("Fused returned an unknown execution kind", nil)
	}
	// Bridge responses must identify the local namespace instead of impersonating provider operations.
	if response.Kind == "bridge" && !strings.HasPrefix(response.Operation, "bridge:") {
		return sdkInvokeHTTPResponse{}, invalidSDKInvokeHTTPResponse("Fused returned an invalid Bridge operation", nil)
	}
	return response, validateSDKInvokeUnaryResponse(response)
}

// validateSDKInvokeUnaryResponse requires one status-bearing JSON result from a provider or Bridge.
func validateSDKInvokeUnaryResponse(response sdkInvokeHTTPResponse) error {
	// Unary execution must retain exactly one result and its status in the shared envelope.
	if response.StatusCode == 0 || len(response.Results) != 1 {
		return invalidSDKInvokeHTTPResponse("Fused returned an invalid unary execution response", nil)
	}
	return nil
}

// invalidSDKInvokeHTTPResponse creates one stable error for every malformed success shape.
func invalidSDKInvokeHTTPResponse(message string, cause error) error {
	return &sdkInvokeError{
		code: "sdk_execution_response_invalid", message: message,
		category: "dependency", cause: cause, details: map[string]any{"stage": "decode"},
	}
}

// decodeSDKInvokeHTTPError preserves only the reviewed structured Engine error contract.
func decodeSDKInvokeHTTPError(statusCode int, data []byte) error {
	if statusCode == http.StatusUnauthorized {
		// Why: auth failures stay indistinguishable even if an intermediary returns app-specific text.
		return genericSDKInvokeHTTPError(statusCode)
	}
	var envelope sdkInvokeErrorEnvelope
	if decodeStrictSDKInvokeJSON(data, &envelope) != nil || strings.TrimSpace(envelope.Error.Code) == "" || strings.TrimSpace(envelope.Error.Message) == "" {
		return genericSDKInvokeHTTPError(statusCode)
	}
	details := copySDKInvokeErrorDetails(envelope.Error.Details)
	details["http_status"] = statusCode
	return &sdkInvokeError{
		code: envelope.Error.Code, message: envelope.Error.Message,
		category: sdkInvokeHTTPErrorCategory(statusCode), details: details,
	}
}

// sdkInvokeHTTPErrorCategory derives the stable CLI category from the authoritative HTTP status.
func sdkInvokeHTTPErrorCategory(statusCode int) string {
	switch statusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "validation"
	case http.StatusUnauthorized:
		return "authentication"
	case http.StatusForbidden:
		return "authorization"
	case http.StatusConflict:
		return "conflict"
	default:
		if statusCode >= http.StatusInternalServerError {
			return "dependency"
		}
		return "execution"
	}
}

// copySDKInvokeErrorDetails prevents decoder reuse and removes server-authored
// command prose before exposing the reviewed detail map.
func copySDKInvokeErrorDetails(source map[string]any) map[string]any {
	copied := make(map[string]any, len(source)+1)
	for key, value := range source {
		// Recovery commands are always reconstructed locally from validated fields, never forwarded from Engine text.
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "command", "recovery", "remediation":
			continue
		}
		copied[key] = value
	}
	return copied
}

// genericSDKInvokeHTTPError maps untrusted or malformed error bodies to local stable diagnostics.
func genericSDKInvokeHTTPError(statusCode int) error {
	code, message, category := "sdk_execution_failed", "Fused rejected the SDK execution", "execution"
	if statusCode == http.StatusUnauthorized {
		code, message, category = "sdk_authentication_failed", "SDK execution token was rejected", "authentication"
	}
	if statusCode == http.StatusForbidden {
		code, message, category = "sdk_authorization_failed", "SDK execution is not allowed", "authorization"
	}
	// Server failures remain dependency failures rather than user input errors.
	if statusCode >= http.StatusInternalServerError {
		code, message, category = "sdk_engine_failed", "Fused could not complete the SDK execution", "dependency"
	}
	return &sdkInvokeError{code: code, message: message, category: category, details: map[string]any{"http_status": statusCode}}
}

// writeSDKInvocationOutput renders physical results without the execution token.
func writeSDKInvocationOutput(cmd *cobra.Command, output sdkInvokeOutput) error {
	if wantsJSON(cmd) {
		return writeJSON(cmd, output)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Kind: %s\nFused: %s\n", output.Kind, output.EngineEndpoint)
	for _, result := range output.Results {
		// Propagate writer failures so CLI automation does not treat truncated output as success.
		if err := writeSDKInvokeValue(cmd.OutOrStdout(), result); err != nil {
			return err
		}
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Status: %d\n", output.StatusCode)
	fmt.Fprintf(cmd.OutOrStdout(), "Elapsed: %.2f ms\n", output.ElapsedMS)
	return nil
}

// writeSDKInvokeValue renders one response value with deterministic JSON indentation.
func writeSDKInvokeValue(writer io.Writer, value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(writer, string(encoded))
	return err
}

// readSDKInvokeParams loads one bounded, duplicate-free JSON value for execution.
func readSDKInvokeParams(raw string, tokenFromStdin bool, stdin io.Reader) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "-" && tokenFromStdin {
		return nil, errors.New("--params - cannot be combined with --token-stdin")
	}
	data, err := loadSDKInvokeParams(raw, stdin)
	if err != nil {
		return nil, fmt.Errorf("read invocation params: %w", err)
	}
	if len(data) > maxSDKInvokeInputBytes {
		return nil, fmt.Errorf("invocation params exceed %d bytes", maxSDKInvokeInputBytes)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := validateSDKInvokeJSONValue(decoder); err != nil {
		return nil, fmt.Errorf("--params must contain one duplicate-free JSON value: %w", err)
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return nil, errors.New("--params must contain exactly one JSON value")
	}
	return data, nil
}

// validateSDKInvokeJSONValue walks one JSON value so duplicate object keys cannot be hidden by map decoding.
func validateSDKInvokeJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, composite := token.(json.Delim)
	if !composite {
		return nil
	}
	switch delimiter {
	case '{':
		return validateSDKInvokeJSONObject(decoder)
	case '[':
		return validateSDKInvokeJSONArray(decoder)
	default:
		return errors.New("unexpected JSON delimiter")
	}
}

// validateSDKInvokeJSONObject rejects duplicate keys while recursively validating nested values.
func validateSDKInvokeJSONObject(decoder *json.Decoder) error {
	seen := make(map[string]struct{})
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := keyToken.(string)
		if !ok {
			return errors.New("JSON object key must be a string")
		}
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("duplicate JSON object key %q", key)
		}
		seen[key] = struct{}{}
		if err := validateSDKInvokeJSONValue(decoder); err != nil {
			return err
		}
	}
	return consumeSDKInvokeJSONDelimiter(decoder, '}')
}

// validateSDKInvokeJSONArray recursively validates every array element without coercing its shape.
func validateSDKInvokeJSONArray(decoder *json.Decoder) error {
	for decoder.More() {
		if err := validateSDKInvokeJSONValue(decoder); err != nil {
			return err
		}
	}
	return consumeSDKInvokeJSONDelimiter(decoder, ']')
}

// consumeSDKInvokeJSONDelimiter proves a composite value ended with its expected delimiter.
func consumeSDKInvokeJSONDelimiter(decoder *json.Decoder, expected json.Delim) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != expected {
		return errors.New("JSON composite ended unexpectedly")
	}
	return nil
}

// loadSDKInvokeParams reads inline, file-backed, or stdin-backed parameter bytes.
func loadSDKInvokeParams(raw string, stdin io.Reader) ([]byte, error) {
	var data []byte
	var err error
	switch {
	case raw == "-":
		data, err = readBoundedSDKInvokeInput(stdin)
	case strings.HasPrefix(raw, "@"):
		var file *os.File
		file, err = os.Open(strings.TrimPrefix(raw, "@"))
		if err == nil {
			defer file.Close()
			data, err = readBoundedSDKInvokeInput(file)
		}
	default:
		data = []byte(raw)
	}
	return data, err
}

// ensureJSONEOF rejects trailing values after a decoded JSON value.
func ensureJSONEOF(decoder *json.Decoder) error {
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}

// readBoundedSDKInvokeInput reads invocation input with a strict memory limit.
func readBoundedSDKInvokeInput(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxSDKInvokeInputBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSDKInvokeInputBytes {
		return nil, fmt.Errorf("input exceeds %d bytes", maxSDKInvokeInputBytes)
	}
	return data, nil
}

// readSDKInvokeToken reads only the explicitly selected runtime token source.
func readSDKInvokeToken(stdin io.Reader) (string, error) {
	if sdkInvokeTokenStdin {
		return readSDKInvokeTokenFromStdin(stdin)
	}
	name := strings.TrimSpace(sdkInvokeTokenEnv)
	if name == "" {
		return "", errors.New("--token-env must name an environment variable")
	}
	if token := strings.TrimSpace(os.Getenv(name)); token != "" {
		return token, nil
	}
	return "", fmt.Errorf("SDK execution token is not set in %s; use --token-env or --token-stdin", name)
}

// readSDKInvokeTokenFromStdin bounds and validates one stdin execution token.
func readSDKInvokeTokenFromStdin(stdin io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(stdin, 4097))
	if err != nil {
		return "", fmt.Errorf("read SDK token: %w", err)
	}
	if len(data) > 4096 {
		return "", errors.New("SDK token input is too large")
	}
	if token := strings.TrimSpace(string(data)); token != "" {
		return token, nil
	}
	return "", errors.New("SDK execution token is empty")
}
