package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
)

// TestAppInitCreatesBucketFreeTSCapabilityApp verifies `fused-cli app init <app-name>` writes pure TypeScript at fused/apps/<name>.ts.
func TestAppInitCreatesBucketFreeTSCapabilityApp(t *testing.T) {
	dir := t.TempDir()
	oldwd, err := os.Getwd()
	// Capture working directory so Cleanup always restores caller state.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Switch into the temp project so default fused/apps/<name>.ts resolves locally.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	out := executeAppInitForTest(t, "", "billing-ops", "--version", "1.2.0", "--description", `Reconcile "open" invoices`)
	target := filepath.Join(dir, "fused", "apps", "billing-ops.ts")
	parsed, err := configfile.ParseFile(target)
	// Generated TypeScript source must satisfy the strict Capability App parser.
	if err != nil {
		t.Fatalf("parse generated Capability App: %v", err)
	}
	// Omitting --owner-team emits strictly `{ version }` on app(...) and places --description on useFunction.
	// Bind `{ fused: _fused }` without `void fused;` so Engine's strict AST compiler accepts the scaffold unmodified.
	if parsed.Kind != configfile.KindUnifiedApp ||
		parsed.UnifiedApp.Name != "billing-ops" ||
		parsed.UnifiedApp.Version != "1.2.0" ||
		parsed.UnifiedApp.OwnerTeam != "" ||
		parsed.UnifiedApp.Description != "" ||
		parsed.UnifiedApp.Bucket != "" ||
		strings.Contains(parsed.UnifiedApp.Source, "ownerTeam") ||
		strings.Contains(parsed.UnifiedApp.Source, "void fused") ||
		!strings.Contains(parsed.UnifiedApp.Source, `export default app("billing-ops", { version: "1.2.0" }, () => {`) ||
		!strings.Contains(parsed.UnifiedApp.Source, `description: "Reconcile \"open\" invoices"`) ||
		!strings.Contains(parsed.UnifiedApp.Source, `async execute(_input, { fused: _fused }) {`) ||
		!strings.Contains(parsed.UnifiedApp.Source, `//   const result = await fused.call("service-name:operationName", { /* input */ });`) ||
		!strings.Contains(parsed.UnifiedApp.Source, `// Find operations interactively:  fused-cli service operation find`) ||
		!strings.Contains(parsed.UnifiedApp.Source, `// Sync IDE autocomplete types:    fused-cli app sync billing-ops`) {
		t.Fatalf("unexpected Capability App manifest: %#v", parsed.UnifiedApp)
	}
	// Human next steps must direct operators to concise app plan/apply and grant initialization for the app function only.
	if !strings.Contains(out, "fused-cli app plan billing-ops") || !strings.Contains(out, "fused-cli app apply billing-ops") || !strings.Contains(out, "fused-cli grant init") || !strings.Contains(out, "--allow billing-ops:run") {
		t.Fatalf("unexpected app init output:\n%s", out)
	}
	// Default layout must install local `@fused/unified-app` ambient types and create fused/tsconfig.json.
	typesPath := filepath.Join(dir, "fused", "generated", "unified-app.d.ts")
	typesRaw, err := os.ReadFile(typesPath)
	if err != nil {
		t.Fatalf("read installed @fused/unified-app types: %v", err)
	}
	// Ambient declarations must expose app, useFunction, and usePii under `@fused/unified-app`.
	if !strings.Contains(string(typesRaw), `declare module "@fused/unified-app"`) ||
		!strings.Contains(string(typesRaw), "export function app<") ||
		!strings.Contains(string(typesRaw), "export function useFunction<") ||
		!strings.Contains(string(typesRaw), "export function usePii<") {
		t.Fatalf("unexpected unified-app.d.ts content:\n%s", string(typesRaw))
	}
	tsconfigPath := filepath.Join(dir, "fused", "tsconfig.json")
	tsconfigRaw, err := os.ReadFile(tsconfigPath)
	// Default fused/ layout must materialize fused/tsconfig.json linking apps and generated declarations.
	if err != nil {
		t.Fatalf("read created fused/tsconfig.json: %v", err)
	}
	if !strings.Contains(string(tsconfigRaw), `"./generated/**/*.d.ts"`) || !strings.Contains(string(tsconfigRaw), `"./apps/**/*.ts"`) {
		t.Fatalf("unexpected fused/tsconfig.json content:\n%s", string(tsconfigRaw))
	}
	// Human output must report installed types and fused/tsconfig.json creation.
	if !strings.Contains(out, "Installed @fused/unified-app types") || !strings.Contains(out, "tsconfig.json") {
		t.Fatalf("expected type installation summary in output:\n%s", out)
	}
}

