package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDownloadSDKLanguageQueryParam verifies optional language scoping uses the exact query parameter
// while omitting language preserves the legacy single-language route.
func TestDownloadSDKLanguageQueryParam(t *testing.T) {
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI())
		// Reject unexpected HTTP methods so download semantics stay strictly read-only.
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		_, _ = w.Write([]byte("zip-bytes"))
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-key")
	// Empty and whitespace-only selectors must keep the legacy route without a trailing query string.
	if _, err := client.DownloadSDK("app-1"); err != nil {
		t.Fatalf("DownloadSDK default error: %v", err)
	}
	if _, err := client.DownloadSDK("app-1", "   "); err != nil {
		t.Fatalf("DownloadSDK blank language error: %v", err)
	}
	// Explicit languages must be query-encoded verbatim for Engine's multi-language downloader.
	for _, lang := range []string{"typescript", "python", "go"} {
		if _, err := client.DownloadSDK("app-1", lang); err != nil {
			t.Fatalf("DownloadSDK(%s) error: %v", lang, err)
		}
	}
	want := []string{
		"/sdks/app-1/download",
		"/sdks/app-1/download",
		"/sdks/app-1/download?language=typescript",
		"/sdks/app-1/download?language=python",
		"/sdks/app-1/download?language=go",
	}
	// Compare request URIs in order so both omission and encoding behavior stay exact.
	if len(seen) != len(want) {
		t.Fatalf("seen = %#v, want %#v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("request %d = %q, want %q", i, seen[i], want[i])
		}
	}
}

// TestGetAppRequestsAndDecodesSDKArtifacts verifies verbatim GraphQL field selection
// and decoding for Unified App multi-language artifact metadata.
func TestGetAppRequestsAndDecodesSDKArtifacts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string                 `json:"query"`
			Variables map[string]interface{} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		// Ensure every Engine sdk_artifacts field is selected explicitly so none are silently dropped.
		for _, field := range []string{"sdk_artifacts", "language", "status", "generator_version", "checksum_sha256", "size_bytes", "failure_code", "ready_at"} {
			if !strings.Contains(request.Query, field) {
				t.Fatalf("app query missing field %q: %s", field, request.Query)
			}
		}
		_, _ = w.Write([]byte(`{"data":{"app":{"app_family_id":"fam-1","app_id":"app-1","name":"billing","version":"2.0.0","kind":"unified_app","status":"active","created_at":"now","selections":[],"sdk_artifacts":[{"language":"typescript","status":"ready","generator_version":"0.2.0","checksum_sha256":"abc123","size_bytes":2048,"ready_at":"2026-12-26T00:00:00Z"},{"language":"python","status":"failed","generator_version":"0.2.0","failure_code":"gen_timeout"}]}}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-key")
	app, err := client.GetApp("app-1")
	if err != nil {
		t.Fatalf("GetApp error: %v", err)
	}
	// Verify both ready and failed artifacts decode with exact field fidelity.
	if len(app.SDKArtifacts) != 2 {
		t.Fatalf("SDKArtifacts len = %d, want 2", len(app.SDKArtifacts))
	}
	if app.SDKArtifacts[0].Language != "typescript" || app.SDKArtifacts[0].Status != "ready" || app.SDKArtifacts[0].ChecksumSHA256 != "abc123" || app.SDKArtifacts[0].SizeBytes != 2048 || app.SDKArtifacts[0].ReadyAt != "2026-12-26T00:00:00Z" {
		t.Fatalf("unexpected typescript artifact: %#v", app.SDKArtifacts[0])
	}
	if app.SDKArtifacts[1].Language != "python" || app.SDKArtifacts[1].Status != "failed" || app.SDKArtifacts[1].FailureCode != "gen_timeout" {
		t.Fatalf("unexpected python artifact: %#v", app.SDKArtifacts[1])
	}
}

// TestResolveUnifiedAppReferenceScopesKind verifies Unified App lookups send kind=unified_app.
func TestResolveUnifiedAppReferenceScopesKind(t *testing.T) {
	const unifiedAppID = "11111111-1111-4111-8111-111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string                 `json:"query"`
			Variables map[string]interface{} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		// Kind scoping keeps Unified App resolution separate from sibling app types.
		if request.Variables["kind"] != "unified_app" || request.Variables["reference"] != "billing" || request.Variables["version"] != "2.0.0" {
			t.Fatalf("unexpected variables: %#v", request.Variables)
		}
		_, _ = w.Write([]byte(`{"data":{"appReference":{"id":"` + unifiedAppID + `","kind":"app"}}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-key")
	id, err := client.ResolveUnifiedAppReference("billing", "2.0.0")
	if err != nil || id != unifiedAppID {
		t.Fatalf("ResolveUnifiedAppReference = %q, %v", id, err)
	}
}
