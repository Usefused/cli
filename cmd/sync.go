package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/cataloggen"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/spf13/cobra"
)

const (
	defaultRuntimeTypesOutPath = "fused/generated/index.d.ts"
	defaultPythonTypesOutPath  = "fused/generated/fused_catalog.pyi"
	defaultGoTypesOutPath      = "fused/generated/fused_catalog_gen.go"
	defaultGoCatalogPackage    = "fusedcatalog"

	syncLanguageTypeScript = "typescript"
	syncLanguagePython     = "python"
	syncLanguageGo         = "go"

	maxSurgicalSyncOperations  = 64
	maxSurgicalSyncConcurrency = 6
	maxSurgicalSchemaDepth     = 32
	maxSurgicalAppFileBytes    = 256 * 1024
)

// syncCommandScope distinguishes which resource noun (`grant` or `app`) invoked catalog type sync.
type syncCommandScope string

const (
	syncScopeGrant syncCommandScope = "grant"
	syncScopeApp   syncCommandScope = "app"
)

// runtimeSyncOptions holds validated local CLI flags for a single scoped catalog type sync execution.
type runtimeSyncOptions struct {
	scope      syncCommandScope
	grant      string
	appTarget  string
	appPaths   []string
	operations []string
	language   string
	typesOut   string
	goPackage  string
	checkOnly  bool
}

// surgicalOperationRef represents one validated `<service>[/mcp|/a2a]:<operation>` target for surgical sync.
type surgicalOperationRef struct {
	CallID      string
	ServiceSlug string
	Surface     string
	Operation   string
}

// surgicalSyncClient abstracts the control-plane API calls required for surgical workspace sync.
type surgicalSyncClient interface {
	ListWorkspaceServices(names ...string) ([]api.WorkspaceService, error)
	ServiceOperations(serviceID, version string) ([]api.Integration, error)
	GetServiceOperation(serviceID, version, operationName string, options api.ServiceOperationDetailOptions) (*api.ServiceOperationDetail, error)
	GetServiceSchemaDefinitions(serviceID, version string) (map[string]api.ServiceRuntimeSchemaContract, error)
	GetServiceComponentSchema(serviceID, version, name string) (json.RawMessage, error)
}

// runtimeSyncResult is the structured JSON receipt returned by `grant|app sync --json`.
type runtimeSyncResult struct {
	Language       string `json:"language"`
	TypesOut       string `json:"types_out"`
	GoPackage      string `json:"go_package,omitempty"`
	OperationCount int    `json:"operation_count"`
	EventCount     int    `json:"event_count"`
	Checked        bool   `json:"checked"`
	InSync         bool   `json:"in_sync"`
	Written        bool   `json:"written"`
	Changed        bool   `json:"changed"`
}

var grantSyncCmd = &cobra.Command{
	Use:   "sync [grant-name-or-id]",
	Short: "Generate local static catalog types for an execution grant or token",
	Long: `Fetches the authorized flat catalog for an Execution Grant (calling
GET /v1/grants/{grant}/catalog via your Fused login/API key) or a runtime
Execution Token (--token-env / --token-stdin calling GET /v1/catalog) and
emits deterministic static bindings for TypeScript (.d.ts augmenting
@fused/runtime, @fused/runtime/http, and @fused/unified-app), Python (.pyi),
or Go (.go).

Use --check in CI to verify local generated bindings match the live catalog
without writing files.`,
	Args: cobra.MaximumNArgs(1),
	RunE: WithTelemetry("cli.grant.sync", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runGrantSync(cmd, args)
	}),
}

var appSyncCmd = &cobra.Command{
	Use:   "sync [app-name-or-path]",
	Short: "Generate local static catalog types from Fused App fused.call() calls",
	Long: `Scans one targeted Fused App (for example 'fused-cli app sync billing-ops'
or 'fused-cli app sync fused/apps/billing-ops.ts')—or all Fused Apps under
fused/apps/*.ts when omitted—extracts static fused.call("<service>:<operation>")
calls, fetches only those operation schemas from enabled workspace services,
and emits deterministic static bindings for TypeScript (.d.ts), Python (.pyi),
or Go (.go).

Use --check in CI to verify local generated bindings match the live catalog
without writing files.`,
	Args: cobra.MaximumNArgs(1),
	RunE: WithTelemetry("cli.app.sync", func(cmd *cobra.Command, args []string) error {
		defer resetLocalCommandFlags(cmd)
		return runAppSync(cmd, args)
	}),
}

// init configures action-local flags on grantSyncCmd and appSyncCmd.
// Parent commands (`grant`, `app`) own mounting each subcommand onto the command tree.
func init() {
	addCatalogSyncOutputFlags(grantSyncCmd)
	grantSyncCmd.Flags().String("token-env", defaultExecutionTokenEnv, "Environment variable containing the Fused Execution Token (when grant argument is omitted)")
	grantSyncCmd.Flags().Bool("token-stdin", false, "Read the Fused Execution Token from stdin (when grant argument is omitted)")

	addCatalogSyncOutputFlags(appSyncCmd)
	appSyncCmd.Flags().StringArray("operation", nil, "Additional exact <service>:<operation> ID to include from enabled workspace services (repeatable)")
}

// addCatalogSyncOutputFlags attaches shared output language, path, check, and JSON flags to a scoped sync command.
func addCatalogSyncOutputFlags(cmd *cobra.Command) {
	addJSONOutputFlag(cmd)
	cmd.Flags().String("language", syncLanguageTypeScript, "Target language for generated catalog types (typescript, python, go)")
	cmd.Flags().String("go-package", defaultGoCatalogPackage, "Go package name for generated catalog source (valid only with --language go)")
	cmd.Flags().String("types-out", defaultRuntimeTypesOutPath, "Output path for generated catalog types (defaults per --language)")
	cmd.Flags().Bool("check", false, "Verify generated declarations match the live catalog without writing changes")
}

// runGrantSync executes `fused-cli grant sync [grant-name-or-id]` against a Grant or Execution Token catalog.
func runGrantSync(cmd *cobra.Command, args []string) error {
	opts, err := parseGrantSyncOptions(cmd, args)
	// Reject invalid grant/token flag combinations, languages, Go package names, or output paths locally.
	if err != nil {
		return err
	}
	return executeCatalogSync(cmd, opts)
}

// runAppSync executes `fused-cli app sync [app-name-or-path]` surgically from Fused App files.
func runAppSync(cmd *cobra.Command, args []string) error {
	opts, err := parseAppSyncOptions(cmd, args)
	// Reject missing/ambiguous app targets, malformed operations, or invalid output flags locally.
	if err != nil {
		return err
	}
	return executeCatalogSync(cmd, opts)
}

// executeCatalogSync fetches the scoped catalog, renders deterministic static bindings for the selected language,
// and either checks for drift (--check) or publishes atomically to --types-out.
func executeCatalogSync(cmd *cobra.Command, opts runtimeSyncOptions) error {
	catalog, err := fetchSyncCatalog(cmd, opts)
	// Network, authentication, or malformed-catalog failures abort before reading or modifying local files.
	if err != nil {
		return err
	}
	rendered, validator, err := renderCatalogForLanguage(catalog, opts.language, opts.goPackage)
	// Reject invalid or duplicate catalog operations/events before touching disk.
	if err != nil {
		return err
	}

	result := runtimeSyncResult{
		Language:       opts.language,
		TypesOut:       opts.typesOut,
		GoPackage:      opts.goPackage,
		OperationCount: len(catalog.Operations),
		EventCount:     len(catalog.Events),
		Checked:        opts.checkOnly,
		InSync:         true,
	}

	// Read-only drift check never creates directories or mutates files on disk.
	if opts.checkOnly {
		// Propagate missing-file or content-drift failures as non-zero exits.
		if err := checkGeneratedCatalogTypes(opts, rendered); err != nil {
			return err
		}
		return writeRuntimeSyncOutput(cmd, result)
	}

	written, err := writeGeneratedCatalogTypesIfChanged(opts.typesOut, rendered, validator)
	// Failed atomic writes must not emit applied-change audit events.
	if err != nil {
		return err
	}
	// Keep any already-generated sibling unified-app.d.ts aligned with current FusedFunctionClient typings.
	if opts.language == syncLanguageTypeScript {
		// Surface unexpected write/permission errors when refreshing existing sibling declarations.
		if err := refreshExistingUnifiedAppTypes(opts.typesOut); err != nil {
			return err
		}
	}
	result.Written = written
	result.Changed = written
	recordAppliedChangeIf(cmd.Context(), cmd.CommandPath(), "catalog_types", written)
	return writeRuntimeSyncOutput(cmd, result)
}

// fetchSyncCatalog dispatches catalog fetching strictly by command scope (grant/token or app).
func fetchSyncCatalog(cmd *cobra.Command, opts runtimeSyncOptions) (*api.CatalogResponse, error) {
	// Route each resource noun to its exact catalog source with zero cross-scope fallbacks.
	switch opts.scope {
	case syncScopeApp:
		refs, err := collectSurgicalOperations(opts.appPaths, opts.operations)
		// Reject unreadable app files, malformed operation IDs, or oversized selections before contacting Engine.
		if err != nil {
			return nil, err
		}
		client, err := getAPIClient()
		// App surgical sync authenticates via control-plane login/API key and never reads execution tokens.
		if err != nil {
			return nil, err
		}
		return fetchSurgicalSyncCatalog(client, refs)
	case syncScopeGrant:
		// Zero-secret grant sync authenticates via control-plane login/API key when a grant name/ID is supplied.
		if opts.grant != "" {
			client, err := getAPIClient()
			// Control-plane grant catalog sync requires a configured Engine URL and login/API key credential.
			if err != nil {
				return nil, err
			}
			return client.FetchGrantCatalog(cmd.Context(), opts.grant)
		}
		token, err := readExecutionTokenSecret(cmd, "token-env", "token-stdin")
		// Token-based catalog sync requires an explicit Execution Token when no grant target is given.
		if err != nil {
			return nil, fmt.Errorf("%w (or pass a grant name/ID: 'fused-cli grant sync <grant-name>')", err)
		}
		client, err := getRuntimeAPIClient()
		// Runtime sync requires only the Engine URL and never depends on control-plane X-API-Key config.
		if err != nil {
			return nil, err
		}
		return client.FetchRuntimeCatalog(token)
	default:
		return nil, fmt.Errorf("unsupported sync scope %q", opts.scope)
	}
}

