package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/Usefused/cli/internal/retrypolicy"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// strictTestPlanServiceRequest mirrors Engine's strictjson-decoded planServiceRequest 1-for-1 so unknown fields fail tests.
type strictTestPlanServiceRequest struct {
	ConfigKey              string                            `json:"config_key,omitempty"`
	ServiceRef             string                            `json:"service_ref,omitempty"`
	Version                string                            `json:"version,omitempty"`
	OwnerTeamSlug          string                            `json:"owner_team,omitempty"`
	ParentServiceID        string                            `json:"parent_service_id,omitempty"`
	ParentServiceVersionID string                            `json:"parent_service_version_id,omitempty"`
	DisabledFeatures       []string                          `json:"disabled_features,omitempty"`
	SourceHash             string                            `json:"source_hash,omitempty"`
	Project                *configfile.ProjectSourceEnvelope `json:"project,omitempty"`
}

// strictTestPublishServiceRequest mirrors Engine's strictjson-decoded publishServiceRequest 1-for-1 so unknown fields fail tests.
type strictTestPublishServiceRequest struct {
	ConfigKey              string                            `json:"config_key,omitempty"`
	ServiceRef             string                            `json:"service_ref,omitempty"`
	Version                string                            `json:"version,omitempty"`
	OwnerTeamSlug          string                            `json:"owner_team,omitempty"`
	ParentServiceID        string                            `json:"parent_service_id,omitempty"`
	ParentServiceVersionID string                            `json:"parent_service_version_id,omitempty"`
	DefaultHeaders         map[string]string                 `json:"default_headers,omitempty"`
	DynamicHeaders         map[string]string                 `json:"dynamic_headers,omitempty"`
	AuthPolicy             map[string]any                    `json:"auth_policy,omitempty"`
	RetryConfig            *retrypolicy.Config               `json:"retry_config,omitempty"`
	TimeoutMs              *int                              `json:"timeout_ms,omitempty"`
	CachePolicy            map[string]any                    `json:"cache_policy,omitempty"`
	OperationPolicies      map[string]map[string]any         `json:"operation_policies,omitempty"`
	HookBundle             *api.PublishedServiceHookBundle   `json:"hook_bundle,omitempty"`
	DisabledFeatures       []string                          `json:"disabled_features,omitempty"`
	PlanID                 string                            `json:"plan_id,omitempty"`
	PlanDigest             string                            `json:"plan_digest,omitempty"`
	Digest                 string                            `json:"digest,omitempty"`
	SourceHash             string                            `json:"source_hash,omitempty"`
	Project                *configfile.ProjectSourceEnvelope `json:"project,omitempty"`
}

// resetTopLevelPlanApplyFlagsForTest clears Cobra singleton flag globals on planCmd and applyCmd between RootCmd runs.
func resetTopLevelPlanApplyFlagsForTest(t *testing.T) {
	t.Helper()
	planJSON = false
	planReceiptOut = ""
	planOwnerTeam = ""
	applyDownload = false
	applyPlanID = ""
	applyReceiptPath = ""
}

// decodeStrictJSONForTest decodes r.Body with DisallowUnknownFields to enforce Engine's strictjson wire contract.
func decodeStrictJSONForTest(t *testing.T, r *http.Request, target any) {
	t.Helper()
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	// Reject any unknown field or malformed JSON immediately so wire drift cannot pass unnoticed.
	if err := dec.Decode(target); err != nil {
		t.Fatalf("strict JSON decode failed on %s: %v", r.URL.Path, err)
	}
}

