package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	cliapi "github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// agentManifest adds Fused registration intent without modifying standard Agent Card fields.
type agentManifest struct {
	Kind                string                      `yaml:"kind"`
	ID                  string                      `yaml:"id,omitempty"`
	AcceptBindingChange bool                        `yaml:"accept_binding_change,omitempty"`
	Name                string                      `yaml:"name"`
	Environment         string                      `yaml:"environment"`
	Owner               string                      `yaml:"owner"`
	CardFile            string                      `yaml:"card_file"`
	CardURL             string                      `yaml:"card_url"`
	Upstream            map[string]any              `yaml:"upstream"`
	RequiresAgents      []configfile.AgentReference `yaml:"requires_agents"`
}

// agentLocalPlan carries reviewable card bytes and the exact revision observed on the selected Engine.
type agentLocalPlan struct {
	SchemaVersion int            `json:"schema_version"`
	EngineURL     string         `json:"engine_url"`
	AgentID       string         `json:"agent_id,omitempty"`
	Request       map[string]any `json:"request"`
	RequestHash   string         `json:"request_hash"`
}

// loadAgentCard reads a bounded local card or unauthenticated URL without forwarding Fused credentials.
func loadAgentCard(source string) (json.RawMessage, error) {
	var reader io.ReadCloser
	parsed, err := url.Parse(source)
	// Only explicit HTTP(S) sources use the network; ordinary paths remain local files.
	if err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") {
		// Source URLs cannot carry credentials or silently downgrade remote fetches to plaintext.
		if parsed.User != nil || parsed.Host == "" || (parsed.Scheme == "http" && parsed.Hostname() != "localhost" && parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "::1") {
			return nil, errors.New("card URL must use HTTPS, or HTTP on loopback, without embedded credentials")
		}
		client := &http.Client{Timeout: min(20*time.Second, RequestTimeout), CheckRedirect: rejectAgentCardRedirect}
		request, requestErr := http.NewRequestWithContext(executionContext, http.MethodGet, source, nil)
		// Source fetching honors normal command cancellation without attaching Engine credentials to the publisher.
		if requestErr != nil {
			return nil, errors.New("invalid Agent Card source")
		}
		response, fetchErr := client.Do(request)
		// A failed fetch must not upload a network error page as the agent's card.
		if fetchErr != nil {
			return nil, errors.New("unable to fetch Agent Card")
		}
		reader = response.Body
		// Redirects require a new explicit source URL and never forward saved management credentials.
		if response.StatusCode != 200 {
			reader.Close()
			return nil, fmt.Errorf("Agent Card fetch returned HTTP %d", response.StatusCode)
		}
	} else {
		reader, err = os.Open(source)
		// Missing local sources cannot fall back to remote discovery or empty registration.
		if err != nil {
			return nil, err
		}
	}
	defer reader.Close()
	raw, err := io.ReadAll(io.LimitReader(reader, 1<<20+1))
	// Cards are JSON documents; Fused configuration remains the separate YAML file.
	if err != nil || len(raw) > 1<<20 || !json.Valid(raw) {
		return nil, errors.New("Agent Card must be valid JSON no larger than 1 MiB")
	}
	return json.RawMessage(raw), nil
}

