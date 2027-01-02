package cmd

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/Usefused/cli/internal/configfile"
)

// tsAuthBuilderSpec describes whether an imported auth.<scheme>(...) builder requires an options argument.
var tsAuthBuilderSpec = map[string]bool{
	"bearer": false,
	"basic":  false,
	"apiKey": true,
	"oauth2": true,
	"oidc":   true,
	"mtls":   false,
}

// validateRenderedServiceModule returns an atomicWriteFile validator proving rendered bytes round-trip cleanly as a Fused service module.
func validateRenderedServiceModule(displayPath string) contentValidator {
	return func(data []byte) error {
		// Prove the rendered module satisfies full workspace lowering, schema validation, and contract checks.
		if _, err := configfile.Parse(data, displayPath); err != nil {
			return fmt.Errorf("rendered service module failed parse validation: %w", err)
		}
		// Prove static service declaration scanning also succeeds with zero parse diagnostics.
		decl, err := configfile.ParseServiceModuleDecl(data, displayPath)
		if err != nil {
			return fmt.Errorf("rendered service module failed declaration scan: %w", err)
		}
		if decl.ParseError != "" {
			return fmt.Errorf("rendered service module has declaration error: %s", decl.ParseError)
		}
		return nil
	}
}

// renderServiceSourceDecl renders one ServiceSourceDecl as a deterministic, formatted TypeScript module under fused/services/.
func renderServiceSourceDecl(decl configfile.ServiceSourceDecl) ([]byte, error) {
	// Require a non-empty canonical service name before emitting a TypeScript export.
	if strings.TrimSpace(decl.Name) == "" {
		return nil, fmt.Errorf("cannot render service module without a service name")
	}
	var renderImports serviceRenderImports
	var props []tsPropEntry

	// Emit immutable Registry serviceId first when captured from Engine or authored locally.
	if strings.TrimSpace(decl.ServiceID) != "" {
		props = append(props, tsPropEntry{key: "serviceId", val: strconv.Quote(strings.TrimSpace(decl.ServiceID))})
	}
	// Emit ownerTeam whenever explicitly set (including empty string clear sentinel).
	if decl.OwnerTeam != nil {
		props = append(props, tsPropEntry{key: "ownerTeam", val: strconv.Quote(*decl.OwnerTeam)})
	}
	// Emit explicit Registry visibility intent when configured.
	if decl.Public != nil {
		props = append(props, tsPropEntry{key: "public", val: strconv.FormatBool(*decl.Public)})
	}
	// Emit `from` for spec-backed modules, engine aliases, or explicitly authored engine targets.
	if fromExpr, emitFrom := renderServiceFromProp(decl); emitFrom {
		props = append(props, tsPropEntry{key: "from", val: fromExpr})
	}
	// Emit additive A2A/MCP surface attachments when present on spec-backed modules.
	if len(decl.Attach) > 0 {
		props = append(props, tsPropEntry{key: "attach", val: renderServiceAttachProp(decl.Attach, 1)})
	}
	// Preserve authenticated remote URL discovery secret references across `service sync` re-renders.
	if decl.Discovery != nil {
		props = append(props, tsPropEntry{key: "discovery", val: renderServiceDiscoveryProp(decl.Discovery, 1)})
	}
	// Emit either concise `version` or structured `versions` depending on version count and per-version metadata.
	versionKey, versionVal, err := renderServiceVersionProps(decl, 1, &renderImports)
	if err != nil {
		return nil, err
	}
	if versionKey != "" {
		props = append(props, tsPropEntry{key: versionKey, val: versionVal})
	}
	// Emit static auth declarations using idiomatic auth.<scheme>(...) builders where possible.
	if decl.HasAuth && strings.TrimSpace(decl.RawAuthSpec) != "" {
		authExpr, usedBuilder, authErr := renderServiceAuthProp(decl.RawAuthSpec, 1)
		if authErr != nil {
			return nil, fmt.Errorf("render auth for service %q: %w", decl.Name, authErr)
		}
		renderImports.auth = usedBuilder
		props = append(props, tsPropEntry{key: "auth", val: authExpr})
	}
	// Emit static security tuples when declared alongside auth.
	if decl.HasSecurity && strings.TrimSpace(decl.RawSecuritySpec) != "" {
		secExpr, secErr := renderRawTSLiteralProp(decl.RawSecuritySpec, 1)
		if secErr != nil {
			return nil, fmt.Errorf("render security for service %q: %w", decl.Name, secErr)
		}
		props = append(props, tsPropEntry{key: "security", val: secExpr})
	}
	// Emit static default headers in deterministic sorted order when declared.
	if decl.HasHeaders || len(decl.Headers) > 0 {
		props = append(props, tsPropEntry{key: "headers", val: renderStringMapObject(decl.Headers, 1)})
	}
	// Emit static cache configuration verbatim in normalized formatting when declared.
	if decl.HasCache && strings.TrimSpace(decl.RawCacheSpec) != "" {
		cacheExpr, cacheErr := renderRawTSLiteralProp(decl.RawCacheSpec, 1)
		if cacheErr != nil {
			return nil, fmt.Errorf("render cache for service %q: %w", decl.Name, cacheErr)
		}
		props = append(props, tsPropEntry{key: "cache", val: cacheExpr})
	}
	// Emit service-level execution policy while avoiding duplicate afterHooks when after() owns them.
	if decl.ExecutionPolicy != nil {
		epExpr, hasEP, epErr := renderExecutionPolicyObject(decl.ExecutionPolicy, len(decl.AfterHooks) > 0, 1, &renderImports)
		if epErr != nil {
			return nil, fmt.Errorf("render executionPolicy for service %q: %w", decl.Name, epErr)
		}
		if hasEP {
			props = append(props, tsPropEntry{key: "executionPolicy", val: epExpr})
		}
	}
	// Emit top-level connectionProfiles only when declared directly at service level.
	if len(decl.ConnectionProfiles) > 0 {
		cpExpr, cpErr := renderConnectionProfilesArray(decl.ConnectionProfiles, 1)
		if cpErr != nil {
			return nil, fmt.Errorf("render connectionProfiles for service %q: %w", decl.Name, cpErr)
		}
		props = append(props, tsPropEntry{key: "connectionProfiles", val: cpExpr})
	}
	// Emit scheduled version deprecations when present on the module.
	if len(decl.Deprecations) > 0 {
		depExpr := renderDeprecationsArray(decl.Deprecations, decl.ServiceID, 1)
		props = append(props, tsPropEntry{key: "deprecations", val: depExpr})
	}

	renderImports.usePii = len(decl.AfterHooks) > 0
	imports := buildServiceModuleImports(renderImports)

	var out strings.Builder
	out.WriteString("import { ")
	out.WriteString(strings.Join(imports, ", "))
	out.WriteString(" } from \"@fused/services\";\n\n")
	out.WriteString("export default service(")
	out.WriteString(strconv.Quote(decl.Name))
	out.WriteString(", {\n")
	for _, prop := range props {
		out.WriteString("  ")
		out.WriteString(formatTSObjectKey(prop.key))
		out.WriteString(": ")
		out.WriteString(prop.val)
		out.WriteString(",\n")
	}
	// Emit imperative after() method shorthand last for readability when PII hooks are declared.
	if renderImports.usePii {
		out.WriteString(renderAfterMethod(decl.AfterHooks))
	}
	out.WriteString("});\n")
	return []byte(out.String()), nil
}

