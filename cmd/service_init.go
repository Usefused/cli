package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// serviceInitOptions captures the starter contract surfaces, Engine target, and module options for `fused-cli service init`.
type serviceInitOptions struct {
	surfaces  map[string]*string
	engine    string
	auth      string
	ownerTeam string
	version   string
}

// serviceInitSurfaceFlags maps CLI flag names onto service(...) `from` protocol shorthand keys in emission order.
var serviceInitSurfaceFlags = []struct {
	flag  string
	kind  string
	usage string
}{
	{"openapi", "openapi", "OpenAPI 3.x spec path or URL"},
	{"swagger2", "swagger2", "Swagger 2.0 spec path or URL"},
	{"graphql", "graphql", "GraphQL SDL path or URL"},
	{"postman", "postman", "Postman collection path or URL"},
	{"google-discovery", "googleDiscovery", "Google Discovery document path or URL"},
	{"a2a", "a2a", "A2A Agent Card path or URL"},
	{"mcp", "mcp", "MCP server URL"},
}

// flagHelpGroup defines one ordered heading and its exact local flag names for grouped command usage output.
type flagHelpGroup struct {
	title string
	flags []string
}

// serviceInitFlagHelpGroups defines the display order and sections for `fused-cli service init --help`.
var serviceInitFlagHelpGroups = []flagHelpGroup{
	{
		title: "API Contract Sources (choose one)",
		flags: []string{"openapi", "swagger2", "graphql", "postman", "google-discovery"},
	},
	{
		title: "Existing Engine Service (alternative to API contract flags)",
		flags: []string{"engine"},
	},
	{
		title: "Agent & MCP Surfaces (optional, standalone or attached to an API contract)",
		flags: []string{"a2a", "mcp"},
	},
	{
		title: "Module Options",
		flags: []string{"auth", "owner-team", "version"},
	},
	{
		title: "Help",
		flags: []string{"help"},
	},
}

// newServiceInitCommand creates `fused-cli service init <service-name>`, the fused/services/*.ts scaffolder.
func newServiceInitCommand() *cobra.Command {
	opts := &serviceInitOptions{surfaces: map[string]*string{}}
	command := &cobra.Command{
		Use:   "init <service-name>",
		Short: "Scaffold a Fused TypeScript service module under fused/services/",
		Long: `Create fused/services/<name>.ts with a single export default service("<name>", { ... })
declaration.

Pass one endpoint contract (--openapi, --graphql, ...) and optionally --a2a and/or --mcp to attach
an Agent Card or MCP server onto the same service version, or pass --engine <slug>[@<version>] to
extend an existing Engine/Registry service with workspace ownership and post-call hooks. Pass
--owner-team <team-slug> to emit declarative team ownership directly in export default service(...).
Local paths are resolved from the project root and written relative to fused/services/. Existing
files are never overwritten.

Next steps: fused-cli service plan <service-name>, then fused-cli service apply <service-name>.`,
		Args: cobra.ExactArgs(1),
		RunE: WithTelemetry("cli.service.init", func(cmd *cobra.Command, args []string) error {
			defer resetLocalCommandFlags(cmd)
			return scaffoldServiceModule(cmd, args[0], opts)
		}),
	}
	bindServiceInitFlags(command, opts)
	command.SetUsageFunc(func(cmd *cobra.Command) error {
		return renderServiceInitUsage(cmd)
	})
	return command
}

// serviceInitCmd is the registered `fused-cli service init` command instance.
var serviceInitCmd = newServiceInitCommand()

// init registers `service init <service-name>` under `fused-cli service`.
func init() {
	serviceCmd.AddCommand(serviceInitCmd)
}

