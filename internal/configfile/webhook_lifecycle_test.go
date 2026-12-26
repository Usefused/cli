package configfile_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/Usefused/cli/internal/webhooklifecycle"
)

// TestWorkspaceWebhookLifecycleRoundTrips ensures CLI workspace config parsing
// transports IncomingWebhookConfig.Lifecycle intact without dropping fields.
func TestWorkspaceWebhookLifecycleRoundTrips(t *testing.T) {
	for _, fixture := range []string{"v1_googledrive.json", "v1_stripe.json", "v1_msgraph.json"} {
		t.Run(fixture, func(t *testing.T) {
			lifecycleJSON := readContractFixture(t, "webhooklifecycle", fixture)
			document := fmt.Sprintf(`{"apiVersion":"fused/v1","kind":"workspace","services":{"api":{"execution_policy":{"incoming_webhook_config":{"auth_type":"none","lifecycle":%s}}}}}`, lifecycleJSON)
			parsed, err := configfile.Parse([]byte(document), "workspace.json")
			// Workspace config parsing must admit the structured lifecycle contract cleanly.
			if err != nil {
				t.Fatalf("parse workspace config with lifecycle %s: %v", fixture, err)
			}
			lifecycle := parsed.Workspace.Services["api"].ExecutionPolicy.IncomingWebhookConfig.Lifecycle
			// Structured webhook lifecycle metadata must survive workspace config parsing intact.
			if lifecycle == nil {
				t.Fatalf("parsed lifecycle is nil for %s", fixture)
			}
			// Parsed lifecycle data must continue satisfying canonical normalization and schema validation.
			if err := webhooklifecycle.NormalizeAndValidate(lifecycle); err != nil {
				t.Fatalf("validate parsed lifecycle %s: %v", fixture, err)
			}
			encoded, err := json.Marshal(lifecycle)
			// Re-encoding must succeed so semantic fidelity against the fixture can be verified.
			if err != nil {
				t.Fatalf("marshal lifecycle %s: %v", fixture, err)
			}
			assertSemanticPayload(t, encoded, lifecycleJSON)
		})
	}
}

// TestWebhookConfigManagedRoundTripsAndValidates verifies kind: webhook services.<slug>.managed
// YAML parsing, JSON transport serialization, and structural validation guards.
func TestWebhookConfigManagedRoundTripsAndValidates(t *testing.T) {
	parsed, err := configfile.Parse([]byte(`apiVersion: fused/v1
kind: webhook
name: docs-webhooks
services:
  "@fused-team/googledrive":
    managed:
      bucket: default
      auth:
        type: oauth
        name: oauth2
      events: ["change", "update"]
      params:
        includeItemsFromAllDrives: true
        supportsAllDrives: true
`), "webhook.yaml")
	// Valid managed kind: webhook YAML must parse and validate cleanly.
	if err != nil {
		t.Fatalf("parse valid managed webhook config: %v", err)
	}
	raw, err := json.Marshal(parsed.Webhook)
	// Managed webhook configs must serialize cleanly for Engine transport.
	if err != nil {
		t.Fatalf("marshal managed webhook config: %v", err)
	}
	var decoded configfile.WebhookConfig
	// Round-trip decoding proves JSON tags and nested types survive serialization.
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal managed webhook config: %v", err)
	}
	managed := decoded.Services["@fused-team/googledrive"].Managed
	// All managed fields must survive JSON round-trip to Engine unchanged.
	if managed == nil || managed.Bucket != "default" || managed.Auth == nil || managed.Auth.Type != "oauth" || managed.Auth.Name != "oauth2" || len(managed.Events) != 2 || managed.Params["supportsAllDrives"] != true {
		t.Fatalf("unexpected decoded managed config: %#v", managed)
	}

	// Reject invalid combinations before sending anything to Engine.
	cases := []struct {
		name      string
		yaml      string
		wantError string
	}{
		{
			name: "managed mutually exclusive with relay",
			yaml: `apiVersion: fused/v1
kind: webhook
name: conflict
services:
  drive:
    managed:
      bucket: default
    relay:
      source:
        bucket: default
        connection_id: 11111111-1111-4111-8111-111111111111
        registration_id: 22222222-2222-4222-8222-222222222222
`,
			wantError: "cannot set both managed and relay",
		},
		{
			name: "missing managed bucket",
			yaml: `apiVersion: fused/v1
kind: webhook
name: no-bucket
services:
  drive:
    managed:
      events: ["change"]
`,
			wantError: "managed.bucket is required",
		},
		{
			name: "missing managed auth type",
			yaml: `apiVersion: fused/v1
kind: webhook
name: no-auth-type
services:
  drive:
    managed:
      bucket: default
      auth:
        name: oauth2
`,
			wantError: "managed.auth.type is required",
		},
		{
			name: "empty event entry",
			yaml: `apiVersion: fused/v1
kind: webhook
name: empty-event
services:
  drive:
    managed:
      bucket: default
      events: ["change", "  "]
`,
			wantError: "managed.events cannot contain empty values",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := configfile.Parse([]byte(tc.yaml), "webhook.yaml")
			// Invalid managed webhook combinations must fail locally with their specific diagnostic.
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("Parse() error = %v, want substring %q", err, tc.wantError)
			}
		})
	}
}