// tsPropEntry represents one top-level property key and already-formatted TS expression inside service(...).
type tsPropEntry struct {
	key string
	val string
}

// serviceRenderImports tracks which named builders from "@fused/services" are referenced in a rendered module.
type serviceRenderImports struct {
	auth      bool
	rateLimit bool
	retry     bool
	paginate  bool
	usePii    bool
}

// buildServiceModuleImports returns the sorted named imports needed from "@fused/services".
func buildServiceModuleImports(used serviceRenderImports) []string {
	imports := []string{"service"}
	// Import each builder only when the rendered service module actually emits a call to it.
	if used.auth {
		imports = append(imports, "auth")
	}
	if used.paginate {
		imports = append(imports, "paginate")
	}
	if used.rateLimit {
		imports = append(imports, "rateLimit")
	}
	if used.retry {
		imports = append(imports, "retry")
	}
	if used.usePii {
		imports = append(imports, "usePii")
	}
	sort.Strings(imports)
	return imports
}

// renderServiceFromProp builds the `from` property expression or reports false when implicit Engine targeting is cleaner.
func renderServiceFromProp(decl configfile.ServiceSourceDecl) (string, bool) {
	// Spec-backed services always emit their protocol and source location verbatim.
	if !decl.IsEngineExtension() && strings.TrimSpace(decl.FromKind) != "" && strings.TrimSpace(decl.Location) != "" {
		return fmt.Sprintf("{ %s: %s }", formatTSObjectKey(decl.FromKind), strconv.Quote(decl.Location)), true
	}
	targetSlug := strings.TrimSpace(decl.EngineTargetSlug)
	// Default engine target slug to the service name when omitted.
	if targetSlug == "" {
		targetSlug = decl.Name
	}
	targetVersion := strings.TrimSpace(decl.EngineTargetVersion)
	// Strip inline @version from from.engine whenever version/versions carries version selection so they never conflict.
	if len(decl.Versions) > 0 || strings.TrimSpace(decl.Version) != "" {
		targetVersion = ""
	}
	// Omit redundant `from: { engine: "<same-slug>" }` unless the module aliased a different Engine slug or kept an explicit engine ref.
	if targetSlug == decl.Name && targetVersion == "" && !decl.ExplicitFrom {
		return "", false
	}
	ref := targetSlug
	// Re-attach @version only when no separate version/versions property is emitted.
	if targetVersion != "" {
		ref += "@" + targetVersion
	}
	return fmt.Sprintf("{ engine: %s }", strconv.Quote(ref)), true
}

