package cmd

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
)

// TestWorkspaceServiceVersionAddLatest verifies `service version add <slug> latest` resolves latest eagerly into fused/services/<slug>.ts.
func TestWorkspaceServiceVersionAddLatest(t *testing.T) {
	dir := t.TempDir()
	servicePath := writeSprintConfig(t, dir, "fused/services/plunk.ts", `
import { service } from "@fused/services";

export default service("plunk", {
  serviceId: "svc-plunk",
  version: "1.0.0",
});
`)

	var sawLatestQuery bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Serve Registry latest-version lookup for plunk.
		switch r.URL.Path {
		case "/graphql":
			body := decodeTestGraphQLBody(t, r)
			if strings.Contains(body.Query, "GetServiceLatestVersion") {
				sawLatestQuery = true
				if body.Variables["id"] != "plunk" {
					t.Fatalf("expected id variable plunk, got %v", body.Variables["id"])
				}
				_, _ = w.Write([]byte(`{"data":{"service":{"service_versions":[{"name":"1.1.0"}]}}}`))
				return
			}
			t.Fatalf("unexpected graphql query: %s", body.Query)
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, dir, server.URL, []string{"service", "version", "add", "plunk", "latest", "-f", servicePath})

	// Latest lookup must execute eagerly so "latest" is never persisted in TypeScript config.
	if !sawLatestQuery {
		t.Fatal("expected GetServiceLatestVersion request")
	}
	if !strings.Contains(out, "Resolved 'latest' to version 1.1.0 for service plunk") {
		t.Fatalf("expected resolution output, got %q", out)
	}
	if !strings.Contains(out, "Added version 1.1.0 to service plunk") {
		t.Fatalf("expected added version output, got %q", out)
	}

	// Verify rendered fused/services/plunk.ts parses cleanly and contains both 1.0.0 and 1.1.0.
	data, err := os.ReadFile(servicePath)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := configfile.Parse(data, filepath.Base(servicePath))
	if err != nil {
		t.Fatalf("Parse updated TS module: %v\n%s", err, data)
	}
	versions := parsed.Workspace.Services["plunk"].Versions
	if len(versions) != 2 || versions[0].Version != "1.0.0" || versions[1].Version != "1.1.0" {
		t.Fatalf("expected versions [1.0.0, 1.1.0], got %+v\n%s", versions, data)
	}
}
