package cmd

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/Usefused/cli/internal/pagination"
	"github.com/Usefused/cli/internal/ratelimitpolicy"
	"github.com/Usefused/cli/internal/retrypolicy"
)

// tryRenderRateLimitBuilder formats a canonical v3 RateLimitConfig as idiomatic rateLimit.*(...) calls when lossless.
func tryRenderRateLimitBuilder(cfg *configfile.RateLimitConfig, indent int) (string, bool) {
	// Only canonical v3 configs with at least one policy can render through rateLimit.* builders.
	if cfg == nil || cfg.Version != ratelimitpolicy.Version || len(cfg.Policies) == 0 {
		return "", false
	}
	hasBundle := cfg.Cooldown != nil || cfg.RetryAfter != nil
	itemIndent := indent
	if hasBundle {
		itemIndent = indent + 2
	} else if len(cfg.Policies) > 1 {
		itemIndent = indent + 1
	}

	renderedPolicies := make([]string, 0, len(cfg.Policies))
	for _, pol := range cfg.Policies {
		expr, ok := tryRenderSingleRateLimitPolicy(pol, len(cfg.Policies) == 1, itemIndent)
		// Fall back to raw JSON contract rendering if any policy cannot be expressed losslessly.
		if !ok {
			return "", false
		}
		renderedPolicies = append(renderedPolicies, expr)
	}

	// Render rateLimit.policy({ policies, cooldown?, retryAfter? }) when top-level cooldown or retryAfter is present.
	if hasBundle {
		var fields []tsPropEntry
		fields = append(fields, tsPropEntry{key: "policies", val: formatTSCallArray(renderedPolicies, indent+1)})
		if cfg.Cooldown != nil {
			cdExpr, ok := tryRenderRateLimitCooldown(cfg.Cooldown, indent+2)
			if !ok {
				return "", false
			}
			fields = append(fields, tsPropEntry{key: "cooldown", val: cdExpr})
		}
		if cfg.RetryAfter != nil {
			raFields := []tsPropEntry{}
			if !cfg.RetryAfter.Enabled {
				raFields = append(raFields, tsPropEntry{key: "enabled", val: "false"})
			}
			if cfg.RetryAfter.MaxDelayMs <= 0 {
				return "", false
			}
			raFields = append(raFields, tsPropEntry{key: "maxDelay", val: strconv.Quote(configfile.FormatCompactDurationToken(cfg.RetryAfter.MaxDelayMs))})
			fields = append(fields, tsPropEntry{key: "retryAfter", val: formatTSPropBlock(raFields, indent+1)})
		}
		return fmt.Sprintf("rateLimit.policy(%s)", formatTSPropBlock(fields, indent)), true
	}

	// Single policy without cooldown renders directly as `rateLimit.<algo>(...)`.
	if len(renderedPolicies) == 1 {
		return renderedPolicies[0], true
	}
	return formatTSCallArray(renderedPolicies, indent), true
}