// parseCatalogSyncOutputOptions parses shared --language, --go-package, --types-out, and --check flags fail-closed.
func parseCatalogSyncOutputOptions(cmd *cobra.Command) (runtimeSyncOptions, error) {
	langRaw, err := cmd.Flags().GetString("language")
	// Propagate flag read errors fail-closed.
	if err != nil {
		return runtimeSyncOptions{}, err
	}
	lang, err := normalizeSyncLanguage(langRaw)
	// Refuse unsupported or blank language targets immediately.
	if err != nil {
		return runtimeSyncOptions{}, err
	}

	goPackageRaw, err := cmd.Flags().GetString("go-package")
	// Propagate flag read errors fail-closed.
	if err != nil {
		return runtimeSyncOptions{}, err
	}
	// Refuse --go-package when targeting non-Go languages so users never get silently ignored flags.
	if cmd.Flags().Changed("go-package") && lang != syncLanguageGo {
		return runtimeSyncOptions{}, errors.New("--go-package is only valid when --language is go")
	}
	goPackage := ""
	// Validate Go package name strictly whenever Go generation is selected.
	if lang == syncLanguageGo {
		// Reject invalid or keyword Go package identifiers locally before network calls.
		if err := cataloggen.ValidateGoPackageName(goPackageRaw); err != nil {
			return runtimeSyncOptions{}, fmt.Errorf("--go-package: %w", err)
		}
		goPackage = goPackageRaw
	}

	typesOut, err := resolveSyncTypesOutPath(cmd, lang)
	// Reject blank explicit output paths before touching credentials or the network.
	if err != nil {
		return runtimeSyncOptions{}, err
	}

	checkOnly, err := cmd.Flags().GetBool("check")
	// Propagate flag read errors fail-closed.
	if err != nil {
		return runtimeSyncOptions{}, err
	}

	return runtimeSyncOptions{
		language:  lang,
		typesOut:  typesOut,
		goPackage: goPackage,
		checkOnly: checkOnly,
	}, nil
}

// parseGrantSyncOptions validates `fused-cli grant sync [grant-name-or-id]` arguments and flags fail-closed.
func parseGrantSyncOptions(cmd *cobra.Command, args []string) (runtimeSyncOptions, error) {
	opts, err := parseCatalogSyncOutputOptions(cmd)
	// Reject invalid output language, package, or path flags first.
	if err != nil {
		return runtimeSyncOptions{}, err
	}
	opts.scope = syncScopeGrant

	// Validate optional positional grant target and enforce mutual exclusion with static/env execution token flags.
	if len(args) > 0 {
		// Refuse mixing control-plane grant sync with runtime execution token flags.
		if cmd.Flags().Changed("token-env") || cmd.Flags().Changed("token-stdin") {
			return runtimeSyncOptions{}, errors.New("grant target cannot be combined with --token-env or --token-stdin")
		}
		grantRef, err := parseSafePathRefArg("grant", args[0])
		// Reject blank, nil-UUID, or path-unsafe grant identifiers locally.
		if err != nil {
			return runtimeSyncOptions{}, err
		}
		opts.grant = grantRef
	}
	return opts, nil
}

// parseAppSyncOptions validates `fused-cli app sync [app-name-or-path]` targets and flags fail-closed.
func parseAppSyncOptions(cmd *cobra.Command, args []string) (runtimeSyncOptions, error) {
	opts, err := parseCatalogSyncOutputOptions(cmd)
	// Reject invalid output language, package, or path flags first.
	if err != nil {
		return runtimeSyncOptions{}, err
	}
	opts.scope = syncScopeApp

	operations, err := parseSurgicalOperationsFlag(cmd)
	// Reject malformed explicit --operation IDs locally before resolving files.
	if err != nil {
		return runtimeSyncOptions{}, err
	}
	opts.operations = operations

	target, err := resolveScopedConfigTarget(configScopeApp, args, ConfigFile)
	// Reject competing positional/--file selectors or missing app targets fail-closed.
	if err != nil {
		return runtimeSyncOptions{}, err
	}
	// When an explicit app name or path was supplied, scan only that file.
	if target != "" {
		opts.appTarget = target
		opts.appPaths = []string{target}
		return opts, nil
	}
	// When no explicit app was given, discover all TypeScript Fused Apps under fused/apps/.
	discovered, err := discoverTypeScriptAppSyncPaths()
	// Surface parse/discovery failures directly instead of writing an empty catalog.
	if err != nil {
		return runtimeSyncOptions{}, err
	}
	// Require at least one discovered TypeScript app file or explicit --operation flag.
	if len(discovered) == 0 && len(operations) == 0 {
		return runtimeSyncOptions{}, errors.New("no Fused App files found under fused/apps/; pass an app name or path, pass --operation, or use 'fused-cli grant sync <grant-name>'")
	}
	opts.appPaths = discovered
	return opts, nil
}

// discoverTypeScriptAppSyncPaths returns sorted TypeScript Fused App source paths discovered under fused/apps/.
func discoverTypeScriptAppSyncPaths() ([]string, error) {
	run, err := configfile.LoadAppRun("")
	// Propagate config syntax or discovery errors fail-closed.
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(run.Configs))
	paths := make([]string, 0, len(run.Configs))
	for _, cfg := range run.Configs {
		// Only TypeScript Capability Apps contain static fused.call(...) source literals.
		if cfg.Kind != configfile.KindUnifiedApp {
			continue
		}
		p := strings.TrimSpace(cfg.Path)
		lower := strings.ToLower(p)
		// Skip non-TypeScript or declaration files when gathering app source paths.
		if p == "" || !strings.HasSuffix(lower, ".ts") || strings.HasSuffix(lower, ".d.ts") {
			continue
		}
		// Deduplicate repeated config paths deterministically.
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, nil
}

// normalizeSyncLanguage validates and canonicalizes the --language flag against supported targets.
func normalizeSyncLanguage(raw string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	// Admit only the three supported static catalog generator targets fail-closed.
	switch normalized {
	case syncLanguageTypeScript, syncLanguagePython, syncLanguageGo:
		return normalized, nil
	default:
		return "", fmt.Errorf("unsupported --language %q: must be one of typescript, python, go", raw)
	}
}

// resolveSyncTypesOutPath returns the explicit --types-out path or the language-specific default path.
func resolveSyncTypesOutPath(cmd *cobra.Command, lang string) (string, error) {
	// Honor an explicit --types-out flag while rejecting blank values fail-closed.
	if cmd.Flags().Changed("types-out") {
		typesOutRaw, err := cmd.Flags().GetString("types-out")
		// Propagate flag read errors fail-closed.
		if err != nil {
			return "", err
		}
		typesOut := strings.TrimSpace(typesOutRaw)
		// Reject empty or whitespace-only output paths.
		if typesOut == "" {
			return "", errors.New("--types-out must be a non-empty file path")
		}
		return typesOut, nil
	}
	return defaultTypesOutPathForLanguage(lang)
}

// defaultTypesOutPathForLanguage maps a validated sync language onto its canonical output file path.
func defaultTypesOutPathForLanguage(lang string) (string, error) {
	// Assign a clean language-specific default path when --types-out is omitted.
	switch lang {
	case syncLanguageTypeScript:
		return defaultRuntimeTypesOutPath, nil
	case syncLanguagePython:
		return defaultPythonTypesOutPath, nil
	case syncLanguageGo:
		return defaultGoTypesOutPath, nil
	default:
		return "", fmt.Errorf("unsupported --language %q", lang)
	}
}

// renderCatalogForLanguage dispatches catalog generation and selects the matching atomic-write validator.
func renderCatalogForLanguage(catalog *api.CatalogResponse, lang, goPackage string) ([]byte, contentValidator, error) {
	// Dispatch each supported language to its dedicated deterministic renderer and validator.
	switch lang {
	case syncLanguageTypeScript:
		data, err := cataloggen.RenderTypeScript(catalog)
		return data, cataloggen.ValidateTypeScript, err
	case syncLanguagePython:
		text, err := cataloggen.RenderPythonStub(catalog)
		return []byte(text), cataloggen.ValidatePythonStub, err
	case syncLanguageGo:
		text, err := cataloggen.RenderGoCatalog(catalog, goPackage)
		return []byte(text), cataloggen.ValidateGoCatalog, err
	default:
		return nil, nil, fmt.Errorf("unsupported --language %q", lang)
	}
}

// checkGeneratedCatalogTypes compares typesOut against rendered bytes without performing any writes.
func checkGeneratedCatalogTypes(opts runtimeSyncOptions, rendered []byte) error {
	existing, err := os.ReadFile(opts.typesOut)
	syncHint := formatSyncRemediationHint(opts)
	// Treat a missing target file as actionable drift in --check mode.
	if os.IsNotExist(err) {
		return fmt.Errorf("catalog types file %s is missing; run '%s'", opts.typesOut, syncHint)
	}
	// Surface unreadable file errors directly instead of masking them as drift.
	if err != nil {
		return fmt.Errorf("read %s: %w", opts.typesOut, err)
	}
	// Exit non-zero when local declarations differ from the live token-scoped catalog.
	if !bytes.Equal(existing, rendered) {
		return fmt.Errorf("catalog types drift detected in %s; run '%s'", opts.typesOut, syncHint)
	}
	return nil
}

