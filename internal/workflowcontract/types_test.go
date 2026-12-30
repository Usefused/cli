package workflowcontract_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Usefused/cli/internal/workflowcontract"
)

// TestUploadWorkflowStrictJSONRoundTrip prevents CLI serialization from
// changing reviewed upload steps, bounds, or allowed response origins.
func TestUploadWorkflowStrictJSONRoundTrip(t *testing.T) {
	payload, err := os.ReadFile(filepath.Join("..", "..", "..", "contract-fixtures", "workflow", "v1_media_upload.json"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow workflowcontract.UploadWorkflow
	if err := json.Unmarshal(payload, &workflow); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(workflow)
	if err != nil {
		t.Fatal(err)
	}
	assertSemanticJSON(t, encoded, payload)
}

func TestUploadWorkflowRejectsUnknownJSON(t *testing.T) {
	var workflow workflowcontract.UploadWorkflow
	if err := json.Unmarshal([]byte(`{"version":1,"accepted_media_types":[],"modes":[],"provider":"google"}`), &workflow); err == nil {
		t.Fatal("provider-specific workflow field was accepted")
	}
}

func assertSemanticJSON(t *testing.T, gotPayload, wantPayload []byte) {
	t.Helper()
	var got, want any
	if err := json.Unmarshal(gotPayload, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(wantPayload, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("workflow transport changed JSON\ngot:  %s\nwant: %s", gotPayload, wantPayload)
	}
}
