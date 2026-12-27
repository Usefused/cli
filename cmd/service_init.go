package cmd

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/spf13/cobra"
)

// serviceInitOptions captures the starter contract surfaces and defaults for `fused-cli service init`.
type serviceInitOptions struct {
	surfaces  map[string]*string
	auth      string
	version   string
	publishAs string
}

// serviceInitSurfaceFlags maps CLI flag names onto defineServiceSource protocol shorthand keys in emission order.
var serviceInitSurfaceFlags = []struct {
	flag  string
	kind  string
	usage string
}{
	{"openapi", "openapi", "OpenAPI 3.x spec path or URL"},
	{"swagger2", "swagger2", "Swagger 2.0 spec path or URL"},
	{"graphql", "graphql", "GraphQL SDL path or URL"},
	{"google-discovery", "googleDiscovery", "Google Discovery document path or URL"},
	{"postman", "postman", "Postman collection path or URL"},
	{"asyncapi", "asyncapi", "AsyncAPI spec path or URL"},
	{"a2a", "a2a", "A2A Agent Card path or URL (attached onto the endpoint contract when one is given)"},
	{"mcp", "mcp", "MCP server URL (attached onto the endpoint contract when one is given)"},
}

// newServiceInitCommand creates `fused-cli service init <name>`, the fused/services/*.ts scaffolder.
func newServiceInitCommand() *cobra.Command {
	opts := &serviceInitOptions{surfaces: map[string]*string{}}
	command := &cobra.Command{
		Use:   "init <service-name>",
		Short: "Scaffold a reusable Fused-as-code service module under fused/services/",
		Long: `Create fused/services/<name>.ts with a defineServiceSource(...) declaration, a reusable
use<Name>() hook, and an export default service(...) that publishes the shared defaults.

Pass one endpoint contract (--openapi, --graphql, ...) and optionally --a2a and/or --mcp to attach
an Agent Card or MCP server onto the same service version. Local paths are resolved from the
project root and written relative to fused/services/. Existing files are never overwritten.

Next steps: fused-cli sync, then fused-cli plan -f fused/services/<name>.ts.`,
		Args: cobra.ExactArgs(1),
		RunE: WithTelemetry("cli.service.init", func(cmd *cobra.Command, args []string) error {
			return scaffoldServiceModule(cmd, args[0], opts)
		}),
	}
	for _, spec := range serviceInitSurfaceFlags {
		opts.surfaces[spec.kind] = command.Flags().String(spec.flag, "", spec.usage)
	}
	command.Flags().StringVar(&opts.auth, "auth", "none", "Starter auth scheme: none, bearer, apiKey, or oauth2")
	command.Flags().StringVar(&opts.version, "version", defaultScaffoldVersion, "Version of the published service(...) module")
	command.Flags().StringVar(&opts.publishAs, "publish-as", "", "Published service(...) name (default <name>-managed)")
	return command
}

// init registers the scaffolder beside the other service subcommands.
func init() {
	serviceCmd.AddCommand(newServiceInitCommand())
}

// serviceInitNamePattern admits Registry-sluggable names (including scoped "@acme/billing") that contain at least
// one letter or digit, so both the module filename and the derived hook identifier are meaningful.
var serviceInitNamePattern = regexp.MustCompile(`^[A-Za-z0-9._@/ -]*[A-Za-z0-9][A-Za-z0-9._@/ -]*$`)

// serviceInitSurface is one resolved protocol/location pair destined for the `from` object.
type serviceInitSurface struct {
	kind     string
	location string
}

