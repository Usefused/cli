package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// TestCanonicalCommandParentsRequireAction covers every command group remaining on the clean v1 public tree.
func TestCanonicalCommandParentsRequireAction(t *testing.T) {
	parents := []struct {
		name string
		args []string
	}{
		{name: "bucket", args: []string{"bucket"}},
		{name: "bucket secret", args: []string{"bucket", "secret"}},
		{name: "service", args: []string{"service"}},
		{name: "workspace", args: []string{"workspace"}},
		{name: "workspace service", args: []string{"service"}},
		{name: "workspace service version", args: []string{"service", "version"}},
		{name: "config", args: []string{"config"}},
		{name: "service import", args: []string{"service", "import"}},
		{name: "app", args: []string{"app"}},
		{name: "app versions", args: []string{"app", "versions"}},
		{name: "bridge", args: []string{"bridge"}},
		{name: "skill", args: []string{"skill"}},
		{name: "grant", args: []string{"grant"}},
		{name: "grant provider", args: []string{"grant", "provider"}},
		{name: "team", args: []string{"workspace", "team"}},
		{name: "team access operation", args: []string{"workspace", "team", "access", "operation"}},
		{name: "user", args: []string{"workspace", "user"}},
	}
	for _, parent := range parents {
		// Each group must print a usage error when invoked without a subcommand.
		t.Run(parent.name, func(t *testing.T) {
			message := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", parent.args)
			// Require Cobra's explicit subcommand error rather than silent no-op success.
			if !strings.Contains(message, "requires a subcommand") {
				t.Fatalf("expected an actionable usage error, got %q", message)
			}
		})
	}
}

// TestCommandTreeUsesCanonicalCobraExecutionContract ensures every registered command returns errors through RunE and declares Args.
func TestCommandTreeUsesCanonicalCobraExecutionContract(t *testing.T) {
	var walk func(*cobra.Command)
	walk = func(command *cobra.Command) {
		for _, child := range command.Commands() {
			// Cobra owns generated help/completion commands; the contract applies to Fused commands.
			if child.Name() == "help" || child.Name() == "completion" {
				continue
			}
			// Executable commands must use RunE so JSON error envelopes and exit codes stay uniform.
			if child.Run != nil {
				t.Errorf("%s uses Run; executable commands must return errors through RunE", child.CommandPath())
			}
			// Explicit positional validation prevents unexpected trailing arguments from being silently ignored.
			if child.Args == nil {
				t.Errorf("%s does not declare positional argument validation", child.CommandPath())
			}
			// Command groups must declare requireSubcommand behavior via RunE.
			if len(child.Commands()) > 0 && child.RunE == nil {
				t.Errorf("%s is a command group without requireSubcommand behavior", child.CommandPath())
			}
			walk(child)
		}
	}
	walk(RootCmd)
}

// TestCommandUsageUsesConcreteArgumentNames enforces lowercase kebab-case and concrete placeholders across all commands.
func TestCommandUsageUsesConcreteArgumentNames(t *testing.T) {
	ambiguous := []string{"family", "<name>", "<user>", "<ref>", "service_name", "operationId", "webhookId"}
	var walk func(*cobra.Command)
	walk = func(command *cobra.Command) {
		for _, child := range command.Commands() {
			// Lowercase kebab-case keeps usage syntax consistent across every subcommand.
			if child.Use != strings.ToLower(child.Use) {
				t.Errorf("%s usage must use lowercase kebab-case argument names: %q", child.CommandPath(), child.Use)
			}
			// Underscores in CLI placeholders conflict with kebab-case CLI conventions.
			if strings.Contains(child.Use, "_") {
				t.Errorf("%s usage must use kebab-case, not underscores: %q", child.CommandPath(), child.Use)
			}
			for _, placeholder := range ambiguous {
				// Ambiguous placeholders force users to guess which identifier format is expected.
				if strings.Contains(child.Use, placeholder) {
					t.Errorf("%s exposes ambiguous argument %q in usage %q", child.CommandPath(), placeholder, child.Use)
				}
			}
			walk(child)
		}
	}
	walk(RootCmd)
}

