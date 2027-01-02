package cmd

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	cliapi "github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// finderBucketMCPCatalogClient is optionally implemented by API clients that support reading bucket-scoped MCP snapshots.
type finderBucketMCPCatalogClient interface {
	GetBucketMCPCatalog(serviceID, versionID, bucket string) (*cliapi.MCPCatalogResponse, error)
}

var (
	finderValidMCPActivityPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	finderNonIdentMCPPattern      = regexp.MustCompile(`[^A-Za-z0-9.-]+`)
	finderA2AHTTPActionPaths      = map[string]string{
		"sendMessage": "/message:send",
		"getTask":     "/tasks/{id}",
		"cancelTask":  "/tasks/{id}:cancel",
	}
)

// detectOperationSurface classifies an operation's canonical runtime surface ("mcp", "a2a", or "" for primary contracts).
func detectOperationSurface(op cliapi.Integration) string {
	// Prefer explicit provider_protocol or canonical synthetic resource_name metadata first.
	for _, raw := range []string{op.ProviderProtocol, op.ResourceName} {
		if candidate := strings.ToLower(strings.TrimSpace(raw)); configfile.IsValidOperationSurface(candidate) {
			return candidate
		}
	}
	stableKey := strings.ToLower(strings.TrimSpace(op.StableKey))
	path := strings.TrimSpace(op.Path)
	// Recognize canonical stable operation key prefixes and synthetic route prefixes next.
	if strings.HasPrefix(stableKey, "mcp:") || strings.HasPrefix(path, "/mcp/") {
		return configfile.OperationSurfaceMCP
	}
	if strings.HasPrefix(stableKey, "a2a:") || strings.HasPrefix(path, "/a2a/") {
		return configfile.OperationSurfaceA2A
	}
	// Recognize canonical A2A HTTP+JSON action routes when protocol metadata is absent.
	if expectedPath, ok := finderA2AHTTPActionPaths[strings.TrimSpace(op.Name)]; ok && path == expectedPath {
		return configfile.OperationSurfaceA2A
	}
	return ""
}

// formatFinderOperationCallID formats `<slug>/mcp:<op>`, `<slug>/a2a:<action>`, or `<slug>:<op>` from op's surface.
func formatFinderOperationCallID(callSlug string, op cliapi.Integration) string {
	return configfile.FormatOperationTarget(callSlug, detectOperationSurface(op)) + ":" + op.Name
}

// matchesFinderQuery checks whether haystack or opName matches a case-insensitive query, subsequence, or token list.
func matchesFinderQuery(haystack, opName, opQuery string) bool {
	needle := strings.ToLower(strings.TrimSpace(opQuery))
	// Empty queries match every item when browsing a service or Fused App.
	if needle == "" {
		return true
	}
	hayLower := strings.ToLower(haystack)
	// Match full substring or ordered character subsequence against the operation name first.
	if strings.Contains(hayLower, needle) || isSubsequenceMatch(strings.ToLower(opName), needle) {
		return true
	}
	// Admit multi-word token recall consistently with Registry full-text search.
	for _, word := range strings.Fields(needle) {
		if strings.Contains(hayLower, word) {
			return true
		}
	}
	return false
}

// workspaceServiceVersionID resolves the immutable service_version_id UUID matching versionName on svc.
func workspaceServiceVersionID(svc cliapi.WorkspaceService, versionName string) string {
	wanted := strings.TrimSpace(versionName)
	for _, enabled := range svc.EnabledVersions {
		// Prefer the exact matching enabled version row's service_version_id.
		if strings.TrimSpace(enabled.Version) == wanted && strings.TrimSpace(enabled.ServiceVersionID) != "" {
			return strings.TrimSpace(enabled.ServiceVersionID)
		}
	}
	// Fall back to top-level ServiceVersionID when it matches versionName or when EnabledVersions is empty.
	if strings.TrimSpace(svc.ServiceVersionID) != "" && (len(svc.EnabledVersions) == 0 || strings.TrimSpace(svc.Version) == wanted) {
		return strings.TrimSpace(svc.ServiceVersionID)
	}
	return ""
}

// resolveFinderBucketForService picks the bucket to inspect for bucket-synced MCP catalogs on target:
// grant.serviceBuckets[slug|callSlug|serviceID] -> grant.default_bucket/default_bucket_id -> "default".
func resolveFinderBucketForService(grantCfg *configfile.GrantConfig, target finderServiceTarget) string {
	// Default directly to the workspace default bucket when no Grant context is active.
	if grantCfg == nil {
		return "default"
	}
	byKey := make(map[string]string, len(grantCfg.ServiceBuckets))
	for rawKey, bucketVal := range grantCfg.ServiceBuckets {
		// Index non-empty per-service bucket overrides case-insensitively for deterministic lookup.
		if key, val := strings.ToLower(strings.TrimSpace(rawKey)), strings.TrimSpace(bucketVal); key != "" && val != "" {
			byKey[key] = val
		}
	}
	for _, candidate := range []string{target.ServiceSlug, target.callSlug(), target.ServiceID} {
		// Prefer explicit per-service bucket override before falling back to Grant defaults.
		if bucket, ok := byKey[strings.ToLower(strings.TrimSpace(candidate))]; ok {
			return bucket
		}
	}
	return firstNonEmptyString(strings.TrimSpace(grantCfg.DefaultBucket), firstNonEmptyString(strings.TrimSpace(grantCfg.DefaultBucketID), "default"))
}

