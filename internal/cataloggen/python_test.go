package cataloggen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/api"
)

// assertValidPythonStub verifies content passes both ValidatePythonStub and python3 -m ast when python3 is installed.
func assertValidPythonStub(t *testing.T, content string) {
	t.Helper()
	// Every generated stub must satisfy our standalone structural validator before atomic writes.
	if err := ValidatePythonStub([]byte(content)); err != nil {
		t.Fatalf("ValidatePythonStub failed: %v\n--- stub ---\n%s", err, content)
	}
	pyBin, err := exec.LookPath("python3")
	// Skip the external AST subprocess check only if python3 is unavailable in the test environment.
	if err != nil {
		return
	}
	tmpPath := filepath.Join(t.TempDir(), "fused_catalog.pyi")
	// Persist stub to a temporary file so `python3 -m ast` parses it cleanly.
	if err := os.WriteFile(tmpPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp python stub: %v", err)
	}
	cmd := exec.Command(pyBin, "-m", "ast", tmpPath)
	out, err := cmd.CombinedOutput()
	// Rendered .pyi stubs must parse with zero syntax errors under CPython's AST parser.
	if err != nil {
		t.Fatalf("python3 -m ast failed: %v\noutput:\n%s\n--- stub ---\n%s", err, string(out), content)
	}
}

