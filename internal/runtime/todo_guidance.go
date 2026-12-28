package runtime

import "github.com/getan/golder/internal/agentcore"

// todoSoftReminderBody is appended ephemerally to the next model request after
// a tool batch runs without a todo list created in this run. Tools always
// execute; this only helps multi-step work return to the plan-first flow,
// while a simple one-shot lookup may finish without todo.
const todoSoftReminderBody = "You executed tools without creating a todo list. " +
	"If this is a simple one-shot lookup or single-step action, you may finish without todo. " +
	"If more steps, edits, or follow-up checks remain, call todo now with the full plan before continuing. " +
	"Once a todo list exists, keep it updated and mark each item completed as you finish it."

// todoFirstTurnNudgeGuidance is the bounded nudge for a run that answered with
// a short preamble and no tool at all. It keeps the choice/approval safety
// contract and states the multi-step/simple-task split.
func todoFirstTurnNudgeGuidance() agentcore.UserMessage {
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Synthetic: true,
		Content: agentcore.ContentList{agentcore.NewTextContent(
			"This run has not used a single tool. If the request needs work, do it now instead of describing it: " +
				"for a simple one-shot lookup or single-step action, call the needed tool directly without todo; " +
				"for multi-step work, briefly explain the approach and call todo first, alone, then continue with the other tools. " +
				"For a concrete choice only the user can make, call ask_user. Capability approvals use the " +
				"reviewed tool's approval dialog, not ask_user; do not repeat a refused approval. " +
				"Otherwise state the question plainly and stop.")},
	}
}