// bindServiceInitFlags attaches the service-module scaffolding flags onto command.
func bindServiceInitFlags(command *cobra.Command, opts *serviceInitOptions) {
	// Ensure the surface map is initialized before storing flag pointers.
	if opts.surfaces == nil {
		opts.surfaces = map[string]*string{}
	}
	for _, spec := range serviceInitSurfaceFlags {
		opts.surfaces[spec.kind] = command.Flags().String(spec.flag, "", spec.usage)
	}
	command.Flags().StringVar(&opts.engine, "engine", "", "Extend an existing Engine/Registry service (for example stripe or stripe@2024-06-20)")
	command.Flags().StringVar(&opts.auth, "auth", "none", "Starter auth scheme: none, bearer, apiKey, oauth2, or oidc")
	command.Flags().StringVar(&opts.ownerTeam, "owner-team", "", "Owning workspace team slug emitted as ownerTeam in export default service(...)")
	command.Flags().StringVar(&opts.version, "version", "", "Optional explicit version pin emitted as version in export default service(...)")
}

// renderServiceInitUsage writes grouped usage sections so API contract flags, surfaces, options, help, and global flags stay clearly separated.
func renderServiceInitUsage(cmd *cobra.Command) error {
	out := cmd.OutOrStderr()
	// UseLine already appends [flags] when flags are registered on the command.
	fmt.Fprintf(out, "Usage:\n  %s\n", cmd.UseLine())
	// Render each logical local flag group in declared order with crisp column alignment.
	if grouped := renderGroupedFlagUsages(cmd, serviceInitFlagHelpGroups); grouped != "" {
		fmt.Fprint(out, grouped)
	}
	// Preserve Cobra's inherited root flags under a dedicated Global Flags section when mounted on RootCmd.
	if cmd.HasAvailableInheritedFlags() {
		fmt.Fprintf(out, "\nGlobal Flags:\n%s", cmd.InheritedFlags().FlagUsages())
	}
	return nil
}

// renderGroupedFlagUsages formats local flags into explicit ordered headings using unsorted pflag sets.
func renderGroupedFlagUsages(cmd *cobra.Command, groups []flagHelpGroup) string {
	// Ensure Cobra's lazy -h/--help flag exists before building grouped flag sets.
	cmd.InitDefaultHelpFlag()
	localFlags := cmd.LocalFlags()
	var b strings.Builder
	assigned := make(map[string]bool)
	for _, group := range groups {
		fs := pflag.NewFlagSet(group.title, pflag.ContinueOnError)
		fs.SortFlags = false
		added := 0
		for _, name := range group.flags {
			flag := localFlags.Lookup(name)
			// Skip absent or hidden flags so optional headings never emit blank entries.
			if flag == nil || flag.Hidden {
				continue
			}
			fs.AddFlag(flag)
			assigned[name] = true
			added++
		}
		// Omit empty groups rather than printing an empty heading.
		if added == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s:\n%s", group.title, fs.FlagUsages())
	}
	// Surface any ungrouped visible local flags defensively so newly added flags are never hidden from help.
	other := pflag.NewFlagSet("Other Flags", pflag.ContinueOnError)
	other.SortFlags = false
	otherCount := 0
	localFlags.VisitAll(func(flag *pflag.Flag) {
		// Include only visible flags not already rendered in one of the explicit groups.
		if !assigned[flag.Name] && !flag.Hidden {
			other.AddFlag(flag)
			otherCount++
		}
	})
	// Append the fallback group only when at least one ungrouped flag exists.
	if otherCount > 0 {
		fmt.Fprintf(&b, "\nOther Flags:\n%s", other.FlagUsages())
	}
	return b.String()
}

// serviceInitSurface is one resolved protocol/location pair destined for the `from` object.
type serviceInitSurface struct {
	kind     string
	location string
}

