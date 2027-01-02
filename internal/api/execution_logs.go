package api

import (
	"fmt"
	"strings"
)

// ExecutionLog represents the metadata and control-plane attribution for one runtime or MCP execution.
type ExecutionLog struct {
	ExecutionID      string  `json:"execution_id"`
	Operation        string  `json:"operation"`
	Kind             string  `json:"kind"`
	Version          string  `json:"version"`
	Transport        string  `json:"transport"`
	ServiceID        *string `json:"service_id,omitempty"`
	ServiceSlug      string  `json:"service_slug,omitempty"`
	Status           string  `json:"status"`
	StatusCode       int     `json:"status_code"`
	Attempt          int     `json:"attempt"`
	PrincipalID      string  `json:"principal_id"`
	GrantID          *string `json:"grant_id,omitempty"`
	GrantName        *string `json:"grant_name,omitempty"`
	TokenID          string  `json:"token_id"`
	ParentTokenID    *string `json:"parent_token_id,omitempty"`
	BucketID         *string `json:"bucket_id,omitempty"`
	BucketName       *string `json:"bucket_name,omitempty"`
	AuthConnectionID *string `json:"auth_connection_id,omitempty"`
	ErrorCode             *string `json:"error_code,omitempty"`
	ErrorMessage          *string `json:"error_message,omitempty"`
	ErrorRetryable        bool    `json:"error_retryable,omitempty"`
	ActionRequiredType    *string `json:"action_required_type,omitempty"`
	ActionRequiredReason  *string `json:"action_required_reason,omitempty"`
	ActionRequiredService *string `json:"action_required_service,omitempty"`
	HasInput              bool    `json:"has_input"`
	HasOutput        bool    `json:"has_output"`
	CreatedAt        string  `json:"created_at"`
	CompletedAt      *string `json:"completed_at,omitempty"`
	LatencyMS        *int    `json:"latency_ms,omitempty"`
}

// ExecutionLogPayload holds the raw request input, response output, selector, and pagination JSON
// for one execution, revealed only to actors holding execution.payload.read.
type ExecutionLogPayload struct {
	ExecutionID    string  `json:"execution_id"`
	InputJSON      *string `json:"input_json,omitempty"`
	OutputJSON     *string `json:"output_json,omitempty"`
	SelectorJSON   *string `json:"selector_json,omitempty"`
	PaginationJSON *string `json:"pagination_json,omitempty"`
}

// GetExecutionLog fetches metadata and attribution for one execution_id via Engine GraphQL (`audit.read`).
func (c *Client) GetExecutionLog(executionID string) (*ExecutionLog, error) {
	trimmed := strings.TrimSpace(executionID)
	// Fail fast before issuing a GraphQL query when the caller passed a blank ID.
	if trimmed == "" {
		return nil, fmt.Errorf("execution ID is required")
	}
	query := `query GetExecutionLog($executionId: ID!) {
		executionLog(execution_id: $executionId) {
			execution_id
			operation
			kind
			version
			transport
			service_id
			service_slug
			status
			status_code
			attempt
			principal_id
			grant_id
			grant_name
			token_id
			parent_token_id
			bucket_id
			bucket_name
			auth_connection_id
			error_code
			error_message
			error_retryable
			action_required_type
			action_required_reason
			action_required_service
			has_input
			has_output
			created_at
			completed_at
			latency_ms
		}
	}`
	var response struct {
		ExecutionLog *ExecutionLog `json:"executionLog"`
	}
	if err := c.EngineGraphQL(query, map[string]any{"executionId": trimmed}, &response); err != nil {
		return nil, err
	}
	return response.ExecutionLog, nil
}

// GetExecutionLogPayload fetches raw input/output payload JSON for one execution_id via Engine GraphQL
// (`audit.read` + `execution.payload.read`).
func (c *Client) GetExecutionLogPayload(executionID string) (*ExecutionLogPayload, error) {
	trimmed := strings.TrimSpace(executionID)
	// Fail fast before issuing a GraphQL query when the caller passed a blank ID.
	if trimmed == "" {
		return nil, fmt.Errorf("execution ID is required")
	}
	query := `query GetExecutionLogPayload($executionId: ID!) {
		executionLogPayload(execution_id: $executionId) {
			execution_id
			input_json
			output_json
			selector_json
			pagination_json
		}
	}`
	var response struct {
		ExecutionLogPayload *ExecutionLogPayload `json:"executionLogPayload"`
	}
	if err := c.EngineGraphQL(query, map[string]any{"executionId": trimmed}, &response); err != nil {
		return nil, err
	}
	return response.ExecutionLogPayload, nil
}
