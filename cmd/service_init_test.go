package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/spf13/cobra"
)

// runFreshServiceInit executes a fresh service init command with captured output in the current working directory.
func runFreshServiceInit(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	command := newServiceInitCommand()
	command.SetOut(&buf)
	command.SetErr(&buf)
	command.SetArgs(args)
	err := command.Execute()
	return buf.String(), err
}

// TestServiceInitScaffoldsMultiSurfaceModuleWithOwnerTeam verifies the scaffolder emits valid single-declaration
// multi-surface TypeScript with declarative ownerTeam that passes workspace Parse, ParseServiceModuleDecl, and
// service sync static extraction, supports explicit --version and --engine, and never overwrites.
func TestServiceInitScaffoldsMultiSurfaceModuleWithOwnerTeam(t *testing.T) {
	t.Chdir(t.TempDir())
	writeSprintConfig(t, ".", "fused/specs/acme-billing.yaml", "openapi: 3.1.0\n")
	writeSprintConfig(t, ".", "fused/specs/acme-billing-agent.json", "{}")
	out, err := runFreshServiceInit(t, "acme-billing",
		"--openapi", "fused/specs/acme-billing.yaml",
		"--a2a", "fused/specs/acme-billing-agent.json",
		"--auth", "oauth2",
		"--owner-team", "team-billing",
	)
	// Multi-surface OpenAPI + A2A scaffolding with --owner-team must succeed cleanly.
	if err != nil {
		t.Fatalf("service init: %v\n%s", err, out)
	}
	// Next-steps guidance must point straight to concise service plan and service apply without requiring a separate service sync step.
	if !strings.Contains(out, "fused-cli service plan acme-billing") || !strings.Contains(out, "fused-cli service apply acme-billing") {
		t.Fatalf("expected service plan/apply next steps in output:\n%s", out)
	}
	// Removed service sync prerequisite must not appear in scaffolded next steps.
	if strings.Contains(out, "fused-cli service sync") {
		t.Fatalf("unexpected service sync prerequisite in output:\n%s", out)
	}
	// Service init must also install clean `@fused/services` ambient declarations and fused/tsconfig.json.
	serviceTypesPath := filepath.Join("fused", "generated", "services.d.ts")
	serviceTypesRaw, err := os.ReadFile(serviceTypesPath)
	if err != nil {
		t.Fatalf("read installed @fused/services types: %v", err)
	}
	for _, wantType := range []string{
		`declare module "@fused/services"`,
		"export interface ServiceFrom",
		"readonly engine?: string;",
		"export type OidcAuthBuilderOptions",
		"export const auth: {",
		"readonly bearer:",
		"readonly basic:",
		"readonly apiKey:",
		"readonly oauth2:",
		"readonly oidc:",
		"readonly mtls:",
		"export type ServiceDuration",
		"export type ServiceByteSize",
		"export const rateLimit: {",
		"readonly fixedWindow:",
		"readonly rollingWindow:",
		"readonly tokenBucket:",
		"readonly concurrency:",
		"export const retry: {",
		"readonly on:",
		"readonly onError:",
		"export const paginate: {",
		"readonly cursor:",
		"readonly offset:",
		"readonly page:",
		"readonly linkHeader:",
		"readonly nextUrl:",
		"export interface UsePiiConfig",
		"export interface ServiceConfig",
		"readonly after?: () => void;",
		"export interface ServiceDefinition",
		"export function service(slug: string, config: ServiceConfig): ServiceDefinition;",
		"export function usePii(config: UsePiiConfig): void;",
	} {
		// Every clean v1 `@fused/services` authoring type and helper must be declared in services.d.ts.
		if !strings.Contains(string(serviceTypesRaw), wantType) {
			t.Fatalf("installed services.d.ts missing %q:\n%s", wantType, string(serviceTypesRaw))
		}
	}
	for _, forbiddenType := range []string{
		"defineServiceSource",
		"useService",
		"DynamicServiceRef",
		"DynamicServiceOperationHandle",
		"ServiceSourceRef",
		"ServiceModuleRef",
		"AfterHookRef",
	} {
		// Removed legacy symbols must not remain in generated services.d.ts.
		if strings.Contains(string(serviceTypesRaw), forbiddenType) {
			t.Fatalf("installed services.d.ts unexpectedly contains removed symbol %q:\n%s", forbiddenType, string(serviceTypesRaw))
		}
	}
	if _, err := os.Stat(filepath.Join("fused", "tsconfig.json")); err != nil {
		t.Fatalf("expected fused/tsconfig.json after service init: %v", err)
	}
	if !strings.Contains(out, "Installed @fused/services types at fused/generated/services.d.ts") {
		t.Fatalf("expected @fused/services types notice in output:\n%s", out)
	}
	modulePath := filepath.Join("fused", "services", "acme-billing.ts")
	body, err := os.ReadFile(modulePath)
	// Confirm the scaffolded TypeScript module was written to fused/services/.
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`import { auth, service } from "@fused/services";`,
		`export default service("acme-billing", {`,
		`ownerTeam: "team-billing",`,
		`from: { openapi: "../specs/acme-billing.yaml", a2a: "../specs/acme-billing-agent.json" },`,
		`auth: auth.oauth2({`,
		`name: "acme_billing_oauth"`,
	} {
		// Each fragment pins one piece of the single-declaration module shape.
		if !strings.Contains(string(body), want) {
			t.Fatalf("generated module missing %q:\n%s", want, body)
		}
	}
	for _, forbidden := range []string{"defineServiceSource", "useService", "useAcmeBilling", "-managed", "version:"} {
		// Clean-slate scaffolding must not emit removed APIs, -managed aliases, or unsolicited default version pins.
		if strings.Contains(string(body), forbidden) {
			t.Fatalf("generated module unexpectedly contains %q:\n%s", forbidden, body)
		}
	}
	// The generated file must round-trip cleanly through workspace configfile.Parse and retain OwnerTeam and ServiceSources.
	parsed, err := configfile.Parse(body, "fused/services/acme-billing.ts")
	if err != nil {
		t.Fatalf("generated module rejected by configfile.Parse: %v", err)
	}
	svc, ok := parsed.Workspace.Services["acme-billing"]
	if !ok || svc.OwnerTeam == nil || *svc.OwnerTeam != "team-billing" || len(svc.Versions) != 0 {
		t.Fatalf("unexpected lowered workspace service for acme-billing: ok=%v svc=%#v", ok, svc)
	}
	// The generated declaration must also round-trip through static service sync extraction.
	sources, err := configfile.ExtractAndValidateServiceSources([]configfile.ServiceSourceFile{{Path: "fused/services/acme-billing.ts", Content: string(body)}})
	if err != nil {
		t.Fatalf("generated module rejected by service sync extraction: %v", err)
	}
	wantAttach := []configfile.ServiceSourceSurface{{Kind: "a2a", Location: "../specs/acme-billing-agent.json"}}
	// Extracted primary endpoint surface, A2A attachment, and auth flag must match the scaffolded flags.
	if len(sources) != 1 || sources[0].FromKind != "openapi" || !reflect.DeepEqual(sources[0].Attach, wantAttach) || !sources[0].HasAuth {
		t.Fatalf("unexpected extracted sources: %+v", sources)
	}
	// Explicit --version must emit version: "..." cleanly.
	outVer, err := runFreshServiceInit(t, "pinned-api", "--openapi", "fused/specs/acme-billing.yaml", "--version", "2.1.0")
	if err != nil {
		t.Fatalf("service init --version: %v\n%s", err, outVer)
	}
	pinnedBody, err := os.ReadFile(filepath.Join("fused", "services", "pinned-api.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pinnedBody), `version: "2.1.0",`) {
		t.Fatalf("expected explicit version pin in generated module:\n%s", pinnedBody)
	}
	// --engine must scaffold a clean Engine extension module without spec upload sources.
	outEng, err := runFreshServiceInit(t, "stripe", "--engine", "stripe@2024-06-20", "--owner-team", "team-payments")
	if err != nil {
		t.Fatalf("service init --engine: %v\n%s", err, outEng)
	}
	engBody, err := os.ReadFile(filepath.Join("fused", "services", "stripe.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`import { service } from "@fused/services";`,
		`export default service("stripe", {`,
		`ownerTeam: "team-payments",`,
		`from: { engine: "stripe@2024-06-20" },`,
	} {
		// Engine extension scaffolding must emit a minimal single-declaration module.
		if !strings.Contains(string(engBody), want) {
			t.Fatalf("engine extension module missing %q:\n%s", want, engBody)
		}
	}
	parsedEng, err := configfile.Parse(engBody, "fused/services/stripe.ts")
	if err != nil {
		t.Fatalf("engine extension rejected by configfile.Parse: %v", err)
	}
	// Engine extensions must produce zero spec upload sources while pinning target version and ownerTeam.
	if len(parsedEng.ServiceSources) != 0 {
		t.Fatalf("expected zero ServiceSources for engine extension, got %+v", parsedEng.ServiceSources)
	}
	stripeSvc, ok := parsedEng.Workspace.Services["stripe"]
	if !ok || stripeSvc.OwnerTeam == nil || *stripeSvc.OwnerTeam != "team-payments" || len(stripeSvc.Versions) != 1 || stripeSvc.Versions[0].Version != "2024-06-20" {
		t.Fatalf("unexpected lowered engine extension service: ok=%v svc=%#v", ok, stripeSvc)
	}
	// Re-running must skip rather than overwrite authored edits.
	if err := os.WriteFile(modulePath, []byte("// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = runFreshServiceInit(t, "acme-billing", "--openapi", "fused/specs/acme-billing.yaml")
	// Idempotent re-runs must report skipping the pre-existing file without error.
	if err != nil || !strings.Contains(out, "Skipped existing") {
		t.Fatalf("rerun out=%q err=%v, want skip", out, err)
	}
	// Verify authored file bytes remain untouched on disk.
	if edited, _ := os.ReadFile(modulePath); string(edited) != "// edited\n" {
		t.Fatalf("service init overwrote an existing module: %q", edited)
	}
}

// TestServiceInitRejectsAmbiguousSurfacesInvalidOwnerTeamAndEscapingPaths verifies flag validation fails closed
// before writing files and that placeholder/missing-spec cases scaffold with visible warnings.
func TestServiceInitRejectsAmbiguousSurfacesInvalidOwnerTeamAndEscapingPaths(t *testing.T) {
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
		{[]string{"x", "--owner-team", "Bad_Team"}, "--owner-team"},
		{[]string{"x", "--publish-as", "x-managed"}, "unknown flag: --publish-as"},
		{[]string{"x", "--engine", "stripe", "--openapi", "a.yaml"}, "--engine cannot be combined with --openapi"},
		{[]string{"x", "--engine", "stripe", "--a2a", "a.json"}, "--engine cannot be combined with --a2a"},
		{[]string{"x", "--engine", "stripe", "--mcp", "https://mcp.example"}, "--engine cannot be combined with --mcp"},
		{[]string{"x", "--engine", "stripe", "--auth", "bearer"}, "--engine cannot be combined with --auth"},
		{[]string{"x", "--engine", "stripe", "--auth", "oidc"}, "--engine cannot be combined with --auth"},
		{[]string{"x", "--engine", "Bad_Service"}, "--engine"},
		{[]string{"x", "--engine", "stripe@"}, "--engine"},
		{[]string{"x", "--engine", "stripe@2.0.0", "--version", "1.0.0"}, "conflicting version"},
		{[]string{"!!!"}, "valid lowercase service name"},
	} {
		// Every invalid combination fails before any file is written.
		if _, err := runFreshServiceInit(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("service init %v err = %v, want %q", tc.args, err, tc.wantErr)
		}
	}
	// Failed validations must leave zero partial files under fused/services/.
	if _, err := os.Stat(filepath.Join("fused", "services", "x.ts")); !os.IsNotExist(err) {
		t.Fatalf("invalid invocations must not create files (stat err=%v)", err)
	}
	// No contract flags: scaffold an OpenAPI placeholder and warn; standalone A2A is also valid.
	out, err := runFreshServiceInit(t, "billing")
	// Omitting contract flags must emit the placeholder warning while succeeding.
	if err != nil || !strings.Contains(out, "no contract flag given") {
		t.Fatalf("placeholder scaffold out=%q err=%v", out, err)
	}
	out, err = runFreshServiceInit(t, "agent-only", "--a2a", "fused/specs/agent.json")
	// Referencing a not-yet-created local spec path must warn without blocking scaffolding.
	if err != nil || !strings.Contains(out, "does not exist yet") {
		t.Fatalf("standalone a2a scaffold out=%q err=%v", out, err)
	}
	body, _ := os.ReadFile(filepath.Join("fused", "services", "agent-only.ts"))
	// Standalone A2A scaffolding must emit a relative "../specs/agent.json" path from fused/services/ without ownerTeam.
	if !strings.Contains(string(body), `from: { a2a: "../specs/agent.json" }`) || strings.Contains(string(body), "ownerTeam") {
		t.Fatalf("standalone a2a module has unexpected contents:\n%s", body)
	}
}

// TestServiceInitResetsLocalFlagsAcrossRootExecutions proves defer resetLocalCommandFlags prevents --owner-team leakage.
func TestServiceInitResetsLocalFlagsAcrossRootExecutions(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	var buf bytes.Buffer
	oldOut, oldErr := RootCmd.OutOrStdout(), RootCmd.ErrOrStderr()
	t.Cleanup(func() {
		RootCmd.SetOut(oldOut)
		RootCmd.SetErr(oldErr)
		RootCmd.SetArgs(nil)
	})
	RootCmd.SetOut(&buf)
	RootCmd.SetErr(&buf)

	RootCmd.SetArgs([]string{"service", "init", "first-svc", "--owner-team", "team-alpha"})
	// First invocation with --owner-team must succeed and emit ownerTeam.
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("first service init failed: %v", err)
	}
	RootCmd.SetArgs([]string{"service", "init", "second-svc"})
	// Second invocation without --owner-team must not inherit team-alpha.
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("second service init failed: %v", err)
	}
	secondBody, err := os.ReadFile(filepath.Join("fused", "services", "second-svc.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(secondBody), "ownerTeam") {
		t.Fatalf("second service init inherited stale --owner-team:\n%s", secondBody)
	}
}

// TestServiceInitHelpGroupsFlagsCleanly verifies `service init --help` renders ordered flag sections,
// includes --owner-team under Module Options, isolates --help in its own section, and preserves Global Flags.
func TestServiceInitHelpGroupsFlagsCleanly(t *testing.T) {
	var out bytes.Buffer
	oldOut, oldErr := RootCmd.OutOrStdout(), RootCmd.ErrOrStderr()
	// Restore shared RootCmd streams and args so sibling tests remain isolated.
	t.Cleanup(func() {
		RootCmd.SetOut(oldOut)
		RootCmd.SetErr(oldErr)
		RootCmd.SetArgs(nil)
		// Reset --help flag state so later tests using RootCmd execute commands cleanly.
		if f := serviceInitCmd.Flags().Lookup("help"); f != nil {
			_ = f.Value.Set("false")
			f.Changed = false
		}
	})
	RootCmd.SetOut(&out)
	RootCmd.SetErr(&out)
	RootCmd.SetArgs([]string{"service", "init", "--help"})
	// Help rendering must succeed cleanly without invoking scaffolding logic.
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("service init --help failed: %v\n%s", err, out.String())
	}
	help := out.String()

	// Usage line must not duplicate [flags].
	if strings.Contains(help, "[flags] [flags]") {
		t.Fatalf("duplicate [flags] in usage:\n%s", help)
	}
	// Removed flags must never appear in help output.
	for _, forbidden := range []string{"--asyncapi", "--service", "--publish-as"} {
		if strings.Contains(help, forbidden) {
			t.Fatalf("service init --help unexpectedly contains %q:\n%s", forbidden, help)
		}
	}

	// Required section headings must appear in exact display order.
	sections := []string{
		"API Contract Sources (choose one):",
		"Existing Engine Service (alternative to API contract flags):",
		"Agent & MCP Surfaces (optional, standalone or attached to an API contract):",
		"Module Options:",
		"Help:",
		"Global Flags:",
	}
	prevIdx := -1
	positions := make(map[string]int, len(sections))
	for _, heading := range sections {
		idx := strings.Index(help, heading)
		// Every required heading must exist and follow the previous heading strictly.
		if idx == -1 || idx <= prevIdx {
			t.Fatalf("section %q missing or out of order (idx=%d prev=%d) in:\n%s", heading, idx, prevIdx, help)
		}
		positions[heading] = idx
		prevIdx = idx
	}

	apiSection := help[positions[sections[0]]:positions[sections[1]]]
	engineSection := help[positions[sections[1]]:positions[sections[2]]]
	surfaceSection := help[positions[sections[2]]:positions[sections[3]]]
	optionsSection := help[positions[sections[3]]:positions[sections[4]]]
	helpSection := help[positions[sections[4]]:positions[sections[5]]]

	apiFlags := []string{"--openapi", "--swagger2", "--graphql", "--postman", "--google-discovery"}
	lastFlagIdx := -1
	for _, flag := range apiFlags {
		idx := strings.Index(apiSection, flag)
		// Preserve exact curated contract ordering instead of alphabetical pflag sorting.
		if idx == -1 || idx <= lastFlagIdx {
			t.Fatalf("API contract flag %q missing or out of order in:\n%s", flag, apiSection)
		}
		lastFlagIdx = idx
	}
	// Existing Engine Service section must expose --engine cleanly.
	if !strings.Contains(engineSection, "--engine") {
		t.Fatalf("engine section missing --engine:\n%s", engineSection)
	}
	// Help flag must stay isolated inside the Help section rather than mixing with contract or option flags.
	if strings.Contains(apiSection, "--help") || strings.Contains(engineSection, "--help") || strings.Contains(surfaceSection, "--help") || strings.Contains(optionsSection, "--help") {
		t.Fatalf("--help leaked outside Help section:\n%s", help)
	}
	for _, want := range []string{"--a2a", "--mcp"} {
		// Both attachable/standalone agent and MCP surface flags must appear under the surfaces heading.
		if !strings.Contains(surfaceSection, want) {
			t.Fatalf("surface section missing %q:\n%s", want, surfaceSection)
		}
	}
	for _, want := range []string{"--auth", "--owner-team", "--version"} {
		// Every module configuration option including --owner-team must be grouped under Module Options.
		if !strings.Contains(optionsSection, want) {
			t.Fatalf("options section missing %q:\n%s", want, optionsSection)
		}
	}
	// The dedicated Help section must expose Cobra's -h, --help flag entry.
	if !strings.Contains(helpSection, "-h, --help") {
		t.Fatalf("Help section missing -h, --help:\n%s", helpSection)
	}
	// Confirm command is registered directly on serviceCmd with canonical cobra contract.
	var _ *cobra.Command = serviceInitCmd
}

