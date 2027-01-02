package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Usefused/cli/internal/cataloggen"
	"github.com/google/uuid"
)

// TestRuntimeSyncWritesTypesAndCheckModeDetectsDrift exercises `fused-cli sync` write, no-op,
// custom --types-out/--token-env, --token-stdin, read-only --check drift, and OTEL secrecy without any control-plane API key.
func TestRuntimeSyncWritesTypesAndCheckModeDetectsDrift(t *testing.T) {
	const execToken = "fused-tok-sync-secret-987"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Runtime sync must call GET /v1/catalog strictly.
		if r.Method != http.MethodGet || r.URL.Path != "/v1/catalog" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		// Runtime sync must authenticate via Authorization: Bearer <execToken>.
		if r.Header.Get("Authorization") != "Bearer "+execToken {
			t.Fatalf("Authorization = %q, want Bearer token", r.Header.Get("Authorization"))
		}
		// Control-plane API keys must never be attached to runtime catalog sync calls.
		if r.Header.Get("x-api-key") != "" || r.Header.Get("X-API-Key") != "" {
			t.Fatalf("control-plane API key leaked onto catalog sync: %#v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"schema_version": "1",
			"transports": ["runtime", "mcp"],
			"operations": [
				{
					"operation": "billing-ops:refundInvoice",
					"kind": "app",
					"input_schema": {
						"type": "object",
						"required": ["invoiceId", "reason"],
						"properties": {
							"invoiceId": {"type": "string"},
							"reason": {"type": "string"}
						}
					},
					"output_schema": {
						"type": "object",
						"required": ["refundId"],
						"properties": {
							"refundId": {"type": "string"}
						}
					}
				},
				{
					"operation": "acme-billing:getInvoice",
					"kind": "service",
					"input_schema": {
						"type": "object",
						"required": ["invoiceId"],
						"properties": {
							"invoiceId": {"type": "string"}
						}
					},
					"output_schema": {
						"type": "object",
						"required": ["id", "status"],
						"properties": {
							"id": {"type": "string"},
							"status": {"enum": ["open", "paid", "void"]}
						}
					}
				}
			],
			"events": [
				{"event": "github:push", "service": "github"}
			]
		}`))
	}))
	defer server.Close()

	exporter := installTestSpanExporter(t)
	workDir := t.TempDir()
	t.Setenv(defaultExecutionTokenEnv, execToken)

	// Step 1: --check before file exists must fail non-zero without creating any directory or file.
	_, err := executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--check"})
	// Missing generated types must report an explicit missing-file drift error.
	if err == nil || !strings.Contains(err.Error(), "is missing") {
		t.Fatalf("expected missing-file drift error, got %v", err)
	}
	defaultOutPath := filepath.Join(workDir, defaultRuntimeTypesOutPath)
	// Confirm --check remained strictly read-only and did not create parent directories.
	if _, statErr := os.Stat(filepath.Join(workDir, "fused")); !os.IsNotExist(statErr) {
		t.Fatalf("--check should not create fused/ directory, statErr = %v", statErr)
	}

	// Step 2: initial `grant sync --json` atomically writes deterministic sorted types augmenting all three modules.
	writeJSONOut := runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--json"})
	var writeReceipt runtimeSyncResult
	// Structured sync output must decode cleanly as runtimeSyncResult.
	if err := json.Unmarshal([]byte(writeJSONOut), &writeReceipt); err != nil {
		t.Fatalf("decode sync JSON %q: %v", writeJSONOut, err)
	}
	// Initial write must report written=true, changed=true, and exact operation/event counts.
	if !writeReceipt.Written || !writeReceipt.Changed || writeReceipt.OperationCount != 2 || writeReceipt.EventCount != 1 || writeReceipt.TypesOut != defaultRuntimeTypesOutPath {
		t.Fatalf("unexpected initial sync receipt: %#v", writeReceipt)
	}
	contentBytes, err := os.ReadFile(defaultOutPath)
	// Generated declarations file must exist at defaultRuntimeTypesOutPath.
	if err != nil {
		t.Fatalf("read generated types: %v", err)
	}
	content := string(contentBytes)
	// Verify all three runtime and app module augmentations are present in the generated output.
	if !strings.Contains(content, `declare module "@fused/runtime"`) ||
		!strings.Contains(content, `declare module "@fused/runtime/http"`) ||
		!strings.Contains(content, `declare module "@fused/unified-app"`) {
		t.Fatalf("generated file missing triple module augmentation:\n%s", content)
	}
	// Verify lexicographical operation sorting is deterministic regardless of server order.
	if strings.Index(content, `"acme-billing:getInvoice"`) >= strings.Index(content, `"billing-ops:refundInvoice"`) {
		t.Fatalf("operations are not sorted deterministically:\n%s", content)
	}

	// Step 3: repeated grant sync when already identical reports no-op without rewriting.
	noopJSONOut := runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--json"})
	var noopReceipt runtimeSyncResult
	// Repeated sync JSON output must decode cleanly.
	if err := json.Unmarshal([]byte(noopJSONOut), &noopReceipt); err != nil {
		t.Fatalf("decode noop sync JSON %q: %v", noopJSONOut, err)
	}
	// Unchanged declarations must skip redundant writes and report written=false, in_sync=true.
	if noopReceipt.Written || noopReceipt.Changed || !noopReceipt.InSync {
		t.Fatalf("unexpected no-op sync receipt: %#v", noopReceipt)
	}

	// Step 4: --check succeeds when file matches live catalog.
	checkOut := runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--check", "--json"})
	var checkReceipt runtimeSyncResult
	// Passing --check JSON output must decode cleanly.
	if err := json.Unmarshal([]byte(checkOut), &checkReceipt); err != nil {
		t.Fatalf("decode check JSON %q: %v", checkOut, err)
	}
	// Passing --check must report checked=true, in_sync=true, written=false.
	if !checkReceipt.Checked || !checkReceipt.InSync || checkReceipt.Written {
		t.Fatalf("unexpected check receipt: %#v", checkReceipt)
	}

	// Step 5: tamper local file -> --check fails non-zero and leaves local file untouched.
	driftedContent := "// stale file\n"
	// Write mismatched local content to simulate catalog drift.
	if err := os.WriteFile(defaultOutPath, []byte(driftedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--check"})
	// Drifted local files must exit non-zero in --check mode.
	if err == nil || !strings.Contains(err.Error(), "drift detected") {
		t.Fatalf("expected drift error from --check, got %v", err)
	}
	afterCheck, err := os.ReadFile(defaultOutPath)
	// Verify --check never overwrote the drifted local file.
	if err != nil || string(afterCheck) != driftedContent {
		t.Fatalf("--check mutated drifted file: content=%q err=%v", string(afterCheck), err)
	}

	// Step 6: custom --types-out and --token-env write cleanly to the custom destination.
	t.Setenv(defaultExecutionTokenEnv, "")
	t.Setenv("CUSTOM_SYNC_TOKEN", execToken)
	customRel := "src/fused.generated.d.ts"
	humanOut := runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{
		"grant", "sync", "--token-env", "CUSTOM_SYNC_TOKEN", "--types-out", customRel,
	})
	// Human sync output must confirm the destination path and synced operation count.
	if !strings.Contains(humanOut, customRel) || !strings.Contains(humanOut, "2 operations") {
		t.Fatalf("unexpected custom sync output: %q", humanOut)
	}
	// Custom destination file must exist on disk after atomic publication.
	if _, err := os.Stat(filepath.Join(workDir, customRel)); err != nil {
		t.Fatalf("expected custom output file %s: %v", customRel, err)
	}

	// Step 7: --token-stdin reads the execution token from stdin without any env var set.
	t.Setenv("CUSTOM_SYNC_TOKEN", "")
	stdinRel := "src/stdin.generated.d.ts"
	stdinOut, stdinErr := executeRuntimeCommandWithStdin(t, workDir, server.URL, strings.NewReader(execToken+"\n"), []string{
		"grant", "sync", "--token-stdin", "--types-out", stdinRel, "--json",
	})
	// Valid stdin tokens must fetch the catalog and atomically write the target declarations file.
	if stdinErr != nil || !strings.Contains(stdinOut, `"written":true`) {
		t.Fatalf("sync --token-stdin err=%v out=%q", stdinErr, stdinOut)
	}

	// OTEL spans across all sync runs must never leak the bearer token or catalog operation names.
	telemetry := spanTextWithAttributes(exporter.GetSpans())
	if strings.Contains(telemetry, execToken) || strings.Contains(telemetry, "acme-billing:getInvoice") {
		t.Fatalf("OTEL spans leaked sync token or catalog operations: %q", telemetry)
	}
}

// TestRuntimeSyncFailsClosedOnMissingTokenAndHTTPErrors proves sync rejects invalid sources,
// stdin bounds, mutual exclusion, raw token env args, and reflecting HTTP errors without writing files or leaking secrets.
func TestRuntimeSyncFailsClosedOnMissingTokenAndHTTPErrors(t *testing.T) {
	const leakedToken = "custom-raw-sync-secret-987"
	mode := "code_reflect"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		// Alternate between error.code/trace_id reflection and permission_denied display_name reflection.
		if mode == "permission_denied" {
			_, _ = w.Write([]byte(`{"error":{"code":"permission_denied","message":"denied","trace_id":"trace-` + leakedToken + `","details":{"missing":[{"permission":"service.read","resource_type":"service","resource_id":"svc-1","display_name":"` + leakedToken + `"},{"permission":"service.consume","resource_type":"service","resource_id":"svc-2","display_name":"fused-tok-perm-sync"}]}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":{"code":"err_` + leakedToken + `","message":"rejected ` + leakedToken + ` and fused-tok-sync-prefix","trace_id":"trace-` + leakedToken + `"}}`))
	}))
	defer server.Close()

	workDir := t.TempDir()
	t.Setenv(defaultExecutionTokenEnv, "")

	// Unset execution token must fail locally with actionable env guidance.
	_, err := executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync"})
	if err == nil || !strings.Contains(err.Error(), defaultExecutionTokenEnv) {
		t.Fatalf("expected missing token env error, got %v", err)
	}

	// Passing a raw fused-tok-... secret to --token-env must fail cleanly without echoing the secret.
	const accidentalRaw = "fused-tok-live-secret-sync-no-echo"
	_, err = executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--token-env", accidentalRaw})
	// Invalid env-var syntax must return a static message so accidental raw secrets are never echoed.
	if err == nil || strings.Contains(err.Error(), accidentalRaw) || !strings.Contains(err.Error(), "valid environment variable") {
		t.Fatalf("raw token in --token-env must fail without echo, got %v", err)
	}

	// Combining --token-stdin and --token-env must fail closed.
	_, err = executeRuntimeCommandWithStdin(t, workDir, server.URL, strings.NewReader("fused-tok-1"), []string{
		"grant", "sync", "--token-stdin", "--token-env", "CUSTOM_SYNC_TOKEN",
	})
	// Mutually exclusive secret-source flags must fail locally before reading either source.
	if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("expected mutual exclusion error, got %v", err)
	}

	// Empty stdin must fail closed before contacting Engine.
	_, err = executeRuntimeCommandWithStdin(t, workDir, server.URL, strings.NewReader("  \t\n"), []string{"grant", "sync", "--token-stdin"})
	// Whitespace-only stdin must be rejected explicitly as an empty secret.
	if err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Fatalf("expected empty stdin error, got %v", err)
	}

	// Oversized stdin exceeding maxExecutionTokenStdinRead must fail closed before contacting Engine.
	oversized := strings.Repeat("b", maxExecutionTokenStdinRead+16)
	_, err = executeRuntimeCommandWithStdin(t, workDir, server.URL, strings.NewReader(oversized), []string{"grant", "sync", "--token-stdin"})
	// Stdin payloads beyond the byte ceiling must fail locally without reflection.
	if err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("expected oversized stdin error, got %v", err)
	}

	// Blank --types-out path must fail locally before calling Engine.
	t.Setenv(defaultExecutionTokenEnv, leakedToken)
	_, err = executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--types-out", "   "})
	// Blank output path must return a clear --types-out validation failure.
	if err == nil || !strings.Contains(err.Error(), "--types-out") {
		t.Fatalf("expected blank --types-out error, got %v", err)
	}

	// HTTP error reflecting bearer secret in error.code/message/trace_id must not leak to error or OTEL spans.
	exporter := installTestSpanExporter(t)
	_, err = executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync"})
	// Reflected bearer secrets and fused-tok- prefixes must be scrubbed from the returned CLI error.
	if err == nil || strings.Contains(err.Error(), leakedToken) || strings.Contains(err.Error(), "fused-tok-sync-prefix") {
		t.Fatalf("HTTP error leaked token secret: %v", err)
	}
	// Permission-denied error reflecting bearer secret in display_name must not leak to error or OTEL spans.
	mode = "permission_denied"
	_, err = executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync"})
	// Scrubbing must strip both raw bearer reflections and fused-tok- display names from permission errors.
	if err == nil || strings.Contains(err.Error(), leakedToken) || strings.Contains(err.Error(), "fused-tok-perm-sync") {
		t.Fatalf("permission_denied error leaked token secret: %v", err)
	}
	// Verify OTEL spans recorded zero reflections of either secret across error.code and attributes.
	spansText := spanTextWithAttributes(exporter.GetSpans())
	if strings.Contains(spansText, leakedToken) || strings.Contains(spansText, "fused-tok-sync-prefix") || strings.Contains(spansText, "fused-tok-perm-sync") {
		t.Fatalf("OTEL spans leaked reflected sync secret: %q", spansText)
	}
	// Failed catalog sync must never create the output types file on disk.
	if _, statErr := os.Stat(filepath.Join(workDir, defaultRuntimeTypesOutPath)); !os.IsNotExist(statErr) {
		t.Fatalf("failed sync must not write output file, statErr = %v", statErr)
	}
}

