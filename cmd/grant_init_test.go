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

// TestGrantInitCreatesStarterTSGrant verifies default `fused-cli grant init <grant-name>` writes fused/grants/<name>.ts cleanly.
func TestGrantInitCreatesStarterTSGrant(t *testing.T) {
	dir := t.TempDir()
	oldwd, err := os.Getwd()
	// Capture working directory so Cleanup always restores caller state.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
	// Switch into the temp project so default fused/grants/<name>.ts resolves locally.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	out := executeGrantInitViaRootForTest(t, "", "billing-worker")
	target := filepath.Join(dir, "fused", "grants", "billing-worker.ts")
	raw, err := os.ReadFile(target)
	// Generated Grant file must exist at the conventional fused/grants path.
	if err != nil {
		t.Fatalf("read generated grant file: %v", err)
	}
	source := string(raw)

	parsed, err := configfile.Parse(raw, target)
	// Generated Grant must satisfy top-level configfile.Parse dispatch.
	if err != nil {
		t.Fatalf("configfile.Parse generated grant: %v", err)
	}
	direct, err := configfile.ParseGrantSource(raw, target)
	// Generated Grant must also satisfy direct ParseGrantSource validation.
	if err != nil {
		t.Fatalf("configfile.ParseGrantSource generated grant: %v", err)
	}
	// Verify starter defaults: bucket="default", starter allow placeholder, allowDeveloperMint=true, optional fields omitted.
	if parsed.Kind != configfile.KindGrant ||
		direct.Kind != configfile.KindGrant ||
		parsed.Grant.Name != "billing-worker" ||
		parsed.Grant.DefaultBucket != "default" ||
		parsed.Grant.OwnerTeam != "" ||
		len(parsed.Grant.Allow) != 1 || parsed.Grant.Allow[0] != defaultGrantInitAllowOp ||
		parsed.Grant.AllowDeveloperMint == nil || !*parsed.Grant.AllowDeveloperMint ||
		parsed.Grant.AllowStaticTokens != nil ||
		parsed.Grant.CanDelegate != nil {
		t.Fatalf("unexpected default GrantConfig: %#v", parsed.Grant)
	}
	// Generated template must document allowDeveloperMint and provide commented starter fields + OIDC trust examples.
	for _, want := range []string{
		`import { grant } from "@fused/runtime";`,
		`// import { grant, trust } from "@fused/runtime";`,
		`// ownerTeam: "team-platform",`,
		`// TODO: replace with real service:operation or app:function names.`,
		`// Set to false on production-only Grants so only OIDC workloads matching ` + "`trust`" + ` below can mint tokens.`,
		`// allowStaticTokens: true,`,
		`// canDelegate: true,`,
		`// rateLimitRpm: 120,`,
		`//   trust.github({`,
		`//   trust.k8s({`,
	} {
		// Each ergonomic starter snippet must be present in the rendered file.
		if !strings.Contains(source, want) {
			t.Errorf("rendered grant source missing %q:\n%s", want, source)
		}
	}
	// Human output must direct users to concise grant plan, grant apply, and grant mint.
	for _, want := range []string{
		"Installed @fused/runtime grant types at",
		"Created",
		"fused-cli grant plan billing-worker",
		"fused-cli grant apply billing-worker",
		"fused-cli grant mint billing-worker",
	} {
		// Verify exact next-step guidance and type installation messages appear in human output.
		if !strings.Contains(out, want) {
			t.Errorf("grant init output missing %q:\n%s", want, out)
		}
	}
	// Default fused/grants/ layout must install non-ambient runtime.d.ts and fused/tsconfig.json with paths fallback.
	runtimeTypesPath := filepath.Join(dir, "fused", "generated", "runtime.d.ts")
	runtimeTypesRaw, err := os.ReadFile(runtimeTypesPath)
	if err != nil {
		t.Fatalf("read installed @fused/runtime grant types: %v", err)
	}
	// Non-ambient ES module must export grant and trust without declaring an ambient module that shadows node_modules.
	if !strings.Contains(string(runtimeTypesRaw), "export function grant<") ||
		!strings.Contains(string(runtimeTypesRaw), "export const trust:") ||
		strings.Contains(string(runtimeTypesRaw), `declare module "@fused/runtime"`) {
		t.Fatalf("unexpected fused/generated/runtime.d.ts content:\n%s", string(runtimeTypesRaw))
	}
	tsconfigRaw, err := os.ReadFile(filepath.Join(dir, "fused", "tsconfig.json"))
	if err != nil {
		t.Fatalf("read fused/tsconfig.json: %v", err)
	}
	// fused/tsconfig.json must configure paths fallback to ./generated/runtime.d.ts after ../node_modules/@fused/runtime.
	if !strings.Contains(string(tsconfigRaw), `"../node_modules/@fused/runtime"`) ||
		!strings.Contains(string(tsconfigRaw), `"./generated/runtime.d.ts"`) {
		t.Fatalf("unexpected fused/tsconfig.json content:\n%s", string(tsconfigRaw))
	}
}