// formatSyncRemediationHint builds the exact runnable scoped `grant|app sync` command for drift errors.
func formatSyncRemediationHint(opts runtimeSyncOptions) string {
	var parts []string
	// Emit the exact resource-scoped sync command matching the caller's invocation.
	switch opts.scope {
	case syncScopeApp:
		parts = []string{"fused-cli app sync"}
		// Preserve explicit app target when syncing one app instead of all discovered apps.
		if opts.appTarget != "" {
			parts = append(parts, opts.appTarget)
		}
		// Preserve explicit --operation filters so CI drift messages guide authors to rerun exact surgical sync.
		for _, op := range opts.operations {
			parts = append(parts, fmt.Sprintf("--operation %s", op))
		}
	default:
		parts = []string{"fused-cli grant sync"}
		// Preserve positional grant target when syncing directly from an Execution Grant.
		if opts.grant != "" {
			parts = append(parts, opts.grant)
		}
	}
	prefix := strings.Join(parts, " ")
	// Keep the concise TypeScript hint unchanged while surfacing explicit language/package flags for Python and Go.
	switch opts.language {
	case syncLanguagePython:
		return fmt.Sprintf("%s --language python --types-out %s", prefix, opts.typesOut)
	case syncLanguageGo:
		return fmt.Sprintf("%s --language go --go-package %s --types-out %s", prefix, opts.goPackage, opts.typesOut)
	default:
		return fmt.Sprintf("%s --types-out %s", prefix, opts.typesOut)
	}
}

// writeGeneratedCatalogTypesIfChanged atomically publishes rendered declarations only when bytes differ.
func writeGeneratedCatalogTypesIfChanged(typesOut string, rendered []byte, validate contentValidator) (bool, error) {
	existing, err := os.ReadFile(typesOut)
	// Skip rewriting when identical bytes are already on disk to keep mtimes and git status clean.
	if err == nil && bytes.Equal(existing, rendered) {
		return false, nil
	}
	// Surface unexpected read errors (such as directory paths or permission denials) before writing.
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read %s: %w", typesOut, err)
	}
	// Publish atomically through a validated sibling temp file so interrupted writes never corrupt types.
	if err := atomicWriteFile(typesOut, rendered, 0o644, validate); err != nil {
		return false, err
	}
	return true, nil
}

// writeRuntimeSyncOutput renders structured JSON or concise human sync status without secrets.
func writeRuntimeSyncOutput(cmd *cobra.Command, result runtimeSyncResult) error {
	// Structured JSON output lets CI and scripts inspect exact operation counts and write status.
	if wantsJSON(cmd) {
		return writeJSON(cmd, result)
	}
	// Distinguish read-only --check verification from write-mode updates and no-op runs.
	switch {
	case result.Checked:
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Catalog types are up to date: %s (%d operations, %d events)\n", result.TypesOut, result.OperationCount, result.EventCount)
		return err
	case result.Written:
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Synced %d operations and %d events to %s\n", result.OperationCount, result.EventCount, result.TypesOut)
		return err
	default:
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Catalog types already up to date: %s (%d operations, %d events)\n", result.TypesOut, result.OperationCount, result.EventCount)
		return err
	}
}

// parseSurgicalOperationsFlag reads and validates repeatable --operation <service>:<operation> values fail-closed.
func parseSurgicalOperationsFlag(cmd *cobra.Command) ([]string, error) {
	// Return nil when --operation was not supplied on the command line.
	if !cmd.Flags().Changed("operation") {
		return nil, nil
	}
	rawOps, err := cmd.Flags().GetStringArray("operation")
	// Propagate pflag read errors fail-closed.
	if err != nil {
		return nil, err
	}
	ops := make([]string, 0, len(rawOps))
	for _, raw := range rawOps {
		ref, err := parseSurgicalOperationRef(raw)
		// Reject malformed or wildcard operation IDs locally before any file or network access.
		if err != nil {
			return nil, fmt.Errorf("--operation: %w", err)
		}
		ops = append(ops, ref.CallID)
	}
	return ops, nil
}

// parseSurgicalOperationRef validates one concrete `<service>[/mcp|/a2a]:<operation>` identifier fail-closed.
func parseSurgicalOperationRef(raw string) (surgicalOperationRef, error) {
	trimmed := strings.TrimSpace(raw)
	// Reject empty strings, wildcards, and control/whitespace characters before splitting.
	if trimmed == "" || hasWhitespaceOrControl(trimmed) {
		return surgicalOperationRef{}, fmt.Errorf("invalid operation %q: expected <service>:<operation> (or <service>/mcp:<op>, <service>/a2a:<action>)", raw)
	}
	// Surgical sync fetches exact operations and never expands wildcards into full service specs.
	if strings.Contains(trimmed, "*") {
		return surgicalOperationRef{}, fmt.Errorf("invalid operation %q: wildcards are not allowed in surgical sync", raw)
	}
	rawTarget, opName, hasColon := strings.Cut(trimmed, ":")
	// Require exactly one `<target>:<operation>` delimiter with non-empty target and operation segments.
	if !hasColon || rawTarget == "" || opName == "" || strings.Contains(opName, ":") {
		return surgicalOperationRef{}, fmt.Errorf("invalid operation %q: expected <service>:<operation> (or <service>/mcp:<op>, <service>/a2a:<action>)", raw)
	}
	// Reject non-canonical uppercase target spellings locally before dispatching Engine queries.
	if rawTarget != strings.ToLower(rawTarget) {
		return surgicalOperationRef{}, fmt.Errorf("invalid service slug %q in operation %q", rawTarget, raw)
	}
	baseSlug, surface, _, ok := configfile.SplitOperationTarget(rawTarget)
	// Validate base service slug and optional closed-set /mcp or /a2a surface fail-closed.
	if !ok {
		return surgicalOperationRef{}, fmt.Errorf("invalid service slug %q in operation %q", rawTarget, raw)
	}
	// Bound operation name length to match Fused catalog limits.
	if len(opName) > 128 {
		return surgicalOperationRef{}, fmt.Errorf("operation name %q exceeds maximum length", opName)
	}
	return surgicalOperationRef{
		CallID:      configfile.FormatOperationTarget(baseSlug, surface) + ":" + opName,
		ServiceSlug: baseSlug,
		Surface:     surface,
		Operation:   opName,
	}, nil
}

// collectSurgicalOperations merges operations extracted from --app files with explicit --operation flags,
// enforcing format validation, deduplication, deterministic sorting, and the surgical operation cap.
func collectSurgicalOperations(appPaths, explicitOps []string) ([]surgicalOperationRef, error) {
	byID := make(map[string]surgicalOperationRef)
	for _, appPath := range appPaths {
		extracted, err := extractAppFileOperations(appPath)
		// Abort immediately on unreadable, oversized, or syntactically broken app files.
		if err != nil {
			return nil, err
		}
		for _, rawOp := range extracted {
			ref, err := parseSurgicalOperationRef(rawOp)
			// Fail closed if a static fused.call(...) literal uses an invalid operation ID format.
			if err != nil {
				return nil, fmt.Errorf("%s: %w", appPath, err)
			}
			byID[ref.CallID] = ref
		}
	}
	for _, rawOp := range explicitOps {
		ref, err := parseSurgicalOperationRef(rawOp)
		// Re-validate explicit operations defensively for direct programmatic callers.
		if err != nil {
			return nil, err
		}
		byID[ref.CallID] = ref
	}
	// Bound surgical sync so generated authoring declarations stay tiny and fast.
	if len(byID) > maxSurgicalSyncOperations {
		return nil, fmt.Errorf("surgical sync supports at most %d operations (found %d); narrow your selection or use 'fused-cli grant sync <grant-name>' for larger catalogs", maxSurgicalSyncOperations, len(byID))
	}
	refs := make([]surgicalOperationRef, 0, len(byID))
	for _, ref := range byID {
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool {
		return refs[i].CallID < refs[j].CallID
	})
	return refs, nil
}

// extractAppFileOperations reads one TypeScript app file within size bounds and extracts static fused.call IDs.
func extractAppFileOperations(appPath string) ([]string, error) {
	file, err := os.Open(appPath)
	// Surface missing or unreadable app paths directly.
	if err != nil {
		return nil, fmt.Errorf("read --app %s: %w", appPath, err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxSurgicalAppFileBytes+1))
	// Surface stream read failures before scanning TypeScript.
	if err != nil {
		return nil, fmt.Errorf("read --app %s: %w", appPath, err)
	}
	// Enforce the same 256 KiB bound as Fused App parsing before loading full source into memory.
	if len(data) > maxSurgicalAppFileBytes {
		return nil, fmt.Errorf("--app %s exceeds maximum size of %d bytes", appPath, maxSurgicalAppFileBytes)
	}
	ops, err := configfile.ExtractFusedCallOperations(string(data))
	// Propagate scanner errors with the source file path for clear local diagnostics.
	if err != nil {
		return nil, fmt.Errorf("parse --app %s: %w", appPath, err)
	}
	return ops, nil
}