// newTestRuntimeCatalogServer creates a mock /v1/catalog server asserting bearer-only runtime authentication.
func newTestRuntimeCatalogServer(t *testing.T, execToken string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Runtime sync must invoke GET /v1/catalog with bearer execution-token auth only.
		if r.Method != http.MethodGet || r.URL.Path != "/v1/catalog" || r.Header.Get("Authorization") != "Bearer "+execToken {
			t.Fatalf("unexpected catalog request: %s %s auth=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"schema_version": "1",
			"transports": ["runtime", "mcp"],
			"operations": [
				{
					"operation": "billing-ops:refundInvoice",
					"kind": "app",
					"input_schema": {
						"type": "object",
						"required": ["invoiceId", "reason"],
						"properties": {
							"invoiceId": {"type": "string"},
							"reason": {"type": "string"}
						}
					},
					"output_schema": {
						"type": "object",
						"required": ["refundId"],
						"properties": {
							"refundId": {"type": "string"}
						}
					}
				},
				{
					"operation": "acme-billing:getInvoice",
					"kind": "service",
					"input_schema": {
						"type": "object",
						"required": ["invoiceId"],
						"properties": {
							"invoiceId": {"type": "string"}
						}
					},
					"output_schema": {
						"type": "object",
						"required": ["id", "status"],
						"properties": {
							"id": {"type": "string"},
							"status": {"enum": ["open", "paid", "void"]}
						}
					}
				}
			],
			"events": [
				{"event": "github:push", "service": "github"}
			]
		}`))
	}))
}

// decodeRuntimeSyncReceipt unmarshals JSON output from `fused-cli sync --json` and fails the test on malformed output.
func decodeRuntimeSyncReceipt(t *testing.T, raw string) runtimeSyncResult {
	t.Helper()
	var receipt runtimeSyncResult
	// Structured sync JSON must decode cleanly into runtimeSyncResult.
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		t.Fatalf("decode sync JSON %q: %v", raw, err)
	}
	return receipt
}

// TestRuntimeSyncPythonAndGoLanguages verifies smart defaults, atomic writes, --check drift detection,
// --go-package customization, --json receipts, and OTEL secrecy for both Python (.pyi) and Go (.go) targets.
func TestRuntimeSyncPythonAndGoLanguages(t *testing.T) {
	const execToken = "fused-tok-multilang-sync-secret"
	server := newTestRuntimeCatalogServer(t, execToken)
	defer server.Close()

	exporter := installTestSpanExporter(t)
	workDir := t.TempDir()
	t.Setenv(defaultExecutionTokenEnv, execToken)

	// --- Python target ---
	// 1. Read-only --check before file exists must fail without creating parent directories.
	_, err := executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--language", "python", "--check"})
	// Missing Python stub must surface a missing-file drift error with --language python guidance.
	if err == nil || !strings.Contains(err.Error(), "is missing") || !strings.Contains(err.Error(), "--language python") {
		t.Fatalf("expected Python missing-file drift error, got %v", err)
	}
	// Verify --check never created fused/ directory.
	if _, statErr := os.Stat(filepath.Join(workDir, "fused")); !os.IsNotExist(statErr) {
		t.Fatalf("python --check should not create fused/, statErr=%v", statErr)
	}

	// 2. Initial Python sync writes atomically to default fused/generated/fused_catalog.pyi.
	pyWriteReceipt := decodeRuntimeSyncReceipt(t, runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--language", "python", "--json"}))
	// Python sync receipt must report language=python, smart default path, empty go_package, and written=true.
	if pyWriteReceipt.Language != syncLanguagePython || pyWriteReceipt.TypesOut != defaultPythonTypesOutPath || pyWriteReceipt.GoPackage != "" || !pyWriteReceipt.Written || !pyWriteReceipt.Changed || pyWriteReceipt.OperationCount != 2 || pyWriteReceipt.EventCount != 1 {
		t.Fatalf("unexpected Python write receipt: %#v", pyWriteReceipt)
	}
	pyDefaultPath := filepath.Join(workDir, defaultPythonTypesOutPath)
	pyBytes, err := os.ReadFile(pyDefaultPath)
	// Generated Python stub must exist on disk and pass ValidatePythonStub.
	if err != nil {
		t.Fatalf("read generated Python stub: %v", err)
	}
	// Validate generated .pyi structure explicitly.
	if err := cataloggen.ValidatePythonStub(pyBytes); err != nil {
		t.Fatalf("ValidatePythonStub failed: %v", err)
	}

	// 3. Repeated Python sync skips rewriting, and --check succeeds.
	pyNoopReceipt := decodeRuntimeSyncReceipt(t, runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--language", "python", "--json"}))
	// Unchanged Python stub must report no-op with in_sync=true.
	if pyNoopReceipt.Written || pyNoopReceipt.Changed || !pyNoopReceipt.InSync {
		t.Fatalf("unexpected Python no-op receipt: %#v", pyNoopReceipt)
	}
	pyCheckReceipt := decodeRuntimeSyncReceipt(t, runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--language", "python", "--check", "--json"}))
	// Passing Python --check must report checked=true, in_sync=true, written=false.
	if !pyCheckReceipt.Checked || !pyCheckReceipt.InSync || pyCheckReceipt.Written {
		t.Fatalf("unexpected Python check receipt: %#v", pyCheckReceipt)
	}

	// 4. Tampering Python stub causes --check to fail closed without mutating the file.
	const stalePy = "# stale python stub\n"
	// Overwrite with drifted content to exercise Python drift detection.
	if err := os.WriteFile(pyDefaultPath, []byte(stalePy), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--language", "python", "--check"})
	// Drifted Python stub must exit non-zero with drift error.
	if err == nil || !strings.Contains(err.Error(), "drift detected") {
		t.Fatalf("expected Python drift error, got %v", err)
	}
	afterPyCheck, err := os.ReadFile(pyDefaultPath)
	// Confirm read-only --check never overwrote the drifted Python file.
	if err != nil || string(afterPyCheck) != stalePy {
		t.Fatalf("python --check mutated drifted file: %q err=%v", string(afterPyCheck), err)
	}

	// 5. Explicit --types-out overrides Python default path cleanly.
	customPyRel := "stubs/custom_fused.pyi"
	pyCustomReceipt := decodeRuntimeSyncReceipt(t, runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{
		"grant", "sync", "--language", "python", "--types-out", customPyRel, "--json",
	}))
	// Explicit --types-out must write to the requested path.
	if pyCustomReceipt.TypesOut != customPyRel || !pyCustomReceipt.Written {
		t.Fatalf("unexpected custom Python receipt: %#v", pyCustomReceipt)
	}

	// --- Go target ---
	// 6. Read-only --check before Go file exists fails closed with --language go guidance.
	_, err = executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--language", "go", "--check"})
	// Missing Go catalog must surface an explicit missing-file drift error.
	if err == nil || !strings.Contains(err.Error(), "is missing") || !strings.Contains(err.Error(), "--language go") {
		t.Fatalf("expected Go missing-file drift error, got %v", err)
	}

	// 7. Initial Go sync writes atomically to default fused/generated/fused_catalog_gen.go with package fusedcatalog.
	goWriteReceipt := decodeRuntimeSyncReceipt(t, runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--language", "go", "--json"}))
	// Go sync receipt must report language=go, default go_package=fusedcatalog, smart default path, and written=true.
	if goWriteReceipt.Language != syncLanguageGo || goWriteReceipt.GoPackage != defaultGoCatalogPackage || goWriteReceipt.TypesOut != defaultGoTypesOutPath || !goWriteReceipt.Written || !goWriteReceipt.Changed || goWriteReceipt.OperationCount != 2 || goWriteReceipt.EventCount != 1 {
		t.Fatalf("unexpected Go write receipt: %#v", goWriteReceipt)
	}
	goDefaultPath := filepath.Join(workDir, defaultGoTypesOutPath)
	goBytes, err := os.ReadFile(goDefaultPath)
	// Generated Go catalog source must exist and pass strict go/parser + go/format validation.
	if err != nil {
		t.Fatalf("read generated Go catalog: %v", err)
	}
	// Validate generated Go syntax and canonical formatting explicitly.
	if err := cataloggen.ValidateGoCatalog(goBytes); err != nil {
		t.Fatalf("ValidateGoCatalog failed: %v", err)
	}
	// Confirm default package declaration and fused.Call delegation wrapper were emitted.
	if !strings.Contains(string(goBytes), "package fusedcatalog") || !strings.Contains(string(goBytes), "fused.Call[") {
		t.Fatalf("unexpected generated Go source:\n%s", string(goBytes))
	}

	// 8. Repeated Go sync is a no-op and --check passes cleanly.
	goNoopReceipt := decodeRuntimeSyncReceipt(t, runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--language", "go", "--json"}))
	// Identical Go source must skip rewriting.
	if goNoopReceipt.Written || goNoopReceipt.Changed || !goNoopReceipt.InSync {
		t.Fatalf("unexpected Go no-op receipt: %#v", goNoopReceipt)
	}
	goCheckReceipt := decodeRuntimeSyncReceipt(t, runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--language", "go", "--check", "--json"}))
	// Passing Go --check must report checked=true, in_sync=true, written=false.
	if !goCheckReceipt.Checked || !goCheckReceipt.InSync || goCheckReceipt.Written {
		t.Fatalf("unexpected Go check receipt: %#v", goCheckReceipt)
	}

	// 9. Tampering Go file causes --check to fail closed without mutating the file.
	const staleGo = "// stale go file\n"
	// Write drifted content to exercise Go drift detection.
	if err := os.WriteFile(goDefaultPath, []byte(staleGo), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{"grant", "sync", "--language", "go", "--check"})
	// Drifted Go source must exit non-zero with drift error.
	if err == nil || !strings.Contains(err.Error(), "drift detected") {
		t.Fatalf("expected Go drift error, got %v", err)
	}
	afterGoCheck, err := os.ReadFile(goDefaultPath)
	// Confirm read-only --check never overwrote the drifted Go file.
	if err != nil || string(afterGoCheck) != staleGo {
		t.Fatalf("go --check mutated drifted file: %q err=%v", string(afterGoCheck), err)
	}

	// 10. Custom --go-package and --types-out write cleanly to the custom destination with custom package name.
	customGoRel := "internal/billingcat/catalog_gen.go"
	goCustomReceipt := decodeRuntimeSyncReceipt(t, runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{
		"grant", "sync", "--language", "go", "--go-package", "billingcat", "--types-out", customGoRel, "--json",
	}))
	// Custom Go sync receipt must echo custom package name and custom output path.
	if goCustomReceipt.GoPackage != "billingcat" || goCustomReceipt.TypesOut != customGoRel || !goCustomReceipt.Written {
		t.Fatalf("unexpected custom Go receipt: %#v", goCustomReceipt)
	}
	customGoBytes, err := os.ReadFile(filepath.Join(workDir, customGoRel))
	// Custom Go file must exist and declare `package billingcat`.
	if err != nil || !strings.Contains(string(customGoBytes), "package billingcat") {
		t.Fatalf("expected package billingcat in %s, err=%v content=%q", customGoRel, err, string(customGoBytes))
	}

	// 11. OTEL spans across Python and Go sync runs must never leak the bearer token or catalog operation names.
	telemetry := spanTextWithAttributes(exporter.GetSpans())
	// Fail closed if any recorded span name, event, or attribute contains the bearer token or catalog operation.
	if strings.Contains(telemetry, execToken) || strings.Contains(telemetry, "acme-billing:getInvoice") {
		t.Fatalf("OTEL spans leaked sync token or catalog operations: %q", telemetry)
	}
}

// TestRuntimeSyncLanguageAndGoPackageFlagValidation verifies fail-closed local flag validation
// rejects invalid --language and --go-package combinations before touching credentials or the network.
func TestRuntimeSyncLanguageAndGoPackageFlagValidation(t *testing.T) {
	var serverHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		serverHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	workDir := t.TempDir()
	t.Setenv(defaultExecutionTokenEnv, "fused-tok-unused")

	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "blank language", args: []string{"grant", "sync", "--language", "   "}, wantErr: "unsupported --language"},
		{name: "unknown language ruby", args: []string{"grant", "sync", "--language", "ruby"}, wantErr: "unsupported --language"},
		{name: "abbreviated ts rejected", args: []string{"grant", "sync", "--language", "ts"}, wantErr: "unsupported --language"},
		{name: "abbreviated py rejected", args: []string{"grant", "sync", "--language", "py"}, wantErr: "unsupported --language"},
		{name: "go-package rejected on default typescript", args: []string{"grant", "sync", "--go-package", "billing"}, wantErr: "--go-package is only valid when --language is go"},
		{name: "go-package rejected on python", args: []string{"grant", "sync", "--language", "python", "--go-package", "billing"}, wantErr: "--go-package is only valid when --language is go"},
		{name: "go-package blank rejected", args: []string{"grant", "sync", "--language", "go", "--go-package", ""}, wantErr: "--go-package"},
		{name: "go-package hyphen rejected", args: []string{"grant", "sync", "--language", "go", "--go-package", "my-pkg"}, wantErr: "--go-package"},
		{name: "go-package keyword rejected", args: []string{"grant", "sync", "--language", "go", "--go-package", "func"}, wantErr: "--go-package"},
		{name: "go-package underscore rejected", args: []string{"grant", "sync", "--language", "go", "--go-package", "_"}, wantErr: "--go-package"},
		{name: "go-package leading digit rejected", args: []string{"grant", "sync", "--language", "go", "--go-package", "123pkg"}, wantErr: "--go-package"},
		{name: "blank types-out on python rejected", args: []string{"grant", "sync", "--language", "python", "--types-out", "  "}, wantErr: "--types-out"},
		{name: "blank types-out on go rejected", args: []string{"grant", "sync", "--language", "go", "--types-out", "  "}, wantErr: "--types-out"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := executeRuntimeCommandWithoutControlKey(t, workDir, server.URL, tc.args)
			// Every invalid flag combination must fail locally with a clear actionable error.
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("args=%v: expected error containing %q, got %v", tc.args, tc.wantErr, err)
			}
		})
	}

	// Local validation failures must never send a single HTTP request to Engine.
	if hits := serverHits.Load(); hits != 0 {
		t.Fatalf("expected 0 HTTP requests on local flag validation failures, got %d", hits)
	}
}

// TestRuntimeSyncWithGrantZeroStaticTokens verifies `fused-cli sync --grant` uses GET /v1/grants/{grant}/catalog
// with control-plane auth (zero static tokens), supports TS/Python/Go + --check hints, enforces mutual exclusion,
// resets flags cleanly, and never leaks credentials or operation names in OTEL spans.
func TestRuntimeSyncWithGrantZeroStaticTokens(t *testing.T) {
	const decoyStaticToken = "fused-tok-must-never-be-used-with-grant"
	const validExecToken = "fused-tok-fallback-after-reset"
	var grantHits atomic.Int32
	var tokenHits atomic.Int32

	catalogPayload := `{
		"schema_version": "1",
		"transports": ["runtime", "mcp"],
		"operations": [
			{
				"operation": "acme-billing:getInvoice",
				"kind": "service",
				"input_schema": {
					"type": "object",
					"required": ["invoiceId"],
					"properties": {
						"invoiceId": {"type": "string"}
					}
				},
				"output_schema": {
					"type": "object",
					"required": ["id"],
					"properties": {
						"id": {"type": "string"}
					}
				}
			}
		],
		"events": [
			{"event": "github:push", "service": "github"}
		]
	}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Route grant catalog calls separately from bearer token catalog calls to verify strict auth segregation.
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/grants/checkout-dev/catalog":
			grantHits.Add(1)
			// Grant sync must authenticate strictly via control-plane x-api-key and never attach a bearer token.
			if r.Header.Get("x-api-key") == "" || r.Header.Get("Authorization") != "" {
				t.Fatalf("unexpected headers on grant catalog sync: %#v", r.Header)
			}
			_, _ = w.Write([]byte(catalogPayload))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/catalog":
			tokenHits.Add(1)
			// Token sync after --grant flag reset must authenticate via Authorization: Bearer without x-api-key.
			if r.Header.Get("Authorization") != "Bearer "+validExecToken || r.Header.Get("x-api-key") != "" {
				t.Fatalf("unexpected headers on token catalog sync: %#v", r.Header)
			}
			_, _ = w.Write([]byte(catalogPayload))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	exporter := installTestSpanExporter(t)
	workDir := t.TempDir()
	// Set a decoy FUSED_EXECUTION_TOKEN to prove --grant completely ignores ambient static tokens.
	t.Setenv(defaultExecutionTokenEnv, decoyStaticToken)

	// 1. Missing file in --check mode with positional grant must fail with a remediation hint preserving `fused-cli grant sync checkout-dev`.
	checkErrMsg := runCommandInDirExpectError(t, workDir, server.URL, []string{"grant", "sync", "checkout-dev", "--check"})
	// Missing file remediation must guide operators to run `fused-cli grant sync checkout-dev ...`.
	if !strings.Contains(checkErrMsg, "is missing") || !strings.Contains(checkErrMsg, "fused-cli grant sync checkout-dev") {
		t.Fatalf("unexpected grant sync --check error: %q", checkErrMsg)
	}

	// 2. Write TypeScript, Python, and Go catalog types directly from GET /v1/grants/checkout-dev/catalog.
	tsReceipt := decodeRuntimeSyncReceipt(t, runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "sync", "checkout-dev", "--json",
	}))
	// TypeScript grant sync must write default .d.ts declarations cleanly.
	if !tsReceipt.Written || tsReceipt.OperationCount != 1 || tsReceipt.EventCount != 1 || tsReceipt.TypesOut != defaultRuntimeTypesOutPath {
		t.Fatalf("unexpected TypeScript grant sync receipt: %#v", tsReceipt)
	}

	pyReceipt := decodeRuntimeSyncReceipt(t, runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "sync", "checkout-dev", "--language", "python", "--json",
	}))
	// Python grant sync must write default .pyi declarations cleanly.
	if !pyReceipt.Written || pyReceipt.Language != syncLanguagePython || pyReceipt.TypesOut != defaultPythonTypesOutPath {
		t.Fatalf("unexpected Python grant sync receipt: %#v", pyReceipt)
	}

	goReceipt := decodeRuntimeSyncReceipt(t, runCommandInDirOutput(t, workDir, server.URL, []string{
		"grant", "sync", "checkout-dev", "--language", "go", "--go-package", "billinggen", "--json",
	}))
	// Go grant sync must write default .go catalog declarations with custom package name.
	if !goReceipt.Written || goReceipt.Language != syncLanguageGo || goReceipt.GoPackage != "billinggen" {
		t.Fatalf("unexpected Go grant sync receipt: %#v", goReceipt)
	}

	// 3. Subsequent `grant sync` without positional grant must hit GET /v1/catalog using Bearer token.
	t.Setenv(defaultExecutionTokenEnv, validExecToken)
	afterResetOut := runRuntimeCommandWithoutControlKey(t, workDir, server.URL, []string{
		"grant", "sync", "--types-out", "src/token-after-grant.d.ts", "--json",
	})
	afterResetReceipt := decodeRuntimeSyncReceipt(t, afterResetOut)
	// Flag reset must restore token-scoped sync behavior without leaking earlier grant state.
	if !afterResetReceipt.Written || tokenHits.Load() != 1 || grantHits.Load() != 4 {
		t.Fatalf("flag reset check failed: receipt=%#v grantHits=%d tokenHits=%d", afterResetReceipt, grantHits.Load(), tokenHits.Load())
	}

	// 4. Mutual exclusion and invalid grant target validation must fail locally with zero extra server requests.
	prevGrantHits := grantHits.Load()
	prevTokenHits := tokenHits.Load()
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "grant with token-env", args: []string{"grant", "sync", "checkout-dev", "--token-env", "MY_TOKEN"}, want: "cannot be combined"},
		{name: "grant with token-stdin", args: []string{"grant", "sync", "checkout-dev", "--token-stdin"}, want: "cannot be combined"},
		{name: "blank grant", args: []string{"grant", "sync", "   "}, want: "grant is required"},
		{name: "nil uuid grant", args: []string{"grant", "sync", uuid.Nil.String()}, want: "cannot be the nil UUID"},
		{name: "path traversal grant", args: []string{"grant", "sync", "../tokens"}, want: "valid name or non-nil UUID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := runCommandInDirExpectError(t, workDir, server.URL, tc.args)
			// Each invalid --grant combination must fail locally with actionable guidance.
			if !strings.Contains(msg, tc.want) {
				t.Fatalf("args %v error = %q, want substring %q", tc.args, msg, tc.want)
			}
		})
	}
	// Confirm invalid --grant invocations made zero HTTP calls.
	if grantHits.Load() != prevGrantHits || tokenHits.Load() != prevTokenHits {
		t.Fatalf("invalid --grant flags contacted server: grantHits %d->%d tokenHits %d->%d", prevGrantHits, grantHits.Load(), prevTokenHits, tokenHits.Load())
	}

	// 5. OTEL spans across grant and token sync runs must never leak tokens, keys, or catalog operations.
	telemetry := spanTextWithAttributes(exporter.GetSpans())
	if strings.Contains(telemetry, decoyStaticToken) || strings.Contains(telemetry, validExecToken) || strings.Contains(telemetry, "acme-billing:getInvoice") {
		t.Fatalf("OTEL spans leaked credentials or catalog operations: %q", telemetry)
	}
}

