package agentcore

// SkillInvocation is display metadata on a user turn expanded from a Skill.
// Content still holds the expanded prompt. Providers only receive Content.
type SkillInvocation struct {
	Name    string `json:"name"`
	Command string `json:"command"`
}

// SkillNameFromDetails reads the host's marker on a Skill read result. It is
// presentation metadata, never evidence for tool authorization.
func SkillNameFromDetails(details any) string {
	m, _ := details.(map[string]any)
	name, _ := m["skillName"].(string)
	return name
}