// TestAppsShareOneManagementRoot rejects all removed delivery-specific roots and confirms appCmd owns Capability Apps.
func TestAppsShareOneManagementRoot(t *testing.T) {
	for _, name := range []string{"sdk", "mcp", "api", "unified-app", "artifact", "webhook", "extend"} {
		command, _, err := RootCmd.Find([]string{name})
		// Removed roots must not resolve even as hidden aliases.
		if err == nil && command != RootCmd {
			t.Fatalf("removed root %s remains registered", name)
		}
	}
	command, _, err := RootCmd.Find([]string{"app"})
	// Every Capability App management capability lives under `app`.
	if err != nil || command != appCmd {
		t.Fatalf("shared app root missing: %v", err)
	}
}

// TestCanonicalCommandsRejectSupersededForms prevents retired draft paths from silently acting as aliases.
func TestCanonicalCommandsRejectSupersededForms(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "bucket noun first", args: []string{"bucket", "prod", "init"}},
		{name: "removed bucket create", args: []string{"bucket", "create", "prod"}},
		{name: "removed bucket services", args: []string{"bucket", "services", "prod"}},
		{name: "removed bucket connections", args: []string{"bucket", "connections", "prod"}},
		{name: "removed bucket sdks", args: []string{"bucket", "sdks", "prod"}},
		{name: "removed bucket env", args: []string{"bucket", "env", "set", "FOO=bar"}},
		{name: "removed bucket cert", args: []string{"bucket", "cert", "get", "root"}},
		{name: "removed bucket credential", args: []string{"bucket", "credential", "delete", "github", "token"}},
		{name: "removed bucket value", args: []string{"bucket", "value", "list", "prod"}},
		{name: "removed bucket secret set", args: []string{"bucket", "secret", "set", "token=val"}},
		{name: "removed bucket secret get", args: []string{"bucket", "secret", "get", "token"}},
		{name: "removed bucket secret remove", args: []string{"bucket", "secret", "remove", "token"}},
		{name: "removed bucket secret list", args: []string{"bucket", "secret", "list", "prod"}},
		{name: "bucket artifacts", args: []string{"bucket", "artifacts", "prod"}},
		{name: "secret noun first", args: []string{"secret", "github", "set", "token"}},
		{name: "secret remove", args: []string{"secret", "remove", "github", "token"}},
		{name: "service noun first", args: []string{"service", "github", "show"}},
		{name: "top-level value list", args: []string{"value", "list", "prod"}},
		{name: "top-level value set", args: []string{"value", "set", "prod", "github", "header", "X-Region", "eu"}},
		{name: "top-level value delete", args: []string{"value", "delete", "prod", "github", "X-Region"}},
		{name: "bucket values shorthand", args: []string{"bucket", "values", "prod"}},
		{name: "workspace service delete", args: []string{"service", "delete", "github"}},
		{name: "workspace version delete", args: []string{"service", "version", "delete", "github", "v1"}},
		{name: "sdk root", args: []string{"sdk", "list"}},
		{name: "mcp root", args: []string{"mcp", "list"}},
		{name: "webhook root", args: []string{"webhook", "plan"}},
		{name: "extend root", args: []string{"extend", "billing"}},
		{name: "app service", args: []string{"app", "service", "list", "billing@1.0.0"}},
		{name: "app operation", args: []string{"app", "operation", "list", "billing@1.0.0"}},
		{name: "app token", args: []string{"app", "token", "list", "billing"}},
		{name: "app bucket", args: []string{"app", "bucket", "list", "billing"}},
		{name: "app webhook", args: []string{"app", "webhook", "add", "github", "push"}},
		{name: "app download", args: []string{"app", "download", "billing@1.0.0"}},
		{name: "app promote", args: []string{"app", "promote", "billing@1.0.0"}},
		{name: "app schedule", args: []string{"app", "schedule", "list"}},
		{name: "app invoke", args: []string{"app", "invoke", "billing@1.0.0", "op"}},
		{name: "app openapi", args: []string{"app", "openapi", "billing@1.0.0"}},
		{name: "app activity", args: []string{"app", "activity", "billing"}},
		{name: "app admin-client", args: []string{"app", "admin-client"}},
		{name: "app bundle", args: []string{"app", "bundle"}},
		{name: "app bundle attach", args: []string{"app", "bundle", "attach", "00000000-0000-0000-0000-000000000001"}},
		{name: "removed token root", args: []string{"token", "list"}},
		{name: "removed token request", args: []string{"token", "request", "list"}},
		{name: "removed auth root", args: []string{"auth", "mint"}},
		{name: "removed oidc-provider root", args: []string{"oidc-provider", "list"}},
		{name: "removed service owner", args: []string{"service", "owner", "show", "stripe"}},
		{name: "removed grant substitute", args: []string{"grant", "substitute", "agent"}},
		{name: "removed agent root", args: []string{"agent", "list"}},
		{name: "removed service mcp", args: []string{"service", "mcp", "show", "stripe"}},
		{name: "removed top-level init", args: []string{"init", "billing-ops"}},
		{name: "removed top-level plan", args: []string{"plan"}},
		{name: "removed top-level apply", args: []string{"apply"}},
		{name: "removed top-level validate", args: []string{"validate"}},
		{name: "removed top-level sync", args: []string{"sync"}},
		{name: "removed top-level oauth", args: []string{"oauth", "register"}},
		{name: "removed top-level import", args: []string{"import", "discover"}},
		{name: "removed top-level import plan", args: []string{"import", "plan"}},
		{name: "removed service import plan", args: []string{"service", "import", "plan"}},
		{name: "removed service import docs", args: []string{"service", "import", "docs"}},
		{name: "removed workspace init", args: []string{"workspace", "init"}},
		{name: "removed workspace sync", args: []string{"workspace", "sync"}},
		{name: "removed workspace plan", args: []string{"workspace", "plan"}},
		{name: "removed workspace apply", args: []string{"workspace", "apply"}},
	}
	for _, test := range tests {
		// Execute each removed path to catch accidental forwarding aliases.
		t.Run(test.name, func(t *testing.T) {
			message := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", test.args)
			// Cobra's ordinary unknown-command rejection must be the only removed-path behavior.
			if !strings.Contains(message, "unknown command") {
				t.Fatalf("expected removed form to be rejected, got %q", message)
			}
		})
	}
}