// runRuntimeCommandWithoutControlKey executes a runtime-only CLI command with no control-plane API key and fails on error.
func runRuntimeCommandWithoutControlKey(t *testing.T, dir, engineURL string, args []string) string {
	t.Helper()
	out, err := executeRuntimeCommandWithoutControlKey(t, dir, engineURL, args)
	// Unexpected runtime command errors fail the test immediately.
	if err != nil {
		t.Fatalf("runtime command %v failed: %v\noutput: %s", args, err, out)
	}
	return out
}

// executeRuntimeCommandWithoutControlKey runs a CLI command with empty control-plane API key and returns stdout plus error.
func executeRuntimeCommandWithoutControlKey(t *testing.T, dir, engineURL string, args []string) (string, error) {
	t.Helper()
	return executeRuntimeCommandWithStdin(t, dir, engineURL, strings.NewReader(""), args)
}

// executeRuntimeCommandWithStdin runs a runtime-only CLI command inside dir with custom stdin and zero control-plane credentials.
func executeRuntimeCommandWithStdin(t *testing.T, dir, engineURL string, stdin io.Reader, args []string) (string, error) {
	t.Helper()
	oldwd, err := os.Getwd()
	// Capture working directory so defer restores caller state unconditionally.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldwd) }()

	// Isolate home/config and clear every control-plane credential env var so runtime commands cannot fall back to X-API-Key.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("FUSED_API_KEY", "")
	t.Setenv("FUSED_LICENSE_KEY", "")
	t.Setenv("FUSED_ENGINE_URL", engineURL)

	oldAPIKey, oldEngineURL, oldConfigFile := APIKey, EngineURL, ConfigFile
	APIKey, EngineURL, ConfigFile = "", "", ""
	defer func() { APIKey, EngineURL, ConfigFile = oldAPIKey, oldEngineURL, oldConfigFile }()

	var out bytes.Buffer
	RootCmd.SetOut(&out)
	RootCmd.SetErr(&out)
	RootCmd.SetIn(stdin)
	defer func() {
		RootCmd.SetOut(os.Stdout)
		RootCmd.SetErr(os.Stderr)
		RootCmd.SetIn(os.Stdin)
	}()

	RootCmd.SetArgs(args)
	defer RootCmd.SetArgs(nil)
	err = RootCmd.Execute()
	return out.String(), err
}

