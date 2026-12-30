package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// cloudImportTestCapture records headers and payload flags received by the mock Engine discovery and apply endpoints.
type cloudImportTestCapture struct {
	startTargetHeader string
	applyTargetHeader string
	startIsPublic     *bool
	startSourceMode   string
}

// newMockCloudImportServer serves deterministic docs-discovery and apply responses while recording Cloud routing headers.
func newMockCloudImportServer(t *testing.T, planUUID string, capture *cloudImportTestCapture) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Route mock requests by path so discovery start and apply independently verify Cloud header propagation.
		switch r.URL.Path {
		case "/integrations/start":
			capture.startTargetHeader = r.Header.Get("X-Fused-Registry-Target")
			var body struct {
				IsPublic   *bool  `json:"is_public"`
				SourceMode string `json:"source_mode"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			capture.startIsPublic = body.IsPublic
			capture.startSourceMode = body.SourceMode
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"version":1,"session_id":"session-cloud","revision":1,"draft_revision":1,"state":"plan_ready","payload":{"plan":{"plan_id":"` + planUUID + `","review_hash":"` + strings.Repeat("a", 64) + `"}}}`))
		case "/integrations/import/apply":
			capture.applyTargetHeader = r.Header.Get("X-Fused-Registry-Target")
			_, _ = w.Write([]byte(`{"status":"applied","plan_id":"` + planUUID + `","operation_id":"` + planUUID + `","phase":"complete","commit_state":"committed","service_id":"22222222-2222-2222-2222-222222222222","service_version_id":"33333333-3333-3333-3333-333333333333","slug":"linear","is_new_service":true,"action":"create_service","version":"1.0.0","revision":1}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// TestServiceImportDiscoverCloudFlagAndReceiptReplay verifies --cloud public defaulting, docs-only source_mode,
// Cloud header routing, and receipt replay on `service import apply`.
func TestServiceImportDiscoverCloudFlagAndReceiptReplay(t *testing.T) {
	tmpDir := t.TempDir()
	receiptFile := filepath.Join(tmpDir, "import.plan.json")

	const planUUID = "11111111-1111-1111-1111-111111111111"
	var capture cloudImportTestCapture
	server := newMockCloudImportServer(t, planUUID, &capture)
	defer server.Close()

	t.Setenv("FUSED_ENGINE_URL", server.URL)
	t.Setenv("FUSED_API_KEY", "fsk_test_key")

	var out bytes.Buffer
	discoverCmd := &cobra.Command{}
	discoverCmd.SetContext(t.Context())
	discoverCmd.SetOut(&out)
	discoverCmd.SetErr(&out)

	// Discovery with --cloud must transmit X-Fused-Registry-Target: cloud, source_mode="docs", and is_public=true.
	if err := runImportDiscovery(discoverCmd, importDiscoveryOptions{
		name: "Linear", slug: "linear", sourceURL: "https://docs.linear.app/api",
		cloud: true, receiptOut: receiptFile, timeout: defaultSpecImportTimeout,
	}); err != nil {
		t.Fatalf("runImportDiscovery(--cloud) failed: %v", err)
	}
	assertCloudDiscoveryAndReceiptReplay(t, receiptFile, &out, &capture)
}

// assertCloudDiscoveryAndReceiptReplay checks recorded discovery state and verifies apply replays the receipt's Cloud target.
func assertCloudDiscoveryAndReceiptReplay(t *testing.T, receiptFile string, out *bytes.Buffer, capture *cloudImportTestCapture) {
	t.Helper()
	// Starting discovery with --cloud must transmit the explicit Cloud Registry target header.
	if capture.startTargetHeader != "cloud" {
		t.Fatalf("expected X-Fused-Registry-Target=cloud on discovery start, got %q", capture.startTargetHeader)
	}
	// Docs-only `service import discover` must always send source_mode="docs".
	if capture.startSourceMode != "docs" {
		t.Fatalf("expected source_mode=docs, got %q", capture.startSourceMode)
	}
	// Using --cloud must default is_public=true in the discovery request payload.
	if capture.startIsPublic == nil || !*capture.startIsPublic {
		t.Fatalf("expected --cloud to default is_public=true, got %v", capture.startIsPublic)
	}
	receipt, err := readImportPlanReceiptFile(receiptFile)
	// Receipt persistence must succeed so apply can replay the exact Registry target.
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	// The durable receipt must preserve registry_target=cloud for follow-up apply and status commands.
	if receipt.RegistryTarget != "cloud" {
		t.Fatalf("expected receipt registry_target=cloud, got %q", receipt.RegistryTarget)
	}
	applyCmd := &cobra.Command{}
	applyCmd.SetContext(t.Context())
	applyCmd.SetOut(out)
	applyCmd.SetErr(out)
	// Applying from the receipt without repeating --cloud must still route to Cloud Registry.
	if err := runImportApply(applyCmd, importSpecApplyOptions{receiptPath: receiptFile}); err != nil {
		t.Fatalf("runImportApply failed: %v", err)
	}
	// Apply must replay X-Fused-Registry-Target: cloud from the persisted receipt.
	if capture.applyTargetHeader != "cloud" {
		t.Fatalf("expected X-Fused-Registry-Target=cloud on apply replay, got %q", capture.applyTargetHeader)
	}
}
