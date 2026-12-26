package api

import (
	"fmt"
	"strings"
)

// ProjectServiceContractRef identifies a service dependency requested during fused-cli sync.
type ProjectServiceContractRef struct {
	Ref     string `json:"ref"`
	Version string `json:"version,omitempty"`
}

// ProjectAppContractRef identifies a promoted Unified App dependency requested during fused-cli sync.
type ProjectAppContractRef struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Team    string `json:"team,omitempty"`
}

// SyncOperationContract describes one callable operation emitted into generated TypeScript declarations and call maps.
type SyncOperationContract struct {
	OperationID        string `json:"operation_id"`
	StableOperationKey string `json:"stable_operation_key,omitempty"`
	Description        string `json:"description,omitempty"`
	InputType          string `json:"input_type,omitempty"`
	OutputType         string `json:"output_type,omitempty"`
}

// SyncEventContract describes one inbound webhook event contract for a synced service version.
type SyncEventContract struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	PayloadType string `json:"payload_type,omitempty"`
}

// SyncServiceContract holds the resolved, visible, activated contract for one service version.
type SyncServiceContract struct {
	ServiceID        string                  `json:"service_id"`
	Slug             string                  `json:"slug"`
	Name             string                  `json:"name"`
	Version          string                  `json:"version"`
	ServiceVersionID string                  `json:"service_version_id,omitempty"`
	PublishedDefault bool                    `json:"published_default,omitempty"`
	Operations       []SyncOperationContract `json:"operations"`
	Events           []SyncEventContract     `json:"events,omitempty"`
}

// SyncAppExportContract describes a public-only export of a promoted app version.
type SyncAppExportContract struct {
	ExportPath  string `json:"export_path"`
	Description string `json:"description,omitempty"`
	InputType   string `json:"input_type,omitempty"`
	OutputType  string `json:"output_type,omitempty"`
}

// SyncAppContract holds the public-export-only contract of a visible promoted app version.
type SyncAppContract struct {
	AppFamilyID string                  `json:"app_family_id"`
	AppID       string                  `json:"app_id"`
	Name        string                  `json:"name"`
	Version     string                  `json:"version"`
	Team        string                  `json:"team,omitempty"`
	Exports     []SyncAppExportContract `json:"exports"`
}

// ResolveProjectServiceContracts fetches visible activated service versions (including published defaults) from Engine.
func (c *Client) ResolveProjectServiceContracts(refs []ProjectServiceContractRef) ([]SyncServiceContract, error) {
	// Skip the network call when the project declares no service dependencies.
	if len(refs) == 0 {
		return nil, nil
	}
	const query = `
		query ProjectServiceContracts($refs: [ProjectServiceContractInput!]!) {
			projectServiceContracts(refs: $refs) {
				service_id
				slug
				name
				version
				service_version_id
				published_default
				operations {
					operation_id
					stable_operation_key
					description
					input_type
					output_type
				}
				events {
					name
					description
					payload_type
				}
			}
		}
	`
	var resp struct {
		Contracts []SyncServiceContract `json:"projectServiceContracts"`
	}
	if err := c.EngineGraphQL(query, map[string]any{"refs": refs}, &resp); err != nil {
		return nil, fmt.Errorf("resolve project service contracts: %w", err)
	}
	for i := range resp.Contracts {
		// Reject incomplete server records before they can corrupt lockfiles or generated maps.
		if strings.TrimSpace(resp.Contracts[i].Slug) == "" || strings.TrimSpace(resp.Contracts[i].Version) == "" {
			return nil, fmt.Errorf("engine returned incomplete service contract record at index %d", i)
		}
	}
	return resp.Contracts, nil
}

// ResolveProjectAppContracts fetches public-export-only contracts for visible promoted app versions from Engine.
func (c *Client) ResolveProjectAppContracts(refs []ProjectAppContractRef) ([]SyncAppContract, error) {
	// Skip the network call when the project declares no useApp(...) dependencies.
	if len(refs) == 0 {
		return nil, nil
	}
	const query = `
		query ProjectAppContracts($refs: [ProjectAppContractInput!]!) {
			projectAppContracts(refs: $refs) {
				app_family_id
				app_id
				name
				version
				team
				exports {
					export_path
					description
					input_type
					output_type
				}
			}
		}
	`
	var resp struct {
		Contracts []SyncAppContract `json:"projectAppContracts"`
	}
	if err := c.EngineGraphQL(query, map[string]any{"refs": refs}, &resp); err != nil {
		return nil, fmt.Errorf("resolve project app contracts: %w", err)
	}
	for i := range resp.Contracts {
		// Reject incomplete app identities before they can be written into contracts.lock.json.
		if strings.TrimSpace(resp.Contracts[i].Name) == "" || strings.TrimSpace(resp.Contracts[i].Version) == "" {
			return nil, fmt.Errorf("engine returned incomplete app contract record at index %d", i)
		}
	}
	return resp.Contracts, nil
}
