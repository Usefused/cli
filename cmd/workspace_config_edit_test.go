package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	cliapi "github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// TestWorkspaceConfigEditPathDefaultsToServicesDir verifies standalone edits default to fused/services.
func TestWorkspaceConfigEditPathDefaultsToServicesDir(t *testing.T) {
	// Blank input must resolve to the canonical TypeScript services folder.
	if got := workspaceConfigEditPath(""); got != filepath.Join("fused", "services") {
		t.Fatalf("default workspace edit path = %q", got)
	}
	// Explicit configuration paths remain authoritative over default discovery.
	if got := workspaceConfigEditPath("fused/services/custom.ts"); got != "fused/services/custom.ts" {
		t.Fatalf("explicit workspace edit path = %q", got)
	}
}

// TestWorkspaceConfigEditRejectsYAMLTargets verifies YAML -f targets fail closed across all edit operations.
func TestWorkspaceConfigEditRejectsYAMLTargets(t *testing.T) {
	yamlPath := filepath.Join(t.TempDir(), "workspace.yaml")
	// Adding a service onto a YAML target must fail closed.
	if err := addWorkspaceServices(yamlPath, []workspaceServiceConfigAddition{{serviceName: "gmail", version: "v1"}}); err == nil || !strings.Contains(err.Error(), configfile.YAMLNotSupportedMessage) {
		t.Fatalf("addWorkspaceServices(yaml) = %v", err)
	}
	// Removing a service from a YAML target must fail closed.
	if err := removeWorkspaceService(yamlPath, "gmail"); err == nil || !strings.Contains(err.Error(), configfile.YAMLNotSupportedMessage) {
		t.Fatalf("removeWorkspaceService(yaml) = %v", err)
	}
	// Adding a version onto a YAML target must fail closed.
	if err := addWorkspaceVersion(yamlPath, "gmail", "v2"); err == nil || !strings.Contains(err.Error(), configfile.YAMLNotSupportedMessage) {
		t.Fatalf("addWorkspaceVersion(yaml) = %v", err)
	}
	// Removing a version from a YAML target must fail closed.
	if err := removeWorkspaceVersion(yamlPath, "gmail", "v1"); err == nil || !strings.Contains(err.Error(), configfile.YAMLNotSupportedMessage) {
		t.Fatalf("removeWorkspaceVersion(yaml) = %v", err)
	}
	// Deprecating a service inside a YAML target must fail closed.
	if err := addWorkspaceDeprecation(yamlPath, "gmail", "v1", "2026-10-01", "sunset"); err == nil || !strings.Contains(err.Error(), configfile.YAMLNotSupportedMessage) {
		t.Fatalf("addWorkspaceDeprecation(yaml) = %v", err)
	}
}

// TestWorkspaceServiceMatchesReferenceAcceptsSlug verifies force removal uses the same identifier shown by workspace list.
func TestWorkspaceServiceMatchesReferenceAcceptsSlug(t *testing.T) {
	service := cliapi.WorkspaceService{ServiceName: "Gmail API", ServiceSlug: "gmail"}
	// Exact case-insensitive slug match must succeed.
	if !workspaceServiceMatchesReference(service, " GMAIL ") {
		t.Fatal("expected Registry slug to identify the enabled workspace service")
	}
	// Unrelated text must not become an accidental destructive match.
	if workspaceServiceMatchesReference(service, "google") {
		t.Fatal("unexpected partial service match")
	}
}

// TestRemoveWorkspaceFinalVersionDropsService verifies removing a service's sole version deletes its TypeScript module cleanly.
func TestRemoveWorkspaceFinalVersionDropsService(t *testing.T) {
	path := writeSprintConfig(t, t.TempDir(), "fused/services/gmail.ts", `
import { service } from "@fused/services";

export default service("gmail", {
  version: "v1",
});
`)
	// Removing the final version must delete the service module cleanly.
	if err := removeWorkspaceVersion(path, "gmail", "v1"); err != nil {
		t.Fatal(err)
	}
	// File absence represents whole-service removal without leaving an invalid versionless declaration.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected final-version removal to delete %s, stat err = %v", path, err)
	}
}

// TestRemoveWorkspaceUnknownVersionPreservesFile rejects typos without silently changing local intent.
func TestRemoveWorkspaceUnknownVersionPreservesFile(t *testing.T) {
	path := writeSprintConfig(t, t.TempDir(), "fused/services/gmail.ts", `
import { service } from "@fused/services";

export default service("gmail", {
  version: "v1",
});
`)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Unknown version removal must fail closed.
	if err := removeWorkspaceVersion(path, "gmail", "v2"); err == nil {
		t.Fatal("expected unknown version removal to fail")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Failure must be non-destructive so the user can correct the version and retry.
	if string(after) != string(before) {
		t.Fatalf("unknown version removal changed file:\n%s", after)
	}
}
