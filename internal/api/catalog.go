package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const (
	runtimeCatalogPath             = "/v1/catalog"
	maxRuntimeCatalogResponseBytes = 16 << 20
)

var errCatalogResponseMalformed = &APIError{
	Code:        "catalog_response_malformed",
	Message:     "Fused returned a malformed runtime catalog response",
	Category:    "dependency",
	Retryable:   false,
	Remediation: "Verify Engine compatibility and retry.",
}

// CatalogOperationDescriptor describes one flat-catalog operation visible to the presenting Execution Token.
type CatalogOperationDescriptor struct {
	Operation     string         `json:"operation"`
	Kind          string         `json:"kind"`
	Target        string         `json:"target,omitempty"`
	Version       string         `json:"version,omitempty"`
	Description   string         `json:"description,omitempty"`
	Idempotency   string         `json:"idempotency,omitempty"`
	InputSchema   map[string]any `json:"input_schema,omitempty"`
	OutputSchema  map[string]any `json:"output_schema,omitempty"`
	InputOptional *bool          `json:"input_optional,omitempty"`
}

// CatalogEventDescriptor describes one inbound webhook event visible to the presenting Execution Token.
type CatalogEventDescriptor struct {
	Event         string         `json:"event"`
	Service       string         `json:"service,omitempty"`
	WebhookName   string         `json:"webhook_name,omitempty"`
	Description   string         `json:"description,omitempty"`
	PayloadSchema map[string]any `json:"payload_schema,omitempty"`
}

// CatalogResponse is the token-filtered catalog discovery response returned by GET /v1/catalog.
type CatalogResponse struct {
	SchemaVersion string                       `json:"schema_version,omitempty"`
	Operations    []CatalogOperationDescriptor `json:"operations"`
	Events        []CatalogEventDescriptor     `json:"events"`
	Transports    []string                     `json:"transports,omitempty"`
}

// FetchRuntimeCatalog fetches GET /v1/catalog authenticated strictly with Authorization: Bearer <executionToken>.
func (c *Client) FetchRuntimeCatalog(executionToken string) (*CatalogResponse, error) {
	validToken, err := validateBearerExecutionToken(executionToken)
	// Reject empty or header-unsafe tokens locally without reflecting the secret.
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest(http.MethodGet, v1EndpointURL(c.BaseURL, runtimeCatalogPath), nil)
	// Reject malformed Engine URLs before attaching bearer authorization.
	if err != nil {
		return nil, err
	}

	resp, err := c.doRuntimeBearerRequest(req, validToken)
	// Scrub the execution token from any error returned across the runtime transport boundary.
	if err != nil {
		return nil, scrubTokenFromError(err, validToken)
	}
	defer resp.Body.Close()

	// Fail closed on any non-2xx status while scrubbing accidental credential reflections.
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		respBody := readBoundedHTTPErrorBody(resp.Body)
		return nil, fmt.Errorf("fetch runtime catalog failed (HTTP %d): %w", resp.StatusCode, scrubTokenFromError(newHTTPError(resp.StatusCode, respBody), validToken))
	}

	payload, err := readBoundedSuccessBody(resp.Body, maxRuntimeCatalogResponseBytes)
	// Reject unreadable or oversized catalog responses before decoding JSON.
	if err != nil {
		return nil, err
	}

	var catalog CatalogResponse
	// Validate the full catalog schema shape fail-closed before returning to callers.
	if err := json.Unmarshal(payload, &catalog); err != nil {
		return nil, errCatalogResponseMalformed
	}
	return &catalog, nil
}