// scaffoldServiceModule validates flags, resolves spec locations or Engine targets, and writes the module atomically without overwriting.
func scaffoldServiceModule(cmd *cobra.Command, rawName string, opts *serviceInitOptions) error {
	name := strings.TrimSpace(rawName)
	fileName := safeConfigFileName(name)
	// Enforce Fused's canonical lowercase service slug grammar so generated modules always pass plan validation.
	if name == "" || fileName == "" || !configfile.ValidServiceSlug(name) {
		return errors.New("service init requires a valid lowercase service name (for example acme-billing or @acme/billing)")
	}
	auth := strings.TrimSpace(opts.auth)
	// Only starter schemes with a known-good service(...) auth template are offered.
	if auth != "none" && auth != "bearer" && auth != "apiKey" && auth != "oauth2" && auth != "oidc" {
		return fmt.Errorf("--auth must be none, bearer, apiKey, oauth2, or oidc (got %q)", opts.auth)
	}
	ownerTeam := strings.TrimSpace(opts.ownerTeam)
	// Validate optional owning team slug locally before creating any file on disk.
	if ownerTeam != "" && !configfile.ValidTeamSlug(ownerTeam) {
		return fmt.Errorf("--owner-team %q must be a lowercase team slug (for example team-billing)", opts.ownerTeam)
	}
	version := strings.TrimSpace(opts.version)
	// Reject explicit versions containing whitespace or control characters before rendering TypeScript.
	if version != "" && strings.ContainsFunc(version, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("--version %q must not contain whitespace or control characters", opts.version)
	}
	root, err := configfile.ResolveProjectRoot(".")
	// Resolve the project root so running `service init` inside `fused/` never creates nested `fused/fused/`.
	if err != nil {
		return err
	}
	cwd, err := filepath.Abs(".")
	// Capture cwd so local spec paths passed from inside `fused/` (e.g. `specs/stripe.yaml`) resolve accurately.
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	engineRef := strings.TrimSpace(opts.engine)
	var surfaces []serviceInitSurface
	var warnings []string
	// Validate mutually exclusive --engine extension mode separately from spec-contract onboarding flags.
	if engineRef != "" {
		// Engine extensions target an existing Registry service and cannot combine with spec contract or attachment flags.
		if err := validateServiceInitEngineFlags(engineRef, auth, opts.surfaces); err != nil {
			return err
		}
		surfaces = []serviceInitSurface{{kind: configfile.ServiceSourceKindEngine, location: engineRef}}
	} else {
		surfaces, warnings, err = resolveServiceInitSurfaces(root, cwd, name, opts.surfaces)
		// Invalid surface combinations or escaping paths fail before any file is created.
		if err != nil {
			return err
		}
		// GraphQL SDL and introspection responses carry no in-spec version field, so default to "1.0.0" unless --version was set.
		if version == "" && serviceInitHasSurfaceKind(surfaces, "graphql") {
			version = "1.0.0"
		}
	}
	servicesDir := filepath.Join(root, "fused", "services")
	modulePath := filepath.Join(servicesDir, fileName+".ts")
	moduleDisplay := filepath.Join("fused", "services", fileName+".ts")
	content := renderServiceModule(name, version, ownerTeam, auth, surfaces)
	data := []byte(content)
	// Prove the rendered TypeScript satisfies workspace Parse, ParseServiceModuleDecl, and service sync extraction before writing.
	validator := func(candidate []byte) error {
		// Reject any generated module that fails workspace parsing before writing to disk.
		if _, parseErr := configfile.Parse(candidate, moduleDisplay); parseErr != nil {
			return parseErr
		}
		// Reject any generated module that fails single-declaration static parsing.
		if _, declErr := configfile.ParseServiceModuleDecl(candidate, filepath.ToSlash(moduleDisplay)); declErr != nil {
			return declErr
		}
		_, extractErr := configfile.ExtractAndValidateServiceSources([]configfile.ServiceSourceFile{{
			Path:    filepath.ToSlash(moduleDisplay),
			Content: string(candidate),
		}})
		return extractErr
	}
	created, err := createServiceModuleIfMissing(modulePath, data, 0o644, validator)
	// Only genuine validation or I/O failures abort; an existing module is reported as skipped.
	if err != nil {
		return err
	}
	recordAppliedChangeIf(cmd.Context(), cmd.CommandPath(), "service_module", created)
	out := cmd.OutOrStdout()
	// Authored modules are never overwritten, so a rerun is an explicit, visible no-op.
	if !created {
		fmt.Fprintf(out, "Skipped existing %s\n", moduleDisplay)
		return nil
	}
	// Materialize local ambient `@fused/services` declarations and fused/tsconfig.json so IDEs resolve imports immediately.
	support, err := ensureServiceSupportFiles(modulePath)
	// Surface type installation failures explicitly so authors do not land in an untyped workspace.
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Created %s\n", moduleDisplay)
	// Report installed `@fused/services` declaration path cleanly when created or refreshed.
	if support.typesWritten {
		fmt.Fprintf(out, "Installed @fused/services types at %s\n", relativeDisplayPath(root, support.typesPath))
	}
	// Report fused/tsconfig.json creation only when freshly scaffolded.
	if support.tsconfigCreated {
		fmt.Fprintf(out, "Created %s\n", relativeDisplayPath(root, support.tsconfigPath))
	}
	for _, warning := range warnings {
		fmt.Fprintf(out, "Warning: %s\n", warning)
	}
	fmt.Fprintln(out, "Next steps:")
	nextTarget := formatGrantInitNextStepArg(name)
	fmt.Fprintf(out, "  fused-cli service plan %s\n", nextTarget)
	fmt.Fprintf(out, "  fused-cli service apply %s\n", nextTarget)
	return nil
}

