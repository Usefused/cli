package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestResolveResourceReferencesUsesExactEngineFields verifies bucket reference resolution sends exact variables.
func TestResolveResourceReferencesUsesExactEngineFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string                 `json:"query"`
			Variables map[string]interface{} `json:"variables"`
		}
		// The fixture must reject malformed transport before inspecting catalogue semantics.
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		// Exact bucket reference must reach the GraphQL resolver unmodified.
		if request.Variables["reference"] != "company" {
			t.Fatalf("reference = %#v", request.Variables["reference"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"bucketReference":{"id":"bucket-1","kind":"bucket"}}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-key")
	id, err := client.ResolveBucketReference("company")
	// Resolved bucket UUID must be returned cleanly.
	if err != nil || id != "bucket-1" {
		t.Fatalf("ResolveBucketReference = %q, %v", id, err)
	}
}

// TestResolveAppAndFamilyReferencesUseUnifiedNamespace verifies exact app version and family lookups via Engine GraphQL.
func TestResolveAppAndFamilyReferencesUseUnifiedNamespace(t *testing.T) {
	var requests []struct {
		query     string
		variables map[string]interface{}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string                 `json:"query"`
			Variables map[string]interface{} `json:"variables"`
		}
		// Reject malformed GraphQL payloads immediately.
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		requests = append(requests, struct {
			query     string
			variables map[string]interface{}
		}{request.Query, request.Variables})
		// Return distinct fixtures for family vs exact version queries.
		if strings.Contains(request.Query, "appFamilyReference") {
			_, _ = w.Write([]byte(`{"data":{"appFamilyReference":{"id":"family-1","kind":"app"}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"appReference":{"id":"app-1","kind":"app"}}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-key")
	// Resolve an exact versioned app reference.
	if id, err := client.ResolveAppReference("support", "1.2.0"); err != nil || id != "app-1" {
		t.Fatalf("ResolveAppReference = %q, %v", id, err)
	}
	// Resolve an app family reference.
	if id, err := client.ResolveAppFamilyReference("support"); err != nil || id != "family-1" {
		t.Fatalf("ResolveAppFamilyReference = %q, %v", id, err)
	}
	// Resolve an exact UUID app reference without version string.
	if id, err := client.ResolveAppReference("b531e354-126b-458f-920a-2d5aa987bbc3", ""); err != nil || id != "app-1" {
		t.Fatalf("ResolveAppReference UUID = %q, %v", id, err)
	}
	// First request must pass exact name/version variables with no legacy kind filter.
	if len(requests) != 3 || requests[0].variables["kind"] != "" || requests[0].variables["version"] != "1.2.0" {
		t.Fatalf("exact app reference request = %#v", requests)
	}
	// Second request must resolve the app family query with an empty kind variable.
	if requests[1].variables["kind"] != "" || !strings.Contains(requests[1].query, "appFamilyReference") {
		t.Fatalf("family reference request = %#v", requests[1])
	}
	// Third request must pass UUID lookup with empty kind and version variables.
	if requests[2].variables["kind"] != "" || requests[2].variables["version"] != "" {
		t.Fatalf("UUID app reference request = %#v", requests[2])
	}
}

// TestListAppsUsesEngineGraphQL verifies app version listing queries /engine/graphql with explicit kind and pagination.
func TestListAppsUsesEngineGraphQL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string                 `json:"query"`
			Variables map[string]interface{} `json:"variables"`
		}
		// Reject malformed GraphQL requests.
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		// Ensure exact query filter reaches Engine.
		if !strings.Contains(request.Query, "apps(kind: $kind") || request.Variables["kind"] != "unified_app" {
			t.Fatalf("unexpected app request: %#v", request)
		}
		_, _ = w.Write([]byte(`{"data":{"apps":{"total":1,"items":[{"app_family_id":"family-1","app_id":"app-1","name":"billing-ops","version":"1.0.0","kind":"unified_app","status":"active","created_at":"now","selections":[]}]}}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-key")
	page, err := client.ListApps("unified_app", PageOptions{Limit: 10, Offset: 2})
	// Verify decoded app version metadata matches the fixture.
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Kind != "unified_app" || page.Items[0].Status != "active" {
		t.Fatalf("ListApps = %#v, %v", page, err)
	}
}

// TestGetAppUsesExactAppID verifies selection identity and authored auth references use exact GraphQL fields.
func TestGetAppUsesExactAppID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string                 `json:"query"`
			Variables map[string]interface{} `json:"variables"`
		}
		// Reject malformed GraphQL requests.
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		// Verify exact app ID variable is sent.
		if request.Variables["appId"] != "app-1" {
			t.Fatalf("unexpected app ID: %#v", request.Variables)
		}
		// The query must ask Engine for canonical selection fields and public app entries without reviving deleted legacy fields.
		if !strings.Contains(request.Query, "schema_version") ||
			!strings.Contains(request.Query, "auth_ref") ||
			!strings.Contains(request.Query, "entries") ||
			strings.Contains(request.Query, "definition_schema_version") ||
			strings.Contains(request.Query, "generator_version") {
			t.Fatalf("app query does not use the exact v1 AppSummary fields: %s", request.Query)
		}
		_, _ = w.Write([]byte(`{"data":{"app":{"app_family_id":"family-1","app_id":"app-1","name":"support","version":"2.0.0","kind":"unified_app","status":"active","created_at":"now","entries":[{"name":"refundInvoice","description":"Refund an invoice","idempotency":"required","input_optional":false,"input_schema_json":"{\"type\":\"object\",\"required\":[\"invoiceId\"],\"properties\":{\"invoiceId\":{\"type\":\"string\"}}}"}],"selections":[{"service_id":"service-1","service_version_id":"version-1","schema_version":3,"auth_type":"oauth","auth_name":"targetOAuth","auth_ref":"${bucket.auth.source.sourceOAuth}"}]}}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-key")
	app, err := client.GetApp("app-1")
	// Decoding must preserve exact selection references and hydrate exported function input schemas cleanly.
	if err != nil ||
		app.AppID != "app-1" ||
		app.Kind != "unified_app" ||
		len(app.Entries) != 1 ||
		app.Entries[0].Name != "refundInvoice" ||
		app.Entries[0].Idempotency != "required" ||
		app.Entries[0].InputSchema["type"] != "object" ||
		len(app.Selections) != 1 ||
		app.Selections[0].SchemaVersion != AppSelectionSchemaVersion ||
		app.Selections[0].AuthRef != "${bucket.auth.source.sourceOAuth}" {
		t.Fatalf("GetApp = %#v, %v", app, err)
	}
}

// TestAppSelectionJSONUsesSchemaVersion ensures serialized selection payloads emit schema_version rather than retired keys.
func TestAppSelectionJSONUsesSchemaVersion(t *testing.T) {
	encoded, err := json.Marshal(AppSelection{SchemaVersion: AppSelectionSchemaVersion})
	// Fail immediately if marshaling errors unexpectedly.
	if err != nil {
		t.Fatalf("marshal app selection: %v", err)
	}
	// Verify canonical schema_version key appears without legacy fields.
	if !strings.Contains(string(encoded), `"schema_version":3`) || strings.Contains(string(encoded), "definition_schema_version") {
		t.Fatalf("unexpected app selection JSON: %s", encoded)
	}
}

// TestListAppServicesUsesExactAppID confirms app service inspection scopes cleanly to one exact app version ID.
func TestListAppServicesUsesExactAppID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Variables map[string]interface{} `json:"variables"`
		}
		// Reject malformed GraphQL requests.
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		// Verify exact app ID reaches Engine.
		if request.Variables["appId"] != "app-1" {
			t.Fatalf("unexpected app ID: %#v", request.Variables)
		}
		_, _ = w.Write([]byte(`{"data":{"appServices":[{"service_id":"service-1","service_slug":"github","service_name":"GitHub","version":"v1","select_all":false,"endpoint_count":2,"webhook_count":1}]}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-key")
	services, err := client.ListAppServices("app-1")
	// Verify decoded service summary preserves slug and endpoint count.
	if err != nil || len(services) != 1 || services[0].ServiceSlug != "github" || services[0].EndpointCount != 2 {
		t.Fatalf("ListAppServices = %#v, %v", services, err)
	}
}
