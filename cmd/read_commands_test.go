package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestBucketListUsesPagedEngineGraphQL verifies bucket listing passes limit/offset directly to Engine GraphQL.
func TestBucketListUsesPagedEngineGraphQL(t *testing.T) {
	var sawPath string
	var sawVariables map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPath = r.URL.Path
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		// Reject malformed GraphQL payloads before inspecting variables.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode graphql body: %v", err)
		}
		// Bucket listing must use Engine's bounded page query.
		if !strings.Contains(body.Query, "bucketSummaryPage") {
			t.Fatalf("expected bucketSummaryPage query, got %s", body.Query)
		}
		sawVariables = body.Variables
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"bucketSummaryPage":{"total":2,"items":[{"id":"bucket-1","workspace_id":"ws-1","name":"prod","is_default":true,"secret_count":3,"value_count":1,"created_at":"2026-07-21T00:00:00Z","updated_at":"2026-07-21T00:00:00Z"}]}}}`))
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "list", "--limit", "1", "--offset", "1"})
	// Engine GraphQL endpoint owns bucket summary reads.
	if sawPath != "/engine/graphql" {
		t.Fatalf("expected /engine/graphql, got %s", sawPath)
	}
	// Pagination bounds must pass through unmodified.
	if sawVariables["limit"] != float64(1) || sawVariables["offset"] != float64(1) {
		t.Fatalf("unexpected variables: %#v", sawVariables)
	}
	// Human table must display default marker, ID, and column headers.
	if !strings.Contains(out, "prod (default)") || !strings.Contains(out, "bucket-1") || !strings.Contains(out, "NAME") {
		t.Fatalf("unexpected output: %q", out)
	}
}

// TestServiceOperationsSearchUsesServerPagination verifies Registry operation searches forward server-side pagination bounds.
func TestServiceOperationsSearchUsesServerPagination(t *testing.T) {
	var sawSearchVars map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		// Reject malformed GraphQL requests immediately.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode graphql body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		// Dispatch between exact service lookup and paginated operation search.
		switch {
		case strings.Contains(body.Query, "GetServiceInfo"):
			_, _ = w.Write([]byte(`{"data":{"service":{"id":"svc-1","name":"GitHub","slug":"github","base_url":"https://api.github.test","provider":null,"is_owner":true,"servers":[],"auth_configs":[]}}}`))
		case strings.Contains(body.Query, "searchEndpoints"):
			sawSearchVars = body.Variables
			_, _ = w.Write([]byte(`{"data":{"searchEndpoints":[{"id":"ep-1","name":"issuesList","path":"/issues","method":"GET","description":"","service_id":"svc-1"}]}}`))
		default:
			t.Fatalf("unexpected query: %s", body.Query)
		}
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"service", "operation", "list", "--registry", "github", "--search", "issue", "--limit", "5", "--offset", "10"})
	// Search query and pagination bounds must be sent to Registry.
	if sawSearchVars["limit"] != float64(5) || sawSearchVars["offset"] != float64(10) || sawSearchVars["q"] != "issue" {
		t.Fatalf("unexpected search variables: %#v", sawSearchVars)
	}
	// Operation name and path must render in output.
	if !strings.Contains(out, "issuesList") || !strings.Contains(out, "/issues") {
		t.Fatalf("unexpected output: %q", out)
	}
}

// TestWorkspaceServiceOperationsUsesServerPaginationWithoutQuery verifies workspace operation listing stays server-paginated.
func TestWorkspaceServiceOperationsUsesServerPaginationWithoutQuery(t *testing.T) {
	var sawSearchVars map[string]any
	// Serve the bounded membership response while preserving this fixture's command-specific checks.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		// Reject malformed GraphQL requests immediately.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode graphql body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		// Dispatch across exact service lookup, workspace membership, and endpoint search.
		switch {
		case strings.Contains(body.Query, "GetServiceInfo"):
			_, _ = w.Write([]byte(`{"data":{"service":{"id":"svc-1","name":"GitHub","slug":"github","base_url":"https://api.github.test","provider":null,"is_owner":true,"servers":[],"auth_configs":[]}}}`))
		case strings.Contains(body.Query, "WorkspaceServices"):
			_, _ = w.Write([]byte(`{"data":{"workspaceServicePage":{"data":[{"service_id":"svc-1","service_name":"GitHub","service_slug":"github","version":"v1","enabled_versions":[{"service_version_id":"version-1","version":"v1","status":"active"}]}],"total":1}}}`))
		case strings.Contains(body.Query, "searchEndpoints"):
			sawSearchVars = body.Variables
			_, _ = w.Write([]byte(`{"data":{"searchEndpoints":[{"id":"ep-1","name":"issuesList","path":"/issues","method":"GET","description":"","service_id":"svc-1"}]}}`))
		default:
			t.Fatalf("unexpected query: %s", body.Query)
		}
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"service", "operation", "list", "github", "--version", "v1", "--limit", "5", "--offset", "10"})
	// Unfiltered workspace reads must pass an empty query alongside limit and offset.
	if sawSearchVars["limit"] != float64(5) || sawSearchVars["offset"] != float64(10) || sawSearchVars["q"] != "" {
		t.Fatalf("unexpected unfiltered pagination variables: %#v", sawSearchVars)
	}
	// Operation name and path must render in output.
	if !strings.Contains(out, "issuesList") || !strings.Contains(out, "/issues") {
		t.Fatalf("unexpected output: %q", out)
	}
}

// TestSecretListUsesBucketScopedPagination verifies bucket secret listing returns metadata only without secret values.
func TestSecretListUsesBucketScopedPagination(t *testing.T) {
	const bucketID = "11111111-1111-4111-8111-111111111111"
	var sawVariables map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		// Reject malformed GraphQL requests immediately.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode graphql body: %v", err)
		}
		// Secret listing must use Engine's metadata-only query.
		if !strings.Contains(body.Query, "secretMetaPage") {
			t.Fatalf("expected secretMetaPage query, got %s", body.Query)
		}
		sawVariables = body.Variables
		_, _ = w.Write([]byte(`{"data":{"secretMetaPage":{"total":1,"items":[{"id":"secret-1","bucket_id":"` + bucketID + `","service_id":"svc-1","key_name":"Authorization","credential_type":"bearer","expires_at":"","created_at":"2026-08-01T00:00:00Z","updated_at":"2026-08-01T00:00:00Z"}]}}}`))
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "show", bucketID, "--secrets", "--limit", "5", "--offset", "10"})
	// Bucket ID and pagination bounds must be forwarded faithfully.
	if sawVariables["bucketId"] != bucketID || sawVariables["limit"] != float64(5) || sawVariables["offset"] != float64(10) {
		t.Fatalf("unexpected variables: %#v", sawVariables)
	}
	// Metadata output displays key names without ever leaking plaintext secret values.
	if !strings.Contains(out, "Authorization") || strings.Contains(out, "value") {
		t.Fatalf("unexpected secret metadata output: %q", out)
	}
}

// TestAppVersionsUsesEnginePaginationAndUnifiedAppKind verifies version listing is fixed to kind: unified_app.
func TestAppVersionsUsesEnginePaginationAndUnifiedAppKind(t *testing.T) {
	var sawVariables map[string]any
	server := httptest.NewServer(appVersionsTestHandler(t, &sawVariables))
	defer server.Close()

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"app", "versions", "list", "--limit", "10", "--offset", "20"})
	// Clean v1 version listing must always pass kind: unified_app and preserve bounds.
	if sawVariables["limit"] != float64(10) || sawVariables["offset"] != float64(20) || sawVariables["kind"] != "unified_app" {
		t.Fatalf("unexpected variables: %#v", sawVariables)
	}
	// Human output displays public app/version identities and status without legacy transport URLs.
	if !strings.Contains(out, "billing") || !strings.Contains(out, "app-1") || !strings.Contains(out, "family-1") ||
		!strings.Contains(out, "APP_ID") || !strings.Contains(out, "VERSION_ID") || !strings.Contains(out, "active") {
		t.Fatalf("unexpected output: %q", out)
	}
}

// appVersionsTestHandler serves one bounded Engine apps query fixture for Capability App versions.
func appVersionsTestHandler(t *testing.T, sawVariables *map[string]any) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeGraphQLTestRequest(t, r)
		// Version listing must query the paginated apps GraphQL resolver.
		if !strings.Contains(body.Query, "apps(kind: $kind") {
			t.Fatalf("expected apps query, got %s", body.Query)
		}
		*sawVariables = body.Variables
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"apps":{"total":1,"items":[{"app_family_id":"family-1","app_id":"app-1","name":"billing","version":"1.0.0","kind":"unified_app","status":"active","stable":true,"stable_version_id":"app-1","created_at":"2026-07-21T00:00:00Z","selections":[]}]}}}`))
	})
}

