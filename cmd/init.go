package cmd

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/spf13/cobra"
)

// appInitOptions captures CLI flags for scaffolding a TypeScript Fused App.
type appInitOptions struct {
	version     string
	ownerTeam   string
	description string
}

// appInitCmd is the canonical `fused-cli app init <app-name>` command attached onto appCmd.
var appInitCmd = newAppInitCommand()

// newAppInitCommand creates `fused-cli app init <app-name>` for scaffolding a TypeScript Fused App.
func newAppInitCommand() *cobra.Command {
	opts := &appInitOptions{version: defaultScaffoldVersion}
	command := &cobra.Command{
		Use:   "init <app-name>",
		Short: "Initialize a TypeScript Fused App",
		Long: `Create a Fused App at fused/apps/<app-name>.ts.

Fused Apps define reusable functions (useFunction) that compose your services
via fused.call(...); credentials and caller access are assigned via Execution
Grants. Initialization also installs local TypeScript declarations for
@fused/unified-app (fused/generated/unified-app.d.ts and fused/tsconfig.json
when absent) so editors and tsc resolve @fused/unified-app offline. Pass
--owner-team <team-slug> to emit declarative team ownership in
export default app(...). Deploy with 'fused-cli app plan' and 'fused-cli app apply',
then grant callers access to the app function with 'fused-cli grant init' or
'fused-cli grant create'.`,
		Args: cobra.ExactArgs(1),
		RunE: WithTelemetry("cli.app.init", func(cmd *cobra.Command, args []string) error {
			defer resetLocalCommandFlags(cmd)
			return runCapabilityAppInit(cmd, args[0], opts)
		}),
	}
	command.Flags().StringVar(&opts.version, "version", defaultScaffoldVersion, "Initial SemVer version for the Fused App")
	command.Flags().StringVar(&opts.ownerTeam, "owner-team", "", "Optional owning workspace team slug emitted as ownerTeam in export default app(...)")
	command.Flags().StringVar(&opts.description, "description", "", "Optional summary of what the Fused App does")
	addJSONOutputFlag(command)
	return command
}

// runCapabilityAppInit validates slug/version/team inputs, writes a TypeScript Fused App, and prints next steps.
func runCapabilityAppInit(cmd *cobra.Command, rawName string, opts *appInitOptions) error {
	name := strings.TrimSpace(rawName)
	// Enforce the exact v1 Fused App slug grammar locally before computing output paths.
	if !configfile.ValidCapabilityAppSlug(name) {
		return fmt.Errorf("invalid app name %q: must match ^[a-z](?:[a-z0-9-]{0,62}[a-z0-9])?$", rawName)
	}
	version := strings.TrimSpace(opts.version)
	// Require strict SemVer locally so scaffolded apps always pass plan validation.
	if !configfile.ValidSemVer(version) {
		return fmt.Errorf("invalid --version %q: must be valid SemVer (for example, 1.0.0)", opts.version)
	}
	ownerTeam, err := parseOptionalOwnerTeamSlug(cmd)
	// Reject explicit blank or invalid --owner-team slugs fail-closed before touching disk.
	if err != nil {
		return err
	}
	targetPath, err := scaffoldTargetPath(configfile.KindUnifiedApp, name, ConfigFile)
	// Invalid output path or unsanitizable app name must fail before touching disk.
	if err != nil {
		return err
	}
	// Pure TypeScript scaffolds must write to a .ts source file (never .d.ts or .yaml) so ParseFile routes them cleanly.
	if !configfile.IsCapabilityAppSourcePath(targetPath) {
		return fmt.Errorf("Fused App target %q must use a .ts file extension (not .d.ts)", targetPath)
	}
	// Refuse to overwrite an existing file during create-only initialization.
	if err := ensureInitTargetAbsent(targetPath); err != nil {
		return err
	}
	data, err := renderCapabilityAppScaffold(name, version, ownerTeam, strings.TrimSpace(opts.description), targetPath)
	// Reject rendering or parser validation failures before creating any file.
	if err != nil {
		return err
	}
	validator := func(candidate []byte) error {
		parsed, parseErr := configfile.Parse(candidate, targetPath)
		// Reject any rendered file that fails to parse as a Fused App.
		if parseErr != nil {
			return parseErr
		}
		// Ensure top-level dispatch identifies the generated file strictly as unified_app.
		if parsed.Kind != configfile.KindUnifiedApp {
			return fmt.Errorf("expected %s config in %s, got %s", configfile.KindUnifiedApp, targetPath, parsed.Kind)
		}
		return nil
	}
	// Atomic create-only write guarantees the file is valid and never clobbers a concurrent file.
	if err := atomicCreateFile(targetPath, data, 0o644, validator); err != nil {
		return err
	}
	// Materialize local ambient `@fused/unified-app` types (and fused/tsconfig.json if absent) so IDEs resolve imports immediately.
	support, err := ensureUnifiedAppSupportFiles(targetPath)
	// Surface type installation failures explicitly so operators do not silently land in an untyped workspace.
	if err != nil {
		return err
	}
	result := scaffoldResult{
		Action:       "created",
		Kind:         configfile.KindUnifiedApp,
		Path:         targetPath,
		TypesPath:    support.typesPath,
		TSConfigPath: support.tsconfigPath,
		Changed:      true,
	}
	recordAppliedChange(cmd.Context(), cmd.CommandPath(), "config_file")
	// Emit structured output when requested by automation callers.
	if wantsJSON(cmd) {
		return writeJSON(cmd, result)
	}
	// Print human summary plus exact v1 plan/apply/grant next steps.
	if err := printScaffoldResult(cmd, result); err != nil {
		return err
	}
	// Report materialized `@fused/unified-app` declaration and tsconfig paths cleanly in human output.
	if support.typesWritten {
		fmt.Fprintf(cmd.OutOrStdout(), "Installed @fused/unified-app types at %s.\n", support.typesPath)
	}
	// Confirm fused/tsconfig.json creation only when freshly scaffolded.
	if support.tsconfigCreated {
		fmt.Fprintf(cmd.OutOrStdout(), "Created %s.\n", support.tsconfigPath)
	}
	fmt.Fprintln(cmd.OutOrStdout(), "Next steps:")
	// Remind developers to install zod when node_modules/zod is not yet present for `zod/mini` editor types.
	if !hasLocalZodPackage(targetPath) {
		fmt.Fprintln(cmd.OutOrStdout(), "  npm install -D zod  # required for zod/mini IDE types")
	}
	nextTarget := name
	// Keep custom -f destinations explicit when the caller overrode the conventional fused/apps/ directory.
	if strings.TrimSpace(ConfigFile) != "" {
		nextTarget = shellQuoteWorkspaceServiceArg(targetPath)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "  fused-cli app plan %s\n  fused-cli app apply %s\n  fused-cli grant init <grant-name> --bucket default --allow %s:run\n",
		nextTarget, nextTarget, name)
	return nil
}