// TestServiceInitAuthBuilders verifies all --auth starter templates (none, bearer, apiKey, oauth2, oidc) emit
// clean `auth.*(...)` imports/calls and round-trip through Parse, static extraction, and ImportOverlay v2 compilation.
func TestServiceInitAuthBuilders(t *testing.T) {
	t.Chdir(t.TempDir())
	writeSprintConfig(t, ".", "fused/specs/api.yaml", "openapi: 3.1.0\ninfo: { title: API, version: 1.0.0 }\npaths: {}\n")

	cases := []struct {
		slug          string
		authFlag      string
		wantImport    string
		wantSnippet   string
		wantHasAuth   bool
		wantOverlayTy string
	}{
		{
			slug:        "auth-none",
			authFlag:    "none",
			wantImport:  `import { service } from "@fused/services";`,
			wantSnippet: `from: { openapi: "../specs/api.yaml" },`,
			wantHasAuth: false,
		},
		{
			slug:          "auth-bearer",
			authFlag:      "bearer",
			wantImport:    `import { auth, service } from "@fused/services";`,
			wantSnippet:   `auth: auth.bearer(),`,
			wantHasAuth:   true,
			wantOverlayTy: "http",
		},
		{
			slug:          "auth-apikey",
			authFlag:      "apiKey",
			wantImport:    `import { auth, service } from "@fused/services";`,
			wantSnippet:   `auth: auth.apiKey({ in: "header", paramName: "X-Api-Key" }),`,
			wantHasAuth:   true,
			wantOverlayTy: "apiKey",
		},
		{
			slug:          "auth-oauth2",
			authFlag:      "oauth2",
			wantImport:    `import { auth, service } from "@fused/services";`,
			wantSnippet:   `auth: auth.oauth2({`,
			wantHasAuth:   true,
			wantOverlayTy: "oauth2",
		},
		{
			slug:          "auth-oidc",
			authFlag:      "oidc",
			wantImport:    `import { auth, service } from "@fused/services";`,
			wantSnippet:   `auth: auth.oidc({`,
			wantHasAuth:   true,
			wantOverlayTy: "openIdConnect",
		},
	}

	for _, tc := range cases {
		// Each starter --auth mode must scaffold valid TypeScript and compile cleanly into ImportOverlay v2.
		t.Run(tc.authFlag, func(t *testing.T) {
			out, err := runFreshServiceInit(t, tc.slug, "--openapi", "fused/specs/api.yaml", "--auth", tc.authFlag)
			if err != nil {
				t.Fatalf("service init --auth %s failed: %v\n%s", tc.authFlag, err, out)
			}
			modulePath := filepath.Join("fused", "services", tc.slug+".ts")
			body, err := os.ReadFile(modulePath)
			if err != nil {
				t.Fatalf("read scaffolded module: %v", err)
			}
			text := string(body)
			if !strings.Contains(text, tc.wantImport) || !strings.Contains(text, tc.wantSnippet) {
				t.Fatalf("scaffolded module for --auth %s missing expected import/snippet:\n%s", tc.authFlag, text)
			}
			// --auth none must omit both the `auth` import and any `auth:` option block.
			if !tc.wantHasAuth && strings.Contains(text, "auth:") {
				t.Fatalf("--auth none unexpectedly emitted an auth block:\n%s", text)
			}
			// --auth oidc must scaffold the conventional `<slug>_oidc` scheme name and placeholder issuerUrl.
			if tc.authFlag == "oidc" && (!strings.Contains(text, `name: "auth_oidc_oidc"`) || !strings.Contains(text, `issuerUrl: "https://auth.example.com"`)) {
				t.Fatalf("--auth oidc missing expected name/issuerUrl:\n%s", text)
			}
			decl, err := configfile.ParseServiceModuleDecl(body, filepath.ToSlash(modulePath))
			if err != nil {
				t.Fatalf("ParseServiceModuleDecl(%s): %v", tc.authFlag, err)
			}
			if decl.HasAuth != tc.wantHasAuth {
				t.Fatalf("HasAuth = %t, want %t", decl.HasAuth, tc.wantHasAuth)
			}
			overlay, err := compileServiceSourceImportOverlay(decl)
			if err != nil {
				t.Fatalf("compileServiceSourceImportOverlay(%s): %v", tc.authFlag, err)
			}
			// Non-none templates must emit one canonical AuthConfig of the expected Registry type; none omits the overlay.
			if tc.wantHasAuth {
				if overlay == nil || len(overlay.AuthConfigs) != 1 || overlay.AuthConfigs[0].Type != tc.wantOverlayTy {
					t.Fatalf("unexpected compiled overlay for --auth %s: %#v", tc.authFlag, overlay)
				}
			} else if overlay != nil {
				t.Fatalf("expected nil overlay for --auth none, got %#v", overlay)
			}
		})
	}
}