// TestAppShowUsesPublicIDLabels verifies `app show` displays public identity fields without internal family terminology.
func TestAppShowUsesPublicIDLabels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeGraphQLTestRequest(t, r)
		// The first GraphQL read resolves the human name@version reference.
		if strings.Contains(body.Query, "appReference") {
			// Exact name@version resolution must carry both reference and version without legacy kind values.
			if body.Variables["reference"] != "billing" || body.Variables["version"] != "1.0.0" {
				t.Fatalf("unexpected app reference variables: %#v", body.Variables)
			}
			_, _ = w.Write([]byte(`{"data":{"appReference":{"id":"version-1","kind":"app"}}}`))
			return
		}
		// The detail read must remain bound to the resolved immutable ID.
		if body.Variables["appId"] != "version-1" {
			t.Fatalf("unexpected app version lookup: %#v", body.Variables)
		}
		_, _ = w.Write([]byte(`{"data":{"app":{"app_family_id":"app-1","app_id":"version-1","name":"billing","version":"1.0.0","kind":"unified_app","status":"active","created_at":"now","selections":[]}}}`))
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"app", "show", "billing@1.0.0"})
	for _, expected := range []string{"name:\tbilling", "kind:\tunified_app", "app_id:\tapp-1", "version_id:\tversion-1"} {
		// Public identity labels must all be visible.
		if !strings.Contains(out, expected) {
			t.Fatalf("app show output %q is missing %q", out, expected)
		}
	}
	// Internal family terminology must not leak through the human command surface.
	if strings.Contains(out, "family_id") {
		t.Fatalf("app show exposes internal family terminology: %q", out)
	}
}

