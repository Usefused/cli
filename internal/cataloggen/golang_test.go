package cataloggen

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/Usefused/cli/internal/api"
)

// assertValidGoCatalog verifies content passes ValidateGoCatalog and parses cleanly into a Go AST.
func assertValidGoCatalog(t *testing.T, content string) *ast.File {
	t.Helper()
	// Generated Go source must pass the strict parse + gofmt validation gate.
	if err := ValidateGoCatalog([]byte(content)); err != nil {
		t.Fatalf("ValidateGoCatalog failed: %v\n--- source ---\n%s", err, content)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fused_catalog_gen.go", content, parser.ParseComments)
	// Confirm go/parser builds a valid AST for structural assertions.
	if err != nil {
		t.Fatalf("parser.ParseFile failed: %v\n--- source ---\n%s", err, content)
	}
	return file
}

// TestRenderGoCatalogDeterministicStructsConstantsAndWrappers verifies sorting, constants, typed structs,
// json tags (required vs optional pointer), and typed fused.Call wrapper delegation.
func TestRenderGoCatalogDeterministicStructsConstantsAndWrappers(t *testing.T) {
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

	first, err := RenderGoCatalog(catalog, "billing")
	// Valid catalog rendering must succeed cleanly.
	if err != nil {
		t.Fatalf("RenderGoCatalog: %v", err)
	}
	assertValidGoCatalog(t, first)

	// Reversing operations and events must produce byte-identical Go output.
	reversed := &api.CatalogResponse{
		SchemaVersion: "1",
		Operations:    []api.CatalogOperationDescriptor{catalog.Operations[1], catalog.Operations[0]},
		Events:        []api.CatalogEventDescriptor{catalog.Events[1], catalog.Events[0]},
	}
	second, err := RenderGoCatalog(reversed, "billing")
	// Reversed catalog order must also render cleanly.
	if err != nil {
		t.Fatalf("RenderGoCatalog reversed: %v", err)
	}
	// Deterministic sorted generation ensures reproducible builds and stable drift checks.
	if first != second {
		t.Fatalf("rendered Go catalog is not deterministic:\n--- first ---\n%s\n--- second ---\n%s", first, second)
	}

	expectedSnippets := []string{
		goGeneratedHeaderComment,
		"package billing",
		`"context"`,
		`fused "github.com/Usefused/fused-go"`,
		`OpAcmeBillingGetInvoice = "acme-billing:getInvoice"`,
		`OpBillingOpsSummarizeOpenInvoices = "billing-ops:summarizeOpenInvoices"`,
		`EventGithubPush = "github:push"`,
		`EventStripeInvoicePaid = "stripe:invoice.paid"`,
		"type AcmeBillingGetInvoiceInput struct {",
		"InvoiceId string",
		"`json:\"invoiceId\"`",
		"XRegion",
		"*string",
		"`json:\"x-region,omitempty\"`",
		"type AcmeBillingGetInvoiceOutput struct {",
		"`json:\"notes,omitempty\"`",
		"type BillingOpsSummarizeOpenInvoicesInput struct{}",
		"Count            float64",
		"InvoiceIds       []string",
		"TotalAmountCents int64",
		"func AcmeBillingGetInvoice(ctx context.Context, client *fused.Client, input AcmeBillingGetInvoiceInput, opts ...fused.CallOption) (fused.ExecutionReceipt[AcmeBillingGetInvoiceOutput], error)",
		"return fused.Call[AcmeBillingGetInvoiceInput, AcmeBillingGetInvoiceOutput](ctx, client, OpAcmeBillingGetInvoice, input, opts...)",
		"func BillingOpsSummarizeOpenInvoices(ctx context.Context, client *fused.Client, input BillingOpsSummarizeOpenInvoicesInput, opts ...fused.CallOption) (fused.ExecutionReceipt[BillingOpsSummarizeOpenInvoicesOutput], error)",
		"return fused.Call[BillingOpsSummarizeOpenInvoicesInput, BillingOpsSummarizeOpenInvoicesOutput](ctx, client, OpBillingOpsSummarizeOpenInvoices, input, opts...)",
	}
	for _, snippet := range expectedSnippets {
		// Verify every required constant, struct tag, type, and fused.Call delegation wrapper is present.
		if !strings.Contains(first, snippet) {
			t.Fatalf("expected Go catalog to contain %q, got:\n%s", snippet, first)
		}
	}
	// Verify deterministic sorted order puts OpAcmeBillingGetInvoice ahead of OpBillingOpsSummarizeOpenInvoices.
	if strings.Index(first, "OpAcmeBillingGetInvoice") >= strings.Index(first, "OpBillingOpsSummarizeOpenInvoices") {
		t.Fatalf("operations are not sorted deterministically:\n%s", first)
	}
	// Verify deterministic sorted order puts EventGithubPush ahead of EventStripeInvoicePaid.
	if strings.Index(first, "EventGithubPush") >= strings.Index(first, "EventStripeInvoicePaid") {
		t.Fatalf("events are not sorted deterministically:\n%s", first)
	}
}

// TestRenderGoCatalogJSONSchemaConstructs verifies maps, refs, allOf, nullable unions, union fallbacks,
// nested structs, arrays, and special JSON keys such as literal "-".
func TestRenderGoCatalogJSONSchemaConstructs(t *testing.T) {
	tests := []struct {
		name      string
		schema    map[string]any
		wantParts []string
		forbid    []string
	}{
		{
			name:      "empty schema aliases any",
			schema:    map[string]any{},
			wantParts: []string{"type TestOpOutput = any"},
		},
		{
			name:      "nullable string type array aliases *string",
			schema:    map[string]any{"type": []any{"string", "null"}},
			wantParts: []string{"type TestOpOutput = *string"},
		},
		{
			name: "oneOf union degrades safely to any without orphan structs",
			schema: map[string]any{
				"oneOf": []any{
					map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}},
					map[string]any{"type": "object", "properties": map[string]any{"b": map[string]any{"type": "integer"}}},
				},
			},
			wantParts: []string{"type TestOpOutput = any"},
			forbid:    []string{"Variant"},
		},
		{
			name: "anyOf with object and null preserves struct pointer",
			schema: map[string]any{
				"type":     "object",
				"required": []any{"meta"},
				"properties": map[string]any{
					"meta": map[string]any{
						"anyOf": []any{
							map[string]any{
								"type":       "object",
								"required":   []any{"tag"},
								"properties": map[string]any{"tag": map[string]any{"type": "string"}},
							},
							map[string]any{"type": "null"},
						},
					},
				},
			},
			wantParts: []string{
				"type TestOpOutputMeta struct {",
				"Meta *TestOpOutputMeta `json:\"meta\"`",
			},
		},
		{
			name: "allOf merges local ref and object into one struct",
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
						"required":   []any{"total"},
						"properties": map[string]any{"total": map[string]any{"type": "integer"}},
					},
				},
			},
			wantParts: []string{
				"type TestOpOutput struct {",
				"Id    string `json:\"id\"`",
				"Total int64  `json:\"total\"`",
			},
		},
		{
			name: "typed map additionalProperties",
			schema: map[string]any{
				"type":                 "object",
				"additionalProperties": map[string]any{"type": "integer"},
			},
			wantParts: []string{"type TestOpOutput map[string]int64"},
		},
		{
			name: "RFC6901 escaped local ref",
			schema: map[string]any{
				"$defs": map[string]any{
					"a/b": map[string]any{
						"type":       "object",
						"required":   []any{"code"},
						"properties": map[string]any{"code": map[string]any{"type": "string"}},
					},
				},
				"$ref": "#/$defs/a~1b",
			},
			wantParts: []string{
				"type TestOpOutput struct {",
				"Code string `json:\"code\"`",
			},
		},
		{
			name: "literal dash property escapes json tag without ignoring field",
			schema: map[string]any{
				"type":     "object",
				"required": []any{"-"},
				"properties": map[string]any{
					"-": map[string]any{"type": "string"},
				},
			},
			wantParts: []string{"Field string `json:\"-,\""},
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
			rendered, err := RenderGoCatalog(catalog, "fusedcatalog")
			// Every valid schema construct must render into canonically formatted valid Go.
			if err != nil {
				t.Fatalf("RenderGoCatalog(%s): %v", tc.name, err)
			}
			assertValidGoCatalog(t, rendered)
			for _, part := range tc.wantParts {
				// Assert every expected declaration or tag snippet appears in the Go source.
				if !strings.Contains(rendered, part) {
					t.Fatalf("expected Go output to contain %q, got:\n%s", part, rendered)
				}
			}
			for _, forbidden := range tc.forbid {
				// Assert forbidden orphan declarations were not emitted.
				if strings.Contains(rendered, forbidden) {
					t.Fatalf("expected Go output not to contain %q, got:\n%s", forbidden, rendered)
				}
			}
		})
	}
}

