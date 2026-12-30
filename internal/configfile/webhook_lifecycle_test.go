package configfile_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Usefused/cli/internal/configfile"
	"github.com/Usefused/cli/internal/webhooklifecycle"
)

// TestWorkspaceWebhookLifecycleRoundTrips ensures CLI TypeScript service config parsing
// transports IncomingWebhookConfig.Lifecycle intact without dropping fields.
func TestWorkspaceWebhookLifecycleRoundTrips(t *testing.T) {
	for _, fixture := range []string{"v1_googledrive.json", "v1_stripe.json", "v1_msgraph.json"} {
		t.Run(fixture, func(t *testing.T) {
			lifecycleJSON := readContractFixture(t, "webhooklifecycle", fixture)
			document := fmt.Sprintf(`export default service("api", {
  executionPolicy: {
    incomingWebhookConfig: {
      authType: "none",
      lifecycle: %s,
    },
  },
});`, lifecycleJSON)
			parsed, err := configfile.Parse([]byte(document), "fused/services/api.ts")
			// TypeScript service config parsing must admit the structured lifecycle contract cleanly.
			if err != nil {
				t.Fatalf("parse service config with lifecycle %s: %v", fixture, err)
			}
			lifecycle := parsed.Workspace.Services["api"].ExecutionPolicy.IncomingWebhookConfig.Lifecycle
			// Lifecycle configuration must survive unmarshaling onto the service policy.
			if lifecycle == nil {
				t.Fatalf("parsed lifecycle is nil for %s", fixture)
			}
			// Normalized lifecycle schemas must remain valid after config decoding.
			if err := webhooklifecycle.NormalizeAndValidate(lifecycle); err != nil {
				t.Fatalf("validate parsed lifecycle %s: %v", fixture, err)
			}
			encoded, err := json.Marshal(lifecycle)
			// Re-encoding must succeed cleanly for Engine transport.
			if err != nil {
				t.Fatalf("marshal lifecycle %s: %v", fixture, err)
			}
			assertSemanticPayload(t, encoded, lifecycleJSON)
		})
	}
}
