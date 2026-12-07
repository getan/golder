package provider

import "strings"

// Command Code's DeepSeek routes sometimes end a turn with a short narration
// ("now I'll verify...") and no tool call. The loop correctly treats a visible
// text end_turn as the model's answer, so the run stops and the person has to
// say "continue". Make the execution contract explicit for that provider only.
const commandCodeExecutionPrompt = "Command Code execution rule: never end a turn by announcing or planning an action you have not performed. If you say you will run, verify, read, edit, or check something, call the matching tool in that same turn. End the turn only when the task is complete or you genuinely need the user's input; otherwise continue working."

// SystemPromptFor returns systemPrompt with provider-specific execution rules
// appended. It is applied per request from the live provider, so a runtime
// /provider switch takes effect without rebuilding or persisting the session's
// system prompt.
func SystemPromptFor(providerName, systemPrompt string) string {
	if !isCommandCode(providerName) {
		return systemPrompt
	}
	if strings.Contains(systemPrompt, "Command Code execution rule:") {
		return systemPrompt
	}
	systemPrompt = strings.TrimRight(systemPrompt, " \t\r\n")
	if systemPrompt == "" {
		return commandCodeExecutionPrompt
	}
	return systemPrompt + "\n\n" + commandCodeExecutionPrompt
}

func isCommandCode(name string) bool {
	name = strings.TrimSpace(name)
	return strings.EqualFold(name, "commandcode") || strings.EqualFold(name, "command-code")
}