// TestRenderGoCatalogSafetyInvariants verifies DAG DoS budgeting, external $ref refusal, cycles,
// tag/string injection resistance, package name rejection, and keyword/collision safety.
func TestRenderGoCatalogSafetyInvariants(t *testing.T) {
	// 1. Direct cyclic $ref must break cleanly to []any without infinite recursion.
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
	cyclicGo, err := RenderGoCatalog(cyclicCatalog, "fusedcatalog")
	// Cyclic schemas must terminate cleanly.
	if err != nil {
		t.Fatalf("RenderGoCatalog cyclic: %v", err)
	}
	assertValidGoCatalog(t, cyclicGo)
	// Recursive back-edge in cyclic $ref must degrade to []any.
	if !strings.Contains(cyclicGo, "Children []any `json:\"children\"`") {
		t.Fatalf("expected cyclic children field to be []any, got:\n%s", cyclicGo)
	}

	// 2. External $ref pointers must be refused fail-closed without I/O and degrade to any.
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
	extGo, err := RenderGoCatalog(externalCatalog, "fusedcatalog")
	// External refs must never perform I/O or abort generation.
	if err != nil {
		t.Fatalf("RenderGoCatalog external refs: %v", err)
	}
	assertValidGoCatalog(t, extGo)
	// External URLs/paths must never leak into emitted Go code.
	if strings.Contains(extGo, "attacker.invalid") || strings.Contains(extGo, "/etc/passwd") || strings.Contains(extGo, "other.json") {
		t.Fatalf("external $ref leaked into Go output:\n%s", extGo)
	}

	// 3. 15-level branching $defs DAG (2^15 leaf expansions) must be capped by maxSchemaNodes = 4096.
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
	dagGo, err := RenderGoCatalog(dagCatalog, "fusedcatalog")
	// Monotonic node budget must stop exponential DAG expansion cleanly.
	if err != nil {
		t.Fatalf("RenderGoCatalog DAG: %v", err)
	}
	assertValidGoCatalog(t, dagGo)
	// Truncated branches must surface any and keep output bounded well below exponential blowup.
	if !strings.Contains(dagGo, " any ") || len(dagGo) > 512*1024 {
		t.Fatalf("Go DAG output was not bounded by maxSchemaNodes: len=%d", len(dagGo))
	}

	// 4. Adversarial operation names, event names, and backtick/newline property keys must never inject Go code.
	injectedCatalog := &api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{
			{
				Operation: "svc:op\"\nfunc Pwn() {}\n//",
				Kind:      "service",
				InputSchema: map[string]any{
					"type":     "object",
					"required": []any{"bad`key\nfunc Evil() {}"},
					"properties": map[string]any{
						"bad`key\nfunc Evil() {}": map[string]any{"type": "string"},
						"bad\"key\n":              map[string]any{"type": "integer"},
					},
				},
			},
		},
		Events: []api.CatalogEventDescriptor{
			{Event: "ev:bad\"\nvar Pwned = 1\n//"},
		},
	}
	injectedGo, err := RenderGoCatalog(injectedCatalog, "fusedcatalog")
	// Adversarial characters must quote safely into valid Go AST.
	if err != nil {
		t.Fatalf("RenderGoCatalog injected: %v", err)
	}
	parsed := assertValidGoCatalog(t, injectedGo)
	// Verify no injected function or variable declaration exists in the parsed Go AST.
	for _, decl := range parsed.Decls {
		// Reject any injected function declaration named Pwn or Evil.
		if fn, ok := decl.(*ast.FuncDecl); ok && (fn.Name.Name == "Pwn" || fn.Name.Name == "Evil") {
			t.Fatalf("injected Go function %s parsed into AST:\n%s", fn.Name.Name, injectedGo)
		}
		// Reject any injected var declaration.
		if gd, ok := decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
			t.Fatalf("unexpected injected var declaration in Go AST:\n%s", injectedGo)
		}
	}

	// 5. Invalid Go package names must fail closed.
	for _, badPkg := range []string{"", "   ", "_", "my-pkg", "123pkg", "func", "package", "import", "pkg; evil", "pkg\n//evil", "pkg.sub", " fusedcatalog "} {
		// Every malformed or keyword package name must be rejected fail-closed.
		if _, err := RenderGoCatalog(&api.CatalogResponse{Operations: []api.CatalogOperationDescriptor{}}, badPkg); err == nil {
			t.Fatalf("RenderGoCatalog accepted invalid package name %q", badPkg)
		}
	}

	// 6. Operation collisions, field collisions, and Go keyword/special-function names must remain valid and distinct.
	collisionCatalog := &api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{
			{
				Operation: "acme-billing:get_invoice",
				Kind:      "service",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"foo-bar": map[string]any{"type": "string"},
						"foo_bar": map[string]any{"type": "integer"},
					},
				},
			},
			{
				Operation: "acme_billing:getInvoice",
				Kind:      "service",
			},
			{Operation: "func", Kind: "service"},
			{Operation: "init", Kind: "service"},
			{Operation: "main", Kind: "service"},
			{Operation: "context", Kind: "service"},
			{Operation: "fused", Kind: "service"},
			{Operation: "123:---", Kind: "service"},
		},
	}
	collisionGo, err := RenderGoCatalog(collisionCatalog, "fusedcatalog")
	// Colliding operations, colliding fields, and Go keywords must all render into valid Go.
	if err != nil {
		t.Fatalf("RenderGoCatalog collision: %v", err)
	}
	assertValidGoCatalog(t, collisionGo)
	// Colliding operations and struct fields must get deterministic disambiguated identifiers.
	if !strings.Contains(collisionGo, "OpAcmeBillingGetInvoice =") || !strings.Contains(collisionGo, "OpAcmeBillingGetInvoice2 =") || !strings.Contains(collisionGo, "FooBar2 *int64") {
		t.Fatalf("expected collision-disambiguated Go identifiers, got:\n%s", collisionGo)
	}
}