// tryRenderSingleRateLimitPolicy formats one ratelimitpolicy.Policy as `rateLimit.<algo>({ ... })` when lossless.
func tryRenderSingleRateLimitPolicy(pol ratelimitpolicy.Policy, singlePolicy bool, indent int) (string, bool) {
	if len(pol.Identity.Inputs) == 0 {
		return "", false
	}
	// Verify positive cost invariant before rendering through builders.
	hasPositiveCost := pol.Cost.Default > 0
	for _, r := range pol.Cost.Rules {
		if r.Cost > 0 {
			hasPositiveCost = true
			break
		}
	}
	if !hasPositiveCost {
		return "", false
	}

	var (
		method      string
		autoName    string
		algoFields  []tsPropEntry
	)
	switch pol.Algorithm {
	case "fixed_window":
		if pol.FixedWindow == nil || pol.FixedWindow.Limit <= 0 || pol.FixedWindow.DurationMs <= 0 {
			return "", false
		}
		method = "fixedWindow"
		autoName = "fixed_window_" + configfile.FormatCompactDurationToken(pol.FixedWindow.DurationMs)
		algoFields = []tsPropEntry{
			{key: "limit", val: strconv.FormatInt(pol.FixedWindow.Limit, 10)},
			{key: "window", val: strconv.Quote(configfile.FormatCompactDurationToken(pol.FixedWindow.DurationMs))},
		}
	case "rolling_window":
		if pol.RollingWindow == nil || pol.RollingWindow.Limit <= 0 || pol.RollingWindow.DurationMs <= 0 {
			return "", false
		}
		method = "rollingWindow"
		autoName = "rolling_window_" + configfile.FormatCompactDurationToken(pol.RollingWindow.DurationMs)
		algoFields = []tsPropEntry{
			{key: "limit", val: strconv.FormatInt(pol.RollingWindow.Limit, 10)},
			{key: "window", val: strconv.Quote(configfile.FormatCompactDurationToken(pol.RollingWindow.DurationMs))},
		}
	case "token_bucket":
		if pol.TokenBucket == nil || pol.TokenBucket.Capacity <= 0 || pol.TokenBucket.RefillUnits <= 0 || pol.TokenBucket.RefillIntervalMs <= 0 {
			return "", false
		}
		method = "tokenBucket"
		autoName = "token_bucket_" + configfile.FormatCompactDurationToken(pol.TokenBucket.RefillIntervalMs)
		algoFields = []tsPropEntry{
			{key: "capacity", val: strconv.FormatInt(pol.TokenBucket.Capacity, 10)},
			{key: "refill", val: strconv.FormatInt(pol.TokenBucket.RefillUnits, 10)},
			{key: "interval", val: strconv.Quote(configfile.FormatCompactDurationToken(pol.TokenBucket.RefillIntervalMs))},
		}
	case "concurrency":
		if pol.Concurrency == nil || pol.Concurrency.Limit <= 0 {
			return "", false
		}
		method = "concurrency"
		autoName = "concurrency"
		algoFields = []tsPropEntry{
			{key: "limit", val: strconv.FormatInt(pol.Concurrency.Limit, 10)},
		}
	default:
		return "", false
	}

	var fields []tsPropEntry
	// Preserve explicit policy names whenever they differ from the single-policy auto-derived name.
	if !singlePolicy || pol.Name != autoName {
		if pol.Name == "" {
			return "", false
		}
		fields = append(fields, tsPropEntry{key: "name", val: strconv.Quote(pol.Name)})
	}
	fields = append(fields, algoFields...)
	// Emit mode only when non-default (`observe`).
	if pol.Mode == "observe" {
		fields = append(fields, tsPropEntry{key: "mode", val: strconv.Quote("observe")})
	} else if pol.Mode != "enforce" {
		return "", false
	}
	// Emit unit only when non-default (anything other than `requests`).
	if pol.Unit != "requests" {
		switch pol.Unit {
		case "points", "complexity", "quota_units":
			fields = append(fields, tsPropEntry{key: "unit", val: strconv.Quote(string(pol.Unit))})
		default:
			return "", false
		}
	}
	// Emit `per` unless it matches the default single `"connection"` identity.
	if !isDefaultConnectionIdentity(pol.Identity.Inputs) {
		perExpr, ok := tryRenderRateLimitIdentity(pol.Identity.Inputs, indent+1)
		if !ok {
			return "", false
		}
		fields = append(fields, tsPropEntry{key: "per", val: perExpr})
	}
	// Emit `cost` unless it matches the default `{ default: 1, rules: [] }`.
	if pol.Cost.Default != 1 || len(pol.Cost.Rules) > 0 {
		if len(pol.Cost.Rules) == 0 && pol.Cost.Default > 0 {
			fields = append(fields, tsPropEntry{key: "cost", val: strconv.FormatInt(pol.Cost.Default, 10)})
		} else {
			costExpr, err := renderJSONContractValue(pol.Cost, indent+1)
			if err != nil {
				return "", false
			}
			fields = append(fields, tsPropEntry{key: "cost", val: costExpr})
		}
	}
	// Emit responseSignals verbatim when configured.
	if pol.ResponseSignals != nil {
		sigExpr, err := renderJSONContractValue(pol.ResponseSignals, indent+1)
		if err != nil {
			return "", false
		}
		fields = append(fields, tsPropEntry{key: "responseSignals", val: sigExpr})
	}
	return fmt.Sprintf("rateLimit.%s(%s)", method, formatTSPropBlock(fields, indent)), true
}

// isDefaultConnectionIdentity reports whether inputs equals the default `[{ kind: "connection" }]`.
func isDefaultConnectionIdentity(inputs []ratelimitpolicy.IdentityInput) bool {
	return len(inputs) == 1 && inputs[0].Kind == "connection" && inputs[0].Binding == "" && inputs[0].Name == ""
}

// tryRenderRateLimitIdentity renders identity inputs using concise string shorthand where possible.
func tryRenderRateLimitIdentity(inputs []ratelimitpolicy.IdentityInput, indent int) (string, bool) {
	rendered := make([]string, 0, len(inputs))
	for _, inp := range inputs {
		switch inp.Kind {
		case "account", "service_version", "connection":
			if inp.Binding != "" || inp.Name != "" {
				return "", false
			}
			rendered = append(rendered, strconv.Quote(string(inp.Kind)))
		case "project", "tenant", "resource", "ip_class":
			if inp.Binding == "" || inp.Name != "" {
				return "", false
			}
			rendered = append(rendered, fmt.Sprintf("{ kind: %s, binding: %s }", strconv.Quote(string(inp.Kind)), strconv.Quote(inp.Binding)))
		case "named_shared_credential_family":
			if inp.Name == "" || inp.Binding != "" {
				return "", false
			}
			rendered = append(rendered, fmt.Sprintf("{ kind: %s, name: %s }", strconv.Quote(string(inp.Kind)), strconv.Quote(inp.Name)))
		default:
			return "", false
		}
	}
	if len(rendered) == 1 {
		return rendered[0], true
	}
	return "[" + strings.Join(rendered, ", ") + "]", true
}

