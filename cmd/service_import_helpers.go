package cmd

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// maxLocalSpecBytes bounds local spec files read during `fused-cli service plan|apply` before upload to Registry.
const maxLocalSpecBytes = 16 << 20

// discoveryCLIOptions captures optional CLI flag overrides for authenticated remote spec, MCP, or GraphQL URL discovery.
type discoveryCLIOptions struct {
	secret        string
	secretChanged bool
	bucket        string
	bucketChanged bool
	header        string
	headerChanged bool
}

// preparedServiceSourceImport bundles one primary SpecImportPlanRequest with its ordered A2A/MCP attachment requests.
type preparedServiceSourceImport struct {
	name          string
	sourceFile    string
	req           api.SpecImportPlanRequest
	attach        []api.SpecImportPlanRequest
	discoveryAuth *api.SpecImportDiscoveryAuth
}

// cloneSpecImportDiscoveryAuth returns an independent copy of auth when non-nil so requests never alias mutable pointers.
func cloneSpecImportDiscoveryAuth(auth *api.SpecImportDiscoveryAuth) *api.SpecImportDiscoveryAuth {
	// Preserve nil when unauthenticated URL discovery is used.
	if auth == nil {
		return nil
	}
	copied := *auth
	return &copied
}

// resolveEffectiveDiscoveryAuth merges declarative source.Discovery settings with any CLI --discovery-* flag overrides.
func resolveEffectiveDiscoveryAuth(decl *configfile.ServiceSourceDiscovery, cliOpts discoveryCLIOptions) *api.SpecImportDiscoveryAuth {
	var secret, bucket, header string
	// Seed defaults from the declarative service(...) discovery option when present.
	if decl != nil {
		secret = strings.TrimSpace(decl.Secret)
		bucket = strings.TrimSpace(decl.Bucket)
		header = strings.TrimSpace(decl.Header)
	}
	// Explicit --discovery-secret overrides declarative discovery.secret.
	if cliOpts.secretChanged {
		secret = strings.TrimSpace(cliOpts.secret)
		// Apply the --discovery-bucket flag default ("default") when neither .ts nor explicit --discovery-bucket set a bucket.
		if !cliOpts.bucketChanged && bucket == "" && strings.TrimSpace(cliOpts.bucket) != "" {
			bucket = strings.TrimSpace(cliOpts.bucket)
		}
	}
	// Without any configured secret name, no discovery_auth block should be sent.
	if secret == "" {
		return nil
	}
	// Explicit --discovery-bucket overrides declarative discovery.bucket.
	if cliOpts.bucketChanged {
		bucket = strings.TrimSpace(cliOpts.bucket)
	}
	// Explicit --discovery-header overrides declarative discovery.header.
	if cliOpts.headerChanged {
		header = strings.TrimSpace(cliOpts.header)
	}
	return &api.SpecImportDiscoveryAuth{
		Bucket: bucket,
		Secret: secret,
		Header: header,
	}
}

// prepareWorkspaceServiceSourceImports normalizes each spec-backed service's path from any working directory,
// builds its primary and attachment import requests, and computes deterministic SHA-256 content hashes for drift checks.
func prepareWorkspaceServiceSourceImports(sources []configfile.ServiceSourceDecl) ([]preparedServiceSourceImport, []string, error) {
	return prepareWorkspaceServiceSourceImportsWithDiscovery(sources, discoveryCLIOptions{})
}

// prepareWorkspaceServiceSourceImportsWithDiscovery prepares spec-backed service imports while applying any CLI discovery overrides.
func prepareWorkspaceServiceSourceImportsWithDiscovery(sources []configfile.ServiceSourceDecl, cliDiscovery discoveryCLIOptions) ([]preparedServiceSourceImport, []string, error) {
	// Reject orphaned --discovery-bucket or --discovery-header flags when neither --discovery-secret nor any service discovery block sets a secret.
	if (cliDiscovery.bucketChanged || cliDiscovery.headerChanged) && !cliDiscovery.secretChanged {
		hasDeclarativeSecret := false
		for _, src := range sources {
			// Check only spec-backed service declarations that participate in URL discovery.
			if !src.IsEngineExtension() && src.Discovery != nil && strings.TrimSpace(src.Discovery.Secret) != "" {
				hasDeclarativeSecret = true
				break
			}
		}
		// Fail closed rather than silently ignoring --discovery-bucket or --discovery-header without a secret.
		if !hasDeclarativeSecret {
			return nil, nil, errors.New("--discovery-bucket and --discovery-header require --discovery-secret or a service discovery.secret declaration")
		}
	}
	prepared := make([]preparedServiceSourceImport, 0, len(sources))
	hashes := make([]string, 0, len(sources))
	for _, src := range sources {
		// Engine extensions bind onto already-registered Engine services and never upload specs.
		if src.IsEngineExtension() {
			continue
		}
		// Require a concrete declaring file path so relative spec locations stay confined to the project root.
		if strings.TrimSpace(src.SourceFile) == "" {
			return nil, nil, fmt.Errorf("service %q: missing source file path for spec import", src.Name)
		}
		absSource, err := filepath.Abs(src.SourceFile)
		// Resolve the declaring module to an absolute path so `-f services/stripe.ts` inside `fused/` and root runs match.
		if err != nil {
			return nil, nil, fmt.Errorf("service %q: resolve source file %q: %w", src.Name, src.SourceFile, err)
		}
		absRoot, err := configfile.ResolveProjectRoot(filepath.Dir(absSource))
		// Step up from `fused/services` to the project root so relative `../specs/...` references stay confined consistently.
		if err != nil {
			return nil, nil, fmt.Errorf("service %q: %w", src.Name, err)
		}
		relSource, err := filepath.Rel(absRoot, absSource)
		// Reject any declaring file outside the resolved project root before loading local specs.
		if err != nil || relSource == ".." || strings.HasPrefix(relSource, ".."+string(filepath.Separator)) || filepath.IsAbs(relSource) {
			return nil, nil, fmt.Errorf("service %q: source file %q escapes project root %q", src.Name, src.SourceFile, absRoot)
		}
		normalized := src
		normalized.SourceFile = filepath.ToSlash(relSource)
		effectiveDiscovery := resolveEffectiveDiscoveryAuth(normalized.Discovery, cliDiscovery)
		item, err := buildPreparedServiceSourceImportWithDiscovery(absRoot, normalized, effectiveDiscovery)
		// Surface missing, escaping, symlinked, or malformed local specs before contacting Engine.
		if err != nil {
			return nil, nil, err
		}
		specHash, err := hashPreparedServiceSourceImport(item)
		// Hash failure must stop plan/apply rather than persisting an unverified receipt.
		if err != nil {
			return nil, nil, fmt.Errorf("service %q: hash spec import request: %w", src.Name, err)
		}
		prepared = append(prepared, item)
		hashes = append(hashes, specHash)
	}
	return prepared, hashes, nil
}

// buildPreparedServiceSourceImport builds one primary spec import request and all ordered attachment requests confined to absRoot.
func buildPreparedServiceSourceImport(absRoot string, src configfile.ServiceSourceDecl) (preparedServiceSourceImport, error) {
	return buildPreparedServiceSourceImportWithDiscovery(absRoot, src, resolveEffectiveDiscoveryAuth(src.Discovery, discoveryCLIOptions{}))
}

// buildPreparedServiceSourceImportWithDiscovery builds one primary spec import request and all ordered attachment requests using discoveryAuth for remote URLs.
func buildPreparedServiceSourceImportWithDiscovery(absRoot string, src configfile.ServiceSourceDecl, discoveryAuth *api.SpecImportDiscoveryAuth) (preparedServiceSourceImport, error) {
	req, err := buildServiceSourceImportRequestWithDiscovery(absRoot, src, discoveryAuth)
	// Fail closed locally when a spec path escapes root, is missing, or has invalid auth/security/headers.
	if err != nil {
		return preparedServiceSourceImport{}, fmt.Errorf("service %q: %w", src.Name, err)
	}
	item := preparedServiceSourceImport{
		name:          src.Name,
		sourceFile:    src.SourceFile,
		req:           req,
		discoveryAuth: cloneSpecImportDiscoveryAuth(discoveryAuth),
	}
	for _, surface := range src.Attach {
		attachReq, err := buildServiceSourceAttachmentRequestWithDiscovery(absRoot, src, surface, discoveryAuth)
		// Attachment specs are read and validated up front so a bad agent card never half-applies a sync or apply.
		if err != nil {
			return preparedServiceSourceImport{}, fmt.Errorf("service %q %s attachment: %w", src.Name, surface.Kind, err)
		}
		item.attach = append(item.attach, attachReq)
	}
	return item, nil
}

