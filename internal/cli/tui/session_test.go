package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/session"
)

// newTestStore opens a session store rooted at a temp dir so persistence/resume
// can be exercised without touching ~/.golder.
func newTestStore(t *testing.T) *session.Store {
	t.Helper()
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return store
}

// saveSession writes a linear session with the given messages and returns its id.
func saveSession(t *testing.T, store *session.Store, msgs agentcore.MessageList) string {
	t.Helper()
	now := time.Now().UTC()
	header := session.SessionHeader{
		ID:        session.NewID(now),
		CreatedAt: now,
		UpdatedAt: now,
		Model:     "test-model",
		Provider:  "test-provider",
	}
	if err := store.Save(header, msgs); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return header.ID
}

// TestResumeSeedsTranscript constructs a session with a few messages, resumes it
// through newRunSessionWithStore, seeds a transcript with the returned history,
// and asserts the initial transcript blocks carry those messages (FR-16 resume).
func TestResumeSeedsTranscript(t *testing.T) {
	store := newTestStore(t)
	id := saveSession(t, store, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hello, world")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("hello back")}},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("second question")}},
	})

	s, history, err := newRunSessionWithStore(store, Options{ResumeID: id})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	if len(history) != 3 {
		t.Fatalf("history len = %d, want 3", len(history))
	}
	// The persisted cursor must cover the full resumed history so the first new
	// turn appends only fresh messages, not a re-save of history.
	if s.persisted != 3 {
		t.Errorf("persisted = %d, want 3", s.persisted)
	}
	if s.curLeaf == "" {
		t.Error("curLeaf should be the resumed leaf, got empty")
	}

	tr := newTranscript(DefaultTheme())
	seedTranscript(&tr, history)

	wantTexts := []string{"hello, world", "hello back", "second question"}
	if len(tr.blocks) != len(wantTexts) {
		t.Fatalf("transcript blocks = %d, want %d", len(tr.blocks), len(wantTexts))
	}
	for i, want := range wantTexts {
		if tr.blocks[i].text != want {
			t.Errorf("block[%d] = %q, want %q", i, tr.blocks[i].text, want)
		}
	}
}

// TestSeedTranscriptHidesSyntheticUserMessages: a user-role message the runtime
// injected (an unfinished-work continuation, a reminder) is not something the
// person typed, so resuming must not replay it as one of their turns.
func TestSeedTranscriptHidesSyntheticUserMessages(t *testing.T) {
	history := agentcore.MessageList{
		agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("do the work")}),
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("step one is next")}},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Synthetic: true, Content: agentcore.ContentList{agentcore.NewTextContent("Your todo list still has unfinished items, so this task is not complete.")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("done")}},
	}
	tr := newTranscript(DefaultTheme())
	seedTranscript(&tr, history)
	var users []string
	for _, block := range tr.blocks {
		if block.role == roleUser {
			users = append(users, block.text)
		}
	}
	if len(users) != 1 || users[0] != "do the work" {
		t.Fatalf("resumed user blocks = %q, want only the person's prompt", users)
	}
}