// validateServiceInitEngineFlags ensures --engine is valid and not combined with spec contract flags or auth overlays.
func validateServiceInitEngineFlags(engineRef, auth string, surfaces map[string]*string) error {
	for _, spec := range serviceInitSurfaceFlags {
		// Reject any spec or surface flag paired with --engine because Engine extensions do not upload contracts.
		if ptr := surfaces[spec.kind]; ptr != nil && strings.TrimSpace(*ptr) != "" {
			return fmt.Errorf("--engine cannot be combined with --%s", spec.flag)
		}
	}
	// Auth overlays belong to spec imports, never extensions of an already-registered Engine service.
	if auth != "none" {
		return errors.New("--engine cannot be combined with --auth")
	}
	slug := engineRef
	version := ""
	// Scoped `@org/name[@version]` places the optional version delimiter after the scope slash; plain slugs split on '@'.
	if strings.HasPrefix(engineRef, "@") {
		slashIdx := strings.IndexByte(engineRef, '/')
		// Scoped Engine refs require both a scope prefix and a service name after '/'.
		if slashIdx <= 1 || slashIdx >= len(engineRef)-1 {
			return fmt.Errorf("--engine %q must be a valid service reference (for example stripe, stripe@2024-06-20, or @acme/billing)", engineRef)
		}
		// Split optional `@<version>` after the scoped name segment.
		if atOffset := strings.IndexByte(engineRef[slashIdx+1:], '@'); atOffset >= 0 {
			splitAt := slashIdx + 1 + atOffset
			slug = engineRef[:splitAt]
			version = engineRef[splitAt+1:]
			// Reject trailing `@` or extra `@` separators in the version suffix.
			if version == "" || strings.Contains(version, "@") {
				return fmt.Errorf("--engine %q has an invalid version suffix", engineRef)
			}
		}
	} else if s, v, hasAt := strings.Cut(engineRef, "@"); hasAt {
		// Reject trailing `@` or extra `@` separators on plain Engine service refs.
		if v == "" || strings.Contains(v, "@") {
			return fmt.Errorf("--engine %q has an invalid version suffix", engineRef)
		}
		slug = s
		version = v
	}
	// Target base slug must satisfy Fused's canonical lowercase service slug grammar.
	if !configfile.ValidServiceSlug(slug) {
		return fmt.Errorf("--engine %q must reference a valid lowercase service slug", engineRef)
	}
	// Reject whitespace or control runes in optional version pins before rendering TypeScript.
	if version != "" && strings.ContainsFunc(version, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("--engine %q version must not contain whitespace or control characters", engineRef)
	}
	return nil
}

// relativeDisplayPath formats target relative to root when nested inside root, falling back to filepath.ToSlash(target).
func relativeDisplayPath(root, target string) string {
	rel, err := filepath.Rel(root, target)
	// Keep relative slash-normalized paths readable when target resides inside project root.
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(target)
}