// TestActionFlagsStayOnConsumingSubcommand keeps removed command paths from leaving inherited flags behind.
func TestActionFlagsStayOnConsumingSubcommand(t *testing.T) {
	tests := []struct {
		command *cobra.Command
		flag    string
		present bool
	}{
		{bucketCmd, "bucket", false}, {bucketCmd, "type", false}, {bucketCmd, "services", false}, {bucketCmd, "connections", false},
		{bucketShowCmd, "services", true}, {bucketShowCmd, "connections", true}, {bucketShowCmd, "secrets", true}, {bucketShowCmd, "values", true}, {bucketShowCmd, "service", true}, {bucketShowCmd, "user", true}, {bucketShowCmd, "limit", true}, {bucketShowCmd, "offset", true}, {bucketShowCmd, "json", true},
		{bucketSetCmd, "bucket", true}, {bucketSetCmd, "type", true}, {bucketSetCmd, "service", true}, {bucketSetCmd, "location", true}, {bucketSetCmd, "expires-at", true}, {bucketSetCmd, "exportable", true}, {bucketSetCmd, "json", true},
		{bucketGetCmd, "bucket", true}, {bucketGetCmd, "type", true}, {bucketGetCmd, "json", true}, {bucketGetCmd, "service", false}, {bucketGetCmd, "expires-at", false},
		{bucketRemoveCmd, "bucket", true}, {bucketRemoveCmd, "type", true}, {bucketRemoveCmd, "service", true}, {bucketRemoveCmd, "json", true}, {bucketRemoveCmd, "location", false}, {bucketRemoveCmd, "exportable", false},
		{bucketSecretCmd, "enabled", false}, {bucketSecretCmd, "json", false},
		{bucketSecretRevealCmd, "json", true}, {bucketSecretRevealCmd, "enabled", false},
		{bucketSecretExportableCmd, "enabled", true}, {bucketSecretExportableCmd, "json", false},
		{serviceCmd, "search", false}, {serviceWebhooksCmd, "search", false}, {serviceOperationsCmd, "search", true},
		{serviceCmd, "team", false}, {serviceCmd, "owner-team", false}, {serviceCmd, "receipt-out", false}, {serviceCmd, "plan-id", false}, {serviceCmd, "receipt", false}, {serviceCmd, "json", false},
		{serviceInitCmd, "owner-team", true}, {serviceInitCmd, "openapi", true}, {serviceInitCmd, "engine", true}, {serviceInitCmd, "a2a", true}, {serviceInitCmd, "mcp", true}, {serviceInitCmd, "publish-as", false},
		{serviceValidateCmd, "json", true}, {serviceValidateCmd, "owner-team", false}, {serviceValidateCmd, "receipt-out", false},
		{servicePlanCmd, "json", true}, {servicePlanCmd, "receipt-out", true}, {servicePlanCmd, "owner-team", false}, {servicePlanCmd, "plan-id", false},
		{serviceApplyCmd, "plan-id", true}, {serviceApplyCmd, "receipt", true}, {serviceApplyCmd, "owner-team", false}, {serviceApplyCmd, "json", false},
		{serviceSyncCmd, "check", true}, {serviceSyncCmd, "json", true}, {serviceSyncCmd, "dir", true}, {serviceSyncCmd, "language", false}, {serviceSyncCmd, "go-package", false}, {serviceSyncCmd, "types-out", false}, {serviceSyncCmd, "operation", false}, {serviceSyncCmd, "grant", false}, {serviceSyncCmd, "token-env", false},
		{workspaceServiceCmd, "force", false}, {workspaceServiceVersionCmd, "force", false},
		{workspaceServiceDeleteCmd, "force", true}, {workspaceServiceVersionDeleteCmd, "force", true},
		{grantSyncCmd, "language", true}, {grantSyncCmd, "go-package", true}, {grantSyncCmd, "types-out", true}, {grantSyncCmd, "check", true}, {grantSyncCmd, "json", true}, {grantSyncCmd, "token-env", true}, {grantSyncCmd, "token-stdin", true}, {grantSyncCmd, "operation", false}, {grantSyncCmd, "grant", false},
		{appSyncCmd, "language", true}, {appSyncCmd, "go-package", true}, {appSyncCmd, "types-out", true}, {appSyncCmd, "check", true}, {appSyncCmd, "json", true}, {appSyncCmd, "operation", true}, {appSyncCmd, "token-env", false}, {appSyncCmd, "grant", false},
		{RootCmd, "language", false}, {RootCmd, "go-package", false}, {RootCmd, "types-out", false}, {RootCmd, "grant", false}, {RootCmd, "app", false}, {RootCmd, "operation", false},
		{serviceOperationCmd, "query", false}, {serviceOperationCmd, "limit", false}, {serviceOperationCmd, "sync", false},
		{serviceOperationFindCmd, "version", true}, {serviceOperationFindCmd, "registry", true}, {serviceOperationFindCmd, "query", true}, {serviceOperationFindCmd, "limit", true}, {serviceOperationFindCmd, "sync", true},
		{appCmd, "version", false}, {appCmd, "owner-team", false}, {appCmd, "description", false}, {appCmd, "json", false},
		{appInitCmd, "version", true}, {appInitCmd, "owner-team", true}, {appInitCmd, "description", true}, {appInitCmd, "json", true},
		{serviceImportCmd, "url", false}, {serviceImportCmd, "source-mode", false}, {serviceImportCmd, "json", false},
		{importDiscoverCmd, "url", true}, {importDiscoverCmd, "source-mode", false}, {importDiscoverCmd, "json", true},
		{importApplyCmd, "receipt", true}, {importApplyCmd, "plan-id", true}, {importApplyCmd, "review-hash", true}, {importApplyCmd, "json", true},
		{importStatusCmd, "cloud", true}, {importStatusCmd, "json", true},
		{grantCmd, "allow", false}, {grantCmd, "bucket", false}, {grantCmd, "owner-team", false}, {grantCmd, "allow-static-tokens", false}, {grantCmd, "allow-developer-mint", false}, {grantCmd, "can-delegate", false}, {grantCmd, "provider", false}, {grantCmd, "service", false}, {grantCmd, "static", false}, {grantCmd, "json", false},
		{grantInitCmd, "bucket", true}, {grantInitCmd, "allow", true}, {grantInitCmd, "owner-team", true}, {grantInitCmd, "allow-static-tokens", true}, {grantInitCmd, "allow-developer-mint", true}, {grantInitCmd, "can-delegate", true}, {grantInitCmd, "json", true}, {grantInitCmd, "static", false}, {grantInitCmd, "provider", false}, {grantInitCmd, "version", false},
		{grantValidateCmd, "json", true}, {grantValidateCmd, "allow", false},
		{grantPlanCmd, "json", true}, {grantPlanCmd, "receipt-out", true}, {grantPlanCmd, "owner-team", false},
		{grantApplyCmd, "json", true}, {grantApplyCmd, "plan-id", true}, {grantApplyCmd, "receipt", true},
		{grantCreateCmd, "allow", true}, {grantCreateCmd, "bucket", true}, {grantCreateCmd, "service-bucket", true},
		{grantCreateCmd, "event", true}, {grantCreateCmd, "transport", true}, {grantCreateCmd, "actor-mode", true},
		{grantCreateCmd, "max-ttl", true}, {grantCreateCmd, "default-ttl", true}, {grantCreateCmd, "rate-limit-rpm", true},
		{grantCreateCmd, "concurrency-limit", true}, {grantCreateCmd, "owner-team", true}, {grantCreateCmd, "allow-static-tokens", true},
		{grantCreateCmd, "allow-developer-mint", true}, {grantCreateCmd, "can-delegate", true}, {grantCreateCmd, "provider", false}, {grantCreateCmd, "service", false}, {grantCreateCmd, "json", true},
		{grantListCmd, "allow", false}, {grantListCmd, "json", true},
		{grantGetCmd, "allow", false}, {grantGetCmd, "format", false}, {grantGetCmd, "json", true},
		{grantExportCmd, "format", true}, {grantExportCmd, "out", true}, {grantExportCmd, "allow", false}, {grantExportCmd, "static", false}, {grantExportCmd, "json", true},
		{grantDeleteCmd, "allow", false}, {grantDeleteCmd, "json", true},
		{grantRevokeCmd, "allow", false}, {grantRevokeCmd, "json", true},
		{grantMintCmd, "static", true}, {grantMintCmd, "name", true}, {grantMintCmd, "allow", true}, {grantMintCmd, "event", true},
		{grantMintCmd, "transport", true}, {grantMintCmd, "expires-in", true}, {grantMintCmd, "rate-limit-rpm", true},
		{grantMintCmd, "concurrency-limit", true}, {grantMintCmd, "can-delegate", true}, {grantMintCmd, "json", true},
		{grantTokensCmd, "static", false}, {grantTokensCmd, "json", true},
		{grantRevokeTokenCmd, "static", false}, {grantRevokeTokenCmd, "json", true},
		{grantBindOIDCCmd, "name", true}, {grantBindOIDCCmd, "provider", true}, {grantBindOIDCCmd, "claim", true},
		{grantBindOIDCCmd, "claim-rules-json", true}, {grantBindOIDCCmd, "actor-provider", true}, {grantBindOIDCCmd, "actor-audience", true},
		{grantBindOIDCCmd, "actor-claim-key", true}, {grantBindOIDCCmd, "allow", false}, {grantBindOIDCCmd, "service", false}, {grantBindOIDCCmd, "json", true},
		{grantUnbindOIDCCmd, "provider", false}, {grantUnbindOIDCCmd, "json", true},
		{grantApprovalsCmd, "service", false}, {grantApprovalsCmd, "json", true},
		{grantApproveCmd, "service", true}, {grantApproveCmd, "app", true}, {grantApproveCmd, "team", true}, {grantApproveCmd, "change-request", true}, {grantApproveCmd, "reason", true}, {grantApproveCmd, "json", true},
		{grantRejectCmd, "service", true}, {grantRejectCmd, "app", true}, {grantRejectCmd, "team", true}, {grantRejectCmd, "change-request", true}, {grantRejectCmd, "reason", true}, {grantRejectCmd, "json", true},
		{grantRevokeApprovalCmd, "service", true}, {grantRevokeApprovalCmd, "app", true}, {grantRevokeApprovalCmd, "team", true}, {grantRevokeApprovalCmd, "reason", true}, {grantRevokeApprovalCmd, "change-request", false}, {grantRevokeApprovalCmd, "json", true},
		{grantProviderCmd, "issuer", false}, {grantProviderCmd, "preset", false}, {grantProviderCmd, "usage", false}, {grantProviderCmd, "json", false},
		{grantProviderAddCmd, "preset", true}, {grantProviderAddCmd, "issuer", true}, {grantProviderAddCmd, "jwks-uri", true}, {grantProviderAddCmd, "discovery-uri", true},
		{grantProviderAddCmd, "usage", true}, {grantProviderAddCmd, "audience", true}, {grantProviderAddCmd, "alg", true},
		{grantProviderAddCmd, "network-policy", true}, {grantProviderAddCmd, "ca-bundle-file", true}, {grantProviderAddCmd, "static-jwks-file", true}, {grantProviderAddCmd, "json", true},
		{grantProviderListCmd, "issuer", false}, {grantProviderListCmd, "preset", false}, {grantProviderListCmd, "json", true},
		{grantProviderGetCmd, "issuer", false}, {grantProviderGetCmd, "json", true},
		{grantProviderDeleteCmd, "issuer", false}, {grantProviderDeleteCmd, "json", true},
		{grantProviderTestCmd, "issuer", false}, {grantProviderTestCmd, "json", true},
	}
	for _, test := range tests {
		assertCommandFlagPresence(t, test.command, test.flag, test.present)
	}
}