// TestRenderGoCatalogValidationAndEmptyCatalog verifies fail-closed catalog errors, empty Go compilation
// hygiene (no unused imports), and ValidateGoCatalog rejection of malformed or unformatted input.
func TestRenderGoCatalogValidationAndEmptyCatalog(t *testing.T) {
	// Nil catalog must fail closed.
	if _, err := RenderGoCatalog(nil, "fusedcatalog"); err == nil {
		t.Fatal("expected error for nil catalog")
	}
	// Blank operation name must fail closed.
	if _, err := RenderGoCatalog(&api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{{Operation: " ", Kind: "service"}},
	}, "fusedcatalog"); err == nil {
		t.Fatal("expected error for blank operation name")
	}
	// Duplicate trimmed operation name must fail closed.
	if _, err := RenderGoCatalog(&api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{
			{Operation: "svc:op", Kind: "service"},
			{Operation: " svc:op ", Kind: "service"},
		},
	}, "fusedcatalog"); err == nil {
		t.Fatal("expected error for duplicate trimmed operation name")
	}
	// Blank event name must fail closed.
	if _, err := RenderGoCatalog(&api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{},
		Events:     []api.CatalogEventDescriptor{{Event: "  "}},
	}, "fusedcatalog"); err == nil {
		t.Fatal("expected error for blank event name")
	}
	// Duplicate trimmed event name must fail closed.
	if _, err := RenderGoCatalog(&api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{},
		Events: []api.CatalogEventDescriptor{
			{Event: "github:push"},
			{Event: " github:push "},
		},
	}, "fusedcatalog"); err == nil {
		t.Fatal("expected error for duplicate trimmed event name")
	}

	// Empty operations list must emit valid Go without unused imports so `go build` succeeds cleanly.
	emptyGo, err := RenderGoCatalog(&api.CatalogResponse{
		Operations: []api.CatalogOperationDescriptor{},
		Events:     []api.CatalogEventDescriptor{{Event: "github:push"}},
	}, "fusedcatalog")
	// Empty operations catalog must render cleanly.
	if err != nil {
		t.Fatalf("RenderGoCatalog empty: %v", err)
	}
	assertValidGoCatalog(t, emptyGo)
	// Empty operations output must not emit unused imports while still emitting Event constants.
	if strings.Contains(emptyGo, "import (") || !strings.Contains(emptyGo, `EventGithubPush = "github:push"`) {
		t.Fatalf("unexpected empty Go catalog output:\n%s", emptyGo)
	}

	// ValidateGoCatalog must reject empty, non-UTF-8, missing header, syntax errors, and unformatted Go.
	badPayloads := [][]byte{
		nil,
		{0xff, 0xfe},
		[]byte("package demo\n"),
		[]byte(goGeneratedHeaderComment + "\n\npackage func\n"),
		[]byte(goGeneratedHeaderComment + "\n\npackage demo\nfunc broken(\n"),
		[]byte(goGeneratedHeaderComment + "\n\npackage   demo\n"),
	}
	for i, bad := range badPayloads {
		// Every invalid or unformatted Go payload must fail ValidateGoCatalog before atomic publication.
		if err := ValidateGoCatalog(bad); err == nil {
			t.Fatalf("ValidateGoCatalog accepted invalid payload #%d: %q", i, string(bad))
		}
	}
}

// TestRenderGoCatalogSurfaceQualifiedOperations verifies colliding primary, `/mcp`, `/a2a`, and scoped `@provider/slug/mcp`
// operations generate distinct, gofmt-clean Go constants, input/output types, and typed wrappers.
func TestRenderGoCatalogSurfaceQualifiedOperations(t *testing.T) {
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

	rendered, err := RenderGoCatalog(catalog, "fusedcatalog")
	// Surface-qualified MCP and A2A operations must generate valid, gofmt-formatted Go code.
	if err != nil {
		t.Fatalf("RenderGoCatalog surface-qualified: %v", err)
	}
	assertValidGoCatalog(t, rendered)
	for _, want := range []string{
		`"github-mcp:get_me"`,
		`"github-mcp/mcp:get_me"`,
		`"@acme/billing/mcp:search_invoices"`,
		`"dispute-agent/a2a:sendMessage"`,
		`OpGithubMcpGetMe`,
		`OpGithubMcpMcpGetMe`,
		`OpDisputeAgentA2aSendMessage`,
	} {
		// Every surface-qualified operation must emit a quoted string constant and collision-free Go identifier.
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered Go catalog missing %q:\n%s", want, rendered)
		}
	}
}