// TestPublishedServicePlanApplyReceiptAndNoopLifecycle verifies end-to-end CLI `plan` and `apply`
// for `fused/services/jira.ts` against `/services/plan` and `/services/publish`, including receipt digest binding,
// `--owner-team` mismatch rejection, `--owner-team` forwarding when omitted in TS, and idempotent no-op handling.
func TestPublishedServicePlanApplyReceiptAndNoopLifecycle(t *testing.T) {
	dir := t.TempDir()
	jiraSource := `import { cache, retry, service, timeout, useService } from "@fused/services";

export function useJira() {
  const jira = useService("@atlassian/jira@3", {
    headers: { "X-Atlassian-Token": "no-check" },
  });
  jira.getIssue.use(cache("5m", { stale: "10m", clearedBy: [jira.editIssue] }), retry(5));
  jira.searchIssues.use(retry(3), timeout("20s"));
  return jira;
}

export default service("@acme/jira", { team: "platform", version: "1.0.0" }, () => useJira());
`
	jiraPath := writeSprintConfig(t, dir, "fused/services/jira.ts", jiraSource)

	const (
		planDigest      = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		parentServiceID = "11111111-1111-4111-8111-111111111111"
		parentVersionID = "22222222-2222-4222-8222-222222222222"
	)

	var (
		planCalls    int
		publishCalls int
		planNoop     bool
		lastPlan     strictTestPlanServiceRequest
		lastPublish  strictTestPublishServiceRequest
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/services/plan":
			planCalls++
			lastPlan = strictTestPlanServiceRequest{}
			decodeStrictJSONForTest(t, r, &lastPlan)
			// Require a non-nil v2 project envelope matching top-level source_hash.
			if lastPlan.Project == nil || lastPlan.Project.SourceHash == "" || lastPlan.SourceHash != lastPlan.Project.SourceHash {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":"invalid_request","message":"invalid project envelope"}}`))
				return
			}
			team := lastPlan.OwnerTeamSlug
			// Mirror Engine's fallback to the authored team when owner_team was not explicitly passed on CLI.
			if team == "" && strings.Contains(lastPlan.Project.Files[0].Content, `team: "platform"`) {
				team = "platform"
			}
			ownerType := "personal"
			// Report team ownership whenever a team slug was resolved.
			if team != "" {
				ownerType = "team"
			}
			resp := map[string]any{
				"plan_id":                   planDigest,
				"digest":                    planDigest,
				"plan_digest":               planDigest,
				"noop":                      planNoop,
				"owner_type":                ownerType,
				"service_ref":               "@acme/jira",
				"version":                   "1.0.0",
				"source_hash":               lastPlan.Project.SourceHash,
				"parent_service_id":         parentServiceID,
				"parent_service_version_id": parentVersionID,
				"default_headers":           map[string]string{"X-Atlassian-Token": "no-check"},
				"hooks":                     []map[string]any{},
				"operation_policies": map[string]any{
					"getIssue": map[string]any{"cache": map[string]any{"ttlMs": 300000}},
				},
			}
			// Include owner_team only when resolved, matching PlanServiceHandler.
			if team != "" {
				resp["owner_team"] = team
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/services/publish":
			publishCalls++
			lastPublish = strictTestPublishServiceRequest{}
			decodeStrictJSONForTest(t, r, &lastPublish)
			// Enforce receipt digest binding matching PublishServiceHandler's expectedReceipt verification.
			if lastPublish.PlanDigest != planDigest || lastPublish.PlanID != planDigest {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"plan_digest_mismatch","message":"service plan digest mismatch; re-run service plan"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"service_ref":               "@acme/jira",
				"version":                   "1.0.0",
				"parent_service_id":         parentServiceID,
				"parent_service_version_id": parentVersionID,
				"default_headers":           map[string]string{"X-Atlassian-Token": "no-check"},
				"source_hash":               lastPublish.Project.SourceHash,
				"created_at":                "2026-12-26T00:00:00Z",
			})
		default:
			t.Fatalf("unexpected HTTP path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	t.Cleanup(func() { resetTopLevelPlanApplyFlagsForTest(t) })

	// 1. Disagreement between --owner-team and service(..., { team: "platform" }) must fail closed with 0 HTTP calls.
	resetTopLevelPlanApplyFlagsForTest(t)
	mismatchErr := runCommandInDirExpectError(t, dir, server.URL, []string{"plan", "-f", jiraPath, "--owner-team", "growth"})
	// Verify local preflight caught the team disagreement before touching the network.
	if planCalls != 0 || !strings.Contains(mismatchErr, "disagrees with team") {
		t.Fatalf("expected preflight --owner-team disagreement with 0 HTTP calls, got calls=%d out=%s", planCalls, mismatchErr)
	}

	// 2. Plan with --receipt-out writes a bound receipt and renders human summary.
	resetTopLevelPlanApplyFlagsForTest(t)
	receiptFile := filepath.Join(dir, "jira.plan.json")
	planOut := runCommandInDirOutput(t, dir, server.URL, []string{"plan", "-f", jiraPath, "--receipt-out", receiptFile})
	// Confirm exactly one /services/plan call with canonical config_key and envelope entry_path.
	if planCalls != 1 || lastPlan.ConfigKey != "service:-acme-jira:1.0.0" || lastPlan.Project.EntryPath != "fused/services/jira.ts" {
		t.Fatalf("unexpected /services/plan call state: calls=%d req=%#v", planCalls, lastPlan)
	}
	// Confirm human output advertises the plan ID and target service ref.
	if !strings.Contains(planOut, "Plan created for service:-acme-jira:1.0.0") || !strings.Contains(planOut, "@acme/jira") {
		t.Fatalf("unexpected human plan output:\n%s", planOut)
	}
	savedReceipt, err := readPlanReceiptFile(receiptFile)
	// Confirm the persisted receipt captures PlanID, SourceHash, OwnerTeam, and Noop=false.
	if err != nil || savedReceipt.PlanID != planDigest || savedReceipt.OwnerTeam != "platform" || savedReceipt.Noop {
		t.Fatalf("unexpected saved receipt: err=%v receipt=%#v", err, savedReceipt)
	}

	// 3. Structured --json plan output includes canonical receipt fields and action="publish".
	resetTopLevelPlanApplyFlagsForTest(t)
	jsonPlanOut := runCommandInDirOutput(t, dir, server.URL, []string{"plan", "-f", jiraPath, "--json"})
	var decodedPlanJSON []planResultOutput
	// JSON plan mode must emit a valid array of planResultOutput items.
	if err := json.Unmarshal([]byte(jsonPlanOut), &decodedPlanJSON); err != nil || len(decodedPlanJSON) != 1 {
		t.Fatalf("decode --json plan output failed: err=%v raw=%s", err, jsonPlanOut)
	}
	if decodedPlanJSON[0].PlanID != planDigest || decodedPlanJSON[0].Summary["action"] != "publish" || decodedPlanJSON[0].Summary["noop"] != false {
		t.Fatalf("unexpected --json plan summary: %#v", decodedPlanJSON[0])
	}

	// 4. Modifying the authored source after plan must block apply locally before calling /services/publish.
	if err := os.WriteFile(jiraPath, []byte(jiraSource+"\n// mutated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resetTopLevelPlanApplyFlagsForTest(t)
	tamperErr := runCommandInDirExpectError(t, dir, server.URL, []string{"apply", "-f", jiraPath, "--receipt", receiptFile})
	// Local source_hash verification must stop tampered applies with zero /services/publish requests.
	if publishCalls != 0 || !strings.Contains(tamperErr, "config changed since plan was created") {
		t.Fatalf("expected source drift rejection with 0 publish calls, got calls=%d out=%s", publishCalls, tamperErr)
	}
	if err := os.WriteFile(jiraPath, []byte(jiraSource), 0o600); err != nil {
		t.Fatal(err)
	}

	// 5. Apply with --receipt forwards project envelope, owner_team, and receipt digest to /services/publish.
	resetTopLevelPlanApplyFlagsForTest(t)
	applyOut := runCommandInDirOutput(t, dir, server.URL, []string{"apply", "-f", jiraPath, "--receipt", receiptFile})
	// Confirm /services/publish received the exact receipt digest, team slug, and project envelope.
	if publishCalls != 1 || lastPublish.PlanID != planDigest || lastPublish.PlanDigest != planDigest ||
		lastPublish.OwnerTeamSlug != "platform" || lastPublish.Project == nil || lastPublish.Project.EntryPath != "fused/services/jira.ts" {
		t.Fatalf("unexpected /services/publish request: calls=%d req=%#v", publishCalls, lastPublish)
	}
	if !strings.Contains(applyOut, "Published service @acme/jira (version 1.0.0).") || !strings.Contains(applyOut, parentServiceID) {
		t.Fatalf("unexpected human apply output:\n%s", applyOut)
	}

	// 6. CLI --owner-team on a service(...) omitting `{ team }` in TS is preserved in receipt and forwarded on apply.
	teamlessPath := writeSprintConfig(t, dir, "fused/services/teamless.ts", `import { service } from "@fused/services";
export default service("@acme/jira", { version: "1.0.0" }, () => ({}));
`)
	teamlessReceipt := filepath.Join(dir, "teamless.plan.json")
	resetTopLevelPlanApplyFlagsForTest(t)
	_ = runCommandInDirOutput(t, dir, server.URL, []string{"plan", "-f", teamlessPath, "--owner-team", "ops-team", "--receipt-out", teamlessReceipt})
	resetTopLevelPlanApplyFlagsForTest(t)
	_ = runCommandInDirOutput(t, dir, server.URL, []string{"apply", "-f", teamlessPath, "--receipt", teamlessReceipt})
	// Without receipt.OwnerTeam persistence, stateless /services/publish would lose --owner-team and mismatch plan_digest.
	if lastPublish.OwnerTeamSlug != "ops-team" {
		t.Fatalf("expected --owner-team ops-team forwarded on stateless service publish, got %q", lastPublish.OwnerTeamSlug)
	}

	// 7. Idempotent no-op handling when (service_ref, version, source_hash) is already published on Engine.
	planNoop = true
	noopReceiptFile := filepath.Join(dir, "jira-noop.plan.json")
	resetTopLevelPlanApplyFlagsForTest(t)
	noopPlanOut := runCommandInDirOutput(t, dir, server.URL, []string{"plan", "-f", jiraPath, "--receipt-out", noopReceiptFile})
	// Human plan output must explicitly report that no changes are required.
	if !strings.Contains(noopPlanOut, "No changes required") || !strings.Contains(noopPlanOut, `"action": "noop"`) {
		t.Fatalf("expected no-op notice in human plan output:\n%s", noopPlanOut)
	}
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prevProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(prevProvider) })

	resetTopLevelPlanApplyFlagsForTest(t)
	noopApplyOut := runCommandInDirOutput(t, dir, server.URL, []string{"apply", "-f", jiraPath, "--receipt", noopReceiptFile})
	// Human apply output must confirm idempotent no-op status without recording a mutation audit event.
	if !strings.Contains(noopApplyOut, "already up to date (no changes)") {
		t.Fatalf("expected idempotent no-op apply message, got:\n%s", noopApplyOut)
	}
	if gotEvents := countAppliedChangeEvents(exporter.GetSpans()); gotEvents != 0 {
		t.Fatalf("idempotent no-op service apply recorded %d applied_change events, want 0", gotEvents)
	}

	// Verify structured JSON apply output for KindPublishedService also preserves status="noop".
	parsedCfg, err := configfile.ParseFile(jiraPath)
	if err != nil {
		t.Fatal(err)
	}
	var jsonApplyBuf bytes.Buffer
	client := api.NewClientWithOptions(server.URL, "fsk_test", api.ClientOptions{DisableProgress: true})
	if err := applyConfigs(client, []*configfile.ParsedConfig{parsedCfg}, applyOptions{
		jsonOut:     true,
		receiptPath: noopReceiptFile,
		output:      &jsonApplyBuf,
	}); err != nil {
		t.Fatalf("structured JSON service apply failed: %v", err)
	}
	var jsonApplyResults []publishedServiceApplyOutput
	if err := json.Unmarshal(jsonApplyBuf.Bytes(), &jsonApplyResults); err != nil || len(jsonApplyResults) != 1 {
		t.Fatalf("decode JSON service apply output: err=%v raw=%s", err, jsonApplyBuf.String())
	}
	if jsonApplyResults[0].Status != "noop" || !jsonApplyResults[0].Noop || jsonApplyResults[0].ServiceRef != "@acme/jira" {
		t.Fatalf("unexpected structured service apply output: %#v", jsonApplyResults[0])
	}
}

// TestMultiConfigWorkspacePublishedServiceAndUnifiedAppOrder verifies workspace-wide `plan` and `apply`
// execute in deterministic dependency order: KindWorkspace -> KindPublishedService -> KindUnifiedApp.
func TestMultiConfigWorkspacePublishedServiceAndUnifiedAppOrder(t *testing.T) {
	dir := t.TempDir()
	writeSprintConfig(t, dir, ".fused/services/jira-allowlist.yaml", `apiVersion: fused/v1
type: services
services:
  jira:
    versions:
      - version: "3.0.0"
`)
	writeSprintConfig(t, dir, "fused/services/internal-billing.ts", `export const helperConstant = "ignored-by-discovery";
`)
	writeSprintConfig(t, dir, "fused/services/jira.ts", `import { service, useService } from "@fused/services";
export function useJira() { return useService("jira@3"); }
export default service("@acme/jira", { team: "support", version: "1.0.0" }, () => useJira());
`)
	writeSprintConfig(t, dir, "fused/apps/support.ts", `import { app } from "@fused/unified-app";
import { useJira } from "../services/jira";
export default app("support", { team: "support", version: "2.0.0" }, () => {
  const jira = useJira();
  return { getIssue: jira.getIssue };
});
`)

	const svcDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var hitPaths []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitPaths = append(hitPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/workspace/config/plan":
			_ = json.NewEncoder(w).Encode(map[string]any{"plan_id": "ws-plan-1", "summary": map[string]any{"services": 1}})
		case "/services/plan":
			var req strictTestPlanServiceRequest
			decodeStrictJSONForTest(t, r, &req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_id":                   svcDigest,
				"digest":                    svcDigest,
				"plan_digest":               svcDigest,
				"noop":                      false,
				"owner_type":                "team",
				"owner_team":                "support",
				"service_ref":               "@acme/jira",
				"version":                   "1.0.0",
				"source_hash":               req.Project.SourceHash,
				"parent_service_id":         "11111111-1111-4111-8111-111111111111",
				"parent_service_version_id": "22222222-2222-4222-8222-222222222222",
				"hooks":                     []any{},
			})
		case "/unified-app-config/plan":
			_ = json.NewEncoder(w).Encode(map[string]any{"plan_id": "app-plan-1", "summary": map[string]any{"name": "support"}})
		case "/workspace/config/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "applied", "plan_id": "ws-plan-1"})
		case "/services/publish":
			var req strictTestPublishServiceRequest
			decodeStrictJSONForTest(t, r, &req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"service_ref":               "@acme/jira",
				"version":                   "1.0.0",
				"parent_service_id":         "11111111-1111-4111-8111-111111111111",
				"parent_service_version_id": "22222222-2222-4222-8222-222222222222",
				"source_hash":               req.Project.SourceHash,
			})
		case "/unified-app-config/apply":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":        "applied",
				"plan_id":       "app-plan-1",
				"app_family_id": "33333333-3333-4333-8333-333333333333",
				"app_id":        "44444444-4444-4444-8444-444444444444",
			})
		default:
			t.Fatalf("unexpected endpoint %s", r.URL.Path)
		}
	}))
	defer server.Close()
	t.Cleanup(func() { resetTopLevelPlanApplyFlagsForTest(t) })

	resetTopLevelPlanApplyFlagsForTest(t)
	_ = runCommandInDirOutput(t, dir, server.URL, []string{"plan"})
	resetTopLevelPlanApplyFlagsForTest(t)
	_ = runCommandInDirOutput(t, dir, server.URL, []string{"apply"})

	wantPaths := []string{
		"/workspace/config/plan",
		"/services/plan",
		"/unified-app-config/plan",
		"/workspace/config/apply",
		"/services/publish",
		"/unified-app-config/apply",
	}
	// Verify workspace allowlists, shared published services, and Unified Apps ran in exact dependency order.
	if !reflect.DeepEqual(hitPaths, wantPaths) {
		t.Fatalf("endpoint sequence = %v, want %v", hitPaths, wantPaths)
	}
}

