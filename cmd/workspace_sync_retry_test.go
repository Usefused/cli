package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// TestServiceSyncPreservesCanonicalRetryV3 verifies service sync round-trips published v3 retry policy into TypeScript cleanly.
func TestServiceSyncPreservesCanonicalRetryV3(t *testing.T) {
	payload := readServiceSyncRetryFixture(t)
	var remoteRetry api.ServiceRetryConfig
	// Decode canonical Registry retry v3 contract fixture before projecting into a TS service module.
	if err := json.Unmarshal(payload, &remoteRetry); err != nil {
		t.Fatalf("decode Registry retry policy: %v", err)
	}
	svc := api.WorkspaceService{ServiceName: "payments", ServiceID: "svc-owned", Version: "v1"}
	snapshot := workspaceSyncSnapshot{
		Services: []api.WorkspaceService{svc},
		Visibility: map[string]api.ServiceVisibility{"svc-owned": {
			ServiceID: "svc-owned", Slug: "payments", IsOwner: true, IsPublic: true, RetryConfig: &remoteRetry,
		}},
	}

	decl := mergeRemoteServiceIntoDecl("payments", serviceSyncSelection{service: svc}, configfile.ServiceSourceDecl{}, false, snapshot, nil)
	rendered, err := renderServiceSourceDecl(decl)
	// Rendering the synced retry v3 policy into TypeScript must succeed without dropping fields.
	if err != nil {
		t.Fatalf("renderServiceSourceDecl: %v", err)
	}
	parsed, err := configfile.Parse(rendered, "fused/services/payments.ts")
	// Parsing the rendered TypeScript module back through configfile.Parse must preserve retry v3 verbatim.
	if err != nil {
		t.Fatalf("Parse rendered TS: %v\n%s", err, rendered)
	}
	policy := parsed.Workspace.Services["payments"].ExecutionPolicy
	// Synced retry policy must remain present after TypeScript round-trip.
	if policy == nil || policy.Retry == nil {
		t.Fatalf("synced retry policy is missing: %#v", policy)
	}
	encoded, err := json.Marshal(policy.Retry)
	// Marshaling back to wire JSON must succeed for semantic equivalence comparison.
	if err != nil {
		t.Fatalf("encode synced retry policy: %v", err)
	}
	assertServiceSyncRetryJSON(t, encoded, payload)
}

// readServiceSyncRetryFixture reads the canonical retry v3 contract fixture from the repo root.
func readServiceSyncRetryFixture(t *testing.T) []byte {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join("..", "..", "contract-fixtures", "retry", "v3_idempotency_predicates.json"))
	// Fail immediately if the repository contract fixture is missing.
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// assertServiceSyncRetryJSON compares two serialized JSON retry payloads for deep semantic equality.
func assertServiceSyncRetryJSON(t *testing.T, gotPayload, wantPayload []byte) {
	t.Helper()
	var got, want any
	// Decode actual payload into generic JSON values.
	if err := json.Unmarshal(gotPayload, &got); err != nil {
		t.Fatal(err)
	}
	// Decode expected payload into generic JSON values.
	if err := json.Unmarshal(wantPayload, &want); err != nil {
		t.Fatal(err)
	}
	// Ensure service sync did not rewrite or normalize any retry v3 field.
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("service sync changed retry v3\ngot:  %s\nwant: %s", gotPayload, wantPayload)
	}
}