// hashPreparedServiceSourceImport computes a deterministic SHA-256 digest over the prepared primary request and all attachments
// (excluding transient DiscoveryAuth overrides) so local spec, attachment, or overlay edits invalidate receipts fail-closed
// while CLI --discovery-* flag usage remains compatible across `service plan` and `service apply`.
func hashPreparedServiceSourceImport(item preparedServiceSourceImport) (string, error) {
	primary := item.req
	primary.DiscoveryAuth = nil
	var attach []api.SpecImportPlanRequest
	// Strip transient DiscoveryAuth from attachment copies so plan and apply compute identical spec hashes.
	if len(item.attach) > 0 {
		attach = make([]api.SpecImportPlanRequest, len(item.attach))
		for i, a := range item.attach {
			a.DiscoveryAuth = nil
			attach[i] = a
		}
	}
	payload := struct {
		Primary api.SpecImportPlanRequest   `json:"primary"`
		Attach  []api.SpecImportPlanRequest `json:"attach,omitempty"`
	}{
		Primary: primary,
		Attach:  attach,
	}
	encoded, err := json.Marshal(payload)
	// Encoding failure must abort rather than returning a weak or empty drift digest.
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return fmt.Sprintf("sha256:%x", sum), nil
}

// shouldApplySpecImportPlan reports whether a Registry import plan contains mutations that require apply.
func shouldApplySpecImportPlan(planResp *api.SpecImportPlanResponse) bool {
	// Missing responses or blank plan IDs cannot be submitted to the apply endpoint.
	if planResp == nil || strings.TrimSpace(planResp.PlanID) == "" {
		return false
	}
	// Dispatch on the trimmed Registry action so no-op outcomes never trigger redundant apply calls.
	switch strings.TrimSpace(planResp.Action) {
	case "no_change":
		// Still apply when Registry's diff records removed operations or changed settings (for example clearing a detached mcp_catalog or agent_card).
		return planResp.Diff.SettingsChanged || planResp.Diff.Added > 0 || planResp.Diff.Changed > 0 || planResp.Diff.Removed > 0
	default:
		// Mutating plans (create_service, create_version, update_version, etc.) must be applied.
		return true
	}
}

// planAndApplySpecImport plans one Registry import and applies it only when the plan carries mutations.
func planAndApplySpecImport(client *api.Client, req api.SpecImportPlanRequest) (*api.SpecImportPlanResponse, bool, error) {
	planResp, err := client.PlanSpecImport(req)
	// A failed import plan never proceeds to apply.
	if err != nil {
		return nil, false, fmt.Errorf("plan import: %w", err)
	}
	// Apply only when Registry produced a reviewable plan with mutations to commit.
	if shouldApplySpecImportPlan(planResp) {
		if _, err := client.ApplySpecImport(planResp.PlanID, planResp.ReviewHash); err != nil {
			return nil, false, fmt.Errorf("apply import: %w", err)
		}
		return planResp, true, nil
	}
	return planResp, false, nil
}

// submitServiceSourceAttachments attaches each A2A/MCP surface onto the exact version the primary import targeted.
func submitServiceSourceAttachments(client *api.Client, item preparedServiceSourceImport, primary *api.SpecImportPlanResponse) ([]string, error) {
	destination := ""
	// Registry reports the created/updated version as target_version; it is the only safe attachment anchor.
	if primary != nil {
		destination = strings.TrimSpace(primary.TargetVersion)
	}
	// Guessing a version could attach an agent card onto the wrong revision, so fail closed instead.
	if destination == "" {
		return nil, fmt.Errorf("service %q: Registry did not report the primary contract version; cannot attach %d surface(s)", item.name, len(item.attach))
	}
	var appliedAttachments []string
	for _, attachReq := range item.attach {
		attachReq.DestinationVersion = destination
		_, didApply, err := planAndApplySpecImport(client, attachReq)
		// Each surface is applied independently; a failure stops sync immediately.
		if err != nil {
			return appliedAttachments, fmt.Errorf("service %q %s attachment onto %s: %w", item.name, attachReq.TargetType, destination, err)
		}
		// Record only mutated attachments so no-op re-syncs report accurately.
		if didApply {
			appliedAttachments = append(appliedAttachments, fmt.Sprintf("%s:%s@%s", item.name, attachReq.TargetType, destination))
		}
	}
	return appliedAttachments, nil
}

// buildServiceSourceAttachmentRequest builds an additive Registry import (target agent or mcp) for one attached surface.
// Auth and static headers stay on the primary overlay because they describe the shared service version.
func buildServiceSourceAttachmentRequest(absRoot string, src configfile.ServiceSourceDecl, surface configfile.ServiceSourceSurface) (api.SpecImportPlanRequest, error) {
	return buildServiceSourceAttachmentRequestWithDiscovery(absRoot, src, surface, resolveEffectiveDiscoveryAuth(src.Discovery, discoveryCLIOptions{}))
}

// buildServiceSourceAttachmentRequestWithDiscovery builds an additive Registry import for one attached surface,
// attaching discoveryAuth whenever the surface fetches a remote HTTP(S) URL.
func buildServiceSourceAttachmentRequestWithDiscovery(absRoot string, src configfile.ServiceSourceDecl, surface configfile.ServiceSourceSurface, discoveryAuth *api.SpecImportDiscoveryAuth) (api.SpecImportPlanRequest, error) {
	sourceFormat, targetType, err := mapServiceSourceFormat(surface.Kind)
	// Only protocols with an additive Registry target (agent, mcp) can attach onto an existing version.
	if err != nil || (targetType != "agent" && targetType != "mcp") {
		return api.SpecImportPlanRequest{}, fmt.Errorf("unsupported attachment protocol %q", surface.Kind)
	}
	req := api.SpecImportPlanRequest{
		Name:         src.Name,
		Slug:         safeConfigFileName(src.Name),
		SourceFormat: sourceFormat,
		TargetType:   targetType,
	}
	// Validate MCP attachment endpoints strictly as credential/query/fragment-free HTTP(S) URLs before planning.
	if targetType == "mcp" {
		validatedURL, urlErr := validateServiceAttachmentHTTPURL("MCP server URL", surface.Location)
		// Reject malformed or non-HTTP(S) MCP attachment URLs up front during plan preparation.
		if urlErr != nil {
			return api.SpecImportPlanRequest{}, urlErr
		}
		req.SourceURL = validatedURL
		// Forward endpoint-only registration when discovery.skip is declared on the service module.
		if src.Discovery != nil && src.Discovery.Skip {
			req.SkipDiscovery = true
		} else if discoveryAuth != nil && req.SourceURL != "" && req.SourceContent == "" {
			// Attach bucket-secret discovery credentials whenever a remote MCP server URL is discovered.
			req.DiscoveryAuth = cloneSpecImportDiscoveryAuth(discoveryAuth)
		}
		return req, nil
	}
	loc := strings.TrimSpace(surface.Location)
	// Validate remote A2A Agent Card URLs up front rather than falling through to local file resolution on non-HTTP schemes.
	if isURL(loc) || strings.Contains(loc, "://") {
		validatedURL, urlErr := validateServiceAttachmentHTTPURL("A2A Agent Card URL", surface.Location)
		// Reject malformed, credential-bearing, query-bearing, or fragment-bearing remote Agent Card URLs before planning.
		if urlErr != nil {
			return api.SpecImportPlanRequest{}, urlErr
		}
		req.SourceURL = validatedURL
		// Forward endpoint-only registration when discovery.skip is declared on the service module.
		if src.Discovery != nil && src.Discovery.Skip {
			req.SkipDiscovery = true
		} else if discoveryAuth != nil && req.SourceURL != "" && req.SourceContent == "" {
			// Attach bucket-secret discovery credentials whenever a remote A2A Agent Card URL is fetched.
			req.DiscoveryAuth = cloneSpecImportDiscoveryAuth(discoveryAuth)
		}
		return req, nil
	}
	req.SourceURL, req.SourceContent, err = readServiceSourceLocation(absRoot, src.SourceFile, surface.Location)
	// Propagate missing, escaping, symlinked, or oversized local Agent Card path failures before content parsing.
	if err != nil {
		return api.SpecImportPlanRequest{}, err
	}
	// Ensure local A2A Agent Card files contain a valid non-empty JSON or YAML mapping object before planning primary specs.
	if err := validateLocalA2ACardContent(surface.Location, req.SourceContent); err != nil {
		return api.SpecImportPlanRequest{}, err
	}
	return req, nil
}

// validateServiceAttachmentHTTPURL verifies raw is a well-formed http:// or https:// URL without credentials, query, or fragment.
func validateServiceAttachmentHTTPURL(label, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	// Reject blank or whitespace-containing URLs before net/url parsing.
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return "", fmt.Errorf("invalid %s %q: expected an http:// or https:// URL without credentials, query string, or fragment", label, raw)
	}
	parsed, err := url.Parse(trimmed)
	// Require explicit http/https scheme, non-empty hostname, and zero embedded credentials, query parameters, or fragments.
	if err != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" ||
		parsed.Hostname() == "" ||
		parsed.User != nil ||
		parsed.RawQuery != "" ||
		parsed.ForceQuery ||
		parsed.Fragment != "" ||
		strings.Contains(trimmed, "#") {
		return "", fmt.Errorf("invalid %s %q: expected an http:// or https:// URL without credentials, query string, or fragment", label, raw)
	}
	return trimmed, nil
}