// bucketMCPPromptArgJSON models one argument entry on an MCP prompt payload.
type bucketMCPPromptArgJSON struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

// bucketMCPItemJSON models one MCP tool, prompt, resource, or resource-template entry inside an Engine MCPCatalogSnapshot.
type bucketMCPItemJSON struct {
	Name         string                   `json:"name"`
	Title        string                   `json:"title"`
	Description  string                   `json:"description"`
	URI          string                   `json:"uri"`
	URITemplate  string                   `json:"uriTemplate"`
	InputSchema  json.RawMessage          `json:"inputSchema"`
	OutputSchema json.RawMessage          `json:"outputSchema"`
	Arguments    []bucketMCPPromptArgJSON `json:"arguments"`
}

// decodeSortedBucketMCPItems decodes raw MCP JSON entries, drops items with blank identity keys, and sorts by key.
func decodeSortedBucketMCPItems(rawItems []json.RawMessage, keyFn func(bucketMCPItemJSON) string) []bucketMCPItemJSON {
	items := make([]bucketMCPItemJSON, 0, len(rawItems))
	for _, raw := range rawItems {
		var item bucketMCPItemJSON
		// Skip malformed or unkeyed entries defensively.
		if json.Unmarshal(raw, &item) != nil || strings.TrimSpace(keyFn(item)) == "" {
			continue
		}
		item.Name = strings.TrimSpace(item.Name)
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return strings.TrimSpace(keyFn(items[i])) < strings.TrimSpace(keyFn(items[j])) })
	return items
}

// newBucketMCPFinderItem builds one standardized `/mcp` finder item and attaches its preloaded detail payload.
func newBucketMCPFinderItem(
	target finderServiceTarget,
	idSuffix, stableKey, opName, path, method, desc, opKind string,
	detailFn func(cliapi.Integration) *cliapi.ServiceOperationDetail,
	rank int,
) finderResultItem {
	integ := cliapi.Integration{
		ID:               "bucket-mcp:" + target.ServiceID + ":" + idSuffix,
		StableKey:        stableKey,
		Name:             opName,
		Path:             path,
		Method:           method,
		Description:      desc,
		ServiceID:        target.ServiceID,
		ResourceName:     configfile.OperationSurfaceMCP,
		ProviderProtocol: configfile.OperationSurfaceMCP,
		OperationKind:    opKind,
	}
	return finderResultItem{
		Target:          target,
		Integration:     integ,
		BucketMCPDetail: detailFn(integ),
		CallID:          formatFinderOperationCallID(target.callSlug(), integ),
		serverRank:      rank,
	}
}