// renderServiceAttachProp renders additive surface attachments (`attach: { a2a: "...", mcp: "..." }`).
func renderServiceAttachProp(attach []configfile.ServiceSourceSurface, indent int) string {
	// Render single-surface attachments inline for readability.
	if len(attach) == 1 {
		return fmt.Sprintf("{ %s: %s }", formatTSObjectKey(attach[0].Kind), strconv.Quote(attach[0].Location))
	}
	pad := strings.Repeat("  ", indent)
	childPad := strings.Repeat("  ", indent+1)
	var b strings.Builder
	b.WriteString("{\n")
	for _, s := range attach {
		b.WriteString(childPad)
		b.WriteString(formatTSObjectKey(s.Kind))
		b.WriteString(": ")
		b.WriteString(strconv.Quote(s.Location))
		b.WriteString(",\n")
	}
	b.WriteString(pad)
	b.WriteString("}")
	return b.String()
}

// renderServiceDiscoveryProp formats a ServiceSourceDiscovery block deterministically for TypeScript rendering.
func renderServiceDiscoveryProp(disc *configfile.ServiceSourceDiscovery, indent int) string {
	fields := []tsPropEntry{{key: "secret", val: strconv.Quote(disc.Secret)}}
	// Emit explicit bucket override only when non-empty.
	if strings.TrimSpace(disc.Bucket) != "" {
		fields = append(fields, tsPropEntry{key: "bucket", val: strconv.Quote(disc.Bucket)})
	}
	// Emit explicit discovery header name override only when non-empty.
	if strings.TrimSpace(disc.Header) != "" {
		fields = append(fields, tsPropEntry{key: "header", val: strconv.Quote(disc.Header)})
	}
	return formatTSPropBlock(fields, indent)
}

// renderServiceVersionProps emits concise `version` for a single bare version or structured `versions` otherwise.
func renderServiceVersionProps(decl configfile.ServiceSourceDecl, indent int, imports *serviceRenderImports) (string, string, error) {
	// Fall back to scalar decl.Version when no structured Versions slice is present.
	if len(decl.Versions) == 0 {
		if strings.TrimSpace(decl.Version) != "" {
			return "version", strconv.Quote(strings.TrimSpace(decl.Version)), nil
		}
		return "", "", nil
	}
	// Single version with no ID, visibility override, policy, or profiles renders cleanly as `version: "..."`.
	if len(decl.Versions) == 1 && isBareWorkspaceServiceVersion(decl.Versions[0]) {
		return "version", strconv.Quote(decl.Versions[0].Version), nil
	}
	pad := strings.Repeat("  ", indent)
	childPad := strings.Repeat("  ", indent+1)
	var b strings.Builder
	b.WriteString("[\n")
	for _, v := range decl.Versions {
		b.WriteString(childPad)
		// Bare versions in a multi-version list use concise string shorthand.
		if isBareWorkspaceServiceVersion(v) {
			b.WriteString(strconv.Quote(v.Version))
			b.WriteString(",\n")
			continue
		}
		rendered, err := renderWorkspaceServiceVersionObject(v, indent+1, imports)
		if err != nil {
			return "", "", err
		}
		b.WriteString(rendered)
		b.WriteString(",\n")
	}
	b.WriteString(pad)
	b.WriteString("]")
	return "versions", b.String(), nil
}

