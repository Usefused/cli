package api

import (
	"encoding/json"
	"strings"
)

type ResolvedResourceReference struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

const AppSelectionSchemaVersion = 3

// ImportedMCPCapability is a credential-free grant projected from the immutable app version.
type ImportedMCPCapability struct {
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	OperationID string `json:"operation_id"`
}

type AppSelection struct {
	MCPCapabilities  []ImportedMCPCapability `json:"mcp_capabilities,omitempty"`
	ServiceID        string                  `json:"service_id"`
	ServiceVersionID string                  `json:"service_version_id"`
	SchemaVersion    int                     `json:"schema_version"`
	EndpointIDs      []string                `json:"endpoint_ids"`
	OperationNames   []string                `json:"operation_names"`
	WebhookIDs       []string                `json:"webhook_ids"`
	WebhookNames     []string                `json:"webhook_names"`
	SelectAll        bool                    `json:"select_all"`
	WebhookSelectAll bool                    `json:"webhook_select_all"`
	AuthType         string                  `json:"auth_type"`
	AuthName         string                  `json:"auth_name"`
	AuthRef          string                  `json:"auth_ref"`
	RequiredAuth     []AppRequiredAuth       `json:"required_auth"`
	ConnectScopes    []string                `json:"connect_scopes"`
	Injections       []InjectionConfig       `json:"injections"`
}

// AppEntrySummary describes one public callable function (`<app>:<name>`) exported by a Fused App version.
type AppEntrySummary struct {
	Name          string         `json:"name"`
	Description   string         `json:"description,omitempty"`
	Idempotency   string         `json:"idempotency,omitempty"`
	InputOptional *bool          `json:"input_optional,omitempty"`
	InputSchema   map[string]any `json:"input_schema,omitempty"`
	OutputSchema  map[string]any `json:"output_schema,omitempty"`
}

// UnmarshalJSON decodes AppEntrySummary from Engine GraphQL (`input_schema_json` / `output_schema_json`) or structured JSON objects.
func (e *AppEntrySummary) UnmarshalJSON(data []byte) error {
	var wire struct {
		Name             string         `json:"name"`
		Description      string         `json:"description"`
		Idempotency      string         `json:"idempotency"`
		InputOptional    *bool          `json:"input_optional"`
		InputSchemaJSON  string         `json:"input_schema_json"`
		OutputSchemaJSON string         `json:"output_schema_json"`
		InputSchema      map[string]any `json:"input_schema"`
		OutputSchema     map[string]any `json:"output_schema"`
	}
	// Reject malformed wire JSON fail-closed.
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	e.Name = wire.Name
	e.Description = wire.Description
	e.Idempotency = wire.Idempotency
	e.InputOptional = wire.InputOptional
	e.InputSchema = wire.InputSchema
	e.OutputSchema = wire.OutputSchema
	// Hydrate InputSchema from Engine GraphQL's serialized input_schema_json when direct input_schema is absent.
	if len(e.InputSchema) == 0 && strings.TrimSpace(wire.InputSchemaJSON) != "" {
		var parsed map[string]any
		// Fail closed if Engine ever emits invalid JSON Schema bytes.
		if err := json.Unmarshal([]byte(wire.InputSchemaJSON), &parsed); err != nil {
			return err
		}
		e.InputSchema = parsed
	}
	// Hydrate OutputSchema from Engine GraphQL's serialized output_schema_json when direct output_schema is absent.
	if len(e.OutputSchema) == 0 && strings.TrimSpace(wire.OutputSchemaJSON) != "" {
		var parsed map[string]any
		// Fail closed if Engine ever emits invalid JSON Schema bytes.
		if err := json.Unmarshal([]byte(wire.OutputSchemaJSON), &parsed); err != nil {
			return err
		}
		e.OutputSchema = parsed
	}
	return nil
}

type AppSummary struct {
	AppFamilyID           string            `json:"app_family_id"`
	AppID                 string            `json:"app_id"`
	Name                  string            `json:"name"`
	Description           string            `json:"description"`
	Version               string            `json:"version"`
	Kind                  string            `json:"kind"`
	Status                string            `json:"status"`
	CreatedAt             string            `json:"created_at"`
	TargetLanguage        string            `json:"target_language,omitempty"`
	Selections            []AppSelection    `json:"selections"`
	Entries               []AppEntrySummary `json:"entries,omitempty"`
	PlannedDeactivationAt string            `json:"planned_deactivation_at,omitempty"`
}

type AppSummaryPage struct {
	Items []AppSummary `json:"items"`
	Total int          `json:"total"`
}

type AppServiceSummary struct {
	ServiceID     string `json:"service_id"`
	ServiceSlug   string `json:"service_slug"`
	ServiceName   string `json:"service_name"`
	Version       string `json:"version"`
	SelectAll     bool   `json:"select_all"`
	EndpointCount int    `json:"endpoint_count"`
	WebhookCount  int    `json:"webhook_count"`
}