// tryRenderRateLimitCooldown renders a ratelimitpolicy.Cooldown into `{ on: [...], headers: [...] }`.
func tryRenderRateLimitCooldown(cd *ratelimitpolicy.Cooldown, indent int) (string, bool) {
	if cd == nil || len(cd.Statuses) == 0 || len(cd.Headers) == 0 {
		return "", false
	}
	statusTokens := make([]string, 0, len(cd.Statuses))
	for _, s := range cd.Statuses {
		if s.Min < 100 || s.Max > 599 || s.Min > s.Max {
			return "", false
		}
		statusTokens = append(statusTokens, formatTSStatusRangeToken(s.Min, s.Max))
	}
	headerExprs := make([]string, 0, len(cd.Headers))
	for _, h := range cd.Headers {
		if h.Name == "" || h.MaxDelayMs <= 0 || len(h.Formats) == 0 {
			return "", false
		}
		hf := []tsPropEntry{{key: "name", val: strconv.Quote(h.Name)}}
		if !isDefaultResetFormats(h.Formats) {
			fmts := make([]string, len(h.Formats))
			for i, f := range h.Formats {
				fmts[i] = strconv.Quote(string(f))
			}
			hf = append(hf, tsPropEntry{key: "formats", val: "[" + strings.Join(fmts, ", ") + "]"})
		}
		hf = append(hf, tsPropEntry{key: "maxDelay", val: strconv.Quote(configfile.FormatCompactDurationToken(h.MaxDelayMs))})
		headerExprs = append(headerExprs, formatTSPropBlock(hf, indent+1))
	}
	fields := []tsPropEntry{
		{key: "on", val: "[" + strings.Join(statusTokens, ", ") + "]"},
		{key: "headers", val: formatTSCallArray(headerExprs, indent)},
	}
	return formatTSPropBlock(fields, indent-1), true
}

// isDefaultResetFormats reports whether formats equals the default `["delta_seconds", "http_date"]`.
func isDefaultResetFormats(formats []ratelimitpolicy.ResetFormat) bool {
	return len(formats) == 2 && formats[0] == "delta_seconds" && formats[1] == "http_date"
}

// --- Retry builder reverse renderer ---

// tryRenderRetryBuilder formats a canonical v3 RetryConfig as `retry.on(...)` / `retry.onError(...)` calls when lossless.
func tryRenderRetryBuilder(cfg *configfile.RetryConfig, indent int) (string, bool) {
	if cfg == nil || cfg.Version != retrypolicy.Version || len(cfg.Rules) == 0 {
		return "", false
	}
	itemIndent := indent
	if len(cfg.Rules) > 1 {
		itemIndent = indent + 1
	}
	rendered := make([]string, 0, len(cfg.Rules))
	for _, rule := range cfg.Rules {
		expr, ok := tryRenderSingleRetryRule(rule, itemIndent)
		if !ok {
			return "", false
		}
		rendered = append(rendered, expr)
	}
	if len(rendered) == 1 {
		return rendered[0], true
	}
	return formatTSCallArray(rendered, indent), true
}