// isGrantScaffoldProseComment reports whether an indented `  // ` line is an explanatory note rather than commented-out code.
func isGrantScaffoldProseComment(line string) bool {
	for _, prefix := range []string{
		"  // Uncomment",
		"  // Lets ",
		"  // Set ",
		"  // Allows ",
		"  // TODO:",
	} {
		// Keep human guidance comments commented when testing uncommented starter properties.
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// TestGrantInitCommentedTrustExampleUncommentsCleanly proves uncommenting all starter options and trust bindings yields a valid Grant config.
func TestGrantInitCommentedTrustExampleUncommentsCleanly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ci-worker.ts")
	executeGrantInitForTest(t, path, "ci-worker", "--allow", "acme-billing:getInvoice")

	raw, err := os.ReadFile(path)
	// Read generated bytes before transforming commented lines.
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	uncommented := make([]string, 0, len(lines))
	for _, line := range lines {
		// Swap the starter `{ grant }` import for `{ grant, trust }` when enabling OIDC trust.
		if line == `import { grant } from "@fused/runtime";` {
			continue
		}
		if line == `// import { grant, trust } from "@fused/runtime";` {
			uncommented = append(uncommented, `import { grant, trust } from "@fused/runtime";`)
			continue
		}
		// Strip the leading `  // ` prefix on commented config/trust lines while keeping prose comments commented.
		if strings.HasPrefix(line, "  // ") && !isGrantScaffoldProseComment(line) {
			uncommented = append(uncommented, "  "+strings.TrimPrefix(line, "  // "))
			continue
		}
		uncommented = append(uncommented, line)
	}
	candidate := []byte(strings.Join(uncommented, "\n"))
	parsed, err := configfile.ParseGrantSource(candidate, path)
	// Uncommenting all starter options and the trust block must parse cleanly with zero duplicate or unknown keys.
	if err != nil {
		t.Fatalf("uncommented starter grant failed to parse: %v\n%s", err, candidate)
	}
	if parsed.Grant.OwnerTeam != "team-platform" ||
		parsed.Grant.AllowStaticTokens == nil || !*parsed.Grant.AllowStaticTokens ||
		parsed.Grant.CanDelegate == nil || !*parsed.Grant.CanDelegate ||
		parsed.Grant.RateLimitRPM == nil || *parsed.Grant.RateLimitRPM != 120 ||
		parsed.Grant.ConcurrencyLimit == nil || *parsed.Grant.ConcurrencyLimit != 10 ||
		len(parsed.Grant.OIDCBindings) != 2 ||
		parsed.Grant.OIDCBindings[0].Name != "ci-deploy" ||
		parsed.Grant.OIDCBindings[1].Name != "workload-pod" {
		t.Fatalf("unexpected uncommented GrantConfig: %#v", parsed.Grant)
	}
}

// TestGrantInitCustomFlagsAndRoundTrip verifies --bucket, --allow, --owner-team, --allow-static-tokens, --allow-developer-mint, and --can-delegate.
func TestGrantInitCustomFlagsAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "checkout-backend.ts")
	executeGrantInitViaRootForTest(t, path,
		"checkout-backend",
		"--bucket", "prod-billing",
		"--allow", "acme-billing:getInvoice,customer-brief:run",
		"--allow", "stripe:listInvoices",
		"--owner-team", "checkout-devs",
		"--allow-static-tokens",
		"--allow-developer-mint=false",
		"--can-delegate",
	)

	raw, err := os.ReadFile(path)
	// Confirm generated file exists and is readable.
	if err != nil {
		t.Fatal(err)
	}
	// Custom --allow must not emit the starter TODO placeholder comment.
	if strings.Contains(string(raw), "TODO: replace") {
		t.Fatalf("explicit --allow should omit placeholder TODO comment:\n%s", raw)
	}
	parsed, err := configfile.Parse(raw, path)
	// Custom Grant must round-trip cleanly through configfile.Parse.
	if err != nil {
		t.Fatalf("parse custom grant: %v", err)
	}
	g := parsed.Grant
	if g.Name != "checkout-backend" ||
		g.DefaultBucket != "prod-billing" ||
		g.OwnerTeam != "checkout-devs" ||
		len(g.Allow) != 3 ||
		g.Allow[0] != "acme-billing:getInvoice" ||
		g.Allow[1] != "customer-brief:run" ||
		g.Allow[2] != "stripe:listInvoices" ||
		g.AllowStaticTokens == nil || !*g.AllowStaticTokens ||
		g.AllowDeveloperMint == nil || *g.AllowDeveloperMint ||
		g.CanDelegate == nil || !*g.CanDelegate {
		t.Fatalf("unexpected custom GrantConfig: %#v", g)
	}

	// Second RootCmd invocation with no optional flags proves defer resetLocalCommandFlags restores every default.
	secondPath := filepath.Join(dir, "clean-default.ts")
	executeGrantInitViaRootForTest(t, secondPath, "clean-default")
	secondParsed, err := configfile.ParseFile(secondPath)
	// Defaults (bucket="default", starter allow, allowDeveloperMint=true, no ownerTeam/static/delegate) must be restored.
	if err != nil {
		t.Fatalf("parse second grant after reset: %v", err)
	}
	g2 := secondParsed.Grant
	if g2.Name != "clean-default" ||
		g2.DefaultBucket != "default" ||
		g2.OwnerTeam != "" ||
		len(g2.Allow) != 1 || g2.Allow[0] != defaultGrantInitAllowOp ||
		g2.AllowStaticTokens != nil ||
		g2.AllowDeveloperMint == nil || !*g2.AllowDeveloperMint ||
		g2.CanDelegate != nil {
		t.Fatalf("prior flags leaked into second grant init run: %#v", g2)
	}
}