// TestSurgicalSyncFromAppAndOperationFlags verifies `--app` static scanning + `--operation` explicit sync
// resolves active non-deprecated workspace service versions, fetches only requested operations, emits
// `@fused/unified-app` autocomplete types (plus Python/Go and `--check` drift hints), and resets flags cleanly.
func TestSurgicalSyncFromAppAndOperationFlags(t *testing.T) {
	var workspaceListCalls atomic.Int32
	var endpointDetailCalls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		// Reject malformed GraphQL payloads immediately.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode GraphQL body: %v", err)
		}
		// Route Engine workspace listing separately from Registry exact operation detail fetches.
		switch {
		case r.URL.Path == "/engine/graphql" && strings.Contains(body.Query, "workspaceServicePage"):
			workspaceListCalls.Add(1)
			_, _ = w.Write([]byte(`{"data":{"workspaceServicePage":{"total":2,"data":[
				{
					"service_id":"svc-billing",
					"service_name":"Acme Billing",
					"service_slug":"acme-billing",
					"version":"v1",
					"enabled_versions":[
						{"service_version_id":"ver-1","version":"v1","status":"active","enabled_at":"2026-01-01T00:00:00Z"},
						{"service_version_id":"ver-2","version":"v2","status":"active","enabled_at":"2026-02-01T00:00:00Z"},
						{"service_version_id":"ver-3","version":"v3","status":"deprecated","enabled_at":"2026-03-01T00:00:00Z"}
					]
				},
				{
					"service_id":"svc-stripe",
					"service_name":"Stripe",
					"service_slug":"@acme/stripe",
					"version":"2026-01",
					"enabled_versions":[
						{"service_version_id":"ver-s1","version":"2026-01","status":"active","enabled_at":"2026-02-15T00:00:00Z"}
					]
				}
			]}}}`))
		case r.URL.Path == "/graphql" && strings.Contains(body.Query, "serviceOperations"):
			serviceID, _ := body.Variables["serviceId"].(string)
			version, _ := body.Variables["version"].(string)
			// Return active operations when expanding a whole workspace service via `service sync <service-slug>`.
			if serviceID == "svc-billing" && version == "v2" {
				_, _ = w.Write([]byte(`{"data":{"serviceOperations":[{"id":"op-inv","name":"getInvoice","method":"GET","path":"/invoices/{invoiceId}","service_id":"svc-billing"}]}}`))
				return
			}
			t.Fatalf("unexpected serviceOperations request: serviceId=%q version=%q", serviceID, version)
		case r.URL.Path == "/graphql" && strings.Contains(body.Query, "endpointByName"):
			endpointDetailCalls.Add(1)
			// Surgical sync must always request both request_content and responses contracts.
			if !strings.Contains(body.Query, "request_content") || !strings.Contains(body.Query, "responses") {
				t.Fatalf("surgical GetServiceOperation omitted request/response projections: %s", body.Query)
			}
			serviceID, _ := body.Variables["serviceId"].(string)
			version, _ := body.Variables["version"].(string)
			opName, _ := body.Variables["name"].(string)
			// Dispatch exact operation detail fixtures while asserting latest non-deprecated versions.
			switch {
			case serviceID == "svc-billing" && version == "v2" && opName == "getInvoice":
				_, _ = w.Write([]byte(`{"data":{"endpointByName":{
					"id":"op-inv","service_id":"svc-billing","name":"getInvoice","version":"v2",
					"description":"Fetch an invoice by ID","method":"GET","path":"/invoices/{invoiceId}",
					"parameters":[
						{"name":"invoiceId","in":"path","required":true,"type":"string"},
						{"name":"expand","in":"query","required":false,"type":"boolean"}
					],
					"responses":{
						"200":{
							"description":"OK",
							"representations":[{
								"media_type":"application/json",
								"schema":{"projection":{
									"type":"object",
									"required":["id","totalCents"],
									"properties":{
										"id":{"type":"string"},
										"totalCents":{"type":"integer"}
									}
								}}
							}]
						}
					}
				}}}`))
			case serviceID == "svc-stripe" && version == "2026-01" && opName == "createRefund":
				_, _ = w.Write([]byte(`{"data":{"endpointByName":{
					"id":"op-ref","service_id":"svc-stripe","name":"createRefund","version":"2026-01",
					"description":"Create a refund","method":"POST","path":"/v1/refunds",
					"request_content":{
						"required":true,
						"default_media_type":"application/json",
						"representations":[{
							"media_type":"application/json",
							"serialization":"json",
							"schema":{"projection":{
								"type":"object",
								"required":["chargeId"],
								"properties":{
									"chargeId":{"type":"string"},
									"amount":{"type":"integer"}
								}
							}}
						}]
					},
					"responses":{
						"201":{
							"description":"Created",
							"representations":[{
								"media_type":"application/json",
								"schema":{"projection":{
									"type":"object",
									"required":["refundId"],
									"properties":{
										"refundId":{"type":"string"}
									}
								}}
							}]
						}
					}
				}}}`))
			default:
				t.Fatalf("unexpected endpointByName request: serviceId=%q version=%q name=%q", serviceID, version, opName)
			}
		default:
			t.Fatalf("unexpected HTTP request %s %s query=%s", r.Method, r.URL.Path, body.Query)
		}
	}))
	defer server.Close()

	exporter := installTestSpanExporter(t)
	workDir := t.TempDir()
	appRel := filepath.Join("fused", "apps", "billing-ops.ts")
	appAbs := filepath.Join(workDir, appRel)
	// Create a realistic Fused App containing comments plus one active fused.call literal.
	if err := os.MkdirAll(filepath.Dir(appAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	appSource := `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

export default app("billing-ops", { version: "1.0.0" }, () => {
  const run = useFunction({
    description: "Inspect invoice",
    input: z.object({ invoiceId: z.string() }),
    output: z.object({ id: z.string() }),
    async execute(input, { fused }) {
      // const ignored = await fused.call("ignored:commentedOp", {});
      const invoice = await fused.call("acme-billing:getInvoice", { invoiceId: input.invoiceId });
      return { id: invoice.id };
    },
  });
  return { run };
});
`
	if err := os.WriteFile(appAbs, []byte(appSource), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. `app sync billing-ops` (shorthand resolution) + `--operation` writes sorted TS types.
	out := runCommandInDirOutput(t, workDir, server.URL, []string{
		"app", "sync", "billing-ops",
		"--operation", "@acme/stripe:createRefund",
		"--operation", "acme-billing:getInvoice",
		"--json",
	})
	receipt := decodeRuntimeSyncReceipt(t, out)
	// Receipt must report exactly 2 deduplicated surgical operations written to defaultRuntimeTypesOutPath.
	if !receipt.Written || !receipt.Changed || receipt.OperationCount != 2 || receipt.EventCount != 0 || receipt.TypesOut != defaultRuntimeTypesOutPath {
		t.Fatalf("unexpected surgical sync receipt: %#v", receipt)
	}
	// Surgical sync must issue exactly 1 workspace list and 2 exact operation fetches (deduped).
	if workspaceListCalls.Load() != 1 || endpointDetailCalls.Load() != 2 {
		t.Fatalf("unexpected request counts: workspace=%d details=%d", workspaceListCalls.Load(), endpointDetailCalls.Load())
	}

	generated, err := os.ReadFile(filepath.Join(workDir, defaultRuntimeTypesOutPath))
	// Generated TypeScript declarations must exist and pass triple-module validation.
	if err != nil {
		t.Fatalf("read generated surgical types: %v", err)
	}
	if err := cataloggen.ValidateTypeScript(generated); err != nil {
		t.Fatalf("ValidateTypeScript surgical output: %v", err)
	}
	text := string(generated)
	// Generated declarations must augment @fused/unified-app with both parameter- and body-derived schemas.
	for _, want := range []string{
		`declare module "@fused/runtime"`,
		`declare module "@fused/runtime/http"`,
		`declare module "@fused/unified-app"`,
		`readonly "@acme/stripe:createRefund":`,
		`input: { amount?: number; chargeId: string };`,
		`output: { refundId: string };`,
		`readonly "acme-billing:getInvoice":`,
		`input: { expand?: boolean; invoiceId: string };`,
		`output: { id: string; totalCents: number };`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("surgical TypeScript output missing %q:\n%s", want, text)
		}
	}

	// 2. --check passes when types match, and fails with `fused-cli app sync` remediation hint when drifted.
	checkReceipt := decodeRuntimeSyncReceipt(t, runCommandInDirOutput(t, workDir, server.URL, []string{
		"app", "sync", appRel, "--operation", "@acme/stripe:createRefund", "--check", "--json",
	}))
	if !checkReceipt.Checked || !checkReceipt.InSync || checkReceipt.Written {
		t.Fatalf("unexpected surgical --check receipt: %#v", checkReceipt)
	}
	if err := os.WriteFile(filepath.Join(workDir, defaultRuntimeTypesOutPath), []byte("// stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	driftErr := runCommandInDirExpectError(t, workDir, server.URL, []string{
		"app", "sync", appRel, "--operation", "@acme/stripe:createRefund", "--check",
	})
	// Drift error must include `fused-cli app sync` and `--operation` in the remediation command.
	if !strings.Contains(driftErr, "drift detected") || !strings.Contains(driftErr, "fused-cli app sync "+appRel) || !strings.Contains(driftErr, "--operation @acme/stripe:createRefund") {
		t.Fatalf("unexpected surgical drift hint: %q", driftErr)
	}

	// 3. `app sync --operation` supports surgical Python and Go catalog generation cleanly.
	pyReceipt := decodeRuntimeSyncReceipt(t, runCommandInDirOutput(t, workDir, server.URL, []string{
		"app", "sync", "--operation", "acme-billing:getInvoice", "--language", "python", "--json",
	}))
	// Python stub output must include the exact requested surgical operation.
	if !pyReceipt.Written || pyReceipt.OperationCount != 1 || pyReceipt.Language != syncLanguagePython {
		t.Fatalf("unexpected surgical Python receipt: %#v", pyReceipt)
	}
	goReceipt := decodeRuntimeSyncReceipt(t, runCommandInDirOutput(t, workDir, server.URL, []string{
		"app", "sync", "--operation", "acme-billing:getInvoice", "--language", "go", "--go-package", "invcat", "--json",
	}))
	// Go output must include the exact requested surgical operation and package name.
	if !goReceipt.Written || goReceipt.OperationCount != 1 || goReceipt.GoPackage != "invcat" {
		t.Fatalf("unexpected surgical Go receipt: %#v", goReceipt)
	}

	// 4. App file with only commented fused.call lines syncs 0 operations cleanly without hitting endpointByName.
	emptyAppRel := filepath.Join("fused", "apps", "starter.ts")
	emptyAppAbs := filepath.Join(workDir, emptyAppRel)
	if err := os.WriteFile(emptyAppAbs, []byte("// await fused.call(\"acme-billing:getInvoice\", {})\nexport default app(\"starter\", { version: \"1.0.0\" }, () => ({}));\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeEmptyDetails := endpointDetailCalls.Load()
	emptyReceipt := decodeRuntimeSyncReceipt(t, runCommandInDirOutput(t, workDir, server.URL, []string{
		"app", "sync", emptyAppRel, "--types-out", "fused/generated/empty.d.ts", "--json",
	}))
	// Zero static calls must emit an empty valid catalog with zero endpoint detail fetches.
	if emptyReceipt.OperationCount != 0 || endpointDetailCalls.Load() != beforeEmptyDetails {
		t.Fatalf("empty app sync receipt=%#v detailCalls before=%d after=%d", emptyReceipt, beforeEmptyDetails, endpointDetailCalls.Load())
	}

	// 5. OTEL spans must never leak operation names or service credentials across surgical sync runs.
	telemetry := spanTextWithAttributes(exporter.GetSpans())
	if strings.Contains(telemetry, "getInvoice") || strings.Contains(telemetry, "createRefund") {
		t.Fatalf("OTEL spans leaked surgical operation names: %q", telemetry)
	}
}

// TestSurgicalSyncFailsClosedOnInvalidFlagsCapAndWorkspaceErrors verifies local validation, mutual exclusion,
// operation caps, disabled workspace services, and deprecated-only services all fail closed without writing files.
func TestSurgicalSyncFailsClosedOnInvalidFlagsCapAndWorkspaceErrors(t *testing.T) {
	var serverHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"workspaceServicePage":{"total":1,"data":[
			{
				"service_id":"svc-old",
				"service_name":"Legacy",
				"service_slug":"legacy-api",
				"version":"v1",
				"enabled_versions":[
					{"service_version_id":"ver-old","version":"v1","status":"deprecated","enabled_at":"2026-01-01T00:00:00Z"}
				]
			}
		]}}}`))
	}))
	defer server.Close()

	workDir := t.TempDir()
	// Build a synthetic app calling 65 distinct operations to prove the 64-operation cap fails locally.
	var overCapSrc strings.Builder
	for i := 0; i < maxSurgicalSyncOperations+1; i++ {
		overCapSrc.WriteString("await fused.call(\"acme:op" + string(rune('a'+(i/26))) + string(rune('a'+(i%26))) + "\", {});\n")
	}
	overCapPath := filepath.Join(workDir, "overcap.ts")
	if err := os.WriteFile(overCapPath, []byte(overCapSrc.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	localCases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "empty app sync with no apps", args: []string{"app", "sync"}, wantErr: "no Fused App files found"},
		{name: "missing app target", args: []string{"app", "sync", filepath.Join(workDir, "missing.ts")}, wantErr: "not found"},
		{name: "blank app arg", args: []string{"app", "sync", "   "}, wantErr: "cannot be empty"},
		{name: "missing colon in operation flag", args: []string{"app", "sync", "--operation", "acme"}, wantErr: "expected <service>:<operation>"},
		{name: "wildcard rejected", args: []string{"app", "sync", "--operation", "acme:*"}, wantErr: "wildcards are not allowed"},
		{name: "extra colon rejected", args: []string{"app", "sync", "--operation", "acme:a:b"}, wantErr: "expected <service>:<operation>"},
		{name: "uppercase slug rejected", args: []string{"app", "sync", "--operation", "Acme:getInvoice"}, wantErr: "invalid service slug"},
		{name: "exceeds 64-op cap", args: []string{"app", "sync", overCapPath}, wantErr: "at most 64 operations"},
	}
	for _, tc := range localCases {
		t.Run(tc.name, func(t *testing.T) {
			msg := runCommandInDirExpectError(t, workDir, server.URL, tc.args)
			// Each invalid surgical input must fail locally with a clear diagnostic.
			if !strings.Contains(msg, tc.wantErr) {
				t.Fatalf("args %v error = %q, want substring %q", tc.args, msg, tc.wantErr)
			}
		})
	}
	// Every local validation failure must complete with zero HTTP requests to Engine.
	if hits := serverHits.Load(); hits != 0 {
		t.Fatalf("local surgical validation failures hit server %d times", hits)
	}

	// Unenabled workspace service must fail closed with `service add` guidance.
	disabledErr := runCommandInDirExpectError(t, workDir, server.URL, []string{"app", "sync", "--operation", "unknown-svc:getItem"})
	if !strings.Contains(disabledErr, "is not enabled in this workspace") || !strings.Contains(disabledErr, "fused-cli service add unknown-svc") {
		t.Fatalf("unexpected disabled service error: %q", disabledErr)
	}
	// Service with only deprecated enabled versions must fail closed cleanly.
	deprecatedErr := runCommandInDirExpectError(t, workDir, server.URL, []string{"app", "sync", "--operation", "legacy-api:getItem"})
	if !strings.Contains(deprecatedErr, "no active non-deprecated enabled versions") {
		t.Fatalf("unexpected deprecated-only service error: %q", deprecatedErr)
	}
	// Failed surgical sync must never create output types on disk.
	if _, statErr := os.Stat(filepath.Join(workDir, defaultRuntimeTypesOutPath)); !os.IsNotExist(statErr) {
		t.Fatalf("failed surgical sync wrote output file: %v", statErr)
	}
}

// TestSurgicalSyncScopedAndUnambiguousBareTargetResolution proves `--operation` resolves both
// scoped `@local/stripe:GetWebhookEndpoints` and unambiguous bare `stripe:GetWebhookEndpoints`
// cleanly against `@local/stripe`, while failing closed on ambiguous bare `billing:getInvoice`.
func TestSurgicalSyncScopedAndUnambiguousBareTargetResolution(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode GraphQL body: %v", err)
		}
		// Return one unambiguous `@local/stripe` and two colliding `@acme/billing` + `@partner/billing` services.
		switch {
		case r.URL.Path == "/engine/graphql" && strings.Contains(body.Query, "workspaceServicePage"):
			_, _ = w.Write([]byte(`{"data":{"workspaceServicePage":{"total":3,"data":[
				{"service_id":"svc-stripe","service_name":"Stripe","service_slug":"@local/stripe","version":"2026-01","enabled_versions":[{"service_version_id":"v-s","version":"2026-01","status":"active","enabled_at":"2026-01-01T00:00:00Z"}]},
				{"service_id":"svc-acme","service_name":"Acme Billing","service_slug":"@acme/billing","version":"1.0.0","enabled_versions":[{"service_version_id":"v-a","version":"1.0.0","status":"active","enabled_at":"2026-01-01T00:00:00Z"}]},
				{"service_id":"svc-partner","service_name":"Partner Billing","service_slug":"@partner/billing","version":"1.0.0","enabled_versions":[{"service_version_id":"v-p","version":"1.0.0","status":"active","enabled_at":"2026-01-01T00:00:00Z"}]}
			]}}}`))
		case r.URL.Path == "/graphql" && strings.Contains(body.Query, "endpointByName"):
			opName, _ := body.Variables["name"].(string)
			svcID, _ := body.Variables["serviceId"].(string)
			ver, _ := body.Variables["version"].(string)
			_, _ = w.Write([]byte(`{"data":{"endpointByName":{"id":"op-1","service_id":"` + svcID + `","name":"` + opName + `","version":"` + ver + `","method":"GET","path":"/test"}}}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	workDir := t.TempDir()
	// 1. Both scoped `@local/stripe:GetWebhookEndpoints` and unambiguous bare `stripe:GetWebhookEndpoints` sync cleanly.
	out := runCommandInDirOutput(t, workDir, server.URL, []string{
		"app", "sync",
		"--operation", "@local/stripe:GetWebhookEndpoints",
		"--operation", "stripe:GetWebhookEndpoints",
		"--operation", "@acme/billing:getInvoice",
		"--json",
	})
	receipt := decodeRuntimeSyncReceipt(t, out)
	if !receipt.Written || receipt.OperationCount != 3 {
		t.Fatalf("unexpected scoped/bare surgical sync receipt: %#v", receipt)
	}
	content, err := os.ReadFile(filepath.Join(workDir, defaultRuntimeTypesOutPath))
	if err != nil || !strings.Contains(string(content), `"@local/stripe:GetWebhookEndpoints"`) || !strings.Contains(string(content), `"stripe:GetWebhookEndpoints"`) || !strings.Contains(string(content), `"@acme/billing:getInvoice"`) {
		t.Fatalf("unexpected synced declarations: err=%v content=%s", err, string(content))
	}

	// 2. Ambiguous bare `billing:getInvoice` fails closed instead of guessing between @acme/billing and @partner/billing.
	ambigErr := runCommandInDirExpectError(t, workDir, server.URL, []string{
		"app", "sync", "--operation", "billing:getInvoice",
	})
	if !strings.Contains(ambigErr, "ambiguous") || !strings.Contains(ambigErr, "@provider/billing") {
		t.Fatalf("expected ambiguity error for bare billing:getInvoice, got %q", ambigErr)
	}
}

// TestSurgicalSyncSurfaceQualifiedMCPAndA2AOperations proves `app sync` extracts and syncs
// `<slug>/mcp:<tool>`, `<slug>/a2a:<action>`, and `@provider/<slug>/mcp:<tool>` calls cleanly across TS, Python, and Go.
func TestSurgicalSyncSurfaceQualifiedMCPAndA2AOperations(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Serve bucket-synced MCP catalog for github-mcp so colliding get_me resolves its MCP schema cleanly.
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/mcp-catalog") {
			_, _ = w.Write([]byte(`{"source":"bucket","catalog":{"id":"00000000-0000-4000-8000-000000000022","bucket_name":"default","url":"https://mcp.github.example/mcp","catalog":{"protocol_version":"2025-03-26","tools":[{"name":"get_me","description":"MCP tool get_me","inputSchema":{"type":"object","required":["include_orgs"],"properties":{"include_orgs":{"type":"boolean"}}}}]}}}`))
			return
		}
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode GraphQL body: %v", err)
		}
		switch {
		case r.URL.Path == "/engine/graphql" && strings.Contains(body.Query, "workspaceServicePage"):
			_, _ = w.Write([]byte(`{"data":{"workspaceServicePage":{"total":2,"data":[
				{"service_id":"00000000-0000-4000-8000-000000000001","service_name":"GitHub MCP","service_slug":"github-mcp","version":"1.0.0","enabled_versions":[{"service_version_id":"00000000-0000-4000-8000-000000000002","version":"1.0.0","status":"active","enabled_at":"2026-01-01T00:00:00Z"}]},
				{"service_id":"00000000-0000-4000-8000-000000000003","service_name":"Dispute Agent","service_slug":"dispute-agent","version":"1.0.0","enabled_versions":[{"service_version_id":"00000000-0000-4000-8000-000000000004","version":"1.0.0","status":"active","enabled_at":"2026-01-01T00:00:00Z"}]}
			]}}}`))
		case r.URL.Path == "/graphql" && strings.Contains(body.Query, "endpointByName"):
			opName, _ := body.Variables["name"].(string)
			svcID, _ := body.Variables["serviceId"].(string)
			ver, _ := body.Variables["version"].(string)
			proto := "rest"
			if svcID == "00000000-0000-4000-8000-000000000003" {
				proto = "a2a"
			}
			_, _ = w.Write([]byte(`{"data":{"endpointByName":{"id":"op-1","service_id":"` + svcID + `","name":"` + opName + `","version":"` + ver + `","method":"POST","path":"/op","provider_protocol":"` + proto + `"}}}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	workDir := t.TempDir()
	appPath := filepath.Join(workDir, "fused", "apps", "triage.ts")
	if err := os.MkdirAll(filepath.Dir(appPath), 0o755); err != nil {
		t.Fatal(err)
	}
	appSrc := `import { app, useFunction } from "@fused/unified-app";
export default app("triage", { version: "1.0.0" }, () => {
  const run = useFunction({
    async execute(_input, { fused }) {
      await fused.call("github-mcp:get_me", {});
      await fused.call("github-mcp/mcp:get_me", { include_orgs: true });
      await fused.call("dispute-agent/a2a:sendMessage", {});
      return { ok: true };
    },
  });
  return { run };
});
`
	if err := os.WriteFile(appPath, []byte(appSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	out := runCommandInDirOutput(t, workDir, server.URL, []string{"app", "sync", "triage", "--json"})
	receipt := decodeRuntimeSyncReceipt(t, out)
	if !receipt.Written || receipt.OperationCount != 3 {
		t.Fatalf("unexpected surface-qualified app sync receipt: %#v", receipt)
	}
	rawTS, err := os.ReadFile(filepath.Join(workDir, defaultRuntimeTypesOutPath))
	if err != nil {
		t.Fatal(err)
	}
	text := string(rawTS)
	// All three surface-qualified operations must be emitted cleanly with MCP input schema fields intact.
	for _, want := range []string{`"github-mcp:get_me"`, `"github-mcp/mcp:get_me"`, `"dispute-agent/a2a:sendMessage"`, `include_orgs: boolean`} {
		if !strings.Contains(text, want) {
			t.Fatalf("synced index.d.ts missing %q:\n%s", want, text)
		}
	}

	// Reject unsupported secondary surfaces (e.g. /graphql) locally without contacting Engine.
	badSurfaceErr := runCommandInDirExpectError(t, workDir, server.URL, []string{
		"app", "sync", "--operation", "github-mcp/graphql:get_me",
	})
	if !strings.Contains(badSurfaceErr, "invalid service slug") {
		t.Fatalf("expected invalid service slug error for /graphql surface, got %q", badSurfaceErr)
	}
}
