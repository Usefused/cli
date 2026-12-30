package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/Usefused/cli/internal/api"
	"github.com/Usefused/cli/internal/configfile"
)

// unifiedApplyOutput reports immutable Fused App identity alongside Engine's single execution route.
type unifiedApplyOutput struct {
	ConfigKey    string `json:"config_key"`
	PlanID       string `json:"plan_id"`
	Status       string `json:"status"`
	AppFamilyID  string `json:"app_family_id"`
	AppID        string `json:"app_id"`
	ExecutionURL string `json:"execution_url"`
}

// applyExecutionVersion commits one planned Fused App version without auto-minting legacy app tokens.
func applyExecutionVersion(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt) (unifiedApplyOutput, error) {
	resp, err := client.ApplyUnifiedAppConfigWithRevision(receipt.PlanID, receipt.effectivePlanRevision(), receipt.effectiveRemoteSourceHash())
	// An uncertain mutation cannot be reported as a safe retry.
	if err != nil {
		return unifiedApplyOutput{}, fmt.Errorf("failed to apply Fused App %s: %w", cfg.UnifiedApp.Name, err)
	}
	planID := resp.PlanID
	// Engine's v1 /unified-app-config/apply response omits plan_id, so fall back to the applied receipt's PlanID.
	if planID == "" {
		planID = receipt.PlanID
	}
	return unifiedApplyOutput{
		ConfigKey:    cfg.ConfigKey,
		PlanID:       planID,
		Status:       resp.Status,
		AppFamilyID:  resp.AppFamilyID,
		AppID:        resp.AppID,
		ExecutionURL: unifiedAppExecutionURL(client.BaseURL),
	}, nil
}

// unifiedAppExecutionURL returns Engine's single flat-catalog execution route.
func unifiedAppExecutionURL(engineURL string) string {
	return strings.TrimRight(strings.TrimSpace(engineURL), "/") + "/v1/execute"
}

// applyPreparedExecution prints confirmed Fused App deployment identity and token guidance.
func applyPreparedExecution(client *api.Client, cfg *configfile.ParsedConfig, receipt planReceipt) error {
	result, err := applyExecutionVersion(client, cfg, receipt)
	// Propagate apply failures before printing any deployment summary.
	if err != nil {
		return err
	}
	fmt.Printf("Applied Fused App %s (version %s).\n", cfg.UnifiedApp.Name, cfg.UnifiedApp.Version)
	fmt.Printf("  App ID: %s\n  Version ID: %s\n  Execution URL: %s\n", result.AppFamilyID, result.AppID, result.ExecutionURL)
	fmt.Printf("  Authorize callers with 'fused-cli grant create <grant-name> --bucket <bucket> --allow %s:<function>'.\n", cfg.UnifiedApp.Name)
	return nil
}

// applyUnifiedAppConfigsJSON emits a structured deployment receipt array for automation.
func applyUnifiedAppConfigsJSON(client *api.Client, prepared []preparedConfigApply, opts applyOptions) error {
	results := make([]unifiedApplyOutput, 0, len(prepared))
	for _, item := range prepared {
		// A mixed apply must not quietly emit one kind's JSON schema for another.
		if item.config.Kind != configfile.KindUnifiedApp {
			return fmt.Errorf("structured app apply requires only unified_app configs")
		}
		result, err := applyExecutionVersion(client, item.config, item.receipt)
		// Abort immediately on failed apply so prior audit events reflect only confirmed mutations.
		if err != nil {
			return err
		}
		results = append(results, result)
		recordAppliedChange(opts.auditCtx, opts.auditAction, string(item.config.Kind))
	}
	output := opts.output
	// Default direct helper invocations to stdout when no custom writer was supplied.
	if output == nil {
		output = os.Stdout
	}
	return json.NewEncoder(output).Encode(results)
}