// validateLocalA2ACardContent ensures a local A2A Agent Card file is non-empty valid UTF-8 JSON or YAML object data.
func validateLocalA2ACardContent(location, content string) error {
	// Reject invalid UTF-8 bytes so binary files never pass plan pre-validation silently.
	if !utf8.ValidString(content) {
		return fmt.Errorf("A2A Agent Card %q must be valid UTF-8 JSON or YAML", location)
	}
	trimmed := strings.TrimSpace(content)
	// Reject empty or whitespace-only Agent Card files before contacting Registry.
	if trimmed == "" {
		return fmt.Errorf("A2A Agent Card %q is empty; expected a non-empty JSON or YAML object", location)
	}
	lowerLoc := strings.ToLower(strings.TrimSpace(location))
	isJSONFile := strings.HasSuffix(lowerLoc, ".json")
	// Parse strictly as a single non-empty JSON object whenever the file ends in .json, starts with JSON delimiters, or is valid JSON.
	if isJSONFile || trimmed[0] == '{' || trimmed[0] == '[' || json.Valid([]byte(trimmed)) {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		var obj map[string]any
		// Reject malformed JSON, arrays, scalars, or trailing tokens after the root object.
		if err := dec.Decode(&obj); err != nil || dec.Decode(new(any)) != io.EOF {
			return fmt.Errorf("A2A Agent Card %q is not a valid JSON object", location)
		}
		// Reject empty `{}` placeholders that lack A2A Agent Card fields.
		if len(obj) == 0 {
			return fmt.Errorf("A2A Agent Card %q must be a non-empty JSON object", location)
		}
		return nil
	}
	// Without an external YAML dependency in cli/go.mod, verify YAML Agent Cards declare at least one top-level key: value mapping entry.
	hasMappingKey := false
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmedLine := strings.TrimSpace(line)
		// Skip blank lines, YAML comments, and document stream markers.
		if trimmedLine == "" || strings.HasPrefix(trimmedLine, "#") || trimmedLine == "---" || trimmedLine == "..." {
			continue
		}
		isIndented := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
		// Indented continuation lines belong to an earlier block scalar, list, or nested mapping.
		if isIndented {
			continue
		}
		// Top-level YAML sequences (`- item`) cannot represent an A2A Agent Card object.
		if strings.HasPrefix(trimmedLine, "- ") || trimmedLine == "-" {
			return fmt.Errorf("A2A Agent Card %q must be a YAML mapping object, not a sequence", location)
		}
		key, rest, hasColon := strings.Cut(trimmedLine, ":")
		// Every unindented top-level YAML line in an Agent Card mapping must carry a non-empty mapping key followed by end-of-line or space.
		if !hasColon || strings.TrimSpace(key) == "" || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
			return fmt.Errorf("A2A Agent Card %q is not a valid JSON or YAML mapping object", location)
		}
		hasMappingKey = true
	}
	// Reject comment-only YAML documents that declare zero mapping entries.
	if !hasMappingKey {
		return fmt.Errorf("A2A Agent Card %q must be a non-empty JSON or YAML object", location)
	}
	return nil
}

// readServiceSourceLocation returns either a pass-through HTTP(S) source URL or bounded local file content resolved
// relative to the declaring TypeScript file and confined to absRoot.
func readServiceSourceLocation(absRoot, sourceFile, rawLocation string) (string, string, error) {
	loc := strings.TrimSpace(rawLocation)
	// Remote HTTP(S) URLs pass through as source_url; local files are read strictly within absRoot.
	if isURL(loc) {
		return loc, "", nil
	}
	// Reject backslashes before POSIX joining so cross-platform separators cannot obscure traversal.
	if strings.Contains(loc, "\\") {
		return "", "", fmt.Errorf("contract location %q must use POSIX '/' separators", loc)
	}
	// Local contract references must stay relative to the declaring source file inside absRoot.
	if strings.HasPrefix(loc, "/") || filepath.IsAbs(loc) || configfile.IsWindowsAbsPath(loc) {
		return "", "", fmt.Errorf("contract location %q must be relative to the project", loc)
	}
	joined := path.Clean(path.Join(path.Dir(sourceFile), loc))
	relSpec, err := configfile.ValidatedRelPathWithinRoot(absRoot, joined)
	// Block escapes and any symlink ancestor or leaf inside absRoot before opening the spec file.
	if err != nil {
		return "", "", fmt.Errorf("contract location %q invalid: %w", loc, err)
	}
	specPath := filepath.Join(absRoot, filepath.FromSlash(relSpec))
	data, _, err := configfile.ReadRegularFileBounded(specPath, maxLocalSpecBytes)
	// Missing, symlinked, non-regular, unreadable, or oversized contract files fail before any import plan request.
	if err != nil {
		return "", "", fmt.Errorf("read contract %q: %w", loc, err)
	}
	return "", string(data), nil
}

// isPrimaryEndpointContractKind reports whether fromKind is an endpoint-bearing primary contract (not standalone mcp, a2a, or engine).
func isPrimaryEndpointContractKind(fromKind string) bool {
	// Match all supported endpoint/event spec formats whose attached mcp/a2a surfaces should be cleared when detached.
	switch strings.TrimSpace(fromKind) {
	case "openapi", "swagger2", "graphql", "postman", "googleDiscovery", "google_discovery", "asyncapi":
		return true
	default:
		return false
	}
}

// buildServiceSourceImportRequest translates a static service(...) declaration into a SpecImportPlanRequest plus compiled ImportOverlay.
func buildServiceSourceImportRequest(absRoot string, src configfile.ServiceSourceDecl) (api.SpecImportPlanRequest, error) {
	return buildServiceSourceImportRequestWithDiscovery(absRoot, src, resolveEffectiveDiscoveryAuth(src.Discovery, discoveryCLIOptions{}))
}

// buildServiceSourceImportRequestWithDiscovery translates a static service(...) declaration into a SpecImportPlanRequest,
// attaching discoveryAuth for remote SourceURL fetches and ClearMCP/ClearAgent flags for primary endpoint contracts.
func buildServiceSourceImportRequestWithDiscovery(absRoot string, src configfile.ServiceSourceDecl, discoveryAuth *api.SpecImportDiscoveryAuth) (api.SpecImportPlanRequest, error) {
	// Surface static parse or header validation failures captured during declaration scanning immediately.
	if src.ParseError != "" {
		return api.SpecImportPlanRequest{}, errors.New(src.ParseError)
	}
	slug := safeConfigFileName(src.Name)
	// Reject declarations without a usable service name or source location.
	if slug == "" || strings.TrimSpace(src.Location) == "" {
		return api.SpecImportPlanRequest{}, errors.New("requires a valid name and from.location")
	}
	sourceFormat, targetType, err := mapServiceSourceFormat(src.FromKind)
	// Reject unsupported or missing service protocol kinds before reading specs or contacting Registry.
	if err != nil {
		return api.SpecImportPlanRequest{}, err
	}
	req := api.SpecImportPlanRequest{
		Name:         src.Name,
		Slug:         slug,
		Version:      strings.TrimSpace(src.Version),
		SourceFormat: sourceFormat,
		TargetType:   targetType,
	}
	req.SourceURL, req.SourceContent, err = readServiceSourceLocation(absRoot, src.SourceFile, src.Location)
	// Unreadable, escaping, or malformed contract locations fail before overlay compilation or network calls.
	if err != nil {
		return api.SpecImportPlanRequest{}, err
	}
	// Validate standalone remote MCP URLs and standalone A2A cards up front using the same surface rules as attachments.
	if targetType == "mcp" && req.SourceURL != "" {
		if _, urlErr := validateServiceAttachmentHTTPURL("MCP server URL", req.SourceURL); urlErr != nil {
			return api.SpecImportPlanRequest{}, urlErr
		}
	} else if targetType == "agent" {
		// Validate standalone remote Agent Card URLs or local Agent Card files before planning.
		if req.SourceURL != "" {
			if _, urlErr := validateServiceAttachmentHTTPURL("A2A Agent Card URL", req.SourceURL); urlErr != nil {
				return api.SpecImportPlanRequest{}, urlErr
			}
		} else if err := validateLocalA2ACardContent(src.Location, req.SourceContent); err != nil {
			return api.SpecImportPlanRequest{}, err
		}
	}
	// Forward endpoint-only registration for remote MCP and A2A URLs when discovery.skip is declared.
	if src.Discovery != nil && src.Discovery.Skip && (targetType == "mcp" || targetType == "agent") && req.SourceURL != "" && req.SourceContent == "" {
		req.SkipDiscovery = true
	} else if discoveryAuth != nil && req.SourceURL != "" && req.SourceContent == "" {
		// Attach bucket-secret discovery credentials whenever the primary contract fetches a remote HTTP(S) SourceURL.
		req.DiscoveryAuth = cloneSpecImportDiscoveryAuth(discoveryAuth)
	}
	// Clear any detached MCP catalog or A2A Agent Card on in-place same-version re-imports of primary endpoint contracts.
	if isPrimaryEndpointContractKind(src.FromKind) {
		hasMCPAttachment := false
		hasA2AAttachment := false
		for _, surface := range src.Attach {
			// Check each declared attachment kind so still-attached surfaces are retained while removed ones are cleared.
			switch strings.TrimSpace(surface.Kind) {
			case "mcp":
				hasMCPAttachment = true
			case "a2a", "a2a_agent_card":
				hasA2AAttachment = true
			}
		}
		req.ClearMCP = !hasMCPAttachment
		req.ClearAgent = !hasA2AAttachment
	}
	overlay, err := compileServiceSourceImportOverlay(src)
	// Overlay compilation errors reject malformed headers or auth declarations locally.
	if err != nil {
		return api.SpecImportPlanRequest{}, err
	}
	// Preserve compiled ImportOverlay v2 JSON across every protocol (including MCP and A2A) when auth or headers were declared.
	if overlay != nil {
		encoded, marshalErr := json.Marshal(overlay)
		// Propagate JSON encoding failures rather than submitting a request missing its auth or header overlay.
		if marshalErr != nil {
			return api.SpecImportPlanRequest{}, marshalErr
		}
		overlayStr := string(encoded)
		req.OverlayContent = &overlayStr
	}
	return req, nil
}