// TestSeedTranscriptKeepsLegacyUserMessages: sessions written before
// UserMessage.Synthetic have no synthetic key. They must still load, and their
// user turns (including a stored continuation prompt) replay as before; the
// compatibility promise is loading, not retroactive hiding.
func TestSeedTranscriptKeepsLegacyUserMessages(t *testing.T) {
	raw, err := json.Marshal(agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("legacy prompt")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var history agentcore.MessageList
	if err := json.Unmarshal(raw, &history); err != nil {
		t.Fatal(err)
	}
	tr := newTranscript(DefaultTheme())
	seedTranscript(&tr, history)
	if len(tr.blocks) != 1 || tr.blocks[0].role != roleUser || tr.blocks[0].text != "legacy prompt" {
		t.Fatalf("legacy session user message did not replay: %+v", tr.blocks)
	}
}

// TestSeedTranscriptReplaysToolCards verifies a resumed session reconstructs
// the same cards the live run showed: each call is paired with its recorded
// result (so the response body survives), the todo card keeps its checklist,
// and a call that never ran (interrupted) closes as a warn like the live
// closeout rather than replaying as a compact system line.
func TestSeedTranscriptReplaysToolCards(t *testing.T) {
	args, err := json.Marshal(map[string]any{"todos": []any{
		map[string]any{"content": "run tests", "status": "completed"},
		map[string]any{"content": "commit", "status": "pending"},
	}})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	history := agentcore.MessageList{
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{
				agentcore.ToolCallContent{Type: agentcore.ContentTypeToolCall, ID: "1", Name: "todo", Arguments: args},
				agentcore.ToolCallContent{Type: agentcore.ContentTypeToolCall, ID: "2", Name: "bash", Arguments: []byte(`{"command":"ls"}`)},
				agentcore.ToolCallContent{Type: agentcore.ContentTypeToolCall, ID: "3", Name: "read", Arguments: []byte(`{"path":"never.go"}`)},
			},
		},
		agentcore.ToolResultMessage{
			RoleField: agentcore.RoleToolResult, ToolCallID: "1", ToolName: "todo",
			Content: agentcore.ContentList{agentcore.NewTextContent("Todos:\n  [x] run tests\n  [ ] commit\n(1/2 completed)")},
		},
		agentcore.ToolResultMessage{
			RoleField: agentcore.RoleToolResult, ToolCallID: "2", ToolName: "bash",
			Content: agentcore.ContentList{agentcore.NewTextContent("a.go\nb.go")},
		},
	}
	tr := newTranscript(DefaultTheme())
	tr.setSize(80, 24)
	seedTranscript(&tr, history)

	cards := map[string]*toolCard{}
	for _, blk := range tr.blocks {
		if blk.role == roleTool && blk.card != nil {
			cards[blk.card.id] = blk.card
		}
		// Exploration calls (read/ls/grep/find) coalesce into one cell, so the
		// replayed cards live inside the group rather than on the block.
		if blk.group != nil {
			for _, c := range blk.group.cards {
				cards[c.id] = c
			}
		}
	}
	if len(cards) != 3 {
		t.Fatalf("replayed cards = %d, want 3 (every call becomes a card)", len(cards))
	}
	// The todo card keeps its checklist from the call's own arguments.
	todo := stripANSI(cards["1"].render(DefaultTheme(), 80))
	for _, want := range []string{"│ [x] run tests", "│ [ ] commit"} {
		if !strings.Contains(todo, want) {
			t.Errorf("replayed todo card missing %q\n%s", want, todo)
		}
	}
	// The bash card carries its recorded output.
	bash := cards["2"].render(DefaultTheme(), 80)
	if !strings.Contains(bash, "a.go") {
		t.Errorf("replayed bash card missing its result\n%s", bash)
	}
	if cards["2"].state != cardSuccess {
		t.Errorf("bash card state = %v, want success", cards["2"].state)
	}
	// The call with no recorded result never ran: warn, not success.
	if cards["3"].state != cardWarn {
		t.Errorf("unexecuted call state = %v, want warn", cards["3"].state)
	}
}

func TestSeedTranscriptPairsReusedCallIDsByAssistantTurn(t *testing.T) {
	history := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("first")}},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewToolCallContent("call_1", "bash", json.RawMessage(`{"command":"first"}`))},
		},
		agentcore.ToolResultMessage{
			RoleField: agentcore.RoleToolResult, ToolCallID: "call_1", ToolName: "bash",
			Content: agentcore.ContentList{agentcore.NewTextContent("first output")},
		},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("second")}},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewToolCallContent("call_1", "bash", json.RawMessage(`{"command":"second"}`))},
		},
		agentcore.ToolResultMessage{
			RoleField: agentcore.RoleToolResult, ToolCallID: "call_1", ToolName: "bash",
			Content: agentcore.ContentList{agentcore.NewTextContent("second output")},
		},
	}
	tr := newTranscript(DefaultTheme())
	seedTranscript(&tr, history)
	var outputs []string
	for _, blk := range tr.blocks {
		if blk.role == roleTool && blk.card != nil {
			outputs = append(outputs, blk.card.rawResponse)
		}
	}
	if len(outputs) != 2 || outputs[0] != "first output" || outputs[1] != "second output" {
		t.Fatalf("replayed outputs = %q, want [first output, second output]", outputs)
	}
}

