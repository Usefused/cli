package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cliapi "github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
	tea "github.com/charmbracelet/bubbletea"
)

// TestPatchGrantAllowOperationsReplacesStarterAndDeduplicates verifies Grant allowlist patching across starter,
// multi-line, single-line, and duplicate-entry files while passing configfile.ParseGrantSource.
func TestPatchGrantAllowOperationsReplacesStarterAndDeduplicates(t *testing.T) {
	dir := t.TempDir()
	grantPath := filepath.Join(dir, "billing-agent.ts")

	// 1. Starter scaffold from `grant init` replaces "example-service:listItems" and its TODO comment.
	starter, err := renderGrantScaffold(grantInitSpec{
		name:               "billing-agent",
		bucket:             "default",
		allow:              []string{defaultGrantInitAllowOp},
		usesDefaultAllow:   true,
		allowDeveloperMint: true,
	}, grantPath)
	if err != nil {
		t.Fatalf("renderGrantScaffold: %v", err)
	}
	patched, added, skipped, err := patchGrantAllowOperations(starter, grantPath, []string{
		"stripe:GetCustomers",
		"stripe:PostRefunds",
	})
	if err != nil {
		t.Fatalf("patchGrantAllowOperations(starter): %v", err)
	}
	if len(added) != 2 || len(skipped) != 0 {
		t.Fatalf("added=%v skipped=%v, want 2 added, 0 skipped", added, skipped)
	}
	out := string(patched)
	if strings.Contains(out, defaultGrantInitAllowOp) || strings.Contains(out, "TODO: replace") {
		t.Fatalf("starter placeholder was not replaced:\n%s", out)
	}
	if !strings.Contains(out, `"stripe:GetCustomers"`) || !strings.Contains(out, `"stripe:PostRefunds"`) {
		t.Fatalf("expected added operations in patched grant:\n%s", out)
	}

	// 2. Appending a mix of existing and new operations deduplicates cleanly.
	patched2, added2, skipped2, err := patchGrantAllowOperations(patched, grantPath, []string{
		"stripe:GetCustomers",
		"billing-ops:run",
	})
	if err != nil {
		t.Fatalf("patchGrantAllowOperations(append): %v", err)
	}
	if len(added2) != 1 || added2[0] != "billing-ops:run" {
		t.Fatalf("added2=%v, want [billing-ops:run]", added2)
	}
	if len(skipped2) != 1 || skipped2[0] != "stripe:GetCustomers" {
		t.Fatalf("skipped2=%v, want [stripe:GetCustomers]", skipped2)
	}
	parsed, err := configfile.ParseGrantSource(patched2, grantPath)
	if err != nil {
		t.Fatalf("ParseGrantSource: %v", err)
	}
	if len(parsed.Grant.Allow) != 3 {
		t.Fatalf("parsed.Grant.Allow=%v, want 3 operations", parsed.Grant.Allow)
	}

	// 3. Re-adding only already-present operations is a byte-identical no-op.
	patched3, added3, skipped3, err := patchGrantAllowOperations(patched2, grantPath, []string{"stripe:GetCustomers"})
	if err != nil {
		t.Fatalf("patchGrantAllowOperations(noop): %v", err)
	}
	if len(added3) != 0 || len(skipped3) != 1 || !bytes.Equal(patched3, patched2) {
		t.Fatalf("expected no-op on duplicate add: added=%v skipped=%v", added3, skipped3)
	}

	// 4. Single-line allow array expands cleanly without corrupting surrounding properties.
	singleLine := []byte(`import { grant } from "@fused/runtime";
export default grant("mini", {
  bucket: "default",
  allow: ["stripe:GetCustomers"],
});
`)
	patchedSingle, addedSingle, _, err := patchGrantAllowOperations(singleLine, grantPath, []string{"stripe:PostRefunds"})
	if err != nil {
		t.Fatalf("patchGrantAllowOperations(singleLine): %v", err)
	}
	if len(addedSingle) != 1 || !strings.Contains(string(patchedSingle), `"stripe:PostRefunds"`) {
		t.Fatalf("single-line patch failed:\n%s", string(patchedSingle))
	}
}

