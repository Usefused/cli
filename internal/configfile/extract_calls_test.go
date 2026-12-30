package configfile

import (
	"reflect"
	"strings"
	"testing"
)

// TestExtractFusedCallOperationsCoversQuotesCommentsTemplatesAndDynamicCalls verifies static
// `fused.call(...)` extraction handles quotes, static backticks, comments, and skips dynamic expressions.
func TestExtractFusedCallOperationsCoversQuotesCommentsTemplatesAndDynamicCalls(t *testing.T) {
	source := `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

// fused.call("commented:lineOp", {})
/*
  fused.call("commented:blockOp", {})
*/
const decoy = "fused.call('inside:stringLiteral', {})";
const decoyTemplate = ` + "`fused.call(\"inside:templateText\", {})`" + `;

export default app("billing-ops", { version: "1.0.0" }, () => {
  const run = useFunction({
    description: "Reconcile invoices",
    input: z.object({ id: z.string(), dynamicOp: z.string() }),
    output: z.object({ ok: z.boolean() }),
    async execute(input, ctx) {
      const a = await ctx.fused.call("acme-billing:getInvoice", { id: input.id });
      const b = await ctx.fused.call('slack:postMessage', { text: "hi" });
      const c = await ctx.fused.call(` + "`@acme/stripe:refundCharge`" + `, { id: input.id });
      const dup = await ctx.fused.call("acme-billing:getInvoice", { id: input.id });
      const dynamic1 = await ctx.fused.call(input.dynamicOp, {});
      const dynamic2 = await ctx.fused.call(` + "`stripe:${input.id}`" + `, {});
      const nested = ` + "`prefix ${await ctx.fused.call(\"github:createIssue\", {})}`" + `;
      const optional = await ctx.fused?.call<unknown>("linear:listIssues", {});
      const ignoredPrefix = notFused.call("fake:op", {});
      const ignoredMethod = ctx.fused.callApp("fake:appOp", {});
      void [a, b, c, dup, dynamic1, dynamic2, nested, optional, ignoredPrefix, ignoredMethod, decoy, decoyTemplate];
      return { ok: true };
    },
  });
  return { run };
});
`

	got, err := ExtractFusedCallOperations(source)
	// Valid TypeScript source must extract every static fused.call operation cleanly without error.
	if err != nil {
		t.Fatalf("ExtractFusedCallOperations: %v", err)
	}
	want := []string{
		"@acme/stripe:refundCharge",
		"acme-billing:getInvoice",
		"github:createIssue",
		"linear:listIssues",
		"slack:postMessage",
	}
	// Extracted operations must be deduplicated, sorted, and free of commented/string/dynamic decoys.
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractFusedCallOperations = %#v, want %#v", got, want)
	}
}

// TestExtractFusedCallOperationsFailsClosedOnMalformedOrOversizedSource verifies syntax and size bounds.
func TestExtractFusedCallOperationsFailsClosedOnMalformedOrOversizedSource(t *testing.T) {
	// Unterminated block comments must fail closed instead of dropping subsequent calls silently.
	if _, err := ExtractFusedCallOperations(`/* unterminated fused.call("svc:op")`); err == nil {
		t.Fatal("expected error for unterminated block comment")
	}
	// Oversized files exceeding the Capability App limit must fail closed locally.
	oversized := strings.Repeat(" ", maxCapabilityAppSourceBytes+1)
	if _, err := ExtractFusedCallOperations(oversized); err == nil {
		t.Fatal("expected error for oversized source")
	}
	// Files with only commented-out starter examples must return an empty slice cleanly.
	starter := `// const result = await fused.call("service-name:operationName", {});`
	got, err := ExtractFusedCallOperations(starter)
	// Commented starter code is valid and contains zero executable calls.
	if err != nil || len(got) != 0 {
		t.Fatalf("starter extraction = %#v, err=%v", got, err)
	}
}
