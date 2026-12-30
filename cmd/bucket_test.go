package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestBucketInitCreatesBucketOnEngine verifies `fused-cli bucket init <bucket-name>` creates a bucket directly on Engine.
func TestBucketInitCreatesBucketOnEngine(t *testing.T) {
	var createdName string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Bucket initialization calls the existing Engine bucket creation endpoint directly.
		if r.Method != http.MethodPost || r.URL.Path != "/workspace/buckets" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		createdName = body["name"]
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"11111111-1111-4111-8111-111111111111","name":"staging"}`))
	}))
	defer server.Close()

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "init", "staging"})
	// Confirmation must echo the created bucket name cleanly.
	if createdName != "staging" || !strings.Contains(out, `Bucket "staging" created.`) {
		t.Fatalf("createdName=%q out=%q", createdName, out)
	}
}

// TestBucketShowViewsAndGuardrails verifies summary, --services, --connections, --secrets, and --values modes
// as well as local flag-combination guardrails.
func TestBucketShowViewsAndGuardrails(t *testing.T) {
	const bucketID = "11111111-1111-4111-8111-111111111111"
	const serviceID = "22222222-2222-4222-8222-222222222222"

	var sawQueries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := decodeGraphQLTestRequest(t, r)
		// Route each bucket show view to its exact Engine or Registry GraphQL response.
		switch {
		case strings.Contains(body.Query, "bucketSummary("):
			sawQueries = append(sawQueries, "summary")
			_, _ = w.Write([]byte(`{"data":{"bucketSummary":{"id":"` + bucketID + `","name":"prod","secret_count":2,"value_count":3,"created_at":"2026-07-21T00:00:00Z"}}}`))
		case strings.Contains(body.Query, "bucketServicePage"):
			sawQueries = append(sawQueries, "services")
			_, _ = w.Write([]byte(`{"data":{"bucketServicePage":{"total":1,"items":[{"service_id":"` + serviceID + `","service_name":"stripe","secret_count":1,"value_count":2,"application_credential_count":1,"connected_user_count":4}]}}}`))
		case strings.Contains(body.Query, "GetServiceInfo"):
			_, _ = w.Write([]byte(`{"data":{"service":{"id":"` + serviceID + `"}}}`))
		case strings.Contains(body.Query, "authConnectionPage"):
			sawQueries = append(sawQueries, "connections")
			// Connection filters must forward resolved service IDs and end-user filter to Engine.
			if body.Variables["endUserRef"] != "user_123" {
				t.Errorf("unexpected endUserRef: %#v", body.Variables)
			}
			_, _ = w.Write([]byte(`{"data":{"authConnectionPage":{"total":1,"items":[{"id":"conn-1","end_user_ref":"user_123","service_id":"` + serviceID + `","service_version_id":"ver-1","auth_type":"oauth","auth_name":"oauth2","refresh_state":"healthy"}]}}}`))
		case strings.Contains(body.Query, "secretMetaPage"):
			sawQueries = append(sawQueries, "secrets")
			_, _ = w.Write([]byte(`{"data":{"secretMetaPage":{"total":1,"items":[{"id":"sec-1","service_id":"` + serviceID + `","key_name":"Authorization","credential_type":"bearer","exportable":false}]}}}`))
		case strings.Contains(body.Query, "bucketValuePage"):
			sawQueries = append(sawQueries, "values")
			_, _ = w.Write([]byte(`{"data":{"bucketValuePage":{"total":1,"items":[{"service_id":"` + serviceID + `","key_name":"X-Region","location":"header","value":"eu"}]}}}`))
		default:
			t.Fatalf("unexpected query: %s", body.Query)
		}
	}))
	defer server.Close()

	// 1. Default summary view.
	summaryOut := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "show", bucketID})
	if !strings.Contains(summaryOut, "name:\tprod") || !strings.Contains(summaryOut, "secrets:\t2") {
		t.Fatalf("summary output = %q", summaryOut)
	}
	// 2. --services view.
	servicesOut := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "show", bucketID, "--services"})
	if !strings.Contains(servicesOut, "stripe") || !strings.Contains(servicesOut, "OAUTH_APPS") {
		t.Fatalf("services output = %q", servicesOut)
	}
	// 3. --connections view with --service and --user filters.
	connsOut := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "show", bucketID, "--connections", "--service", "stripe", "--user", "user_123"})
	if !strings.Contains(connsOut, "user_123") || !strings.Contains(connsOut, "healthy") {
		t.Fatalf("connections output = %q", connsOut)
	}
	// 4. --secrets view (metadata only).
	secretsOut := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "show", bucketID, "--secrets"})
	if !strings.Contains(secretsOut, "Authorization") || !strings.Contains(secretsOut, "EXPORTABLE") {
		t.Fatalf("secrets output = %q", secretsOut)
	}
	// 5. --values view.
	valuesOut := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "show", bucketID, "--values"})
	if !strings.Contains(valuesOut, "X-Region") || !strings.Contains(valuesOut, "header") {
		t.Fatalf("values output = %q", valuesOut)
	}
	// Verify every view ran in sequence without leaking view flags across invocations.
	if got := strings.Join(sawQueries, ","); got != "summary,services,connections,secrets,values" {
		t.Fatalf("saw queries = %q", got)
	}

	// 6. Local guardrails fail closed before contacting Engine.
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "conflicting view flags",
			args: []string{"bucket", "show", bucketID, "--services", "--connections"},
			want: "pass at most one of --services, --connections, --secrets, or --values",
		},
		{
			name: "service filter without --connections",
			args: []string{"bucket", "show", bucketID, "--services", "--service", "stripe"},
			want: "--service and --user require --connections",
		},
		{
			name: "user filter without --connections",
			args: []string{"bucket", "show", bucketID, "--user", "user_123"},
			want: "--service and --user require --connections",
		},
		{
			name: "pagination flags on singleton summary",
			args: []string{"bucket", "show", bucketID, "--limit", "5"},
			want: "--limit and --offset require one of --services, --connections, --secrets, or --values",
		},
	} {
		// Every invalid flag combination must fail locally without hitting Engine.
		t.Run(tc.name, func(t *testing.T) {
			msg := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", tc.args)
			if !strings.Contains(msg, tc.want) {
				t.Fatalf("args %v error = %q, want %q", tc.args, msg, tc.want)
			}
		})
	}
}

// TestBucketServiceRemoveAndFlagGuardrails verifies `bucket remove --service` handles both
// provider credentials (--type secret) and service values (--type value), and rejects invalid flag combos locally.
func TestBucketServiceRemoveAndFlagGuardrails(t *testing.T) {
	const bucketID = "11111111-1111-4111-8111-111111111111"
	const serviceID = "22222222-2222-4222-8222-222222222222"

	var deletedPaths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/graphql":
			_, _ = w.Write([]byte(`{"data":{"service":{"id":"` + serviceID + `"}}}`))
		case r.Method == http.MethodDelete:
			deletedPaths = append(deletedPaths, r.URL.Path+"?"+r.URL.RawQuery)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	// Default --type secret with --service removes a provider credential (replaces `bucket credential delete`).
	credOut := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "remove", "api_key", "--service", "github", "--bucket", bucketID})
	if !strings.Contains(credOut, "removed 1 credential entry(s)") {
		t.Fatalf("credential remove output = %q", credOut)
	}
	// --type value with --service removes a service-scoped non-secret value (replaces `bucket value delete`).
	valOut := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "remove", "X-Region", "--service", "github", "--type", "value", "--bucket", bucketID})
	if !strings.Contains(valOut, "removed 1 value entry(s)") {
		t.Fatalf("value remove output = %q", valOut)
	}
	if len(deletedPaths) != 2 || !strings.Contains(deletedPaths[0], "/secrets") || !strings.Contains(deletedPaths[1], "/values") {
		t.Fatalf("deleted paths = %v", deletedPaths)
	}

	// Invalid flag combinations on set/get/remove fail closed before any network call.
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "set --location without --service",
			args: []string{"bucket", "set", "X-Region=eu", "--location", "header"},
			want: "--location requires --service",
		},
		{
			name: "set --type value without --service",
			args: []string{"bucket", "set", "X-Region=eu", "--type", "value"},
			want: "--type value requires --service and --location",
		},
		{
			name: "set --service without --location",
			args: []string{"bucket", "set", "X-Region=eu", "--service", "github"},
			want: "--location is required with --service",
		},
		{
			name: "set --type env with --exportable",
			args: []string{"bucket", "set", "REGION=eu", "--type", "env", "--exportable"},
			want: "--expires-at and --exportable are only valid with --type secret",
		},
		{
			name: "get with unsupported --type",
			args: []string{"bucket", "get", "REGION", "--type", "value"},
			want: "--type must be secret, env, or cert",
		},
		{
			name: "remove --type value without --service",
			args: []string{"bucket", "remove", "X-Region", "--type", "value"},
			want: "--type value requires --service",
		},
		{
			name: "remove --service with --type env",
			args: []string{"bucket", "remove", "X-Region", "--service", "github", "--type", "env"},
			want: "--service supports only --type secret (provider credential) or --type value",
		},
	} {
		// Each invalid flag combination must fail locally without contacting Engine.
		t.Run(tc.name, func(t *testing.T) {
			msg := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", tc.args)
			if !strings.Contains(msg, tc.want) {
				t.Fatalf("args %v error = %q, want %q", tc.args, msg, tc.want)
			}
		})
	}
}
