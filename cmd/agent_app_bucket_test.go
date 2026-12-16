package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/stretchr/testify/require"
)

// TestAgentAppPlanBuckets exercises the YAML parser and the actual plan transport for both consumer adapters.
func TestAgentAppPlanBuckets(t *testing.T) {
	// Equivalent SDK and MCP selections must produce the same bucket requirements on the wire.
	for kind, fields := range map[string]string{"sdk": "language: typescript", "mcp": "description: Contact Support"} {
		// Each adapter keeps the same independent agent and provider credential scopes.
		t.Run(kind, func(t *testing.T) {
			doc := fmt.Sprintf("apiVersion: fused/v1\nkind: %s\nname: helpdesk\nversion: 1.0.0\n%s\nagents:\n  support:\n    agent: support\n    environment: development\n", kind, fields)
			cfg, err := configfile.Parse([]byte(doc), "app.yaml")
			require.NoError(t, err)
			sent := make(chan map[string]any, 2)
			// Capture the exact wire config without provisioning an app or granting agent access.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Config map[string]any `json:"config"`
				}
				// Decode failures must not pass as an intentional omission of bucket metadata.
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				sent <- body.Config
				_ = json.NewEncoder(w).Encode(map[string]any{"plan_id": "test", "config_key": cfg.ConfigKey, "source_hash": cfg.SourceHash})
			}))
			defer server.Close()
			client := api.NewClient(server.URL, "test")
			_, err = planOneConfig(client, cfg, server.URL, "")
			require.NoError(t, err)
			require.Len(t, sent, 1)
			agentOnly := <-sent
			require.Contains(t, agentOnly, "agents")
			require.NotContains(t, agentOnly, "bucket")
			// Adding even one operation activates the same requirement as a service-only plan.
			app := readinessAppConfig(cfg)
			app.Services = map[string]configfile.AppService{"crm": {Version: "v1", Operations: []string{"findCustomer"}}}
			_, err = planOneConfig(client, cfg, server.URL, "")
			require.ErrorContains(t, err, "requires a bucket")
			require.Empty(t, sent)
			// The same mixed plan can reach the Engine after its bucket is supplied.
			app.Bucket = "crm-service"
			_, err = planOneConfig(client, cfg, server.URL, "")
			require.NoError(t, err)
			require.Len(t, sent, 1)
			require.Equal(t, "crm-service", (<-sent)["bucket"])
		})
	}
}