// TestAppInitEmitsOwnerTeamAndResetsFlagsAcrossRuns verifies `--owner-team` round-trips cleanly and never bleeds into a later run.
func TestAppInitEmitsOwnerTeamAndResetsFlagsAcrossRuns(t *testing.T) {
	dir := t.TempDir()
	firstPath := filepath.Join(dir, "team-app.ts")
	secondPath := filepath.Join(dir, "personal-app.ts")

	// First run via RootCmd sets --owner-team, --version, and --description.
	executeAppInitViaRootForTest(t, firstPath, "team-app", "--version", "2.1.0", "--owner-team", "team-billing", "--description", "Team owned flow")
	firstParsed, err := configfile.ParseFile(firstPath)
	// Generated team-owned app must parse cleanly with exact ownerTeam metadata.
	if err != nil {
		t.Fatalf("parse team-owned Capability App: %v", err)
	}
	if firstParsed.UnifiedApp.Name != "team-app" ||
		firstParsed.UnifiedApp.Version != "2.1.0" ||
		firstParsed.UnifiedApp.OwnerTeam != "team-billing" ||
		!strings.Contains(firstParsed.UnifiedApp.Source, `export default app("team-app", { version: "2.1.0", ownerTeam: "team-billing" }, () => {`) {
		t.Fatalf("unexpected team-owned Capability App: %#v", firstParsed.UnifiedApp)
	}

	// Second run via RootCmd omits optional flags to prove defer resetLocalCommandFlags cleared prior state.
	executeAppInitViaRootForTest(t, secondPath, "personal-app")
	secondParsed, err := configfile.ParseFile(secondPath)
	// Generated personal app must revert to version 1.0.0 with no residual ownerTeam or description.
	if err != nil {
		t.Fatalf("parse personal Capability App: %v", err)
	}
	if secondParsed.UnifiedApp.Name != "personal-app" ||
		secondParsed.UnifiedApp.Version != "1.0.0" ||
		secondParsed.UnifiedApp.OwnerTeam != "" ||
		strings.Contains(secondParsed.UnifiedApp.Source, "ownerTeam") ||
		strings.Contains(secondParsed.UnifiedApp.Source, "Team owned flow") {
		t.Fatalf("prior flags leaked into second app init run: %#v", secondParsed.UnifiedApp)
	}
}

// TestAppInitJSONEmitsStructuredScaffoldResult verifies `--json` emits a machine-readable receipt without human prose.
func TestAppInitJSONEmitsStructuredScaffoldResult(t *testing.T) {
	path := filepath.Join(t.TempDir(), "support-ops.ts")
	out := executeAppInitForTest(t, path, "support-ops", "--json")

	var result scaffoldResult
	// JSON output must decode cleanly into the shared scaffold receipt contract.
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("decode app init JSON %q: %v", out, err)
	}
	// Receipt must reflect exact created status, kind, destination path, and sibling types path.
	wantTypesPath := filepath.Join(filepath.Dir(path), "unified-app.d.ts")
	if result.Action != "created" || result.Kind != configfile.KindUnifiedApp || result.Path != path || result.TypesPath != wantTypesPath || !result.Changed {
		t.Fatalf("unexpected app init JSON result: %+v", result)
	}
	// Sibling declaration file must exist strictly inside the target directory.
	if _, err := os.Stat(wantTypesPath); err != nil {
		t.Fatalf("expected installed unified-app.d.ts at %s: %v", wantTypesPath, err)
	}
}