// tryRenderSingleRetryRule renders one retrypolicy.Rule as `retry.on([...], { ... })` or `retry.onError([...], { ... })`.
func tryRenderSingleRetryRule(rule retrypolicy.Rule, indent int) (string, bool) {
	hasStatuses := len(rule.Predicates.Statuses) > 0
	hasErrors := len(rule.Predicates.Errors) > 0
	// Exactly one of statuses or errors must be present for canonical v3 retry builders.
	if hasStatuses == hasErrors {
		return "", false
	}
	if rule.Action.MaxAttempts < 2 || rule.Action.MaxAttempts > 16 || rule.Action.MaxElapsedMs < 1 || rule.Action.MaxElapsedMs > 86_400_000 {
		return "", false
	}
	bo := rule.Action.Backoff
	if (bo.Strategy != "exponential" && bo.Strategy != "fixed") || bo.BaseDelayMs < 0 || bo.MaxDelayMs < bo.BaseDelayMs || bo.MaxDelayMs > 86_400_000 || bo.JitterMs < 0 || bo.JitterMs > bo.MaxDelayMs {
		return "", false
	}
	if rule.Predicates.BodyReplayability != "any" && rule.Predicates.BodyReplayability != "replayable" {
		return "", false
	}
	if rule.Predicates.IdempotencyKey.Requirement != "any" && rule.Predicates.IdempotencyKey.Requirement != "absent" && rule.Predicates.IdempotencyKey.Requirement != "required" {
		return "", false
	}
	// Only render through retry builders when the rule satisfies Engine's write-safety invariant so round-trip parsing stays valid.
	if !isRenderableSafeRetryPredicates(rule.Predicates) {
		return "", false
	}

	var method, firstArg string
	if hasStatuses {
		method = "on"
		tokens := make([]string, 0, len(rule.Predicates.Statuses))
		for _, s := range rule.Predicates.Statuses {
			if s.Min < 100 || s.Max > 599 || s.Min > s.Max {
				return "", false
			}
			tokens = append(tokens, formatTSStatusRangeToken(s.Min, s.Max))
		}
		firstArg = "[" + strings.Join(tokens, ", ") + "]"
	} else {
		method = "onError"
		tokens := make([]string, 0, len(rule.Predicates.Errors))
		for _, e := range rule.Predicates.Errors {
			tokens = append(tokens, strconv.Quote(string(e)))
		}
		firstArg = "[" + strings.Join(tokens, ", ") + "]"
	}

	var fields []tsPropEntry
	if len(rule.Predicates.Methods) > 0 {
		fields = append(fields, tsPropEntry{key: "methods", val: formatTSStringArray(rule.Predicates.Methods)})
	}
	if len(rule.Predicates.OperationKinds) > 0 {
		kinds := make([]string, len(rule.Predicates.OperationKinds))
		for i, k := range rule.Predicates.OperationKinds {
			kinds[i] = string(k)
		}
		fields = append(fields, tsPropEntry{key: "operationKinds", val: formatTSStringArray(kinds)})
	}
	// Emit concise idempotencyHeader when required, or explicit idempotencyKey when absent.
	switch rule.Predicates.IdempotencyKey.Requirement {
	case "required":
		if rule.Predicates.IdempotencyKey.Header == "" {
			return "", false
		}
		fields = append(fields, tsPropEntry{key: "idempotencyHeader", val: strconv.Quote(rule.Predicates.IdempotencyKey.Header)})
	case "absent":
		fields = append(fields, tsPropEntry{key: "idempotencyKey", val: strconv.Quote("absent")})
	}
	// Emit bodyReplayability only when it diverges from the builder's default.
	defaultReplay := retrypolicy.BodyReplayability("any")
	if rule.Predicates.IdempotencyKey.Requirement == "required" {
		defaultReplay = "replayable"
	}
	if rule.Predicates.BodyReplayability != defaultReplay {
		fields = append(fields, tsPropEntry{key: "bodyReplayability", val: strconv.Quote(string(rule.Predicates.BodyReplayability))})
	}
	if len(rule.Predicates.RequiredProviderHeaders) > 0 {
		fields = append(fields, tsPropEntry{key: "requiredHeaders", val: formatTSStringArray(rule.Predicates.RequiredProviderHeaders)})
	}
	if rule.Action.MaxAttempts != 3 {
		fields = append(fields, tsPropEntry{key: "maxAttempts", val: strconv.Itoa(rule.Action.MaxAttempts)})
	}
	if rule.Action.MaxElapsedMs != 30_000 {
		fields = append(fields, tsPropEntry{key: "maxElapsed", val: strconv.Quote(configfile.FormatCompactDurationToken(rule.Action.MaxElapsedMs))})
	}
	// Emit backoff only when any backoff parameter differs from the builder default.
	if bo.Strategy != "exponential" || bo.BaseDelayMs != 250 || bo.MaxDelayMs != 5_000 || bo.JitterMs != 100 {
		var boFields []tsPropEntry
		if bo.Strategy != "exponential" {
			boFields = append(boFields, tsPropEntry{key: "strategy", val: strconv.Quote(string(bo.Strategy))})
		}
		boFields = append(boFields,
			tsPropEntry{key: "base", val: strconv.Quote(configfile.FormatCompactDurationToken(bo.BaseDelayMs))},
			tsPropEntry{key: "max", val: strconv.Quote(configfile.FormatCompactDurationToken(bo.MaxDelayMs))},
			tsPropEntry{key: "jitter", val: strconv.Quote(configfile.FormatCompactDurationToken(bo.JitterMs))},
		)
		fields = append(fields, tsPropEntry{key: "backoff", val: formatTSPropBlock(boFields, indent+1)})
	}
	if len(rule.Action.RetryAfterHeaders) > 0 {
		raExprs := make([]string, 0, len(rule.Action.RetryAfterHeaders))
		for _, h := range rule.Action.RetryAfterHeaders {
			if h.Name == "" || h.MaxDelayMs <= 0 || len(h.Formats) == 0 {
				return "", false
			}
			hf := []tsPropEntry{{key: "header", val: strconv.Quote(h.Name)}}
			if !(len(h.Formats) == 2 && h.Formats[0] == "delta_seconds" && h.Formats[1] == "http_date") {
				fmts := make([]string, len(h.Formats))
				for i, f := range h.Formats {
					fmts[i] = string(f)
				}
				hf = append(hf, tsPropEntry{key: "formats", val: formatTSStringArray(fmts)})
			}
			hf = append(hf, tsPropEntry{key: "maxDelay", val: strconv.Quote(configfile.FormatCompactDurationToken(h.MaxDelayMs))})
			raExprs = append(raExprs, formatTSPropBlock(hf, indent+2))
		}
		fields = append(fields, tsPropEntry{key: "retryAfter", val: formatTSCallArray(raExprs, indent+1)})
	}
	return fmt.Sprintf("retry.%s(%s, %s)", method, firstArg, formatTSPropBlock(fields, indent)), true
}

// isRenderableSafeRetryPredicates reports whether pred satisfies retry builder write-safety checks.
func isRenderableSafeRetryPredicates(pred retrypolicy.Predicates) bool {
	unsafe := false
	// Mirror Engine's unsafe-write check: non-read/delete/query operation kinds or non-safe HTTP methods require replayable + idempotency key.
	if len(pred.OperationKinds) > 0 {
		for _, k := range pred.OperationKinds {
			if k != "read" && k != "delete" && k != "query" {
				unsafe = true
				break
			}
		}
	} else if len(pred.Methods) == 0 {
		unsafe = true
	} else {
		for _, m := range pred.Methods {
			switch m {
			case "GET", "HEAD", "PUT", "DELETE", "OPTIONS", "TRACE":
			default:
				unsafe = true
			}
		}
	}
	if unsafe {
		return pred.BodyReplayability == "replayable" && pred.IdempotencyKey.Requirement == "required" && pred.IdempotencyKey.Header != ""
	}
	return true
}

// --- Pagination builder reverse renderer ---