// rejectAgentCardRedirect requires source changes to be visible to the operator reviewing provenance.
func rejectAgentCardRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// readAgentManifest uses the existing --file option and rejects misspelled registration settings.
func readAgentManifest(path string) (agentManifest, error) {
	var manifest agentManifest
	// Registration intent belongs in a file, consistent with the other Fused configuration commands.
	if path == "" {
		return manifest, errors.New("select an agent registration with --file")
	}
	raw, err := os.ReadFile(path)
	// An unreadable configuration cannot become an empty or fallback registration.
	if err != nil {
		return manifest, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	// One exact kind prevents accidentally applying a service or app document as an agent.
	if decoder.Decode(&manifest) != nil || manifest.Kind != "agent" || decoder.Decode(new(any)) != io.EOF {
		return manifest, errors.New("expected one kind: agent configuration with known fields")
	}
	// Source choice is explicit so a stale file cannot silently override a reviewed URL.
	if (manifest.CardFile == "") == (manifest.CardURL == "") {
		return manifest, errors.New("set exactly one of card_file or card_url")
	}
	return manifest, nil
}

// buildAgentRequest uploads publisher metadata while retaining operational intent in its separate config file.
func buildAgentRequest(path string) (map[string]any, error) {
	manifest, err := readAgentManifest(path)
	// File validation must finish before fetching publisher-controlled content.
	if err != nil {
		return nil, err
	}
	source := manifest.CardURL
	// Local card references resolve relative to the selected configuration, as other Fused source files do.
	if manifest.CardFile != "" {
		source = filepath.Join(filepath.Dir(path), manifest.CardFile)
	}
	card, err := loadAgentCard(source)
	// Invalid or unavailable cards cannot be replaced by the previously registered source.
	if err != nil {
		return nil, err
	}
	request := map[string]any{"name": manifest.Name, "environment": manifest.Environment, "owner": manifest.Owner, "card": card, "requires_agents": manifest.RequiresAgents, "accept_binding_change": manifest.AcceptBindingChange}
	// Omitted connection settings preserve an existing deployment or select the card's initial default.
	if manifest.Upstream != nil {
		request["upstream"] = manifest.Upstream
	}
	// Local filesystem paths are never uploaded as public provenance metadata.
	if manifest.CardURL != "" {
		request["source_url"] = manifest.CardURL
	}
	return request, nil
}

// createAgentPlan binds update review to the current immutable revision and Engine origin.
func createAgentPlan(client *cliapi.Client, id string, request map[string]any) (agentLocalPlan, error) {
	plan := agentLocalPlan{SchemaVersion: 1, EngineURL: client.BaseURL, AgentID: id, Request: request}
	// Updates require an exact registration identity; card display names never select their replacement target.
	if id != "" {
		if _, err := uuid.Parse(id); err != nil {
			return plan, errors.New("agent ID must be a UUID")
		}
		raw, err := client.AgentRequest(http.MethodGet, "/agents/"+id, nil)
		// Unreadable state cannot yield an optimistic overwrite receipt.
		if err != nil {
			return plan, err
		}
		var current struct {
			Revision int64 `json:"revision"`
		}
		// Missing revision metadata cannot produce a blind overwrite request.
		if json.Unmarshal(raw, &current) != nil || current.Revision < 1 {
			return plan, errors.New("agent revision unavailable")
		}
		plan.Request["expected_revision"] = current.Revision
	}
	plan.RequestHash = agentReceiptHash(plan)
	return plan, nil
}

// agentPlanHash detects edits to a saved local review without treating the hash as authorization.
func agentPlanHash(request map[string]any) string {
	raw, _ := json.Marshal(request)
	var normalized any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	// Raw card object ordering must hash identically before and after a saved plan is decoded.
	if decoder.Decode(&normalized) != nil {
		return ""
	}
	raw, _ = json.Marshal(normalized)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// agentReceiptHash binds reviewed content to its Engine and target identity as well as its update revision.
func agentReceiptHash(plan agentLocalPlan) string {
	return agentPlanHash(map[string]any{"schema_version": plan.SchemaVersion, "engine_url": plan.EngineURL, "agent_id": plan.AgentID, "request": plan.Request})
}

// decodeAgentReceipt preserves publisher numeric values while accepting only the known local review envelope.
func decodeAgentReceipt(raw []byte) (agentLocalPlan, error) {
	var plan agentLocalPlan
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	// One bounded document keeps receipt review consistent with the Engine's management request limit.
	if len(raw) > 2<<20 || decoder.Decode(&plan) != nil || decoder.Decode(new(any)) != io.EOF {
		return plan, errors.New("invalid agent receipt")
	}
	return plan, nil
}

// applyAgentPlan reuses current management authority and rejects a changed Engine or edited local review.
func applyAgentPlan(client *cliapi.Client, plan agentLocalPlan) (json.RawMessage, error) {
	// Live server authorization remains authoritative even for a correctly hashed plan.
	if plan.SchemaVersion != 1 || plan.EngineURL != client.BaseURL || plan.RequestHash != agentReceiptHash(plan) {
		return nil, errors.New("agent plan changed or belongs to another Engine; plan again")
	}
	path, method := "/agents", http.MethodPost
	// Update plans cannot fall back to create when the selected registration no longer exists.
	if plan.AgentID != "" {
		if _, err := uuid.Parse(plan.AgentID); err != nil {
			return nil, err
		}
		path += "/" + plan.AgentID
		method = http.MethodPut
	}
	return client.AgentRequest(method, path, plan.Request)
}

// newAgentWriteCommand keeps create/update concise by using the shared --file configuration selector.
func newAgentWriteCommand(action string) *cobra.Command {
	use, count := action, 0
	// Updates name their stable identity explicitly; creation cannot accidentally overwrite another registration.
	if action == "update" {
		use += " <agent-id>"
		count = 1
	}
	return &cobra.Command{Use: use, Short: "Upload an Agent Card using the selected registration config", Args: cobra.ExactArgs(count), RunE: /* Each invocation uses the current shared CLI configuration and authentication. */ func(cmd *cobra.Command, args []string) error {
		request, err := buildAgentRequest(ConfigFile)
		// Invalid configuration cannot invoke management mutation.
		if err != nil {
			return err
		}
		client, err := getAPIClient()
		// Reuse the command-wide Engine, credential, timeout, and request ID settings.
		if err != nil {
			return err
		}
		id := ""
		// Only the explicit update form may replace an existing deployment card.
		if action == "update" {
			id = args[0]
		}
		plan, err := createAgentPlan(client, id, request)
		// A stale or unavailable target must be reviewed before replacement.
		if err != nil {
			return err
		}
		result, err := applyAgentPlan(client, plan)
		// Failed or uncertain writes cannot produce a successful CLI receipt.
		if err != nil {
			return err
		}
		return writeJSON(cmd, result)
	}}
}

// newAgentPlanCommand uses the same --file, --receipt-out, and --json vocabulary as other config plans.
func newAgentPlanCommand() *cobra.Command {
	var receipt string
	command := &cobra.Command{Use: "plan", Short: "Review an agent registration without changing Engine state", Args: cobra.NoArgs}
	command.Flags().StringVar(&receipt, "receipt-out", "", "Write the plan receipt to this path")
	addJSONOutputFlag(command)
	// The selected document owns the identity and card source; flags only control plan presentation.
	command.RunE = func(cmd *cobra.Command, _ []string) error {
		manifest, err := readAgentManifest(ConfigFile)
		// Unknown settings cannot disappear from a saved review.
		if err != nil {
			return err
		}
		request, err := buildAgentRequest(ConfigFile)
		// Card loading must succeed before a receipt can be considered reviewable.
		if err != nil {
			return err
		}
		client, err := getAPIClient()
		// Plans are bound to the configured Engine even when they only create a new identity.
		if err != nil {
			return err
		}
		plan, err := createAgentPlan(client, manifest.ID, request)
		// Update receipts preserve the exact server revision observed during review.
		if err != nil {
			return err
		}
		destination := receipt
		// Match the file-oriented config workflow when no explicit receipt destination is given.
		if destination == "" {
			destination = ConfigFile + ".plan.json"
		}
		raw, err := json.MarshalIndent(plan, "", "  ")
		// Serialization completes before replacing a previous local receipt.
		if err != nil {
			return err
		}
		// A receipt write must succeed before the command reports a completed review.
		if err := os.WriteFile(destination, append(raw, '\n'), 0600); err != nil {
			return err
		}
		// Machine consumers receive the same review bytes that apply will read.
		if wantsJSON(cmd) {
			return writeJSON(cmd, plan)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Agent plan saved to %s. Review it, then run fused-cli agent apply --receipt %s.\n", destination, destination)
		return err
	}
	return command
}

// newAgentApplyCommand reuses --receipt and --file without adding a second set of registration flags.
func newAgentApplyCommand() *cobra.Command {
	var receipt string
	command := &cobra.Command{Use: "apply", Short: "Apply a reviewed agent registration receipt", Args: cobra.NoArgs}
	command.Flags().StringVar(&receipt, "receipt", "", "Read the reviewed plan receipt from this path")
	// Saved cards are applied as reviewed; source URLs are not fetched again during mutation.
	command.RunE = func(cmd *cobra.Command, _ []string) error {
		path := receipt
		// A selected config locates its default receipt, matching the plan command's file convention.
		if path == "" && ConfigFile != "" {
			path = ConfigFile + ".plan.json"
		}
		// Applying requires concrete review bytes instead of an implicit new plan.
		if path == "" {
			return errors.New("select a plan with --receipt or its configuration with --file")
		}
		raw, err := os.ReadFile(path)
		// Missing receipts cannot fall back to a fresh overwrite request.
		if err != nil {
			return err
		}
		plan, err := decodeAgentReceipt(raw)
		// Malformed saved reviews never become partial management requests.
		if err != nil {
			return err
		}
		client, err := getAPIClient()
		// Current management authority is rechecked independently from receipt contents.
		if err != nil {
			return err
		}
		result, err := applyAgentPlan(client, plan)
		// Engine conflicts remain visible so callers can review a new revision.
		if err != nil {
			return err
		}
		return writeJSON(cmd, result)
	}
	return command
}

// newAgentControlCommand keeps IDs positional and declares only inputs relevant to each management action.
func newAgentControlCommand(action, use, description string, count int) *cobra.Command {
	return &cobra.Command{Use: use, Short: description, Args: cobra.ExactArgs(count), RunE: /* Each invocation uses the current shared CLI configuration and authentication. */ func(cmd *cobra.Command, args []string) error {
		client, err := getAPIClient()
		// Every action uses the existing shared management credential resolver.
		if err != nil {
			return err
		}
		path, method := "/agents", http.MethodGet
		var body any
		// Catalogue listing is the only operation without a specific registered deployment.
		if action != "list" {
			// A human-readable card name must never substitute for the stable identity being changed.
			if _, err := uuid.Parse(args[0]); err != nil {
				return errors.New("agent ID must be a UUID")
			}
			path += "/" + args[0]
		}
		// Finite actions exclude arbitrary URL or HTTP method overrides.
		switch action {
		// Card and catalogue inspection require no mutation body.
		case "show", "list":
		// Related metadata remains scoped to the selected deployment.
		case "history", "grants", "tokens":
			path += "/" + action
		// Explicit directed edges never infer a reverse or transitive grant.
		case "grant", "revoke":
			// Namespaces distinguish agent principals from app families with independently issued tokens.
			if _, err := uuid.Parse(args[2]); err != nil || (args[1] != "agent" && args[1] != "app") {
				return errors.New("use <target-agent-id> <agent|app> <caller-id>")
			}
			path += "/grants"
			method = http.MethodPut
			body = map[string]any{"caller": map[string]string{"kind": args[1], "id": args[2]}, "active": action == "grant"}
		// Token creation labels a separate deployment credential without embedding secrets in config.
		case "token":
			path += "/tokens"
			method = http.MethodPost
			body = map[string]string{"name": args[1]}
		// Revocation needs only the non-secret credential ID retained by the inventory.
		case "revoke-token":
			// Invalid handles cannot expand revocation to all credentials.
			if _, err := uuid.Parse(args[1]); err != nil {
				return errors.New("token ID must be a UUID")
			}
			path += "/tokens/" + args[1]
			method = http.MethodDelete
		// Lifecycle changes preserve both registration identity and history.
		case "disable", "enable":
			current, err := client.AgentRequest(http.MethodGet, path, nil)
			// A missing current revision cannot become an unconditional lifecycle overwrite.
			if err != nil {
				return err
			}
			var value struct {
				Revision int64 `json:"revision"`
			}
			// Concurrency protection requires an actual persisted revision.
			if json.Unmarshal(current, &value) != nil || value.Revision < 1 {
				return errors.New("invalid agent revision")
			}
			status := "disabled"
			// Re-enabling is explicit and does not recreate previously revoked grants.
			if action == "enable" {
				status = "active"
			}
			method = http.MethodPut
			body = map[string]any{"status": status, "expected_revision": value.Revision}
		}
		result, err := client.AgentRequest(method, path, body)
		// Control failures must not look like successfully changed access.
		if err != nil {
			return err
		}
		return writeJSON(cmd, result)
	}}
}

// init adds config-first agent registration beside the existing service and app management groups.
func init() {
	command := commandGroup("agent", "Register externally hosted agents and manage their callers")
	command.AddCommand(newAgentWriteCommand("register"), newAgentWriteCommand("update"), newAgentPlanCommand(), newAgentApplyCommand())
	command.AddCommand(newAgentControlCommand("list", "list", "List registered agents", 0), newAgentControlCommand("show", "show <agent-id>", "Show a registered agent", 1), newAgentControlCommand("history", "history <agent-id>", "Inspect Agent Card revisions", 1), newAgentControlCommand("grants", "grants <agent-id>", "Show incoming and outgoing caller grants", 1))
	command.AddCommand(newAgentControlCommand("grant", "grant <target-agent-id> <agent|app> <caller-id>", "Grant one caller access to a registered agent", 3), newAgentControlCommand("revoke", "revoke <target-agent-id> <agent|app> <caller-id>", "Revoke one caller's access", 3))
	command.AddCommand(newAgentControlCommand("enable", "enable <agent-id>", "Enable a registered deployment", 1), newAgentControlCommand("disable", "disable <agent-id>", "Disable a registered deployment", 1))
	token := commandGroup("token", "Manage dedicated agent runtime credentials")
	token.AddCommand(newAgentControlCommand("token", "create <agent-id> <label>", "Issue a one-time runtime token", 2), newAgentControlCommand("tokens", "list <agent-id>", "List token expiry and revocation handles", 1), newAgentControlCommand("revoke-token", "revoke <agent-id> <token-id>", "Revoke a runtime token", 2))
	command.AddCommand(token)
	RootCmd.AddCommand(command)
}
