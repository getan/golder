package runtime

import (
	"context"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/provider"
)

func TestAgentLoopSessionIDFallbackByProvider(t *testing.T) {
	for _, tc := range []struct {
		name         string
		providerName string
		want         string
	}{
		{"commandcode", "commandcode", provider.ProcessSessionID()},
		{"opencode-go", "opencode-go", provider.ProcessSessionID()},
		{"unrelated", "openai", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			stream := func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
				got, _ = cfg.Extra[provider.ExtraSessionID].(string)
				s := provider.NewAssistantMessageEventStream(0)
				go func() {
					_ = s.Emit(ctx, provider.StreamDoneEvent{Message: agentcore.AssistantMessage{
						RoleField:  agentcore.RoleAssistant,
						StopReason: agentcore.StopReasonEndTurn,
						Content:    agentcore.ContentList{agentcore.NewTextContent("ok")},
					}})
					s.Close()
				}()
				return s, nil
			}
			cfg := newRunCfg(stream)
			cfg.Provider = tc.providerName
			agentCtx := &agentcore.AgentContext{Messages: agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser}}}

			collectStream(t, agentLoop(context.Background(), agentCtx, cfg))
			if got != tc.want {
				t.Errorf("session id in Extra = %q, want %q", got, tc.want)
			}
		})
	}
}
