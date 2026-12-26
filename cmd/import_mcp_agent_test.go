package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

// TestBuildSpecImportRequestSupportsMCPAndAgent verifies new CLI targets and additive destination flags.
func TestBuildSpecImportRequestSupportsMCPAndAgent(t *testing.T) {
	mcpReq, err := buildSpecImportRequest("", importSpecPlanOptions{
		name:               "Demo MCP",
		slug:               "demo-mcp",
		url:                "https://mcp.example.com/mcp",
		target:             "mcp",
		targetExplicit:     true,
		destinationVersion: "1.0.0",
	})
	// Explicit MCP URL imports with additive --destination-version must pass request validation.
	if err != nil {
		t.Fatalf("expected MCP request to succeed: %v", err)
	}
	// Preserve the explicit mcp target, remote URL, and destination attachment version verbatim.
	if mcpReq.TargetType != "mcp" || mcpReq.SourceURL != "https://mcp.example.com/mcp" || mcpReq.DestinationVersion != "1.0.0" {
		t.Fatalf("unexpected MCP request: %#v", mcpReq)
	}

	dir := t.TempDir()
	cardPath := filepath.Join(dir, "agent-card.json")
	// Persist a minimal inline A2A Agent Card fixture to exercise local auto-detection.
	if err := os.WriteFile(cardPath, []byte(`{"name":"Support","supportedInterfaces":[],"skills":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Auto-detecting an A2A card without --target must switch target_type from endpoints to agent.
	autoReq, err := buildSpecImportRequest(cardPath, importSpecPlanOptions{
		name:           "Support Agent",
		slug:           "support-agent",
		target:         "endpoints",
		targetExplicit: false,
	})
	// Local A2A cards must build cleanly without requiring an explicit --target flag.
	if err != nil {
		t.Fatalf("expected auto-detected agent request to succeed: %v", err)
	}
	// Verify auto-detection promoted target_type to agent and loaded the card bytes inline.
	if autoReq.TargetType != "agent" || autoReq.SourceContent == "" {
		t.Fatalf("expected agent target and content, got %#v", autoReq)
	}

	agentURLReq, err := buildSpecImportRequest("", importSpecPlanOptions{
		name:               "Support Agent",
		slug:               "support-agent",
		url:                "https://agent.example.com/.well-known/agent-card.json",
		target:             "agent",
		targetExplicit:     true,
		destinationVersion: "1.0.0",
	})
	// Explicit agent URL imports with additive --destination-version must pass validation.
	if err != nil {
		t.Fatalf("expected agent URL request to succeed: %v", err)
	}
	// Verify the explicit agent target and destination version are preserved for remote Agent Cards.
	if agentURLReq.TargetType != "agent" || agentURLReq.DestinationVersion != "1.0.0" {
		t.Fatalf("unexpected agent URL request: %#v", agentURLReq)
	}
}