// TestGrantInitSupportsUUIDBucket verifies valid non-nil UUID --bucket values route cleanly through Grant parsing.
func TestGrantInitSupportsUUIDBucket(t *testing.T) {
	const bucketUUID = "11111111-1111-4111-8111-111111111111"
	path := filepath.Join(t.TempDir(), "uuid-bucket.ts")
	executeGrantInitForTest(t, path, "uuid-bucket", "--bucket", bucketUUID, "--allow", "acme:ping")

	parsed, err := configfile.ParseFile(path)
	// UUID bucket selectors must parse into DefaultBucketID rather than DefaultBucket.
	if err != nil {
		t.Fatalf("parse UUID-bucket grant: %v", err)
	}
	if parsed.Grant.DefaultBucketID != bucketUUID || parsed.Grant.DefaultBucket != "" {
		t.Fatalf("unexpected bucket fields: id=%q slug=%q", parsed.Grant.DefaultBucketID, parsed.Grant.DefaultBucket)
	}
}

// TestGrantInitJSONEmitsStructuredScaffoldResult verifies `--json` emits machine-readable receipt JSON without prose.
func TestGrantInitJSONEmitsStructuredScaffoldResult(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ops-grant.ts")
	out := executeGrantInitForTest(t, path, "ops-grant", "--json")

	var result scaffoldResult
	// JSON output must decode cleanly into the shared scaffold receipt contract.
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("decode grant init JSON %q: %v", out, err)
	}
	// Receipt must reflect exact created status, grant kind, destination path, and installed ambient fallback types path.
	wantTypesPath := filepath.Join(filepath.Dir(path), "runtime.d.ts")
	if result.Action != "created" || result.Kind != configfile.KindGrant || result.Path != path || result.TypesPath != wantTypesPath || !result.Changed {
		t.Fatalf("unexpected grant init JSON result: %+v", result)
	}
	// Sibling ambient runtime.d.ts must exist inside the custom temp dir when node_modules/@fused/runtime is absent.
	if _, err := os.Stat(wantTypesPath); err != nil {
		t.Fatalf("expected installed sibling runtime.d.ts at %s: %v", wantTypesPath, err)
	}
}