// TestPatchAppExecuteOperationsInsertsCalls verifies that starter app files receive typed required/optional
// parameters inserted before `return`, and multi-function apps require `--fn`.
func TestPatchAppExecuteOperationsInsertsCalls(t *testing.T) {
	dir := t.TempDir()
	appPath := filepath.Join(dir, "payment.ts")

	starter, err := renderCapabilityAppScaffold("payment", "1.0.0", "", "", appPath)
	if err != nil {
		t.Fatalf("renderCapabilityAppScaffold: %v", err)
	}

	bodySchema, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"account_holder_name":  map[string]any{"type": "string"},
			"default_for_currency": map[string]any{"type": "boolean"},
		},
	})
	detail := &cliapi.ServiceOperationDetail{
		Name: "PostExternalAccountsId",
		Parameters: []cliapi.ServiceOperationParameter{
			{Name: "id", In: "path", Type: "string", Required: true},
		},
		RequestContent: &cliapi.ServiceRuntimeRequestContent{
			DefaultMediaType: "application/x-www-form-urlencoded",
			Required:         false,
			Representations: []cliapi.ServiceRuntimeRequestRepresentation{
				{
					MediaType: "application/x-www-form-urlencoded",
					Schema:    &cliapi.ServiceRuntimeSchemaContract{Raw: bodySchema},
				},
			},
		},
	}
	sel := finderSelection{
		Item: finderResultItem{
			CallID:      "stripe:PostExternalAccountsId",
			Integration: cliapi.Integration{Name: "PostExternalAccountsId"},
		},
		Detail: detail,
	}

	patched, fnName, added, err := patchAppExecuteOperations(starter, appPath, []finderSelection{sel}, "")
	if err != nil {
		t.Fatalf("patchAppExecuteOperations: %v", err)
	}
	if fnName != "run" || len(added) != 1 || added[0] != "stripe:PostExternalAccountsId" {
		t.Fatalf("fnName=%q added=%v, want run + stripe:PostExternalAccountsId", fnName, added)
	}
	out := string(patched)
	if !strings.Contains(out, "async execute(_input, { fused })") {
		t.Fatalf("expected active { fused } parameter:\n%s", out)
	}
	if !strings.Contains(out, `const postExternalAccountsId = await fused.call("stripe:PostExternalAccountsId", {`) {
		t.Fatalf("expected inserted fused.call statement:\n%s", out)
	}
	if !strings.Contains(out, `id: "",`) {
		t.Fatalf("expected required parameter id in call:\n%s", out)
	}
	if strings.Contains(out, `// account_holder_name`) {
		t.Fatalf("optional parameters should live in fused/generated/index.d.ts, not commented out in app code:\n%s", out)
	}
	callIdx := strings.Index(out, "await fused.call")
	returnIdx := strings.Index(out, "return { ok: true };")
	if callIdx < 0 || returnIdx < 0 || callIdx > returnIdx {
		t.Fatalf("expected call inserted before return:\n%s", out)
	}

	// Multi-function apps require --fn and support arrow-function execute definitions.
	multiApp := []byte(`import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

export default app("billing", { version: "1.0.0" }, () => {
  const fetchInvoice = useFunction({
    description: "Fetch invoice",
    input: z.object({}),
    output: z.object({ ok: z.boolean() }),
    async execute(_input, { fused }) {
      return { ok: true };
    },
  });
  const refund = useFunction({
    description: "Refund invoice",
    input: z.object({}),
    output: z.object({ ok: z.boolean() }),
    execute: async (_input, { fused }) => {
      return { ok: true };
    },
  });
  return { fetchInvoice, refund };
});
`)
	if _, _, _, err := patchAppExecuteOperations(multiApp, appPath, []finderSelection{sel}, ""); err == nil || !strings.Contains(err.Error(), "--fn") {
		t.Fatalf("expected --fn error on multi-function app, got %v", err)
	}
	patchedMulti, chosenFn, _, err := patchAppExecuteOperations(multiApp, appPath, []finderSelection{sel}, "refund")
	if err != nil {
		t.Fatalf("patchAppExecuteOperations(--fn refund): %v", err)
	}
	if chosenFn != "refund" {
		t.Fatalf("chosenFn=%q, want refund", chosenFn)
	}
	multiOut := string(patchedMulti)
	refundPos := strings.Index(multiOut, "const refund = useFunction")
	insertedPos := strings.Index(multiOut, "await fused.call")
	if insertedPos < refundPos {
		t.Fatalf("expected call inserted inside refund, not fetchInvoice:\n%s", multiOut)
	}
}