// isBareWorkspaceServiceVersion reports whether a version entry carries only its display version string.
func isBareWorkspaceServiceVersion(v configfile.WorkspaceServiceVersion) bool {
	return strings.TrimSpace(v.ServiceVersionID) == "" &&
		v.Public == nil &&
		v.ExecutionPolicy == nil &&
		len(v.ConnectionProfiles) == 0
}

// renderWorkspaceServiceVersionObject renders one structured version entry with its identity and overrides.
func renderWorkspaceServiceVersionObject(v configfile.WorkspaceServiceVersion, indent int, imports *serviceRenderImports) (string, error) {
	var fields []tsPropEntry
	fields = append(fields, tsPropEntry{key: "version", val: strconv.Quote(v.Version)})
	// Include immutable Registry version UUID when known.
	if strings.TrimSpace(v.ServiceVersionID) != "" {
		fields = append(fields, tsPropEntry{key: "serviceVersionId", val: strconv.Quote(strings.TrimSpace(v.ServiceVersionID))})
	}
	// Include explicit per-version visibility override when set.
	if v.Public != nil {
		fields = append(fields, tsPropEntry{key: "public", val: strconv.FormatBool(*v.Public)})
	}
	// Include per-version execution policy override when configured.
	if v.ExecutionPolicy != nil {
		epExpr, hasEP, err := renderExecutionPolicyObject(v.ExecutionPolicy, false, indent+1, imports)
		if err != nil {
			return "", err
		}
		if hasEP {
			fields = append(fields, tsPropEntry{key: "executionPolicy", val: epExpr})
		}
	}
	// Include per-version connection profiles when attached.
	if len(v.ConnectionProfiles) > 0 {
		cpExpr, err := renderConnectionProfilesArray(v.ConnectionProfiles, indent+1)
		if err != nil {
			return "", err
		}
		fields = append(fields, tsPropEntry{key: "connectionProfiles", val: cpExpr})
	}
	return formatTSPropBlock(fields, indent), nil
}

// renderServiceAuthProp formats a parsed RawAuthSpec using idiomatic auth.<scheme>(...) builders when applicable.
func renderServiceAuthProp(raw string, indent int) (string, bool, error) {
	parsed, err := configfile.ParseStaticTSLiteral(raw)
	// Reject corrupted auth specs before writing an unparseable service module.
	if err != nil {
		return "", false, err
	}
	// Single tagged object matching a supported builder renders cleanly as `auth.<scheme>(...)`.
	if obj, isObj := parsed.(configfile.TSObject); isObj {
		if rendered, ok := tryRenderAuthBuilderObject(obj, indent); ok {
			return rendered, true, nil
		}
		return formatTSValue(obj, indent), false, nil
	}
	// Auth arrays render builder items cleanly while preserving arbitrary static objects.
	if arr, isArr := parsed.([]any); isArr {
		usedBuilder := false
		pad := strings.Repeat("  ", indent)
		childPad := strings.Repeat("  ", indent+1)
		var b strings.Builder
		b.WriteString("[\n")
		for _, elem := range arr {
			b.WriteString(childPad)
			if obj, isObj := elem.(configfile.TSObject); isObj {
				if rendered, ok := tryRenderAuthBuilderObject(obj, indent+1); ok {
					usedBuilder = true
					b.WriteString(rendered)
					b.WriteString(",\n")
					continue
				}
			}
			b.WriteString(formatTSValue(elem, indent+1))
			b.WriteString(",\n")
		}
		b.WriteString(pad)
		b.WriteString("]")
		return b.String(), usedBuilder, nil
	}
	return formatTSValue(parsed, indent), false, nil
}