// synthesizeFinderBucketMCPItems projects all callable tools, prompts, resources, and resource templates from a
// bucket-scoped MCP catalog snapshot into surface-qualified `<slug>/mcp:<op>` finder items filtered by opQuery.
// MCP tools reserve their raw names first (zero cross-surface `mcp_` prefixing); prompts and resources only
// disambiguate against earlier entries within `/mcp` using `prompt_` and `resource_`.
func synthesizeFinderBucketMCPItems(
	target finderServiceTarget,
	snap *cliapi.MCPCatalogSnapshot,
	opQuery string,
) []finderResultItem {
	// Skip empty or endpoint-only deferred snapshots that carry zero discovered capabilities.
	if snap == nil || strings.EqualFold(strings.TrimSpace(snap.Catalog.ProtocolVersion), "deferred") {
		return nil
	}

	usedMCPNames := make(map[string]bool, len(snap.Catalog.Tools)+len(snap.Catalog.Prompts)+8)
	allItems := make([]finderResultItem, 0, len(snap.Catalog.Tools)+len(snap.Catalog.Prompts)+len(snap.Catalog.Resources)+len(snap.Catalog.ResourceTemplates))

	// 1. MCP tools reserve their raw names first within `/mcp`.
	for idx, tool := range decodeSortedBucketMCPItems(snap.Catalog.Tools, func(it bucketMCPItemJSON) string { return it.Name }) {
		opName := disambiguateFinderMCPName(tool.Name, "", usedMCPNames)
		desc := firstNonEmptyString(strings.TrimSpace(tool.Description), strings.TrimSpace(tool.Title))
		allItems = append(allItems, newBucketMCPFinderItem(
			target, "tool:"+tool.Name, "mcp:tool:"+tool.Name, opName, "/mcp/tools/"+tool.Name, "POST", desc, "tool",
			func(integ cliapi.Integration) *cliapi.ServiceOperationDetail {
				return buildBucketMCPToolDetail(target.Version, integ, tool.InputSchema, tool.OutputSchema)
			}, idx,
		))
	}
	// 2. MCP prompts disambiguate only against earlier `/mcp` entries via `prompt_`.
	for idx, prompt := range decodeSortedBucketMCPItems(snap.Catalog.Prompts, func(it bucketMCPItemJSON) string { return it.Name }) {
		opName := disambiguateFinderMCPName(prompt.Name, "prompt_", usedMCPNames)
		desc := firstNonEmptyString(strings.TrimSpace(prompt.Description), strings.TrimSpace(prompt.Title))
		allItems = append(allItems, newBucketMCPFinderItem(
			target, "prompt:"+prompt.Name, "mcp:prompt:"+prompt.Name, opName, "/mcp/prompts/"+prompt.Name, "POST", desc, "prompt",
			func(integ cliapi.Integration) *cliapi.ServiceOperationDetail {
				return buildBucketMCPPromptDetail(target.Version, integ, prompt.Arguments)
			}, 1000+idx,
		))
	}
	// 3. Static MCP resources and parameterized resource templates disambiguate within `/mcp` via `resource_`.
	allItems = append(allItems, synthesizeFinderBucketMCPResources(target, snap.Catalog.Resources, false, usedMCPNames)...)
	allItems = append(allItems, synthesizeFinderBucketMCPResources(target, snap.Catalog.ResourceTemplates, true, usedMCPNames)...)

	// Return every synthesized bucket MCP operation when browsing with an empty operation query.
	if strings.TrimSpace(opQuery) == "" {
		return allItems
	}
	matched := make([]finderResultItem, 0, len(allItems))
	for _, item := range allItems {
		haystack := item.CallID + " " + item.Integration.Name + " " + item.Integration.Path + " " + item.Integration.Description + " " + item.Target.ServiceName
		// Retain only operations matching the caller's query text.
		if matchesFinderQuery(haystack, item.Integration.Name, opQuery) {
			matched = append(matched, item)
		}
	}
	return matched
}

// synthesizeFinderBucketMCPResources converts fixed MCP resources or parameterized resource templates into
// surface-qualified finder items, disambiguating within `/mcp` using the `resource_` prefix.
func synthesizeFinderBucketMCPResources(target finderServiceTarget, rawItems []json.RawMessage, isTemplate bool, usedMCPNames map[string]bool) []finderResultItem {
	keyFn := func(it bucketMCPItemJSON) string {
		// Resource templates are keyed by uriTemplate rather than static uri.
		if isTemplate {
			return it.URITemplate
		}
		return it.URI
	}
	pathPrefix := "/mcp/resources/"
	// Use the resource-templates route prefix for parameterized URI templates.
	if isTemplate {
		pathPrefix = "/mcp/resource-templates/"
	}
	items := decodeSortedBucketMCPItems(rawItems, keyFn)
	out := make([]finderResultItem, 0, len(items))
	for idx, item := range items {
		uriOrTpl := strings.TrimSpace(keyFn(item))
		opName := disambiguateFinderMCPName(sanitizeFinderMCPToken(item.Name, uriOrTpl), "resource_", usedMCPNames)
		desc := firstNonEmptyString(strings.TrimSpace(item.Description), firstNonEmptyString(strings.TrimSpace(item.Title), uriOrTpl))
		out = append(out, newBucketMCPFinderItem(
			target, "resource:"+uriOrTpl, "mcp:resource:"+opName, opName, pathPrefix+opName, "GET", desc, "resource",
			func(integ cliapi.Integration) *cliapi.ServiceOperationDetail {
				return &cliapi.ServiceOperationDetail{Integration: integ, ResourceName: configfile.OperationSurfaceMCP, Version: target.Version}
			}, 2000+idx,
		))
	}
	return out
}