// TestBuildConfigAssembly asserts the run-config assembly maps the live config
// onto RunConfig without a live provider: the model/provider/thinking/window
// fields flow through, compaction is enabled, and the tool registry is wired.
func TestBuildConfigAssembly(t *testing.T) {
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{
		Model:         "opus-test",
		ProviderName:  "anthropic",
		ThinkingLevel: agentcore.ThinkingLevel("high"),
	})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}

	cfg := s.buildConfig(nil)
	if cfg.Model != "opus-test" {
		t.Errorf("cfg.Model = %q, want opus-test", cfg.Model)
	}
	if cfg.Provider != "anthropic" {
		t.Errorf("cfg.Provider = %q, want anthropic", cfg.Provider)
	}
	if cfg.ThinkingLevel != agentcore.ThinkingLevel("high") {
		t.Errorf("cfg.ThinkingLevel = %q, want high", cfg.ThinkingLevel)
	}
	if cfg.ContextWindow <= 0 {
		t.Errorf("cfg.ContextWindow = %d, want a positive default", cfg.ContextWindow)
	}
	if !cfg.Compaction.Enabled {
		t.Error("cfg.Compaction.Enabled = false, want true (DefaultCompactionSettings)")
	}
	if cfg.Batch.Registry == nil {
		t.Error("cfg.Batch.Registry is nil, want the assembled tool registry")
	}
	if cfg.Stream == nil {
		t.Error("cfg.Stream is nil, want a stream fn derived from the provider")
	}
}

// TestFreshSessionPersists starts a fresh session, appends a turn to the context,
// persists it, and confirms it round-trips back through the store (FR-16 persist).
func TestFreshSessionPersists(t *testing.T) {
	store := newTestStore(t)
	s, history, err := newRunSessionWithStore(store, Options{Model: "m", ProviderName: "p"})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	if history != nil {
		t.Fatalf("fresh session history = %v, want nil", history)
	}

	s.agentCtx.Messages = append(s.agentCtx.Messages,
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("yo")}},
	)
	if err := s.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if s.persisted != 2 {
		t.Errorf("persisted = %d, want 2", s.persisted)
	}

	_, msgs, err := store.Load(s.header.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("persisted messages = %d, want 2", len(msgs))
	}

	// A second persist with no new messages is a no-op.
	before := s.curLeaf
	if err := s.persist(); err != nil {
		t.Fatalf("persist (no-op): %v", err)
	}
	if s.curLeaf != before {
		t.Errorf("curLeaf changed on no-op persist: %q -> %q", before, s.curLeaf)
	}
}

// TestPersistAfterCompaction checks that resume separates the visible history
// from the model window and that the next save appends to the marker.
func TestPersistAfterCompaction(t *testing.T) {
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{Model: "m", ProviderName: "p"})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}

	// Persist a few turns so the cursor advances past what compaction will keep.
	for i := 0; i < 4; i++ {
		s.agentCtx.Messages = append(s.agentCtx.Messages,
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("q")}},
			agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("a")}},
		)
	}
	if err := s.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if s.persisted != 8 {
		t.Fatalf("persisted = %d, want 8 before compaction", s.persisted)
	}

	oldLeaf := s.curLeaf
	before := s.agentCtx.Messages
	summary := agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "summary", KeptCount: 2}
	if err := s.buildConfig(nil).PersistCompaction(before, summary); err != nil {
		t.Fatal(err)
	}
	resumed, transcript, err := newRunSessionWithStore(store, Options{ResumeID: s.header.ID, Model: "m", ProviderName: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript) != 8 || len(resumed.agentCtx.Messages) != 3 || resumed.persisted != 3 {
		t.Fatalf("resume: transcript=%d model=%d persisted=%d", len(transcript), len(resumed.agentCtx.Messages), resumed.persisted)
	}
	resumed.agentCtx.Messages = append(resumed.agentCtx.Messages, userMsg("after compaction"))
	if err := resumed.persist(); err != nil {
		t.Fatal(err)
	}
	if history, ok := resumed.rewindConversation(oldLeaf); !ok || len(history) != 8 || len(resumed.agentCtx.Messages) != 8 {
		t.Fatalf("pre-compaction leaf no longer rewinds correctly: %v, %d messages", ok, len(history))
	}
}