// mapServiceSourceFormat maps a service(...) protocol kind to its canonical Registry source_format and target_type identifiers.
func mapServiceSourceFormat(fromKind string) (string, string, error) {
	// Map each supported authoring protocol onto its canonical Registry/Engine wire source_format and target_type tokens.
	switch kind := strings.TrimSpace(fromKind); kind {
	case "openapi", "graphql", "swagger2", "postman", "asyncapi":
		// Standard API and event specs omit target_type so Registry imports all discovered endpoints and webhooks.
		return kind, "", nil
	case "mcp":
		// Registry requires target_type "mcp" to run live MCP server discovery on source_url and validate MCP catalog snapshots.
		return "mcp", "mcp", nil
	case "a2a", "a2a_agent_card":
		// Map A2A Agent Card sources onto Registry's canonical a2a_agent_card source_format and "agent" target_type.
		return "a2a_agent_card", "agent", nil
	case "googleDiscovery", "google_discovery":
		// Map camelCase googleDiscovery onto Registry's snake_case google_discovery wire format.
		return "google_discovery", "", nil
	case "":
		// Reject blank protocol kinds rather than falling back to content sniffing.
		return "", "", errors.New("requires a valid from.kind protocol")
	default:
		// Fail closed on unrecognized protocol identifiers before reading local files or contacting Registry.
		return "", "", fmt.Errorf("unsupported service protocol %q", fromKind)
	}
}

// overlayOAuth2Flow mirrors Registry models.OAuth2FlowContract JSON wire fields.
type overlayOAuth2Flow struct {
	AuthorizationURL       string            `json:"authorization_url,omitempty"`
	DeviceAuthorizationURL string            `json:"device_authorization_url,omitempty"`
	TokenURL               string            `json:"token_url,omitempty"`
	RefreshURL             string            `json:"refresh_url,omitempty"`
	Scopes                 map[string]string `json:"scopes"`
}

// overlayAuthConfig mirrors Registry models.AuthConfig JSON wire fields accepted by importoverlay.Decode.
type overlayAuthConfig struct {
	Name                    string                       `json:"name"`
	Type                    string                       `json:"type"`
	Scheme                  string                       `json:"scheme,omitempty"`
	BasicPasswordMode       string                       `json:"basic_password_mode,omitempty"`
	Location                string                       `json:"location,omitempty"`
	KeyName                 string                       `json:"key_name,omitempty"`
	OpenIDConnectURL        string                       `json:"open_id_connect_url,omitempty"`
	OAuth2MetadataURL       string                       `json:"oauth2_metadata_url,omitempty"`
	OAuth2Flows             map[string]overlayOAuth2Flow `json:"oauth2_flows,omitempty"`
	PKCERequired            bool                         `json:"pkce_required,omitempty"`
	ScopesDelimiter         string                       `json:"scopes_delimiter,omitempty"`
	TokenEndpointAuthMethod string                       `json:"token_endpoint_auth_method,omitempty"`
}

// overlaySecurityRequirement mirrors Registry models.SecurityRequirement JSON wire fields.
type overlaySecurityRequirement struct {
	Scheme string   `json:"scheme"`
	Scopes []string `json:"scopes"`
}

// overlaySecurityAlternative mirrors Registry models.SecurityAlternative JSON wire fields.
type overlaySecurityAlternative struct {
	Schemes []overlaySecurityRequirement `json:"schemes"`
}

// importOverlayPayload mirrors backend/internal/registry/importoverlay ImportOverlay schema v2 fields needed for service sync.
type importOverlayPayload struct {
	SchemaVersion          int                          `json:"schema_version"`
	BaseURL                string                       `json:"base_url,omitempty"`
	DefaultHeaders         map[string]string            `json:"default_headers,omitempty"`
	OverrideDefaultHeaders bool                         `json:"override_default_headers,omitempty"`
	AuthConfigs            []overlayAuthConfig          `json:"auth_configs,omitempty"`
	SecurityRequirements   []overlaySecurityAlternative `json:"security_requirements,omitempty"`
}

// compileServiceSourceImportOverlay compiles base_url, static headers, auth schemes, and security tuples into ImportOverlay schema v2.
func compileServiceSourceImportOverlay(src configfile.ServiceSourceDecl) (*importOverlayPayload, error) {
	// Propagate any parse error recorded during static TypeScript scanning.
	if src.ParseError != "" {
		return nil, errors.New(src.ParseError)
	}
	// Security tuples reference declared auth scheme names and cannot appear without an auth block.
	if src.HasSecurity && (!src.HasAuth || strings.TrimSpace(src.RawAuthSpec) == "") {
		return nil, errors.New("compile security overlay: security requires an auth declaration")
	}
	// Explicit auth flags with blank specs indicate malformed input rather than an omitted auth policy.
	if src.HasAuth && strings.TrimSpace(src.RawAuthSpec) == "" {
		return nil, errors.New("compile auth overlay: auth declaration cannot be empty")
	}
	baseURL := ""
	// Forward executionPolicy.baseUrl into the primary import overlay so specs without embedded server URLs (such as GraphQL SDL) populate service_versions.base_url.
	if src.ExecutionPolicy != nil && src.ExecutionPolicy.BaseURL != nil {
		baseURL = strings.TrimSpace(*src.ExecutionPolicy.BaseURL)
	}
	// Return nil when neither base_url, auth, security, nor headers were declared so ordinary specs skip an empty overlay.
	if baseURL == "" && !src.HasAuth && !src.HasSecurity && !src.HasHeaders && len(src.Headers) == 0 {
		return nil, nil
	}
	overlay := &importOverlayPayload{
		SchemaVersion: 2,
		BaseURL:       baseURL,
	}
	// Validate and copy static default headers using Registry's canonical default_headers rules.
	if src.HasHeaders || len(src.Headers) > 0 {
		// Reject malformed, protected, templated, or secret-shaped headers before emitting an overlay.
		if err := configfile.ValidateServiceSourceHeaders(src.Headers); err != nil {
			return nil, fmt.Errorf("compile headers overlay: %w", err)
		}
		// Only emit default_headers and opt into override_default_headers when at least one static header was declared.
		if len(src.Headers) > 0 {
			headers := make(map[string]string, len(src.Headers))
			for k, v := range src.Headers {
				headers[k] = v
			}
			overlay.DefaultHeaders = headers
			overlay.OverrideDefaultHeaders = true
		}
	}
	// Lower ergonomic TS auth declarations and security tuples into canonical Registry AuthConfigs + SecurityRequirements.
	if src.HasAuth {
		authConfigs, secReqs, err := lowerStaticAuthPolicyToOverlay(src.RawAuthSpec, src.HasSecurity, src.RawSecuritySpec)
		if err != nil {
			return nil, fmt.Errorf("compile auth overlay: %w", err)
		}
		overlay.AuthConfigs = authConfigs
		overlay.SecurityRequirements = secReqs
	}
	// Omit the overlay envelope completely if only an empty headers `{}` literal was supplied without base_url or auth.
	if overlay.BaseURL == "" && len(overlay.DefaultHeaders) == 0 && len(overlay.AuthConfigs) == 0 && len(overlay.SecurityRequirements) == 0 {
		return nil, nil
	}
	return overlay, nil
}

type normalizedAuthEntry struct {
	defaultName     string
	explicitName    string
	hasExplicitName bool
	defaultIsAuto   bool
	kind            string
	obj             configfile.TSObject
}

