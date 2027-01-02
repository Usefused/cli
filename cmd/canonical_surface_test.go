package cmd

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// TestProviderCredentialSetupHasOnePublicEntryPoint keeps setup under connect while bucket remove owns scoped deletion.
func TestProviderCredentialSetupHasOnePublicEntryPoint(t *testing.T) {
	// The redundant single-action `bucket credential` group must stay removed in favor of `bucket remove --service`.
	if command, rest, err := RootCmd.Find([]string{"bucket", "credential"}); err == nil && len(rest) == 0 && command != bucketCmd {
		t.Fatal("removed bucket credential group is still registered")
	}
	// Verify `bucket set --service` rejects provider secret writes and points to `connect`.
	msg := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", []string{"bucket", "set", "token=val", "--service", "github", "--type", "secret"})
	if !strings.Contains(msg, "fused-cli connect github") {
		t.Fatalf("expected bucket set --service --type secret to direct callers to connect, got %q", msg)
	}
}

// TestPublicCommandTreeRejectsCompatibilityAliases prevents hidden forwarding commands from returning unnoticed.
func TestPublicCommandTreeRejectsCompatibilityAliases(t *testing.T) {
	var walk func(*cobra.Command)
	walk = func(command *cobra.Command) {
		// Cobra owns its generated completion command, which is intentionally hidden from top-level help.
		if command.Parent() == RootCmd && command.Name() == "completion" {
			return
		}
		// Public commands have a single visible spelling; renamed paths cannot hide in help or completion.
		if len(command.Aliases) != 0 || command.Hidden || command.Deprecated != "" {
			t.Errorf("noncanonical command %s: aliases=%v hidden=%t deprecated=%q", command.CommandPath(), command.Aliases, command.Hidden, command.Deprecated)
		}
		checkFlag := func(flag *pflag.Flag) {
			// Normal short options remain supported; deprecated or hidden long options must not preserve old syntax.
			if flag.Hidden || flag.Deprecated != "" {
				t.Errorf("noncanonical flag %s --%s", command.CommandPath(), flag.Name)
			}
		}
		command.LocalNonPersistentFlags().VisitAll(checkFlag)
		command.PersistentFlags().VisitAll(checkFlag)
		for _, child := range command.Commands() {
			walk(child)
		}
	}
	walk(RootCmd)
	for _, name := range []string{"init", "plan", "apply", "validate", "sync", "import", "oauth", "sdk", "mcp", "rest", "api", "unified-app", "webhook", "extend", "secret", "value", "team", "user", "token", "auth", "oidc-provider", "agent"} {
		command, _, err := RootCmd.Find([]string{name})
		// Assert exact removal separately so a visible forwarding command also fails the contract.
		if err == nil && command != RootCmd {
			t.Errorf("removed root %s is still registered", name)
		}
	}
	// Verify removed workspace declarative commands stay unregistered without aliases or forwarders.
	for _, sub := range []string{"plan", "apply"} {
		if command, rest, err := RootCmd.Find([]string{"workspace", sub}); err == nil && len(rest) == 0 && command != workspaceCmd {
			t.Errorf("removed workspace subcommand %q is still registered", sub)
		}
	}
	// Verify docs-only import commands live under `service import` without spec-plan or legacy docs subcommands.
	for _, sub := range []string{"discover", "apply", "status"} {
		if command, rest, err := RootCmd.Find([]string{"service", "import", sub}); err != nil || len(rest) != 0 || command == serviceImportCmd || command.Name() != sub {
			t.Errorf("canonical service import %s command is missing: target=%v rest=%v err=%v", sub, command, rest, err)
		}
	}
	for _, sub := range []string{"plan", "docs"} {
		if command, rest, err := RootCmd.Find([]string{"service", "import", sub}); err == nil && len(rest) == 0 && command != serviceImportCmd {
			t.Errorf("removed service import subcommand %q is still registered", sub)
		}
	}
	// Verify symmetric declarative `<noun> init|validate|plan|apply|sync` commands exist across service, app, and grant.
	for _, noun := range []string{"service", "app", "grant"} {
		for _, verb := range []string{"init", "validate", "plan", "apply", "sync"} {
			path := []string{noun, verb}
			command, rest, err := RootCmd.Find(path)
			// Each declarative primitive must own one canonical init, validate, plan, apply, and sync subcommand.
			if err != nil || len(rest) != 0 || command == RootCmd || command.Name() != verb {
				t.Errorf("canonical lifecycle command %v is missing: target=%v rest=%v err=%v", path, command, rest, err)
			}
		}
	}
	// Verify symmetric `<noun> init` commands exist across service, app, grant, and bucket.
	if command, rest, err := RootCmd.Find([]string{"bucket", "init"}); err != nil || len(rest) != 0 || command == RootCmd || command.Name() != "init" {
		t.Errorf("canonical bucket init command is missing: target=%v rest=%v err=%v", command, rest, err)
	}
	// Verify removed bucket subcommands stay unregistered without aliases or forwarders.
	for _, sub := range []string{"create", "services", "connections", "sdks", "env", "cert", "value", "credential"} {
		if command, rest, err := RootCmd.Find([]string{"bucket", sub}); err == nil && len(rest) == 0 && command != bucketCmd {
			t.Errorf("removed bucket subcommand %q is still registered", sub)
		}
	}
	// Verify removed grant imperative/split subcommands stay unregistered without aliases or forwarders.
	for _, sub := range []string{"substitute", "create", "get", "tokens", "approvals", "bind-oidc", "unbind-oidc", "export", "revoke-token", "revoke-approval"} {
		if command, rest, err := RootCmd.Find([]string{"grant", sub}); err == nil && len(rest) == 0 && command != grantCmd {
			t.Errorf("removed grant subcommand %q is still registered", sub)
		}
	}
	if command, rest, err := RootCmd.Find([]string{"grant", "provider", "get"}); err == nil && len(rest) == 0 && command != grantProviderCmd {
		t.Errorf("removed grant provider get subcommand is still registered")
	}
	// Interactive finder lives at top-level `fused-cli find` across both services and Fused Apps; `service operation find` stays unregistered.
	if command, rest, err := RootCmd.Find([]string{"service", "operation", "find"}); err == nil && len(rest) == 0 && command != serviceOperationCmd {
		t.Errorf("removed subcommand service operation find is still registered")
	}
	if command, rest, err := RootCmd.Find([]string{"find"}); err != nil || len(rest) != 0 || command == RootCmd || command.Name() != "find" {
		t.Errorf("canonical top-level find command is missing: target=%v rest=%v err=%v", command, rest, err)
	}
	// Engine is the sole authoritative Fused App compiler, so external `app bundle` upload stays unregistered.
	if command, rest, err := RootCmd.Find([]string{"app", "bundle"}); err == nil && len(rest) == 0 && command != appCmd {
		t.Errorf("removed subcommand app bundle is still registered")
	}
}