// assertCommandFlagPresence checks one flag ownership rule so the table remains easy to extend.
func assertCommandFlagPresence(t *testing.T, command *cobra.Command, flag string, present bool) {
	t.Helper()
	found := command.Flags().Lookup(flag) != nil
	// A mismatch identifies the exact command/flag pair instead of a compound assertion.
	if found != present {
		t.Fatalf("%s flag --%s presence=%v, want %v", command.CommandPath(), flag, found, present)
	}
}

// TestValueSetUsesExactLookupsAndEmitsAuditEvent exercises bucket value set through its public command path.
func TestValueSetUsesExactLookupsAndEmitsAuditEvent(t *testing.T) {
	const bucketID = "11111111-1111-4111-8111-111111111111"
	var valueRequest map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Admit only exact service lookup and bucket value PUT.
		switch {
		case r.URL.Path == "/graphql":
			var body struct {
				Query string `json:"query"`
			}
			// Reject invalid GraphQL bodies immediately.
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode service query: %v", err)
			}
			// Value set must resolve the service exactly rather than searching.
			if !strings.Contains(body.Query, "GetServiceInfo") {
				t.Fatalf("expected exact service lookup, got %s", body.Query)
			}
			_, _ = w.Write([]byte(`{"data":{"service":{"id":"svc-1"}}}`))
		case r.Method == http.MethodPut && r.URL.Path == "/workspace/buckets/"+bucketID+"/values":
			// Reject invalid value PUT bodies immediately.
			if err := json.NewDecoder(r.Body).Decode(&valueRequest); err != nil {
				t.Fatalf("decode value request: %v", err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previousProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previousProvider) })

	out := runCommandInDirOutput(t, t.TempDir(), server.URL, []string{"bucket", "set", "X-Token=sensitive-value", "--bucket", bucketID, "--service", "github", "--location", "header"})
	// Human confirmation must report the saved value without echoing its contents.
	if !strings.Contains(out, "saved 1 value entry(s)") || strings.Contains(out, "sensitive-value") {
		t.Fatalf("unexpected output: %q", out)
	}
	// Wire payload must target the resolved service, location, and key name.
	if valueRequest["service_id"] != "svc-1" || valueRequest["location"] != "header" || valueRequest["key_name"] != "X-Token" {
		t.Fatalf("unexpected value request: %#v", valueRequest)
	}
	// Audit telemetry must record one applied change event.
	if got := countAppliedChangeEvents(exporter.GetSpans()); got != 1 {
		t.Fatalf("applied change event count = %d, want 1", got)
	}
	// Audit telemetry must never capture the configured value string.
	if strings.Contains(strings.ToLower(spanText(exporter.GetSpans())), "sensitive-value") {
		t.Fatal("audit spans must not contain the configured value")
	}
}

// spanText flattens span names, event names, and event attribute values for secret-leakage checks.
func spanText(spans tracetest.SpanStubs) string {
	var builder strings.Builder
	for _, span := range spans {
		builder.WriteString(span.Name)
		for _, event := range span.Events {
			builder.WriteString(event.Name)
			for _, attr := range event.Attributes {
				builder.WriteString(attr.Value.Emit())
			}
		}
	}
	return builder.String()
}
