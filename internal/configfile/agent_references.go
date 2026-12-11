package configfile

import (
	"errors"
	"regexp"
	"strings"
)

// AgentReference names a registered deployment; Engine resolves identity and approved grants.
type AgentReference struct {
	Agent       string `yaml:"agent" json:"agent"`
	Environment string `yaml:"environment" json:"environment"`
}

// validateAgentReferences prevents ambiguous generated members without granting access locally.
func validateAgentReferences(cfg *AppConfig, kind ConfigKind) error {
	// Initial registered-agent adapters target existing SDK and MCP apps.
	if len(cfg.Agents) > 64 || (len(cfg.Agents) > 0 && kind != KindSDK && kind != KindMCP) {
		return errors.New("agents requires an SDK or MCP app and at most 64 selections")
	}
	names := regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	aliases := regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	for alias, ref := range cfg.Agents {
		// Reserved aliases must not override language or client members after generation.
		if !aliases.MatchString(alias) || strings.Contains(" false true null none self cls async await and as assert break class continue def del elif else except finally for from global if import in is lambda nonlocal not or pass raise return try while with yield constructor then execute __proto__ discover ", " "+alias+" ") || !names.MatchString(ref.Agent) || !names.MatchString(ref.Environment) {
			return errors.New("agents requires portable aliases and registered agent/environment names")
		}
	}
	return nil
}
