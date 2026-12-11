package cmd

import (
	"encoding/json"
	cliapi "github.com/Usefused/cli/internal/api"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// TestAgentPlanRoundTrip proves a reviewed file can be applied after reloading without losing concurrency protection.
func TestAgentPlanRoundTrip(t *testing.T) {
	var written map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The selected Engine receives management authority, never the card's upstream origin.
		require.Equal(t, "management-fixture", r.Header.Get("x-api-key"))
		w.Header().Set("Content-Type", "application/json")
		// Planning reads the current revision without making registration changes.
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"revision":7}`))
			return
		}
		require.Equal(t, http.MethodPut, r.Method)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&written))
		_, _ = w.Write([]byte(`{"revision":8}`))
	}))
	defer server.Close()
	client := cliapi.NewClient(server.URL, "management-fixture")
	request := map[string]any{"card": json.RawMessage(`{ "version":"1.0", "name": "Billing", "extensionNumber": 9007199254740993 }`)}
	plan, err := createAgentPlan(client, "11111111-1111-4111-8111-111111111111", request)
	require.NoError(t, err)
	raw, err := json.MarshalIndent(plan, "", "  ")
	require.NoError(t, err)
	reloaded, err := decodeAgentReceipt(raw)
	require.NoError(t, err)
	_, err = applyAgentPlan(client, reloaded)
	require.NoError(t, err)
	require.EqualValues(t, 7, written["expected_revision"])
	reloaded.Request["owner"] = "changed-after-review"
	_, err = applyAgentPlan(client, reloaded)
	require.Error(t, err)
}

// TestAgentCommandsUseSharedConfigFlags keeps registration intent in files instead of growing a parallel flag vocabulary.
func TestAgentCommandsUseSharedConfigFlags(t *testing.T) {
	for _, action := range []string{"register", "update", "plan", "apply"} {
		command, _, err := RootCmd.Find([]string{"agent", action})
		require.NoError(t, err)
		require.Same(t, RootCmd.PersistentFlags().Lookup("file"), command.InheritedFlags().Lookup("file"))
		for _, name := range []string{"name", "owner", "environment", "card", "config", "dry-run", "out", "accept-binding-change"} {
			require.Nil(t, command.LocalNonPersistentFlags().Lookup(name))
		}
	}
	plan, _, err := RootCmd.Find([]string{"agent", "plan"})
	require.NoError(t, err)
	require.NotNil(t, plan.Flags().Lookup("receipt-out"))
	require.NotNil(t, plan.Flags().Lookup("json"))
	apply, _, err := RootCmd.Find([]string{"agent", "apply"})
	require.NoError(t, err)
	require.NotNil(t, apply.Flags().Lookup("receipt"))
}

// TestAgentCardSources proves relative config paths and source redirects cannot change the uploaded document silently.
func TestAgentCardSources(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "card.json"), []byte(`{"name":"billing"}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "agent.yaml"), []byte("kind: agent\nname: billing\nenvironment: production\ncard_file: card.json\nrequires_agents:\n  - agent: payroll\n    environment: production\n"), 0600))
	request, err := buildAgentRequest(filepath.Join(root, "agent.yaml"))
	require.NoError(t, err)
	require.Equal(t, "billing", request["name"])
	require.NotContains(t, request, "source_url")
	// A redirecting publisher cannot change the reviewed source URL or receive saved Engine credentials.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Fetching publisher metadata must never reuse the CLI's management credential.
		require.Empty(t, r.Header.Get("x-api-key"))
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer server.Close()
	_, err = loadAgentCard(server.URL)
	require.ErrorContains(t, err, "302")
}