// lowerStaticAuthPolicyToOverlay parses static TS auth and optional security literals into canonical ImportOverlay v2 structures.
func lowerStaticAuthPolicyToOverlay(rawAuth string, hasSecurity bool, rawSecurity string) ([]overlayAuthConfig, []overlaySecurityAlternative, error) {
	parsedAuth, err := configfile.ParseStaticTSLiteral(rawAuth)
	// Reject dynamic identifiers, function calls, template interpolations, or syntax errors in auth literals.
	if err != nil {
		return nil, nil, err
	}
	entries, err := normalizeAuthDeclarations(parsedAuth)
	if err != nil {
		return nil, nil, err
	}
	authConfigs := make([]overlayAuthConfig, 0, len(entries))
	configsByName := make(map[string]overlayAuthConfig, len(entries))
	for _, entry := range entries {
		cfg, lowerErr := lowerOneAuthEntry(entry)
		if lowerErr != nil {
			return nil, nil, lowerErr
		}
		// Reject duplicate scheme names so security requirement tuples stay unambiguous.
		if _, exists := configsByName[cfg.Name]; exists {
			return nil, nil, fmt.Errorf("duplicate auth scheme name %q", cfg.Name)
		}
		configsByName[cfg.Name] = cfg
		authConfigs = append(authConfigs, cfg)
	}
	// Default to OR across all declared auth schemes when explicit security tuples are omitted.
	if !hasSecurity {
		reqs := make([]overlaySecurityAlternative, 0, len(authConfigs))
		for _, cfg := range authConfigs {
			reqs = append(reqs, overlaySecurityAlternative{
				Schemes: []overlaySecurityRequirement{
					{Scheme: cfg.Name, Scopes: []string{}},
				},
			})
		}
		return authConfigs, reqs, nil
	}
	// Explicit security matrices must be a static non-empty array of OR requirement tuples.
	if strings.TrimSpace(rawSecurity) == "" {
		return nil, nil, errors.New("security declaration cannot be empty")
	}
	parsedSec, err := configfile.ParseStaticTSLiteral(rawSecurity)
	if err != nil {
		return nil, nil, fmt.Errorf("security: %w", err)
	}
	secArr, ok := parsedSec.([]any)
	// Reject non-array security specifications that violate OR-of-AND structure.
	if !ok {
		return nil, nil, errors.New("security must be a static array of requirement tuples")
	}
	// Forbid an empty `security: []` slice so omitempty never drops security_requirements silently.
	if len(secArr) == 0 {
		return nil, nil, errors.New("security must contain at least one requirement tuple")
	}
	reqs := make([]overlaySecurityAlternative, 0, len(secArr))
	for _, tuple := range secArr {
		alt, tupleErr := lowerSecurityTuple(tuple, configsByName)
		if tupleErr != nil {
			return nil, nil, tupleErr
		}
		reqs = append(reqs, alt)
	}
	return authConfigs, reqs, nil
}

// normalizeAuthDeclarations normalizes array, single tagged-object, and ergonomic keyed-map auth forms into ordered entries.
func normalizeAuthDeclarations(rawAuth any) ([]normalizedAuthEntry, error) {
	switch v := rawAuth.(type) {
	case []any:
		// Empty auth arrays leave authentication undefined and must fail loudly.
		if len(v) == 0 {
			return nil, errors.New("auth declaration requires at least one scheme")
		}
		out := make([]normalizedAuthEntry, 0, len(v))
		for idx, item := range v {
			obj, ok := item.(configfile.TSObject)
			// Every element of an auth array must be a tagged static object literal.
			if !ok {
				return nil, errors.New("auth array elements must be static object literals")
			}
			entry, err := normalizeTaggedAuthObject(obj, idx)
			if err != nil {
				return nil, err
			}
			out = append(out, entry)
		}
		return out, nil
	case configfile.TSObject:
		// Empty auth objects declare zero schemes and must fail rather than leaving operations anonymous.
		if len(v.Fields) == 0 {
			return nil, errors.New("auth declaration cannot be empty")
		}
		// Distinguish a single tagged object `{ type: "bearer", ... }` from a keyed auth map `{ bearer: { ... } }`.
		if typeField, hasTopType := v.Lookup("type"); hasTopType {
			// A non-object `type` value indicates a tagged auth object.
			if _, typeValIsObj := typeField.Value.(configfile.TSObject); !typeValIsObj {
				entry, err := normalizeTaggedAuthObject(v, 0)
				if err != nil {
					return nil, err
				}
				return []normalizedAuthEntry{entry}, nil
			}
		}
		out := make([]normalizedAuthEntry, 0, len(v.Fields))
		for _, field := range v.Fields {
			entry, err := expandKeyedAuthField(field)
			if err != nil {
				return nil, err
			}
			out = append(out, entry)
		}
		return out, nil
	default:
		return nil, errors.New("auth declaration must be a static object or array literal")
	}
}

// normalizeTaggedAuthObject validates a single `{ type: "...", name?: "...", ... }` auth declaration.
func normalizeTaggedAuthObject(obj configfile.TSObject, index int) (normalizedAuthEntry, error) {
	typeField, ok := obj.Lookup("type")
	// Tagged auth objects require an explicit non-empty string discriminator.
	if !ok {
		return normalizedAuthEntry{}, errors.New("auth entry requires a non-empty static type string")
	}
	rawType, isStr := typeField.Value.(string)
	// Reject boolean, array, or blank `type` values so scheme dispatch stays deterministic.
	if !isStr || strings.TrimSpace(rawType) == "" {
		return normalizedAuthEntry{}, errors.New("auth entry requires a non-empty static type string")
	}
	rawType = strings.TrimSpace(rawType)
	kind, known := canonicalAuthKind(rawType)
	// Reject unrecognized scheme types before lowering into Registry models.AuthConfig.
	if !known {
		return normalizedAuthEntry{}, fmt.Errorf("unsupported auth type %q", rawType)
	}
	explicitName, hasExplicit, err := readOptionalAuthName(obj)
	if err != nil {
		return normalizedAuthEntry{}, err
	}
	return normalizedAuthEntry{
		defaultName:     fmt.Sprintf("%s_%d", rawType, index),
		explicitName:    explicitName,
		hasExplicitName: hasExplicit,
		defaultIsAuto:   true,
		kind:            kind,
		obj:             obj,
	}, nil
}

// expandKeyedAuthField expands one entry from an ergonomic keyed auth map such as `{ bearer: { scheme: "bearer" } }`.
func expandKeyedAuthField(field configfile.TSObjectField) (normalizedAuthEntry, error) {
	key := strings.TrimSpace(field.Key)
	// Reject blank map keys that cannot serve as scheme names.
	if key == "" {
		return normalizedAuthEntry{}, errors.New("auth map key must be non-empty")
	}
	keyKind, isKnownKind := canonicalAuthKind(key)
	// Support boolean shorthand `{ bearer: true }`, `{ basic: true }`, or `{ mtls: true }` for parameterless schemes.
	if boolVal, isBool := field.Value.(bool); isBool {
		if !isKnownKind || !boolVal {
			return normalizedAuthEntry{}, fmt.Errorf("unsupported boolean auth declaration entry %q", field.Key)
		}
		return normalizedAuthEntry{
			defaultName: key,
			kind:        keyKind,
			obj:         configfile.TSObject{},
		}, nil
	}
	obj, isObj := field.Value.(configfile.TSObject)
	// Non-boolean keyed auth entries must be static object literals.
	if !isObj {
		return normalizedAuthEntry{}, fmt.Errorf("unsupported auth declaration entry %q; expected an object or true", field.Key)
	}
	explicitName, hasExplicit, err := readOptionalAuthName(obj)
	if err != nil {
		return normalizedAuthEntry{}, err
	}
	// When the map key itself names a canonical auth kind, default `type` to that kind.
	if isKnownKind {
		if typeField, hasInnerType := obj.Lookup("type"); hasInnerType {
			innerType, isStr := typeField.Value.(string)
			// Reject non-string or blank inner `type` overrides on keyed auth entries.
			if !isStr || strings.TrimSpace(innerType) == "" {
				return normalizedAuthEntry{}, fmt.Errorf("auth entry %q type must be a non-empty string", key)
			}
			innerKind, innerKnown := canonicalAuthKind(strings.TrimSpace(innerType))
			// Reject unknown inner auth types rather than falling back to the outer map key.
			if !innerKnown {
				return normalizedAuthEntry{}, fmt.Errorf("unsupported auth type %q on entry %q", innerType, key)
			}
			// Reject contradictory keyed entries such as `{ bearer: { type: "oauth2" } }`.
			if !compatibleAuthKinds(keyKind, innerKind) {
				return normalizedAuthEntry{}, fmt.Errorf("auth entry %q conflicts with inner type %q", key, innerType)
			}
			keyKind = innerKind
		}
		return normalizedAuthEntry{
			defaultName:     key,
			explicitName:    explicitName,
			hasExplicitName: hasExplicit,
			kind:            keyKind,
			obj:             obj,
		}, nil
	}
	// Custom-named map entries like `{ primaryAuth: { type: "oauth2", ... } }` require an explicit inner `type`.
	typeField, hasInnerType := obj.Lookup("type")
	if !hasInnerType {
		return normalizedAuthEntry{}, fmt.Errorf("auth declaration entry %q requires a type field", key)
	}
	innerType, isStr := typeField.Value.(string)
	// Require a non-empty string `type` discriminator on custom-named auth entries.
	if !isStr || strings.TrimSpace(innerType) == "" {
		return normalizedAuthEntry{}, fmt.Errorf("auth entry %q requires a non-empty static type string", key)
	}
	innerKind, innerKnown := canonicalAuthKind(strings.TrimSpace(innerType))
	// Reject unrecognized auth scheme discriminators on custom-named map entries.
	if !innerKnown {
		return normalizedAuthEntry{}, fmt.Errorf("unsupported auth type %q on entry %q", innerType, key)
	}
	return normalizedAuthEntry{
		defaultName:     key,
		explicitName:    explicitName,
		hasExplicitName: hasExplicit,
		kind:            innerKind,
		obj:             obj,
	}, nil
}

// canonicalAuthKind maps authored TS/OpenAPI scheme discriminators onto the canonical lowerer families.
func canonicalAuthKind(raw string) (string, bool) {
	// Normalize ergonomic camelCase, snake_case, and OpenAPI 3 securityScheme type aliases onto internal lowerer keys.
	switch raw {
	case "bearer":
		return "bearer", true
	case "basic":
		return "basic", true
	case "http":
		return "http", true
	case "apiKey", "api_key":
		return "apiKey", true
	case "oauth2":
		return "oauth2", true
	case "oidc", "openIdConnect", "open_id_connect":
		return "oidc", true
	case "mtls", "mutualTLS", "mutual_tls":
		return "mtls", true
	default:
		return "", false
	}
}

