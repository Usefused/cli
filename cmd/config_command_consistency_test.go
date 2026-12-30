package cmd

import (
	"testing"

	"github.com/spf13/cobra"
)

// TestConfigPlanAndApplyCommandsShareContract verifies all v1 validate, plan, and apply commands enforce shared flags and argument guards.
func TestConfigPlanAndApplyCommandsShareContract(t *testing.T) {
	appPlanCmd, _, err := appCmd.Find([]string{"plan"})
	// Capability App plan must remain registered under app before contract checks run.
	if err != nil || appPlanCmd.Name() != "plan" {
		t.Fatalf("app plan command lookup failed: %v", err)
	}
	appApplyCmd, _, err := appCmd.Find([]string{"apply"})
	// Capability App apply must remain registered under app before contract checks run.
	if err != nil || appApplyCmd.Name() != "apply" {
		t.Fatalf("app apply command lookup failed: %v", err)
	}
	appValidateCmd, _, err := appCmd.Find([]string{"validate"})
	// Capability App validate must remain registered under app before contract checks run.
	if err != nil || appValidateCmd.Name() != "validate" {
		t.Fatalf("app validate command lookup failed: %v", err)
	}

	validates := []*cobra.Command{serviceValidateCmd, appValidateCmd, grantValidateCmd}
	plans := []*cobra.Command{servicePlanCmd, appPlanCmd, grantPlanCmd}
	applies := []*cobra.Command{serviceApplyCmd, appApplyCmd, grantApplyCmd}
	assertConfigCommandContract(t, validates, []string{"json"})
	assertConfigCommandContract(t, plans, []string{"receipt-out", "json"})
	assertConfigCommandContract(t, applies, []string{"receipt", "plan-id"})

	// Scoped service, app, and grant lifecycle commands accept zero or one optional name/path argument and reject extra args.
	targetable := []*cobra.Command{
		serviceValidateCmd, servicePlanCmd, serviceApplyCmd,
		appValidateCmd, appPlanCmd, appApplyCmd,
		grantValidateCmd, grantPlanCmd, grantApplyCmd,
	}
	for _, command := range targetable {
		// Omitting the target discovers all configs in the resource scope.
		if err := command.Args(command, nil); err != nil {
			t.Errorf("%s rejected zero positional arguments: %v", command.CommandPath(), err)
		}
		// One positional argument selects a single short name or file path.
		if err := command.Args(command, []string{"target"}); err != nil {
			t.Errorf("%s rejected single positional target: %v", command.CommandPath(), err)
		}
		// Two positional arguments remain ambiguous and must be rejected by Cobra.
		if err := command.Args(command, []string{"first", "second"}); err == nil {
			t.Errorf("%s unexpectedly accepted multiple positional arguments", command.CommandPath())
		}
		// Team ownership lives declaratively inside source modules and must not be exposed as an imperative flag.
		if command.Flags().Lookup("owner-team") != nil {
			t.Errorf("%s must not expose imperative --owner-team flag", command.CommandPath())
		}
	}
}

// assertConfigCommandContract verifies each command exposes every required shared lifecycle flag.
func assertConfigCommandContract(t *testing.T, commands []*cobra.Command, requiredFlags []string) {
	t.Helper()
	for _, command := range commands {
		for _, name := range requiredFlags {
			// A missing lifecycle flag breaks script parity between root, workspace, and app commands.
			if command.Flags().Lookup(name) == nil {
				t.Errorf("%s is missing --%s", command.CommandPath(), name)
			}
		}
	}
}