// latestNonDeprecatedWorkspaceServiceVersion picks the most recently enabled active (non-deprecated) version.
func latestNonDeprecatedWorkspaceServiceVersion(service api.WorkspaceService) string {
	bestVersion := ""
	bestStamp := ""
	for _, enabled := range service.EnabledVersions {
		ver := strings.TrimSpace(enabled.Version)
		// Skip blank version tags and explicitly deprecated versions when selecting the active authoring default.
		if ver == "" || strings.EqualFold(strings.TrimSpace(enabled.Status), "deprecated") {
			continue
		}
		stamp := enabled.EnabledAt
		// Fall back to CreatedAt when Engine omits EnabledAt metadata.
		if stamp == "" {
			stamp = enabled.CreatedAt
		}
		// Advance selection when no active version is picked yet or this version is newer.
		if bestVersion == "" || stamp >= bestStamp {
			bestVersion = ver
			bestStamp = stamp
		}
	}
	// Return the latest active enabled version when present.
	if bestVersion != "" {
		return bestVersion
	}
	// Support legacy workspace rows that populate top-level Version without EnabledVersions.
	if len(service.EnabledVersions) == 0 {
		return strings.TrimSpace(service.Version)
	}
	return ""
}

// resolveEnabledWorkspaceService resolves a service slug against enabled workspace services with
// exact-slug precedence, unambiguous `@provider/<bare>` suffix matching, and fail-closed ambiguity detection.
func resolveEnabledWorkspaceService(services []api.WorkspaceService, serviceSlug string) (svc api.WorkspaceService, found bool, ambiguous bool) {
	needle := strings.TrimSpace(serviceSlug)
	// First pass requires exact case-insensitive match against canonical ServiceSlug.
	for _, candidate := range services {
		// Exact canonical slug match avoids ambiguity across provider-scoped services.
		if strings.EqualFold(strings.TrimSpace(candidate.ServiceSlug), needle) {
			return candidate, true, false
		}
	}
	// Second pass matches unambiguous `@provider/<bare>` suffix when caller supplied a bare slug without `/`.
	if !strings.Contains(needle, "/") {
		var bareMatches []api.WorkspaceService
		for _, candidate := range services {
			slug := strings.TrimSpace(candidate.ServiceSlug)
			// Only provider-scoped `@provider/<bare>` services expose a bare suffix alias.
			if strings.HasPrefix(slug, "@") && strings.EqualFold(bareServiceSlug(slug), needle) {
				bareMatches = append(bareMatches, candidate)
			}
		}
		// Admit a bare suffix match strictly when uniquely resolved across enabled workspace services.
		if len(bareMatches) == 1 {
			return bareMatches[0], true, false
		}
		// Fail closed when multiple `@provider/<bare>` workspace services collide on the same bare slug.
		if len(bareMatches) > 1 {
			return api.WorkspaceService{}, false, true
		}
	}
	// Tertiary pass matches ServiceName only when ServiceSlug was unavailable on the workspace row.
	for _, candidate := range services {
		// Restrict name fallback to rows missing ServiceSlug so explicit slugs stay authoritative.
		if strings.TrimSpace(candidate.ServiceSlug) == "" && strings.EqualFold(strings.TrimSpace(candidate.ServiceName), needle) {
			return candidate, true, false
		}
	}
	return api.WorkspaceService{}, false, false
}

// findEnabledWorkspaceService resolves a service slug against enabled workspace services.
func findEnabledWorkspaceService(services []api.WorkspaceService, serviceSlug string) (api.WorkspaceService, bool) {
	svc, found, _ := resolveEnabledWorkspaceService(services, serviceSlug)
	return svc, found
}

// resolvedSurgicalService caches the resolved immutable service ID, version ID, and active version for one workspace slug.
type resolvedSurgicalService struct {
	serviceID        string
	serviceVersionID string
	version          string
}

// fetchSurgicalSyncCatalog resolves referenced workspace services and fetches ONLY the requested operation details.
func fetchSurgicalSyncCatalog(client surgicalSyncClient, refs []surgicalOperationRef) (*api.CatalogResponse, error) {
	// Zero operations yield a valid empty catalog without unnecessary network round-trips.
	if len(refs) == 0 {
		return &api.CatalogResponse{
			SchemaVersion: "1",
			Operations:    []api.CatalogOperationDescriptor{},
			Events:        []api.CatalogEventDescriptor{},
		}, nil
	}
	services, err := client.ListWorkspaceServices()
	// Propagate workspace service listing errors fail-closed.
	if err != nil {
		return nil, err
	}
	resolvedBySlug, err := resolveSurgicalServices(services, refs)
	// Abort before fetching any operation if a referenced service is disabled or lacks an active version.
	if err != nil {
		return nil, err
	}
	return fetchSurgicalDescriptors(client, resolvedBySlug, refs)
}

// fetchSurgicalDescriptors concurrently fetches request/response contracts for pre-resolved operation refs.
func fetchSurgicalDescriptors(
	client surgicalSyncClient,
	resolvedBySlug map[string]resolvedSurgicalService,
	refs []surgicalOperationRef,
) (*api.CatalogResponse, error) {
	// Zero operations yield a valid empty catalog without unnecessary network round-trips.
	if len(refs) == 0 {
		return &api.CatalogResponse{
			SchemaVersion: "1",
			Operations:    []api.CatalogOperationDescriptor{},
			Events:        []api.CatalogEventDescriptor{},
		}, nil
	}

	mcpClient, hasBucketMCPClient := client.(finderBucketMCPCatalogClient)

	details := make([]*api.ServiceOperationDetail, len(refs))
	fetchErrs := make([]error, len(refs))
	sem := make(chan struct{}, maxSurgicalSyncConcurrency)
	var wg sync.WaitGroup
	for idx, ref := range refs {
		wg.Add(1)
		go func(i int, opRef surgicalOperationRef) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			target := resolvedBySlug[opRef.ServiceSlug]
			// For surface-qualified MCP operations, consult the bucket-synced MCP snapshot first when available
			// so bucket-local or colliding MCP tool schemas override Registry's primary endpoint lookup cleanly.
			if opRef.Surface == configfile.OperationSurfaceMCP && hasBucketMCPClient && target.serviceVersionID != "" {
				if mcpResp, mcpErr := mcpClient.GetBucketMCPCatalog(target.serviceID, target.serviceVersionID, "default"); mcpErr == nil && mcpResp != nil && strings.EqualFold(strings.TrimSpace(mcpResp.Source), "bucket") && mcpResp.Catalog != nil {
					if bucketDetail := findBucketMCPDetailByName(finderServiceTarget{
						ServiceID:        target.serviceID,
						ServiceVersionID: target.serviceVersionID,
						ServiceSlug:      opRef.ServiceSlug,
						CallSlug:         opRef.ServiceSlug,
						Version:          target.version,
					}, mcpResp.Catalog, opRef.Operation); bucketDetail != nil {
						details[i] = bucketDetail
						return
					}
				}
			}
			detail, detailErr := client.GetServiceOperation(target.serviceID, target.version, opRef.Operation, api.ServiceOperationDetailOptions{
				IncludeRequest:   true,
				IncludeResponses: true,
			})
			// Record operation lookup failures against the deterministic index slot.
			if detailErr != nil {
				fetchErrs[i] = fmt.Errorf("fetch operation %s (version %s): %w", opRef.CallID, target.version, detailErr)
				return
			}
			// Reject retired SOAP operations consistently with `service operation show`.
			if strings.EqualFold(detail.Method, "SOAP") || strings.EqualFold(detail.ProviderProtocol, "soap") {
				fetchErrs[i] = fmt.Errorf("operation %s is unavailable", opRef.CallID)
				return
			}
			details[i] = detail
		}(idx, ref)
	}
	wg.Wait()
	for _, fetchErr := range fetchErrs {
		// Fail closed on the first missing or unreadable operation so partial declarations are never published.
		if fetchErr != nil {
			return nil, fetchErr
		}
	}

	defsByTarget := resolveSurgicalSchemaDefinitions(client, resolvedBySlug, refs, details)
	descriptors := make([]api.CatalogOperationDescriptor, len(refs))
	for i, ref := range refs {
		target := resolvedBySlug[ref.ServiceSlug]
		descriptors[i] = catalogDescriptorFromOperationDetail(ref.ServiceSlug, ref.Surface, details[i], defsByTarget[target])
	}
	return &api.CatalogResponse{
		SchemaVersion: "1",
		Operations:    descriptors,
		Events:        []api.CatalogEventDescriptor{},
	}, nil
}

// resolveSurgicalSchemaDefinitions fetches reusable schema_definitions once per (serviceID, version)
// strictly for service versions whose fetched operations reference external `#/$defs/<Name>` definitions.
func resolveSurgicalSchemaDefinitions(
	client surgicalSyncClient,
	resolvedBySlug map[string]resolvedSurgicalService,
	refs []surgicalOperationRef,
	details []*api.ServiceOperationDetail,
) map[resolvedSurgicalService]map[string]api.ServiceRuntimeSchemaContract {
	neededByTarget := make(map[resolvedSurgicalService][]string)
	var orderedTargets []resolvedSurgicalService
	for i, ref := range refs {
		opRefs := collectOperationUnresolvedDefRefs(details[i])
		// Skip service versions whose operations contain only inline schemas so zero extra GraphQL queries run.
		if len(opRefs) == 0 {
			continue
		}
		target := resolvedBySlug[ref.ServiceSlug]
		// Record each distinct (serviceID, version) once in deterministic ref order.
		if _, seen := neededByTarget[target]; !seen {
			orderedTargets = append(orderedTargets, target)
		}
		neededByTarget[target] = append(neededByTarget[target], opRefs...)
	}
	// Return immediately when no fetched operation references shared component definitions.
	if len(orderedTargets) == 0 {
		return nil
	}

	defsByTarget := make(map[resolvedSurgicalService]map[string]api.ServiceRuntimeSchemaContract, len(orderedTargets))
	for _, target := range orderedTargets {
		defs := loadServiceVersionSchemaDefinitions(client, target.serviceID, target.version, neededByTarget[target])
		// Store non-empty definition dictionaries for descriptor construction.
		if len(defs) > 0 {
			defsByTarget[target] = defs
		}
	}
	return defsByTarget
}

