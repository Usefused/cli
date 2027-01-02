package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestLogsCommandMetadataAndFullPayloadFlow verifies that `fused-cli logs <execution-id>`:
//   - fetches metadata without requesting payloads by default,
//   - fetches and pretty-prints input/output when --full is passed,
//   - surfaces an actionable permission error when --full is denied with HTTP 403,
//   - supports --json output, invalid UUID rejection, and missing execution handling.
func TestLogsCommandMetadataAndFullPayloadFlow(t *testing.T) {
	execID := uuid.New().String()
	grantID := uuid.New().String()
	bucketID := uuid.New().String()
	tokenID := uuid.New().String()
	principalID := uuid.New().String()

	var (
		payloadDenied bool
		payloadCalled bool
		metaMissing   bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Route only Engine GraphQL POST calls for this test server.
		if r.URL.Path != "/engine/graphql" && r.URL.Path != "/graphql" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Serve executionLogPayload with optional simulated 403 permission denial.
		if strings.Contains(req.Query, "executionLogPayload") {
			payloadCalled = true
			if payloadDenied {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    "permission_denied",
						"message": "missing permission execution.payload.read",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"executionLogPayload": map[string]any{
						"execution_id": execID,
						"input_json":   `{"limit":5}`,
						"output_json":  `{"data":[{"id":"cus_123"}]}`,
					},
				},
			})
			return
		}
		// Serve executionLog metadata or null when simulating a missing ID.
		if metaMissing {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"executionLog": nil,
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"executionLog": map[string]any{
					"execution_id":    execID,
					"operation":       "stripe:GetCustomers",
					"kind":            "service",
					"version":         "2026-09-30",
					"transport":       "runtime",
					"service_slug":    "stripe",
					"status":          "completed",
					"status_code":     200,
					"attempt":         1,
					"principal_id":    principalID,
					"grant_id":        grantID,
					"grant_name":      "billing-agent",
					"token_id":        tokenID,
					"bucket_id":       bucketID,
					"bucket_name":     "prod",
					"error_retryable": false,
					"has_input":               true,
					"has_output":              true,
					"action_required_type":    "oauth_connect",
					"action_required_reason":  "connection_required",
					"action_required_service": "github",
					"created_at":              "2026-12-31T10:00:00Z",
					"completed_at":    "2026-12-31T10:00:00.125Z",
					"latency_ms":      125,
				},
			},
		})
	}))
	defer srv.Close()

	origURL, origKey := EngineURL, APIKey
	EngineURL = srv.URL
	APIKey = "fsk_test_key"
	defer func() {
		EngineURL = origURL
		APIKey = origKey
		logsShowFull = false
		logsJSONOut = false
	}()

	// runLogs invokes logsCmd directly with fresh output buffers and returns stdout + error.
	runLogs := func(full, asJSON bool, arg string) (string, error) {
		t.Helper()
		payloadCalled = false
		logsShowFull = full
		logsJSONOut = asJSON
		var buf bytes.Buffer
		logsCmd.SetOut(&buf)
		logsCmd.SetErr(&buf)
		err := runLogsShow(logsCmd, arg)
		return buf.String(), err
	}

	// 1. Metadata-only lookup omits raw payloads and never calls executionLogPayload.
	out, err := runLogs(false, false, execID)
	if err != nil {
		t.Fatalf("metadata logs failed: %v", err)
	}
	if payloadCalled {
		t.Fatal("metadata-only lookup must not query executionLogPayload")
	}
	for _, want := range []string{execID, "stripe:GetCustomers", "billing-agent (" + grantID + ")", "prod (" + bucketID + ")", "captured (hidden)", "--full", "Action Required", "oauth_connect", "connection_required", "github"} {
		if !strings.Contains(out, want) {
			t.Fatalf("metadata output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "cus_123") {
		t.Fatalf("metadata-only output unexpectedly leaked response payload:\n%s", out)
	}

	// 2. --full fetches and pretty-prints input and output JSON.
	out, err = runLogs(true, false, execID)
	if err != nil {
		t.Fatalf("--full logs failed: %v", err)
	}
	if !payloadCalled || !strings.Contains(out, `"cus_123"`) || !strings.Contains(out, `"limit": 5`) {
		t.Fatalf("--full output missing expected payloads:\n%s", out)
	}

	// 3. --full denied with 403 returns an actionable permission error mentioning execution.payload.read.
	payloadDenied = true
	_, err = runLogs(true, false, execID)
	if err == nil || !strings.Contains(err.Error(), "execution.payload.read") {
		t.Fatalf("expected execution.payload.read permission error, got: %v", err)
	}
	payloadDenied = false

	// 4. --json emits valid JSON containing record + payload when --full is enabled.
	out, err = runLogs(true, true, execID)
	if err != nil {
		t.Fatalf("--full --json failed: %v", err)
	}
	var env logsJSONEnvelope
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, out)
	}
	if env.Record == nil || env.Record.ExecutionID != execID || env.Payload == nil || env.Payload.OutputJSON == nil {
		t.Fatalf("unexpected JSON envelope: %#v", env)
	}

	// 5. Invalid UUID fails locally without querying Engine.
	if _, err := runLogs(false, false, "not-a-uuid"); err == nil || !strings.Contains(err.Error(), "valid UUID") {
		t.Fatalf("expected invalid UUID error, got: %v", err)
	}

	// 6. Missing execution ID returns a clear not-found error.
	metaMissing = true
	if _, err := runLogs(false, false, execID); err == nil || !strings.Contains(err.Error(), "was not found") {
		t.Fatalf("expected not-found error, got: %v", err)
	}
}