// tryRenderPaginationBuilder formats standard v3 PaginationConfig shapes as `paginate.<strategy>(...)` when 100% lossless.
func tryRenderPaginationBuilder(cfg *configfile.PaginationConfig, indent int) (string, bool) {
	// Exotic contracts (GraphQL templates, conditional item paths, multi-continuation) fall back to verbatim v3 JSON.
	if cfg == nil || cfg.Version != 3 || cfg.GraphQL != nil || cfg.Response.Items.Path == "" || len(cfg.Response.Items.Paths) > 0 || len(cfg.Continuation) != 1 {
		return "", false
	}
	if cfg.Termination.RepeatedValue != "error" && cfg.Termination.RepeatedValue != "stop" {
		return "", false
	}
	cont := cfg.Continuation[0]
	switch cont.Kind {
	case "token":
		return tryRenderPaginateCursor(cfg, indent)
	case "offset":
		return tryRenderPaginateOffset(cfg, indent)
	case "page":
		return tryRenderPaginatePage(cfg, indent)
	case "rfc_link":
		return tryRenderPaginateLinkHeader(cfg, indent)
	case "next_url":
		return tryRenderPaginateNextURL(cfg, indent)
	default:
		return "", false
	}
}

// tryRenderPaginateCursor reverse-renders a canonical cursor v3 config into `paginate.cursor(...)` when lossless.
func tryRenderPaginateCursor(cfg *configfile.PaginationConfig, indent int) (string, bool) {
	cont := cfg.Continuation[0]
	if cont.State != "cursor" || cont.ResponseValue != "next_cursor" || cfg.Termination.StopOnShortPage != nil {
		return "", false
	}
	if len(cfg.Termination.StopOnMissingValues) != 1 || cfg.Termination.StopOnMissingValues[0] != "next_cursor" {
		return "", false
	}
	// Expect cursor request step (+ optional constant integer page_size step).
	var cursorStep *pagination.RequestStep
	var pageSizeStep *pagination.RequestStep
	for i := range cfg.Request {
		st := &cfg.Request[i]
		if st.State == "cursor" && st.Apply == "subsequent" && st.Initial == nil && st.Constant == nil {
			cursorStep = st
		} else if isConstantPageSizeStep(st) {
			pageSizeStep = st
		} else {
			return "", false
		}
	}
	if cursorStep == nil || (cursorStep.ValueType != "string" && cursorStep.ValueType != "integer") {
		return "", false
	}
	paramExpr, ok := formatTSParamTarget(cursorStep.Target)
	if !ok {
		return "", false
	}
	// Expect next_cursor (+ optional has_more boolean matched by one equals-false condition).
	var nextVal *pagination.ResponseValue
	var hasMorePath string
	for i := range cfg.Response.Values {
		rv := &cfg.Response.Values[i]
		if rv.Name == "next_cursor" && rv.Source.ValueType == cursorStep.ValueType {
			nextVal = rv
		} else if rv.Name == "has_more" && rv.Source.Location == "body" && rv.Source.ValueType == "boolean" && rv.Source.Path != "" {
			hasMorePath = rv.Source.Path
		} else {
			return "", false
		}
	}
	if nextVal == nil {
		return "", false
	}
	if !matchesOptionalHasMoreCondition(cfg.Termination.Conditions, hasMorePath != "") {
		return "", false
	}
	nextExpr, ok := formatTSPaginationNextSource(nextVal.Source, true)
	if !ok {
		return "", false
	}
	fields := []tsPropEntry{
		{key: "param", val: paramExpr},
		{key: "items", val: strconv.Quote(cfg.Response.Items.Path)},
		{key: "next", val: nextExpr},
	}
	if cursorStep.ValueType != "string" {
		fields = append(fields, tsPropEntry{key: "valueType", val: strconv.Quote(cursorStep.ValueType)})
	}
	if pageSizeStep != nil {
		psExpr, ok := formatTSPageSize(pageSizeStep, indent+1)
		if !ok {
			return "", false
		}
		fields = append(fields, tsPropEntry{key: "pageSize", val: psExpr})
	}
	if hasMorePath != "" {
		fields = append(fields, tsPropEntry{key: "hasMore", val: strconv.Quote(hasMorePath)})
	}
	fields = appendPaginationCommonTail(fields, cfg.Termination.StopOnEmptyItems, cfg.Termination.RepeatedValue, cfg.Limits, indent+1)
	return fmt.Sprintf("paginate.cursor(%s)", formatTSPropBlock(fields, indent)), true
}