// scaffoldServiceModule validates flags, resolves spec locations, and writes the module without overwriting.
func scaffoldServiceModule(cmd *cobra.Command, rawName string, opts *serviceInitOptions) error {
	name := strings.TrimSpace(rawName)
	fileName := safeConfigFileName(name)
	// The service name becomes both the Registry slug and the module filename, so it must sanitize cleanly.
	if name == "" || fileName == "" || !serviceInitNamePattern.MatchString(name) {
		return errors.New("service init requires a valid service name (letters, digits, '.', '_', '-', '@', '/'; at least one letter or digit)")
	}
	auth := strings.TrimSpace(opts.auth)
	// Only starter schemes with a known-good defineServiceSource template are offered.
	if auth != "none" && auth != "bearer" && auth != "apiKey" && auth != "oauth2" {
		return fmt.Errorf("--auth must be none, bearer, apiKey, or oauth2 (got %q)", opts.auth)
	}
	surfaces, warnings, err := resolveServiceInitSurfaces(name, opts.surfaces)
	// Invalid surface combinations or escaping paths fail before any file is created.
	if err != nil {
		return err
	}
	version := strings.TrimSpace(opts.version)
	// Blank versions fall back to the shared scaffold baseline rather than emitting an invalid service().
	if version == "" {
		version = defaultScaffoldVersion
	}
	publishAs := strings.TrimSpace(opts.publishAs)
	// Default the published name away from the imported contract name so the two Registry identities never collide.
	if publishAs == "" {
		publishAs = name + "-managed"
	}
	servicesDir := filepath.Join("fused", "services")
	// Ensure the canonical services root exists before the atomic create.
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", servicesDir, err)
	}
	modulePath := filepath.Join(servicesDir, fileName+".ts")
	content := renderServiceModule(name, publishAs, version, auth, surfaces)
	created, err := createFileIfMissing(modulePath, []byte(content), 0o644)
	// Only genuine I/O failures abort; an existing module is reported as skipped.
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	// Authored modules are never overwritten, so a rerun is an explicit, visible no-op.
	if !created {
		fmt.Fprintf(out, "Skipped existing %s\n", modulePath)
		return nil
	}
	fmt.Fprintf(out, "Created %s\n", modulePath)
	for _, warning := range warnings {
		fmt.Fprintf(out, "Warning: %s\n", warning)
	}
	fmt.Fprintln(out, "Next steps:")
	fmt.Fprintln(out, "  fused-cli sync")
	fmt.Fprintf(out, "  fused-cli plan -f %s --receipt-out %s.service.plan.json\n", filepath.ToSlash(modulePath), fileName)
	return nil
}