// UnmarshalJSON decodes CatalogResponse while accepting both snake_case and camelCase Engine wire fields.
func (r *CatalogResponse) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	// Top-level catalog payloads must be JSON objects, never primitives, null, or arrays.
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return errors.New("catalog response must be a JSON object")
	}

	opsRaw, hasOps := raw["operations"]
	// Require an explicit operations array so unrelated JSON responses fail closed.
	if !hasOps || isJSONNull(opsRaw) {
		return errors.New("catalog response requires an operations array")
	}
	var operations []CatalogOperationDescriptor
	// Fail closed if operations is not a valid array of descriptors.
	if err := json.Unmarshal(opsRaw, &operations); err != nil || operations == nil {
		return errors.New("catalog operations must be a JSON array")
	}

	events := []CatalogEventDescriptor{}
	// Treat omitted or null events as empty while failing closed on non-array values.
	if eventsRaw, hasEvents := raw["events"]; hasEvents && !isJSONNull(eventsRaw) {
		// Reject malformed event entries rather than dropping events silently.
		if err := json.Unmarshal(eventsRaw, &events); err != nil {
			return errors.New("catalog events must be a JSON array")
		}
	}

	transports, err := parseCatalogTransports(raw["transports"])
	// Reject malformed or unrecognized transport declarations.
	if err != nil {
		return err
	}

	schemaVersion, err := decodeOptionalDualString(raw, "schema_version", "schemaVersion")
	// Reject non-string schema version metadata.
	if err != nil {
		return err
	}

	*r = CatalogResponse{
		SchemaVersion: schemaVersion,
		Operations:    operations,
		Events:        events,
		Transports:    transports,
	}
	return nil
}

// UnmarshalJSON decodes CatalogOperationDescriptor accepting both snake_case and camelCase schema keys.
func (d *CatalogOperationDescriptor) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	// Each operation descriptor must be a JSON object.
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return errors.New("catalog operation descriptor must be a JSON object")
	}

	var decoded CatalogOperationDescriptor
	// Decode required and optional string metadata fields in one pass so any type mismatch fails closed.
	if err := decodeDualStringFields(raw, []dualStringField{
		{primary: "operation", dst: &decoded.Operation},
		{primary: "kind", dst: &decoded.Kind},
		{primary: "target", dst: &decoded.Target},
		{primary: "version", dst: &decoded.Version},
		{primary: "description", dst: &decoded.Description},
		{primary: "idempotency", dst: &decoded.Idempotency},
	}); err != nil {
		return err
	}
	// Every catalog operation requires non-empty flat operation and kind identifiers.
	if strings.TrimSpace(decoded.Operation) == "" || strings.TrimSpace(decoded.Kind) == "" {
		return errors.New("catalog operation requires non-empty operation and kind fields")
	}
	var err error
	decoded.InputSchema, err = decodeOptionalDualSchema(raw, "input_schema", "inputSchema")
	// Reject non-object input schemas instead of generating invalid TypeScript.
	if err != nil {
		return err
	}
	decoded.OutputSchema, err = decodeOptionalDualSchema(raw, "output_schema", "outputSchema")
	// Reject non-object output schemas instead of generating invalid TypeScript.
	if err != nil {
		return err
	}
	decoded.InputOptional, err = decodeOptionalDualBool(raw, "input_optional", "inputOptional")
	// Reject non-boolean input optionality flags instead of guessing call signatures.
	if err != nil {
		return err
	}

	*d = decoded
	return nil
}

// UnmarshalJSON decodes CatalogEventDescriptor accepting both snake_case and camelCase keys.
func (d *CatalogEventDescriptor) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	// Each event descriptor must be a JSON object.
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return errors.New("catalog event descriptor must be a JSON object")
	}

	var decoded CatalogEventDescriptor
	// Decode required and optional event metadata fields while enforcing strict JSON string types.
	if err := decodeDualStringFields(raw, []dualStringField{
		{primary: "event", dst: &decoded.Event},
		{primary: "service", dst: &decoded.Service},
		{primary: "webhook_name", alternate: "webhookName", dst: &decoded.WebhookName},
		{primary: "description", dst: &decoded.Description},
	}); err != nil {
		return err
	}
	// Every catalog event requires a non-empty flat event key.
	if strings.TrimSpace(decoded.Event) == "" {
		return errors.New("catalog event requires a non-empty event field")
	}
	var err error
	decoded.PayloadSchema, err = decodeOptionalDualSchema(raw, "payload_schema", "payloadSchema")
	// Reject non-object event payload schemas fail-closed.
	if err != nil {
		return err
	}

	*d = decoded
	return nil
}

