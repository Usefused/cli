package cmd

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/spf13/cobra"
)

// buildTestSDKZip creates a valid single-file ZIP archive for download extraction tests.
func buildTestSDKZip(t *testing.T, filename, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, err := zw.Create(filename)
	if err != nil {
		t.Fatalf("create zip entry: %v", err)
	}
	if _, err := f.Write([]byte(content)); err != nil {
		t.Fatalf("write zip entry: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

// TestAppDownloadMultiLanguageDirectorySafety proves downloading multiple languages for the
// same Unified App passes ?language= and extracts into non-overlapping sibling directories.
func TestAppDownloadMultiLanguageDirectorySafety(t *testing.T) {
	oldOutDir, oldLang := sdkDownloadOutDir, sdkDownloadLanguage
	t.Cleanup(func() {
		sdkDownloadOutDir, sdkDownloadLanguage = oldOutDir, oldLang
	})
	var seenQueries []string
	var seenKinds []any
	archives := map[string][]byte{
		"typescript": buildTestSDKZip(t, "index.ts", "export const lang = 'ts';"),
		"python":     buildTestSDKZip(t, "client.py", "LANG = 'py'"),
		"go":         buildTestSDKZip(t, "client.go", "package client"),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/engine/graphql" {
			req := decodeGraphQLTestRequest(t, r)
			seenKinds = append(seenKinds, req.Variables["kind"])
			_, _ = w.Write([]byte(`{"data":{"appReference":{"id":"ua-ver-1","kind":"app"}}}`))
			return
		}
		lang := r.URL.Query().Get("language")
		seenQueries = append(seenQueries, r.URL.RequestURI())
		// Serve distinct content per language so overwriting any directory would be caught immediately.
		data, ok := archives[lang]
		if !ok {
			http.Error(w, "missing language archive", http.StatusBadRequest)
			return
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()

	outDir := t.TempDir()
	for _, lang := range []string{"typescript", "python", "go"} {
		out := runCommandInDirOutput(t, outDir, server.URL, []string{"app", "download", "billing@1.0.0", "--language", lang, "--out", outDir, "--json"})
		var results []sdkDownloadOutput
		if err := json.Unmarshal([]byte(out), &results); err != nil {
			t.Fatalf("decode download output %q: %v", out, err)
		}
		if len(results) != 1 || results[0].Language != lang || results[0].VersionID != "ua-ver-1" {
			t.Fatalf("unexpected download result: %#v", results)
		}
	}
	// All three lookups must use cross-kind resolution (kind="") to support Unified Apps and SDKs uniformly.
	for _, kind := range seenKinds {
		if kind != "" {
			t.Fatalf("expected cross-kind appReference lookup, got %#v", seenKinds)
		}
	}
	// Every language directory and file must coexist intact after all three extractions.
	checks := map[string]string{
		filepath.Join(outDir, "fused-sdks", "billing-typescript", "index.ts"): "export const lang = 'ts';",
		filepath.Join(outDir, "fused-sdks", "billing-python", "client.py"):  "LANG = 'py'",
		filepath.Join(outDir, "fused-sdks", "billing-go", "client.go"):      "package client",
	}
	for path, want := range checks {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("file %s = %q, err=%v (want %q)", path, got, err, want)
		}
	}
	if len(seenQueries) != 3 || seenQueries[0] != "/sdks/ua-ver-1/download?language=typescript" || seenQueries[1] != "/sdks/ua-ver-1/download?language=python" || seenQueries[2] != "/sdks/ua-ver-1/download?language=go" {
		t.Fatalf("unexpected download URIs: %#v", seenQueries)
	}
}

// TestAppDownloadRejectsUnsupportedLanguage fails locally before contacting Engine on invalid --language values.
func TestAppDownloadRejectsUnsupportedLanguage(t *testing.T) {
	oldOutDir, oldLang := sdkDownloadOutDir, sdkDownloadLanguage
	t.Cleanup(func() {
		sdkDownloadOutDir, sdkDownloadLanguage = oldOutDir, oldLang
	})
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "must not call Engine", http.StatusInternalServerError)
	}))
	defer server.Close()

	msg := runCommandInDirExpectError(t, t.TempDir(), server.URL, []string{"app", "download", "billing@1.0.0", "--language", "rust"})
	if calls != 0 || !strings.Contains(msg, "unsupported --language") {
		t.Fatalf("calls=%d msg=%q", calls, msg)
	}
}