// resolveServiceInitSurfaces enforces the multi-surface rule (at most one endpoint contract; a2a/mcp only attach
// onto it unless used alone) and rewrites local paths relative to fused/services/.
func resolveServiceInitSurfaces(name string, flags map[string]*string) ([]serviceInitSurface, []string, error) {
	var surfaces []serviceInitSurface
	var warnings []string
	endpoints, attachable := 0, 0
	for _, spec := range serviceInitSurfaceFlags {
		raw := strings.TrimSpace(*flags[spec.kind])
		// Unset flags contribute no surface.
		if raw == "" {
			continue
		}
		location, warning, err := serviceInitLocation(raw)
		// Escaping or malformed paths are rejected here because sync would refuse them later anyway.
		if err != nil {
			return nil, nil, fmt.Errorf("--%s: %w", spec.flag, err)
		}
		// Missing local specs are allowed (scaffold first, add the spec later) but called out.
		if warning != "" {
			warnings = append(warnings, warning)
		}
		// Count endpoint vs attachable surfaces to mirror defineServiceSource's multi-surface validation.
		if spec.kind == "a2a" || spec.kind == "mcp" {
			attachable++
		} else {
			endpoints++
		}
		surfaces = append(surfaces, serviceInitSurface{kind: spec.kind, location: location})
	}
	// Two endpoint contracts cannot share one service version.
	if endpoints > 1 {
		return nil, nil, errors.New("pass at most one endpoint contract flag (--openapi, --swagger2, --graphql, --google-discovery, --postman, --asyncapi)")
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

// serviceInitLocation passes URLs through and converts project-root-relative local paths into
// fused/services/-relative POSIX paths, matching how sync resolves defineServiceSource locations.
func serviceInitLocation(raw string) (string, string, error) {
	// Remote specs are imported by Registry directly and need no rewriting.
	if configfile.IsHTTPURL(raw) {
		return raw, "", nil
	}
	// Absolute paths would break once the project is cloned elsewhere, and sync rejects them.
	if filepath.IsAbs(raw) || configfile.IsWindowsAbsPath(raw) {
		return "", "", fmt.Errorf("spec path %q must be relative to the project root", raw)
	}
	projectRel := path.Clean(filepath.ToSlash(raw))
	// Paths escaping the project root cannot be read by sync's root-confined spec loader.
	if projectRel == ".." || strings.HasPrefix(projectRel, "../") {
		return "", "", fmt.Errorf("spec path %q escapes the project root", raw)
	}
	rel, err := filepath.Rel(filepath.Join("fused", "services"), filepath.FromSlash(projectRel))
	// Rel only fails on mismatched volumes, which cannot happen for two relative paths but is handled defensively.
	if err != nil {
		return "", "", fmt.Errorf("resolve spec path %q: %w", raw, err)
	}
	warning := ""
	// Missing specs are allowed so authors can scaffold first, but sync will fail until the file exists.
	if _, statErr := os.Stat(filepath.FromSlash(projectRel)); statErr != nil {
		warning = fmt.Sprintf("spec %s does not exist yet; fused-cli sync will fail until it is added", projectRel)
	}
	return filepath.ToSlash(rel), warning, nil
}

// renderServiceModule emits the TypeScript service module: source declaration, reusable hook, and published service.
func renderServiceModule(name, publishAs, version, auth string, surfaces []serviceInitSurface) string {
	pascal := serviceInitPascalCase(name)
	camel := strings.ToLower(pascal[:1]) + pascal[1:]
	schemeName := strings.ReplaceAll(safeConfigFileName(name), "-", "_") + "_oauth"
	var b strings.Builder
	b.WriteString("import { defineServiceSource, service, useService } from \"@fused/services\";\n\n")
	fmt.Fprintf(&b, "// Onboard the %s contract so `fused-cli sync` imports it into the Registry.\n", name)
	// Multi-surface sources get an explicit note so authors know the attachments share one service version.
	if len(surfaces) > 1 {
		b.WriteString("// The A2A Agent Card / MCP surfaces attach onto the endpoint contract's service version.\n")
	}
	fmt.Fprintf(&b, "export const %sSource = defineServiceSource(%s, {\n", camel, strconv.Quote(name))
	b.WriteString("  from: {")
	for i, surface := range surfaces {
		// Separate multiple surfaces with commas inside the single-line from object.
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, " %s: %s", surface.kind, strconv.Quote(surface.location))
	}
	b.WriteString(" },\n")
	b.WriteString(renderServiceInitAuth(auth, schemeName))
	b.WriteString("});\n\n")
	fmt.Fprintf(&b, "// Reusable %s defaults; after `fused-cli sync`, add per-operation policies such as\n", name)
	fmt.Fprintf(&b, "// %s.someOperation.use(cache(\"5m\"), retry(3), timeout(\"15s\")).\n", camel)
	fmt.Fprintf(&b, "export function use%s() {\n", pascal)
	// OAuth2 services select the declared scheme explicitly, matching the useService auth selector contract.
	if auth == "oauth2" {
		fmt.Fprintf(&b, "  const %s = useService(%s, { auth: { type: \"oauth2\", name: %s } });\n", camel, strconv.Quote(name), strconv.Quote(schemeName))
	} else {
		fmt.Fprintf(&b, "  const %s = useService(%s);\n", camel, strconv.Quote(name))
	}
	fmt.Fprintf(&b, "  return %s;\n}\n\n", camel)
	fmt.Fprintf(&b, "// Publish the reusable defaults so other repos can useService(%s).\n", strconv.Quote(publishAs+"@"+serviceInitMajor(version)))
	fmt.Fprintf(&b, "export default service(%s, { version: %s }, () => use%s());\n", strconv.Quote(publishAs), strconv.Quote(version), pascal)
	return b.String()
}

// renderServiceInitAuth returns the starter auth block for defineServiceSource (empty for --auth none).
func renderServiceInitAuth(auth, schemeName string) string {
	switch auth {
	case "bearer":
		// Bearer tokens come from the bucket at runtime; only the scheme shape is declared here.
		return "  auth: { bearer: { scheme: \"bearer\" } },\n"
	case "apiKey":
		// TODO marker: providers differ on the header name, so the author must confirm it.
		return "  // TODO: confirm the provider's API key header name.\n  auth: { apiKey: { in: \"header\", paramName: \"X-Api-Key\" } },\n"
	case "oauth2":
		// Placeholder endpoints must be replaced before sync; they are marked so review catches them.
		return fmt.Sprintf(`  // TODO: replace the placeholder OAuth2 endpoints and scopes with the provider's values.
  auth: {
    oauth2: {
      name: %s,
      pkceRequired: true,
      flows: {
        authorizationCode: {
          authorizationUrl: "https://auth.example.com/oauth/authorize",
          tokenUrl: "https://auth.example.com/oauth/token",
          scopes: { read: "Read access" },
        },
      },
    },
  },
`, strconv.Quote(schemeName))
	default:
		// --auth none declares no scheme; the imported spec's own security schemes still apply.
		return ""
	}
}

// serviceInitPascalCase converts a service name such as "acme-billing" into "AcmeBilling" for hook identifiers.
func serviceInitPascalCase(name string) string {
	var b strings.Builder
	upperNext := true
	for _, r := range name {
		// Non-alphanumeric runes act as word separators and are dropped from the identifier.
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			upperNext = true
			continue
		}
		// Capitalize the first rune of each word.
		if upperNext {
			b.WriteRune(unicode.ToUpper(r))
			upperNext = false
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	// Identifiers cannot be empty or start with a digit, so prefix a stable word in those cases.
	if out == "" || unicode.IsDigit(rune(out[0])) {
		out = "Service" + out
	}
	return out
}

// serviceInitMajor extracts the major version used in the cross-repo useService("<name>@<major>") hint.
func serviceInitMajor(version string) string {
	major, _, _ := strings.Cut(strings.TrimPrefix(version, "v"), ".")
	// Fall back to the full version when it has no recognizable major component.
	if major == "" {
		return version
	}
	return major
}