// TestRenderPythonStubDeterministicAndOptionalInputs verifies deterministic sorting, TypedDict shapes,
// required/optional inputs, FusedClient/AsyncFusedClient overloads, and CATALOG_OPERATIONS/CATALOG_EVENTS constants.
func TestRenderPythonStubDeterministicAndOptionalInputs(t *testing.T) {
	optTrue := true
	optFalse := false

	catalog := &api.CatalogResponse{
		SchemaVersion: "1",
		Operations: []api.CatalogOperationDescriptor{
			{
				Operation:     "billing-ops:summarizeOpenInvoices",
				Kind:          "app",
				InputOptional: &optTrue,
				InputSchema: map[string]any{
					"type":                 "object",
					"additionalProperties": false,
				},
				OutputSchema: map[string]any{
					"type":     "object",
					"required": []any{"count", "invoiceIds", "totalAmountCents"},
					"properties": map[string]any{
						"totalAmountCents": map[string]any{"type": "integer"},
						"invoiceIds":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"count":            map[string]any{"type": "number"},
					},
				},
			},
			{
				Operation: "crm:listContacts",
				Kind:      "service",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"limit": map[string]any{"type": "integer"},
					},
				},
				OutputSchema: map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "string"},
				},
			},
			{
				Operation:     "acme-billing:getInvoice",
				Kind:          "service",
				InputOptional: &optFalse,
				InputSchema: map[string]any{
					"type":     "object",
					"required": []any{"invoiceId"},
					"properties": map[string]any{
						"invoiceId": map[string]any{"type": "string"},
						"x-region":  map[string]any{"type": "string"},
					},
				},
				OutputSchema: map[string]any{
					"type":     "object",
					"required": []any{"id", "status"},
					"properties": map[string]any{
						"status": map[string]any{"enum": []any{"open", "paid", "void"}},
						"id":     map[string]any{"type": "string"},
						"notes":  map[string]any{"type": "string", "nullable": true},
					},
				},
			},
		},
		Events: []api.CatalogEventDescriptor{
			{Event: "stripe:invoice.paid", Service: "stripe"},
			{Event: "github:push", Service: "github"},
		},
	}

	first, err := RenderPythonStub(catalog)
	// Valid catalog rendering must succeed cleanly.
	if err != nil {
		t.Fatalf("RenderPythonStub: %v", err)
	}
	assertValidPythonStub(t, first)

	// Reversing operations and events must produce byte-for-byte identical output.
	reversed := &api.CatalogResponse{
		SchemaVersion: "1",
		Operations:    []api.CatalogOperationDescriptor{catalog.Operations[2], catalog.Operations[1], catalog.Operations[0]},
		Events:        []api.CatalogEventDescriptor{catalog.Events[1], catalog.Events[0]},
	}
	second, err := RenderPythonStub(reversed)
	// Reversed catalog order must also render cleanly.
	if err != nil {
		t.Fatalf("RenderPythonStub reversed: %v", err)
	}
	// Deterministic sorting guarantees reproducible .pyi output regardless of wire order.
	if first != second {
		t.Fatalf("rendered Python stub is not deterministic:\n--- first ---\n%s\n--- second ---\n%s", first, second)
	}

	expectedSnippets := []string{
		pythonGeneratedHeaderComment,
		"from __future__ import annotations",
		"from collections.abc import Mapping",
		"from typing import Any, Literal, TypedDict, overload",
		"import fused_runtime",
		"CATALOG_OPERATIONS: tuple[str, ...] = (\n    \"acme-billing:getInvoice\",\n    \"billing-ops:summarizeOpenInvoices\",\n    \"crm:listContacts\",\n)",
		"CATALOG_EVENTS: tuple[str, ...] = (\n    \"github:push\",\n    \"stripe:invoice.paid\",\n)",
		"AcmeBillingGetInvoiceInput = TypedDict(",
		`"x-region": str,`,
		"class _AcmeBillingGetInvoiceOutputRequired(TypedDict):",
		`status: Literal["open", "paid", "void"]`,
		"class AcmeBillingGetInvoiceOutput(_AcmeBillingGetInvoiceOutputRequired, total=False):",
		"notes: str | None",
		"class BillingOpsSummarizeOpenInvoicesInput(TypedDict):\n    pass",
		"class BillingOpsSummarizeOpenInvoicesOutput(TypedDict):",
		"count: float",
		"invoiceIds: list[str]",
		"totalAmountCents: int",
		"class CrmListContactsInput(TypedDict, total=False):",
		"class FusedClient(fused_runtime.FusedClient):",
		"class AsyncFusedClient(fused_runtime.AsyncFusedClient):",
		"        operation: Literal[\"acme-billing:getInvoice\"],\n        input: AcmeBillingGetInvoiceInput,",
		"        operation: Literal[\"billing-ops:summarizeOpenInvoices\"],\n        input: BillingOpsSummarizeOpenInvoicesInput | None = ...,",
		"        operation: Literal[\"crm:listContacts\"],\n        input: CrmListContactsInput | None = ...,",
		"        *,\n        idempotency: bool = ...,\n        idempotency_key: str | None = ...,\n        selector: fused_runtime.RuntimeSelector | Mapping[str, Any] | None = ...,\n        pagination: fused_runtime.RuntimePaginationOptions | Mapping[str, Any] | None = ...,\n        wait_seconds: int | None = ...,\n        async_mode: bool = ...,\n        timeout_ms: int | None = ...,",
		"    def call(",
		"    async def call(",
		") -> fused_runtime.ExecutionReceipt[AcmeBillingGetInvoiceOutput]: ...",
		") -> fused_runtime.ExecutionReceipt[BillingOpsSummarizeOpenInvoicesOutput]: ...",
		") -> fused_runtime.ExecutionReceipt[list[str]]: ...",
		") -> fused_runtime.ExecutionReceipt[Any]: ...",
	}
	for _, snippet := range expectedSnippets {
		// Lock down key Python stub declarations, TypedDict patterns, and consolidated call() signatures.
		if !strings.Contains(first, snippet) {
			t.Fatalf("expected Python stub to contain %q, got:\n%s", snippet, first)
		}
	}
	// Verify nonexistent client keyword arguments and removed execute_raw methods are never emitted.
	for _, forbidden := range []string{"timeout:", "headers:", "**options:", "def execute_raw("} {
		// Fail closed if any unsupported keyword argument drifts into generated client stubs.
		if strings.Contains(first, forbidden) {
			t.Fatalf("Python stub must not emit unsupported parameter %q:\n%s", forbidden, first)
		}
	}
}