// createServiceModuleIfMissing atomically creates path only when absent, returning (false, nil) if path already exists.
func createServiceModuleIfMissing(targetPath string, data []byte, mode fs.FileMode, validate contentValidator) (bool, error) {
	// Reject invalid generated content before creating directories or checking disk state.
	if validate != nil {
		if err := validate(data); err != nil {
			return false, fmt.Errorf("refusing to create %s with invalid content: %w", targetPath, err)
		}
	}
	// Return a clean skip when any file, directory, or symlink already occupies targetPath.
	if _, err := os.Lstat(targetPath); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("inspect %s: %w", targetPath, err)
	}
	temp, err := createSiblingTemp(targetPath, mode.Perm())
	// Propagate directory creation or temporary-file errors before linking.
	if err != nil {
		return false, err
	}
	tempPath := temp.Name()
	defer func() { _ = os.Remove(tempPath) }()
	// Flush content durably before publishing via hard link.
	if err := writeAndSyncTemp(temp, data); err != nil {
		return false, err
	}
	// Hard-link publication fails atomically with os.IsExist if a concurrent creator won the race.
	if err := os.Link(tempPath, targetPath); err != nil {
		// Treat a concurrent creation race identically to an already-existing file.
		if os.IsExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("create %s: %w", targetPath, err)
	}
	syncDirectory(filepath.Dir(targetPath))
	return true, nil
}

// resolveServiceInitSurfaces enforces the multi-surface rule (at most one endpoint contract; a2a/mcp only attach
// onto it unless used alone) and rewrites local paths relative to fused/services/.
func resolveServiceInitSurfaces(projectRoot, cwd, name string, flags map[string]*string) ([]serviceInitSurface, []string, error) {
	var surfaces []serviceInitSurface
	var warnings []string
	endpoints, attachable := 0, 0
	for _, spec := range serviceInitSurfaceFlags {
		raw := strings.TrimSpace(*flags[spec.kind])
		// Unset flags contribute no surface.
		if raw == "" {
			continue
		}
		location, warning, err := serviceInitLocation(projectRoot, cwd, raw)
		// Escaping or malformed paths are rejected here because service sync would refuse them later anyway.
		if err != nil {
			return nil, nil, fmt.Errorf("--%s: %w", spec.flag, err)
		}
		// Missing local specs are allowed (scaffold first, add the spec later) but called out.
		if warning != "" {
			warnings = append(warnings, warning)
		}
		// Count endpoint vs attachable surfaces to mirror service(...) multi-surface validation.
		if spec.kind == "a2a" || spec.kind == "mcp" {
			attachable++
		} else {
			endpoints++
		}
		surfaces = append(surfaces, serviceInitSurface{kind: spec.kind, location: location})
	}
	// Two endpoint contracts cannot share one service version.
	if endpoints > 1 {
		return nil, nil, errors.New("pass at most one endpoint contract flag (--openapi, --swagger2, --graphql, --postman, --google-discovery)")
	}
	// A2A and MCP can stand alone, but together they need an endpoint contract version to attach onto.
	if endpoints == 0 && attachable > 1 {
		return nil, nil, errors.New("--a2a and --mcp together require an endpoint contract flag such as --openapi to attach onto")
	}
	// With no flags at all, emit a conventional OpenAPI placeholder the author can fill in.
	if len(surfaces) == 0 {
		placeholder := "../specs/" + safeConfigFileName(name) + ".yaml"
		surfaces = append(surfaces, serviceInitSurface{kind: "openapi", location: placeholder})
		warnings = append(warnings, fmt.Sprintf("no contract flag given; add your spec at fused/specs/%s.yaml or edit the from object", safeConfigFileName(name)))
	}
	return surfaces, warnings, nil
}

