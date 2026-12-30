package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/api"
	"github.com/spf13/cobra"
)

// TestServiceImportJSONDiscoverThenApply proves JSON discovery retains the exact receipt consumed by apply --json.
func TestServiceImportJSONDiscoverThenApply(t *testing.T) {
	t.Chdir(t.TempDir())
	startCalls, applyCalls := 0, 0
	var applied map[string]string
	reviewHash := strings.Repeat("a", 64)
	// Serve both boundaries so the test detects accidental replanning or changed review identity.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Only the planned discovery receipt may authorize the subsequent apply request.
		switch r.URL.Path {
		case "/integrations/start":
			startCalls++
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"version":1,"session_id":"session-json","revision":1,"draft_revision":1,"state":"plan_ready","payload":{"plan":{"plan_id":"` + importApplyTestPlanID + `","review_hash":"` + reviewHash + `"}}}`))
		case "/integrations/import/apply":
			applyCalls++
			// A malformed apply request cannot count as a successful round trip.
			if err := json.NewDecoder(r.Body).Decode(&applied); err != nil {
				t.Error(err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "applied", "plan_id": importApplyTestPlanID, "operation_id": importApplyTestPlanID,
				"phase": "complete", "commit_state": "committed", "slug": "widgets", "version": "1.0",
				"service_id":         "22222222-2222-4222-8222-222222222222",
				"service_version_id": "33333333-3333-4333-8333-333333333333",
				"is_new_service":     true, "action": "create_service", "revision": 1,
			})
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	setImportTestAPI(t, server.URL)
	command := &cobra.Command{}
	command.SetContext(t.Context())
	output := &strings.Builder{}
	command.SetOut(output)
	// No receipt flag is supplied: JSON discovery still writes the standard receipt consumed by apply.
	if err := runImportDiscovery(command, importDiscoveryOptions{
		name: "Widgets", slug: "widgets", sourceURL: "https://docs.example.test/api",
		jsonOut: true, timeout: defaultSpecImportTimeout,
	}); err != nil {
		t.Fatal(err)
	}
	receipt, err := readImportPlanReceiptFile(defaultImportReceiptPath)
	// The receipt must bind the exact reviewed response and Engine before apply is attempted.
	if err != nil || receipt.PlanID != importApplyTestPlanID || receipt.ReviewHash != reviewHash || receipt.EngineURL != server.URL {
		t.Fatalf("receipt mismatch: %+v, error: %v", receipt, err)
	}
	output.Reset()
	addJSONOutputFlag(command)
	// Apply JSON is command-local so successful stdout stays one complete committed proof.
	if err := command.Flags().Set(jsonOutputFlag, "true"); err != nil {
		t.Fatal(err)
	}
	// Empty options exercise the same default receipt resolution as plain `service import apply`.
	if err := runImportApply(command, importSpecApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	var appliedResponse api.SpecImportApplyResponse
	// Decoding the entire output rejects any human success text mixed into structured mode.
	if err := json.Unmarshal([]byte(output.String()), &appliedResponse); err != nil {
		t.Fatalf("apply stdout is not a single JSON response: %v", err)
	}
	// The structured success must retain the same receipt-bound operation and durable result identity validated by the client.
	if appliedResponse.OperationID != importApplyTestPlanID || appliedResponse.CommitState != "committed" || appliedResponse.ServiceID == "" || appliedResponse.ServiceVersionID == "" {
		t.Fatalf("apply JSON omitted committed proof: %+v", appliedResponse)
	}
	// A single discovery start and exact review hash prove no fallback replanning occurred.
	if startCalls != 1 || applyCalls != 1 || applied["plan_id"] != importApplyTestPlanID || applied["review_hash"] != reviewHash {
		t.Fatalf("unexpected round trip: starts=%d applies=%d request=%v", startCalls, applyCalls, applied)
	}
}

// TestServiceImportJSONReceiptDestinations keeps explicit output isolated and prevents false success on failed writes.
func TestServiceImportJSONReceiptDestinations(t *testing.T) {
	t.Chdir(t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"version":1,"session_id":"session-json","revision":1,"draft_revision":1,"state":"plan_ready","payload":{"plan":{"plan_id":"plan-1","review_hash":"` + strings.Repeat("b", 64) + `"}}}`))
	}))
	defer server.Close()
	setImportTestAPI(t, server.URL)
	command := &cobra.Command{}
	command.SetContext(t.Context())
	output := &strings.Builder{}
	command.SetOut(output)
	opts := importDiscoveryOptions{
		name: "Widgets", slug: "widgets", sourceURL: "https://docs.example.test/api",
		jsonOut: true, receiptOut: "custom/plan.json", timeout: defaultSpecImportTimeout,
	}
	// A chosen receipt path must remain supported without also changing the default receipt.
	if err := runImportDiscovery(command, opts); err != nil {
		t.Fatal(err)
	}
	_, err := readImportPlanReceiptFile(opts.receiptOut)
	// Verify the custom receipt is readable and well-formed.
	if err != nil {
		t.Fatal(err)
	}
	// Explicit output must not replace an unrelated default receipt.
	if _, err := os.Stat(defaultImportReceiptPath); !os.IsNotExist(err) {
		t.Fatalf("unexpected default receipt: %v", err)
	}
	// A file in place of the state directory deterministically simulates an unwritable receipt destination.
	if err := os.WriteFile(filepath.Dir(filepath.Dir(defaultImportReceiptPath)), []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	opts.receiptOut = ""
	output.Reset()
	// Discovery finish must fail before printing success JSON when its durable receipt cannot be saved.
	if err := runImportDiscovery(command, opts); err == nil {
		t.Fatalf("receipt write failure was hidden: stdout=%q", output.String())
	}
}