// parseOptionalOwnerTeamSlug validates an optional --owner-team slug fail-closed, rejecting explicit blank or malformed values.
func parseOptionalOwnerTeamSlug(cmd *cobra.Command) (string, error) {
	// Omit ownerTeam only when the caller did not supply --owner-team.
	if !cmd.Flags().Changed("owner-team") {
		return "", nil
	}
	raw, err := cmd.Flags().GetString("owner-team")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(raw)
	// Reject explicit empty or whitespace-only --owner-team instead of silently dropping ownership intent.
	if trimmed == "" {
		return "", fmt.Errorf("invalid --owner-team %q: must be a lowercase team slug (for example, team-billing)", raw)
	}
	// Enforce Fused's canonical lowercase team slug grammar locally before creating any file.
	if !configfile.ValidTeamSlug(trimmed) {
		return "", fmt.Errorf("invalid --owner-team %q: must match ^[a-z0-9]+(?:-[a-z0-9]+)*$ (max 63 chars)", raw)
	}
	return trimmed, nil
}

// renderCapabilityAppScaffold renders a valid TypeScript Fused App using ECMAScript-safe string quoting.
func renderCapabilityAppScaffold(name, version, ownerTeam, description, targetPath string) ([]byte, error) {
	nameJS, err := jsStringLiteral(name)
	// Reject string encoding failures before emitting TypeScript.
	if err != nil {
		return nil, err
	}
	versionJS, err := jsStringLiteral(version)
	// Reject string encoding failures before emitting TypeScript.
	if err != nil {
		return nil, err
	}
	descJS, err := jsStringLiteral(starterCapabilityDescription(name, description))
	// Reject string encoding failures before emitting TypeScript.
	if err != nil {
		return nil, err
	}

	appOptions := fmt.Sprintf("{ version: %s }", versionJS)
	// Include optional ownerTeam inside app(...) metadata only when explicitly provided.
	if ownerTeam != "" {
		ownerTeamJS, err := jsStringLiteral(ownerTeam)
		// Reject string encoding failures before emitting TypeScript.
		if err != nil {
			return nil, err
		}
		appOptions = fmt.Sprintf("{ version: %s, ownerTeam: %s }", versionJS, ownerTeamJS)
	}

	// Engine permits `{ version, ownerTeam? }` in app(...); place description strictly on useFunction({ description, ... }).
	// Bind `{ fused: _fused }` without `void fused;` so Engine's strict AST compiler accepts newly initialized Apps verbatim.
	source := fmt.Sprintf(`import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

// Fused App: reusable functions that compose your services via fused.call(...).
// Credentials and caller access are assigned via Execution Grants.
export default app(%s, %s, () => {
  const run = useFunction({
    description: %s,
    input: z.object({}),
    output: z.object({ ok: z.boolean() }),
    idempotency: "off",
    async execute(_input, { fused: _fused }) {
      // Rename _fused to fused to call workspace services by "<service>:<operation>" ID:
      //   const result = await fused.call("service-name:operationName", { /* input */ });
      // Find operations interactively:  fused-cli service operation find
      // Sync IDE autocomplete types:    fused-cli app sync %s
      return { ok: true };
    },
  });

  return { run };
});
`, nameJS, appOptions, descJS, name)

	data := []byte(source)
	// Prove the rendered TypeScript satisfies the exact CLI parser before writing to disk.
	if _, err := configfile.Parse(data, targetPath); err != nil {
		return nil, err
	}
	return data, nil
}

// jsStringLiteral encodes value as an ECMAScript-safe double-quoted string literal via JSON serialization.
func jsStringLiteral(value string) (string, error) {
	encoded, err := json.Marshal(value)
	// Propagate unexpected marshaling errors instead of emitting unquoted text.
	if err != nil {
		return "", fmt.Errorf("encode TypeScript string literal: %w", err)
	}
	// Escape U+2028/U+2029 explicitly for maximum JavaScript engine compatibility.
	escaped := strings.NewReplacer("\u2028", `\u2028`, "\u2029", `\u2029`).Replace(string(encoded))
	return escaped, nil
}

// starterCapabilityDescription supplies a concise function summary when --description is omitted.
func starterCapabilityDescription(name, description string) string {
	// Honor caller-supplied descriptions verbatim.
	if description != "" {
		return description
	}
	return fmt.Sprintf("Execute the %s capability.", name)
}