// buildBucketMCPToolDetail constructs a ServiceOperationDetail directly from a bucket MCP tool's JSON Schemas.
func buildBucketMCPToolDetail(version string, integ cliapi.Integration, inputSchema, outputSchema json.RawMessage) *cliapi.ServiceOperationDetail {
	detail := &cliapi.ServiceOperationDetail{
		Integration:  integ,
		ResourceName: configfile.OperationSurfaceMCP,
		Version:      version,
	}
	// Attach declared object inputSchema so parameter preview, snippets, and surgical sync reflect exact tool inputs.
	if trimmedIn := strings.TrimSpace(string(inputSchema)); trimmedIn != "" && trimmedIn != "null" {
		var parsed map[string]any
		// Decode only valid JSON object schemas into RequestContent.
		if json.Unmarshal(inputSchema, &parsed) == nil && len(parsed) > 0 {
			detail.RequestContent = &cliapi.ServiceRuntimeRequestContent{
				Required:         len(extractSchemaRequiredNames(parsed["required"])) > 0,
				DefaultMediaType: "application/json",
				Representations: []cliapi.ServiceRuntimeRequestRepresentation{{
					MediaType: "application/json",
					Schema:    &cliapi.ServiceRuntimeSchemaContract{Raw: append(json.RawMessage(nil), inputSchema...)},
				}},
			}
		}
	}
	// Attach declared outputSchema (or open object fallback) so surgical sync types MCP tool responses cleanly.
	rawOut := outputSchema
	if trimmedOut := strings.TrimSpace(string(rawOut)); trimmedOut == "" || trimmedOut == "null" {
		rawOut = json.RawMessage(`{"type":"object","additionalProperties":true}`)
	}
	detail.Responses = map[string]cliapi.ServiceRuntimeResponseContract{
		"200": {
			Description: "MCP tool result",
			Representations: []cliapi.ServiceRuntimeResponseRepresentation{{
				MediaType: "application/json",
				Schema:    &cliapi.ServiceRuntimeSchemaContract{Raw: append(json.RawMessage(nil), rawOut...)},
			}},
		},
	}
	return detail
}

// buildBucketMCPPromptDetail constructs a ServiceOperationDetail from an MCP prompt's declared arguments.
func buildBucketMCPPromptDetail(version string, integ cliapi.Integration, args []bucketMCPPromptArgJSON) *cliapi.ServiceOperationDetail {
	params := make([]cliapi.ServiceOperationParameter, 0, len(args))
	for _, arg := range args {
		name := strings.TrimSpace(arg.Name)
		// Skip blank prompt argument entries defensively.
		if name == "" {
			continue
		}
		params = append(params, cliapi.ServiceOperationParameter{
			Name:        name,
			In:          "body",
			Required:    arg.Required,
			Type:        "string",
			Description: strings.TrimSpace(arg.Description),
		})
	}
	return &cliapi.ServiceOperationDetail{
		Integration:  integ,
		ResourceName: configfile.OperationSurfaceMCP,
		Version:      version,
		Parameters:   params,
	}
}

// sanitizeFinderMCPToken converts an arbitrary MCP resource name or URI into a flat-catalog-safe identifier token.
func sanitizeFinderMCPToken(name, fallback string) string {
	clean := func(raw string) string {
		return strings.Trim(finderNonIdentMCPPattern.ReplaceAllString(strings.TrimSpace(raw), "_"), "_.-")
	}
	// Fall back to sanitized URI or placeholder when display name carries no ASCII identifier bytes.
	return firstNonEmptyString(clean(name), firstNonEmptyString(clean(fallback), "res_resource"))
}

// disambiguateFinderMCPName allocates a collision-free operation name strictly within the `/mcp` surface.
func disambiguateFinderMCPName(baseName, collisionPrefix string, usedMCPNames map[string]bool) string {
	cleanBase := baseName
	// Sanitize raw names that do not already satisfy flat-catalog activity grammar.
	if !finderValidMCPActivityPattern.MatchString(cleanBase) {
		cleanBase = sanitizeFinderMCPToken(baseName, collisionPrefix+"op")
	}
	candidate := cleanBase
	// Prefix prompts/resources only when an earlier MCP tool or prompt already claimed the exact name.
	if usedMCPNames[candidate] && collisionPrefix != "" {
		candidate = collisionPrefix + cleanBase
	}
	// Append an ascending counter if the base or kind-prefixed identifier still collides within `/mcp`.
	for suffix := 2; usedMCPNames[candidate]; suffix++ {
		if collisionPrefix != "" {
			candidate = fmt.Sprintf("%s%d_%s", collisionPrefix, suffix, cleanBase)
		} else {
			candidate = fmt.Sprintf("%s_%d", cleanBase, suffix)
		}
	}
	usedMCPNames[candidate] = true
	return candidate
}

// findBucketMCPDetailByName looks up one exact MCP capability detail by synthesized name inside a bucket snapshot.
func findBucketMCPDetailByName(target finderServiceTarget, snap *cliapi.MCPCatalogSnapshot, opName string) *cliapi.ServiceOperationDetail {
	for _, item := range synthesizeFinderBucketMCPItems(target, snap, "") {
		// Return the prebuilt ServiceOperationDetail for the exact synthesized MCP capability name.
		if item.Integration.Name == opName && item.BucketMCPDetail != nil {
			return item.BucketMCPDetail
		}
	}
	return nil
}