// TestRenderPythonStubJSONSchemaConstructs verifies refs, enums, consts, unions, allOf, tuples, maps, and keyword fields.
func TestRenderPythonStubJSONSchemaConstructs(t *testing.T) {
	tests := []struct {
		name     string
		schema   map[string]any
		wantType string
		wantDef  string
	}{
		{
			name:     "empty schema",
			schema:   map[string]any{},
			wantType: "Any",
		},
		{
			name:     "nullable string array type",
			schema:   map[string]any{"type": []any{"string", "null"}},
			wantType: "str | None",
		},
		{
			name:     "nullable enum avoids duplicate None",
			schema:   map[string]any{"enum": []any{"a", nil}, "nullable": true},
			wantType: `Literal["a"] | None`,
		},
		{
			name:     "const bool and int use Literal while float widens",
			schema:   map[string]any{"const": true},
			wantType: "Literal[True]",
		},
		{
			name:     "const non-integer float widens safely to float",
			schema:   map[string]any{"const": 1.5},
			wantType: "float",
		},
		{
			name: "oneOf union",
			schema: map[string]any{
				"oneOf": []any{
					map[string]any{"type": "string"},
					map[string]any{"type": "integer"},
				},
			},
			wantType: "str | int",
		},
		{
			name: "allOf merges object and local ref into one TypedDict",
			schema: map[string]any{
				"$defs": map[string]any{
					"Base": map[string]any{
						"type":       "object",
						"required":   []any{"id"},
						"properties": map[string]any{"id": map[string]any{"type": "string"}},
					},
				},
				"allOf": []any{
					map[string]any{"$ref": "#/$defs/Base"},
					map[string]any{
						"type":       "object",
						"required":   []any{"count"},
						"properties": map[string]any{"count": map[string]any{"type": "integer"}},
					},
				},
			},
			wantType: "TestOpOutput",
			wantDef:  "class TestOpOutput(TypedDict):\n    count: int\n    id: str",
		},
		{
			name: "RFC6901 escaped ref with nullable sibling",
			schema: map[string]any{
				"$defs": map[string]any{
					"a/b": map[string]any{
						"type":       "object",
						"required":   []any{"code"},
						"properties": map[string]any{"code": map[string]any{"type": "string"}},
					},
				},
				"$ref":     "#/$defs/a~1b",
				"nullable": true,
			},
			wantType: "TestOpOutput | None",
			wantDef:  "class TestOpOutput(TypedDict):\n    code: str",
		},
		{
			name: "typed dict map",
			schema: map[string]any{
				"type":                 "object",
				"additionalProperties": map[string]any{"type": "integer"},
			},
			wantType: "dict[str, int]",
		},
		{
			name: "fixed tuple via prefixItems",
			schema: map[string]any{
				"type": "array",
				"prefixItems": []any{
					map[string]any{"type": "string"},
					map[string]any{"type": "boolean"},
				},
				"items": false,
			},
			wantType: "tuple[str, bool]",
		},
		{
			name: "open tuple via prefixItems with rest widens to variadic tuple",
			schema: map[string]any{
				"type": "array",
				"prefixItems": []any{
					map[string]any{"type": "string"},
				},
				"items": map[string]any{"type": "number"},
			},
			wantType: "tuple[Any, ...]",
		},
		{
			name: "python keyword and dunder keys use functional TypedDict",
			schema: map[string]any{
				"type":     "object",
				"required": []any{"from", "__init__"},
				"properties": map[string]any{
					"from":     map[string]any{"type": "string"},
					"__init__": map[string]any{"type": "integer"},
				},
			},
			wantType: "TestOpOutput",
			wantDef:  `TestOpOutput = TypedDict(`,
		},
		{
			name: "annotation-shadowing field names use functional TypedDict",
			schema: map[string]any{
				"type":     "object",
				"required": []any{"str", "dict", "Mapping"},
				"properties": map[string]any{
					"str":     map[string]any{"type": "string"},
					"dict":    map[string]any{"type": "object"},
					"Mapping": map[string]any{"type": "boolean"},
				},
			},
			wantType: "TestOpOutput",
			wantDef:  `TestOpOutput = TypedDict(`,
		},
		{
			name: "ordinary field names like id remain in class-syntax TypedDict",
			schema: map[string]any{
				"type":     "object",
				"required": []any{"id"},
				"properties": map[string]any{
					"id": map[string]any{"type": "string"},
				},
			},
			wantType: "TestOpOutput",
			wantDef:  "class TestOpOutput(TypedDict):\n    id: str",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			catalog := &api.CatalogResponse{
				Operations: []api.CatalogOperationDescriptor{
					{
						Operation:    "test:op",
						Kind:         "service",
						OutputSchema: tc.schema,
					},
				},
			}
			rendered, err := RenderPythonStub(catalog)
			// Every valid schema construct must render into a valid Python stub.
			if err != nil {
				t.Fatalf("RenderPythonStub(%s): %v", tc.name, err)
			}
			assertValidPythonStub(t, rendered)
			wantReturn := ") -> fused_runtime.ExecutionReceipt[" + tc.wantType + "]: ..."
			// Verify the exact typed ExecutionReceipt return annotation on consolidated client call overloads.
			if !strings.Contains(rendered, wantReturn) {
				t.Fatalf("expected call return annotation %q in:\n%s", wantReturn, rendered)
			}
			// Verify expected TypedDict definition when applicable.
			if tc.wantDef != "" && !strings.Contains(rendered, tc.wantDef) {
				t.Fatalf("expected TypedDict definition %q in:\n%s", tc.wantDef, rendered)
			}
		})
	}
}

