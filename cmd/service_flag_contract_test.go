package cmd

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestEveryServiceFlagSharesTheMultiSelectorContract verifies every command exposing --service adheres to its canonical selector grammar.
func TestEveryServiceFlagSharesTheMultiSelectorContract(t *testing.T) {
	// Grant approval decisions, operation-grant filters, and bucket service-entry mutations target one service slug or UUID rather than a multi-service version selector.
	singleServiceTargets := map[string]bool{
		"fused-cli bucket remove":                        true,
		"fused-cli bucket set":                           true,
		"fused-cli grant approve":                        true,
		"fused-cli grant reject":                         true,
		"fused-cli grant revoke":                         true,
		"fused-cli workspace team access operation list": true,
	}
	found := make([]string, 0)
	var inspect func(*cobra.Command)
	// Traverse registered commands rather than maintaining a second list that can drift as commands are added.
	inspect = func(command *cobra.Command) {
		flag := command.Flags().Lookup("service")
		// Only commands that define --service locally own its parsing contract.
		if flag != nil {
			path := command.CommandPath()
			found = append(found, path)
			// Enforce single-target string grammar on per-service grant approval commands and multi-selector grammar everywhere else.
			if singleServiceTargets[path] {
				// Single-service approval routes accept one service slug or UUID rather than a comma-separated list.
				if flag.Value.Type() != "string" {
					t.Errorf("%s --service uses %s, want string", path, flag.Value.Type())
				}
				// Help text for single-service approval flags must clearly advertise slug-or-UUID syntax.
				if !strings.Contains(flag.Usage, "service slug or UUID") {
					t.Errorf("%s --service help must describe single service slug or UUID contract: %q", path, flag.Usage)
				}
			} else {
				wantType, wantHelp := "stringSlice", "comma-separated or repeatable"
				// The flag type must preserve the delimiters owned by that command's grammar.
				if flag.Value.Type() != wantType {
					t.Errorf("%s --service uses %s, want %s", path, flag.Value.Type(), wantType)
				}
				// Help must expose both canonical version syntax and the two supported multi-value forms.
				if !strings.Contains(flag.Usage, "<service>") || !strings.Contains(flag.Usage, "@<version>") || !strings.Contains(flag.Usage, wantHelp) {
					t.Errorf("%s --service help does not describe the shared selector contract: %q", path, flag.Usage)
				}
			}
		}
		for _, child := range command.Commands() {
			inspect(child)
		}
	}
	inspect(RootCmd)
	// The audit itself must fail if command registration changes so radically that it checks nothing.
	if len(found) == 0 {
		t.Fatal("no --service flags were registered")
	}
}