// TestResolveFinderWriteTargetGuards verifies mutually exclusive flags and missing-file preflight errors.
func TestResolveFinderWriteTargetGuards(t *testing.T) {
	if _, err := resolveFinderWriteTarget("payment", "billing-agent", ""); err == nil || !strings.Contains(err.Error(), "cannot be used together") {
		t.Fatalf("expected conflict error for --app + --grant, got %v", err)
	}
	if _, err := resolveFinderWriteTarget("", "", "run"); err == nil || !strings.Contains(err.Error(), "--fn requires --app") {
		t.Fatalf("expected --fn requires --app error, got %v", err)
	}
	if _, err := resolveFinderWriteTarget("", "nonexistent-grant-xyz", ""); err == nil || !strings.Contains(err.Error(), "grant init") {
		t.Fatalf("expected missing grant hint error, got %v", err)
	}
}

// TestFinderSpaceMultiSelectAndEmitToGrant verifies Space toggling, checkbox rendering, and multi-op Grant write-back.
func TestFinderSpaceMultiSelectAndEmitToGrant(t *testing.T) {
	dir := t.TempDir()
	grantPath := filepath.Join(dir, "ops-agent.ts")
	starter, err := renderGrantScaffold(grantInitSpec{
		name:               "ops-agent",
		bucket:             "default",
		allow:              []string{defaultGrantInitAllowOp},
		usesDefaultAllow:   true,
		allowDeveloperMint: true,
	}, grantPath)
	if err != nil {
		t.Fatalf("renderGrantScaffold: %v", err)
	}
	if err := os.WriteFile(grantPath, starter, 0o644); err != nil {
		t.Fatalf("write starter grant: %v", err)
	}

	target := finderWriteTarget{kind: finderWriteGrant, path: grantPath}
	opts := finderOptions{limit: 10, writeTarget: target}
	model := newOperationFinderModel(nil, []finderServiceTarget{{ServiceID: "svc-1", ServiceSlug: "stripe", Version: "v1"}}, opts)
	model.focus = finderFocusList
	model.items = []finderResultItem{
		{Target: finderServiceTarget{ServiceID: "svc-1", ServiceSlug: "stripe", Version: "v1"}, Integration: cliapi.Integration{Name: "GetCustomers"}, CallID: "stripe:GetCustomers"},
		{Target: finderServiceTarget{ServiceID: "svc-1", ServiceSlug: "stripe", Version: "v1"}, Integration: cliapi.Integration{Name: "PostRefunds"}, CallID: "stripe:PostRefunds"},
	}

	// Stage first item with Space, move down, stage second item with Space, then press Enter.
	m1, _ := model.Update(tea.KeyMsg{Type: tea.KeySpace})
	model = m1.(operationFinderModel)
	m2, _ := model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = m2.(operationFinderModel)
	m3, _ := model.Update(tea.KeyMsg{Type: tea.KeySpace})
	model = m3.(operationFinderModel)

	view := model.View()
	// Verify the header shows the staged badge and checkboxes before Enter applies them inline.
	if !strings.Contains(view, "[2 staged]") || !strings.Contains(view, "[x]") {
		t.Fatalf("expected multi-select badge and checkboxes in view:\n%s", view)
	}

	m4, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatalf("expected inline apply cmd on Enter in --grant mode")
	}
	applyMsg := cmd()
	// Enter in --grant mode applies inline and keeps the finder open instead of emitting tea.QuitMsg.
	if _, isQuit := applyMsg.(tea.QuitMsg); isQuit {
		t.Fatalf("expected finder to stay open after inline apply, got tea.QuitMsg")
	}
	m5, _ := m4.Update(applyMsg)
	finalModel := m5.(operationFinderModel)
	if len(finalModel.appliedCallIDs) != 2 {
		t.Fatalf("expected 2 applied operations, got %v (status=%q)", finalModel.appliedCallIDs, finalModel.statusMsg)
	}
	if !strings.Contains(finalModel.statusMsg, "Added 2 operation(s)") {
		t.Fatalf("unexpected status summary: %s", finalModel.statusMsg)
	}
	updated, err := os.ReadFile(grantPath)
	if err != nil {
		t.Fatalf("read updated grant: %v", err)
	}
	parsed, err := configfile.ParseGrantSource(updated, grantPath)
	if err != nil {
		t.Fatalf("ParseGrantSource(updated): %v", err)
	}
	if len(parsed.Grant.Allow) != 2 || parsed.Grant.Allow[0] != "stripe:GetCustomers" || parsed.Grant.Allow[1] != "stripe:PostRefunds" {
		t.Fatalf("parsed.Grant.Allow=%v, want [stripe:GetCustomers stripe:PostRefunds]", parsed.Grant.Allow)
	}
}
