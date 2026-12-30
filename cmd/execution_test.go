package cmd

import "testing"

// TestUnifiedAppCommandsRegistered keeps the supported hosted App workflow on the public command surface.
func TestUnifiedAppCommandsRegistered(t *testing.T) {
	for _, parts := range [][]string{{"app", "plan"}, {"app", "apply"}} {
		command, remaining, err := RootCmd.Find(parts)
		// Exact subcommands must resolve without falling back to an SDK or root command.
		if err != nil || len(remaining) != 0 || command == nil || command.Name() != parts[len(parts)-1] {
			t.Fatalf("command %v resolved to %v, remaining %v, error %v", parts, command, remaining, err)
		}
	}
	// Retired external bundle upload and YAML extraction paths must not remain discoverable through Cobra's parent fallback.
	for _, retired := range [][]string{{"app", "bundle"}, {"app", "bundle", "attach"}, {"app", "source", "extract"}} {
		// Reject any match that consumes the full retired command path.
		if command, remaining, _ := RootCmd.Find(retired); command != nil && len(remaining) == 0 {
			t.Fatalf("retired command %v remains registered", retired)
		}
	}
}
