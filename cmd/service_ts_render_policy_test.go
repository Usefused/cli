package cmd

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/Usefused/cli/internal/pagination"
	"github.com/Usefused/cli/internal/ratelimitpolicy"
	"github.com/Usefused/cli/internal/retrypolicy"
)

// TestRenderServiceSourceDecl_PolicyBuildersRoundTrip proves `renderServiceSourceDecl` emits idiomatic
// `timeout`, `rateLimit.*`, `retry.*`, and `paginate.*` builders with exact sorted imports and round-trips losslessly.
func TestRenderServiceSourceDecl_PolicyBuildersRoundTrip(t *testing.T) {
	timeout := 30_000
	verTimeout := 45_000
	limitSize := int64(100)
	initOffset := int64(0)
	initPage := int64(1)
	falseVal := false

	cases := []struct {
		name         string
		decl         configfile.ServiceSourceDecl
		wantContains []string
	}{
		{
			name: "service with fixedWindow, cooldown, dual retry rules, and cursor pagination",
			decl: configfile.ServiceSourceDecl{
				Name:    "stripe",
				Version: "2026-08-01",
				ExecutionPolicy: &configfile.ExecutionPolicy{
					TimeoutMs: &timeout,
					RateLimit: &configfile.RateLimitConfig{
						Version: 3,
						Policies: []ratelimitpolicy.Policy{
							{
								Name:        "fixed_window_1m",
								Mode:        "enforce",
								Unit:        "requests",
								Identity:    ratelimitpolicy.BucketIdentity{Inputs: []ratelimitpolicy.IdentityInput{{Kind: "connection"}}},
								Cost:        ratelimitpolicy.CostPlan{Default: 1, Rules: []ratelimitpolicy.CostRule{}},
								Algorithm:   "fixed_window",
								FixedWindow: &ratelimitpolicy.FixedWindow{Limit: 300, DurationMs: 60_000},
							},
						},
						Cooldown: &ratelimitpolicy.Cooldown{
							Statuses: []ratelimitpolicy.StatusRange{{Min: 429, Max: 429}},
							Headers: []ratelimitpolicy.CooldownHeader{
								{Name: "Retry-After", Formats: []ratelimitpolicy.ResetFormat{"delta_seconds", "http_date"}, MaxDelayMs: 60_000},
							},
						},
					},
					Retry: &configfile.RetryConfig{
						Version: 3,
						Rules: []retrypolicy.Rule{
							{
								Predicates: retrypolicy.Predicates{
									Methods:                 []string{"GET", "HEAD"},
									OperationKinds:          []retrypolicy.OperationKind{},
									Statuses:                []retrypolicy.StatusRange{{Min: 429, Max: 429}, {Min: 500, Max: 599}},
									Errors:                  []retrypolicy.ErrorKind{},
									BodyReplayability:       "any",
									IdempotencyKey:          retrypolicy.IdempotencyKeyPredicate{Requirement: "any"},
									RequiredProviderHeaders: []string{},
								},
								Action: retrypolicy.Action{
									MaxAttempts:       3,
									MaxElapsedMs:      30_000,
									Backoff:           retrypolicy.Backoff{Strategy: "exponential", BaseDelayMs: 250, MaxDelayMs: 5_000, JitterMs: 100},
									RetryAfterHeaders: []retrypolicy.RetryAfterHeader{},
								},
							},
							{
								Predicates: retrypolicy.Predicates{
									Methods:                 []string{"POST"},
									OperationKinds:          []retrypolicy.OperationKind{},
									Statuses:                []retrypolicy.StatusRange{{Min: 429, Max: 429}, {Min: 500, Max: 504}},
									Errors:                  []retrypolicy.ErrorKind{},
									BodyReplayability:       "replayable",
									IdempotencyKey:          retrypolicy.IdempotencyKeyPredicate{Requirement: "required", Header: "Idempotency-Key"},
									RequiredProviderHeaders: []string{},
								},
								Action: retrypolicy.Action{
									MaxAttempts:  4,
									MaxElapsedMs: 60_000,
									Backoff:      retrypolicy.Backoff{Strategy: "exponential", BaseDelayMs: 250, MaxDelayMs: 5_000, JitterMs: 100},
									RetryAfterHeaders: []retrypolicy.RetryAfterHeader{
										{Name: "Retry-After", Formats: []retrypolicy.RetryAfterFormat{"delta_seconds", "http_date"}, MaxDelayMs: 10_000},
									},
								},
							},
						},
					},
					Pagination: &configfile.PaginationConfig{
						Version: 3,
						Request: []pagination.RequestStep{
							{State: "cursor", Target: pagination.RequestTarget{Location: "query", Name: "starting_after"}, ValueType: "string", Apply: "subsequent"},
							{State: "page_size", Target: pagination.RequestTarget{Location: "query", Name: "limit"}, ValueType: "integer", Constant: &pagination.Scalar{Type: "integer", Integer: &limitSize}, Apply: "all"},
						},
						Response: pagination.ResponsePlan{
							Items: pagination.ItemsSource{Path: "$.data"},
							Values: []pagination.ResponseValue{
								{Name: "next_cursor", Source: pagination.ValueSource{Location: "items", ValueType: "string", Item: &pagination.ItemSelector{Position: "last", Path: "$.id"}}},
								{Name: "has_more", Source: pagination.ValueSource{Location: "body", Path: "$.has_more", ValueType: "boolean"}},
							},
						},
						Continuation: []pagination.ContinuationStep{
							{Kind: "token", State: "cursor", ResponseValue: "next_cursor"},
						},
						Termination: pagination.Termination{
							StopOnEmptyItems:    true,
							StopOnMissingValues: []string{"next_cursor"},
							Conditions: []pagination.ResponseCondition{
								{ResponseValue: "has_more", Operator: "equals", Value: &pagination.Scalar{Type: "boolean", Boolean: &falseVal}},
							},
							RepeatedValue: "error",
						},
						Limits: pagination.Limits{MaxPages: 50, MaxItems: 10_000, MaxBytes: 16_777_216, MaxDurationMs: 120_000},
					},
				},
			},
			wantContains: []string{
				`import { paginate, rateLimit, retry, service } from "@fused/services";`,
				`timeout: "30s"`,
				`rateLimit.policy(`,
				`rateLimit.fixedWindow(`,
				`retry.on([429, "5xx"]`,
				`idempotencyHeader: "Idempotency-Key"`,
				`paginate.cursor(`,
				`{ from: "lastItem", path: "$.id" }`,
			},
		},
		{
			name: "per-version offset, page, linkHeader, and nextUrl builders",
			decl: configfile.ServiceSourceDecl{
				Name: "multi",
				Versions: []configfile.WorkspaceServiceVersion{
					{
						Version: "1.0.0",
						ExecutionPolicy: &configfile.ExecutionPolicy{
							TimeoutMs: &verTimeout,
							Pagination: &configfile.PaginationConfig{
								Version: 3,
								Request: []pagination.RequestStep{
									{State: "offset", Target: pagination.RequestTarget{Location: "query", Name: "offset"}, ValueType: "integer", Initial: &pagination.Scalar{Type: "integer", Integer: &initOffset}, Apply: "all"},
								},
								Response: pagination.ResponsePlan{
									Items:  pagination.ItemsSource{Path: "$.items"},
									Values: []pagination.ResponseValue{},
								},
								Continuation: []pagination.ContinuationStep{
									{Kind: "offset", State: "offset", Increment: &pagination.Increment{Mode: "items_returned"}},
								},
								Termination: pagination.Termination{StopOnEmptyItems: true, RepeatedValue: "error"},
								Limits:      pagination.Limits{MaxPages: 100, MaxItems: 10_000, MaxBytes: 16_777_216, MaxDurationMs: 120_000},
							},
						},
					},
					{
						Version: "2.0.0",
						ExecutionPolicy: &configfile.ExecutionPolicy{
							Pagination: &configfile.PaginationConfig{
								Version: 3,
								Request: []pagination.RequestStep{
									{State: "page", Target: pagination.RequestTarget{Location: "query", Name: "page"}, ValueType: "integer", Initial: &pagination.Scalar{Type: "integer", Integer: &initPage}, Apply: "all"},
								},
								Response: pagination.ResponsePlan{
									Items:  pagination.ItemsSource{Path: "$.items"},
									Values: []pagination.ResponseValue{},
								},
								Continuation: []pagination.ContinuationStep{
									{Kind: "page", State: "page", Increment: &pagination.Increment{Mode: "fixed", Value: 1}},
								},
								Termination: pagination.Termination{StopOnEmptyItems: true, RepeatedValue: "error"},
								Limits:      pagination.Limits{MaxPages: 100, MaxItems: 10_000, MaxBytes: 16_777_216, MaxDurationMs: 120_000},
							},
						},
					},
					{
						Version: "3.0.0",
						ExecutionPolicy: &configfile.ExecutionPolicy{
							Pagination: &configfile.PaginationConfig{
								Version: 3,
								Request: []pagination.RequestStep{},
								Response: pagination.ResponsePlan{
									Items: pagination.ItemsSource{Path: "$"},
									Values: []pagination.ResponseValue{
										{Name: "next_link", Source: pagination.ValueSource{Location: "link", Name: "Link", Relation: "next", ValueType: "url"}},
									},
								},
								Continuation: []pagination.ContinuationStep{
									{Kind: "rfc_link", State: "next_url", ResponseValue: "next_link", Origin: &pagination.OriginPolicy{Mode: "same_origin"}},
								},
								Termination: pagination.Termination{StopOnEmptyItems: true, StopOnMissingValues: []string{"next_link"}, RepeatedValue: "error"},
								Limits:      pagination.Limits{MaxPages: 100, MaxItems: 10_000, MaxBytes: 16_777_216, MaxDurationMs: 120_000},
							},
						},
					},
					{
						Version: "4.0.0",
						ExecutionPolicy: &configfile.ExecutionPolicy{
							Pagination: &configfile.PaginationConfig{
								Version: 3,
								Request: []pagination.RequestStep{},
								Response: pagination.ResponsePlan{
									Items: pagination.ItemsSource{Path: "$.value"},
									Values: []pagination.ResponseValue{
										{Name: "next_url", Source: pagination.ValueSource{Location: "body", Path: "$.next", ValueType: "url"}},
									},
								},
								Continuation: []pagination.ContinuationStep{
									{Kind: "next_url", State: "next_url", ResponseValue: "next_url", Origin: &pagination.OriginPolicy{Mode: "allowlist", AllowedOrigins: []string{"https://graph.microsoft.com"}}},
								},
								Termination: pagination.Termination{StopOnEmptyItems: true, StopOnMissingValues: []string{"next_url"}, RepeatedValue: "error"},
								Limits:      pagination.Limits{MaxPages: 100, MaxItems: 10_000, MaxBytes: 16_777_216, MaxDurationMs: 120_000},
							},
						},
					},
				},
			},
			wantContains: []string{
				`import { paginate, service } from "@fused/services";`,
				`timeout: "45s"`,
				`paginate.offset(`,
				`paginate.page(`,
				`paginate.linkHeader(`,
				`paginate.nextUrl(`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := renderServiceSourceDecl(tc.decl)
			if err != nil {
				t.Fatalf("renderServiceSourceDecl(%s) failed: %v", tc.name, err)
			}
			for _, sub := range tc.wantContains {
				if !strings.Contains(string(rendered), sub) {
					t.Fatalf("rendered module missing %q:\n%s", sub, rendered)
				}
			}
			// Re-parse the rendered TS module and verify exact deep-equality of lowered v3 policies.
			parsed, err := configfile.Parse(rendered, "fused/services/"+tc.decl.Name+".ts")
			if err != nil {
				t.Fatalf("round-trip Parse failed: %v\n%s", err, rendered)
			}
			svc := parsed.Workspace.Services[tc.decl.Name]
			if tc.decl.ExecutionPolicy != nil && !reflect.DeepEqual(svc.ExecutionPolicy, tc.decl.ExecutionPolicy) {
				t.Fatalf("round-trip top-level ExecutionPolicy mismatch:\ngot:  %#v\nwant: %#v\nrendered:\n%s", svc.ExecutionPolicy, tc.decl.ExecutionPolicy, rendered)
			}
			for i, wantVer := range tc.decl.Versions {
				if wantVer.ExecutionPolicy != nil && !reflect.DeepEqual(svc.Versions[i].ExecutionPolicy, wantVer.ExecutionPolicy) {
					t.Fatalf("round-trip version[%d] ExecutionPolicy mismatch:\ngot:  %#v\nwant: %#v\nrendered:\n%s", i, svc.Versions[i].ExecutionPolicy, wantVer.ExecutionPolicy, rendered)
				}
			}
		})
	}
}