// TestAppInitRefusesToOverwriteExistingFile guarantees create-only safety when a target TypeScript file already exists.
func TestAppInitRefusesToOverwriteExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.ts")
	original := []byte("existing source bytes\n")
	// Seed a pre-existing file to verify create-only protection.
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}

	err := executeAppInitForTestWithError(t, path, "existing")
	// Existing targets must fail explicitly before modifying disk.
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected collision error, got %v", err)
	}
	after, readErr := os.ReadFile(path)
	// Original bytes must remain untouched after collision rejection.
	if readErr != nil || !bytes.Equal(after, original) {
		t.Fatalf("existing file changed: readErr=%v after=%q", readErr, after)
	}
}

// TestAppInitRejectsInvalidInputsAndRetiredFlags ensures invalid slugs, bad semver, invalid owner teams, non-.ts targets, and legacy flags fail locally.
func TestAppInitRejectsInvalidInputsAndRetiredFlags(t *testing.T) {
	overlongTeam := strings.Repeat("a", 64)
	tests := []struct {
		name   string
		target string
		args   []string
		want   string
	}{
		{name: "blank app name", target: "out.ts", args: []string{"   "}, want: "invalid app name"},
		{name: "uppercase app name", target: "out.ts", args: []string{"BillingOps"}, want: "invalid app name"},
		{name: "underscore app name", target: "out.ts", args: []string{"billing_ops"}, want: "invalid app name"},
		{name: "trailing hyphen app name", target: "out.ts", args: []string{"billing-"}, want: "invalid app name"},
		{name: "blank version", target: "out.ts", args: []string{"billing-ops", "--version", "  "}, want: "invalid --version"},
		{name: "non-semver version", target: "out.ts", args: []string{"billing-ops", "--version", "latest"}, want: "invalid --version"},
		{name: "explicit blank owner-team", target: "out.ts", args: []string{"billing-ops", "--owner-team", ""}, want: "invalid --owner-team"},
		{name: "whitespace owner-team", target: "out.ts", args: []string{"billing-ops", "--owner-team", "   "}, want: "invalid --owner-team"},
		{name: "uppercase owner-team", target: "out.ts", args: []string{"billing-ops", "--owner-team", "TeamBilling"}, want: "invalid --owner-team"},
		{name: "underscore owner-team", target: "out.ts", args: []string{"billing-ops", "--owner-team", "team_billing"}, want: "invalid --owner-team"},
		{name: "leading hyphen owner-team", target: "out.ts", args: []string{"billing-ops", "--owner-team", "-team"}, want: "invalid --owner-team"},
		{name: "trailing hyphen owner-team", target: "out.ts", args: []string{"billing-ops", "--owner-team", "team-"}, want: "invalid --owner-team"},
		{name: "double hyphen owner-team", target: "out.ts", args: []string{"billing-ops", "--owner-team", "team--billing"}, want: "invalid --owner-team"},
		{name: "overlong owner-team", target: "out.ts", args: []string{"billing-ops", "--owner-team", overlongTeam}, want: "invalid --owner-team"},
		{name: "yaml target rejected", target: "out.yaml", args: []string{"billing-ops"}, want: "must use a .ts file extension"},
		{name: "declaration target rejected", target: "out.d.ts", args: []string{"billing-ops"}, want: "must use a .ts file extension"},
		{name: "retired sdk flag", target: "out.ts", args: []string{"billing-ops", "--sdk"}, want: "unknown flag: --sdk"},
		{name: "retired mcp flag", target: "out.ts", args: []string{"billing-ops", "--mcp"}, want: "unknown flag: --mcp"},
		{name: "retired webhook flag", target: "out.ts", args: []string{"billing-ops", "--webhook"}, want: "unknown flag: --webhook"},
	}

	for _, test := range tests {
		// Each invalid argument set must fail before creating any file.
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), test.target)
			err := executeAppInitForTestWithError(t, path, test.args...)
			// Confirm the exact expected validation diagnostic.
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("args=%v err=%v, want substring %q", test.args, err, test.want)
			}
			// No app or support files may be written on validation failure.
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("failed app init created %s: %v", path, statErr)
			}
			typesPath := filepath.Join(filepath.Dir(path), "unified-app.d.ts")
			if _, statErr := os.Stat(typesPath); !os.IsNotExist(statErr) {
				t.Fatalf("failed app init created %s: %v", typesPath, statErr)
			}
		})
	}
}

