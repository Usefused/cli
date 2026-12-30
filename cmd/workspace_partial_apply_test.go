package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// TestWorkspacePartialApplyReportsFailureAndResumesSamePlan proves partial completion is nonzero and never triggers replanning.
func TestWorkspacePartialApplyReportsFailureAndResumesSamePlan(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Recovery must post the same saved plan rather than request fresh version resolution.
		if r.URL.Path != "/workspace/config/apply" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var request map[string]any
		// Reject an invalid fixture or outcome rather than accepting unproven recovery behavior.
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		// Reject an invalid fixture or outcome rather than accepting unproven recovery behavior.
		if request["plan_id"] != "plan-1" || request["source_hash"] != "reviewed-hash" {
			t.Error("recovery changed plan identity")
		}
		calls++
		// The first result includes one successful service and one failed service.
		if calls == 1 {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"status":"partially_applied","plan_id":"plan-1","services":[{"key":"service:a","status":"succeeded"},{"key":"service:b","status":"failed"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"applied","plan_id":"plan-1"}`))
	}))
	defer server.Close()
	client := api.NewClient(server.URL, "test-key")
	cfg := &configfile.ParsedConfig{ConfigKey: "workspace"}
	receipt := planReceipt{PlanID: "plan-1", SourceHash: "reviewed-hash"}
	var result error
	// Capture the real human output to guard against an unconditional success message.
	output := captureStdout(t, func() { result = applyWorkspaceConfig(client, cfg, receipt, &workspaceApplyPayload{}, nil) })
	// Reject an invalid fixture or outcome rather than accepting unproven recovery behavior.
	if result == nil || !strings.Contains(output, "service:a: succeeded") || !strings.Contains(output, "service:b: failed") || strings.Contains(output, "Successfully applied") {
		t.Fatalf("misleading partial output: %q error=%v", output, result)
	}
	// Reusing the same receipt is the complete retry interface; no new flag is necessary.
	output = captureStdout(t, func() { result = applyWorkspaceConfig(client, cfg, receipt, &workspaceApplyPayload{}, nil) })
	// Reject an invalid fixture or outcome rather than accepting unproven recovery behavior.
	if result != nil || !strings.Contains(output, "Successfully applied") || calls != 2 {
		t.Fatalf("resume failed: %q %v calls=%d", output, result, calls)
	}
}

// TestWorkspacePartialRegistryFailure keeps rejected writes and uncertain dispatches distinguishable without rendering upstream prose.
func TestWorkspacePartialRegistryFailure(t *testing.T) {
	for _, tc := range []struct{ status, code, reason, recovery string }{
		{"running", "needs_reconciliation", "registry_timeout", "verify the reviewed Registry changes"},
		{"failed", "visibility_rejected", "registry_http_403", "run service plan again"},
	} {
		// Exercise the same CLI path with both kinds of durable Registry receipts.
		t.Run(tc.status, func(t *testing.T) {
			// Attach an unsafe message to ensure only the trusted token fields reach the terminal.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"status":"partially_applied","plan_id":"plan-1","services":[{"key":"registry","status":"` + tc.status + `","error_code":"` + tc.code + `"}],"error":{"message":"private-body","request_id":"engine/example-123","phase":"set_service_version_private","details":{"reason":"` + tc.reason + `","service_id":"daec241e-b042-43c1-abd4-ddf7e3543a93","service_version_id":"14d305bf-924d-4dc5-b963-faa35262e04b"}}}`))
			}))
			defer server.Close()
			client := api.NewClient(server.URL, "test-key")
			var err error
			// Capture the command's real output as well as its non-success exit path.
			output := captureStdout(t, func() {
				err = applyWorkspaceConfig(client, &configfile.ParsedConfig{ConfigKey: "workspace"}, planReceipt{PlanID: "plan-1", SourceHash: "reviewed"}, &workspaceApplyPayload{}, nil)
			})
			// Operators need the target, cause and appropriate next step without any raw failure body.
			if err == nil || !strings.Contains(err.Error(), tc.recovery) ||
				!strings.Contains(output, "engine/example-123") || !strings.Contains(output, tc.reason) ||
				!strings.Contains(output, "set_service_version_private") || !strings.Contains(output, "14d305bf-924d-4dc5-b963-faa35262e04b") || strings.Contains(output+err.Error(), "private-body") {
				t.Fatalf("unexpected recovery output %q err=%v", output, err)
			}
		})
	}
}

// captureStdout temporarily redirects os.Stdout so tests can inspect direct fmt.Print output safely.
func captureStdout(t *testing.T, run func()) string {
	t.Helper()
	oldStdout := os.Stdout
	reader, writer, err := os.Pipe()
	// Pipe setup failure invalidates stdout assertions immediately.
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	t.Cleanup(func() { os.Stdout = oldStdout })
	run()
	// Restore stdout before draining the pipe so subsequent test logs work normally.
	os.Stdout = oldStdout
	_ = writer.Close()
	data, err := io.ReadAll(reader)
	// Read failure means captured output is incomplete.
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
