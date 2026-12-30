package api

import (
	"context"
	"errors"
	"strings"
)

// OperationGrant represents a durable per-operation authorization row returned by Engine GraphQL.
type OperationGrant struct {
	GrantID            string  `json:"grant_id"`
	AccountID          string  `json:"account_id"`
	TeamID             *string `json:"team_id"`
	SubjectID          *string `json:"subject_id"`
	ServiceID          string  `json:"service_id"`
	StableOperationKey string  `json:"stable_operation_key"`
	ServiceVersionID   *string `json:"service_version_id"`
	CreatedRevision    int64   `json:"created_revision"`
	RevokedRevision    *int64  `json:"revoked_revision"`
	CreatedBySubjectID string  `json:"created_by_subject_id"`
	RevokedBySubjectID *string `json:"revoked_by_subject_id"`
	CreatedAt          string  `json:"created_at"`
	RevokedAt          *string `json:"revoked_at"`
}

// OperationGrantImpact reports one impacted Execution Grant or deployed Capability App entry authorized under a grant.
type OperationGrantImpact struct {
	TargetKind         string  `json:"target_kind"`
	TargetID           string  `json:"target_id"`
	ExecutionGrantID   *string `json:"execution_grant_id"`
	AppID              *string `json:"app_id"`
	AppFamilyID        *string `json:"app_family_id"`
	CanonicalName      string  `json:"canonical_name"`
	DisplayName        string  `json:"display_name"`
	Kind               string  `json:"kind"`
	Version            string  `json:"version"`
	Status             string  `json:"status"`
	Promoted           bool    `json:"promoted"`
	EntryID            string  `json:"entry_id"`
	OperationID        string  `json:"operation_id"`
	ServiceID          string  `json:"service_id"`
	StableOperationKey string  `json:"stable_operation_key"`
}

// GrantOperationAccessInput describes the target principal and operation tuple for grantOperationAccess.
type GrantOperationAccessInput struct {
	TeamID             string `json:"team_id,omitempty"`
	SubjectID          string `json:"subject_id,omitempty"`
	ServiceID          string `json:"service_id"`
	StableOperationKey string `json:"stable_operation_key"`
	ServiceVersionID   string `json:"service_version_id,omitempty"`
}

// OperationGrantListFilter narrows operationGrants GraphQL queries.
type OperationGrantListFilter struct {
	TeamID             string
	SubjectID          string
	ServiceID          string
	StableOperationKey string
	IncludeRevoked     bool
}

// OperationGrantMutationPayload wraps grant or revoke results with revision and idempotency flags.
type OperationGrantMutationPayload struct {
	Grant                 OperationGrant `json:"grant"`
	AuthorizationRevision int64          `json:"authorization_revision"`
	Changed               bool           `json:"changed"`
}

const operationGrantFields = `
	grant_id account_id team_id subject_id service_id stable_operation_key
	service_version_id created_revision revoked_revision created_by_subject_id
	revoked_by_subject_id created_at revoked_at
`

// ListOperationGrants queries Engine /engine/graphql for operation grants matching optional principal/service filters.
func (c *Client) ListOperationGrants(ctx context.Context, filter OperationGrantListFilter) ([]OperationGrant, error) {
	query := `
		query OperationGrants($teamId: ID, $subjectId: ID, $serviceId: ID, $stableOperationKey: String, $includeRevoked: Boolean) {
			operationGrants(
				team_id: $teamId,
				subject_id: $subjectId,
				service_id: $serviceId,
				stable_operation_key: $stableOperationKey,
				include_revoked: $includeRevoked
			) { ` + operationGrantFields + ` }
		}
	`
	variables := map[string]any{
		"stableOperationKey": strings.TrimSpace(filter.StableOperationKey),
		"includeRevoked":     filter.IncludeRevoked,
	}
	// Pass optional ID filters only when populated so GraphQL receives null instead of empty strings.
	if teamID := strings.TrimSpace(filter.TeamID); teamID != "" {
		variables["teamId"] = teamID
	}
	// Pass optional subject ID filter only when explicitly supplied.
	if subjectID := strings.TrimSpace(filter.SubjectID); subjectID != "" {
		variables["subjectId"] = subjectID
	}
	// Pass optional service ID/slug filter only when explicitly supplied.
	if serviceID := strings.TrimSpace(filter.ServiceID); serviceID != "" {
		variables["serviceId"] = serviceID
	}
	var response struct {
		OperationGrants []OperationGrant `json:"operationGrants"`
	}
	// Route through the redirect-blocked, credential-scrubbed Engine GraphQL control helper.
	if err := c.doEngineGraphQLControlRequest(ctx, query, variables, &response, "list operation grants"); err != nil {
		return nil, err
	}
	return response.OperationGrants, nil
}