// TestAppDeactivateResolvesExactVersionAndDeletes verifies `app deactivate` resolves name@version before DELETE /apps/{id}/.
func TestAppDeactivateResolvesExactVersionAndDeletes(t *testing.T) {
	var sawResolution, sawDeactivate bool
	server := httptest.NewServer(appDeactivateTestHandler(t, &sawResolution, &sawDeactivate))
	defer server.Close()

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"app", "deactivate", "billing@1.0.0"})
	// Both exact resolution and DELETE must execute cleanly.
	if !sawResolution || !sawDeactivate || !strings.Contains(out, "Deactivated app version version-1") {
		t.Fatalf("app deactivate = resolution:%t deactivate:%t output:%q", sawResolution, sawDeactivate, out)
	}
}

// TestAppShowRejectsFloatingNameWithoutVersion verifies bare names without @version fail locally before hitting Engine.
func TestAppShowRejectsFloatingNameWithoutVersion(t *testing.T) {
	out := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", []string{"app", "show", "billing"})
	// Exact version validation must reject floating family names locally.
	if !strings.Contains(out, "name@version") {
		t.Fatalf("unexpected app show validation error: %q", out)
	}
}

// appDeactivateTestHandler enforces exact reference resolution followed by DELETE /apps/{id}/.
func appDeactivateTestHandler(t *testing.T, sawResolution, sawDeactivate *bool) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Resolution and deletion are the only routes admitted by app deactivate.
		switch r.URL.Path {
		case "/engine/graphql":
			body := decodeGraphQLTestRequest(t, r)
			// Verify name and version are resolved cleanly without legacy delivery kinds.
			if body.Variables["reference"] != "billing" || body.Variables["version"] != "1.0.0" || body.Variables["kind"] != "" {
				t.Fatalf("unexpected app reference variables: %#v", body.Variables)
			}
			*sawResolution = true
			_, _ = w.Write([]byte(`{"data":{"appReference":{"id":"version-1","kind":"app"}}}`))
		case "/apps/version-1/":
			// Deactivation is destructive and must use DELETE exclusively.
			if r.Method != http.MethodDelete {
				t.Fatalf("unexpected app deactivate method: %s", r.Method)
			}
			*sawDeactivate = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected app deactivate request: %s %s", r.Method, r.URL.Path)
		}
	})
}

// graphQLTestRequest captures the JSON request shape sent to Engine and Registry GraphQL endpoints.
type graphQLTestRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

// decodeGraphQLTestRequest decodes a GraphQL request body or fails the test immediately.
func decodeGraphQLTestRequest(t *testing.T, request *http.Request) graphQLTestRequest {
	t.Helper()
	var body graphQLTestRequest
	// Invalid GraphQL JSON invalidates test assertions immediately.
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		t.Fatalf("decode graphql body: %v", err)
	}
	return body
}