// compatibleAuthKinds reports whether a keyed map key kind and inner type kind agree.
func compatibleAuthKinds(keyKind, innerKind string) bool {
	// Exact family match is always consistent.
	if keyKind == innerKind {
		return true
	}
	// Allow `{ bearer: { type: "http", scheme: "bearer" } }` and `{ http: { type: "bearer" } }`.
	if (keyKind == "bearer" || keyKind == "basic") && innerKind == "http" {
		return true
	}
	if keyKind == "http" && (innerKind == "bearer" || innerKind == "basic") {
		return true
	}
	return false
}

// readOptionalAuthName reads and trims an optional `name` property on an auth object literal.
func readOptionalAuthName(obj configfile.TSObject) (string, bool, error) {
	field, ok := obj.Lookup("name")
	// Omitted `name` lets the caller apply the map key or positional default scheme name.
	if !ok {
		return "", false, nil
	}
	str, isStr := field.Value.(string)
	// Reject non-string or blank scheme names early.
	if !isStr || strings.TrimSpace(str) == "" {
		return "", false, errors.New("auth field \"name\" must be a non-empty string")
	}
	return strings.TrimSpace(str), true, nil
}

// resolveAuthSchemeName picks explicit `name` when present, otherwise falling back to the entry's default name.
func resolveAuthSchemeName(entry normalizedAuthEntry) string {
	// Explicit author scheme names override positional or keyed defaults so security tuples can reference them.
	if entry.hasExplicitName {
		return entry.explicitName
	}
	return entry.defaultName
}

// lowerOneAuthEntry dispatches a normalized auth entry to its scheme-specific canonical models.AuthConfig lowerer.
func lowerOneAuthEntry(entry normalizedAuthEntry) (overlayAuthConfig, error) {
	// Dispatch each normalized entry to the lowerer owning its canonical Registry models.AuthConfig fields.
	switch entry.kind {
	case "bearer":
		return lowerBearerAuthEntry(resolveAuthSchemeName(entry), entry.obj)
	case "basic":
		return lowerBasicAuthEntry(resolveAuthSchemeName(entry), entry.obj)
	case "http":
		return lowerHTTPAuthEntry(resolveAuthSchemeName(entry), entry.obj)
	case "apiKey":
		return lowerAPIKeyAuthEntry(entry)
	case "oauth2":
		return lowerOAuth2AuthEntry(resolveAuthSchemeName(entry), entry.obj)
	case "oidc":
		return lowerOIDCAuthEntry(resolveAuthSchemeName(entry), entry.obj)
	case "mtls":
		return lowerMTLSAuthEntry(resolveAuthSchemeName(entry), entry.obj)
	default:
		return overlayAuthConfig{}, fmt.Errorf("unsupported auth type %q", entry.kind)
	}
}

// ensureAllowedAuthFields rejects unknown properties on an auth object so typos or invalid fields fail closed.
func ensureAllowedAuthFields(schemeName string, obj configfile.TSObject, allowed map[string]bool) error {
	for _, f := range obj.Fields {
		// Reject any property outside the closed per-scheme vocabulary before emitting strict ImportOverlay JSON.
		if !allowed[f.Key] {
			return fmt.Errorf("unsupported property %q on auth scheme %q", f.Key, schemeName)
		}
	}
	return nil
}

var (
	allowedBearerFields = map[string]bool{
		"type": true, "name": true, "scheme": true, "bearerFormat": true, "bearer_format": true,
	}
	allowedBasicFields = map[string]bool{
		"type": true, "name": true, "scheme": true, "emptyPassword": true,
		"basicPasswordMode": true, "basic_password_mode": true,
	}
	allowedAPIKeyFields = map[string]bool{
		"type": true, "name": true, "in": true, "location": true,
		"paramName": true, "keyName": true, "key_name": true,
	}
	allowedOAuth2Fields = map[string]bool{
		"type": true, "name": true, "flows": true, "oauth2Flows": true, "oauth2_flows": true,
		"oauth2MetadataUrl": true, "oauth2_metadata_url": true,
		"tokenEndpointAuthMethod": true, "token_endpoint_auth_method": true,
		"pkceRequired": true, "pkce_required": true,
		"scopesDelimiter": true, "scopes_delimiter": true,
	}
	allowedOAuth2FlowFields = map[string]bool{
		"authorizationUrl": true, "authorization_url": true,
		"deviceAuthorizationUrl": true, "device_authorization_url": true,
		"tokenUrl": true, "token_url": true,
		"refreshUrl": true, "refresh_url": true,
		"scopes": true,
	}
	allowedOIDCFields = map[string]bool{
		"type": true, "name": true,
		"openIdConnectUrl": true, "open_id_connect_url": true,
		"discoveryUrl": true, "discovery_url": true, "url": true,
		"issuerUrl": true, "issuer_url": true,
	}
	allowedMTLSFields = map[string]bool{
		"type": true, "name": true,
	}
)

// lowerHTTPAuthEntry dispatches `{ type: "http", scheme: "bearer" | "basic" }` to the matching HTTP scheme lowerer.
func lowerHTTPAuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	scheme, hasScheme, err := readOptionalScalarAlias[string](obj, "string", "scheme")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// HTTP auth configs require an explicit "bearer" or "basic" scheme discriminator.
	if !hasScheme {
		return overlayAuthConfig{}, fmt.Errorf("http auth %q requires scheme \"bearer\" or \"basic\"", name)
	}
	// Route HTTP auth strictly to the supported bearer or basic transport scheme lowerers.
	switch scheme {
	case "bearer":
		return lowerBearerAuthEntry(name, obj)
	case "basic":
		return lowerBasicAuthEntry(name, obj)
	default:
		return overlayAuthConfig{}, fmt.Errorf("http auth %q scheme must be \"bearer\" or \"basic\", got %q", name, scheme)
	}
}

// lowerBearerAuthEntry lowers a bearer auth spec into canonical `{ name, type: "http", scheme: "bearer" }`.
func lowerBearerAuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	if err := ensureAllowedAuthFields(name, obj, allowedBearerFields); err != nil {
		return overlayAuthConfig{}, err
	}
	// Reject contradictory explicit scheme hints such as `{ bearer: { scheme: "basic" } }`.
	if scheme, hasScheme, err := readOptionalScalarAlias[string](obj, "string", "scheme"); err != nil {
		return overlayAuthConfig{}, err
	} else if hasScheme && scheme != "bearer" {
		return overlayAuthConfig{}, fmt.Errorf("bearer auth %q scheme must be \"bearer\"", name)
	}
	// Validate optional bearerFormat as a string while omitting it from wire JSON because models.AuthConfig has no bearer_format field.
	if _, _, err := readOptionalScalarAlias[string](obj, "string", "bearerFormat", "bearer_format"); err != nil {
		return overlayAuthConfig{}, err
	}
	return overlayAuthConfig{
		Name:   name,
		Type:   "http",
		Scheme: "bearer",
	}, nil
}

// lowerBasicAuthEntry lowers a basic auth spec into canonical `{ name, type: "http", scheme: "basic", basic_password_mode? }`.
func lowerBasicAuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	if err := ensureAllowedAuthFields(name, obj, allowedBasicFields); err != nil {
		return overlayAuthConfig{}, err
	}
	// Reject contradictory explicit scheme hints on basic auth declarations.
	if scheme, hasScheme, err := readOptionalScalarAlias[string](obj, "string", "scheme"); err != nil {
		return overlayAuthConfig{}, err
	} else if hasScheme && scheme != "basic" {
		return overlayAuthConfig{}, fmt.Errorf("basic auth %q scheme must be \"basic\"", name)
	}
	emptyPwd, hasEmptyPwd, err := readOptionalScalarAlias[bool](obj, "boolean", "emptyPassword")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	mode, hasMode, err := readOptionalScalarAlias[string](obj, "string", "basicPasswordMode", "basic_password_mode")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// Validate explicit basic_password_mode against Registry's closed enum.
	if hasMode && mode != "empty" && mode != "required" && mode != "optional" {
		return overlayAuthConfig{}, fmt.Errorf("basic auth %q basic_password_mode %q must be required, optional, or empty", name, mode)
	}
	// Reject conflicting emptyPassword: true alongside basic_password_mode: "required"/"optional".
	if hasEmptyPwd && emptyPwd {
		if hasMode && mode != "empty" {
			return overlayAuthConfig{}, fmt.Errorf("basic auth %q emptyPassword conflicts with basic_password_mode %q", name, mode)
		}
		mode = "empty"
	}
	return overlayAuthConfig{
		Name:              name,
		Type:              "http",
		Scheme:            "basic",
		BasicPasswordMode: mode,
	}, nil
}

