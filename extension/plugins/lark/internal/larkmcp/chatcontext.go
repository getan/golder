package larkmcp

import (
	"context"
	"encoding/json"
)

// chatHistoryContext adds the conversation type to chat_history results.
// im +chat-messages-list returns only messages, so the same chat_id cannot be
// told apart between a group and a p2p chat without a second lookup. Resolve
// chat_type here and, for p2p, the peer as chat_partner. Enrichment is best
// effort: a lookup failure must not fail the message read.
func (p *Plugin) chatHistoryContext(ctx context.Context, in input, result Result) Result {
	if !result.OK {
		return result
	}
	data, ok := result.Data.(map[string]any)
	if !ok {
		return result
	}
	if _, present := data["chat_type"]; present {
		return result
	}
	if userID, _ := in.Options["user_id"].(string); userID != "" {
		// im +chat-messages-list --user-id only resolves a p2p conversation.
		data["chat_type"] = "p2p"
		data["chat_partner"] = map[string]any{"open_id": userID}
		return result
	}
	chatID, _ := in.Options["chat_id"].(string)
	if chatID == "" {
		return result
	}
	info := p.run(ctx, "lark", []string{"im", "chats", "get", "--chat-id=" + chatID}, false)
	chat, _ := info.Data.(map[string]any)
	mode, _ := chat["chat_mode"].(string)
	switch mode {
	case "p2p":
		data["chat_type"] = "p2p"
		if partner := p.p2pPartner(ctx, chatID); partner != nil {
			data["chat_partner"] = partner
		}
	case "group", "topic":
		data["chat_type"] = "group"
	}
	return result
}

// p2pPartner resolves the other participant of a p2p chat from its member
// list, excluding the caller's own open_id.
func (p *Plugin) p2pPartner(ctx context.Context, chatID string) map[string]any {
	members := p.run(ctx, "lark", []string{"im", "+chat-members-list", "--chat-id=" + chatID, "--member-types=user"}, false)
	if !members.OK {
		return nil
	}
	data, _ := members.Data.(map[string]any)
	users, _ := data["users"].([]any)
	self := p.selfOpenID(ctx)
	for _, item := range users {
		user, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := user["member_id"].(string)
		if id == "" || id == self {
			continue
		}
		partner := map[string]any{"open_id": id}
		if name, _ := user["name"].(string); name != "" {
			partner["name"] = name
		}
		return partner
	}
	return nil
}

// selfOpenID reads the caller's own open_id. auth status is local and rejects
// the --as flag, so invoke the runner directly instead of p.run.
func (p *Plugin) selfOpenID(ctx context.Context) string {
	out, err := p.Runner.Run(ctx, "lark", []string{"auth", "status", "--json"}, nil)
	if err != nil || out.Code != 0 {
		return ""
	}
	var status struct {
		Identities struct {
			User struct {
				OpenID string `json:"openId"`
			} `json:"user"`
		} `json:"identities"`
	}
	if json.Unmarshal(out.Stdout, &status) != nil {
		return ""
	}
	return status.Identities.User.OpenID
}
