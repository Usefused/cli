package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// AgentRequest uses saved management credentials only on the finite Engine agent-control namespace.
func (c *Client) AgentRequest(method, path string, body any) (json.RawMessage, error) {
	// Namespace checks prevent a local plan from forwarding control credentials to a supplied URL.
	if path != "/agents" && !strings.HasPrefix(path, "/agents/") {
		return nil, errors.New("invalid agent management path")
	}
	raw, err := json.Marshal(body)
	// Invalid configuration cannot become a partial or fallback management request.
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequest(method, c.BaseURL+path, bytes.NewReader(raw))
	// Credential attachment occurs only after a valid Engine-local request exists.
	if err != nil {
		return nil, err
	}
	request.Header.Set("x-api-key", c.APIKey)
	request.Header.Set("Content-Type", "application/json")
	isolated := *c
	client := *c.HTTP
	client.CheckRedirect = rejectAgentManagementRedirect
	isolated.HTTP = &client
	response, err := isolated.doRequest(request)
	// Mutations are not replayed automatically after transport uncertainty.
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	// Preserve structured conflict and authorization errors for CLI callers and CI.
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, newHTTPError(response.StatusCode, readBoundedHTTPErrorBody(response.Body))
	}
	result, err := io.ReadAll(io.LimitReader(response.Body, 4<<20+1))
	// Truncated or invalid responses must not be printed as successful registrations.
	if err != nil || len(result) > 4<<20 || !json.Valid(result) {
		return nil, errors.New("invalid agent management response")
	}
	return json.RawMessage(result), nil
}

// rejectAgentManagementRedirect keeps workspace credentials on the explicitly configured Engine origin.
func rejectAgentManagementRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}