// lowerAPIKeyAuthEntry lowers an apiKey auth spec into canonical `{ name, type: "apiKey", location, key_name }`.
func lowerAPIKeyAuthEntry(entry normalizedAuthEntry) (overlayAuthConfig, error) {
	schemeName := resolveAuthSchemeName(entry)
	if err := ensureAllowedAuthFields(schemeName, entry.obj, allowedAPIKeyFields); err != nil {
		return overlayAuthConfig{}, err
	}
	loc, hasLoc, err := readOptionalScalarAlias[string](entry.obj, "string", "in", "location")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// Restrict API key transport strictly to header, query, or cookie locations.
	if !hasLoc || (loc != "header" && loc != "query" && loc != "cookie") {
		return overlayAuthConfig{}, fmt.Errorf("apiKey auth %q requires in/location: \"header\" | \"query\" | \"cookie\"", schemeName)
	}
	keyName, hasKeyName, err := readOptionalScalarAlias[string](entry.obj, "string", "paramName", "keyName", "key_name")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// When paramName/keyName is omitted, fall back to an explicit OpenAPI-style `name` field for key_name.
	if !hasKeyName || strings.TrimSpace(keyName) == "" {
		if entry.hasExplicitName {
			keyName = entry.explicitName
			// Preserve the outer keyed-map key as the scheme name when `name` supplied the header/query parameter name.
			if !entry.defaultIsAuto {
				schemeName = entry.defaultName
			}
		} else {
			return overlayAuthConfig{}, fmt.Errorf("apiKey auth %q requires a non-empty paramName", schemeName)
		}
	}
	return overlayAuthConfig{
		Name:     schemeName,
		Type:     "apiKey",
		Location: loc,
		KeyName:  strings.TrimSpace(keyName),
	}, nil
}

// isValidHTTPSAuthURL mirrors Registry securitycontract's HTTPS-without-userinfo rule.
func isValidHTTPSAuthURL(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	return err == nil && parsed.Scheme == "https" && parsed.Host != "" && parsed.User == nil
}

// lowerOAuth2AuthEntry lowers an oauth2 auth spec and nested flows into canonical Registry models.AuthConfig shape.
func lowerOAuth2AuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	if err := ensureAllowedAuthFields(name, obj, allowedOAuth2Fields); err != nil {
		return overlayAuthConfig{}, err
	}
	flowsObj, err := readRequiredObjectAlias(obj, name, "flows", "oauth2Flows", "oauth2_flows")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// Require at least one flow definition so OAuth2 policies remain actionable.
	if len(flowsObj.Fields) == 0 {
		return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q requires at least one flow definition", name)
	}
	rawMetadataURL, _, err := readOptionalScalarAlias[string](obj, "string", "oauth2MetadataUrl", "oauth2_metadata_url")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	metadataURL := strings.TrimSpace(rawMetadataURL)
	// Enforce HTTPS-without-userinfo on oauth2_metadata_url pre-flight.
	if metadataURL != "" && !isValidHTTPSAuthURL(metadataURL) {
		return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q oauth2_metadata_url must be an absolute HTTPS URL without credentials", name)
	}
	rawTokenAuthMethod, _, err := readOptionalScalarAlias[string](obj, "string", "tokenEndpointAuthMethod", "token_endpoint_auth_method")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	tokenAuthMethod := strings.TrimSpace(rawTokenAuthMethod)
	// Enforce Registry's closed TokenEndpointAuthMethod enum pre-flight.
	if tokenAuthMethod != "" && tokenAuthMethod != "client_secret_basic" && tokenAuthMethod != "client_secret_post" {
		return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q token_endpoint_auth_method must be \"client_secret_basic\" or \"client_secret_post\"", name)
	}
	pkceRequired, _, err := readOptionalScalarAlias[bool](obj, "boolean", "pkceRequired", "pkce_required")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	scopesDelim, hasDelim, err := readOptionalScalarAlias[string](obj, "string", "scopesDelimiter", "scopes_delimiter")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	// Registry securitycontract accepts only "space" or "comma" for scopes_delimiter.
	if hasDelim && scopesDelim != "space" && scopesDelim != "comma" {
		return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q scopesDelimiter must be \"space\" or \"comma\"", name)
	}
	flows := make(map[string]overlayOAuth2Flow, len(flowsObj.Fields))
	for _, ff := range flowsObj.Fields {
		canonFlowName, ok := canonicalOAuth2FlowName(ff.Key)
		// Reject unrecognized flow identifiers before emitting overlay JSON.
		if !ok {
			return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q has unsupported flow %q", name, ff.Key)
		}
		// Prevent camelCase and snake_case spellings of the same flow from colliding silently.
		if _, dup := flows[canonFlowName]; dup {
			return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q has duplicate flow %q", name, canonFlowName)
		}
		flowSpec, isObj := ff.Value.(configfile.TSObject)
		// Each flow entry under `flows` must be a static object literal.
		if !isObj {
			return overlayAuthConfig{}, fmt.Errorf("oauth2 flow %q on %q must be an object", ff.Key, name)
		}
		loweredFlow, flowErr := lowerOneOAuth2Flow(name, canonFlowName, flowSpec)
		if flowErr != nil {
			return overlayAuthConfig{}, flowErr
		}
		flows[canonFlowName] = loweredFlow
	}
	// Mirror Registry securitycontract: pkce_required requires authorizationCode with authorization_url.
	if pkceRequired {
		authCodeFlow, ok := flows["authorizationCode"]
		if !ok || authCodeFlow.AuthorizationURL == "" {
			return overlayAuthConfig{}, fmt.Errorf("oauth2 auth %q pkce_required requires an authorizationCode flow with authorization_url", name)
		}
	}
	return overlayAuthConfig{
		Name:                    name,
		Type:                    "oauth2",
		OAuth2MetadataURL:       metadataURL,
		OAuth2Flows:             flows,
		PKCERequired:            pkceRequired,
		ScopesDelimiter:         scopesDelim,
		TokenEndpointAuthMethod: tokenAuthMethod,
	}, nil
}

// canonicalOAuth2FlowName normalizes TS/wire flow names onto Registry securitycontract's exact flow keys.
func canonicalOAuth2FlowName(raw string) (string, bool) {
	// Map both camelCase and snake_case OAuth2 grant names onto Registry securitycontract's accepted flow keys.
	switch strings.TrimSpace(raw) {
	case "authorizationCode", "authorization_code":
		return "authorizationCode", true
	case "clientCredentials", "client_credentials":
		return "clientCredentials", true
	case "deviceAuthorization", "device_authorization", "deviceCode", "device_code":
		return "deviceAuthorization", true
	case "implicit":
		return "implicit", true
	case "password":
		return "password", true
	default:
		return "", false
	}
}

// lowerOneOAuth2Flow lowers one OAuth2 flow object with snake_case URLs, endpoint validation, and a non-nil scopes map.
func lowerOneOAuth2Flow(schemeName, flowName string, obj configfile.TSObject) (overlayOAuth2Flow, error) {
	if err := ensureAllowedAuthFields(schemeName+"."+flowName, obj, allowedOAuth2FlowFields); err != nil {
		return overlayOAuth2Flow{}, err
	}
	rawAuthURL, _, err := readOptionalScalarAlias[string](obj, "string", "authorizationUrl", "authorization_url")
	if err != nil {
		return overlayOAuth2Flow{}, err
	}
	rawDeviceURL, _, err := readOptionalScalarAlias[string](obj, "string", "deviceAuthorizationUrl", "device_authorization_url")
	if err != nil {
		return overlayOAuth2Flow{}, err
	}
	rawTokenURL, _, err := readOptionalScalarAlias[string](obj, "string", "tokenUrl", "token_url")
	if err != nil {
		return overlayOAuth2Flow{}, err
	}
	rawRefreshURL, _, err := readOptionalScalarAlias[string](obj, "string", "refreshUrl", "refresh_url")
	if err != nil {
		return overlayOAuth2Flow{}, err
	}
	authURL := strings.TrimSpace(rawAuthURL)
	deviceURL := strings.TrimSpace(rawDeviceURL)
	tokenURL := strings.TrimSpace(rawTokenURL)
	refreshURL := strings.TrimSpace(rawRefreshURL)
	// Enforce HTTPS-without-userinfo whenever a device_authorization_url is supplied on any flow.
	if deviceURL != "" && !isValidHTTPSAuthURL(deviceURL) {
		return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q on %q requires an HTTPS device_authorization_url without credentials", flowName, schemeName)
	}
	// Browser-redirect flows require authorization_url in Registry securitycontract.
	if (flowName == "implicit" || flowName == "authorizationCode") && authURL == "" {
		return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q on %q requires authorization_url", flowName, schemeName)
	}
	// Token-exchanging flows require token_url in Registry securitycontract.
	if flowName != "implicit" && tokenURL == "" {
		return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q on %q requires token_url", flowName, schemeName)
	}
	// Device authorization flows require an HTTPS device_authorization_url without embedded credentials.
	if flowName == "deviceAuthorization" && !isValidHTTPSAuthURL(deviceURL) {
		return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q on %q requires an HTTPS device_authorization_url", flowName, schemeName)
	}
	// Registry securitycontract requires scopes to serialize as a non-nil JSON object `{}` on every OAuth2 flow.
	scopes := make(map[string]string)
	if scopesField, hasScopes := obj.Lookup("scopes"); hasScopes {
		scopesObj, isObj := scopesField.Value.(configfile.TSObject)
		// Reject array or primitive `scopes` values because OpenAPI/Registry flows map scope names to descriptions.
		if !isObj {
			return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q scopes on %q must be an object", flowName, schemeName)
		}
		for _, sf := range scopesObj.Fields {
			desc, isStr := sf.Value.(string)
			// Every scope description in the map must be a static string literal.
			if !isStr {
				return overlayOAuth2Flow{}, fmt.Errorf("oauth2 flow %q scope %q description must be a string", flowName, sf.Key)
			}
			scopes[sf.Key] = desc
		}
	}
	return overlayOAuth2Flow{
		AuthorizationURL:       authURL,
		DeviceAuthorizationURL: deviceURL,
		TokenURL:               tokenURL,
		RefreshURL:             refreshURL,
		Scopes:                 scopes,
	}, nil
}