// serviceInitLocation passes URLs through and converts local paths (resolved from cwd against projectRoot)
// into fused/services/-relative POSIX paths, matching how plan/apply and service sync resolve local specs.
func serviceInitLocation(projectRoot, cwd, raw string) (string, string, error) {
	// Remote specs are imported by Registry directly and need no rewriting.
	if configfile.IsHTTPURL(raw) {
		return raw, "", nil
	}
	// Absolute paths would break once the project is cloned elsewhere, and plan/apply rejects them.
	if filepath.IsAbs(raw) || configfile.IsWindowsAbsPath(raw) {
		return "", "", fmt.Errorf("spec path %q must be relative to the project root", raw)
	}
	cleanRaw := path.Clean(filepath.ToSlash(raw))
	absSpec := filepath.Join(cwd, filepath.FromSlash(cleanRaw))
	// When invoked inside `fused/`, also honor project-root-relative `fused/...` paths if not present under cwd.
	if cwd != projectRoot && (cleanRaw == "fused" || strings.HasPrefix(cleanRaw, "fused/")) {
		if _, err := os.Stat(absSpec); err != nil {
			absSpec = filepath.Join(projectRoot, filepath.FromSlash(cleanRaw))
		}
	}
	relFromRoot, err := filepath.Rel(projectRoot, absSpec)
	// Paths escaping the project root cannot be read by Fused's root-confined spec loader.
	if err != nil || relFromRoot == ".." || strings.HasPrefix(relFromRoot, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("spec path %q escapes the project root", raw)
	}
	projectRel := filepath.ToSlash(relFromRoot)
	rel, err := filepath.Rel(filepath.Join(projectRoot, "fused", "services"), absSpec)
	// Rel only fails on mismatched volumes, handled defensively for cross-platform safety.
	if err != nil {
		return "", "", fmt.Errorf("resolve spec path %q: %w", raw, err)
	}
	warning := ""
	// Missing specs are allowed so authors can scaffold first, but service plan/apply will fail until the file exists.
	if _, statErr := os.Stat(absSpec); statErr != nil {
		warning = fmt.Sprintf("spec %s does not exist yet; fused-cli service plan will fail until it is added", projectRel)
	}
	return filepath.ToSlash(rel), warning, nil
}

// serviceInitHasSurfaceKind reports whether any resolved surface matches targetKind.
func serviceInitHasSurfaceKind(surfaces []serviceInitSurface, targetKind string) bool {
	for _, surface := range surfaces {
		// Match canonical surface kind identifiers so protocol-specific defaults stay exact.
		if surface.kind == targetKind {
			return true
		}
	}
	return false
}

// renderServiceModule emits a single-declaration TypeScript service module (`export default service("<name>", { ... })`).
func renderServiceModule(name, version, ownerTeam, auth string, surfaces []serviceInitSurface) string {
	schemePrefix := strings.ReplaceAll(safeConfigFileName(name), "-", "_")
	isEngine := len(surfaces) == 1 && surfaces[0].kind == configfile.ServiceSourceKindEngine
	var b strings.Builder
	// Import the declarative `auth` builders only when scaffolding a non-empty starter auth scheme.
	if auth != "none" {
		b.WriteString("import { auth, service } from \"@fused/services\";\n")
	} else {
		b.WriteString("import { service } from \"@fused/services\";\n")
	}
	// Keep optional policy/PII builder imports commented so fresh scaffolds stay free of unused-import warnings until enabled.
	b.WriteString("// import { paginate, rateLimit, retry, usePii } from \"@fused/services\";\n\n")
	// Tailor the header comment to distinguish Engine service extensions from spec-backed contract onboarding.
	if isEngine {
		fmt.Fprintf(&b, "// Extend the existing Engine service %s with workspace ownership and execution policies.\n", surfaces[0].location)
	} else {
		fmt.Fprintf(&b, "// Onboard %s; `fused-cli service plan %s` and `fused-cli service apply %s` import the contract and configure workspace policy.\n", name, name, name)
		// Multi-surface sources get an explicit note so authors know attachments share one service version.
		if len(surfaces) > 1 {
			b.WriteString("// The A2A Agent Card / MCP surfaces attach onto the endpoint contract's service version.\n")
		}
	}
	fmt.Fprintf(&b, "export default service(%s, {\n", strconv.Quote(name))
	// Emit version pin when --version was passed or defaulted for versionless contracts such as GraphQL SDL.
	if version != "" {
		fmt.Fprintf(&b, "  version: %s,\n", strconv.Quote(version))
	}
	// Emit declarative ownerTeam only when --owner-team was specified.
	if ownerTeam != "" {
		fmt.Fprintf(&b, "  ownerTeam: %s,\n", strconv.Quote(ownerTeam))
	}
	b.WriteString("  from: {")
	for i, surface := range surfaces {
		// Separate multiple surfaces with commas inside the single-line from object.
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, " %s: %s", surface.kind, strconv.Quote(surface.location))
	}
	b.WriteString(" },\n")
	b.WriteString(renderServiceInitAuth(auth, schemePrefix))
	b.WriteString(renderServiceInitCommentedPolicies())
	b.WriteString("});\n")
	return b.String()
}