// tryRenderAuthBuilderObject converts a tagged static auth TSObject into `auth.<scheme>(...)` when eligible.
func tryRenderAuthBuilderObject(obj configfile.TSObject, indent int) (string, bool) {
	typeField, hasType := obj.Lookup("type")
	// Only tagged objects with a known builder discriminator can use auth.<scheme>(...).
	if !hasType {
		return "", false
	}
	method, isStr := typeField.Value.(string)
	requireOpts, supported := tsAuthBuilderSpec[method]
	// Preserve non-builder or OpenAPI raw auth types as plain static objects.
	if !isStr || !supported {
		return "", false
	}
	rest := make([]configfile.TSObjectField, 0, len(obj.Fields))
	for _, f := range obj.Fields {
		// Omit the implicit `type` discriminator because auth.<method>(...) supplies it.
		if f.Key == "type" {
			continue
		}
		rest = append(rest, f)
	}
	// Render zero-argument builders cleanly when no extra options are present.
	if len(rest) == 0 {
		// Builders requiring options cannot be rendered with zero arguments.
		if requireOpts {
			return "", false
		}
		return fmt.Sprintf("auth.%s()", method), true
	}
	return fmt.Sprintf("auth.%s(%s)", method, formatTSObject(configfile.TSObject{Fields: rest}, indent)), true
}

// renderRawTSLiteralProp parses and deterministically formats a static TS literal expression.
func renderRawTSLiteralProp(raw string, indent int) (string, error) {
	parsed, err := configfile.ParseStaticTSLiteral(raw)
	// Reject malformed literals before emitting broken TypeScript.
	if err != nil {
		return "", err
	}
	return formatTSValue(parsed, indent), nil
}

// renderExecutionPolicyObject formats one ExecutionPolicy using idiomatic builders and duration literals when lossless.
func renderExecutionPolicyObject(ep *configfile.ExecutionPolicy, omitAfterHooks bool, indent int, imports *serviceRenderImports) (string, bool, error) {
	// Skip nil policy pointers cleanly.
	if ep == nil {
		return "", false, nil
	}
	var fields []tsPropEntry
	// Emit public visibility flag for owned published execution policies.
	if ep.Public != nil {
		fields = append(fields, tsPropEntry{key: "public", val: strconv.FormatBool(*ep.Public)})
	}
	// Emit explicit reset flag when resetting local policy overrides.
	if ep.Reset {
		fields = append(fields, tsPropEntry{key: "reset", val: "true"})
	}
	// Emit human-readable timeout duration when configured cleanly, preserving integer ms on non-positive edge cases.
	if ep.TimeoutMs != nil {
		if *ep.TimeoutMs > 0 {
			fields = append(fields, tsPropEntry{key: "timeout", val: strconv.Quote(configfile.FormatCompactDurationToken(int64(*ep.TimeoutMs)))})
		} else {
			fields = append(fields, tsPropEntry{key: "timeoutMs", val: strconv.Itoa(*ep.TimeoutMs)})
		}
	}
	// Emit baseUrl override when explicitly set.
	if ep.BaseURL != nil {
		fields = append(fields, tsPropEntry{key: "baseUrl", val: strconv.Quote(*ep.BaseURL)})
	}
	// Emit serverVariables map in sorted key order when populated.
	if len(ep.ServerVariables) > 0 {
		fields = append(fields, tsPropEntry{key: "serverVariables", val: renderStringMapObject(ep.ServerVariables, indent+1)})
	}
	// Emit eventExtractionPath when explicitly set.
	if ep.EventExtractionPath != nil {
		fields = append(fields, tsPropEntry{key: "eventExtractionPath", val: strconv.Quote(*ep.EventExtractionPath)})
	}
	// Emit idiomatic rateLimit.* builders when lossless, falling back to strict JSON projection otherwise.
	if ep.RateLimit != nil {
		if rendered, ok := tryRenderRateLimitBuilder(ep.RateLimit, indent+1); ok {
			imports.rateLimit = true
			fields = append(fields, tsPropEntry{key: "rateLimit", val: rendered})
		} else {
			val, err := renderJSONContractValue(ep.RateLimit, indent+1)
			if err != nil {
				return "", false, err
			}
			fields = append(fields, tsPropEntry{key: "rateLimit", val: val})
		}
	}
	// Emit idiomatic retry.* builders when lossless (covering both Retry and RetryConfig aliases).
	retryCfg := ep.Retry
	if retryCfg == nil {
		retryCfg = ep.RetryConfig
	}
	if retryCfg != nil {
		if rendered, ok := tryRenderRetryBuilder(retryCfg, indent+1); ok {
			imports.retry = true
			fields = append(fields, tsPropEntry{key: "retry", val: rendered})
		} else {
			val, err := renderJSONContractValue(retryCfg, indent+1)
			if err != nil {
				return "", false, err
			}
			fields = append(fields, tsPropEntry{key: "retry", val: val})
		}
	}
	// Emit idiomatic paginate.* builders for standard strategies, preserving exotic v3 contracts (e.g. GraphQL) verbatim.
	if ep.Pagination != nil {
		if rendered, ok := tryRenderPaginationBuilder(ep.Pagination, indent+1); ok {
			imports.paginate = true
			fields = append(fields, tsPropEntry{key: "pagination", val: rendered})
		} else {
			val, err := renderJSONContractValue(ep.Pagination, indent+1)
			if err != nil {
				return "", false, err
			}
			fields = append(fields, tsPropEntry{key: "pagination", val: val})
		}
	}
	// Emit incoming webhook verification policy verbatim via JSON projection.
	if ep.IncomingWebhookConfig != nil {
		val, err := renderJSONContractValue(ep.IncomingWebhookConfig, indent+1)
		if err != nil {
			return "", false, err
		}
		fields = append(fields, tsPropEntry{key: "incomingWebhookConfig", val: val})
	}
	// Emit afterHooks inside executionPolicy only when not already represented by top-level after().
	if !omitAfterHooks && len(ep.AfterHooks) > 0 {
		val, err := renderJSONContractValue(ep.AfterHooks, indent+1)
		if err != nil {
			return "", false, err
		}
		fields = append(fields, tsPropEntry{key: "afterHooks", val: val})
	}
	// Return empty when the ExecutionPolicy held no fields to emit.
	if len(fields) == 0 {
		return "", false, nil
	}
	return formatTSPropBlock(fields, indent), true, nil
}