// TestGrantInitRefusesToOverwriteExistingFile guarantees create-only safety when the target file already exists.
func TestGrantInitRefusesToOverwriteExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing-grant.ts")
	original := []byte("existing grant bytes\n")
	// Seed a pre-existing file to verify create-only protection.
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}

	err := executeGrantInitForTestWithError(t, path, "existing-grant")
	// Existing targets must fail explicitly without modifying disk.
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected collision error, got %v", err)
	}
	after, readErr := os.ReadFile(path)
	// Original file content must remain completely untouched.
	if readErr != nil || !bytes.Equal(after, original) {
		t.Fatalf("existing file changed: readErr=%v after=%q", readErr, after)
	}
}

// TestGrantInitRejectsInvalidInputsFailClosed verifies malformed names, buckets, allowlists, team slugs, and target paths fail without creating files.
func TestGrantInitRejectsInvalidInputsFailClosed(t *testing.T) {
	overlongName := strings.Repeat("g", maxGrantInitNameLength+1)
	overlongTeam := strings.Repeat("t", 64)
	tests := []struct {
		name   string
		target string
		args   []string
		want   string
	}{
		{name: "blank grant name", target: "out.ts", args: []string{"   "}, want: "grant-name"},
		{name: "path traversal grant name", target: "out.ts", args: []string{"../escape"}, want: "grant-name"},
		{name: "slash grant name", target: "out.ts", args: []string{"team/grant"}, want: "grant-name"},
		{name: "whitespace grant name", target: "out.ts", args: []string{"bad name"}, want: "grant-name"},
		{name: "overlong grant name", target: "out.ts", args: []string{overlongName}, want: "grant-name cannot exceed"},
		{name: "blank bucket", target: "out.ts", args: []string{"billing", "--bucket", ""}, want: "--bucket cannot be empty"},
		{name: "whitespace bucket", target: "out.ts", args: []string{"billing", "--bucket", "bad bucket"}, want: "--bucket must be a valid"},
		{name: "nil uuid bucket", target: "out.ts", args: []string{"billing", "--bucket", "00000000-0000-0000-0000-000000000000"}, want: "nil UUID"},
		{name: "blank allow", target: "out.ts", args: []string{"billing", "--allow", ""}, want: "--allow"},
		{name: "empty entry in allow", target: "out.ts", args: []string{"billing", "--allow", "svc:op, "}, want: "--allow cannot contain empty values"},
		{name: "blank owner-team", target: "out.ts", args: []string{"billing", "--owner-team", ""}, want: "invalid --owner-team"},
		{name: "uppercase owner-team", target: "out.ts", args: []string{"billing", "--owner-team", "TeamOps"}, want: "invalid --owner-team"},
		{name: "underscore owner-team", target: "out.ts", args: []string{"billing", "--owner-team", "team_ops"}, want: "invalid --owner-team"},
		{name: "overlong owner-team", target: "out.ts", args: []string{"billing", "--owner-team", overlongTeam}, want: "invalid --owner-team"},
		{name: "yaml target rejected", target: "out.yaml", args: []string{"billing"}, want: "must use a .ts file extension"},
		{name: "declaration target rejected", target: "out.d.ts", args: []string{"billing"}, want: "must use a .ts file extension"},
	}

	for _, test := range tests {
		// Each invalid input combination must reject locally before touching disk.
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), test.target)
			err := executeGrantInitForTestWithError(t, path, test.args...)
			// Confirm the exact expected failure message.
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("args=%v err=%v, want substring %q", test.args, err, test.want)
			}
			// No grant or support files may be created on validation failure.
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("failed grant init created %s: %v", path, statErr)
			}
			if _, statErr := os.Stat(filepath.Join(filepath.Dir(path), "runtime.d.ts")); !os.IsNotExist(statErr) {
				t.Fatalf("failed grant init created runtime.d.ts: %v", statErr)
			}
		})
	}
}