// TestRenderPythonStubSafetyInvariants verifies DAG DoS budgeting, external $ref refusal, cycles,
// escaping against code/comment injection, and keyword/builtin collision-free TypedDict naming.
func TestRenderPythonStubSafetyInvariants(t *testing.T) {
	// 1. Direct cyclic $ref must terminate cleanly with Any.
	cyclicCatalog := &api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{
			{
				Operation: "svc:cyclic",
				Kind:      "service",
				OutputSchema: map[string]any{
					"$defs": map[string]any{
						"Node": map[string]any{
							"type":     "object",
							"required": []any{"children"},
							"properties": map[string]any{
								"children": map[string]any{
									"type":  "array",
									"items": map[string]any{"$ref": "#/$defs/Node"},
								},
							},
						},
					},
					"$ref": "#/$defs/Node",
				},
			},
		},
	}
	cyclicStub, err := RenderPythonStub(cyclicCatalog)
	// Cyclic schemas must terminate cleanly instead of overflowing the stack.
	if err != nil {
		t.Fatalf("RenderPythonStub cyclic: %v", err)
	}
	assertValidPythonStub(t, cyclicStub)
	// Recursive back-edge in cyclic $ref must degrade cleanly to list[Any].
	if !strings.Contains(cyclicStub, "children: list[Any]") {
		t.Fatalf("expected cyclic children to degrade to list[Any], got:\n%s", cyclicStub)
	}

	// 2. External HTTP, file, and relative $ref pointers must be refused without I/O and degrade to Any.
	externalCatalog := &api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{
			{
				Operation:    "svc:extHttp",
				Kind:         "service",
				InputSchema:  map[string]any{"$ref": "https://attacker.invalid/schema.json"},
				OutputSchema: map[string]any{"$ref": "file:///etc/passwd"},
			},
			{
				Operation:    "svc:extRel",
				Kind:         "service",
				OutputSchema: map[string]any{"$ref": "../other.json#/defs/Secret"},
			},
		},
	}
	extStub, err := RenderPythonStub(externalCatalog)
	// External refs must never perform I/O or abort stub generation.
	if err != nil {
		t.Fatalf("RenderPythonStub external refs: %v", err)
	}
	assertValidPythonStub(t, extStub)
	// External ref targets must never appear in the emitted stub and must degrade to Any.
	if strings.Contains(extStub, "attacker.invalid") || strings.Contains(extStub, "/etc/passwd") || strings.Contains(extStub, "other.json") {
		t.Fatalf("external $ref leaked into Python stub:\n%s", extStub)
	}

	// 3. 15-level branching $defs DAG ("Billion Laughs": 2^15 leaf expansions) must be capped by maxSchemaNodes = 4096.
	defs := map[string]any{
		"L15": map[string]any{"type": "string"},
	}
	for level := 14; level >= 0; level-- {
		nextRef := map[string]any{"$ref": fmt.Sprintf("#/$defs/L%d", level+1)}
		defs[fmt.Sprintf("L%d", level)] = map[string]any{
			"type":     "object",
			"required": []any{"a", "b"},
			"properties": map[string]any{
				"a": nextRef,
				"b": nextRef,
			},
		}
	}
	dagCatalog := &api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{
			{
				Operation: "svc:dagBomb",
				Kind:      "service",
				InputSchema: map[string]any{
					"$defs": defs,
					"$ref":  "#/$defs/L0",
				},
			},
		},
	}
	dagStub, err := RenderPythonStub(dagCatalog)
	// Monotonic node budget must stop exponential DAG expansion cleanly.
	if err != nil {
		t.Fatalf("RenderPythonStub DAG: %v", err)
	}
	assertValidPythonStub(t, dagStub)
	// Truncated branches must surface Any and keep emitted stub size well bounded.
	if !strings.Contains(dagStub, ": Any") || len(dagStub) > 512*1024 {
		t.Fatalf("Python DAG output was not bounded by maxSchemaNodes: len=%d", len(dagStub))
	}

	// 4. Adversarial operation, event, property, and enum strings must never break out of literals or inject code.
	injectedCatalog := &api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{
			{
				Operation: "svc:op\"]\n# evil\nimport os\n\"",
				Kind:      "service",
				InputSchema: map[string]any{
					"enum": []any{"val\u2028break", "a\"b\\c", "\a\v\x00😀<tag>&"},
				},
				OutputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"bad\"key\n# injected": map[string]any{"type": "string"},
					},
				},
			},
		},
		Events: []api.CatalogEventDescriptor{
			{Event: "ev:bad\")\nimport sys\n#"},
		},
	}
	injectedStub, err := RenderPythonStub(injectedCatalog)
	// Adversarial characters must escape cleanly into valid Python AST.
	if err != nil {
		t.Fatalf("RenderPythonStub injected: %v", err)
	}
	assertValidPythonStub(t, injectedStub)
	// No raw line break, raw U+2028, or injected comment/import line may appear in emitted Python.
	if strings.Contains(injectedStub, "\u2028") || strings.Contains(injectedStub, "\n# evil") || strings.Contains(injectedStub, "\nimport os") || strings.Contains(injectedStub, "\nimport sys") {
		t.Fatalf("code or comment injection leaked into Python stub:\n%s", injectedStub)
	}

	// 5. Collision deduplication (_2) and Python keyword/builtin non-shadowing guarantees.
	collisionCatalog := &api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{
			{
				Operation: "acme-billing:get_invoice",
				Kind:      "service",
				InputSchema: map[string]any{
					"type":       "object",
					"required":   []any{"id"},
					"properties": map[string]any{"id": map[string]any{"type": "string"}},
				},
			},
			{
				Operation: "acme_billing:getInvoice",
				Kind:      "service",
				InputSchema: map[string]any{
					"type":       "object",
					"required":   []any{"id"},
					"properties": map[string]any{"id": map[string]any{"type": "integer"}},
				},
			},
			{
				Operation: "123:---",
				Kind:      "service",
				InputSchema: map[string]any{
					"type":       "object",
					"required":   []any{"class"},
					"properties": map[string]any{"class": map[string]any{"type": "string"}},
				},
			},
		},
	}
	collisionStub, err := RenderPythonStub(collisionCatalog)
	// Colliding operation names and numeric/symbol operations must deduplicate cleanly.
	if err != nil {
		t.Fatalf("RenderPythonStub collision: %v", err)
	}
	assertValidPythonStub(t, collisionStub)
	// Second colliding TypedDict must receive deterministic _2 suffix.
	if !strings.Contains(collisionStub, "class AcmeBillingGetInvoiceInput(TypedDict):") || !strings.Contains(collisionStub, "class AcmeBillingGetInvoiceInput_2(TypedDict):") {
		t.Fatalf("expected _2 deduplicated TypedDict names, got:\n%s", collisionStub)
	}

	// Direct allocator test proving Python keywords, builtins, and stub symbols are never shadowed.
	builder := newPythonStubBuilder()
	for _, reserved := range []string{"class", "None", "True", "False", "Exception", "ValueError", "Any", "TypedDict", "Mapping", "FusedClient", "AsyncFusedClient", "object", "dict", "str", "123", "---"} {
		got := builder.allocTypeName(reserved)
		// Allocated names must never collide with Python keywords, builtins, or stub symbols.
		if isPythonReservedTypeName(got) || !isSafePythonFieldIdentifier(got) {
			t.Fatalf("allocTypeName(%q) produced unsafe/reserved name %q", reserved, got)
		}
	}

	// Verify every annotation-referenced type symbol is rejected from class-syntax field names while ordinary names stay permitted.
	for _, shadow := range []string{"str", "int", "float", "bool", "list", "dict", "tuple", "Any", "Literal", "TypedDict", "Mapping", "overload", "fused_runtime"} {
		// Annotation-referenced type names must trigger functional TypedDict syntax to avoid class-body shadowing.
		if isSafePythonFieldIdentifier(shadow) {
			t.Fatalf("isSafePythonFieldIdentifier(%q) = true, want false", shadow)
		}
	}
	// Ordinary attribute names such as id remain valid in class-syntax TypedDicts.
	if !isSafePythonFieldIdentifier("id") {
		t.Fatal(`isSafePythonFieldIdentifier("id") = false, want true`)
	}
}

