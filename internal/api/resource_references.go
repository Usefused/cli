package api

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

// MCPTransportURLs keeps the upgrade-safe family routes distinct from exact
// immutable-version routes and transitional SSE compatibility.
type MCPTransportURLs struct {
	StreamableHTTP          string `json:"streamable_http"`
	SSE                     string `json:"sse"`
	VersionedStreamableHTTP string `json:"versioned_streamable_http"`
	VersionedSSE            string `json:"versioned_sse"`
}

type AppRequiredAuth struct {
	AuthType          string `json:"auth_type"`
	AuthName          string `json:"auth_name"`
	BasicPasswordMode string `json:"basic_password_mode"`
}

// AppSDKArtifact mirrors Engine's GraphQL sdk_artifacts projection for multi-language builds.
type AppSDKArtifact struct {
	Language         string `json:"language"`
	Status           string `json:"status"`
	GeneratorVersion string `json:"generator_version,omitempty"`
	ChecksumSHA256   string `json:"checksum_sha256,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	FailureCode      string `json:"failure_code,omitempty"`
	ReadyAt          string `json:"ready_at,omitempty"`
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
	TargetLanguage        string            `json:"target_language"`
	GeneratorVersion      string            `json:"generator_version"`
	GenerationStatus      string            `json:"generation_status,omitempty"`
	GenerationJobID       string            `json:"generation_job_id,omitempty"`
	SDKArtifacts          []AppSDKArtifact  `json:"sdk_artifacts,omitempty"`
	Readme                string            `json:"readme"`
	Selections            []AppSelection    `json:"selections"`
	PlannedDeactivationAt string            `json:"planned_deactivation_at"`
	DefaultTransport      string            `json:"default_transport,omitempty"`
	TransportURLs         *MCPTransportURLs `json:"transport_urls,omitempty"`
	Stable                bool              `json:"stable"`
	StableVersionID       string            `json:"stable_version_id,omitempty"`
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

// MCPAppOperation identifies one callable operation in an immutable MCP version.
type MCPAppOperation struct {
	OperationID      string `json:"operation_id"`
	Kind             string `json:"kind"`
	ServiceID        string `json:"service_id"`
	ServiceVersionID string `json:"service_version_id"`
}

// MCPAppOperationCatalogue is the complete exact-version operation allowlist returned by Engine.
type MCPAppOperationCatalogue struct {
	MCPID      string            `json:"mcp_id"`
	VersionID  string            `json:"version_id"`
	Name       string            `json:"name"`
	Version    string            `json:"version"`
	Operations []MCPAppOperation `json:"operations"`
	Total      int               `json:"total"`
}

const appSummaryFields = `
	app_family_id app_id name description version kind status created_at
	target_language generator_version readme planned_deactivation_at
	default_transport stable stable_version_id
	transport_urls { streamable_http sse versioned_streamable_http versioned_sse }
	sdk_artifacts { language status generator_version checksum_sha256 size_bytes failure_code ready_at }
	selections {
		service_id service_version_id schema_version
		endpoint_ids operation_names webhook_ids webhook_names
		mcp_capabilities { kind name operation_id }
		select_all webhook_select_all auth_type auth_name auth_ref connect_scopes
		required_auth { auth_type auth_name basic_password_mode }
		injections { location name value mode }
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

func (c *Client) GetApp(appID string) (*AppSummary, error) {
	query := `query App($appId: String!) {
		app(app_id: $appId) { ` + appSummaryFields + ` }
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

// ListMCPAppOperations reads the complete selected service operation catalogue for one exact MCP version.
func (c *Client) ListMCPAppOperations(appID string) (*MCPAppOperationCatalogue, error) {
	query := `query MCPAppOperations($appId: String!) {
		mcpAppOperations(app_id: $appId) {
			mcp_id version_id name version total
			operations { operation_id kind service_id service_version_id }
		}
	}`
	var response struct {
		Catalogue MCPAppOperationCatalogue `json:"mcpAppOperations"`
	}
	err := c.EngineGraphQL(query, map[string]interface{}{"appId": appID}, &response)
	return &response.Catalogue, err
}

func (c *Client) ResolveBucketReference(reference string) (string, error) {
	return c.resolveResourceReference("bucketReference", reference)
}

func (c *Client) ResolveServiceReference(reference string) (string, error) {
	return c.resolveResourceReference("serviceReference", reference)
}

func (c *Client) ResolveSDKAppReference(reference, version string) (string, error) {
	return c.resolveAppReference(reference, version, "sdk")
}

func (c *Client) ResolveMCPAppReference(reference, version string) (string, error) {
	return c.resolveAppReference(reference, version, "mcp")
}

func (c *Client) ResolveSDKFamilyReference(reference string) (string, error) {
	return c.resolveAppFamilyReference(reference, "sdk")
}

func (c *Client) ResolveMCPFamilyReference(reference string) (string, error) {
	return c.resolveAppFamilyReference(reference, "mcp")
}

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