// dualStringField binds a primary/alternate JSON key pair to its destination string field.
type dualStringField struct {
	primary   string
	alternate string
	dst       *string
}

// decodeDualStringFields decodes a slice of optional string fields so descriptor parsers stay concise.
func decodeDualStringFields(raw map[string]json.RawMessage, fields []dualStringField) error {
	for _, field := range fields {
		val, err := decodeOptionalDualString(raw, field.primary, field.alternate)
		// Abort immediately on the first non-string metadata value.
		if err != nil {
			return err
		}
		*field.dst = val
	}
	return nil
}

// parseCatalogTransports validates optional runtime transport arrays against {runtime, mcp, webhooks}.
func parseCatalogTransports(raw json.RawMessage) ([]string, error) {
	// Absent or null transport arrays are optional metadata in GET /v1/catalog.
	if len(raw) == 0 || isJSONNull(raw) {
		return nil, nil
	}
	var transports []string
	// Fail closed when transports is not a JSON array of strings.
	if err := json.Unmarshal(raw, &transports); err != nil {
		return nil, errors.New("catalog transports must be a string array")
	}
	for _, transport := range transports {
		// Admit only Fused's three supported runtime transport planes.
		switch transport {
		case "runtime", "mcp", "webhooks":
		default:
			return nil, errors.New("catalog contains unsupported transport")
		}
	}
	return transports, nil
}

// lookupDualField returns the first present non-null raw JSON value between snake_case and camelCase keys.
func lookupDualField(raw map[string]json.RawMessage, primary, alternate string) (json.RawMessage, bool) {
	// Prefer the canonical Engine wire key when both keys are present.
	if value, ok := raw[primary]; ok && !isJSONNull(value) {
		return value, true
	}
	// Fall back to camelCase when Engine or test fixtures serialize TypeScript-named fields.
	if alternate != "" {
		// Accept non-null camelCase keys when the snake_case key is absent or null.
		if value, ok := raw[alternate]; ok && !isJSONNull(value) {
			return value, true
		}
	}
	return nil, false
}

// decodeOptionalDualString extracts an optional JSON string from primary or alternate keys.
func decodeOptionalDualString(raw map[string]json.RawMessage, primary, alternate string) (string, error) {
	value, ok := lookupDualField(raw, primary, alternate)
	// Absent optional strings default cleanly to empty.
	if !ok {
		return "", nil
	}
	var out string
	// Reject non-string values rather than coercing unexpected JSON types.
	if err := json.Unmarshal(value, &out); err != nil {
		return "", fmt.Errorf("field %s must be a string", primary)
	}
	return out, nil
}

// decodeOptionalDualBool extracts an optional JSON boolean pointer from primary or alternate keys.
func decodeOptionalDualBool(raw map[string]json.RawMessage, primary, alternate string) (*bool, error) {
	value, ok := lookupDualField(raw, primary, alternate)
	// Preserve nil when omitted so callers can distinguish absent from explicit false.
	if !ok {
		return nil, nil
	}
	var out bool
	// Reject non-boolean values without truthy coercion.
	if err := json.Unmarshal(value, &out); err != nil {
		return nil, fmt.Errorf("field %s must be a boolean", primary)
	}
	return &out, nil
}

// decodeOptionalDualSchema extracts an optional JSON Schema object from primary or alternate keys.
func decodeOptionalDualSchema(raw map[string]json.RawMessage, primary, alternate string) (map[string]any, error) {
	value, ok := lookupDualField(raw, primary, alternate)
	// Preserve nil when a descriptor omits an optional schema.
	if !ok {
		return nil, nil
	}
	var out map[string]any
	// Require a plain JSON object so arrays or primitives fail closed.
	if err := json.Unmarshal(value, &out); err != nil || out == nil {
		return nil, fmt.Errorf("field %s must be a JSON object", primary)
	}
	return out, nil
}

// isJSONNull checks whether a raw JSON value is the literal null token.
func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