// TestAppShowDisplaysSDKArtifactsForUnifiedApp verifies per-language artifact rendering on unified_app
// while leaving kind=sdk legacy generation output intact.
func TestAppShowDisplaysSDKArtifactsForUnifiedApp(t *testing.T) {
	t.Run("unified_app", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/engine/graphql" {
				t.Errorf("unexpected non-GraphQL request for unified_app: %s", r.URL.Path)
				http.Error(w, "unexpected", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"app":{"app_family_id":"fam-1","app_id":"ua-1","name":"billing","kind":"unified_app","version":"2.0.0","status":"active","created_at":"now","selections":[],"sdk_artifacts":[{"language":"typescript","status":"ready","generator_version":"0.2.0","size_bytes":4096,"ready_at":"2026-12-26T00:00:00Z"},{"language":"python","status":"failed","generator_version":"0.2.0","failure_code":"build_error"}]}}}`))
		}))
		defer server.Close()

		var buf bytes.Buffer
		cmd := &cobra.Command{Use: "show"}
		cmd.SetOut(&buf)
		client := api.NewClient(server.URL, "test-key")
		if err := runAppShow(cmd, client, "ua-1"); err != nil {
			t.Fatalf("runAppShow unified_app error: %v", err)
		}
		out := buf.String()
		// Every artifact row and failure code must appear in human output.
		for _, want := range []string{"sdk_artifacts:", "typescript", "ready", "4096", "python", "failed", "build_error"} {
			if !strings.Contains(out, want) {
				t.Fatalf("app show output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("sdk_preserved", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/sdk-config/generation/") {
				_, _ = w.Write([]byte(`{"status":"complete","app_id":"sdk-1","job_id":"job-9"}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"app":{"app_family_id":"fam-2","app_id":"sdk-1","name":"crm","kind":"sdk","version":"1.0.0","status":"active","created_at":"now","selections":[]}}}`))
		}))
		defer server.Close()

		var buf bytes.Buffer
		cmd := &cobra.Command{Use: "show"}
		cmd.SetOut(&buf)
		client := api.NewClient(server.URL, "test-key")
		if err := runAppShow(cmd, client, "sdk-1"); err != nil {
			t.Fatalf("runAppShow sdk error: %v", err)
		}
		out := buf.String()
		// Existing kind=sdk output must retain generation_status/generation_job_id and omit sdk_artifacts.
		if !strings.Contains(out, "generation_status:\tcomplete") || !strings.Contains(out, "generation_job_id:\tjob-9") || strings.Contains(out, "sdk_artifacts:") {
			t.Fatalf("unexpected sdk show output:\n%s", out)
		}
	})
}

// TestAppOperationListSupportsUnifiedApp verifies Unified App fallback resolution and confirms
// operations are loaded strictly from mcpAppOperations (never raw private selections).
func TestAppOperationListSupportsUnifiedApp(t *testing.T) {
	const unifiedVersionID = "22222222-2222-4222-8222-222222222222"
	var seenKinds []any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeGraphQLTestRequest(t, r)
		if strings.Contains(body.Query, "appReference") {
			seenKinds = append(seenKinds, body.Variables["kind"])
			// Simulate Engine's authoritative not-found GraphQL code so lookup falls back to Unified App resolution.
			if body.Variables["kind"] == "mcp" {
				_, _ = w.Write([]byte(`{"errors":[{"message":"MCP server was not found","extensions":{"code":"FUSED_RESOURCE_NOT_FOUND"}}]}`))
				return
			}
			if body.Variables["kind"] == "unified_app" {
				_, _ = w.Write([]byte(`{"data":{"appReference":{"id":"` + unifiedVersionID + `","kind":"app"}}}`))
				return
			}
		}
		// Never allow operation listing to query raw private app selections.
		if strings.Contains(body.Query, "selections") {
			t.Fatalf("app operation list must never query raw selections: %s", body.Query)
		}
		if !strings.Contains(body.Query, "mcpAppOperations") || body.Variables["appId"] != unifiedVersionID {
			t.Fatalf("unexpected operation catalogue query: %#v", body)
		}
		_, _ = w.Write([]byte(`{"data":{"mcpAppOperations":{"mcp_id":"ua-fam-9","version_id":"` + unifiedVersionID + `","name":"billing","version":"2.0.0","total":2,"operations":[{"operation_id":"billing.getInvoice","kind":"native"},{"operation_id":"billing.summarize","kind":"function"}]}}}`))
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"app", "operation", "list", "billing@2.0.0"})
	for _, want := range []string{"billing.getInvoice", "native", "billing.summarize", "function"} {
		if !strings.Contains(out, want) {
			t.Fatalf("operation list output missing %q:\n%s", want, out)
		}
	}
	if len(seenKinds) != 2 || seenKinds[0] != "mcp" || seenKinds[1] != "unified_app" {
		t.Fatalf("unexpected resolution kinds: %#v", seenKinds)
	}
}

// TestSharedAppInvokeForwardsMaxPages verifies --max-pages serializes pagination.max_pages
// on POST /v1/apps/{family_id}/executions and rejects non-positive limits locally.
func TestSharedAppInvokeForwardsMaxPages(t *testing.T) {
	const familyID = "0fe91476-b2dc-47e9-bc04-875ae79208be"
	resetSDKInvokeTestState(t)
	t.Setenv(defaultSDKTokenEnvironment, "test-runtime-token")
	sdkInvokeMaxPages = 3
	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/engine/graphql" {
			query := decodeGraphQLTestRequest(t, r)
			if strings.Contains(query.Query, "appReference(") {
				fmt.Fprintf(w, `{"data":{"appReference":{"id":%q,"kind":"app"}}}`, sdkInvokeTestAppID)
				return
			}
			fmt.Fprintf(w, `{"data":{"app":{"app_id":%q,"app_family_id":%q,"kind":"unified_app"}}}`, sdkInvokeTestAppID, familyID)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode execution payload: %v", err)
		}
		_, _ = w.Write([]byte(`{"status":"succeeded","output":{"items":[]}}`))
	}))
	defer server.Close()
	EngineURL, APIKey = server.URL, "test-control-key"

	cmd := &cobra.Command{Use: "invoke"}
	cmd.Flags().IntVar(&sdkInvokeMaxPages, "max-pages", 0, "")
	if err := cmd.Flags().Set("max-pages", "3"); err != nil {
		t.Fatal(err)
	}
	cmd.SetOut(&bytes.Buffer{})
	if err := runSharedAppInvoke(cmd, []string{sdkInvokeTestAppID, "jira.listIssues"}); err != nil {
		t.Fatalf("runSharedAppInvoke error: %v", err)
	}
	pagination, ok := captured["pagination"].(map[string]any)
	if !ok || pagination["max_pages"] != float64(3) {
		t.Fatalf("captured pagination = %#v, want {max_pages: 3}", captured["pagination"])
	}

	// Explicit --max-pages=0 must fail locally before any network call.
	badCmd := &cobra.Command{Use: "invoke"}
	badCmd.Flags().IntVar(&sdkInvokeMaxPages, "max-pages", 0, "")
	if err := badCmd.Flags().Set("max-pages", "0"); err != nil {
		t.Fatal(err)
	}
	if err := runSharedAppInvoke(badCmd, []string{sdkInvokeTestAppID, "jira.listIssues"}); err == nil || !strings.Contains(err.Error(), "--max-pages") {
		t.Fatalf("expected --max-pages validation error, got %v", err)
	}
}

// TestPlanAndApplyDisplayPerLanguageSDKArtifacts verifies plan prints planned SDK languages
// and apply renders per-language artifact status rows.
func TestPlanAndApplyDisplayPerLanguageSDKArtifacts(t *testing.T) {
	var planOut bytes.Buffer
	planned := []plannedConfig{{
		receipt: planReceipt{ConfigKey: "unified_app:billing", PlanID: "plan-1"},
		diff: map[string]interface{}{
			"public_operations": []interface{}{"billing.getInvoice"},
			"sdk_languages":     []interface{}{"typescript", "python", "go"},
		},
	}}
	if err := printPlanResultTo(&planOut, planned, false); err != nil {
		t.Fatalf("printPlanResultTo error: %v", err)
	}
	if !strings.Contains(planOut.String(), "Planned SDK languages: typescript, python, go") {
		t.Fatalf("plan output missing SDK languages:\n%s", planOut.String())
	}

	var applyOut bytes.Buffer
	cfg := &configfile.ParsedConfig{
		Kind:        configfile.KindUnifiedApp,
		ProjectMeta: &configfile.ProjectEntryMeta{Name: "billing", Version: "2.0.0"},
	}
	result := unifiedApplyOutput{
		AppFamilyID:  "fam-1",
		ExecutionURL: "https://engine.test/v1/apps/billing/executions",
		SDKArtifacts: []api.AppSDKArtifact{
			{Language: "typescript", Status: "ready", GeneratorVersion: "0.2.0", SizeBytes: 1024},
			{Language: "go", Status: "pending", GeneratorVersion: "0.2.0"},
		},
	}
	printUnifiedApplyResult(&applyOut, cfg, result)
	for _, want := range []string{"sdk_artifacts:", "typescript", "ready", "1024", "go", "pending"} {
		if !strings.Contains(applyOut.String(), want) {
			t.Fatalf("apply output missing %q:\n%s", want, applyOut.String())
		}
	}
}

// TestIsAppReferenceNotFoundErrorStructuredCodes ensures structured non-not-found APIErrors
// never fall through to substring matching and nil errors never match as not-found.
func TestIsAppReferenceNotFoundErrorStructuredCodes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		// Absent errors must not trigger cross-kind fallback.
		{name: "nil_error", err: nil, want: false},
		// Authoritative Engine not-found code triggers fallback.
		{name: "api_resource_not_found", err: &api.APIError{Code: "resource_not_found", Message: "missing"}, want: true},
		// Structured permission denial mentioning "not found" must stay an error.
		{name: "api_permission_denied_with_substring", err: &api.APIError{Code: "permission_denied", Message: "resource not found in workspace"}, want: false},
		// Structured ambiguity mentioning "not found" must not fall through to another kind.
		{name: "api_resource_ambiguous_with_substring", err: &api.APIError{Code: "resource_ambiguous", Message: "unique app not found"}, want: false},
		// Wrapped structured APIError must still be classified by code, not prose.
		{name: "wrapped_api_permission_denied", err: fmt.Errorf("resolve: %w", &api.APIError{Code: "permission_denied", Message: "not found"}), want: false},
		// Unstructured legacy/local errors may still match "not found".
		{name: "unstructured_not_found", err: errors.New("App Not Found"), want: true},
		// Unstructured transport errors must not trigger cross-kind fallback.
		{name: "unstructured_transport", err: errors.New("connection reset by peer"), want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Verify each error shape independently so regressions identify the failing rule immediately.
			if got := isAppReferenceNotFoundError(tc.err); got != tc.want {
				t.Fatalf("isAppReferenceNotFoundError(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

// TestSDKExtractDirAndDownloadRejectTraversal proves sdkExtractDir and downloadAndExtractSDK
// block path-traversal sdkName and invalid/traversal --language values before any network transfer.
func TestSDKExtractDirAndDownloadRejectTraversal(t *testing.T) {
	outDir := t.TempDir()
	// Confirm valid names remain isolated beneath <outDir>/fused-sdks.
	validPath, err := sdkExtractDir(outDir, "billing", "typescript")
	if err != nil {
		t.Fatalf("sdkExtractDir valid error: %v", err)
	}
	wantPath := filepath.Clean(filepath.Join(outDir, "fused-sdks", "billing-typescript"))
	if validPath != wantPath {
		t.Fatalf("sdkExtractDir valid path = %q, want %q", validPath, wantPath)
	}

	// Reject empty, dot, and separator-bearing directory names.
	for _, badName := range []string{"", "   ", ".", "..", "../../evil@1.0.0", "a/b", `a\b`} {
		if got, err := sdkExtractDir(outDir, badName, ""); err == nil {
			t.Fatalf("sdkExtractDir(%q) succeeded with %q, want error", badName, got)
		}
	}

	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "must not call Engine", http.StatusInternalServerError)
	}))
	defer server.Close()
	client := api.NewClient(server.URL, "test-key")

	// Reject traversal-shaped sdkName before downloading.
	if _, err := downloadAndExtractSDK(client, "app-1", "../../evil@1.0.0", outDir, ""); err == nil {
		t.Fatal("expected error for traversal sdkName")
	}
	// Reject invalid and traversal-shaped language values before downloading or path construction.
	for _, badLang := range []string{"../evil", "../../evil", "rust"} {
		if _, err := downloadAndExtractSDK(client, "app-1", "billing", outDir, badLang); err == nil || !strings.Contains(err.Error(), "unsupported --language") {
			t.Fatalf("downloadAndExtractSDK(language=%q) error = %v, want unsupported --language", badLang, err)
		}
	}
	// No Engine request should have been issued for any rejected input.
	if calls != 0 {
		t.Fatalf("expected 0 Engine requests, got %d", calls)
	}
}
