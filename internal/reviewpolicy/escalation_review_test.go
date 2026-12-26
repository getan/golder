package reviewpolicy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/jev"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/permissions"
)

type reviewRoundTrip func(*http.Request) (*http.Response, error)

func (f reviewRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAutomaticEscalationReReviewUsesContextualFallback(t *testing.T) {
	cwd := t.TempDir()
	command := "go test ./example"
	previous := json.RawMessage(`{"command":"go test ./example"}`)
	current := json.RawMessage(`{"command":"go test ./example","sandbox_permissions":"require_escalated","justification":"test cache access"}`)
	const failure = "PRIVATE_FAILURE_MARKER: operation not permitted"
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run the tests")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("old", "bash", previous)}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "old", ToolName: "bash", IsError: true,
			Content: agentcore.ContentList{agentcore.NewTextContent(failure)}, Details: map[string]any{"envelope": "sandbox", "exitCode": 1, "sandboxDenied": true}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("retry", "bash", current)}},
	}
	jevRequests := 0
	transport := reviewRoundTrip(func(req *http.Request) (*http.Response, error) {
		jevRequests++
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), failure) {
			t.Fatal("the decision-model route must not receive tool output")
		}
		answers := `{"model":"jev-test","answers":{` +
			`"level":{"type":"choice","choice":"contain","probabilities":{"contain":0.95,"allow":0.05},"confidence":0.95},` +
			`"risk":{"type":"score","score":0.5,"probabilities":{"0":0.5,"1":0.5},"confidence":0.9},` +
			`"irreversible":{"type":"noul","noul":0.01},"touches_secrets":{"type":"noul","noul":0.01},` +
			`"matches_intent":{"type":"noul","noul":0.01},` +
			`"reason":{"type":"choice","choice":"build_or_test","probabilities":{"build_or_test":0.9,"unknown":0.1},"confidence":0.9}}}`
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(answers)), Request: req}, nil
	})
	client := jev.New(jev.Config{Endpoint: "https://review.invalid", APIKey: "test", MaxRetries: -1, HTTPClient: &http.Client{Transport: transport}})
	var prompts []string
	fallback := judge.NewLLMJudge(func(_ context.Context, _, prompt string) (string, error) {
		prompts = append(prompts, prompt)
		return `{"level":"confirm","risk":"low","authorization":"high","rationale":"bounded retry"}`, nil
	}, cwd, true)
	var records []CallRecord
	classifier := &Classifier{Client: client, Fallback: fallback, Config: DefaultConfig(), Cwd: cwd, Observer: func(r CallRecord) { records = append(records, r) }}
	gate := judge.ConsentGate(judge.ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: classifier,
		Escalation: judge.NewEscalationMemo(), Sandboxed: func(string) bool { return true },
	})
	ctx := agentcore.WithMessageSnapshot(context.Background(), msgs)
	decision := gate(ctx, agentcore.AgentToolCall{ID: "retry", Name: "bash", Arguments: current})
	if decision == nil || decision.Block || !decision.Direct || decision.Sandbox {
		t.Fatalf("decision=%+v for %q, want reviewed direct grant", decision, command)
	}
	if jevRequests != 1 || len(prompts) != 1 {
		t.Fatalf("decision-model calls=%d contextual reviews=%d, want one each", jevRequests, len(prompts))
	}
	for _, want := range []string{failure, "prior reviewer decision for this request: contain", "retry_round: 2"} {
		if !strings.Contains(prompts[0], want) {
			t.Errorf("contextual re-review missing %q:\n%s", want, prompts[0])
		}
	}
	if len(records) != 2 || records[0].Routed != "decided" || records[1].Escalation != "sandbox retry needs contextual review" {
		t.Fatalf("review route records = %+v", records)
	}
}