// loadServiceVersionSchemaDefinitions loads shared definitions for one (serviceID, version) via serviceRuntimeContracts,
// falling back to getServiceComponent for any direct or transitive definition absent from the runtime snapshot.
func loadServiceVersionSchemaDefinitions(
	client surgicalSyncClient,
	serviceID string,
	version string,
	initialNames []string,
) map[string]api.ServiceRuntimeSchemaContract {
	defs, err := client.GetServiceSchemaDefinitions(serviceID, version)
	// Initialize an empty map when runtime contract lookup is unavailable so per-component fallback can still populate refs.
	if err != nil || defs == nil {
		defs = make(map[string]api.ServiceRuntimeSchemaContract)
	}
	queue := append([]string(nil), initialNames...)
	visited := make(map[string]bool, len(queue))
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		// Visit each referenced component name at most once so cyclic schemas terminate deterministically.
		if name == "" || visited[name] {
			continue
		}
		visited[name] = true
		// Traverse already-fetched shared definitions to discover any transitive component references that also need fallback resolution.
		if existing, ok := defs[name]; ok {
			if decoded := decodeSharedSchemaDefinition(&existing); decoded != nil {
				queue = append(queue, collectSharedDefRefs(decoded)...)
			}
			continue
		}
		rawSchema, compErr := client.GetServiceComponentSchema(serviceID, version, name)
		// Unresolvable component names are left omitted so cataloggen degrades them safely to unknown.
		if compErr != nil || len(rawSchema) == 0 {
			continue
		}
		contract := api.ServiceRuntimeSchemaContract{Raw: rawSchema}
		defs[name] = contract
		// Enqueue any transitive component references inside the fallback component schema.
		if decoded := decodeSharedSchemaDefinition(&contract); decoded != nil {
			queue = append(queue, collectSharedDefRefs(decoded)...)
		}
	}
	return defs
}

// collectOperationUnresolvedDefRefs returns all `#/$defs/<Name>` names referenced by detail's primary request or response schemas
// that are not already satisfied by local `$defs` embedded directly on that schema.
func collectOperationUnresolvedDefRefs(detail *api.ServiceOperationDetail) []string {
	// Nil operation details carry no schemas to inspect.
	if detail == nil {
		return nil
	}
	var unresolved []string
	// Check primary request representation schema for external definition references.
	if detail.RequestContent != nil {
		if rep := selectPrimaryRequestRepresentation(detail.RequestContent); rep != nil {
			if reqSchema := representationSchemaToJSONSchema(rep.Schema, rep.ItemSchema); reqSchema != nil {
				unresolved = append(unresolved, unresolvedDefRefsInRoot(reqSchema)...)
			}
		}
	}
	// Check primary success response representation schema for external definition references.
	if resp := selectPrimarySuccessResponse(detail.Responses); resp != nil {
		if rep := selectPrimaryResponseRepresentation(resp); rep != nil {
			if respSchema := representationSchemaToJSONSchema(rep.Schema, rep.ItemSchema); respSchema != nil {
				unresolved = append(unresolved, unresolvedDefRefsInRoot(respSchema)...)
			}
		}
	}
	return unresolved
}

// unresolvedDefRefsInRoot returns `#/$defs/<Name>` references in root that are absent from root["$defs"].
func unresolvedDefRefsInRoot(root map[string]any) []string {
	localDefs, _ := root["$defs"].(map[string]any)
	refs := collectSharedDefRefs(root)
	var missing []string
	for _, name := range refs {
		// Inspect local definitions transitively when present; only request remote lookup for missing names.
		if localDef, exists := localDefs[name]; exists {
			for _, nested := range collectSharedDefRefs(localDef) {
				if _, nestedLocal := localDefs[nested]; !nestedLocal {
					missing = append(missing, nested)
				}
			}
			continue
		}
		missing = append(missing, name)
	}
	return missing
}

// resolveSurgicalServices maps every unique service slug in refs to its enabled workspace service ID and active version.
func resolveSurgicalServices(services []api.WorkspaceService, refs []surgicalOperationRef) (map[string]resolvedSurgicalService, error) {
	resolved := make(map[string]resolvedSurgicalService)
	for _, ref := range refs {
		// Skip slugs already resolved earlier in the batch.
		if _, exists := resolved[ref.ServiceSlug]; exists {
			continue
		}
		svc, ok, ambiguous := resolveEnabledWorkspaceService(services, ref.ServiceSlug)
		// Refuse ambiguous bare slugs fail-closed and guide the caller to use the scoped `@provider/slug` target.
		if ambiguous {
			return nil, fmt.Errorf("service %q is ambiguous across multiple enabled workspace services; use a scoped @provider/%s target", ref.ServiceSlug, ref.ServiceSlug)
		}
		// Refuse services that are not enabled in the current workspace.
		if !ok {
			return nil, fmt.Errorf("service %q is not enabled in this workspace; run 'fused-cli service add %s' first", ref.ServiceSlug, ref.ServiceSlug)
		}
		version := latestNonDeprecatedWorkspaceServiceVersion(svc)
		// Refuse services whose enabled versions are all deprecated or missing.
		if version == "" {
			return nil, fmt.Errorf("service %q has no active non-deprecated enabled versions in this workspace", ref.ServiceSlug)
		}
		resolved[ref.ServiceSlug] = resolvedSurgicalService{
			serviceID:        svc.ServiceID,
			serviceVersionID: workspaceServiceVersionID(svc, version),
			version:          version,
		}
	}
	return resolved, nil
}

// syncSurgicalDescriptorsToFile renders a surgical slice of descriptors to TypeScript and writes atomically if changed.
func syncSurgicalDescriptorsToFile(descriptors []api.CatalogOperationDescriptor, typesOut string) (bool, error) {
	catalog := &api.CatalogResponse{
		SchemaVersion: "1",
		Operations:    descriptors,
		Events:        []api.CatalogEventDescriptor{},
	}
	rendered, validator, err := renderCatalogForLanguage(catalog, syncLanguageTypeScript, "")
	// Abort before touching disk if descriptor validation or rendering fails.
	if err != nil {
		return false, err
	}
	written, err := writeGeneratedCatalogTypesIfChanged(typesOut, rendered, validator)
	// Abort before refreshing sibling ambient types when catalog publication fails.
	if err != nil {
		return false, err
	}
	// Keep any already-generated sibling unified-app.d.ts aligned with current FusedFunctionClient typings.
	if err := refreshExistingUnifiedAppTypes(typesOut); err != nil {
		return false, err
	}
	return written, nil
}

// mergeSurgicalDescriptorsIntoFile merges descriptors into any existing fused-cli-generated TypeScript
// catalog file at typesOut so interactive operation-finder syncs preserve previously synced operations.
func mergeSurgicalDescriptorsIntoFile(descriptors []api.CatalogOperationDescriptor, typesOut string) (bool, error) {
	existing, err := os.ReadFile(typesOut)
	// Surface unexpected read errors while allowing first-time syncs when typesOut does not yet exist.
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read %s: %w", typesOut, err)
	}
	catalog := &api.CatalogResponse{
		SchemaVersion: "1",
		Operations:    descriptors,
		Events:        []api.CatalogEventDescriptor{},
	}
	rendered, err := cataloggen.MergeRenderedTypeScript(existing, catalog)
	// Abort before touching disk if descriptor validation or merging fails.
	if err != nil {
		return false, err
	}
	written, err := writeGeneratedCatalogTypesIfChanged(typesOut, rendered, cataloggen.ValidateTypeScript)
	// Abort before refreshing sibling ambient types when catalog publication fails.
	if err != nil {
		return false, err
	}
	// Keep any already-generated sibling unified-app.d.ts aligned with current FusedFunctionClient typings.
	if err := refreshExistingUnifiedAppTypes(typesOut); err != nil {
		return false, err
	}
	return written, nil
}

// catalogDescriptorFromOperationDetail converts a ServiceOperationDetail into a surface-qualified
// CatalogOperationDescriptor (`<service>:<op>`, `<service>/mcp:<op>`, or `<service>/a2a:<action>`)
// with Target kept on base serviceSlug and transitively referenced shared definitions attached under "$defs".
func catalogDescriptorFromOperationDetail(
	serviceSlug string,
	surface string,
	detail *api.ServiceOperationDetail,
	sharedDefs map[string]api.ServiceRuntimeSchemaContract,
) api.CatalogOperationDescriptor {
	inputSchema, inputOptional := buildSurgicalInputSchemaWithDefs(detail, sharedDefs)
	outputSchema := buildSurgicalOutputSchemaWithDefs(detail, sharedDefs)
	return api.CatalogOperationDescriptor{
		Operation:     configfile.FormatOperationTarget(serviceSlug, surface) + ":" + detail.Name,
		Kind:          "service",
		Target:        serviceSlug,
		Version:       detail.Version,
		Description:   strings.TrimSpace(detail.Description),
		InputSchema:   inputSchema,
		OutputSchema:  outputSchema,
		InputOptional: inputOptional,
	}
}

// buildSurgicalInputSchema merges operation parameters and primary request-body properties into Fused's flat operation input JSON Schema.
func buildSurgicalInputSchema(detail *api.ServiceOperationDetail) (map[string]any, *bool) {
	return buildSurgicalInputSchemaWithDefs(detail, nil)
}

// mergedRequestBodyMeta captures local $defs and explicit open-dictionary metadata extracted while flattening RequestContent.
type mergedRequestBodyMeta struct {
	localDefs                  map[string]any
	preservedAdditionalProps   any
	hasOpenAdditionalProps     bool
	openAdditionalBodyRequired bool
}

