package configfile_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
)

// TestParseServiceSource_PolicyBuilders_AllStrategies verifies concise `timeout`, `rateLimit.*`, `retry.*`, and
// `paginate.*` builders lower into canonical Engine/Registry v3 contracts at both service and version levels.
func TestParseServiceSource_PolicyBuilders_AllStrategies(t *testing.T) {
	src := `import { paginate, rateLimit, retry, service } from "@fused/services";

export default service("stripe", {
  versions: [
    "2026-04-10",
    {
      version: "2026-08-01",
      executionPolicy: {
        timeout: "45s",
        rateLimit: rateLimit.tokenBucket({
          capacity: 100,
          refill: 25,
          interval: "1s",
          per: ["account", "connection"],
          mode: "observe",
          unit: "points",
          cost: { default: 2, rules: [{ operation: "rest:POST:/v1/charges", cost: 5 }] },
        }),
        retry: retry.onError(["connect_timeout", "connection_reset"], {
          operationKinds: ["read", "query"],
          maxAttempts: 4,
          maxElapsed: "1m",
          backoff: { strategy: "fixed", base: "500ms", jitter: "50ms" },
        }),
        pagination: paginate.cursor({
          param: "query.starting_after",
          items: "$.data",
          next: { from: "lastItem", path: "$.id" },
          hasMore: "$.has_more",
          pageSize: { param: "query.limit", size: 100 },
          limits: { maxPages: 50, maxItems: 10_000, maxBytes: "16mb", maxDuration: "1m30s" },
        }),
      },
    },
  ],
  executionPolicy: {
    timeout: "30s",
    rateLimit: rateLimit.policy({
      policies: [
        rateLimit.fixedWindow({ limit: 300, window: "1m", per: "connection" }),
        rateLimit.fixedWindow({ limit: 5000, window: "1h", per: { kind: "tenant", binding: "tenant_id" } }),
        rateLimit.concurrency({ limit: 10 }),
      ],
      cooldown: {
        on: [429],
        headers: [{ name: "Retry-After", maxDelay: "1m" }],
      },
    }),
    retry: [
      retry.on([429, "5xx"], {
        methods: ["get", "head"],
        maxAttempts: 3,
        backoff: { base: "250ms", max: "5s", jitter: "100ms" },
      }),
      retry.on([429, "500-504"], {
        methods: ["POST"],
        idempotencyHeader: "Idempotency-Key",
        maxAttempts: 3,
        maxElapsed: "30s",
        retryAfter: [{ header: "Retry-After", maxDelay: "10s" }],
      }),
    ],
    pagination: paginate.cursor({
      param: "query.cursor",
      items: "$.items",
      next: "$.metadata.next_cursor",
      limits: { maxPages: 100, maxItems: 10_000, maxBytes: "16mb", maxDuration: "2m" },
    }),
  },
});
`
	parsed, err := configfile.Parse([]byte(src), "fused/services/stripe.ts")
	// All declarative policy builders must parse and lower cleanly without Engine contact.
	if err != nil {
		t.Fatalf("Parse service with policy builders failed: %v", err)
	}
	svc := parsed.Workspace.Services["stripe"]
	ep := svc.ExecutionPolicy
	// Verify top-level timeout duration lowered to exact integer milliseconds.
	if ep == nil || ep.TimeoutMs == nil || *ep.TimeoutMs != 30_000 {
		t.Fatalf("expected top-level timeout 30000ms, got %#v", ep)
	}
	// Verify rateLimit.policy lowered all 3 dimensions with auto-names, positive default cost, and cooldown.
	if ep.RateLimit == nil || ep.RateLimit.Version != 3 || len(ep.RateLimit.Policies) != 3 {
		t.Fatalf("unexpected rateLimit config: %#v", ep.RateLimit)
	}
	if ep.RateLimit.Policies[0].Name != "fixed_window_1m" || ep.RateLimit.Policies[0].FixedWindow.DurationMs != 60_000 || ep.RateLimit.Policies[0].Cost.Default != 1 {
		t.Fatalf("unexpected rateLimit.policies[0]: %#v", ep.RateLimit.Policies[0])
	}
	if ep.RateLimit.Policies[1].Name != "fixed_window_1h" || ep.RateLimit.Policies[1].Identity.Inputs[0].Kind != "tenant" || ep.RateLimit.Policies[1].Identity.Inputs[0].Binding != "tenant_id" {
		t.Fatalf("unexpected rateLimit.policies[1]: %#v", ep.RateLimit.Policies[1])
	}
	if ep.RateLimit.Policies[2].Name != "concurrency" || ep.RateLimit.Policies[2].Concurrency.Limit != 10 {
		t.Fatalf("unexpected rateLimit.policies[2]: %#v", ep.RateLimit.Policies[2])
	}
	if ep.RateLimit.Cooldown == nil || len(ep.RateLimit.Cooldown.Statuses) != 1 || ep.RateLimit.Cooldown.Statuses[0].Min != 429 || ep.RateLimit.Cooldown.Headers[0].MaxDelayMs != 60_000 {
		t.Fatalf("unexpected cooldown: %#v", ep.RateLimit.Cooldown)
	}
	// Verify both retry rules lowered with exact status ranges, uppercased methods, and idempotency predicates.
	if ep.Retry == nil || ep.Retry.Version != 3 || len(ep.Retry.Rules) != 2 {
		t.Fatalf("unexpected retry config: %#v", ep.Retry)
	}
	r0 := ep.Retry.Rules[0]
	if len(r0.Predicates.Methods) != 2 || r0.Predicates.Methods[0] != "GET" || len(r0.Predicates.Statuses) != 2 || r0.Predicates.Statuses[1].Min != 500 || r0.Predicates.Statuses[1].Max != 599 || r0.Predicates.BodyReplayability != "any" {
		t.Fatalf("unexpected retry rule[0]: %#v", r0)
	}
	r1 := ep.Retry.Rules[1]
	if r1.Predicates.IdempotencyKey.Requirement != "required" || r1.Predicates.IdempotencyKey.Header != "Idempotency-Key" || r1.Predicates.BodyReplayability != "replayable" || r1.Predicates.Statuses[1].Max != 504 || len(r1.Action.RetryAfterHeaders) != 1 || r1.Action.RetryAfterHeaders[0].MaxDelayMs != 10_000 {
		t.Fatalf("unexpected retry rule[1]: %#v", r1)
	}
	// Verify cursor pagination lowered to canonical v3 with limits and numeric underscore parsing.
	if ep.Pagination == nil || ep.Pagination.Version != 3 || ep.Pagination.Response.Items.Path != "$.items" || ep.Pagination.Limits.MaxBytes != 16_777_216 || ep.Pagination.Limits.MaxDurationMs != 120_000 {
		t.Fatalf("unexpected top-level pagination: %#v", ep.Pagination)
	}

	// Verify version-level executionPolicy builders lowered cleanly too.
	vep := svc.Versions[1].ExecutionPolicy
	if vep == nil || vep.TimeoutMs == nil || *vep.TimeoutMs != 45_000 {
		t.Fatalf("unexpected version timeout: %#v", vep)
	}
	if vep.RateLimit == nil || vep.RateLimit.Policies[0].Algorithm != "token_bucket" || vep.RateLimit.Policies[0].TokenBucket.Capacity != 100 || vep.RateLimit.Policies[0].Mode != "observe" || len(vep.RateLimit.Policies[0].Identity.Inputs) != 2 {
		t.Fatalf("unexpected version rateLimit: %#v", vep.RateLimit)
	}
	if vep.Retry == nil || len(vep.Retry.Rules[0].Predicates.Errors) != 2 || vep.Retry.Rules[0].Action.Backoff.Strategy != "fixed" || vep.Retry.Rules[0].Action.Backoff.MaxDelayMs != 500 {
		t.Fatalf("unexpected version retry: %#v", vep.Retry)
	}
	if vep.Pagination == nil || len(vep.Pagination.Request) != 2 || vep.Pagination.Response.Values[0].Source.Location != "items" || vep.Pagination.Response.Values[0].Source.Item.Path != "$.id" || len(vep.Pagination.Termination.Conditions) != 1 || vep.Pagination.Limits.MaxDurationMs != 90_000 {
		t.Fatalf("unexpected version pagination: %#v", vep.Pagination)
	}
}