// TestActiveDocsUseCanonicalCommandNames catches wrapped command examples as well as ordinary one-line snippets.
func TestActiveDocsUseCanonicalCommandNames(t *testing.T) {
	obsolete := regexp.MustCompile("(?:fused-cli\\s+(?:plan|apply|validate|sync|import|oauth)\\b|(?:fused-cli\\s+|`)(?:(?:sdk|mcp|api|unified-app|webhook)\\s+(?:init|plan|apply|validate|list|versions|token|download|openapi|show|sync|invoke|activity|schedule|promote)\\b|app\\s+(?:token|download|openapi|invoke|activity|schedule|promote|service|operation|bucket|webhook|admin-client|bundle)\\b|grant\\s+(?:substitute|create|get|tokens|approvals|bind-oidc|unbind-oidc|export|revoke-token|revoke-approval)\\b|grant\\s+provider\\s+get\\b|service\\s+operation\\s+find\\b|oauth\\s+register\\b|import\\s+(?:plan|discover|apply|status)\\b|(?:describe|extend)\\b|init\\b|apply\\b[^\\n`]*--download\\b|sync\\b[^\\n`]*--language\\s+(?:ts|py)\\b|secret\\s+(?:set|delete|list|--help)\\b|value\\s+(?:set|delete|list)\\b|(?:team|user)\\s+(?:list|show|create|update|access|credential|member|archive|eligible-owners)\\b|workspace\\s+(?:plan|apply|services?\\s+(?:list|show|add|delete|connect|versions|operations|webhooks)|has)\\b|services\\s+refresh-missing-contracts\\b|service\\s+(?:app|search|versions|operations|webhooks|delete)\\b|bucket\\s+(?:create|services|connections|sdks|secrets|values|env|cert|credential|value)\\b|bucket\\s+secret\\s+(?:set|get|remove|list)\\b))")
	for _, root := range []string{"../README.md", "../docs", "../skills/dev"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			} // Missing documentation is a failed audit, not a clean result.
			if entry.IsDir() || filepath.Ext(path) != ".md" {
				return nil
			} // Only current Markdown guidance is part of this contract.
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			} // Unreadable content cannot count as verified.
			for _, match := range obsolete.FindAllIndex(data, -1) {
				t.Errorf("%s:%d: obsolete command %q", path, strings.Count(string(data[:match[0]]), "\n")+1, string(data[match[0]:match[1]]))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		} // Frozen release snapshots intentionally stay outside the active documentation roots.
	}
}
