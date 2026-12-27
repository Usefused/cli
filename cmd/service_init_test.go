package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
)

// runServiceInitForTest executes `service init` with args in the current directory and returns output and error.
func runServiceInitForTest(t *testing.T, args ...string) (string, error) {
	t.Helper()
	command := newServiceInitCommand()
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&out)
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), err
}

// TestServiceInitScaffoldsMultiSurfaceModuleThatSyncAccepts verifies the scaffolder writes a module whose
// defineServiceSource declaration passes sync's static extraction (primary + attachment) and is never overwritten.
func TestServiceInitScaffoldsMultiSurfaceModuleThatSyncAccepts(t *testing.T) {
	t.Chdir(t.TempDir())
	writeSprintConfig(t, ".", "fused/specs/acme-billing.yaml", "openapi: 3.1.0\n")
	writeSprintConfig(t, ".", "fused/specs/acme-billing-agent.json", "{}")
	out, err := runServiceInitForTest(t, "acme-billing", "--openapi", "fused/specs/acme-billing.yaml", "--a2a", "fused/specs/acme-billing-agent.json", "--auth", "oauth2")
	if err != nil {
		t.Fatalf("service init: %v\n%s", err, out)
	}
	modulePath := filepath.Join("fused", "services", "acme-billing.ts")
	body, err := os.ReadFile(modulePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`from: { openapi: "../specs/acme-billing.yaml", a2a: "../specs/acme-billing-agent.json" }`,
		`name: "acme_billing_oauth"`,
		`useService("acme-billing", { auth: { type: "oauth2", name: "acme_billing_oauth" } })`,
		`export function useAcmeBilling()`,
		`export default service("acme-billing-managed", { version: "1.0.0" }, () => useAcmeBilling());`,
	} {
		// Each fragment pins one piece of the documented module shape.
		if !strings.Contains(string(body), want) {
			t.Fatalf("generated module missing %q:\n%s", want, body)
		}
	}
	// The generated declaration must round-trip through the same static extraction sync uses.
	sources, refs, _, err := configfile.ExtractAndValidateProjectDeclarations([]configfile.ProjectSourceFile{{Path: "fused/services/acme-billing.ts", Content: string(body)}})
	if err != nil {
		t.Fatalf("generated module rejected by sync extraction: %v", err)
	}
	wantAttach := []configfile.ServiceSourceSurface{{Kind: "a2a", Location: "../specs/acme-billing-agent.json"}}
	if len(sources) != 1 || sources[0].FromKind != "openapi" || !reflect.DeepEqual(sources[0].Attach, wantAttach) || !sources[0].HasAuth {
		t.Fatalf("unexpected extracted sources: %+v", sources)
	}
	if len(refs) != 1 || refs[0].Ref != "acme-billing" {
		t.Fatalf("unexpected useService refs: %+v", refs)
	}
	// Re-running must skip rather than overwrite authored edits.
	if err := os.WriteFile(modulePath, []byte("// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = runServiceInitForTest(t, "acme-billing", "--openapi", "fused/specs/acme-billing.yaml")
	if err != nil || !strings.Contains(out, "Skipped existing") {
		t.Fatalf("rerun out=%q err=%v, want skip", out, err)
	}
	if edited, _ := os.ReadFile(modulePath); string(edited) != "// edited\n" {
		t.Fatalf("service init overwrote an existing module: %q", edited)
	}
}

// TestServiceInitRejectsAmbiguousSurfacesAndEscapingPaths verifies flag validation mirrors defineServiceSource rules
// and that placeholder/missing-spec cases still scaffold with a visible warning.
func TestServiceInitRejectsAmbiguousSurfacesAndEscapingPaths(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		args    []string
		wantErr string
	}{
		{[]string{"x", "--openapi", "a.yaml", "--graphql", "b.graphql"}, "at most one endpoint contract"},
		{[]string{"x", "--a2a", "a.json", "--mcp", "https://mcp.example"}, "require an endpoint contract"},
		{[]string{"x", "--openapi", "../outside.yaml"}, "escapes the project root"},
		{[]string{"x", "--openapi", "/abs/spec.yaml"}, "relative to the project root"},
		{[]string{"x", "--auth", "kerberos"}, "--auth must be"},
		{[]string{"!!!"}, "valid service name"},
	} {
		// Every invalid combination fails before any file is written.
		if _, err := runServiceInitForTest(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("service init %v err = %v, want %q", tc.args, err, tc.wantErr)
		}
	}
	if _, err := os.Stat(filepath.Join("fused", "services", "x.ts")); !os.IsNotExist(err) {
		t.Fatalf("invalid invocations must not create files (stat err=%v)", err)
	}
	// No contract flags: scaffold an OpenAPI placeholder and warn; a standalone A2A card is also valid.
	out, err := runServiceInitForTest(t, "billing")
	if err != nil || !strings.Contains(out, "no contract flag given") {
		t.Fatalf("placeholder scaffold out=%q err=%v", out, err)
	}
	out, err = runServiceInitForTest(t, "agent-only", "--a2a", "fused/specs/agent.json")
	if err != nil || !strings.Contains(out, "does not exist yet") {
		t.Fatalf("standalone a2a scaffold out=%q err=%v", out, err)
	}
	body, _ := os.ReadFile(filepath.Join("fused", "services", "agent-only.ts"))
	if !strings.Contains(string(body), `from: { a2a: "../specs/agent.json" }`) {
		t.Fatalf("standalone a2a module has unexpected from:\n%s", body)
	}
}