// TestParseServiceSource_PaginationStrategiesAndAliases verifies offset, page, linkHeader, nextUrl, plus aliased & namespace imports.
func TestParseServiceSource_PaginationStrategiesAndAliases(t *testing.T) {
	cases := []struct {
		name   string
		source string
		check  func(t *testing.T, ep *configfile.ExecutionPolicy)
	}{
		{
			name: "offset pagination with pageSize and total",
			source: `import { paginate as pg, rateLimit as rl, service } from "@fused/services";
export default service("orders", {
  executionPolicy: {
    rateLimit: [
      rl.rollingWindow({ limit: 120, window: "1m" }),
      rl.rollingWindow({ limit: 600, window: "1m", per: "account" }),
    ],
    pagination: pg.offset({
      param: "query.offset",
      items: "$.results",
      pageSize: { param: "query.limit", size: 50 },
      total: "$.total",
    }),
  },
});`,
			check: func(t *testing.T, ep *configfile.ExecutionPolicy) {
				// Auto-derived colliding names must receive deterministic _2 suffix.
				if ep.RateLimit.Policies[0].Name != "rolling_window_1m" || ep.RateLimit.Policies[1].Name != "rolling_window_1m_2" {
					t.Fatalf("expected auto-disambiguated policy names, got %q and %q", ep.RateLimit.Policies[0].Name, ep.RateLimit.Policies[1].Name)
				}
				p := ep.Pagination
				if p.Continuation[0].Kind != "offset" || p.Continuation[0].Increment.Mode != "items_returned" || p.Termination.StopOnShortPage == nil || p.Termination.StopOnShortPage.RequestState != "page_size" || len(p.Termination.Conditions) != 1 || p.Termination.Conditions[0].Operator != "state_gte" {
					t.Fatalf("unexpected offset pagination: %#v", p)
				}
			},
		},
		{
			name: "page pagination with namespace import",
			source: `import * as fused from "@fused/services";
export default fused.service("catalog", {
  executionPolicy: {
    pagination: fused.paginate.page({
      param: "query.page",
      items: "$.items",
      initial: 1,
      pageSize: { param: "query.per_page", size: 100 },
      totalPages: "$.total_pages",
      hasMore: "$.has_more",
    }),
  },
});`,
			check: func(t *testing.T, ep *configfile.ExecutionPolicy) {
				p := ep.Pagination
				if p.Continuation[0].Kind != "page" || p.Continuation[0].Increment.Value != 1 || len(p.Termination.Conditions) != 2 {
					t.Fatalf("unexpected page pagination: %#v", p)
				}
			},
		},
		{
			name: "linkHeader pagination",
			source: `import { paginate, service } from "@fused/services";
export default service("github", {
  executionPolicy: {
    pagination: paginate.linkHeader({
      items: "$",
      header: "Link",
    }),
  },
});`,
			check: func(t *testing.T, ep *configfile.ExecutionPolicy) {
				p := ep.Pagination
				if p.Continuation[0].Kind != "rfc_link" || p.Continuation[0].Origin.Mode != "same_origin" || p.Response.Values[0].Source.Location != "link" || p.Response.Values[0].Source.Relation != "next" {
					t.Fatalf("unexpected linkHeader pagination: %#v", p)
				}
			},
		},
		{
			name: "nextUrl pagination with allowlist origins",
			source: `import { paginate, service } from "@fused/services";
export default service("msgraph", {
  executionPolicy: {
    pagination: paginate.nextUrl({
      items: "$.value",
      next: "$.next",
      allowedOrigins: ["https://graph.microsoft.com"],
    }),
  },
});`,
			check: func(t *testing.T, ep *configfile.ExecutionPolicy) {
				p := ep.Pagination
				if p.Continuation[0].Kind != "next_url" || p.Continuation[0].Origin.Mode != "allowlist" || len(p.Continuation[0].Origin.AllowedOrigins) != 1 || p.Response.Values[0].Source.ValueType != "url" {
					t.Fatalf("unexpected nextUrl pagination: %#v", p)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := configfile.Parse([]byte(tc.source), "fused/services/test.ts")
			if err != nil {
				t.Fatalf("Parse(%s) failed: %v", tc.name, err)
			}
			for _, svc := range parsed.Workspace.Services {
				tc.check(t, svc.ExecutionPolicy)
				// Ensure lowered policy marshals cleanly back through strict wire JSON round-trip.
				raw, err := json.Marshal(svc.ExecutionPolicy)
				if err != nil {
					t.Fatalf("marshal ExecutionPolicy: %v", err)
				}
				var decoded configfile.ExecutionPolicy
				if err := json.Unmarshal(raw, &decoded); err != nil {
					t.Fatalf("strict unmarshal ExecutionPolicy failed: %v\n%s", err, raw)
				}
			}
		})
	}
}

// TestParseServiceSource_PolicyBuilders_FailClosed verifies unimported builders, unsafe write retries, conflicting timeout
// keys, invalid durations/sizes, overlapping status ranges, and malformed numeric separators all fail locally.
func TestParseServiceSource_PolicyBuilders_FailClosed(t *testing.T) {
	cases := []struct {
		name   string
		source string
		want   string
	}{
		{
			name:   "unimported rateLimit builder",
			source: `import { service } from "@fused/services"; export default service("s", { executionPolicy: { rateLimit: rateLimit.fixedWindow({ limit: 10, window: "1m" }) } });`,
			want:   `import rateLimit from "@fused/services"`,
		},
		{
			name:   "unimported retry builder",
			source: `import { service } from "@fused/services"; export default service("s", { executionPolicy: { retry: retry.on([429], { methods: ["GET"] }) } });`,
			want:   `import retry from "@fused/services"`,
		},
		{
			name:   "unimported paginate builder",
			source: `import { service } from "@fused/services"; export default service("s", { executionPolicy: { pagination: paginate.linkHeader({ items: "$" }) } });`,
			want:   `import paginate from "@fused/services"`,
		},
		{
			name:   "unknown rateLimit builder method",
			source: `import { rateLimit, service } from "@fused/services"; export default service("s", { executionPolicy: { rateLimit: rateLimit.leakyBucket({ limit: 10 }) } });`,
			want:   `unsupported rateLimit builder "leakyBucket"`,
		},
		{
			name:   "unsafe POST retry without idempotencyHeader",
			source: `import { retry, service } from "@fused/services"; export default service("s", { executionPolicy: { retry: retry.on([429, "5xx"], { methods: ["POST"] }) } });`,
			want:   "idempotencyHeader",
		},
		{
			name:   "unscoped retry without methods or idempotencyHeader",
			source: `import { retry, service } from "@fused/services"; export default service("s", { executionPolicy: { retry: retry.on([429], { maxAttempts: 3 }) } });`,
			want:   "idempotencyHeader",
		},
		{
			name:   "overlapping retry status ranges",
			source: `import { retry, service } from "@fused/services"; export default service("s", { executionPolicy: { retry: retry.on(["5xx", 503], { methods: ["GET"] }) } });`,
			want:   "overlaps",
		},
		{
			name:   "conflicting timeout and timeoutMs",
			source: `import { service } from "@fused/services"; export default service("s", { executionPolicy: { timeout: "30s", timeoutMs: 30000 } });`,
			want:   "conflicting fields",
		},
		{
			name:   "invalid timeout duration unit",
			source: `import { service } from "@fused/services"; export default service("s", { executionPolicy: { timeout: "30d" } });`,
			want:   "invalid duration",
		},
		{
			name:   "invalid paginate param missing location prefix",
			source: `import { paginate, service } from "@fused/services"; export default service("s", { executionPolicy: { pagination: paginate.cursor({ param: "cursor", items: "$.items", next: "$.next" }) } });`,
			want:   `query.<name>`,
		},
		{
			name:   "plaintext non-loopback allowedOrigin rejected",
			source: `import { paginate, service } from "@fused/services"; export default service("s", { executionPolicy: { pagination: paginate.nextUrl({ items: "$.items", next: "$.next", allowedOrigins: ["http://api.example.com"] }) } });`,
			want:   "HTTPS or loopback HTTP",
		},
		{
			name:   "invalid double underscore numeric separator",
			source: `import { paginate, service } from "@fused/services"; export default service("s", { executionPolicy: { pagination: paginate.cursor({ param: "query.c", items: "$.items", next: "$.next", limits: { maxItems: 10__000 } }) } });`,
			want:   "invalid numeric literal",
		},
		{
			name:   "trailing numeric separator rejected",
			source: `import { service } from "@fused/services"; export default service("s", { executionPolicy: { timeoutMs: 10_ } });`,
			want:   "invalid numeric literal",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := configfile.Parse([]byte(tc.source), "fused/services/bad.ts")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse(%s) err = %v, want substring %q", tc.name, err, tc.want)
			}
		})
	}
}