// buildSurgicalInputSchemaWithDefs merges operation parameters and request-body properties into Fused's flat input JSON Schema
// and attaches any transitively referenced shared definitions under "$defs".
func buildSurgicalInputSchemaWithDefs(
	detail *api.ServiceOperationDetail,
	sharedDefs map[string]api.ServiceRuntimeSchemaContract,
) (map[string]any, *bool) {
	properties := make(map[string]any)
	requiredSet := make(map[string]bool)
	var bodyMeta mergedRequestBodyMeta

	// Merge request body schema first so rich object schemas and $ref-backed request bodies flatten cleanly alongside scalar params.
	if detail.RequestContent != nil {
		bodyMeta = mergeRequestContentIntoInputWithDefs(detail.RequestContent, sharedDefs, len(detail.Parameters) == 0, properties, requiredSet)
	}
	for _, param := range detail.Parameters {
		name := strings.TrimSpace(param.Name)
		// Ignore malformed blank parameter entries defensively.
		if name == "" {
			continue
		}
		// Keep richer body property schemas when a parameter shares a name; otherwise populate from param type.
		if _, exists := properties[name]; !exists {
			properties[name] = parameterTypeToJSONSchema(param.Type)
		}
		// Required parameters always make the merged flat input field required.
		if param.Required {
			requiredSet[name] = true
		}
	}

	// Preserve free-form open dictionary bodies (additionalProperties: true or schema) when no named properties exist.
	if len(properties) == 0 && bodyMeta.hasOpenAdditionalProps {
		openSchema := map[string]any{
			"type":                 "object",
			"additionalProperties": bodyMeta.preservedAdditionalProps,
		}
		// Copy any local $defs hoisted from the body schema before attaching shared definitions.
		if len(bodyMeta.localDefs) > 0 {
			openSchema["$defs"] = cloneStringAnyMap(bodyMeta.localDefs)
		}
		attachSharedSchemaDefinitions(openSchema, sharedDefs)
		opt := !bodyMeta.openAdditionalBodyRequired
		return openSchema, &opt
	}

	// Operations taking zero parameters and zero body properties (including 0-arg GraphQL queries and 0-arg MCP tools)
	// emit an optional empty closed object schema.
	if len(properties) == 0 {
		optTrue := true
		return map[string]any{
			"type":                 "object",
			"additionalProperties": false,
		}, &optTrue
	}

	schema := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	// Preserve open-object index signatures when a parameterless object body also permits arbitrary extra keys.
	if bodyMeta.hasOpenAdditionalProps {
		schema["additionalProperties"] = bodyMeta.preservedAdditionalProps
	}
	// Carry forward local $defs from a flattened body schema before resolving shared definitions.
	if len(bodyMeta.localDefs) > 0 {
		schema["$defs"] = cloneStringAnyMap(bodyMeta.localDefs)
	}
	attachSharedSchemaDefinitions(schema, sharedDefs)

	// Mark input required only when at least one flat input property is required.
	if len(requiredSet) > 0 {
		reqKeys := make([]string, 0, len(requiredSet))
		for key := range requiredSet {
			reqKeys = append(reqKeys, key)
		}
		sort.Strings(reqKeys)
		reqAny := make([]any, len(reqKeys))
		for i, key := range reqKeys {
			reqAny[i] = key
		}
		schema["required"] = reqAny
		optFalse := false
		return schema, &optFalse
	}
	optTrue := true
	return schema, &optTrue
}

// mergeRequestContentIntoInput flattens object request-body properties directly into properties or wraps
// non-object payloads under PayloadParameter (defaulting to "body").
func mergeRequestContentIntoInput(content *api.ServiceRuntimeRequestContent, properties map[string]any, requiredSet map[string]bool) {
	_ = mergeRequestContentIntoInputWithDefs(content, nil, true, properties, requiredSet)
}

// mergeRequestContentIntoInputWithDefs flattens inline or $ref-backed object request bodies into properties,
// treats empty 0-property object schemas (such as 0-arg GraphQL queries and 0-arg MCP tools) as empty flat inputs,
// and wraps non-object or explicitly named payloads under PayloadParameter (defaulting to "body").
func mergeRequestContentIntoInputWithDefs(
	content *api.ServiceRuntimeRequestContent,
	sharedDefs map[string]api.ServiceRuntimeSchemaContract,
	hasNoParams bool,
	properties map[string]any,
	requiredSet map[string]bool,
) mergedRequestBodyMeta {
	var meta mergedRequestBodyMeta
	// Guard against nil request content contracts.
	if content == nil {
		return meta
	}
	payloadParam := strings.TrimSpace(content.PayloadParameter)
	rep := selectPrimaryRequestRepresentation(content)
	// Skip body merging when no representation exists on the request contract.
	if rep == nil {
		return meta
	}
	bodySchema := representationSchemaToJSONSchema(rep.Schema, rep.ItemSchema)
	// Explicitly named payload parameters always wrap their schema under payloadParam.
	if payloadParam != "" {
		// Fall back to a generic object schema only when an explicitly named payload omitted a schema.
		if bodySchema == nil {
			bodySchema = map[string]any{"type": "object"}
		} else {
			bodySchema, meta.localDefs = hoistLocalSchemaDefs(bodySchema, meta.localDefs)
		}
		properties[payloadParam] = bodySchema
		// Mark the named payload parameter required when the request content contract requires a body.
		if content.Required {
			requiredSet[payloadParam] = true
		}
		return meta
	}
	// Representations without a schema (such as 0-argument GraphQL queries) contribute zero flat input fields.
	if bodySchema == nil {
		return meta
	}
	bodySchema, meta.localDefs = hoistLocalSchemaDefs(bodySchema, meta.localDefs)
	effectiveBody := resolveFlattenableBodySchema(bodySchema, meta.localDefs, sharedDefs)
	// Flatten object-shaped request bodies (including 0-property MCP inputSchema: {type:"object", properties:{}}) directly into flat input.
	if isObjectJSONSchema(effectiveBody) {
		effectiveBody, meta.localDefs = hoistLocalSchemaDefs(effectiveBody, meta.localDefs)
		// Copy declared object properties into the top-level flat input map.
		if bodyProps, ok := effectiveBody["properties"].(map[string]any); ok {
			for propName, propSchema := range bodyProps {
				properties[propName] = propSchema
			}
		}
		// Promote body-required properties to top-level required fields when the request body itself is required.
		if content.Required {
			for _, name := range extractSchemaRequiredNames(effectiveBody["required"]) {
				requiredSet[name] = true
			}
		}
		// Preserve explicit open additionalProperties (true or value schema) on parameterless operations.
		if hasNoParams {
			if addl, exists := effectiveBody["additionalProperties"]; exists && !isExplicitFalseBool(addl) {
				meta.preservedAdditionalProps = addl
				meta.hasOpenAdditionalProps = true
				meta.openAdditionalBodyRequired = content.Required
			}
		}
		return meta
	}
	// Wrap non-object payloads (arrays, primitives, or unresolved non-object $refs) under "body".
	properties["body"] = bodySchema
	// Mark "body" required when the non-object request content contract requires a body.
	if content.Required {
		requiredSet["body"] = true
	}
	return meta
}

// selectPrimaryRequestRepresentation picks the authoritative request media representation using
// DefaultMediaType, JSON preference, then first schema-bearing representation.
func selectPrimaryRequestRepresentation(content *api.ServiceRuntimeRequestContent) *api.ServiceRuntimeRequestRepresentation {
	// Guard against empty request representations.
	if content == nil || len(content.Representations) == 0 {
		return nil
	}
	defaultMedia := strings.ToLower(strings.TrimSpace(content.DefaultMediaType))
	// Prefer the Registry-selected DefaultMediaType when present.
	if defaultMedia != "" {
		for i := range content.Representations {
			// Exact case-insensitive media type match honors Registry's deterministic selection.
			if strings.ToLower(strings.TrimSpace(content.Representations[i].MediaType)) == defaultMedia {
				return &content.Representations[i]
			}
		}
	}
	// Next prefer JSON or vendor +json representations carrying a schema projection.
	for i := range content.Representations {
		rep := &content.Representations[i]
		// Match application/json and structured vendor +json media types first.
		if isJSONMediaType(rep.MediaType) && (rep.Schema != nil || rep.ItemSchema != nil) {
			return rep
		}
	}
	// Fall back to the first representation carrying any schema projection.
	for i := range content.Representations {
		rep := &content.Representations[i]
		// Select the first schema-bearing non-JSON representation (such as form or binary).
		if rep.Schema != nil || rep.ItemSchema != nil {
			return rep
		}
	}
	return nil
}

// buildSurgicalOutputSchema converts the primary 2xx (or default) response schema to JSON Schema.
func buildSurgicalOutputSchema(detail *api.ServiceOperationDetail) map[string]any {
	return buildSurgicalOutputSchemaWithDefs(detail, nil)
}

// buildSurgicalOutputSchemaWithDefs converts the primary 2xx (or default) response schema to JSON Schema
// and attaches any transitively referenced shared definitions under "$defs".
func buildSurgicalOutputSchemaWithDefs(
	detail *api.ServiceOperationDetail,
	sharedDefs map[string]api.ServiceRuntimeSchemaContract,
) map[string]any {
	resp := selectPrimarySuccessResponse(detail.Responses)
	// Return nil (rendered as unknown) when no success response contract exists.
	if resp == nil {
		return nil
	}
	rep := selectPrimaryResponseRepresentation(resp)
	// Return nil when the chosen response declares no schema-bearing media representation.
	if rep == nil {
		return nil
	}
	outSchema := representationSchemaToJSONSchema(rep.Schema, rep.ItemSchema)
	// Attach transitive shared definitions when a valid response schema is present.
	if outSchema != nil {
		attachSharedSchemaDefinitions(outSchema, sharedDefs)
	}
	return outSchema
}