// renderConnectionProfilesArray renders a slice of raw connection profile intent maps deterministically.
func renderConnectionProfilesArray(profiles []map[string]interface{}, indent int) (string, error) {
	return renderJSONContractValue(profiles, indent)
}

// renderDeprecationsArray renders scheduled deprecation directives in author order.
func renderDeprecationsArray(deprecations []configfile.WorkspaceDeprecationDirective, serviceID string, indent int) string {
	pad := strings.Repeat("  ", indent)
	childPad := strings.Repeat("  ", indent+1)
	var b strings.Builder
	b.WriteString("[\n")
	for _, dep := range deprecations {
		var fields []tsPropEntry
		// Emit explicit serviceId only when it differs from the module's top-level serviceId.
		if strings.TrimSpace(dep.ServiceID) != "" && strings.TrimSpace(dep.ServiceID) != strings.TrimSpace(serviceID) {
			fields = append(fields, tsPropEntry{key: "serviceId", val: strconv.Quote(strings.TrimSpace(dep.ServiceID))})
		}
		// Emit targeted version when scoped to a single version.
		if strings.TrimSpace(dep.Version) != "" {
			fields = append(fields, tsPropEntry{key: "version", val: strconv.Quote(strings.TrimSpace(dep.Version))})
		}
		// Emit canonical deletionDate mapped from EffectiveAt.
		if strings.TrimSpace(dep.EffectiveAt) != "" {
			fields = append(fields, tsPropEntry{key: "deletionDate", val: strconv.Quote(strings.TrimSpace(dep.EffectiveAt))})
		}
		// Emit human-readable reason when provided.
		if strings.TrimSpace(dep.Reason) != "" {
			fields = append(fields, tsPropEntry{key: "reason", val: strconv.Quote(strings.TrimSpace(dep.Reason))})
		}
		// Emit replacement hint when preserved locally.
		if strings.TrimSpace(dep.Replacement) != "" {
			fields = append(fields, tsPropEntry{key: "replacement", val: strconv.Quote(strings.TrimSpace(dep.Replacement))})
		}
		b.WriteString(childPad)
		b.WriteString(formatTSPropBlock(fields, indent+1))
		b.WriteString(",\n")
	}
	b.WriteString(pad)
	b.WriteString("]")
	return b.String()
}

