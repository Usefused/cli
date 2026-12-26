package api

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

// OperationGrantImpact reports one deployed app entry operation authorized under a grant.
type OperationGrantImpact struct {
	AppID              string `json:"app_id"`
	AppFamilyID        string `json:"app_family_id"`
	CanonicalName      string `json:"canonical_name"`
	DisplayName        string `json:"display_name"`
	Kind               string `json:"kind"`
	Version            string `json:"version"`
	Status             string `json:"status"`
	Promoted           bool   `json:"promoted"`
	EntryID            string `json:"entry_id"`
	OperationID        string `json:"operation_id"`
	ServiceID          string `json:"service_id"`
	StableOperationKey string `json:"stable_operation_key"`
	ApprovalRevision   int64  `json:"approval_revision"`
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

// ListOperationGrants queries Engine for operation grants matching optional principal/service filters.
func (c *Client) ListOperationGrants(filter OperationGrantListFilter) ([]OperationGrant, error) {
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
	variables := map[string]interface{}{
		"stableOperationKey": filter.StableOperationKey,
		"includeRevoked":     filter.IncludeRevoked,
	}
	// Pass optional ID filters only when populated so GraphQL leaves them null instead of empty strings.
	if filter.TeamID != "" {
		variables["teamId"] = filter.TeamID
	}
	if filter.SubjectID != "" {
		variables["subjectId"] = filter.SubjectID
	}
	if filter.ServiceID != "" {
		variables["serviceId"] = filter.ServiceID
	}
	var response struct {
		OperationGrants []OperationGrant `json:"operationGrants"`
	}
	err := c.EngineGraphQL(query, variables, &response)
	return response.OperationGrants, err
}

// PreviewOperationGrantImpact queries deployed app versions approved under the specified grant.
func (c *Client) PreviewOperationGrantImpact(grantID string) ([]OperationGrantImpact, error) {
	query := `
		query OperationGrantImpact($grantId: ID!) {
			operationGrantImpact(grant_id: $grantId) {
				app_id app_family_id canonical_name display_name kind version status
				promoted entry_id operation_id service_id stable_operation_key approval_revision
			}
		}
	`
	var response struct {
		Impact []OperationGrantImpact `json:"operationGrantImpact"`
	}
	err := c.EngineGraphQL(query, map[string]interface{}{"grantId": grantID}, &response)
	return response.Impact, err
}

// GrantOperationAccess creates or returns an existing active operation grant idempotently.
func (c *Client) GrantOperationAccess(input GrantOperationAccessInput) (*OperationGrantMutationPayload, error) {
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
	err := c.EngineGraphQL(query, map[string]interface{}{"input": input}, &response)
	return &response.Payload, err
}

// RevokeOperationAccess revokes an operation grant idempotently by grant ID.
func (c *Client) RevokeOperationAccess(grantID string) (*OperationGrantMutationPayload, error) {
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
	err := c.EngineGraphQL(query, map[string]interface{}{"grantId": grantID}, &response)
	return &response.Payload, err
}