type AppRequiredAuth struct {
	AuthType          string `json:"auth_type"`
	AuthName          string `json:"auth_name"`
	BasicPasswordMode string `json:"basic_password_mode"`
}

const appSummaryFields = `
	app_family_id app_id name description version kind status created_at
	target_language planned_deactivation_at
	selections {
		service_id service_version_id schema_version
		endpoint_ids operation_names webhook_ids webhook_names
		mcp_capabilities { kind name operation_id }
		select_all webhook_select_all auth_type auth_name auth_ref connect_scopes
		required_auth { auth_type auth_name basic_password_mode }
		injections { location name value mode }
	}`

const appDetailFields = appSummaryFields + `
	entries {
		name description idempotency input_optional input_schema_json output_schema_json
	}`

func (c *Client) ListApps(kind string, opts PageOptions) (*AppSummaryPage, error) {
	query := `query Apps($kind: String, $limit: Int!, $offset: Int!) {
		apps(kind: $kind, limit: $limit, offset: $offset) {
			total
			items { ` + appSummaryFields + ` }
		}
	}`
	var response struct {
		Page AppSummaryPage `json:"apps"`
	}
	variables := pageVars(opts)
	variables["kind"] = kind
	err := c.EngineGraphQL(query, variables, &response)
	return &response.Page, err
}

// GetApp reads one immutable Fused App version including its public exported `entries` functions.
func (c *Client) GetApp(appID string) (*AppSummary, error) {
	query := `query App($appId: String!) {
		app(app_id: $appId) { ` + appDetailFields + ` }
	}`
	var response struct {
		App AppSummary `json:"app"`
	}
	err := c.EngineGraphQL(query, map[string]interface{}{"appId": appID}, &response)
	return &response.App, err
}

func (c *Client) ListAppServices(appID string) ([]AppServiceSummary, error) {
	query := `query AppServices($appId: String!) {
		appServices(app_id: $appId) {
			service_id service_slug service_name version select_all endpoint_count webhook_count
		}
	}`
	var response struct {
		Services []AppServiceSummary `json:"appServices"`
	}
	err := c.EngineGraphQL(query, map[string]interface{}{"appId": appID}, &response)
	return response.Services, err
}

// ResolveBucketReference resolves a bucket name or UUID via Engine GraphQL.
func (c *Client) ResolveBucketReference(reference string) (string, error) {
	return c.resolveResourceReference("bucketReference", reference)
}

// ResolveServiceReference resolves a service slug or UUID via Engine GraphQL.
func (c *Client) ResolveServiceReference(reference string) (string, error) {
	return c.resolveResourceReference("serviceReference", reference)
}

// resolveAppReference resolves an exact app version identity via Engine GraphQL.
func (c *Client) resolveAppReference(reference, version, kind string) (string, error) {
	query := `query ResolveAppReference($reference: String!, $version: String!, $kind: String!) {
		appReference(reference: $reference, version: $version, kind: $kind) { id kind }
	}`
	var response map[string]ResolvedResourceReference
	variables := map[string]interface{}{"reference": reference, "kind": kind, "version": version}
	err := c.EngineGraphQL(query, variables, &response)
	return response["appReference"].ID, err
}

// resolveAppFamilyReference requires an authoritative identity before a token
// command can mutate state and gives reviewed missing results app-specific context.
func (c *Client) resolveAppFamilyReference(reference, kind string) (string, error) {
	query := `query ResolveAppFamilyReference($reference: String!, $kind: String!) {
		appFamilyReference(reference: $reference, kind: $kind) { id kind }
	}`
	var response map[string]ResolvedResourceReference
	err := c.EngineGraphQL(query, map[string]interface{}{"reference": reference, "kind": kind}, &response)
	// Permission, transport, and dependency errors must never be treated as absence.
	if err != nil {
		return "", appFamilyReferenceError(err, reference, kind)
	}
	id := response["appFamilyReference"].ID
	// A null or incomplete response is not authority to issue a token or proof of absence.
	if id == "" {
		return "", errGraphQLDataMalformed
	}
	return id, nil
}

// resolveResourceReference delegates exact identity and authorization checks to Engine.
func (c *Client) resolveResourceReference(field, reference string) (string, error) {
	query := `query ResolveResourceReference($reference: String!) {
		` + field + `(reference: $reference) { id kind }
	}`
	var response map[string]ResolvedResourceReference
	err := c.EngineGraphQL(query, map[string]interface{}{"reference": reference}, &response)
	return response[field].ID, err
}

// ResolveAppReference resolves an exact version across app kinds; Engine rejects ambiguous names.
func (c *Client) ResolveAppReference(reference, version string) (string, error) {
	id, err := c.resolveAppReference(reference, version, "")
	// A malformed successful lookup is not authority to read or mutate another app.
	if err == nil && id == "" {
		return "", errGraphQLDataMalformed
	}
	return id, err
}

// ResolveAppFamilyReference resolves a family across kinds without guessing between names.
func (c *Client) ResolveAppFamilyReference(reference string) (string, error) {
	return c.resolveAppFamilyReference(reference, "")
}