// renderAfterMethod formats after-hooks as an imperative `after() { usePii(...); }` method shorthand.
func renderAfterMethod(hooks []configfile.AfterHookPolicy) string {
	var b strings.Builder
	b.WriteString("  after() {\n")
	for _, h := range hooks {
		var fields []tsPropEntry
		// Emit sorted JSONPath field marks when present.
		if len(h.Fields) > 0 {
			fields = append(fields, tsPropEntry{key: "fields", val: renderBoolMapObject(h.Fields, 3)})
		}
		// Emit custom PII detector service reference when present.
		if strings.TrimSpace(h.Service) != "" {
			fields = append(fields, tsPropEntry{key: "service", val: strconv.Quote(strings.TrimSpace(h.Service))})
		}
		// Emit explicit mcpOnly transport flag when set.
		if h.MCPOnly != nil {
			fields = append(fields, tsPropEntry{key: "mcpOnly", val: strconv.FormatBool(*h.MCPOnly)})
		}
		// Emit explicit onFailure behavior when set.
		if strings.TrimSpace(h.OnFailure) != "" {
			fields = append(fields, tsPropEntry{key: "onFailure", val: strconv.Quote(strings.TrimSpace(h.OnFailure))})
		}
		b.WriteString("    usePii(")
		b.WriteString(formatTSPropBlock(fields, 2))
		b.WriteString(");\n")
	}
	b.WriteString("  },\n")
	return b.String()
}

// renderJSONContractValue marshals a typed Go contract to generic JSON values and formats it as clean deterministic TypeScript.
func renderJSONContractValue(v any, indent int) (string, error) {
	encoded, err := json.Marshal(v)
	// Surface unexpected JSON encoding failures immediately.
	if err != nil {
		return "", err
	}
	var generic any
	// Decode back into standard Go map/slice/scalar primitives for sorted deterministic TS formatting.
	if err := json.Unmarshal(encoded, &generic); err != nil {
		return "", err
	}
	return formatGenericJSONAsTS(generic, indent), nil
}

// formatGenericJSONAsTS formats decoded JSON primitives into deterministic, cleanly indented TypeScript literals.
func formatGenericJSONAsTS(v any, indent int) string {
	switch typed := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(typed)
	case float64:
		return formatTSNumber(typed)
	case string:
		return strconv.Quote(typed)
	case []any:
		// Render empty arrays compactly on one line.
		if len(typed) == 0 {
			return "[]"
		}
		// Render short primitive arrays inline for concise readable output.
		if canInlineJSONArray(typed) {
			parts := make([]string, len(typed))
			for i, item := range typed {
				parts[i] = formatGenericJSONAsTS(item, indent+1)
			}
			return "[" + strings.Join(parts, ", ") + "]"
		}
		pad := strings.Repeat("  ", indent)
		childPad := strings.Repeat("  ", indent+1)
		var b strings.Builder
		b.WriteString("[\n")
		for _, item := range typed {
			b.WriteString(childPad)
			b.WriteString(formatGenericJSONAsTS(item, indent+1))
			b.WriteString(",\n")
		}
		b.WriteString(pad)
		b.WriteString("]")
		return b.String()
	case map[string]any:
		// Render empty objects compactly on one line.
		if len(typed) == 0 {
			return "{}"
		}
		keys := make([]string, 0, len(typed))
		for k := range typed {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fields := make([]tsPropEntry, 0, len(keys))
		for _, k := range keys {
			fields = append(fields, tsPropEntry{
				key: k,
				val: formatGenericJSONAsTS(typed[k], indent+1),
			})
		}
		return formatTSPropBlock(fields, indent)
	default:
		return strconv.Quote(fmt.Sprint(v))
	}
}

// formatTSValue formats a parsed configfile static TS literal into clean deterministic TypeScript.
func formatTSValue(v any, indent int) string {
	switch typed := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(typed)
	case float64:
		return formatTSNumber(typed)
	case string:
		return strconv.Quote(typed)
	case []any:
		// Render empty arrays compactly on one line.
		if len(typed) == 0 {
			return "[]"
		}
		// Render short primitive arrays inline.
		if canInlineJSONArray(typed) {
			parts := make([]string, len(typed))
			for i, item := range typed {
				parts[i] = formatTSValue(item, indent+1)
			}
			return "[" + strings.Join(parts, ", ") + "]"
		}
		pad := strings.Repeat("  ", indent)
		childPad := strings.Repeat("  ", indent+1)
		var b strings.Builder
		b.WriteString("[\n")
		for _, item := range typed {
			b.WriteString(childPad)
			b.WriteString(formatTSValue(item, indent+1))
			b.WriteString(",\n")
		}
		b.WriteString(pad)
		b.WriteString("]")
		return b.String()
	case configfile.TSObject:
		return formatTSObject(typed, indent)
	default:
		return strconv.Quote(fmt.Sprint(v))
	}
}