// TestGrantInitUsesECMAScriptSafeQuoting verifies quotes and Unicode line separators in --allow serialize safely.
func TestGrantInitUsesECMAScriptSafeQuoting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "safe-grant.ts")
	// Keep Unicode line separators interior so TrimSpace preserves them and pflag StringSlice CSV-decodes the quotes.
	op := "svc:op-\"quoted\"-\u2028\u2029-end"
	csvArg := `"svc:op-""quoted""-` + "\u2028\u2029" + `-end"`
	executeGrantInitForTest(t, path, "safe-grant", "--allow", csvArg)

	raw, err := os.ReadFile(path)
	// File must exist and be readable on disk.
	if err != nil {
		t.Fatal(err)
	}
	// Raw U+2028/U+2029 characters must be escaped as literal unicode escapes for JavaScript parser safety.
	if strings.Contains(string(raw), "\u2028") || strings.Contains(string(raw), "\u2029") || !strings.Contains(string(raw), `\u2028\u2029`) {
		t.Fatalf("expected escaped JS line separators in output:\n%s", raw)
	}
	parsed, err := configfile.ParseGrantSource(raw, path)
	// Round-tripped operation string must equal the exact caller input.
	if err != nil || len(parsed.Grant.Allow) != 1 || parsed.Grant.Allow[0] != op {
		t.Fatalf("round-trip allow=%#v err=%v", parsed.Grant.Allow, err)
	}
}

// executeGrantInitForTest runs an isolated `grant init` command with an optional -f target and fails on error.
func executeGrantInitForTest(t *testing.T, configPath string, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	oldConfigFile := ConfigFile
	ConfigFile = configPath
	t.Cleanup(func() { ConfigFile = oldConfigFile })

	command := newGrantInitCommand()
	command.SetOut(&out)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs(args)
	// Fail immediately if the happy-path grant init command returns an error.
	if err := command.Execute(); err != nil {
		t.Fatalf("execute grant init %v: %v", args, err)
	}
	return out.String()
}

// executeGrantInitViaRootForTest runs `fused-cli grant init ...` through RootCmd to verify wiring and flag resets.
func executeGrantInitViaRootForTest(t *testing.T, configPath string, args ...string) string {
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
	fullArgs := append([]string{"grant", "init"}, args...)
	// Attach explicit -f path when provided by the caller.
	if configPath != "" {
		fullArgs = append(fullArgs, "-f", configPath)
	}
	RootCmd.SetArgs(fullArgs)
	// Fail immediately when the canonical root command invocation returns an error.
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("execute root grant init %v: %v", fullArgs, err)
	}
	return out.String()
}

// executeGrantInitForTestWithError runs an isolated `grant init` command with an optional -f target and returns its error.
func executeGrantInitForTestWithError(t *testing.T, configPath string, args ...string) error {
	t.Helper()
	oldConfigFile := ConfigFile
	ConfigFile = configPath
	t.Cleanup(func() { ConfigFile = oldConfigFile })

	command := newGrantInitCommand()
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs(args)
	return command.Execute()
}