// TestCheckpointMidRunPersistsTurn covers the mid-run checkpoint hook the run
// loop calls at turn boundaries: a save lands with the messages produced so
// far, advances the branch cursor, and no-ops when nothing new arrived.
func TestCheckpointMidRunPersistsTurn(t *testing.T) {
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{Model: "m", ProviderName: "p"})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	ctx := context.Background()

	// Simulate the loop after finalizing the first assistant reply.
	s.agentCtx.Messages = append(s.agentCtx.Messages,
		userMsg("prompt"),
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("reply")}},
	)
	s.checkpointMidRun(ctx, s.agentCtx, false)

	_, msgs, err := store.Load(s.header.ID)
	if err != nil {
		t.Fatalf("Load after checkpoint: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("persisted messages = %d, want 2 (the turn so far)", len(msgs))
	}
	if s.persisted != 2 || s.curLeaf == "" {
		t.Fatalf("persisted = %d curLeaf = %q, want 2 and a leaf", s.persisted, s.curLeaf)
	}
	// A checkpoint with nothing new is a no-op: the branch (and its entry ids)
	// must not be rewritten.
	leaf := s.curLeaf
	s.checkpointMidRun(ctx, s.agentCtx, false)
	if s.curLeaf != leaf {
		t.Errorf("no-op checkpoint changed the leaf: %q -> %q", leaf, s.curLeaf)
	}
}

// TestSideRunConfigDisablesCheckpoint locks the /btw contract: a side thread
// reads the main conversation but must never write it, so its run config
// carries no mid-run checkpoint hook while a normal run does.
func TestSideRunConfigDisablesCheckpoint(t *testing.T) {
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{Model: "m", ProviderName: "p"})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	if s.buildConfig(nil).Checkpoint == nil {
		t.Error("normal runs must carry the mid-run checkpoint hook")
	}
	s.memoryRoot = t.TempDir()
	if cfg := s.sideRunConfig(nil); cfg.Checkpoint != nil || cfg.PersistCompaction != nil || cfg.MemoryRoot != "" {
		t.Error("/btw side runs must not save a transcript marker or a memory checkpoint")
	}
}

func saveSessionWith(t *testing.T, store *session.Store, model, provider string, msgs agentcore.MessageList) string {
	t.Helper()
	now := time.Now().UTC()
	header := session.SessionHeader{
		ID:        session.NewID(now),
		CreatedAt: now,
		UpdatedAt: now,
		Model:     model,
		Provider:  provider,
	}
	if err := store.Save(header, msgs); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return header.ID
}

