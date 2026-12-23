package runtime

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/provider"
)

func TestSubagentUsageIsEmittedAndStored(t *testing.T) {
	for _, withEmitter := range []bool{false, true} {
		t.Run(map[bool]string{false: "direct", true: "progress"}[withEmitter], func(t *testing.T) {
			turn := textTurn("done")
			end := turn[len(turn)-1].(provider.StreamDoneEvent)
			end.Message.Usage = &agentcore.Usage{InputTokens: 80, OutputTokens: 7, CacheReadTokens: 20}
			turn[len(turn)-1] = end
			child := &fauxProvider{name: "faux-child", models: []provider.Model{{Provider: "faux-child", ID: "child"}}, turns: []fauxTurn{turn}}
			tool := NewTaskTool(func() RunConfig {
				return RunConfig{LoopConfig: LoopConfig{Model: "child", Stream: provider.StreamFnFromProvider(child)}, Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: agenttool.NewToolRegistry()}}}
			}, nil)
			var last agentcore.SubAgentProgressEvent
			ctx := context.Background()
			if withEmitter {
				ctx = agentcore.WithProgressEmitter(ctx, func(_ context.Context, ev agentcore.AgentEvent) error {
					if p, ok := ev.(agentcore.SubAgentProgressEvent); ok {
						last = p
					}
					return nil
				})
			}
			result, err := tool.Execute(ctx, "call", json.RawMessage(`{"prompt":"go"}`), nil)
			if err != nil {
				t.Fatal(err)
			}
			usage := result.Details.(map[string]any)["subagentUsage"].(agentcore.TokenTotals)
			if usage.InputTokens != 100 || usage.OutputTokens != 7 || usage.Responses != 1 {
				t.Fatalf("result usage = %+v", usage)
			}
			if withEmitter && last.Usage != usage {
				t.Fatalf("progress usage = %+v, final = %+v", last.Usage, usage)
			}
		})
	}
}
