package configfile

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode"

	"github.com/Usefused/cli/internal/signaturepolicy"
	"github.com/Usefused/cli/internal/webhooklifecycle"
)

// isValidOpaqueServiceID reports whether value is a non-empty bounded identifier free of whitespace or control runes.
func isValidOpaqueServiceID(value string) bool {
	// Reject empty or oversized IDs before scanning individual runes.
	if len(value) == 0 || len(value) > maxServiceVersionLength {
		return false
	}
	for _, r := range value {
		// Reject spaces and control characters that could corrupt API paths or receipts.
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// parseServiceVersionsValue lowers a static `versions: [...]` array of version strings or version config objects.
func parseServiceVersionsValue(val any) ([]WorkspaceServiceVersion, error) {
	items, ok := val.([]any)
	// Require a static array literal for multi-version service declarations.
	if !ok {
		return nil, errors.New(`option "versions" must be a static array of version strings or version objects`)
	}
	out := make([]WorkspaceServiceVersion, 0, len(items))
	for i, item := range items {
		// Admit concise string shorthand alongside full per-version config objects.
		switch typed := item.(type) {
		case string:
			// Validate bare version strings against Fused's bounded whitespace-free version grammar.
			if !isValidServiceVersion(typed) {
				return nil, fmt.Errorf("versions[%d]: invalid Service version %q", i, typed)
			}
			out = append(out, WorkspaceServiceVersion{Version: typed})
		case TSObject:
			entry, err := parseServiceVersionObject(typed)
			// Prefix per-entry errors with the array index for actionable diagnostics.
			if err != nil {
				return nil, fmt.Errorf("versions[%d]: %w", i, err)
			}
			out = append(out, entry)
		default:
			return nil, fmt.Errorf("versions[%d] must be a version string or object literal", i)
		}
	}
	return out, nil
}

// parseServiceVersionObject lowers one `{ version, serviceVersionId?, public?, executionPolicy?, connectionProfiles? }` entry.
func parseServiceVersionObject(obj TSObject) (WorkspaceServiceVersion, error) {
	var entry WorkspaceServiceVersion
	seenCanonical := make(map[string]string, len(obj.Fields))
	for _, field := range obj.Fields {
		// Normalize camelCase and snake_case aliases onto canonical version entry keys.
		canon, err := canonicalVersionFieldKey(field.Key)
		// Reject unknown properties fail-closed so typos never silently drop policy or identity.
		if err != nil {
			return WorkspaceServiceVersion{}, err
		}
		// Reject competing camelCase and snake_case spellings on the same version entry.
		if prev, dup := seenCanonical[canon]; dup {
			return WorkspaceServiceVersion{}, fmt.Errorf("conflicting fields %q and %q on version entry", prev, field.Key)
		}
		seenCanonical[canon] = field.Key
		// Apply the validated value onto the matching WorkspaceServiceVersion field.
		if err := applyServiceVersionField(&entry, canon, field.Value); err != nil {
			return WorkspaceServiceVersion{}, err
		}
	}
	// Require a non-empty version label on every object-form entry.
	if strings.TrimSpace(entry.Version) == "" {
		return WorkspaceServiceVersion{}, errors.New(`version entry requires a non-empty "version" string`)
	}
	return entry, nil
}

// canonicalVersionFieldKey maps admitted version entry property spellings onto canonical snake_case field names.
func canonicalVersionFieldKey(key string) (string, error) {
	// Admit canonical camelCase primary names and snake_case aliases strictly within the closed version schema.
	switch key {
	case "version":
		return "version", nil
	case "serviceVersionId", "service_version_id":
		return "service_version_id", nil
	case "public":
		return "public", nil
	case "executionPolicy", "execution_policy":
		return "execution_policy", nil
	case "connectionProfiles", "connection_profiles":
		return "connection_profiles", nil
	default:
		return "", fmt.Errorf("unsupported property %q in versions entry", key)
	}
}

// applyServiceVersionField validates and assigns one canonical field onto entry.
func applyServiceVersionField(entry *WorkspaceServiceVersion, canon string, val any) error {
	// Dispatch strictly on the closed set of canonical WorkspaceServiceVersion properties.
	switch canon {
	case "version":
		ver, ok := val.(string)
		// Require a static string matching Fused's version label rules.
		if !ok || !isValidServiceVersion(ver) {
			return fmt.Errorf(`field "version" must be a valid non-empty version string`)
		}
		entry.Version = ver
		return nil
	case "service_version_id":
		id, ok := val.(string)
		// Require a non-empty whitespace-free version UUID or opaque Engine ID.
		if !ok || !isValidOpaqueServiceID(id) {
			return errors.New(`field "serviceVersionId" must be a non-empty static string without whitespace`)
		}
		entry.ServiceVersionID = id
		return nil
	case "public":
		pub, ok := val.(bool)
		// Visibility flags must be explicit booleans without string coercion.
		if !ok {
			return errors.New(`field "public" must be a static boolean literal`)
		}
		entry.Public = &pub
		return nil
	case "execution_policy":
		ep, err := lowerTSExecutionPolicy(val)
		// Propagate strict transport policy validation failures immediately.
		if err != nil {
			return fmt.Errorf("executionPolicy: %w", err)
		}
		entry.ExecutionPolicy = ep
		return nil
	case "connection_profiles":
		profiles, err := lowerTSConnectionProfiles(val)
		// Propagate profile shape or alias conflict errors immediately.
		if err != nil {
			return fmt.Errorf("connectionProfiles: %w", err)
		}
		entry.ConnectionProfiles = profiles
		return nil
	default:
		return fmt.Errorf("unsupported property %q in versions entry", canon)
	}
}

// lowerTSExecutionPolicy lowers a static TS `executionPolicy` object (camelCase or snake_case) into configfile.ExecutionPolicy.
func lowerTSExecutionPolicy(val any) (*ExecutionPolicy, error) {
	obj, ok := val.(TSObject)
	// Require a plain static object literal for executionPolicy declarations.
	if !ok {
		return nil, errors.New("must be a static object literal")
	}
	policy := &ExecutionPolicy{}
	seenCanonical := make(map[string]string, len(obj.Fields))
	for _, field := range obj.Fields {
		canon, err := canonicalExecutionPolicyKey(field.Key)
		// Reject unknown executionPolicy properties fail-closed so typos never silently drop controls.
		if err != nil {
			return nil, err
		}
		// Reject duplicate camelCase and snake_case spellings for the same policy property.
		if prev, dup := seenCanonical[canon]; dup {
			return nil, fmt.Errorf("conflicting fields %q and %q in executionPolicy", prev, field.Key)
		}
		seenCanonical[canon] = field.Key
		// Decode and assign each policy field strictly by type and contract schema.
		if err := applyExecutionPolicyField(policy, canon, field.Value); err != nil {
			return nil, err
		}
	}
	return policy, nil
}

// canonicalExecutionPolicyKey maps admitted camelCase and snake_case executionPolicy keys onto canonical wire names.
func canonicalExecutionPolicyKey(key string) (string, error) {
	// Keep the closed set of executionPolicy options explicit while supporting ergonomic camelCase and snake_case aliases.
	switch key {
	case "public":
		return "public", nil
	case "rateLimit", "rate_limit":
		return "rate_limit", nil
	case "retry":
		return "retry", nil
	case "retryConfig", "retry_config":
		return "retry_config", nil
	case "timeoutMs", "timeout_ms":
		return "timeout_ms", nil
	case "pagination":
		return "pagination", nil
	case "baseUrl", "baseURL", "base_url":
		return "base_url", nil
	case "serverVariables", "server_variables":
		return "server_variables", nil
	case "eventExtractionPath", "event_extraction_path":
		return "event_extraction_path", nil
	case "incomingWebhookConfig", "incoming_webhook_config":
		return "incoming_webhook_config", nil
	case "afterHooks", "after_hooks":
		return "after_hooks", nil
	case "reset":
		return "reset", nil
	default:
		return "", fmt.Errorf("unsupported property %q in executionPolicy", key)
	}
}

// applyExecutionPolicyField validates and assigns one canonical executionPolicy field onto policy.
func applyExecutionPolicyField(policy *ExecutionPolicy, canon string, val any) error {
	// Dispatch strictly on the closed ExecutionPolicy schema fields.
	switch canon {
	case "public":
		b, ok := val.(bool)
		// Require a static boolean literal for Registry policy publication.
		if !ok {
			return errors.New(`field "public" must be a static boolean literal`)
		}
		policy.Public = &b
		return nil
	case "rate_limit":
		cfg, err := decodeTSStrictContract[RateLimitConfig](val, "rateLimit", nil)
		// Propagate strict v3 rate-limit contract decoding errors fail-closed.
		if err != nil {
			return err
		}
		policy.RateLimit = cfg
		return nil
	case "retry":
		cfg, err := decodeTSStrictContract[RetryConfig](val, "retry", nil)
		// Propagate strict v3 retry contract decoding errors fail-closed.
		if err != nil {
			return err
		}
		policy.Retry = cfg
		return nil
	case "retry_config":
		cfg, err := decodeTSStrictContract[RetryConfig](val, "retryConfig", nil)
		// Propagate strict v3 retryConfig contract decoding errors fail-closed.
		if err != nil {
			return err
		}
		policy.RetryConfig = cfg
		return nil
	case "timeout_ms":
		num, ok := val.(float64)
		// Require a finite whole-number millisecond timeout without fractional truncation.
		if !ok || math.IsNaN(num) || math.IsInf(num, 0) || math.Trunc(num) != num {
			return errors.New(`field "timeoutMs" must be an integer`)
		}
		ms := int(num)
		policy.TimeoutMs = &ms
		return nil
	case "pagination":
		cfg, err := decodeTSStrictContract[PaginationConfig](val, "pagination", nil)
		// Propagate strict v3 pagination contract decoding errors fail-closed.
		if err != nil {
			return err
		}
		policy.Pagination = cfg
		return nil
	case "base_url":
		s, ok := val.(string)
		// Require a static string literal for baseUrl overrides.
		if !ok {
			return errors.New(`field "baseUrl" must be a static string literal`)
		}
		policy.BaseURL = &s
		return nil
	case "server_variables":
		vars, err := parseStaticStringMap(val, "serverVariables")
		// Preserve user-defined OpenAPI server variable names verbatim while requiring string values.
		if err != nil {
			return err
		}
		policy.ServerVariables = vars
		return nil
	case "event_extraction_path":
		s, ok := val.(string)
		// Require a static string literal for eventExtractionPath.
		if !ok {
			return errors.New(`field "eventExtractionPath" must be a static string literal`)
		}
		policy.EventExtractionPath = &s
		return nil
	case "incoming_webhook_config":
		wh, err := lowerTSWebhookVerify(val)
		// Propagate webhook verification, signaturePolicy, or lifecycle errors fail-closed.
		if err != nil {
			return fmt.Errorf("incomingWebhookConfig: %w", err)
		}
		policy.IncomingWebhookConfig = wh
		return nil
	case "after_hooks":
		hooks, err := lowerTSAfterHooks(val)
		// Propagate hook structure errors fail-closed before shared workspace hook validation.
		if err != nil {
			return fmt.Errorf("afterHooks: %w", err)
		}
		policy.AfterHooks = hooks
		return nil
	case "reset":
		b, ok := val.(bool)
		// Require an explicit static boolean literal for reset exclusivity.
		if !ok {
			return errors.New(`field "reset" must be a static boolean literal`)
		}
		policy.Reset = b
		return nil
	default:
		return fmt.Errorf("unsupported property %q in executionPolicy", canon)
	}
}

// lowerTSWebhookVerify lowers a static TS `incomingWebhookConfig` object into WebhookVerify.
func lowerTSWebhookVerify(val any) (*WebhookVerify, error) {
	obj, ok := val.(TSObject)
	// Require a plain static object literal for incomingWebhookConfig.
	if !ok {
		return nil, errors.New("must be a static object literal")
	}
	wh := &WebhookVerify{}
	seenCanonical := make(map[string]string, len(obj.Fields))
	for _, field := range obj.Fields {
		canon, err := canonicalWebhookVerifyKey(field.Key)
		// Reject unknown incomingWebhookConfig fields fail-closed.
		if err != nil {
			return nil, err
		}
		// Reject conflicting camelCase and snake_case spellings on the same webhook config object.
		if prev, dup := seenCanonical[canon]; dup {
			return nil, fmt.Errorf("conflicting fields %q and %q", prev, field.Key)
		}
		seenCanonical[canon] = field.Key
		// Assign each validated webhook verification field onto wh.
		if err := applyWebhookVerifyField(wh, canon, field.Value); err != nil {
			return nil, err
		}
	}
	return wh, nil
}

// canonicalWebhookVerifyKey maps admitted incomingWebhookConfig property names onto canonical snake_case keys.
func canonicalWebhookVerifyKey(key string) (string, error) {
	// Support both camelCase TypeScript authoring and snake_case wire keys strictly inside the closed WebhookVerify schema.
	switch key {
	case "authType", "auth_type":
		return "auth_type", nil
	case "authLocation", "auth_location":
		return "auth_location", nil
	case "authKeyName", "auth_key_name":
		return "auth_key_name", nil
	case "signatureHeader", "signature_header":
		return "signature_header", nil
	case "verificationHeaders", "verification_headers":
		return "verification_headers", nil
	case "signaturePolicy", "signature_policy":
		return "signature_policy", nil
	case "lifecycle":
		return "lifecycle", nil
	default:
		return "", fmt.Errorf("unsupported property %q", key)
	}
}

// applyWebhookVerifyField validates and assigns one canonical WebhookVerify field onto wh.
func applyWebhookVerifyField(wh *WebhookVerify, canon string, val any) error {
	// Dispatch strictly across the closed WebhookVerify fields.
	switch canon {
	case "auth_type":
		s, ok := val.(string)
		// Require a static string literal for webhook authType.
		if !ok {
			return errors.New(`field "authType" must be a static string literal`)
		}
		wh.AuthType = s
		return nil
	case "auth_location":
		s, ok := val.(string)
		// Require a static string literal for webhook authLocation.
		if !ok {
			return errors.New(`field "authLocation" must be a static string literal`)
		}
		wh.AuthLocation = s
		return nil
	case "auth_key_name":
		s, ok := val.(string)
		// Require a static string literal for webhook authKeyName.
		if !ok {
			return errors.New(`field "authKeyName" must be a static string literal`)
		}
		wh.AuthKeyName = s
		return nil
	case "signature_header":
		s, ok := val.(string)
		// Require a static string literal for webhook signatureHeader.
		if !ok {
			return errors.New(`field "signatureHeader" must be a static string literal`)
		}
		wh.SignatureHeader = s
		return nil
	case "verification_headers":
		headers, err := parseStaticStringSlice(val, "verificationHeaders")
		// Require an array of static header name strings.
		if err != nil {
			return err
		}
		wh.VerificationHeaders = headers
		return nil
	case "signature_policy":
		cfg, err := decodeTSStrictContract[signaturepolicy.Config](val, "signaturePolicy", nil)
		// Propagate strict signaturepolicy decoding errors fail-closed.
		if err != nil {
			return err
		}
		wh.SignaturePolicy = cfg
		return nil
	case "lifecycle":
		// Preserve user-defined state_paths map keys verbatim while normalizing lifecycle schema keys to snake_case.
		cfg, err := decodeTSStrictContract[webhooklifecycle.Config](val, "lifecycle", map[string]bool{"state_paths": true})
		// Propagate strict webhooklifecycle decoding errors fail-closed.
		if err != nil {
			return err
		}
		wh.Lifecycle = cfg
		return nil
	default:
		return fmt.Errorf("unsupported property %q", canon)
	}
}

// lowerTSAfterHooks lowers a static TS `afterHooks` array into []AfterHookPolicy.
func lowerTSAfterHooks(val any) ([]AfterHookPolicy, error) {
	items, ok := val.([]any)
	// Require a static array of afterHook objects.
	if !ok {
		return nil, errors.New("must be a static array of hook objects")
	}
	hooks := make([]AfterHookPolicy, 0, len(items))
	for i, item := range items {
		obj, isObj := item.(TSObject)
		// Reject non-object elements inside afterHooks fail-closed.
		if !isObj {
			return nil, fmt.Errorf("[%d] must be a static object literal", i)
		}
		hook, err := lowerOneTSAfterHook(obj)
		// Surface the exact failing slot index on invalid hook entries.
		if err != nil {
			return nil, fmt.Errorf("[%d]: %w", i, err)
		}
		hooks = append(hooks, hook)
	}
	return hooks, nil
}

// lowerOneTSAfterHook lowers one static AfterHookPolicy object accepting both camelCase and snake_case keys.
func lowerOneTSAfterHook(obj TSObject) (AfterHookPolicy, error) {
	var hook AfterHookPolicy
	seenCanonical := make(map[string]string, len(obj.Fields))
	for _, field := range obj.Fields {
		canon, err := canonicalAfterHookKey(field.Key)
		// Reject unknown hook properties fail-closed.
		if err != nil {
			return AfterHookPolicy{}, err
		}
		// Reject conflicting camelCase and snake_case spellings on the same hook entry.
		if prev, dup := seenCanonical[canon]; dup {
			return AfterHookPolicy{}, fmt.Errorf("conflicting fields %q and %q", prev, field.Key)
		}
		seenCanonical[canon] = field.Key
		// Assign each validated hook property onto hook.
		if err := applyAfterHookField(&hook, canon, field.Value); err != nil {
			return AfterHookPolicy{}, err
		}
	}
	return hook, nil
}

// canonicalAfterHookKey maps admitted AfterHookPolicy field spellings onto canonical snake_case names.
func canonicalAfterHookKey(key string) (string, error) {
	// Admit strictly the closed AfterHookPolicy schema fields.
	switch key {
	case "kind":
		return "kind", nil
	case "mcpOnly", "mcp_only":
		return "mcp_only", nil
	case "fields":
		return "fields", nil
	case "service":
		return "service", nil
	case "onFailure", "on_failure":
		return "on_failure", nil
	default:
		return "", fmt.Errorf("unsupported property %q", key)
	}
}

// applyAfterHookField validates and assigns one canonical AfterHookPolicy field onto hook.
func applyAfterHookField(hook *AfterHookPolicy, canon string, val any) error {
	// Dispatch strictly across the closed AfterHookPolicy fields.
	switch canon {
	case "kind":
		s, ok := val.(string)
		// Require a static string literal for hook kind.
		if !ok {
			return errors.New(`field "kind" must be a static string literal`)
		}
		hook.Kind = s
		return nil
	case "mcp_only":
		b, ok := val.(bool)
		// Require a static boolean literal for mcpOnly.
		if !ok {
			return errors.New(`field "mcpOnly" must be a static boolean literal`)
		}
		hook.MCPOnly = &b
		return nil
	case "fields":
		fields, err := parseUsePiiFieldsMap(val)
		// Preserve JSONPath selector keys verbatim while enforcing boolean values.
		if err != nil {
			return fmt.Errorf(`field "fields" must be a static boolean map: %w`, err)
		}
		hook.Fields = fields
		return nil
	case "service":
		s, ok := val.(string)
		// Require a static string literal for custom Engine service references.
		if !ok {
			return errors.New(`field "service" must be a static string literal`)
		}
		hook.Service = s
		return nil
	case "on_failure":
		s, ok := val.(string)
		// Require a static string literal for onFailure policy.
		if !ok {
			return errors.New(`field "onFailure" must be a static string literal`)
		}
		hook.OnFailure = s
		return nil
	default:
		return fmt.Errorf("unsupported property %q", canon)
	}
}

// lowerTSConnectionProfiles lowers a static TS `connectionProfiles` array into raw Engine pass-through maps,
// normalizing known camelCase keys to snake_case while preserving unknown keys and user-defined maps intact.
func lowerTSConnectionProfiles(val any) ([]map[string]interface{}, error) {
	items, ok := val.([]any)
	// Require a static array literal for connectionProfiles.
	if !ok {
		return nil, errors.New("must be a static array of connection profile objects")
	}
	out := make([]map[string]interface{}, 0, len(items))
	for i, item := range items {
		obj, isObj := item.(TSObject)
		// Each connection profile entry must be a static object literal.
		if !isObj {
			return nil, fmt.Errorf("[%d] must be a static object literal", i)
		}
		entry, err := lowerTSConnectionProfileEntry(obj)
		// Surface conflicting alias spellings or malformed nested profile shapes with slot index.
		if err != nil {
			return nil, fmt.Errorf("[%d]: %w", i, err)
		}
		out = append(out, entry)
	}
	return out, nil
}

// lowerTSConnectionProfileEntry normalizes outer connection profile alias keys while preserving unknown pass-through fields.
func lowerTSConnectionProfileEntry(obj TSObject) (map[string]interface{}, error) {
	outerAliases := map[string]string{
		"authType":  "auth_type",
		"authName":  "auth_name",
		"profileId": "profile_id",
	}
	out := make(map[string]interface{}, len(obj.Fields))
	seenRaw := make(map[string]string, len(obj.Fields))
	for _, field := range obj.Fields {
		wireKey := field.Key
		// Map documented camelCase outer selector keys onto Engine's snake_case wire keys.
		if mapped, ok := outerAliases[field.Key]; ok {
			wireKey = mapped
		}
		// Reject conflicting camelCase and snake_case spellings on the same entry.
		if prev, dup := seenRaw[wireKey]; dup {
			return nil, fmt.Errorf("conflicting fields %q and %q", prev, field.Key)
		}
		seenRaw[wireKey] = field.Key
		// Normalize known connectionprofile.Profile keys inside nested `profile` objects while preserving metadata maps.
		if wireKey == "profile" {
			profileObj, isObj := field.Value.(TSObject)
			// Nested `profile` must be a static object when present and non-nil.
			if field.Value != nil && !isObj {
				return nil, errors.New(`field "profile" must be a static object literal`)
			}
			// Preserve explicit nil profile entries cleanly without panicking.
			if !isObj {
				out[wireKey] = nil
				continue
			}
			converted, err := lowerTSConnectionProfileBody(profileObj)
			// Propagate nested alias conflict errors fail-closed.
			if err != nil {
				return nil, fmt.Errorf("profile: %w", err)
			}
			out[wireKey] = converted
			continue
		}
		out[wireKey] = tsValueToPlain(field.Value)
	}
	return out, nil
}

// lowerTSConnectionProfileBody normalizes known connectionprofile.Profile camelCase fields while keeping metadata keys and unknown fields intact.
func lowerTSConnectionProfileBody(obj TSObject) (map[string]interface{}, error) {
	knownAliases := map[string]string{
		"authType":          "auth_type",
		"authName":          "auth_name",
		"oauth2Flow":        "oauth2_flow",
		"resourceDiscovery": "resource_discovery",
		"resourceInput":     "resource_input",
	}
	out := make(map[string]interface{}, len(obj.Fields))
	seenRaw := make(map[string]string, len(obj.Fields))
	for _, field := range obj.Fields {
		wireKey := field.Key
		// Normalize documented camelCase profile fields onto Engine's snake_case contract.
		if mapped, ok := knownAliases[field.Key]; ok {
			wireKey = mapped
		}
		// Reject conflicting camelCase and snake_case spellings on the same profile body.
		if prev, dup := seenRaw[wireKey]; dup {
			return nil, fmt.Errorf("conflicting fields %q and %q", prev, field.Key)
		}
		seenRaw[wireKey] = field.Key
		// Recursively normalize structured sub-contracts while keeping user-defined metadata keys verbatim.
		switch wireKey {
		case "resource_discovery", "resource_input", "bindings":
			converted, err := normalizeTSValueToSnake(field.Value, nil)
			// Propagate nested alias conflict errors fail-closed.
			if err != nil {
				return nil, fmt.Errorf("%s: %w", field.Key, err)
			}
			out[wireKey] = converted
		default:
			out[wireKey] = tsValueToPlain(field.Value)
		}
	}
	return out, nil
}

// lowerTSDeprecations lowers a static TS `deprecations` array into []WorkspaceDeprecationDirective.
func lowerTSDeprecations(val any) ([]WorkspaceDeprecationDirective, error) {
	items, ok := val.([]any)
	// Require a static array literal for deprecation directives.
	if !ok {
		return nil, errors.New(`option "deprecations" must be a static array of deprecation objects`)
	}
	out := make([]WorkspaceDeprecationDirective, 0, len(items))
	for i, item := range items {
		obj, isObj := item.(TSObject)
		// Reject non-object elements inside deprecations fail-closed.
		if !isObj {
			return nil, fmt.Errorf("deprecations[%d] must be a static object literal", i)
		}
		directive, err := lowerOneTSDeprecation(obj)
		// Surface the exact failing slot index on invalid deprecation entries.
		if err != nil {
			return nil, fmt.Errorf("deprecations[%d]: %w", i, err)
		}
		out = append(out, directive)
	}
	return out, nil
}

// lowerOneTSDeprecation lowers one `{ version?, deletionDate?|effectiveAt?, reason?, replacement?, serviceId? }` object.
func lowerOneTSDeprecation(obj TSObject) (WorkspaceDeprecationDirective, error) {
	var dep WorkspaceDeprecationDirective
	seenCanonical := make(map[string]string, len(obj.Fields))
	for _, field := range obj.Fields {
		canon, err := canonicalDeprecationKey(field.Key)
		// Reject unknown deprecation fields fail-closed.
		if err != nil {
			return WorkspaceDeprecationDirective{}, err
		}
		// Reject conflicting camelCase/snake_case/alias fields on the same deprecation object.
		if prev, dup := seenCanonical[canon]; dup {
			return WorkspaceDeprecationDirective{}, fmt.Errorf("conflicting fields %q and %q", prev, field.Key)
		}
		seenCanonical[canon] = field.Key
		// Assign each validated deprecation string field onto dep.
		if err := applyDeprecationField(&dep, canon, field.Value); err != nil {
			return WorkspaceDeprecationDirective{}, err
		}
	}
	return dep, nil
}

// canonicalDeprecationKey maps admitted deprecation field names onto canonical internal keys.
func canonicalDeprecationKey(key string) (string, error) {
	// Admit both deletionDate (TypeScript primary) and effectiveAt/effective_at (wire alias) for scheduling.
	switch key {
	case "serviceId", "service_id":
		return "service_id", nil
	case "version":
		return "version", nil
	case "deletionDate", "deletion_date", "effectiveAt", "effective_at":
		return "effective_at", nil
	case "reason":
		return "reason", nil
	case "replacement":
		return "replacement", nil
	default:
		return "", fmt.Errorf("unsupported property %q in deprecation entry", key)
	}
}

// applyDeprecationField validates and assigns one canonical deprecation field onto dep.
func applyDeprecationField(dep *WorkspaceDeprecationDirective, canon string, val any) error {
	str, ok := val.(string)
	// Every deprecation field is a static string literal.
	if !ok {
		return fmt.Errorf("field %q must be a static string literal", canon)
	}
	trimmed := strings.TrimSpace(str)
	// Dispatch strictly across the closed deprecation fields.
	switch canon {
	case "service_id":
		// Reject whitespace or control characters in explicit deprecation serviceId overrides.
		if trimmed != "" && !isValidOpaqueServiceID(str) {
			return errors.New(`field "serviceId" must not contain whitespace or control characters`)
		}
		dep.ServiceID = trimmed
		return nil
	case "version":
		// Reject invalid version labels when a version-scoped deprecation is declared.
		if trimmed != "" && !isValidServiceVersion(str) {
			return fmt.Errorf("invalid deprecation version %q", str)
		}
		dep.Version = trimmed
		return nil
	case "effective_at":
		dep.EffectiveAt = trimmed
		return nil
	case "reason":
		dep.Reason = str
		return nil
	case "replacement":
		dep.Replacement = trimmed
		return nil
	default:
		return fmt.Errorf("unsupported property %q in deprecation entry", canon)
	}
}

// decodeTSStrictContract normalizes a static TSObject to snake_case JSON and decodes it through T's strict UnmarshalJSON.
func decodeTSStrictContract[T any](val any, label string, preserveMapKeys map[string]bool) (*T, error) {
	obj, ok := val.(TSObject)
	// Every nested policy contract (rateLimit, retry, pagination, signaturePolicy, lifecycle) must be an object literal.
	if !ok {
		return nil, fmt.Errorf("field %q must be a static object literal", label)
	}
	normalized, err := normalizeTSValueToSnake(obj, preserveMapKeys)
	// Reject conflicting camelCase and snake_case sibling keys before strict JSON decoding.
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	raw, err := json.Marshal(normalized)
	// Propagate JSON marshaling errors before decoding.
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", label, err)
	}
	var out T
	// Strict UnmarshalJSON on each v3/v1 contract rejects unknown or legacy fields fail-closed.
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	return &out, nil
}

// normalizeTSValueToSnake recursively converts TSObject keys from camelCase to snake_case while keeping keys inside
// preserveMapKeys verbatim and rejecting conflicting alias keys on the same object.
func normalizeTSValueToSnake(val any, preserveMapKeys map[string]bool) (any, error) {
	// Recurse only into composite TS objects and arrays; scalar literals pass through unchanged.
	switch typed := val.(type) {
	case TSObject:
		out := make(map[string]any, len(typed.Fields))
		seenRaw := make(map[string]string, len(typed.Fields))
		for _, field := range typed.Fields {
			snakeKey := camelToSnakeKey(field.Key)
			// Fail closed when both camelCase and snake_case forms of the same key appear on one object.
			if prev, dup := seenRaw[snakeKey]; dup {
				return nil, fmt.Errorf("conflicting fields %q and %q", prev, field.Key)
			}
			seenRaw[snakeKey] = field.Key
			// Preserve map keys verbatim for user-defined maps such as lifecycle extract.state_paths.
			if preserveMapKeys[snakeKey] {
				out[snakeKey] = tsValueToPlain(field.Value)
				continue
			}
			child, err := normalizeTSValueToSnake(field.Value, preserveMapKeys)
			// Propagate nested normalization conflicts immediately.
			if err != nil {
				return nil, fmt.Errorf("%s.%w", field.Key, err)
			}
			out[snakeKey] = child
		}
		return out, nil
	case []any:
		out := make([]any, 0, len(typed))
		for i, item := range typed {
			child, err := normalizeTSValueToSnake(item, preserveMapKeys)
			// Propagate nested array element normalization conflicts with index context.
			if err != nil {
				return nil, fmt.Errorf("[%d].%w", i, err)
			}
			out = append(out, child)
		}
		return out, nil
	default:
		return val, nil
	}
}

// tsValueToPlain recursively converts TSObject nodes into plain Go map[string]interface{} values without altering keys.
func tsValueToPlain(val any) any {
	// Convert composite TS AST nodes into standard encoding/json-compatible Go containers.
	switch typed := val.(type) {
	case TSObject:
		out := make(map[string]interface{}, len(typed.Fields))
		for _, field := range typed.Fields {
			out[field.Key] = tsValueToPlain(field.Value)
		}
		return out
	case []any:
		out := make([]interface{}, 0, len(typed))
		for _, item := range typed {
			out = append(out, tsValueToPlain(item))
		}
		return out
	default:
		return val
	}
}

// camelToSnakeKey converts camelCase and acronym-bearing identifiers (such as baseURL, operationID, graphQL) to snake_case.
func camelToSnakeKey(key string) string {
	// Preserve canonical GraphQL contract key rather than splitting into graph_ql.
	if key == "graphQL" {
		return "graphql"
	}
	runes := []rune(key)
	var b strings.Builder
	b.Grow(len(key) + 4)
	for i, r := range runes {
		// Insert '_' before uppercase transitions while keeping consecutive acronym letters grouped cleanly.
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				prev := runes[i-1]
				prevLowerOrDigit := (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9')
				prevUpper := prev >= 'A' && prev <= 'Z'
				nextLower := i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z'
				// Emit separator when transitioning from lower/digit to upper or at the end of an acronym before a lowercase word.
				if prev != '_' && (prevLowerOrDigit || (prevUpper && nextLower)) {
					b.WriteByte('_')
				}
			}
			b.WriteRune(r + ('a' - 'A'))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// parseStaticStringMap converts a static TSObject into map[string]string, preserving keys verbatim and rejecting non-string values.
func parseStaticStringMap(val any, label string) (map[string]string, error) {
	obj, ok := val.(TSObject)
	// Require a plain object literal mapping string keys to string values.
	if !ok {
		return nil, fmt.Errorf("field %q must be a static string map", label)
	}
	out := make(map[string]string, len(obj.Fields))
	for _, field := range obj.Fields {
		str, isStr := field.Value.(string)
		// Reject numeric, boolean, or nested values inside string-only maps.
		if !isStr {
			return nil, fmt.Errorf("%s[%q] must be a static string literal", label, field.Key)
		}
		out[field.Key] = str
	}
	return out, nil
}

// parseStaticStringSlice converts a static []any into []string, rejecting non-array or non-string elements.
func parseStaticStringSlice(val any, label string) ([]string, error) {
	items, ok := val.([]any)
	// Require a static array literal of strings.
	if !ok {
		return nil, fmt.Errorf("field %q must be a static string array", label)
	}
	out := make([]string, 0, len(items))
	for i, item := range items {
		str, isStr := item.(string)
		// Reject non-string elements inside string-only arrays.
		if !isStr {
			return nil, fmt.Errorf("%s[%d] must be a static string literal", label, i)
		}
		out = append(out, str)
	}
	return out, nil
}