// TestRenderPythonStubValidationAndEmptyCatalog verifies fail-closed validation, trimming, empty catalogs, and validator rejection.
func TestRenderPythonStubValidationAndEmptyCatalog(t *testing.T) {
	// Nil catalog must fail closed.
	if _, err := RenderPythonStub(nil); err == nil {
		t.Fatal("expected error for nil catalog")
	}
	// Blank operation name must fail closed.
	if _, err := RenderPythonStub(&api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{{Operation: "  ", Kind: "service"}},
	}); err == nil {
		t.Fatal("expected error for blank operation name")
	}
	// Duplicate trimmed operation names must fail closed.
	if _, err := RenderPythonStub(&api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{
			{Operation: "svc:op", Kind: "service"},
			{Operation: " svc:op ", Kind: "service"},
		},
	}); err == nil {
		t.Fatal("expected error for duplicate trimmed operation name")
	}
	// Blank event name must fail closed.
	if _, err := RenderPythonStub(&api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{},
		Events:     []api.CatalogEventDescriptor{{Event: "  "}},
	}); err == nil {
		t.Fatal("expected error for blank event name")
	}
	// Duplicate trimmed event names must fail closed.
	if _, err := RenderPythonStub(&api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{},
		Events: []api.CatalogEventDescriptor{
			{Event: "github:push"},
			{Event: " github:push "},
		},
	}); err == nil {
		t.Fatal("expected error for duplicate trimmed event name")
	}

	// Empty operations and events must emit valid PEP 484 stubs with empty tuples and no lone @overload.
	emptyStub, err := RenderPythonStub(&api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{},
		Events:     []api.CatalogEventDescriptor{},
	})
	// Empty catalogs must render cleanly.
	if err != nil {
		t.Fatalf("RenderPythonStub empty: %v", err)
	}
	assertValidPythonStub(t, emptyStub)
	// Empty stub must declare empty tuples, omit lone @overload decorators, and expose fallback call signatures.
	if !strings.Contains(emptyStub, "CATALOG_OPERATIONS: tuple[str, ...] = ()") || !strings.Contains(emptyStub, "CATALOG_EVENTS: tuple[str, ...] = ()") || strings.Contains(emptyStub, "@overload\n") || !strings.Contains(emptyStub, "    def call(") || !strings.Contains(emptyStub, "    async def call(") || strings.Contains(emptyStub, "execute_raw") {
		t.Fatalf("unexpected empty Python stub:\n%s", emptyStub)
	}

	// ValidatePythonStub must reject empty, non-UTF-8, truncated, unclosed-string, and unbalanced stubs.
	validBase := emptyStub
	badPayloads := [][]byte{
		nil,
		{0xff, 0xfe},
		[]byte(pythonGeneratedHeaderComment + "\nfrom __future__ import annotations\n"),
		[]byte(validBase + "\nX = \"unterminated\n"),
		[]byte(validBase + "\nX = (1, 2\n"),
		[]byte(validBase + "\nX = \"line\u2028sep\"\n"),
	}
	for i, bad := range badPayloads {
		// Every malformed or truncated stub must be rejected before atomic publication.
		if err := ValidatePythonStub(bad); err == nil {
			t.Fatalf("ValidatePythonStub accepted invalid payload #%d: %q", i, string(bad))
		}
	}
}

