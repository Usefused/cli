package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestPlanCmdSkeleton verifies service plan excludes retired apply-time removal flags.
func TestPlanCmdSkeleton(t *testing.T) {
	// Temporarily override RunE to inspect registered flags without running Engine planning.
	origRunE := servicePlanCmd.RunE
	defer func() { servicePlanCmd.RunE = origRunE }()

	servicePlanCmd.RunE = func(cmd *cobra.Command, args []string) error {
		// Force removals belong to reviewed plan actions, never plan-time flags.
		if cmd.Flags().Lookup("force-removals") != nil {
			t.Error("service plan must not expose force-removals; force is a plan-action decision")
		}
		// Deprecation is declarative config intent rather than an imperative plan flag.
		if cmd.Flags().Lookup("deprecate-removed-versions") != nil {
			t.Error("service plan must not expose deprecate-removed-versions; deprecation is config intent")
		}
		return nil
	}

	RootCmd.SetArgs([]string{"service", "plan"})
	out := new(bytes.Buffer)
	RootCmd.SetOut(out)
	// Running the stubbed service plan command must succeed cleanly.
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("unexpected error executing service plan: %v", err)
	}
}

// TestPlanCmdRejectsLegacyRemovalFlags ensures Cobra rejects retired plan removal flags locally.
func TestPlanCmdRejectsLegacyRemovalFlags(t *testing.T) {
	for _, args := range [][]string{
		{"service", "plan", "--force-removals"},
	} {
		RootCmd.SetArgs(args)
		out := new(bytes.Buffer)
		RootCmd.SetOut(out)
		// Retired flags must fail flag parsing before execution.
		if err := RootCmd.Execute(); err == nil {
			t.Fatalf("expected %v to be rejected", args)
		}
	}
}

// TestApplyCmdRejectsRetiredDownloadFlag verifies service and app apply no longer accept --download.
func TestApplyCmdRejectsRetiredDownloadFlag(t *testing.T) {
	for _, args := range [][]string{
		{"service", "apply", "--download"},
		{"app", "apply", "--download"},
	} {
		RootCmd.SetArgs(args)
		out := new(bytes.Buffer)
		RootCmd.SetOut(out)
		// Retired SDK download flag must fail parsing on apply commands.
		if err := RootCmd.Execute(); err == nil {
			t.Fatalf("expected %v to be rejected", args)
		}
	}
}

// TestWorkspaceServiceAddCmdSkeleton verifies flag parsing on `service add`.
func TestWorkspaceServiceAddCmdSkeleton(t *testing.T) {
	RootCmd.SetArgs([]string{"service", "add", "okta", "--version", "2026-07-01"})

	origRunE := workspaceServiceAddCmd.RunE
	defer func() { workspaceServiceAddCmd.RunE = origRunE }()

	workspaceServiceAddCmd.RunE = func(cmd *cobra.Command, args []string) error {
		// Service slug must be bound as the single positional argument.
		if len(args) != 1 || args[0] != "okta" {
			t.Errorf("expected arg 'okta', got %v", args)
		}
		// Version flag must bind cleanly to the service add option.
		if workspaceServiceAddVersion != "2026-07-01" {
			t.Errorf("expected version flag to be 2026-07-01, got %q", workspaceServiceAddVersion)
		}
		return nil
	}

	out := new(bytes.Buffer)
	RootCmd.SetOut(out)
	// Stubbed service add execution must complete cleanly.
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("unexpected error executing service add: %v", err)
	}
}

// TestWorkspaceServiceVersionsCmdSkeleton verifies argument parsing on `service version list`.
func TestWorkspaceServiceVersionsCmdSkeleton(t *testing.T) {
	RootCmd.SetArgs([]string{"service", "version", "list", "okta"})

	origRunE := workspaceServiceVersionsCmd.RunE
	defer func() { workspaceServiceVersionsCmd.RunE = origRunE }()

	workspaceServiceVersionsCmd.RunE = func(cmd *cobra.Command, args []string) error {
		// Service slug must remain the sole positional argument.
		if len(args) != 1 || args[0] != "okta" {
			t.Errorf("expected arg 'okta', got %v", args)
		}
		return nil
	}

	out := new(bytes.Buffer)
	RootCmd.SetOut(out)
	// Stubbed service version list must execute without errors.
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("unexpected error executing service version list: %v", err)
	}
}

// TestWorkspaceServiceDeprecateCmdSkeleton verifies deprecation flags on `service deprecate`.
func TestWorkspaceServiceDeprecateCmdSkeleton(t *testing.T) {
	RootCmd.SetArgs([]string{"service", "deprecate", "okta", "--at", "2026-10-01", "--reason", "migration"})

	origRunE := workspaceServiceDeprecateCmd.RunE
	defer func() { workspaceServiceDeprecateCmd.RunE = origRunE }()

	workspaceServiceDeprecateCmd.RunE = func(cmd *cobra.Command, args []string) error {
		// Service slug must remain the single positional argument.
		if len(args) != 1 || args[0] != "okta" {
			t.Errorf("expected arg 'okta', got %v", args)
		}
		// Effective date flag must preserve the caller value.
		if workspaceServiceDeprecateAt != "2026-10-01" {
			t.Errorf("expected at flag to be set, got %q", workspaceServiceDeprecateAt)
		}
		// Reason flag must preserve the caller explanation.
		if workspaceServiceDeprecateReason != "migration" {
			t.Errorf("expected reason flag to be set, got %q", workspaceServiceDeprecateReason)
		}
		return nil
	}

	out := new(bytes.Buffer)
	RootCmd.SetOut(out)
	// Stubbed service deprecate must execute without errors.
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("unexpected error executing workspace service deprecate: %v", err)
	}
}

// TestServiceVersionsCmdSkeleton verifies `--registry` routing on `service version list`.
func TestServiceVersionsCmdSkeleton(t *testing.T) {
	RootCmd.SetArgs([]string{"service", "version", "list", "--registry", "okta"})

	origRunE := workspaceServiceVersionsCmd.RunE
	defer func() { workspaceServiceVersionsCmd.RunE = origRunE }()

	workspaceServiceVersionsCmd.RunE = func(cmd *cobra.Command, args []string) error {
		// Service slug must remain intact when --registry is specified.
		if len(args) != 1 || args[0] != "okta" {
			t.Errorf("expected arg 'okta', got %v", args)
		}
		return nil
	}

	out := new(bytes.Buffer)
	RootCmd.SetOut(out)
	// Stubbed registry version list must execute cleanly.
	if err := RootCmd.Execute(); err != nil {
		t.Fatalf("unexpected error executing service versions: %v", err)
	}
}

// TestServiceVersionsRejectsLegacyNounFirstForm confirms noun-first legacy service commands fail locally.
func TestServiceVersionsRejectsLegacyNounFirstForm(t *testing.T) {
	out := runCommandInDirExpectError(t, t.TempDir(), "http://unused.invalid", []string{"service", "okta", "versions"})
	// Cobra must reject the legacy noun-first invocation as an unknown command.
	if !strings.Contains(out, `unknown command "okta"`) {
		t.Fatalf("expected legacy form to be rejected, got %q", out)
	}
}