// formatTSObject formats one configfile.TSObject while preserving author field ordering.
func formatTSObject(obj configfile.TSObject, indent int) string {
	// Render empty objects compactly on one line.
	if len(obj.Fields) == 0 {
		return "{}"
	}
	fields := make([]tsPropEntry, 0, len(obj.Fields))
	for _, f := range obj.Fields {
		fields = append(fields, tsPropEntry{
			key: f.Key,
			val: formatTSValue(f.Value, indent+1),
		})
	}
	return formatTSPropBlock(fields, indent)
}

// renderStringMapObject renders a string map in sorted key order.
func renderStringMapObject(m map[string]string, indent int) string {
	// Render empty string maps compactly.
	if len(m) == 0 {
		return "{}"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fields := make([]tsPropEntry, 0, len(keys))
	for _, k := range keys {
		fields = append(fields, tsPropEntry{key: k, val: strconv.Quote(m[k])})
	}
	return formatTSPropBlock(fields, indent)
}

// renderBoolMapObject renders a boolean map in sorted key order.
func renderBoolMapObject(m map[string]bool, indent int) string {
	// Render empty boolean maps compactly.
	if len(m) == 0 {
		return "{}"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fields := make([]tsPropEntry, 0, len(keys))
	for _, k := range keys {
		fields = append(fields, tsPropEntry{key: k, val: strconv.FormatBool(m[k])})
	}
	return formatTSPropBlock(fields, indent)
}

// formatTSPropBlock renders an object literal block with deterministic indentation and trailing commas.
func formatTSPropBlock(fields []tsPropEntry, indent int) string {
	// Empty field lists render as `{}`.
	if len(fields) == 0 {
		return "{}"
	}
	// Compact single short scalar objects inline for clean readability.
	if len(fields) == 1 && !strings.Contains(fields[0].val, "\n") && len(fields[0].key)+len(fields[0].val) <= 60 {
		return fmt.Sprintf("{ %s: %s }", formatTSObjectKey(fields[0].key), fields[0].val)
	}
	pad := strings.Repeat("  ", indent)
	childPad := strings.Repeat("  ", indent+1)
	var b strings.Builder
	b.WriteString("{\n")
	for _, f := range fields {
		b.WriteString(childPad)
		b.WriteString(formatTSObjectKey(f.key))
		b.WriteString(": ")
		b.WriteString(f.val)
		b.WriteString(",\n")
	}
	b.WriteString(pad)
	b.WriteString("}")
	return b.String()
}

// canInlineJSONArray reports whether a JSON array contains only short scalars suited for single-line rendering.
func canInlineJSONArray(items []any) bool {
	// Multi-element arrays above 4 entries read more cleanly vertically.
	if len(items) > 4 {
		return false
	}
	totalLen := 0
	for _, item := range items {
		switch v := item.(type) {
		case string:
			totalLen += len(v) + 4
		case bool, float64, nil:
			totalLen += 8
		default:
			// Nested objects or arrays always expand across lines.
			return false
		}
	}
	return totalLen <= 72
}

// formatTSNumber formats a JSON/TS float64 cleanly without scientific notation for integer values.
func formatTSNumber(v float64) string {
	// Emit exact integers cleanly without a trailing decimal point.
	if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v && math.Abs(v) < 1e15 {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// formatTSObjectKey emits bare JS identifiers when valid and double-quotes keys with hyphens, spaces, or leading digits.
func formatTSObjectKey(key string) string {
	// Quote empty keys or keys starting with a non-identifier byte.
	if key == "" || !isValidTSIdentStart(key[0]) {
		return strconv.Quote(key)
	}
	for i := 1; i < len(key); i++ {
		// Quote any key containing punctuation or non-ASCII bytes.
		if !isValidTSIdentPart(key[i]) {
			return strconv.Quote(key)
		}
	}
	return key
}

// isValidTSIdentStart reports whether b can begin an unquoted TypeScript object property name.
func isValidTSIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$'
}

// isValidTSIdentPart reports whether b can continue an unquoted TypeScript object property name.
func isValidTSIdentPart(b byte) bool {
	return isValidTSIdentStart(b) || (b >= '0' && b <= '9')
}