// PreviewOperationGrantImpact queries Engine /engine/graphql for active Execution Grants and deployed Capability App versions impacted by grantID.
func (c *Client) PreviewOperationGrantImpact(ctx context.Context, grantID string) ([]OperationGrantImpact, error) {
	trimmedID := strings.TrimSpace(grantID)
	// Reject blank grant identifiers locally before issuing a GraphQL impact query.
	if trimmedID == "" {
		return nil, errors.New("grant ID is required")
	}
	query := `
		query OperationGrantImpact($grantId: ID!) {
			operationGrantImpact(grant_id: $grantId) {
				target_kind target_id execution_grant_id app_id app_family_id
				canonical_name display_name kind version status promoted
				entry_id operation_id service_id stable_operation_key
			}
		}
	`
	var response struct {
		Impact []OperationGrantImpact `json:"operationGrantImpact"`
	}
	// Route through the redirect-blocked, credential-scrubbed Engine GraphQL control helper.
	if err := c.doEngineGraphQLControlRequest(ctx, query, map[string]any{"grantId": trimmedID}, &response, "preview operation grant impact"); err != nil {
		return nil, err
	}
	return response.Impact, nil
}

// GrantOperationAccess creates or returns an existing active operation grant idempotently via /engine/graphql.
func (c *Client) GrantOperationAccess(ctx context.Context, input GrantOperationAccessInput) (*OperationGrantMutationPayload, error) {
	normalized := GrantOperationAccessInput{
		TeamID:             strings.TrimSpace(input.TeamID),
		SubjectID:          strings.TrimSpace(input.SubjectID),
		ServiceID:          strings.TrimSpace(input.ServiceID),
		StableOperationKey: strings.TrimSpace(input.StableOperationKey),
		ServiceVersionID:   strings.TrimSpace(input.ServiceVersionID),
	}
	// Require concrete principal, service, and operation identifiers before mutating Engine access policy.
	if (normalized.TeamID == "") == (normalized.SubjectID == "") || normalized.ServiceID == "" || normalized.StableOperationKey == "" {
		return nil, errors.New("grant operation access requires exactly one team or subject, a service, and a stable operation key")
	}
	query := `
		mutation GrantOperationAccess($input: GrantOperationAccessInput!) {
			grantOperationAccess(input: $input) {
				grant { ` + operationGrantFields + ` }
				authorization_revision changed
			}
		}
	`
	var response struct {
		Payload OperationGrantMutationPayload `json:"grantOperationAccess"`
	}
	// Route through the redirect-blocked, credential-scrubbed Engine GraphQL control helper.
	if err := c.doEngineGraphQLControlRequest(ctx, query, map[string]any{"input": normalized}, &response, "grant operation access"); err != nil {
		return nil, err
	}
	return &response.Payload, nil
}

// RevokeOperationAccess revokes an operation grant idempotently by grant ID via /engine/graphql.
func (c *Client) RevokeOperationAccess(ctx context.Context, grantID string) (*OperationGrantMutationPayload, error) {
	trimmedID := strings.TrimSpace(grantID)
	// Reject blank grant identifiers locally before issuing a revocation mutation.
	if trimmedID == "" {
		return nil, errors.New("grant ID is required")
	}
	query := `
		mutation RevokeOperationAccess($grantId: ID!) {
			revokeOperationAccess(grant_id: $grantId) {
				grant { ` + operationGrantFields + ` }
				authorization_revision changed
			}
		}
	`
	var response struct {
		Payload OperationGrantMutationPayload `json:"revokeOperationAccess"`
	}
	// Route through the redirect-blocked, credential-scrubbed Engine GraphQL control helper.
	if err := c.doEngineGraphQLControlRequest(ctx, query, map[string]any{"grantId": trimmedID}, &response, "revoke operation access"); err != nil {
		return nil, err
	}
	return &response.Payload, nil
}