// TestRenderPythonStubSurfaceQualifiedOperations verifies colliding primary, `/mcp`, `/a2a`, and scoped `@provider/slug/mcp`
// operations emit valid, distinct PEP 484 TypedDicts and Literal overloads.
func TestRenderPythonStubSurfaceQualifiedOperations(t *testing.T) {
	catalog := &api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{
			{
				Operation: "github-mcp:get_me",
				Kind:      "service",
				Target:    "github-mcp",
			},
			{
				Operation: "github-mcp/mcp:get_me",
				Kind:      "service",
				Target:    "github-mcp",
				InputSchema: map[string]any{
					"type":       "object",
					"required":   []any{"include_orgs"},
					"properties": map[string]any{"include_orgs": map[string]any{"type": "boolean"}},
				},
			},
			{
				Operation: "@acme/billing/mcp:search_invoices",
				Kind:      "service",
				Target:    "@acme/billing",
			},
			{
				Operation: "dispute-agent/a2a:sendMessage",
				Kind:      "service",
				Target:    "dispute-agent",
			},
		},
	}

	rendered, err := RenderPythonStub(catalog)
	// Surface-qualified MCP and A2A operations must emit valid Python stubs cleanly.
	if err != nil {
		t.Fatalf("RenderPythonStub surface-qualified: %v", err)
	}
	assertValidPythonStub(t, rendered)
	for _, want := range []string{
		`Literal["github-mcp:get_me"]`,
		`Literal["github-mcp/mcp:get_me"]`,
		`Literal["@acme/billing/mcp:search_invoices"]`,
		`Literal["dispute-agent/a2a:sendMessage"]`,
		`class GithubMcpMcpGetMeInput(TypedDict):`,
	} {
		// Every surface-qualified operation must receive a quoted Literal overload and valid TypedDict identifier.
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered Python stub missing %q:\n%s", want, rendered)
		}
	}
}