// tryRenderPaginateOffset reverse-renders a canonical offset v3 config into `paginate.offset(...)` when lossless.
func tryRenderPaginateOffset(cfg *configfile.PaginationConfig, indent int) (string, bool) {
	cont := cfg.Continuation[0]
	if cont.State != "offset" || cont.Increment == nil || cont.ResponseValue != "" || len(cfg.Termination.StopOnMissingValues) > 0 {
		return "", false
	}
	var offsetStep *pagination.RequestStep
	var pageSizeStep *pagination.RequestStep
	for i := range cfg.Request {
		st := &cfg.Request[i]
		if st.State == "offset" && st.ValueType == "integer" && st.Apply == "all" && st.Initial != nil && st.Initial.Integer != nil && st.Constant == nil {
			offsetStep = st
		} else if isConstantPageSizeStep(st) {
			pageSizeStep = st
		} else {
			return "", false
		}
	}
	if offsetStep == nil {
		return "", false
	}
	paramExpr, ok := formatTSParamTarget(offsetStep.Target)
	if !ok {
		return "", false
	}
	var totalPath string
	for i := range cfg.Response.Values {
		rv := &cfg.Response.Values[i]
		if rv.Name == "total" && rv.Source.Location == "body" && rv.Source.ValueType == "integer" && rv.Source.Path != "" {
			totalPath = rv.Source.Path
		} else {
			return "", false
		}
	}
	if totalPath != "" {
		if len(cfg.Termination.Conditions) != 1 || cfg.Termination.Conditions[0].ResponseValue != "total" || cfg.Termination.Conditions[0].State != "offset" || cfg.Termination.Conditions[0].Operator != "state_gte" {
			return "", false
		}
	} else if len(cfg.Termination.Conditions) > 0 {
		return "", false
	}
	if cfg.Termination.StopOnShortPage != nil && (pageSizeStep == nil || cfg.Termination.StopOnShortPage.RequestState != "page_size") {
		return "", false
	}

	fields := []tsPropEntry{
		{key: "param", val: paramExpr},
		{key: "items", val: strconv.Quote(cfg.Response.Items.Path)},
	}
	if *offsetStep.Initial.Integer != 0 {
		fields = append(fields, tsPropEntry{key: "initial", val: strconv.FormatInt(*offsetStep.Initial.Integer, 10)})
	}
	if cont.Increment.Mode == "fixed" && cont.Increment.Value > 0 {
		fields = append(fields, tsPropEntry{key: "step", val: strconv.FormatInt(cont.Increment.Value, 10)})
	} else if cont.Increment.Mode != "items_returned" {
		return "", false
	}
	if pageSizeStep != nil {
		psExpr, ok := formatTSPageSize(pageSizeStep, indent+1)
		if !ok {
			return "", false
		}
		fields = append(fields, tsPropEntry{key: "pageSize", val: psExpr})
		if cfg.Termination.StopOnShortPage == nil {
			fields = append(fields, tsPropEntry{key: "stopOnShortPage", val: "false"})
		}
	}
	if totalPath != "" {
		fields = append(fields, tsPropEntry{key: "total", val: strconv.Quote(totalPath)})
	}
	fields = appendPaginationCommonTail(fields, cfg.Termination.StopOnEmptyItems, cfg.Termination.RepeatedValue, cfg.Limits, indent+1)
	return fmt.Sprintf("paginate.offset(%s)", formatTSPropBlock(fields, indent)), true
}

// tryRenderPaginatePage reverse-renders a canonical page-number v3 config into `paginate.page(...)` when lossless.
func tryRenderPaginatePage(cfg *configfile.PaginationConfig, indent int) (string, bool) {
	cont := cfg.Continuation[0]
	if cont.State != "page" || cont.Increment == nil || cont.Increment.Mode != "fixed" || cont.Increment.Value != 1 || cont.ResponseValue != "" || len(cfg.Termination.StopOnMissingValues) > 0 {
		return "", false
	}
	var pageStep *pagination.RequestStep
	var pageSizeStep *pagination.RequestStep
	for i := range cfg.Request {
		st := &cfg.Request[i]
		if st.State == "page" && st.ValueType == "integer" && st.Apply == "all" && st.Initial != nil && st.Initial.Integer != nil && st.Constant == nil {
			pageStep = st
		} else if isConstantPageSizeStep(st) {
			pageSizeStep = st
		} else {
			return "", false
		}
	}
	if pageStep == nil {
		return "", false
	}
	paramExpr, ok := formatTSParamTarget(pageStep.Target)
	if !ok {
		return "", false
	}
	var totalPagesPath, hasMorePath string
	for i := range cfg.Response.Values {
		rv := &cfg.Response.Values[i]
		if rv.Name == "total_pages" && rv.Source.Location == "body" && rv.Source.ValueType == "integer" && rv.Source.Path != "" {
			totalPagesPath = rv.Source.Path
		} else if rv.Name == "has_more" && rv.Source.Location == "body" && rv.Source.ValueType == "boolean" && rv.Source.Path != "" {
			hasMorePath = rv.Source.Path
		} else {
			return "", false
		}
	}
	// Verify every termination condition matches totalPages and/or hasMore exactly.
	wantConds := 0
	if totalPagesPath != "" {
		wantConds++
	}
	if hasMorePath != "" {
		wantConds++
	}
	if len(cfg.Termination.Conditions) != wantConds {
		return "", false
	}
	for _, c := range cfg.Termination.Conditions {
		isTotal := totalPagesPath != "" && c.ResponseValue == "total_pages" && c.State == "page" && c.Operator == "state_gte"
		isHasMore := hasMorePath != "" && c.ResponseValue == "has_more" && c.Operator == "equals" && c.Value != nil && c.Value.Boolean != nil && !*c.Value.Boolean
		if !isTotal && !isHasMore {
			return "", false
		}
	}
	if cfg.Termination.StopOnShortPage != nil && (pageSizeStep == nil || cfg.Termination.StopOnShortPage.RequestState != "page_size") {
		return "", false
	}

	fields := []tsPropEntry{
		{key: "param", val: paramExpr},
		{key: "items", val: strconv.Quote(cfg.Response.Items.Path)},
	}
	if *pageStep.Initial.Integer != 1 {
		fields = append(fields, tsPropEntry{key: "initial", val: strconv.FormatInt(*pageStep.Initial.Integer, 10)})
	}
	if pageSizeStep != nil {
		psExpr, ok := formatTSPageSize(pageSizeStep, indent+1)
		if !ok {
			return "", false
		}
		fields = append(fields, tsPropEntry{key: "pageSize", val: psExpr})
		if cfg.Termination.StopOnShortPage == nil {
			fields = append(fields, tsPropEntry{key: "stopOnShortPage", val: "false"})
		}
	}
	if totalPagesPath != "" {
		fields = append(fields, tsPropEntry{key: "totalPages", val: strconv.Quote(totalPagesPath)})
	}
	if hasMorePath != "" {
		fields = append(fields, tsPropEntry{key: "hasMore", val: strconv.Quote(hasMorePath)})
	}
	fields = appendPaginationCommonTail(fields, cfg.Termination.StopOnEmptyItems, cfg.Termination.RepeatedValue, cfg.Limits, indent+1)
	return fmt.Sprintf("paginate.page(%s)", formatTSPropBlock(fields, indent)), true
}

