package api

import (
	"encoding/json"
	"fmt"
	"strings"
)

// SupportedExecutionContractVersion matches the Registry/Engine v2 runtime contract envelope understood by CLI schema sync.
const SupportedExecutionContractVersion = 2

// supportedExecutionCapabilities lists the canonical Registry execution capabilities accepted during schema-definition reads.
var supportedExecutionCapabilities = []string{
	"auth.http.digest.v1",
	"auth.oauth1.signature.v1",
	"auth.oauth2.authorization_mapping.v1",
	"auth.oauth2.multiflow.v1",
	"auth.oauth2.refresh_token_required.v1",
	"auth.oauth2.token_placement.v1",
	"auth.oauth2.token_request_media.v1",
	"auth.security.server_selection.v1",
	"connection.resource_discovery.v1",
	"http.methods.extensible.v1",
	"http.multipart.positional.v1",
	"http.parameter.querystring.v1",
	"http.parameter.serialization.v1",
	"http.parameter.serialization.v2",
	"http.request.alternatives.v1",
	"http.response.contracts.v1",
	"http.sequential_media.v1",
	"http.server.named.v1",
	"http.server.precedence.v1",
	"http.upload.workflow.v1",
	"json.schema.contract.v1",
	"json.schema.shared_definitions.v1",
	"pagination.composable.v3",
	"pagination.optional_items.v1",
	"quota.multidimensional.v3",
	"retry.policy.v3",
	"webhook.hydration.hooks.v1",
	"webhook.lifecycle.hooks.v1",
	"webhook.signature.recipes.v1",
	"webhook.signature.recipes.v2",
	"webhook.signature.recipes.v3",
}

// ServiceOperationDetailOptions keeps large body contracts opt-in so a search
// result can be inspected without unnecessarily expanding an agent's context.
type ServiceOperationDetailOptions struct {
	IncludeRequest   bool
	IncludeResponses bool
}

// ServiceOperationDetail adds exact-contract fields to the lightweight
// Integration summary used by service operation lists.
type ServiceOperationDetail struct {
	Integration
	ResourceName   string                                    `json:"resource_name,omitempty"`
	Version        string                                    `json:"version,omitempty"`
	NormalizedPath string                                    `json:"normalized_path,omitempty"`
	Deprecated     bool                                      `json:"deprecated"`
	Parameters     []ServiceOperationParameter               `json:"parameters,omitempty"`
	RequestContent *ServiceRuntimeRequestContent             `json:"request_content,omitempty"`
	Responses      map[string]ServiceRuntimeResponseContract `json:"responses,omitempty"`
	GraphQLQuery   *string                                   `json:"graphql_query,omitempty"`
}

// ServiceOperationParameter mirrors the fields exposed by Registry's public
// Integration parameter projection. Full schema/media contracts remain in the
// optional request_content and responses fields.
type ServiceOperationParameter struct {
	Name         string `json:"name"`
	In           string `json:"in"`
	Required     bool   `json:"required"`
	Type         string `json:"type,omitempty"`
	Description  string `json:"description,omitempty"`
	PathEncoding string `json:"path_encoding,omitempty"`
}

const serviceOperationDetailFields = `
	id
	service_id
	stable_key
	name
	description
	resource_name
	version
	method
	path
	normalized_path
	deprecated
	parameters { name in required type description path_encoding }
	documentation
	graphql_query
	provider_protocol
	operation_kind
	` + securityRequirementsGraphQLFields