// TestRootInitCommandIsRejected ensures top-level `fused-cli init` has no compatibility alias after moving to `app init`.
func TestRootInitCommandIsRejected(t *testing.T) {
	message := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", []string{"init", "billing-ops"})
	// Root `init` must fail with Cobra's standard unknown-command error rather than forwarding to `app init`.
	if !strings.Contains(message, "unknown command") {
		t.Fatalf("expected removed top-level init rejection, got %q", message)
	}
}

// TestAppInitUsesECMAScriptSafeQuoting verifies Unicode line separators and quotes in --description produce valid TypeScript.
func TestAppInitUsesECMAScriptSafeQuoting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "safe-quotes.ts")
	desc := "Line 1\n\"quoted\" \u2028\u2029 café"
	executeAppInitForTest(t, path, "safe-quotes", "--description", desc)

	raw, err := os.ReadFile(path)
	// File must exist and be readable on disk.
	if err != nil {
		t.Fatal(err)
	}
	// Raw U+2028/U+2029 characters must be escaped for JS engine safety.
	if strings.Contains(string(raw), "\u2028") || strings.Contains(string(raw), "\u2029") {
		t.Fatalf("unescaped JS line separator remained in output:\n%s", raw)
	}
	parsed, err := configfile.ParseFile(path)
	// Escaped TypeScript output must parse cleanly and retain the ECMAScript-safe description on useFunction.
	if err != nil || !strings.Contains(parsed.UnifiedApp.Source, `description: "Line 1\n\"quoted\" \u2028\u2029 café"`) {
		t.Fatalf("round-trip source=%q err=%v", parsed.UnifiedApp.Source, err)
	}
}

// executeAppInitForTest runs an isolated `app init` command with an optional -f target and fails the test on error.
func executeAppInitForTest(t *testing.T, configPath string, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	oldConfigFile := ConfigFile
	ConfigFile = configPath
	t.Cleanup(func() { ConfigFile = oldConfigFile })

	command := newAppInitCommand()
	command.SetOut(&out)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs(args)
	// Fail immediately if the happy-path app init command returns an error.
	if err := command.Execute(); err != nil {
		t.Fatalf("execute app init %v: %v", args, err)
	}
	return out.String()
}

// executeAppInitViaRootForTest runs `fused-cli app init ...` through the shared RootCmd to test wiring and flag resets.
func executeAppInitViaRootForTest(t *testing.T, configPath string, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	oldConfigFile := ConfigFile
	ConfigFile = ""
	RootCmd.SetOut(&out)
	RootCmd.SetErr(&bytes.Buffer{})
	t.Cleanup(func() {
		ConfigFile = oldConfigFile
		RootCmd.SetOut(nil)
		RootCmd.SetErr(nil)
		RootCmd.SetArgs(nil)
	})
	fullArgs := append([]string{"app", "init"}, args...)
	// Attach explicit -f path when provided by the caller.
	if configPath != "" {
		fullArgs = append(fullArgs, "-f", configPath)
	}
	RootCmd.SetArgs(fullArgs)
	// Fail immediately when the canonical root command invocation returns an error.
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("execute root app init %v: %v", fullArgs, err)
	}
	return out.String()
}

// executeAppInitForTestWithError runs an isolated `app init` command with an optional -f target and returns its error.
func executeAppInitForTestWithError(t *testing.T, configPath string, args ...string) error {
	t.Helper()
	oldConfigFile := ConfigFile
	ConfigFile = configPath
	t.Cleanup(func() { ConfigFile = oldConfigFile })

	command := newAppInitCommand()
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs(args)
	return command.Execute()
}