// TestProjectSyncGeneratedDTSTypesAuthoringContract verifies `fused-cli sync` emits typed callable
// operation handles with `.use(...policies)` + `NativeOperationRef` branding, typed `useEvent` payloads,
// and nested/flat callable `useApp` public exports that typecheck cleanly under `tsc --noEmit --strict`.
func TestProjectSyncGeneratedDTSTypesAuthoringContract(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	execRoot := filepath.Clean(filepath.Join(wd, "..", "..", "execution"))
	tscBin := filepath.Join(execRoot, "node_modules", ".bin", "tsc")
	// Require the local worktree TypeScript compiler so typechecking runs with zero silent skips.
	if _, statErr := os.Stat(tscBin); statErr != nil {
		t.Fatalf("expected TypeScript compiler at %s: %v", tscBin, statErr)
	}

	dir := t.TempDir()
	writeSprintConfig(t, dir, "fused/services/specs/billing.yaml", "openapi: 3.1.0\ninfo:\n  title: Billing\n  version: 1.0.0\npaths: {}\n")
	writeSprintConfig(t, dir, "fused/services/internal-billing.ts", `import { cache, defineServiceSource, useService } from "@fused/services";

export const billingSource = defineServiceSource("@acme/billing", {
  from: { openapi: "./specs/billing.yaml" },
  auth: { bearer: { scheme: "bearer" } },
  headers: { "X-Api-Version": "2026-01" },
});

export function useBilling() {
  const billing = useService("@acme/billing@1");
  billing.getInvoice.use(cache("2m"));
  return billing;
}
`)
	writeSprintConfig(t, dir, "fused/services/jira.ts", `import { cache, retry, service, timeout, useService } from "@fused/services";

export function useJira() {
  const jira = useService("@atlassian/jira@3", {
    headers: { "X-Atlassian-Token": "no-check" },
  });
  jira.getIssue.use(cache("5m", { stale: "10m", clearedBy: [jira.editIssue] }), retry(5));
  jira.searchIssues.use(retry(3), timeout("20s"));
  return jira;
}

export default service("@acme/jira", { team: "platform", version: "1.0.0" }, () => useJira());
`)
	writeSprintConfig(t, dir, "fused/apps/support.ts", `import * as z from "zod/mini";
import { cache, useService } from "@fused/services";
import { app, useApp, useBucket, useEvent, useFunction, useMcp, useSdk } from "@fused/unified-app";
import { useBilling } from "../services/internal-billing";
import { useJira } from "../services/jira";

export default app("support", { team: "support", version: "2.0.0", idempotency: "on" }, () => {
  const jira = useJira();
  const billing = useBilling();
  const slack = useService("@slack/web-api@2");
  const directory = useApp("employee-directory@1");
  const triage = useApp("triage-center@2");
  useBucket("support-prod");
  useMcp("Triage and escalate support issues.");
  useSdk("typescript", "python");
  jira.searchIssues.use(cache("30s"));

  const escalate = useFunction({
    input: z.object({ key: z.string() }),
    output: z.object({ ts: z.string() }),
    idempotency: "on",
    async execute({ key }) {
      const issue = await jira.getIssue({ key });
      const list = await jira.searchIssues();
      const inv = await billing.getInvoice({ invoiceId: "inv_1" });
      const owner = await directory.lookupOnCall({ team: "support" });
      const ticket = await triage.tickets.escalate({ key, total: inv.amountCents + list.issues.length });
      const sent = await slack.postMessage({
        channel: "#incidents",
        text: issue.key + " (" + owner.handle + ") [" + ticket.ticketId + "]: " + issue.summary,
      });

      // Negative compile-time assertions verifying strict input/output and public-only export enforcement:
      // @ts-expect-error getIssue requires { key: string }
      void jira.getIssue();
      // @ts-expect-error getIssue rejects non-string key
      void jira.getIssue({ key: 123 });
      // @ts-expect-error directory exposes only public exports, never private helpers
      void directory.privateInternalHelper;
      // @ts-expect-error lookupOnCall enforces { team: string }
      void directory.lookupOnCall({ team: false });

      return { ts: sent.ts };
    },
  });

  useEvent(jira, "issue.created", (event) => escalate({ key: event.issue.key }));
  return { jira: { getIssue: jira.getIssue, searchIssues: jira.searchIssues }, escalate };
});
`)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/integrations/import/plan":
			_ = json.NewEncoder(w).Encode(map[string]any{"plan_id": "imp-1", "review_hash": "rh-1", "action": "noop"})
		case "/engine/graphql":
			var body struct {
				Query string `json:"query"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode graphql request: %v", err)
			}
			// Serve typed service contracts (including PascalCase provider GetIssue to verify camelCase getIssue aliasing).
			if strings.Contains(body.Query, "ProjectServiceContracts") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"projectServiceContracts": []map[string]any{
							{
								"service_id":         "svc-billing",
								"slug":               "@acme/billing",
								"name":               "Billing",
								"version":            "1.0.0",
								"service_version_id": "sv-billing-1",
								"published_default":  false,
								"operations": []map[string]any{
									{
										"operation_id":         "getInvoice",
										"stable_operation_key": "rest:GET:/invoices/{invoiceId}",
										"input_type":           "{ invoiceId: string }",
										"output_type":          "{ invoiceId: string; amountCents: number }",
									},
								},
								"events": []any{},
							},
							{
								"service_id":         "svc-jira",
								"slug":               "@atlassian/jira",
								"name":               "Jira",
								"version":            "3.0.0",
								"service_version_id": "sv-jira-3",
								"published_default":  false,
								"operations": []map[string]any{
									{
										"operation_id":         "GetIssue",
										"stable_operation_key": "rest:GET:/issue/{key}",
										"input_type":           "{ key: string }",
										"output_type":          "{ key: string; summary: string }",
									},
									{
										"operation_id":         "editIssue",
										"stable_operation_key": "rest:PUT:/issue/{key}",
										"input_type":           "{ key: string; summary?: string }",
										"output_type":          "{ key: string }",
									},
									{
										"operation_id":         "searchIssues",
										"stable_operation_key": "rest:GET:/search",
										"input_type":           "{ jql?: string; maxResults?: number }",
										"output_type":          "{ issues: Array<{ key: string }> }",
									},
								},
								"events": []map[string]any{
									{
										"name":         "issue.created",
										"payload_type": "{ issue: { key: string } }",
									},
								},
							},
							{
								"service_id":         "svc-slack",
								"slug":               "@slack/web-api",
								"name":               "Slack",
								"version":            "2.0.0",
								"service_version_id": "sv-slack-2",
								"published_default":  false,
								"operations": []map[string]any{
									{
										"operation_id":         "postMessage",
										"stable_operation_key": "rest:POST:/chat.postMessage",
										"input_type":           "{ channel: string; text: string }",
										"output_type":          "{ ts: string }",
									},
								},
								"events": []any{},
							},
						},
					},
				})
				return
			}
			// Serve typed public-export contracts for both flat and nested dotted cross-repo Unified Apps.
			if strings.Contains(body.Query, "ProjectAppContracts") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"projectAppContracts": []map[string]any{
							{
								"app_family_id": "fam-dir",
								"app_id":        "app-dir-1",
								"name":          "employee-directory",
								"version":       "1.0.0",
								"team":          "platform",
								"exports": []map[string]any{
									{
										"export_path": "lookupOnCall",
										"input_type":  "{ team: string }",
										"output_type": "{ handle: string }",
									},
								},
							},
							{
								"app_family_id": "fam-triage",
								"app_id":        "app-triage-2",
								"name":          "triage-center",
								"version":       "2.1.0",
								"team":          "support",
								"exports": []map[string]any{
									{
										"export_path": "tickets.escalate",
										"input_type":  "{ key: string; total: number }",
										"output_type": "{ ticketId: string }",
									},
								},
							},
						},
					},
				})
				return
			}
			t.Fatalf("unexpected graphql query: %s", body.Query)
		default:
			t.Fatalf("unexpected HTTP path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := api.NewClientWithOptions(server.URL, "fsk_test", api.ClientOptions{DisableProgress: true})
	if _, err := runProjectSync(client, projectSyncOptions{dir: dir}); err != nil {
		t.Fatalf("runProjectSync() failed: %v", err)
	}

	// Verify structural signatures in generated Jira service and Triage app .d.ts declarations.
	jiraDTSBytes, err := os.ReadFile(filepath.Join(dir, "fused/generated/@atlassian-jira.d.ts"))
	if err != nil {
		t.Fatalf("read generated @atlassian-jira.d.ts: %v", err)
	}
	jiraDTS := string(jiraDTSBytes)
	for _, wantSnippet := range []string{
		"extends NativeOperationRef",
		"use(...policies: ServicePolicy[]): AtlassianJiraServiceOperationHandle<TInput, TOutput>;",
		`readonly "getIssue": AtlassianJiraServiceOperationHandle<{ key: string }, { key: string; summary: string }>;`,
		`readonly "searchIssues": AtlassianJiraServiceOptionalOperationHandle<{ jql?: string; maxResults?: number }, { issues: Array<{ key: string }> }>;`,
		`export function useService(ref: "@atlassian/jira@3", opts?: UseServiceOptions): AtlassianJiraService;`,
		`readonly "issue.created": { issue: { key: string } };`,
	} {
		// Every required C2/H2 declaration construct must appear in the generated service .d.ts.
		if !strings.Contains(jiraDTS, wantSnippet) {
			t.Fatalf("generated atlassian-jira.d.ts missing %q:\n%s", wantSnippet, jiraDTS)
		}
	}

	triageDTSBytes, err := os.ReadFile(filepath.Join(dir, "fused/generated/apps/triage-center.d.ts"))
	if err != nil {
		t.Fatalf("read generated apps/triage-center.d.ts: %v", err)
	}
	triageDTS := string(triageDTSBytes)
	for _, wantSnippet := range []string{
		`readonly "tickets": {`,
		`"escalate"(input: { key: string; total: number }): Promise<{ ticketId: string }>;`,
		`"tickets.escalate"(input: { key: string; total: number }): Promise<{ ticketId: string }>;`,
		`export function useApp(ref: "triage-center@2", opts?: Omit<AppRefOptions, "name">): TriageCenterApp;`,
	} {
		// Cross-repo app .d.ts must expose nested namespace + flat export signatures and @major useApp overloads.
		if !strings.Contains(triageDTS, wantSnippet) {
			t.Fatalf("generated apps/triage-center.d.ts missing %q:\n%s", wantSnippet, triageDTS)
		}
	}

	// Write tsconfig.json pointing @fused/* and zod/* to the worktree's real execution TypeScript sources and run tsc --strict.
	tsconfig := map[string]any{
		"compilerOptions": map[string]any{
			"target":             "ES2020",
			"module":             "CommonJS",
			"lib":                []string{"ES2020"},
			"moduleResolution":   "Node",
			"ignoreDeprecations": "6.0",
			"strict":             true,
			"noEmit":             true,
			"esModuleInterop":    true,
			"skipLibCheck":       false,
			"typeRoots":          []string{filepath.Join(execRoot, "node_modules", "@types")},
			"types":              []string{"node"},
			"baseUrl":            ".",
			"paths": map[string]any{
				"@fused/unified-app": []string{filepath.Join(execRoot, "src", "index.ts")},
				"@fused/services":    []string{filepath.Join(execRoot, "src", "services.ts")},
				"zod":                []string{filepath.Join(execRoot, "node_modules", "zod", "index.d.cts")},
				"zod/mini":           []string{filepath.Join(execRoot, "node_modules", "zod", "mini", "index.d.cts")},
				"zod/*":              []string{filepath.Join(execRoot, "node_modules", "zod", "*")},
			},
		},
		"include": []string{
			"fused/**/*.ts",
			"fused/generated/**/*.d.ts",
		},
	}
	tsconfigBytes, err := json.MarshalIndent(tsconfig, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	tsconfigPath := filepath.Join(dir, "tsconfig.json")
	if err := os.WriteFile(tsconfigPath, tsconfigBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	tscCmd := exec.Command(tscBin, "-p", tsconfigPath)
	tscOut, tscErr := tscCmd.CombinedOutput()
	// Both positive authoring calls and all four @ts-expect-error negative type checks must pass tsc cleanly.
	if tscErr != nil {
		t.Fatalf("tsc --noEmit --strict failed:\n%s\nerr=%v", string(tscOut), tscErr)
	}

	// Confirm '=>' arrow tokens inside function type fields never corrupt top-level optionality depth tracking.
	if inputTypeRequiresArg("{ fn?: (x: string) => void; id?: string }") {
		t.Fatal("expected optional object with arrow function property to allow zero-argument calls")
	}
	if !inputTypeRequiresArg("{ fn?: (x: string) => void; id: string }") {
		t.Fatal("expected required field following arrow function property to require an input argument")
	}
}
