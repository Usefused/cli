package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestAppFamilyReferenceMissingNamesTheApp keeps absent Capability Apps actionable without disclosing hidden resources.
func TestAppFamilyReferenceMissingNamesTheApp(t *testing.T) {
	// An authoritative missing result is the only basis for missing-app guidance.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"appFamilyReference":null},"errors":[{"message":"resource was not found","extensions":{"code":"FUSED_RESOURCE_NOT_FOUND"}}]}`))
	}))
	defer server.Close()
	client := NewClient(server.URL, "fixture-key")
	id, err := client.ResolveAppFamilyReference("billing-ops")
	var apiErr *APIError
	// No opaque identity may survive a rejected resolution.
	if id != "" || !errors.As(err, &apiErr) || apiErr.Code != "resource_not_found" {
		t.Fatalf("resolution = %q, %v", id, err)
	}
	// Permission-filtered absence must guide operators to `fused-cli app list`.
	if !strings.Contains(apiErr.Message, `App "billing-ops"`) || !strings.Contains(apiErr.Message, "not accessible") || !strings.Contains(apiErr.Remediation, "fused-cli app list") {
		t.Fatalf("missing-app diagnostic = %v", err)
	}
}

// TestAppFamilyReferenceRejectsIncompleteSuccess prevents null identities from propagating as valid IDs.
func TestAppFamilyReferenceRejectsIncompleteSuccess(t *testing.T) {
	// A malformed success is not proof that the target app is missing.
	for _, body := range []string{`{"data":{"appFamilyReference":null}}`, `{"data":{}}`, `{"data":{"appFamilyReference":{"kind":"app_family"}}}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		id, err := NewClient(server.URL, "fixture-key").ResolveAppFamilyReference("missing")
		server.Close()
		// Preserve the response-shape failure instead of inventing a not-found result.
		if id != "" || err != errGraphQLDataMalformed {
			t.Fatalf("incomplete resolution = %q, %v", id, err)
		}
	}
}

// TestAppFamilyReferenceErrorsPreserveFailuresAndRedactNames prevents unsafe guidance or input echo.
func TestAppFamilyReferenceErrorsPreserveFailuresAndRedactNames(t *testing.T) {
	// Authentication, permission, ambiguity, and transport failures remain their own errors.
	for _, err := range []error{errors.New("transport unavailable"), &APIError{Code: "permission_denied"}, errGraphQLResourceAmbiguous} {
		// Non-not-found errors must pass through untouched rather than being rewritten as missing apps.
		if got := appFamilyReferenceError(err, "missing", ""); got != err {
			t.Fatalf("failure changed: %v", got)
		}
	}
	// Terminal and credential-shaped names must not be reflected in the public error.
	for _, name := range []string{"fsk_secret", "fused-tok-secret", "\x1b[31mforged", "hidden\u202ename"} {
		// Secret-like or terminal-escape input must be redacted from human error messages.
		if got := appFamilyReferenceError(errGraphQLResourceNotFound, name, ""); strings.Contains(got.Error(), name) {
			t.Fatalf("unsafe reference echoed: %v", got)
		}
	}
}