// tryRenderPaginateLinkHeader reverse-renders a canonical RFC Link v3 config into `paginate.linkHeader(...)`.
func tryRenderPaginateLinkHeader(cfg *configfile.PaginationConfig, indent int) (string, bool) {
	cont := cfg.Continuation[0]
	if len(cfg.Request) > 0 || len(cfg.Response.Values) != 1 || cont.Origin == nil || len(cfg.Termination.Conditions) > 0 || cfg.Termination.StopOnShortPage != nil {
		return "", false
	}
	rv := cfg.Response.Values[0]
	if cont.State != "next_url" || cont.ResponseValue != rv.Name || rv.Name != "next_link" || rv.Source.Location != "link" || rv.Source.Relation != "next" || rv.Source.ValueType != "url" || rv.Source.Name == "" {
		return "", false
	}
	if len(cfg.Termination.StopOnMissingValues) != 1 || cfg.Termination.StopOnMissingValues[0] != "next_link" {
		return "", false
	}
	fields := []tsPropEntry{{key: "items", val: strconv.Quote(cfg.Response.Items.Path)}}
	if rv.Source.Name != "Link" {
		fields = append(fields, tsPropEntry{key: "header", val: strconv.Quote(rv.Source.Name)})
	}
	fields, ok := appendPaginationOriginFields(fields, cont.Origin)
	if !ok {
		return "", false
	}
	fields = appendPaginationCommonTail(fields, cfg.Termination.StopOnEmptyItems, cfg.Termination.RepeatedValue, cfg.Limits, indent+1)
	return fmt.Sprintf("paginate.linkHeader(%s)", formatTSPropBlock(fields, indent)), true
}

// tryRenderPaginateNextURL reverse-renders a canonical next-URL v3 config into `paginate.nextUrl(...)`.
func tryRenderPaginateNextURL(cfg *configfile.PaginationConfig, indent int) (string, bool) {
	cont := cfg.Continuation[0]
	if len(cfg.Request) > 0 || len(cfg.Response.Values) != 1 || cont.Origin == nil || len(cfg.Termination.Conditions) > 0 || cfg.Termination.StopOnShortPage != nil {
		return "", false
	}
	rv := cfg.Response.Values[0]
	if cont.State != "next_url" || cont.ResponseValue != "next_url" || rv.Name != "next_url" || rv.Source.ValueType != "url" {
		return "", false
	}
	if len(cfg.Termination.StopOnMissingValues) != 1 || cfg.Termination.StopOnMissingValues[0] != "next_url" {
		return "", false
	}
	nextExpr, ok := formatTSPaginationNextSource(rv.Source, false)
	if !ok {
		return "", false
	}
	fields := []tsPropEntry{
		{key: "items", val: strconv.Quote(cfg.Response.Items.Path)},
		{key: "next", val: nextExpr},
	}
	fields, ok = appendPaginationOriginFields(fields, cont.Origin)
	if !ok {
		return "", false
	}
	fields = appendPaginationCommonTail(fields, cfg.Termination.StopOnEmptyItems, cfg.Termination.RepeatedValue, cfg.Limits, indent+1)
	return fmt.Sprintf("paginate.nextUrl(%s)", formatTSPropBlock(fields, indent)), true
}

// --- Shared renderer formatting helpers ---

// isConstantPageSizeStep reports whether st matches a constant integer `page_size` request step.
func isConstantPageSizeStep(st *pagination.RequestStep) bool {
	return st.State == "page_size" && st.ValueType == "integer" && st.Apply == "all" && st.Initial == nil && st.Constant != nil && st.Constant.Integer != nil && *st.Constant.Integer > 0
}

// matchesOptionalHasMoreCondition verifies termination conditions match an optional `has_more == false` check.
func matchesOptionalHasMoreCondition(conds []pagination.ResponseCondition, expectHasMore bool) bool {
	if !expectHasMore {
		return len(conds) == 0
	}
	return len(conds) == 1 && conds[0].ResponseValue == "has_more" && conds[0].Operator == "equals" && conds[0].Value != nil && conds[0].Value.Boolean != nil && !*conds[0].Value.Boolean
}

// formatTSParamTarget formats a query/header/body RequestTarget as `"query.cursor"` shorthand.
func formatTSParamTarget(t pagination.RequestTarget) (string, bool) {
	if (t.Location != "query" && t.Location != "header" && t.Location != "body") || t.Name == "" {
		return "", false
	}
	return strconv.Quote(t.Location + "." + t.Name), true
}

// formatTSPageSize formats a constant page_size step as `{ param: "query.limit", size: 100 }`.
func formatTSPageSize(st *pagination.RequestStep, indent int) (string, bool) {
	paramExpr, ok := formatTSParamTarget(st.Target)
	if !ok {
		return "", false
	}
	fields := []tsPropEntry{
		{key: "param", val: paramExpr},
		{key: "size", val: strconv.FormatInt(*st.Constant.Integer, 10)},
	}
	return formatTSPropBlock(fields, indent), true
}