// renderServiceInitCommentedPolicies returns a commented-out starter block demonstrating cache, executionPolicy builders, and after() PII hooks.
func renderServiceInitCommentedPolicies() string {
	return `  // Uncomment (along with the builder import above) to configure caching, timeouts, rate limits, retries, pagination, or PII rules:
  // cache: { ttl: "5m", stale: "10m" },
  // executionPolicy: {
  //   timeout: "30s",
  //   rateLimit: rateLimit.fixedWindow({ limit: 300, window: "1m", per: "account" }),
  //   retry: [
  //     retry.on([429, "5xx"], {
  //       methods: ["GET", "HEAD"],
  //       maxAttempts: 3,
  //       backoff: { strategy: "exponential", base: "250ms", max: "5s", jitter: "100ms" },
  //     }),
  //   ],
  //   pagination: paginate.cursor({
  //     param: "query.cursor",
  //     items: "$.items",
  //     next: "$.next_cursor",
  //     limits: { maxPages: 100, maxItems: 10_000, maxBytes: "16mb", maxDuration: "2m" },
  //   }),
  // },
  // after() {
  //   usePii({ fields: { "$.customerEmail": true } });
  // },
`
}

// renderServiceInitAuth returns the starter `auth.*(...)` block for service(...) (empty for --auth none).
func renderServiceInitAuth(auth, schemePrefix string) string {
	switch auth {
	case "bearer":
		// Bearer tokens come from the bucket at runtime; only the scheme shape is declared here.
		return "  auth: auth.bearer(),\n"
	case "apiKey":
		// TODO marker: providers differ on the header name, so the author must confirm it.
		return "  // TODO: confirm the provider's API key header name.\n  auth: auth.apiKey({ in: \"header\", paramName: \"X-Api-Key\" }),\n"
	case "oauth2":
		// Placeholder endpoints must be replaced before plan/apply; they are marked so review catches them.
		return fmt.Sprintf(`  // TODO: replace the placeholder OAuth2 endpoints and scopes with the provider's values.
  auth: auth.oauth2({
    name: %s,
    pkceRequired: true,
    flows: {
      authorizationCode: {
        authorizationUrl: "https://auth.example.com/oauth/authorize",
        tokenUrl: "https://auth.example.com/oauth/token",
        scopes: { read: "Read access" },
      },
    },
  }),
`, strconv.Quote(schemePrefix+"_oauth"))
	case "oidc":
		// Placeholder issuerUrl must be replaced with the provider's issuer or openIdConnectUrl before plan/apply.
		return fmt.Sprintf(`  // TODO: replace the placeholder OIDC issuerUrl with the provider's issuer or openIdConnectUrl.
  auth: auth.oidc({
    name: %s,
    issuerUrl: "https://auth.example.com",
  }),
`, strconv.Quote(schemePrefix+"_oidc"))
	default:
		// --auth none declares no scheme; the imported spec's own security schemes still apply.
		return ""
	}
}