// selectPrimarySuccessResponse picks the primary 2xx response contract (preferring numeric 2xx ascending,
// then 2XX range, then default) that carries at least one schema-bearing representation.
func selectPrimarySuccessResponse(responses map[string]api.ServiceRuntimeResponseContract) *api.ServiceRuntimeResponseContract {
	// Guard against operations with no response definitions.
	if len(responses) == 0 {
		return nil
	}
	numeric2xx := make([]string, 0, len(responses))
	range2xx := make([]string, 0, 1)
	hasDefault := false
	for status := range responses {
		trimmed := strings.TrimSpace(status)
		// Partition status keys into exact numeric 2xx, wildcard 2XX, and default buckets.
		switch {
		case len(trimmed) == 3 && trimmed[0] == '2' && trimmed[1] >= '0' && trimmed[1] <= '9' && trimmed[2] >= '0' && trimmed[2] <= '9':
			numeric2xx = append(numeric2xx, status)
		case strings.EqualFold(trimmed, "2XX"):
			range2xx = append(range2xx, status)
		case strings.EqualFold(trimmed, "default"):
			hasDefault = true
		}
	}
	sort.Strings(numeric2xx)
	sort.Strings(range2xx)
	ordered := append(numeric2xx, range2xx...)
	// Consider the OpenAPI "default" response only if no 2xx response yields a schema.
	if hasDefault {
		ordered = append(ordered, "default")
	}
	for _, status := range ordered {
		candidate, exists := responses[status]
		// Skip case-mismatched default lookup when key differs in casing.
		if !exists {
			continue
		}
		// Pick the first success status that actually declares a schema-bearing representation (skipping empty 204 when 200 exists).
		if selectPrimaryResponseRepresentation(&candidate) != nil {
			copyResp := candidate
			return &copyResp
		}
	}
	return nil
}

// selectPrimaryResponseRepresentation prefers JSON/+json media representations before falling back to the first schema.
func selectPrimaryResponseRepresentation(resp *api.ServiceRuntimeResponseContract) *api.ServiceRuntimeResponseRepresentation {
	// Guard against nil or empty response contracts.
	if resp == nil || len(resp.Representations) == 0 {
		return nil
	}
	for i := range resp.Representations {
		rep := &resp.Representations[i]
		// Prefer application/json and structured +json response schemas first.
		if isJSONMediaType(rep.MediaType) && (rep.Schema != nil || rep.ItemSchema != nil) {
			return rep
		}
	}
	for i := range resp.Representations {
		rep := &resp.Representations[i]
		// Fall back to the first schema-bearing non-JSON response representation.
		if rep.Schema != nil || rep.ItemSchema != nil {
			return rep
		}
	}
	return nil
}

// representationSchemaToJSONSchema converts a representation's Registry SchemaContract into JSON Schema,
// preferring SchemaContract.Raw (with normalized #/$defs/ pointers) and falling back to SchemaContract.Projection.
func representationSchemaToJSONSchema(schema, itemSchema *api.ServiceRuntimeSchemaContract) map[string]any {
	// Prefer primary schema contract over streaming item schema when present.
	if schema != nil {
		// Decode Raw JSON Schema when available, otherwise fall back to Projection (including $ref).
		if converted := schemaContractToJSONSchema(schema); converted != nil {
			return converted
		}
	}
	// Wrap item_schema contracts (such as JSON Lines or SSE item contracts) as an array of items.
	if itemSchema != nil {
		// Decode item schema contract and hoist any local $defs to the outer array root so pointers stay valid.
		if elem := schemaContractToJSONSchema(itemSchema); elem != nil {
			elemClean, hoisted := hoistLocalSchemaDefs(elem, nil)
			arr := map[string]any{
				"type":  "array",
				"items": elemClean,
			}
			// Preserve hoisted local $defs at the root of the array schema.
			if len(hoisted) > 0 {
				arr["$defs"] = hoisted
			}
			return arr
		}
	}
	return nil
}

// schemaContractToJSONSchema converts a ServiceRuntimeSchemaContract to a JSON Schema map,
// preferring Raw (rewriting "#/components/schemas/<Name>" to "#/$defs/<Name>") and falling back to Projection.
func schemaContractToJSONSchema(contract *api.ServiceRuntimeSchemaContract) map[string]any {
	// Nil contracts carry no schema structure.
	if contract == nil {
		return nil
	}
	// Prefer SchemaContract.Raw when present so enums, consts, combinators, nullability, and $refs survive intact.
	if len(contract.Raw) > 0 {
		var rawObj map[string]any
		// Use decoded Raw object whenever it unmarshals cleanly as a non-empty JSON Schema object.
		if json.Unmarshal(contract.Raw, &rawObj) == nil && len(rawObj) > 0 {
			if normalized, ok := normalizeRawJSONSchemaNode(rawObj, 0).(map[string]any); ok && len(normalized) > 0 {
				return normalized
			}
		}
	}
	return runtimeSchemaToJSONSchema(contract.Projection, 0)
}

// normalizeSchemaRefPointer rewrites OpenAPI "#/components/schemas/<Name>" pointers onto canonical "#/$defs/<Name>".
func normalizeSchemaRefPointer(ref string) string {
	trimmed := strings.TrimSpace(ref)
	// Rewrite OpenAPI component pointers so all shared definitions resolve uniformly from root["$defs"].
	if strings.HasPrefix(trimmed, "#/components/schemas/") {
		return "#/$defs/" + strings.TrimPrefix(trimmed, "#/components/schemas/")
	}
	return trimmed
}

// normalizeRawJSONSchemaNode deep-copies a decoded JSON Schema value while rewriting "#/components/schemas/..." refs to "#/$defs/...".
func normalizeRawJSONSchemaNode(node any, depth int) any {
	// Bound recursion depth identically to runtimeSchemaToJSONSchema so pathological documents stay bounded.
	if depth > maxSurgicalSchemaDepth+4 || node == nil {
		return nil
	}
	// Normalize JSON objects and arrays recursively while passing primitive values through unchanged.
	switch typed := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, val := range typed {
			// Rewrite JSON Schema $ref string targets onto canonical #/$defs/<Name> pointers.
			if key == "$ref" {
				if refStr, isStr := val.(string); isStr {
					out["$ref"] = normalizeSchemaRefPointer(refStr)
					continue
				}
			}
			// Normalize property/definition maps value-by-value without treating user property names as JSON Schema keywords.
			if key == "properties" || key == "$defs" || key == "definitions" {
				if subMap, isMap := val.(map[string]any); isMap {
					normSub := make(map[string]any, len(subMap))
					for subKey, subVal := range subMap {
						normSub[subKey] = normalizeRawJSONSchemaNode(subVal, depth+1)
					}
					out[key] = normSub
					continue
				}
			}
			out[key] = normalizeRawJSONSchemaNode(val, depth+1)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, elem := range typed {
			out[i] = normalizeRawJSONSchemaNode(elem, depth+1)
		}
		return out
	default:
		return node
	}
}

// runtimeSchemaToJSONSchema recursively translates a Registry ServiceRuntimeSchema projection into a JSON Schema map.
func runtimeSchemaToJSONSchema(schema api.ServiceRuntimeSchema, depth int) map[string]any {
	// Bound recursion depth identically to cataloggen so pathological schemas degrade cleanly to unknown.
	if depth > maxSurgicalSchemaDepth {
		return nil
	}
	ref := normalizeSchemaRefPointer(schema.Ref)
	// Treat completely empty projection structs (including no $ref) as unconstrained (unknown).
	if ref == "" && schema.Type == "" && len(schema.Properties) == 0 && schema.Items == nil && schema.AdditionalProperties == nil && len(schema.Required) == 0 {
		return nil
	}
	out := make(map[string]any)
	// Emit normalized local $ref pointer when projected so named GraphQL/OpenAPI types resolve via $defs.
	if ref != "" {
		out["$ref"] = ref
	}
	// Preserve explicit JSON Schema primitive/composite type when supplied.
	if schema.Type != "" {
		out["type"] = schema.Type
	}
	// Preserve optional JSON Schema format annotations when supplied.
	if schema.Format != "" {
		out["format"] = schema.Format
	}
	// Convert nested object properties recursively.
	if len(schema.Properties) > 0 {
		props := make(map[string]any, len(schema.Properties))
		for key, prop := range schema.Properties {
			child := runtimeSchemaToJSONSchema(prop, depth+1)
			// Unconstrained property projections emit an empty schema object (rendered as unknown).
			if child == nil {
				child = map[string]any{}
			}
			props[key] = child
		}
		out["properties"] = props
		// Infer object type when properties exist on a projection omitting explicit "type" and "$ref".
		if schema.Type == "" && ref == "" {
			out["type"] = "object"
		}
	}
	// Copy required property names sorted deterministically.
	if len(schema.Required) > 0 {
		sortedReq := append([]string(nil), schema.Required...)
		sort.Strings(sortedReq)
		reqAny := make([]any, len(sortedReq))
		for i, name := range sortedReq {
			reqAny[i] = name
		}
		out["required"] = reqAny
	}
	// Convert array item schemas recursively.
	if schema.Items != nil {
		itemSchema := runtimeSchemaToJSONSchema(*schema.Items, depth+1)
		// Unconstrained array item projections emit an empty schema object (rendered as unknown[]).
		if itemSchema == nil {
			itemSchema = map[string]any{}
		}
		out["items"] = itemSchema
		// Infer array type when items exist on a projection omitting explicit "type" and "$ref".
		if schema.Type == "" && ref == "" {
			out["type"] = "array"
		}
	}
	// Convert additionalProperties schema maps recursively.
	if schema.AdditionalProperties != nil {
		addSchema := runtimeSchemaToJSONSchema(*schema.AdditionalProperties, depth+1)
		// Empty additionalProperties projection indicates an open string-keyed object.
		if addSchema == nil {
			out["additionalProperties"] = true
		} else {
			out["additionalProperties"] = addSchema
		}
	}
	return out
}

