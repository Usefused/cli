package cmd

import (
	"bytes"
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

// surgicalOperationRef represents one validated `<service>:<operation>` target for surgical sync.
type surgicalOperationRef struct {
	CallID      string
	ServiceSlug string
	Operation   string
}

// surgicalSyncClient abstracts the control-plane API calls required for surgical workspace sync.
type surgicalSyncClient interface {
	ListWorkspaceServices(names ...string) ([]api.WorkspaceService, error)
	ServiceOperations(serviceID, version string) ([]api.Integration, error)
	GetServiceOperation(serviceID, version, operationName string, options api.ServiceOperationDetailOptions) (*api.ServiceOperationDetail, error)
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

// parseSurgicalOperationRef validates one concrete `<service>:<operation>` identifier fail-closed.
func parseSurgicalOperationRef(raw string) (surgicalOperationRef, error) {
	trimmed := strings.TrimSpace(raw)
	// Reject empty strings, wildcards, and control/whitespace characters before splitting.
	if trimmed == "" || hasWhitespaceOrControl(trimmed) {
		return surgicalOperationRef{}, fmt.Errorf("invalid operation %q: expected <service>:<operation>", raw)
	}
	// Surgical sync fetches exact operations and never expands wildcards into full service specs.
	if strings.Contains(trimmed, "*") {
		return surgicalOperationRef{}, fmt.Errorf("invalid operation %q: wildcards are not allowed in surgical sync", raw)
	}
	serviceSlug, opName, hasColon := strings.Cut(trimmed, ":")
	// Require exactly one `<service>:<operation>` delimiter with non-empty service and operation segments.
	if !hasColon || serviceSlug == "" || opName == "" || strings.Contains(opName, ":") {
		return surgicalOperationRef{}, fmt.Errorf("invalid operation %q: expected <service>:<operation>", raw)
	}
	// Validate service slug against Fused's canonical plain or `@provider/slug` grammar.
	if !configfile.ValidServiceSlug(serviceSlug) {
		return surgicalOperationRef{}, fmt.Errorf("invalid service slug %q in operation %q", serviceSlug, raw)
	}
	// Bound operation name length to match Fused catalog limits.
	if len(opName) > 128 {
		return surgicalOperationRef{}, fmt.Errorf("operation name %q exceeds maximum length", opName)
	}
	return surgicalOperationRef{
		CallID:      serviceSlug + ":" + opName,
		ServiceSlug: serviceSlug,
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

// resolvedSurgicalService caches the resolved immutable service ID and active version for one workspace slug.
type resolvedSurgicalService struct {
	serviceID string
	version   string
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

	descriptors := make([]api.CatalogOperationDescriptor, len(refs))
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
			descriptors[i] = catalogDescriptorFromOperationDetail(opRef.ServiceSlug, detail)
		}(idx, ref)
	}
	wg.Wait()
	for _, fetchErr := range fetchErrs {
		// Fail closed on the first missing or unreadable operation so partial declarations are never published.
		if fetchErr != nil {
			return nil, fetchErr
		}
	}
	return &api.CatalogResponse{
		SchemaVersion: "1",
		Operations:    descriptors,
		Events:        []api.CatalogEventDescriptor{},
	}, nil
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
			serviceID: svc.ServiceID,
			version:   version,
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

// catalogDescriptorFromOperationDetail converts a Registry ServiceOperationDetail into a flat CatalogOperationDescriptor.
func catalogDescriptorFromOperationDetail(serviceSlug string, detail *api.ServiceOperationDetail) api.CatalogOperationDescriptor {
	inputSchema, inputOptional := buildSurgicalInputSchema(detail)
	outputSchema := buildSurgicalOutputSchema(detail)
	return api.CatalogOperationDescriptor{
		Operation:     serviceSlug + ":" + detail.Name,
		Kind:          "service",
		Target:        serviceSlug,
		Version:       detail.Version,
		Description:   strings.TrimSpace(detail.Description),
		InputSchema:   inputSchema,
		OutputSchema:  outputSchema,
		InputOptional: inputOptional,
	}
}

// buildSurgicalInputSchema merges operation parameters and primary request-body projection properties
// into Fused's flat operation input JSON Schema.
func buildSurgicalInputSchema(detail *api.ServiceOperationDetail) (map[string]any, *bool) {
	properties := make(map[string]any)
	requiredSet := make(map[string]bool)

	// Merge request body schema projection first so rich object schemas are preserved alongside scalar params.
	if detail.RequestContent != nil {
		mergeRequestContentIntoInput(detail.RequestContent, properties, requiredSet)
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

	// Operations taking neither parameters nor request body emit an optional empty closed object schema.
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
	rep := selectPrimaryRequestRepresentation(content)
	// Skip body merging when no representation declares a schema projection.
	if rep == nil {
		return
	}
	bodySchema := representationSchemaToJSONSchema(rep.Schema, rep.ItemSchema)
	// Fall back to a payload parameter placeholder when a representation has no structured projection.
	if bodySchema == nil {
		return
	}
	// Flatten object-shaped body properties directly into the top-level flat operation input object.
	if bodyProps, ok := bodySchema["properties"].(map[string]any); ok && len(bodyProps) > 0 {
		for propName, propSchema := range bodyProps {
			properties[propName] = propSchema
		}
		// Promote body-required properties to top-level required fields when the request body itself is required.
		if content.Required {
			// Copy each required property name declared on the body object projection.
			if rawReq, ok := bodySchema["required"].([]any); ok {
				for _, item := range rawReq {
					// Admit only valid string property names from the projection required list.
					if name, isStr := item.(string); isStr && name != "" {
						requiredSet[name] = true
					}
				}
			}
		}
		return
	}
	payloadParam := strings.TrimSpace(content.PayloadParameter)
	// Default non-object body wrapper parameter to "body" to match Engine request mapping.
	if payloadParam == "" {
		payloadParam = "body"
	}
	properties[payloadParam] = bodySchema
	// Mark the payload parameter required when the request content contract requires a body.
	if content.Required {
		requiredSet[payloadParam] = true
	}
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

// buildSurgicalOutputSchema converts the primary 2xx (or default) response schema projection to JSON Schema.
func buildSurgicalOutputSchema(detail *api.ServiceOperationDetail) map[string]any {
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
	return representationSchemaToJSONSchema(rep.Schema, rep.ItemSchema)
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

// representationSchemaToJSONSchema converts a representation's Registry schema projection (never raw) into JSON Schema.
func representationSchemaToJSONSchema(schema, itemSchema *api.ServiceRuntimeSchemaContract) map[string]any {
	// Prefer primary schema projection over streaming item schema when present.
	if schema != nil {
		// Consume strictly the Registry-owned runtime projection, never reinterpreting raw schema bytes.
		if converted := runtimeSchemaToJSONSchema(schema.Projection, 0); converted != nil {
			return converted
		}
	}
	// Wrap item_schema projections (such as JSON Lines or SSE item contracts) as an array of items.
	if itemSchema != nil {
		// Consume strictly the Registry-owned item schema projection.
		if elem := runtimeSchemaToJSONSchema(itemSchema.Projection, 0); elem != nil {
			return map[string]any{
				"type":  "array",
				"items": elem,
			}
		}
	}
	return nil
}

// runtimeSchemaToJSONSchema recursively translates a Registry ServiceRuntimeSchema projection into a JSON Schema map.
func runtimeSchemaToJSONSchema(schema api.ServiceRuntimeSchema, depth int) map[string]any {
	// Bound recursion depth identically to cataloggen so pathological schemas degrade cleanly to unknown.
	if depth > maxSurgicalSchemaDepth {
		return nil
	}
	// Treat completely empty projection structs as unconstrained (unknown).
	if schema.Type == "" && len(schema.Properties) == 0 && schema.Items == nil && schema.AdditionalProperties == nil && len(schema.Required) == 0 {
		return nil
	}
	out := make(map[string]any)
	// Preserve explicit JSON Schema primitive/composite type when supplied.
	if schema.Type != "" {
		out["type"] = schema.Type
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
		// Infer object type when properties exist on a projection omitting explicit "type".
		if schema.Type == "" {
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
		// Infer array type when items exist on a projection omitting explicit "type".
		if schema.Type == "" {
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