func userMsg(text string) agentcore.Message {
	return agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

// TestSwitchToSession verifies in-TUI session switching: the current session is
// persisted first, the target loads with its history, and the live run
// configuration stays with this process (see TestSwitchToKeepsLiveRunConfig).
func TestSwitchToSession(t *testing.T) {
	store := newTestStore(t)
	idA := saveSessionWith(t, store, "model-a", "prov", nil)
	idB := saveSessionWith(t, store, "model-b", "prov", agentcore.MessageList{userMsg("hi b")})

	s := &runSession{
		store:    store,
		header:   session.SessionHeader{ID: idA, Model: "model-a", Provider: "prov"},
		agentCtx: &agentcore.AgentContext{Messages: agentcore.MessageList{userMsg("unsaved a")}},
		live:     &cli.LiveConfig{Model: "model-a", ProviderName: "prov"},
	}

	msgs, err := s.switchTo(idB)
	if err != nil {
		t.Fatalf("switchTo: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("loaded msgs = %d, want 1", len(msgs))
	}
	if s.header.ID != idB {
		t.Errorf("header.ID = %q, want %q", s.header.ID, idB)
	}
	if s.live.Model != "model-a" {
		t.Errorf("live.Model = %q, want it untouched at model-a (the record is history, not a configuration)", s.live.Model)
	}
	if s.persisted != 1 || s.curLeaf == "" {
		t.Errorf("persisted = %d curLeaf = %q, want 1 and non-empty", s.persisted, s.curLeaf)
	}
	if s.hookDeps.SessionID != idB {
		t.Errorf("hookDeps.SessionID = %q, want %q", s.hookDeps.SessionID, idB)
	}
	// The unsaved turn on A must have been persisted before the switch.
	_, aEntries, err := store.LoadEntries(idA)
	if err != nil {
		t.Fatalf("LoadEntries(A): %v", err)
	}
	if len(aEntries) != 1 {
		t.Fatalf("session A should hold the unsaved turn, got %d entries", len(aEntries))
	}
	um, ok := aEntries[0].Message.(agentcore.UserMessage)
	if !ok || agentcore.ContentToText(um.Content) != "unsaved a" {
		t.Errorf("session A entry = %T, want the unsaved user turn", aEntries[0].Message)
	}

	// Switching to the active session and to unknown/empty ids errors.
	if _, err := s.switchTo(idB); err == nil {
		t.Error("switch to active session should error")
	}
	if _, err := s.switchTo(""); err == nil {
		t.Error("switch to empty id should error")
	}
	if _, err := s.switchTo("no-such-session"); err == nil {
		t.Error("switch to unknown id should error")
	}
	if s.header.ID != idB {
		t.Errorf("failed switch must not move header, got %q", s.header.ID)
	}
}

// TestSwitchToKeepsLiveRunConfig pins what /resume does NOT do: the target's
// recorded provider/model are its history, not a configuration to adopt, so a
// session switched mid-flight keeps serving with the live provider, model,
// overrides and thinking level — exactly as a launch on the same session does.
func TestSwitchToKeepsLiveRunConfig(t *testing.T) {
	store := newTestStore(t)
	idA := saveSessionWith(t, store, "model-a", "anthropic", nil)
	idB := saveSessionWith(t, store, "gpt-4o", "openai", nil)

	live := &cli.LiveConfig{
		Model:         "model-a",
		ProviderName:  "anthropic",
		ThinkingLevel: "xhigh",
		BaseURL:       "https://gateway.example/v1",
		Protocol:      "openai",
	}
	s := &runSession{
		store:    store,
		header:   session.SessionHeader{ID: idA, Model: "model-a", Provider: "anthropic"},
		agentCtx: &agentcore.AgentContext{},
		live:     live,
	}
	if _, err := s.switchTo(idB); err != nil {
		t.Fatalf("switchTo: %v", err)
	}
	if s.header.ID != idB {
		t.Fatalf("header.ID = %q, want the target session %q", s.header.ID, idB)
	}
	if s.live.ProviderName != "anthropic" || s.live.Model != "model-a" {
		t.Errorf("live = (%q, %q), want it untouched at (anthropic, model-a): resume must not adopt the session's record",
			s.live.ProviderName, s.live.Model)
	}
	if s.live.BaseURL != "https://gateway.example/v1" || s.live.Protocol != "openai" {
		t.Errorf("base-url/protocol = (%q, %q), want the live overrides untouched", s.live.BaseURL, s.live.Protocol)
	}
	if s.live.ThinkingLevel != "xhigh" {
		t.Errorf("thinking level should be kept, got %q", s.live.ThinkingLevel)
	}
	// The budget is still re-resolved against the live model, so the gauge and
	// the auto-compaction threshold describe the model actually in use.
	if s.live.ContextWindow <= 0 {
		t.Errorf("ContextWindow = %d, want a resolved budget", s.live.ContextWindow)
	}
}

// TestAdoptRebuildsPrompt pins the in-TUI /resume path (switchTo → adopt): the
// session being switched to runs under the CURRENT binary's guide with its own
// recorded user inputs, not under the prompt frozen in its file.
func TestAdoptRebuildsPrompt(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().UTC()
	stale := "You are golder, a helpful coding agent.\n\n[obsolete guide]\n\nEnvironment:\n- Date: 2026-09-28"
	if err := store.Save(session.SessionHeader{
		ID: "stale-session", CreatedAt: now, UpdatedAt: now, SystemPrompt: stale,
		BaseInstruction: "custom base", AppendInstructions: []string{"keep me"},
	}, agentcore.MessageList{userMsg("hi")}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	s := &runSession{
		store:    store,
		header:   session.SessionHeader{ID: "current", Model: "m", Provider: "prov"},
		agentCtx: &agentcore.AgentContext{SystemPrompt: "current prompt"},
		live:     &cli.LiveConfig{Model: "m", ProviderName: "prov"},
		// The launch's prompt inputs, as cmd/golder wires them.
		prompt: runtime.PromptInputs{WorkingDir: t.TempDir()},
	}
	if _, err := s.switchTo("stale-session"); err != nil {
		t.Fatalf("switchTo: %v", err)
	}

	got := s.agentCtx.SystemPrompt
	if strings.Contains(got, "obsolete guide") {
		t.Errorf("adopted session must not keep the stored guide:\n%.200s", got)
	}
	if !strings.HasPrefix(got, "custom base") {
		t.Errorf("adopted session must keep its recorded base, got:\n%.200s", got)
	}
	if !strings.Contains(got, "keep me") {
		t.Errorf("adopted session must keep its recorded appendix:\n%s", got)
	}
}