// isObjectJSONSchema reports whether a JSON Schema map describes an object schema eligible for flat-input property merging.
func isObjectJSONSchema(schema map[string]any) bool {
	// Nil schemas cannot represent object payloads.
	if schema == nil {
		return false
	}
	// Explicit type == "object" always identifies an object schema even when properties is empty or omitted.
	if typ, ok := schema["type"].(string); ok && typ == "object" {
		return true
	}
	// Reject schemas declaring an explicit non-object scalar or array type.
	if typ, hasType := schema["type"].(string); hasType && typ != "" && typ != "object" {
		return false
	}
	// Combinators, enums, consts, or unresolved $refs without type:"object" are not plain flattenable object schemas.
	if _, hasRef := schema["$ref"]; hasRef {
		return false
	}
	if _, hasProps := schema["properties"]; hasProps {
		return true
	}
	_, hasAddl := schema["additionalProperties"]
	return hasAddl
}

// isExplicitFalseBool reports whether v is the boolean literal false.
func isExplicitFalseBool(v any) bool {
	flag, ok := v.(bool)
	return ok && !flag
}

// hoistLocalSchemaDefs extracts any top-level "$defs" map from schema into dst and returns a shallow copy without "$defs".
func hoistLocalSchemaDefs(schema map[string]any, dst map[string]any) (map[string]any, map[string]any) {
	defs, ok := schema["$defs"].(map[string]any)
	// Return schema unchanged when no local "$defs" block is attached.
	if !ok || len(defs) == 0 {
		return schema, dst
	}
	if dst == nil {
		dst = make(map[string]any, len(defs))
	}
	for k, v := range defs {
		// Preserve earlier local definitions if multiple layers carried the same key.
		if _, exists := dst[k]; !exists {
			dst[k] = v
		}
	}
	cleaned := make(map[string]any, len(schema)-1)
	for k, v := range schema {
		// Strip nested "$defs" because cataloggen resolves "#/$defs/..." strictly from the root schema.
		if k == "$defs" {
			continue
		}
		cleaned[k] = v
	}
	return cleaned, dst
}

// cloneStringAnyMap returns a shallow copy of src.
func cloneStringAnyMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// resolveFlattenableBodySchema follows root "#/$defs/<Name>" references so $ref-backed request body objects
// flatten identically to inline object schemas.
func resolveFlattenableBodySchema(
	bodySchema map[string]any,
	localDefs map[string]any,
	sharedDefs map[string]api.ServiceRuntimeSchemaContract,
) map[string]any {
	current := bodySchema
	visited := make(map[string]bool)
	for current != nil && !isObjectJSONSchema(current) {
		ref, ok := current["$ref"].(string)
		// Stop traversal when the current root is not a canonical #/$defs/ reference.
		if !ok || !strings.HasPrefix(ref, "#/$defs/") {
			return bodySchema
		}
		defName := extractSharedDefName(ref)
		// Guard against empty tokens or cyclic root $ref chains.
		if defName == "" || visited[defName] {
			return bodySchema
		}
		visited[defName] = true
		// Prefer local $defs on the request body document before consulting service-wide shared definitions.
		if localTarget, isMap := localDefs[defName].(map[string]any); isMap && localTarget != nil {
			current = localTarget
			continue
		}
		// Stop when no shared definition dictionary entry matches defName.
		if len(sharedDefs) == 0 {
			return bodySchema
		}
		defContract, exists := sharedDefs[defName]
		if !exists {
			return bodySchema
		}
		current = schemaContractToJSONSchema(&defContract)
	}
	// Return the resolved object schema when found, otherwise keep the original root schema.
	if isObjectJSONSchema(current) {
		return current
	}
	return bodySchema
}

// extractSchemaRequiredNames normalizes JSON Schema "required" lists from either []string or []any.
func extractSchemaRequiredNames(raw any) []string {
	// Accept both Go string slices and JSON-decoded []any arrays.
	switch list := raw.(type) {
	case []string:
		out := make([]string, 0, len(list))
		for _, item := range list {
			// Skip blank property names defensively.
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			// Admit only non-empty string entries from JSON arrays.
			if str, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(str); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	default:
		return nil
	}
}

// attachSharedSchemaDefinitions transitively attaches referenced sharedDefs entries onto schema["$defs"]
// whenever schema references "#/$defs/<Name>".
func attachSharedSchemaDefinitions(
	schema map[string]any,
	sharedDefs map[string]api.ServiceRuntimeSchemaContract,
) {
	// Nothing to attach when the root schema is nil.
	if schema == nil {
		return
	}
	queue := collectSharedDefRefs(schema)
	// Avoid attaching an unused "$defs" key when the schema makes zero "#/$defs/" references.
	if len(queue) == 0 {
		return
	}
	defsMap := make(map[string]any)
	// Preserve any local "$defs" entries already present on the root schema.
	if existing, ok := schema["$defs"].(map[string]any); ok {
		for k, v := range existing {
			defsMap[k] = v
		}
	}
	visited := make(map[string]bool, len(queue))
	added := false
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		// Visit each definition name at most once so recursive schemas terminate cleanly.
		if name == "" || visited[name] {
			continue
		}
		visited[name] = true
		// Keep local definitions authoritative while still scanning them for transitive shared references.
		if localDef, exists := defsMap[name]; exists {
			queue = append(queue, collectSharedDefRefs(localDef)...)
			continue
		}
		// Skip remote lookup when no shared definitions were loaded for this service version.
		if len(sharedDefs) == 0 {
			continue
		}
		defContract, exists := sharedDefs[name]
		// Ignore unknown definition names without inventing placeholder schemas.
		if !exists {
			continue
		}
		defValue := decodeSharedSchemaDefinition(&defContract)
		// Skip empty or unparseable definition contracts defensively.
		if defValue == nil {
			continue
		}
		defsMap[name] = defValue
		added = true
		queue = append(queue, collectSharedDefRefs(defValue)...)
	}
	// Attach "$defs" whenever shared definitions were resolved or local definitions already existed.
	if added || len(defsMap) > 0 {
		schema["$defs"] = defsMap
	}
}

// decodeSharedSchemaDefinition decodes a shared ServiceRuntimeSchemaContract into a normalized JSON Schema map or boolean schema.
func decodeSharedSchemaDefinition(contract *api.ServiceRuntimeSchemaContract) any {
	// Prefer object schema decoding (Raw with normalized refs, or Projection).
	if obj := schemaContractToJSONSchema(contract); obj != nil {
		return obj
	}
	// Support valid boolean JSON Schemas (true/false) in shared dictionaries when present in Raw.
	if contract != nil && len(contract.Raw) > 0 {
		var b bool
		if json.Unmarshal(contract.Raw, &b) == nil {
			return b
		}
	}
	return nil
}

// collectSharedDefRefs recursively collects all "#/$defs/<Name>" target names referenced inside node (excluding root "$defs" entries).
func collectSharedDefRefs(node any) []string {
	var refs []string
	// Traverse JSON Schema maps and slices while ignoring scalar values.
	switch typed := node.(type) {
	case map[string]any:
		// Extract the referenced definition name whenever "$ref" targets "#/$defs/...".
		if refStr, ok := typed["$ref"].(string); ok {
			normalized := normalizeSchemaRefPointer(refStr)
			if strings.HasPrefix(normalized, "#/$defs/") {
				if name := extractSharedDefName(normalized); name != "" {
					refs = append(refs, name)
				}
			}
		}
		for key, child := range typed {
			// Skip already-attached "$defs" buckets; attachSharedSchemaDefinitions scans referenced entries explicitly.
			if key == "$defs" {
				continue
			}
			refs = append(refs, collectSharedDefRefs(child)...)
		}
	case []any:
		for _, item := range typed {
			refs = append(refs, collectSharedDefRefs(item)...)
		}
	}
	return refs
}

// extractSharedDefName extracts and RFC-6901-unescapes the top-level definition key from a "#/$defs/<Name>[/...]" pointer.
func extractSharedDefName(ref string) string {
	// Accept only canonical local shared-definition pointers.
	if !strings.HasPrefix(ref, "#/$defs/") {
		return ""
	}
	rest := strings.TrimPrefix(ref, "#/$defs/")
	token, _, _ := strings.Cut(rest, "/")
	// Empty tokens cannot identify a definition dictionary key.
	if token == "" {
		return ""
	}
	return strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
}

// parameterTypeToJSONSchema maps an OpenAPI parameter type string onto a safe JSON Schema node.
func parameterTypeToJSONSchema(paramType string) map[string]any {
	// Admit only standard JSON Schema type keywords; degrade unknown or omitted types safely to unknown.
	switch strings.ToLower(strings.TrimSpace(paramType)) {
	case "string", "integer", "number", "boolean", "array", "object":
		return map[string]any{"type": strings.ToLower(strings.TrimSpace(paramType))}
	default:
		return map[string]any{}
	}
}

// isJSONMediaType reports whether mediaType is application/json or a structured +json vendor media type.
func isJSONMediaType(mediaType string) bool {
	base := strings.ToLower(strings.TrimSpace(mediaType))
	// Strip optional media type parameters (such as "; charset=utf-8") before matching.
	if semi := strings.IndexByte(base, ';'); semi >= 0 {
		base = strings.TrimSpace(base[:semi])
	}
	return base == "application/json" || strings.HasSuffix(base, "+json")
}
