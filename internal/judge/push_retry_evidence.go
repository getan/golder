package judge

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/shellfacts"
)

// priorPushRetryEvidence connects a previous tool call with its actual tool
// result, rather than inferring the outcome from model-generated prose. It is
// evidence for the reviewer, not an authorization or an execution binding:
// persisted conversation data may be incomplete or imported.
func priorPushRetryEvidence(tool string, args json.RawMessage, cwd string, msgs agentcore.MessageList) string {
	if !strings.EqualFold(strings.TrimSpace(tool), "bash") || !escalationRequested(args) {
		return ""
	}
	var current struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(args, &current) != nil {
		return ""
	}
	if _, ok := parseSingleGitPush(current.Command, cwd); !ok {
		return ""
	}
	type bashResult struct {
		msg   agentcore.ToolResultMessage
		index int
	}
	results := make(map[string]bashResult)
	for i := len(msgs) - 1; i >= 0; i-- {
		switch msg := msgs[i].(type) {
		case agentcore.UserMessage:
			if msg.Synthetic {
				// A runtime-injected continuation/reminder is not a new human
				// turn and must not erase the immediate retry evidence.
				continue
			}
			// A new user turn may change the request and removes the complete
			// immediate-attempt evidence we need here.
			return ""
		case agentcore.CompactionMessage:
			// Compaction may change the request and removes the complete
			// immediate-attempt evidence we need here.
			return ""
		case agentcore.ToolResultMessage:
			if msg.ToolName == "bash" && msg.ToolCallID != "" {
				results[msg.ToolCallID] = bashResult{msg: msg, index: i}
			}
		case agentcore.AssistantMessage:
			for _, call := range msg.ToolCalls() {
				res, ok := results[call.ID]
				if !ok || call.Name != "bash" || call.IsServer() {
					continue
				}
				result := res.msg
				var previous struct {
					Command string `json:"command"`
				}
				if json.Unmarshal(call.Arguments, &previous) != nil || !samePushAttempt(previous.Command, current.Command, cwd) {
					continue
				}
				// The latest matching attempt controls. A previous escape request,
				// successful call, or missing structured envelope is not a retry.
				if escalationRequested(call.Arguments) {
					return ""
				}
				details, ok := result.Details.(map[string]any)
				if !ok {
					return ""
				}
				envelope, _ := details["envelope"].(string)
				if envelope != "sandbox" {
					return ""
				}
				if result.IsError && nonzeroExitCode(details["exitCode"]) {
					return priorPushRetryEvidenceText
				}
				status, _ := details["status"].(string)
				bashID, _ := details["bash_id"].(string)
				if status == "running" && bashID != "" && backgroundBashFailedInSandbox(msgs, res.index, bashID) {
					return priorPushRetryEvidenceText
				}
				return ""
			}
		}
	}
	return ""
}

const priorPushRetryEvidenceText = "prior matching bash call: failed inside the sandbox; this call requests an outside-sandbox retry (conversation evidence only; not a grant)"

// backgroundBashFailedInSandbox finds the write_stdin result that finished a
// background bash session which started inside the sandbox. A non-zero exit
// from that session is the same contained-push failure as a foreground result.
func backgroundBashFailedInSandbox(msgs agentcore.MessageList, bashResultIndex int, bashID string) bool {
	for i := bashResultIndex + 1; i < len(msgs); i++ {
		result, ok := msgs[i].(agentcore.ToolResultMessage)
		if !ok || result.ToolName != "write_stdin" {
			continue
		}
		details, ok := result.Details.(map[string]any)
		if !ok {
			continue
		}
		id, _ := details["bash_id"].(string)
		if id != bashID {
			continue
		}
		status, _ := details["status"].(string)
		if status == "exited" && nonzeroExitCode(details["exitCode"]) {
			return true
		}
	}
	return false
}

// samePushAttempt reports whether two bash git push commands target the same
// repository, remote and refspecs. A benign flag difference (for example adding
// -u to the retry) is still the same outside attempt; any other flag change or
// syntax difference requires an exact command match.
func samePushAttempt(previous, current, cwd string) bool {
	if previous == current {
		return true
	}
	a, ok := pushAttemptTarget(previous, cwd)
	if !ok {
		return false
	}
	b, ok := pushAttemptTarget(current, cwd)
	if !ok {
		return false
	}
	return a.dir == b.dir && a.remote == b.remote && slices.Equal(a.refspecs, b.refspecs)
}

type pushTarget struct {
	dir      string
	remote   string
	refspecs []string
}

func pushAttemptTarget(command, cwd string) (pushTarget, bool) {
	spec, ok := parseSingleGitPush(command, cwd)
	if !ok {
		return pushTarget{}, false
	}
	plan := shellfacts.Parse(command)
	if plan == nil || !plan.Parsed || len(plan.AllCommands()) != 1 {
		return pushTarget{}, false
	}
	cmd := plan.AllCommands()[0]
	if len(cmd.Argv) == 0 || cmd.Background || cmd.InPipeline || len(cmd.Redirs) != 0 || len(cmd.Assigns) != 0 {
		return pushTarget{}, false
	}
	rest, _, ok := safeGitSubcommand(cmd.Argv[1:])
	if !ok || len(rest) == 0 || rest[0].Text != "push" {
		return pushTarget{}, false
	}
	var operands []string
	endOptions := false
	for _, word := range rest[1:] {
		if word.Dynamic || word.Text == "" {
			return pushTarget{}, false
		}
		if endOptions {
			operands = append(operands, word.Text)
			continue
		}
		if word.Text == "--" {
			endOptions = true
			continue
		}
		if strings.HasPrefix(word.Text, "-") {
			switch word.Text {
			case "-u", "--set-upstream", "-n", "--dry-run", "-q", "--quiet", "-v", "--verbose", "--porcelain", "--progress", "--no-progress":
				continue
			default:
				return pushTarget{}, false
			}
		}
		operands = append(operands, word.Text)
	}
	if spec.explicit {
		if len(operands) == 0 {
			return pushTarget{}, false
		}
		operands = operands[1:]
	}
	return pushTarget{dir: spec.dir, remote: spec.remote, refspecs: operands}, true
}

func nonzeroExitCode(value any) bool {
	// Live results use int; JSON-loaded sessions decode numeric values as
	// float64. Other shapes (including missing metadata) do not establish an
	// exit status and must not be interpreted as a failed push.
	switch code := value.(type) {
	case int:
		return code != 0
	case float64:
		return code != 0 && code == float64(int(code))
	default:
		return false
	}
}