// formatTSPaginationNextSource formats body, header, or lastItem ValueSource concisely.
func formatTSPaginationNextSource(src pagination.ValueSource, allowLastItem bool) (string, bool) {
	switch src.Location {
	case "body":
		if src.Path == "" || len(src.Paths) > 0 {
			return "", false
		}
		return strconv.Quote(src.Path), true
	case "header":
		if src.Name == "" {
			return "", false
		}
		return strconv.Quote("header." + src.Name), true
	case "items":
		if !allowLastItem || src.Item == nil || src.Item.Position != "last" {
			return "", false
		}
		if src.Item.Path == "" {
			return `{ from: "lastItem" }`, true
		}
		return fmt.Sprintf(`{ from: "lastItem", path: %s }`, strconv.Quote(src.Item.Path)), true
	default:
		return "", false
	}
}

// appendPaginationOriginFields emits origin/allowedOrigins only when non-default (`allowlist`).
func appendPaginationOriginFields(fields []tsPropEntry, origin *pagination.OriginPolicy) ([]tsPropEntry, bool) {
	if origin.Mode == "same_origin" && len(origin.AllowedOrigins) == 0 {
		return fields, true
	}
	if origin.Mode == "allowlist" && len(origin.AllowedOrigins) > 0 {
		fields = append(fields,
			tsPropEntry{key: "origin", val: strconv.Quote("allowlist")},
			tsPropEntry{key: "allowedOrigins", val: formatTSStringArray(origin.AllowedOrigins)},
		)
		return fields, true
	}
	return nil, false
}

// appendPaginationCommonTail appends non-default stopOnEmptyItems, repeatedValue, and limits fields.
func appendPaginationCommonTail(fields []tsPropEntry, stopOnEmpty bool, repeatedValue string, limits pagination.Limits, indent int) []tsPropEntry {
	if !stopOnEmpty {
		fields = append(fields, tsPropEntry{key: "stopOnEmptyItems", val: "false"})
	}
	if repeatedValue != "error" {
		fields = append(fields, tsPropEntry{key: "repeatedValue", val: strconv.Quote(repeatedValue)})
	}
	var limFields []tsPropEntry
	if limits.MaxPages > 0 && limits.MaxPages != 100 {
		limFields = append(limFields, tsPropEntry{key: "maxPages", val: strconv.Itoa(limits.MaxPages)})
	}
	if limits.MaxItems > 0 && limits.MaxItems != 10_000 {
		limFields = append(limFields, tsPropEntry{key: "maxItems", val: strconv.FormatInt(limits.MaxItems, 10)})
	}
	if limits.MaxBytes > 0 && limits.MaxBytes != 16_777_216 {
		limFields = append(limFields, tsPropEntry{key: "maxBytes", val: formatTSByteSize(limits.MaxBytes)})
	}
	if limits.MaxDurationMs > 0 && limits.MaxDurationMs != 120_000 {
		limFields = append(limFields, tsPropEntry{key: "maxDuration", val: strconv.Quote(configfile.FormatCompactDurationToken(limits.MaxDurationMs))})
	}
	if len(limFields) > 0 {
		fields = append(fields, tsPropEntry{key: "limits", val: formatTSPropBlock(limFields, indent)})
	}
	return fields
}

// formatTSByteSize formats binary multiples as `"16mb"` / `"512kb"` strings and non-multiples as exact integers.
func formatTSByteSize(bytes int64) string {
	if bytes > 0 && bytes%(1<<30) == 0 {
		return strconv.Quote(fmt.Sprintf("%dgb", bytes/(1<<30)))
	}
	if bytes > 0 && bytes%(1<<20) == 0 {
		return strconv.Quote(fmt.Sprintf("%dmb", bytes/(1<<20)))
	}
	if bytes > 0 && bytes%(1<<10) == 0 {
		return strconv.Quote(fmt.Sprintf("%dkb", bytes/(1<<10)))
	}
	return strconv.FormatInt(bytes, 10)
}

// formatTSStatusRangeToken formats a StatusRange concisely as `429`, `"5xx"`, or `"500-504"`.
func formatTSStatusRangeToken(minCode, maxCode int) string {
	if minCode == maxCode {
		return strconv.Itoa(minCode)
	}
	if minCode%100 == 0 && maxCode == minCode+99 {
		return strconv.Quote(fmt.Sprintf("%dxx", minCode/100))
	}
	return strconv.Quote(fmt.Sprintf("%d-%d", minCode, maxCode))
}

// formatTSStringArray renders a slice of strings inline as `["a", "b"]`.
func formatTSStringArray(items []string) string {
	parts := make([]string, len(items))
	for i, s := range items {
		parts[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// formatTSCallArray renders an array of multiline builder calls with clean indentation.
func formatTSCallArray(items []string, indent int) string {
	pad := strings.Repeat("  ", indent)
	childPad := strings.Repeat("  ", indent+1)
	var b strings.Builder
	b.WriteString("[\n")
	for _, item := range items {
		b.WriteString(childPad)
		b.WriteString(item)
		b.WriteString(",\n")
	}
	b.WriteString(pad)
	b.WriteString("]")
	return b.String()
}
