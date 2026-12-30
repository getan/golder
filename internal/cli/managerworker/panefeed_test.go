package managerworker

import (
	"bytes"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/redact"
)

// installRedactor puts a real redactor in place for the duration of one test.
// The default is process-wide, so the previous value is restored on cleanup.
func installRedactor(t *testing.T, secrets ...string) {
	t.Helper()
	r, err := redact.New(redact.Config{Mode: redact.Redact})
	if err != nil {
		t.Fatal(err)
	}
	r.AddKnown(secrets...)
	redact.SetDefault(r)
	t.Cleanup(func() { redact.SetDefault(nil) })
}

// assistantEnd builds the event the runtime emits when a message completes.
func assistantEnd(content ...agentcore.Content) agentcore.MessageEndEvent {
	return agentcore.MessageEndEvent{Message: agentcore.AssistantMessage{Content: agentcore.ContentList(content)}}
}

func TestPaneFeedPrintsBodyText(t *testing.T) {
	installRedactor(t)
	var buf bytes.Buffer
	feed := &paneFeed{out: &buf}

	feed.event(assistantEnd(agentcore.NewTextContent("Added the regression test.")))

	if got := buf.String(); !strings.Contains(got, "Added the regression test.") {
		t.Fatalf("pane output = %q, want the message body", got)
	}
}

// TestPaneFeedIgnoresReasoning is the contract the operator asked for: the pane
// shows the answer, never the model's reasoning.
func TestPaneFeedIgnoresReasoning(t *testing.T) {
	installRedactor(t)
	var buf bytes.Buffer
	feed := &paneFeed{out: &buf}

	feed.event(assistantEnd(agentcore.NewThinkingContent("secret chain of thought")))
	if buf.Len() != 0 {
		t.Fatalf("pane output = %q, want nothing for a reasoning-only message", buf.String())
	}

	// A turn that reasons and then answers must show only the answer.
	feed.event(assistantEnd(
		agentcore.NewThinkingContent("considering options"),
		agentcore.NewTextContent("Here is the answer."),
	))
	got := buf.String()
	if strings.Contains(got, "considering options") {
		t.Fatalf("pane output = %q, want no reasoning text", got)
	}
	if !strings.Contains(got, "Here is the answer.") {
		t.Fatalf("pane output = %q, want the answer body", got)
	}
}

// TestPaneFeedIgnoresToolEvents pins the other half of the same decision: tool
// cards and intermediate progress stay out of the pane.
func TestPaneFeedIgnoresToolEvents(t *testing.T) {
	installRedactor(t)
	var buf bytes.Buffer
	feed := &paneFeed{out: &buf}

	feed.event(agentcore.ToolExecutionStartEvent{ToolCallID: "1", ToolName: "bash"})
	feed.event(agentcore.ToolExecutionEndEvent{ToolCallID: "1", ToolName: "bash"})
	feed.event(agentcore.TurnStartEvent{})

	if buf.Len() != 0 {
		t.Fatalf("pane output = %q, want no tool rendering", buf.String())
	}
}

// TestPaneFeedSkipsBlankMessage keeps tool-only turns from printing stray blank
// lines: an assistant message with no text says nothing worth a line.
func TestPaneFeedSkipsBlankMessage(t *testing.T) {
	installRedactor(t)
	var buf bytes.Buffer
	feed := &paneFeed{out: &buf}

	feed.event(assistantEnd(agentcore.NewToolCallContent("1", "bash", nil)))
	if buf.Len() != 0 {
		t.Fatalf("pane output = %q, want nothing for a text-free message", buf.String())
	}
}

// TestPaneFeedDisabledWithoutTerminal is the log-safety rule: a redirected
// stderr must not accumulate a transcript.
func TestPaneFeedDisabledWithoutTerminal(t *testing.T) {
	if feed := newPaneFeed(&bytes.Buffer{}); feed != nil {
		t.Fatal("want no feed for a non-terminal writer")
	}
}

// TestPaneFeedRedactsBeforePrinting keeps credentials out of a surface that
// stays on screen and scrolls.
func TestPaneFeedRedactsBeforePrinting(t *testing.T) {
	// Deliberately not secret-shaped: this test is about AddKnown, and a
	// realistic-looking fixture only invites confusion with the real rule table.
	const secret = "fixture-credential-value-1234"
	installRedactor(t, secret)
	var buf bytes.Buffer
	feed := &paneFeed{out: &buf}

	feed.event(assistantEnd(agentcore.NewTextContent("the key is " + secret + " use it")))

	if got := buf.String(); strings.Contains(got, secret) {
		t.Fatalf("pane output leaked the secret: %q", got)
	}
	if !strings.Contains(buf.String(), "key is") {
		t.Fatalf("pane output = %q, want the surrounding text kept", buf.String())
	}
}

// TestPaneFeedWithheldWithoutRedactor fails closed: if this process cannot
// redact, it prints nothing rather than risking a leak.
func TestPaneFeedWithheldWithoutRedactor(t *testing.T) {
	redact.SetDefault(nil)
	var buf bytes.Buffer
	feed := &paneFeed{out: &buf}

	feed.event(assistantEnd(agentcore.NewTextContent("anything at all")))
	if buf.Len() != 0 {
		t.Fatalf("pane output = %q, want nothing when redaction is unavailable", buf.String())
	}
}

// TestPaneFeedTruncatesLongMessage bounds one message so a runaway answer
// cannot bury the pane.
func TestPaneFeedTruncatesLongMessage(t *testing.T) {
	installRedactor(t)
	var buf bytes.Buffer
	feed := &paneFeed{out: &buf}

	feed.event(assistantEnd(agentcore.NewTextContent(strings.Repeat("a", paneMessageLimit+50))))

	got := strings.TrimSpace(buf.String())
	if runes := []rune(got); len(runes) > paneMessageLimit {
		t.Fatalf("pane message length = %d, want at most %d", len(runes), paneMessageLimit)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("pane message = %q, want a truncation marker", got)
	}
}

// TestPaneFeedNilIsNoOp lets callers skip branching on a disabled pane.
func TestPaneFeedNilIsNoOp(t *testing.T) {
	var feed *paneFeed
	feed.event(assistantEnd(agentcore.NewTextContent("ignored")))
}

func TestPaneFeedTaskStartHighlightsWorkerName(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	var buf bytes.Buffer
	feed := &paneFeed{out: &buf}
	feed.taskStart("fix-worker-reuse")
	got := buf.String()
	if !strings.Contains(got, paneTaskHeaderColor) || !strings.Contains(got, "fix-worker-reuse") || !strings.Contains(got, paneTaskHeaderReset) {
		t.Fatalf("task header = %q, want highlighted worker name", got)
	}
	if strings.Count(got, "\n") != 2 {
		t.Fatalf("task header should be one blank line plus one header line: %q", got)
	}
}

func TestPaneFeedTaskStartNoColorAndNil(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	var buf bytes.Buffer
	feed := &paneFeed{out: &buf}
	feed.taskStart("plain-worker")
	if got := buf.String(); strings.Contains(got, paneTaskHeaderColor) || !strings.Contains(got, "plain-worker") {
		t.Fatalf("NO_COLOR task header = %q", got)
	}
	var nilFeed *paneFeed
	nilFeed.taskStart("ignored")
}
