package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

// MCPCatalog retains original definition schemas while never accepting provider credentials from the CLI.
type MCPCatalog struct {
	ProtocolVersion   string            `json:"protocol_version"`
	Server            json.RawMessage   `json:"server"`
	Supported         map[string]bool   `json:"supported"`
	Tools             []json.RawMessage `json:"tools"`
	Prompts           []json.RawMessage `json:"prompts"`
	Resources         []json.RawMessage `json:"resources"`
	ResourceTemplates []json.RawMessage `json:"resource_templates"`
}

type MCPCatalogSnapshot struct {
	ID         string     `json:"id"`
	URL        string     `json:"url"`
	BucketName string     `json:"bucket_name,omitempty"`
	SecretName string     `json:"secret_name,omitempty"`
	CreatedAt  string     `json:"created_at"`
	Catalog    MCPCatalog `json:"catalog"`
}

type MCPCatalogDraft struct {
	MCPCatalogSnapshot
	ExpiresAt string `json:"expires_at"`
	Changes   struct {
		Added   int `json:"added"`
		Changed int `json:"changed"`
		Removed int `json:"removed"`
	} `json:"changes"`
}

type MCPDiscoveryInput struct {
	URL        string `json:"url"`
	BucketName string `json:"bucket_name,omitempty"`
	SecretName string `json:"secret_name,omitempty"`
}

// MCPCatalogResponse holds Engine's bucket-aware MCP catalog snapshot alongside its provenance ("bucket", "registry", or "none").
type MCPCatalogResponse struct {
	Catalog *MCPCatalogSnapshot `json:"catalog"`
	Source  string              `json:"source,omitempty"`
}

// GetMCPCatalog reads the actor's approved snapshot without contacting the provider.
func (c *Client) GetMCPCatalog(serviceID, versionID string) (*MCPCatalogSnapshot, error) {
	resp, err := c.GetBucketMCPCatalog(serviceID, versionID, "")
	// Return nil cleanly when the Engine lookup failed or returned no envelope.
	if err != nil || resp == nil {
		return nil, err
	}
	return resp.Catalog, nil
}

// GetBucketMCPCatalog reads the approved MCP catalog snapshot scoped to bucket (or baseline when bucket is empty).
func (c *Client) GetBucketMCPCatalog(serviceID, versionID, bucket string) (*MCPCatalogResponse, error) {
	action := ""
	// Forward the explicit bucket query selector only when inspecting a named or UUID credential bucket.
	if trimmedBucket := strings.TrimSpace(bucket); trimmedBucket != "" {
		action = "?bucket=" + url.QueryEscape(trimmedBucket)
	}
	var result MCPCatalogResponse
	err := c.mcpCatalogRequest(serviceID, versionID, action, http.MethodGet, nil, &result)
	// Empty catalogs are legitimate; malformed nonempty snapshots must never look approved.
	if err == nil && result.Catalog != nil {
		err = validateMCPCatalogIdentity(result.Catalog.ID)
	}
	// Avoid returning partial data when transport or snapshot-identity validation failed.
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// DiscoverMCPCatalog asks Engine to store a reviewable preview; only Engine resolves credentials and performs egress.
func (c *Client) DiscoverMCPCatalog(serviceID, versionID string, input MCPDiscoveryInput) (*MCPCatalogDraft, error) {
	var result MCPCatalogDraft
	err := c.mcpCatalogRequest(serviceID, versionID, "/discover", http.MethodPost, input, &result)
	// Only a concrete preview identity can be offered for review and apply.
	if err == nil {
		err = validateMCPCatalogIdentity(result.ID)
	}
	return &result, err
}

// ApplyMCPCatalog promotes only an exact Engine-held draft, retaining Engine ownership and conflict checks.
func (c *Client) ApplyMCPCatalog(serviceID, versionID, draftID string) (*MCPCatalogSnapshot, error) {
	id, err := uuid.Parse(draftID)
	// A nonzero UUID prevents accidental promotion without a reviewed preview.
	if err != nil || id == uuid.Nil {
		return nil, fmt.Errorf("draft-id must be a nonzero UUID")
	}
	var result MCPCatalogSnapshot
	err = c.mcpCatalogRequest(serviceID, versionID, "/apply", http.MethodPost, map[string]string{"draft_id": draftID}, &result)
	// Promotion must return the reviewed identity rather than a different catalog head.
	if err == nil && result.ID != draftID {
		err = fmt.Errorf("Fused returned a different MCP catalog revision")
	}
	return &result, err
}

// mcpCatalogPath admits only exact UUID path segments before attaching the user's Engine authentication.
func (c *Client) mcpCatalogPath(serviceID, versionID, action string) (string, error) {
	for _, value := range []string{serviceID, versionID} {
		id, err := uuid.Parse(value)
		// Invalid path identity must never turn the control-plane request into another route.
		if err != nil || id == uuid.Nil {
			return "", fmt.Errorf("service and service version IDs must be nonzero UUIDs")
		}
	}
	return fmt.Sprintf("%s/workspace/services/%s/versions/%s/mcp-catalog%s", c.BaseURL, serviceID, versionID, action), nil
}

// mcpCatalogRequest shares the authenticated, cancellable Engine transport and bounds catalog response allocation.
func (c *Client) mcpCatalogRequest(serviceID, versionID, action, method string, input, output any) error {
	endpoint, err := c.mcpCatalogPath(serviceID, versionID, action)
	// Invalid scope is rejected before encoding or dispatch.
	if err != nil {
		return err
	}
	var bodyReader io.Reader
	// Attach a JSON request body only when an explicit mutation payload was provided.
	if input != nil {
		body, err := json.Marshal(input)
		// Encoding failure cannot be represented as an empty mutation.
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(body)
	}
	request, err := http.NewRequest(method, endpoint, bodyReader)
	// Configuration errors are local failures, not evidence of a successful import.
	if err != nil {
		return err
	}
	// Declare JSON content type only when a request body is transmitted.
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("x-api-key", c.APIKey)
	response, err := c.doRequest(request)
	// The shared client sanitizes transport errors and never auto-retries this mutation.
	if err != nil {
		return err
	}
	defer response.Body.Close()
	// Keep typed Engine authorization and stale-preview errors available to automation.
	if response.StatusCode >= http.StatusBadRequest {
		return newHTTPError(response.StatusCode, readBoundedHTTPErrorBody(response.Body))
	}
	const maxBytes = 9 << 20
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	// Catalog definitions are bounded independently from generic GraphQL responses.
	if err != nil || len(raw) > maxBytes {
		return fmt.Errorf("invalid or oversized MCP catalog response")
	}
	// Complete JSON decoding rejects truncated or multiple success envelopes.
	if err := json.Unmarshal(raw, output); err != nil {
		return fmt.Errorf("invalid MCP catalog response")
	}
	return nil
}

// validateMCPCatalogIdentity rejects malformed success envelopes before they reach user review.
func validateMCPCatalogIdentity(value string) error {
	id, err := uuid.Parse(value)
	// A nil UUID is not an imported or reviewable catalog revision.
	if err != nil || id == uuid.Nil {
		return fmt.Errorf("Fused returned an invalid MCP catalog revision")
	}
	return nil
}