// lowerOIDCAuthEntry lowers an OIDC auth spec into canonical `{ name, type: "openIdConnect", open_id_connect_url? }`.
func lowerOIDCAuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	if err := ensureAllowedAuthFields(name, obj, allowedOIDCFields); err != nil {
		return overlayAuthConfig{}, err
	}
	discoveryURL, hasDiscovery, err := readOptionalScalarAlias[string](obj, "string", "openIdConnectUrl", "open_id_connect_url", "discoveryUrl", "discovery_url", "url")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	issuerURL, hasIssuer, err := readOptionalScalarAlias[string](obj, "string", "issuerUrl", "issuer_url")
	if err != nil {
		return overlayAuthConfig{}, err
	}
	cfg := overlayAuthConfig{
		Name: name,
		Type: "openIdConnect",
	}
	// Prefer an explicit discovery document URL; otherwise derive standard OIDC discovery from issuerUrl.
	if hasDiscovery && strings.TrimSpace(discoveryURL) != "" {
		cfg.OpenIDConnectURL = strings.TrimSpace(discoveryURL)
	} else if hasIssuer && strings.TrimSpace(issuerURL) != "" {
		cfg.OpenIDConnectURL = strings.TrimRight(strings.TrimSpace(issuerURL), "/") + "/.well-known/openid-configuration"
	}
	return cfg, nil
}

// lowerMTLSAuthEntry lowers an mTLS auth spec into canonical `{ name, type: "mutualTLS" }`.
func lowerMTLSAuthEntry(name string, obj configfile.TSObject) (overlayAuthConfig, error) {
	if err := ensureAllowedAuthFields(name, obj, allowedMTLSFields); err != nil {
		return overlayAuthConfig{}, err
	}
	return overlayAuthConfig{
		Name: name,
		Type: "mutualTLS",
	}, nil
}

// lowerSecurityTuple converts one OR-branch tuple (string array or scheme->scopes object) into an AND requirement list.
func lowerSecurityTuple(tuple any, configsByName map[string]overlayAuthConfig) (overlaySecurityAlternative, error) {
	switch v := tuple.(type) {
	case []any:
		schemes := make([]overlaySecurityRequirement, 0, len(v))
		seen := make(map[string]bool, len(v))
		for _, item := range v {
			scheme, ok := item.(string)
			scheme = strings.TrimSpace(scheme)
			// Every tuple element must reference a declared auth config name.
			if !ok || scheme == "" {
				return overlaySecurityAlternative{}, fmt.Errorf("security requirement references unknown auth scheme %q", fmt.Sprint(item))
			}
			if _, exists := configsByName[scheme]; !exists {
				return overlaySecurityAlternative{}, fmt.Errorf("security requirement references unknown auth scheme %q", scheme)
			}
			// Reject duplicate scheme names inside the same AND requirement alternative.
			if seen[scheme] {
				return overlaySecurityAlternative{}, fmt.Errorf("duplicate requirement scheme %q in security tuple", scheme)
			}
			seen[scheme] = true
			schemes = append(schemes, overlaySecurityRequirement{Scheme: scheme, Scopes: []string{}})
		}
		return overlaySecurityAlternative{Schemes: schemes}, nil
	case configfile.TSObject:
		schemes := make([]overlaySecurityRequirement, 0, len(v.Fields))
		seen := make(map[string]bool, len(v.Fields))
		for _, field := range v.Fields {
			scheme := strings.TrimSpace(field.Key)
			cfg, exists := configsByName[scheme]
			// Reject dangling scheme references before emitting ImportOverlay JSON.
			if scheme == "" || !exists {
				return overlaySecurityAlternative{}, fmt.Errorf("security requirement references unknown auth scheme %q", field.Key)
			}
			// Reject duplicate scheme entries within the same AND alternative.
			if seen[scheme] {
				return overlaySecurityAlternative{}, fmt.Errorf("duplicate requirement scheme %q in security tuple", scheme)
			}
			seen[scheme] = true
			rawScopes, isArr := field.Value.([]any)
			// Scopes must be a static string array so downstream Registry scope validation remains typed.
			if !isArr {
				return overlaySecurityAlternative{}, fmt.Errorf("security scopes for %q must be a string array", scheme)
			}
			scopes := make([]string, 0, len(rawScopes))
			for _, rs := range rawScopes {
				s, isStr := rs.(string)
				// Reject non-string scope elements inside a scheme's scope list.
				if !isStr {
					return overlaySecurityAlternative{}, fmt.Errorf("security scopes for %q must be strings", scheme)
				}
				// Mirror Registry securitycontract by rejecting empty or whitespace-only scope tokens.
				if strings.TrimSpace(s) == "" {
					return overlaySecurityAlternative{}, fmt.Errorf("security scopes for %q cannot contain an empty scope", scheme)
				}
				scopes = append(scopes, s)
			}
			// Validate scope compatibility against the referenced scheme type and declared OAuth2 flows.
			if err := validateSecurityRequirementScopes(scheme, scopes, cfg); err != nil {
				return overlaySecurityAlternative{}, err
			}
			schemes = append(schemes, overlaySecurityRequirement{Scheme: scheme, Scopes: scopes})
		}
		return overlaySecurityAlternative{Schemes: schemes}, nil
	default:
		return overlaySecurityAlternative{}, errors.New("security requirement tuple must be an array or object")
	}
}

// validateSecurityRequirementScopes mirrors Registry securitycontract.validateRequirementScopes pre-flight checks.
func validateSecurityRequirementScopes(scheme string, scopes []string, cfg overlayAuthConfig) error {
	// Empty scope lists are valid across all auth scheme types.
	if len(scopes) == 0 {
		return nil
	}
	// Only oauth2 and openIdConnect schemes accept non-empty security scopes in Registry securitycontract.
	if cfg.Type != "oauth2" && cfg.Type != "openIdConnect" {
		return fmt.Errorf("auth scheme %q (type %q) does not accept security scopes", scheme, cfg.Type)
	}
	// OpenIdConnect discovers supported scopes dynamically; OAuth2 checks declared flow scopes.
	if cfg.Type != "oauth2" {
		return nil
	}
	declared := make(map[string]bool)
	for _, flow := range cfg.OAuth2Flows {
		for scopeName := range flow.Scopes {
			declared[scopeName] = true
		}
	}
	for _, s := range scopes {
		// Every required OAuth2 scope must be declared in at least one static flow's scopes map.
		if !declared[s] {
			return fmt.Errorf("auth scheme %q does not declare required security scope %q", scheme, s)
		}
	}
	return nil
}

// readOptionalScalarAlias reads at most one matching scalar field of type T among aliases, rejecting type mismatches and conflicting duplicates.
func readOptionalScalarAlias[T comparable](obj configfile.TSObject, typeLabel string, aliases ...string) (T, bool, error) {
	var zero T
	var foundVal T
	var foundKey string
	for _, key := range aliases {
		field, ok := obj.Lookup(key)
		// Skip alias spellings absent from this object literal.
		if !ok {
			continue
		}
		typed, isTyped := field.Value.(T)
		// Enforce expected scalar type so booleans or nested objects cannot masquerade as strings (or vice versa).
		if !isTyped {
			return zero, false, fmt.Errorf("auth field %q must be a %s", key, typeLabel)
		}
		// Reject conflicting values when both camelCase and snake_case aliases are supplied on one object.
		if foundKey != "" && typed != foundVal {
			return zero, false, fmt.Errorf("conflicting values for %q and %q", foundKey, key)
		}
		foundKey = key
		foundVal = typed
	}
	return foundVal, foundKey != "", nil
}

// readRequiredObjectAlias locates one required nested TSObject among aliases.
func readRequiredObjectAlias(obj configfile.TSObject, schemeName string, aliases ...string) (configfile.TSObject, error) {
	var found configfile.TSObject
	var foundKey string
	for _, key := range aliases {
		field, ok := obj.Lookup(key)
		// Skip alias spellings absent from this object literal.
		if !ok {
			continue
		}
		nested, isObj := field.Value.(configfile.TSObject)
		// Reject non-object alias values before emitting overlay JSON.
		if !isObj {
			return configfile.TSObject{}, fmt.Errorf("auth %q field %q must be an object", schemeName, key)
		}
		// Reject duplicate alias spellings on the same auth object.
		if foundKey != "" {
			return configfile.TSObject{}, fmt.Errorf("auth %q specifies both %q and %q", schemeName, foundKey, key)
		}
		found = nested
		foundKey = key
	}
	// Require at least one matching object field to be present.
	if foundKey == "" {
		return configfile.TSObject{}, fmt.Errorf("auth %q requires %q", schemeName, aliases[0])
	}
	return found, nil
}