// GetServiceOperation fetches one exact service operation contract by name and version from Registry GraphQL.
func (c *Client) GetServiceOperation(serviceID, version, operationName string, options ServiceOperationDetailOptions) (*ServiceOperationDetail, error) {
	fields := serviceOperationDetailFields
	// Append optional request_content only when requested to keep read-only discovery payloads compact.
	if options.IncludeRequest {
		fields += "\nrequest_content"
	}
	// Append optional responses map only when requested by show/sync callers.
	if options.IncludeResponses {
		fields += "\nresponses"
	}
	query := fmt.Sprintf(`
		query ServiceOperation($serviceId: String!, $version: String!, $name: String!) {
			endpointByName(serviceId: $serviceId, version: $version, name: $name) {
				%s
			}
		}
	`, fields)
	var response struct {
		Operation *ServiceOperationDetail `json:"endpointByName"`
	}
	err := c.GraphQL(query, map[string]interface{}{
		"serviceId": serviceID,
		"version":   version,
		"name":      operationName,
	}, &response)
	// Surface GraphQL transport or resolver errors directly.
	if err != nil {
		return nil, err
	}
	// Fail closed when Registry returned null for the requested operation name.
	if response.Operation == nil {
		return nil, fmt.Errorf("operation %s not found in service version %s", operationName, version)
	}
	return response.Operation, nil
}

// GetServiceSchemaDefinitions fetches the shared reusable schema_definitions dictionary for one service version.
func (c *Client) GetServiceSchemaDefinitions(serviceID, version string) (map[string]ServiceRuntimeSchemaContract, error) {
	// Require non-empty service and version identifiers before issuing a runtime contract GraphQL query.
	if strings.TrimSpace(serviceID) == "" || strings.TrimSpace(version) == "" {
		return nil, nil
	}
	const query = `
		query ServiceSchemaDefinitions($refs: [ServiceVersionRefInput!]!, $engineContractVersion: Int!, $engineCapabilities: [String!]!) {
			serviceRuntimeContracts(
				refs: $refs
				engine_contract_version: $engineContractVersion
				engine_capabilities: $engineCapabilities
			) {
				service_id
				version
				schema_definitions
			}
		}
	`
	var response struct {
		Contracts []struct {
			ServiceID         string                                  `json:"service_id"`
			Version           string                                  `json:"version"`
			SchemaDefinitions map[string]ServiceRuntimeSchemaContract `json:"schema_definitions"`
		} `json:"serviceRuntimeContracts"`
	}
	capabilities := append([]string(nil), supportedExecutionCapabilities...)
	err := c.GraphQL(query, map[string]any{
		"refs": []map[string]any{{
			"service_id": serviceID,
			"version":    version,
		}},
		"engineContractVersion": SupportedExecutionContractVersion,
		"engineCapabilities":    capabilities,
	}, &response)
	// Propagate transport or contract negotiation errors so callers can fall back or report cleanly.
	if err != nil {
		return nil, err
	}
	// Return nil when the service version is invisible or defines zero shared schemas.
	if len(response.Contracts) == 0 || len(response.Contracts[0].SchemaDefinitions) == 0 {
		return nil, nil
	}
	return response.Contracts[0].SchemaDefinitions, nil
}

// GetServiceComponentSchema fetches a single named reusable component schema by service ID, version, and component name.
func (c *Client) GetServiceComponentSchema(serviceID, version, name string) (json.RawMessage, error) {
	// Guard against blank identifiers so unnecessary GraphQL calls are never issued.
	if strings.TrimSpace(serviceID) == "" || strings.TrimSpace(name) == "" {
		return nil, nil
	}
	const query = `
		query ServiceComponent($serviceId: String!, $version: String, $name: String!) {
			getServiceComponent(serviceId: $serviceId, version: $version, name: $name) {
				name
				schema
			}
		}
	`
	var response struct {
		Component *struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
		} `json:"getServiceComponent"`
	}
	err := c.GraphQL(query, map[string]any{
		"serviceId": serviceID,
		"version":   version,
		"name":      name,
	}, &response)
	// Surface GraphQL errors directly to the caller.
	if err != nil {
		return nil, err
	}
	// Return nil when no matching component exists on the requested service version.
	if response.Component == nil || len(response.Component.Schema) == 0 {
		return nil, nil
	}
	return response.Component.Schema, nil
}
