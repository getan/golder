package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/resourceguard"
)

// ResourceGuardTool exposes only the fixed per-user journal. Recovery is bound
// to the inspected marker and must be approved by a person, not the model or
// automatic reviewer. It never signals processes or releases Swarm leases.
type ResourceGuardTool struct{ root string }

func (*ResourceGuardTool) Name() string { return "resource_guard" }
func (*ResourceGuardTool) Description() string {
	return "Inspect an unconfirmed local Guardian cleanup or request recovery of its exact marker. " +
		"Recovery requires the person's exact approval in /permissions ask; never auto-confirm or retry. " +
		"The journal does not identify old processes; recovery does not stop them or release Swarm leases."
}
func (*ResourceGuardTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"action":{"type":"string","enum":["status","recover"]},"warning":{"type":"string","description":"Prepared warning; callers must not set it."},"marker_identity":{"type":"string","description":"Prepared marker binding; callers must not set it."},"marker_since":{"type":"string","description":"Prepared marker time; callers must not set it."}},"required":["action"],"additionalProperties":false}`)
}
func (*ResourceGuardTool) DeferSchema() bool { return true }
func (*ResourceGuardTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

type resourceGuardArgs struct {
	Action   string `json:"action"`
	Warning  string `json:"warning,omitempty"`
	MarkerID string `json:"marker_identity,omitempty"`
	Since    string `json:"marker_since,omitempty"`
}

func (t *ResourceGuardTool) stateRoot() string {
	if t.root != "" {
		return t.root
	}
	return resourceguard.GuardianRoot()
}

func (t *ResourceGuardTool) PrepareCall(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args resourceGuardArgs
	if err := json.Unmarshal(raw, &args); err != nil || (args.Action != "status" && args.Action != "recover") {
		return nil, errors.New("resource_guard: action must be status or recover")
	}
	if args.Warning != "" || args.MarkerID != "" || args.Since != "" {
		return nil, errors.New("resource_guard: prepared recovery facts cannot be supplied by the caller")
	}
	if args.Action == "recover" {
		status, err := resourceguard.InspectRecovery(t.stateRoot())
		if err != nil {
			return nil, err
		}
		if !status.Required {
			return nil, errors.New("resource_guard: no cleanup marker needs recovery")
		}
		args.Warning, args.MarkerID, args.Since = status.Warning, status.MarkerID, status.Since
	}
	return json.Marshal(args)
}

func (*ResourceGuardTool) RequiresOperatorConfirmationFor(raw json.RawMessage) bool {
	var args resourceGuardArgs
	return json.Unmarshal(raw, &args) != nil || args.Action != "status"
}

func (t *ResourceGuardTool) Execute(ctx context.Context, id string, raw json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var args resourceGuardArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return errorResult("resource_guard: invalid arguments"), nil
	}
	switch args.Action {
	case "status":
		if agentcore.SandboxRequestedFromContext(ctx) {
			return errorResult("resource_guard: status cannot run in a required sandbox"), nil
		}
		if t.root == "" {
			probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			status, running, err := resourceguard.NewGuardianClient().ProbeExisting(probeCtx)
			if err != nil {
				return errorResult("resource_guard: guardian status unavailable: " + err.Error()), nil
			}
			if running {
				notice := "Limits are effective now; changed policy waits for active work to finish. Invalid policy pauses new work while the last valid policy protects active work."
				if !status.PolicyReloadSupported {
					notice = "This older Guardian cannot reload policy; commands are refused if its limits differ from the configured policy. Restart it safely only after active work is confirmed stopped."
				}
				notice += " Active reservations may include unconfirmed cleanup; status cannot prove processes stopped."
				data, err := json.Marshal(struct {
					Running bool                 `json:"guardian_running"`
					Status  resourceguard.Status `json:"status"`
					Notice  string               `json:"notice"`
				}{true, status, notice})
				if err != nil {
					return errorResult("resource_guard: could not render status"), nil
				}
				return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(string(data))}}, nil
			}
		}
		status, err := resourceguard.InspectRecovery(t.stateRoot())
		if err != nil {
			return errorResult(err.Error()), nil
		}
		if t.root == "" {
			response := struct {
				Running          bool                         `json:"guardian_running"`
				Recovery         resourceguard.RecoveryStatus `json:"recovery"`
				ConfiguredLimits *resourceguard.Limits        `json:"configured_limits,omitempty"`
				ConfigError      string                       `json:"config_error,omitempty"`
				Notice           string                       `json:"notice"`
			}{Recovery: status, Notice: "Guardian is not running; these are configured limits, not active protection."}
			host, hostErr := resourceguard.NewSystemSampler().Host(ctx)
			if hostErr != nil {
				response.ConfigError = hostErr.Error()
			} else if limits, configErr := resourceguard.UserLimits(host.Total); configErr != nil {
				response.ConfigError = configErr.Error()
			} else {
				response.ConfiguredLimits = &limits
			}
			data, err := json.Marshal(response)
			if err != nil {
				return errorResult("resource_guard: could not render status"), nil
			}
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(string(data))}}, nil
		}
		data, _ := json.Marshal(status)
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(string(data))}}, nil
	case "recover":
		if !agentcore.OperatorConfirmedFor(ctx, id, t.Name(), raw) {
			return errorResult("resource_guard: exact human confirmation is required; use /permissions ask"), nil
		}
		if agentcore.SandboxRequestedFromContext(ctx) {
			return errorResult("resource_guard: recovery cannot run in a required sandbox"), nil
		}
		if args.Warning != resourceguard.RecoveryWarning || args.MarkerID == "" || args.Since == "" {
			return errorResult("resource_guard: prepared recovery facts are missing"), nil
		}
		if err := resourceguard.ClearRecoveryMarker(t.stateRoot(), args.MarkerID); err != nil {
			return errorResult(err.Error()), nil
		}
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(fmt.Sprintf("Guardian marker cleared after your confirmation. %s No command was retried.", resourceguard.RecoveryWarning))}}, nil
	default:
		return errorResult("resource_guard: action must be status or recover"), nil
	}
}
