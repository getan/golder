package managerworker

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/x/term"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/redact"
)

// paneMessageLimit bounds one assistant message on the worker pane. The pane is
// a live view, not an archive: the full answer still reaches the manager as
// evidence, which is where a reviewer reads it in its entirety.
const paneMessageLimit = 2000

const (
	paneTaskHeaderColor = "\x1b[1;36m"
	paneTaskHeaderReset = "\x1b[0m"
)

// paneFeed writes assistant message text to the worker's own pane so an
// operator can watch the work without attaching to the runtime.
//
// It prints body text only. Reasoning is a separate content type
// (agentcore.ThinkingContent) that ContentToText skips, and tool calls are not
// rendered at all, so both stay out of the feed by construction rather than by
// filtering. A worker whose output is not a terminal gets no feed: the pane is
// the only intended destination, and a redirected stderr must not fill with
// transcript.
type paneFeed struct {
	out io.Writer
}

// newPaneFeed returns nil when out is not a terminal. A nil feed is safe to use
// and renders nothing, so callers need no branch.
func newPaneFeed(out io.Writer) *paneFeed {
	if !isTerminalWriter(out) {
		return nil
	}
	return &paneFeed{out: out}
}

func isTerminalWriter(out io.Writer) bool {
	f, ok := out.(*os.File)
	return ok && f != nil && term.IsTerminal(f.Fd())
}

// event renders one agent event. Only a finished assistant message reaches the
// pane; every other event returns without writing anything.
func (p *paneFeed) event(event agentcore.AgentEvent) {
	if p == nil {
		return
	}
	end, ok := event.(agentcore.MessageEndEvent)
	if !ok {
		return
	}
	// MessageEndEvent carries the authoritative final text, so the feed never
	// has to reconcile streaming deltas that a provider may have rewritten.
	assistant, ok := end.Message.(agentcore.AssistantMessage)
	if !ok {
		return
	}
	p.message(agentcore.ContentToText(assistant.Content))
}

// taskStart marks the beginning of a new task in a reused worker pane. Only
// the worker display name is highlighted; the rest of the pane output stays
// unchanged.
func (p *paneFeed) taskStart(name string) {
	if p == nil {
		return
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	name = truncateRunes(name, 64)
	if os.Getenv("NO_COLOR") != "" {
		fmt.Fprintf(p.out, "\n── %s ──\n", name)
		return
	}
	fmt.Fprintf(p.out, "\n%s── %s ──%s\n", paneTaskHeaderColor, name, paneTaskHeaderReset)
}

// message prints one assistant message body. A turn that only called tools
// carries no text, and printing its blank line would be noise.
func (p *paneFeed) message(text string) {
	if p == nil {
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	// The pane stays on screen and scrolls, so it gets the same treatment as
	// any other shared surface: no credential ever reaches it. Without a
	// redactor the feed prints nothing rather than guessing.
	redactor := redact.Default()
	if redactor == nil {
		return
	}
	text = strings.TrimSpace(redactor.Text(redact.SeamAssistant, "", text))
	if text == "" {
		return
	}
	// truncateRunes returns limit runes plus the ellipsis, so the marker is
	// already inside the budget: pass one less to keep the whole line bounded.
	fmt.Fprintf(p.out, "\n%s\n", truncateRunes(text, paneMessageLimit-1))
}
