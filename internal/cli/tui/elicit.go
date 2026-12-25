package tui

// The extension elicitation dialog.
//
// An MCP extension can ask the person a question through elicitation/create
// while its tool call is in flight. Golder routes that request to this modal,
// which has the same one-at-a-time contract as the approval and ask_user
// cards. The answer goes back to the extension over MCP and is only UI input
// for that one request: it grants no sandbox capability, operator confirmation
// or policy approval.

import (
	"context"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/diagtrace"
)

// elicitRequestMsg is sent from the run goroutine to the UI when an extension
// asks the person a question through MCP elicitation/create. The MCP request
// blocks on reply until the person answers (or the run is cancelled, which
// closes the dialog with Action "cancel").
type elicitRequestMsg struct {
	req   agentcore.ElicitationRequest
	reply chan agentcore.ElicitationAnswer
}

// elicitState carries the waiting request's reply channel on the open dialog.
type elicitState struct {
	reply chan agentcore.ElicitationAnswer
}

// elicit is the run's interactive extension-question channel, handed to the
// extension host through run.Gates. It puts the request to the UI goroutine
// and blocks until the person answers or the run is cancelled.
func (s *runSession) elicit(ctx context.Context, req agentcore.ElicitationRequest) (agentcore.ElicitationAnswer, error) {
	ch := s.approvalCh
	if ch == nil {
		// No interactive UI in this run: report "cancel" so the extension can
		// fall back to its own confirmation flow.
		return agentcore.ElicitationAnswer{Action: "cancel"}, nil
	}
	reply := make(chan agentcore.ElicitationAnswer, 1)
	select {
	case ch <- elicitRequestMsg{req: req, reply: reply}:
	case <-ctx.Done():
		return agentcore.ElicitationAnswer{}, ctx.Err()
	}
	select {
	case ans := <-reply:
		if ans.Action == "" {
			return agentcore.ElicitationAnswer{Action: "cancel"}, nil
		}
		return ans, nil
	case <-ctx.Done():
		return agentcore.ElicitationAnswer{}, ctx.Err()
	}
}

// openElicit arms the dialog for one extension elicitation. The extension's
// message is untrusted text; it is shown as plain wrapped lines below the
// host-derived source and tool labels, and the dialog's answer only picks
// accept/decline/cancel for that single request.
func (m *Model) openElicit(req agentcore.ElicitationRequest, reply chan agentcore.ElicitationAnswer) {
	diagtrace.Event("approval", "open elicit running=%t", m.running)
	m.menu.close()
	title := "Extension asks for confirmation"
	if tool := strings.TrimSpace(req.Tool); tool != "" {
		title = tool + " asks for confirmation"
	}
	detail := []string{}
	if src := strings.TrimSpace(req.Source); src != "" {
		detail = append(detail, "Extension: "+src)
	}
	detail = append(detail, "This answers only this request; it grants no host permissions.")
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		msg = "(no message)"
	}
	lines := wrapLines(msg, 76)
	const maxElicitLines = 12
	if len(lines) > maxElicitLines {
		lines = append(lines[:maxElicitLines], "…")
	}
	detail = append(detail, lines...)
	m.approval = approvalDialog{
		active: true,
		kind:   "elicit",
		title:  title,
		detail: detail,
		elicit: &elicitState{reply: reply},
		rows: []approvalRow{
			{"Approve", "y", "accept"},
			{"Decline", "n", "decline"},
			{"Cancel", "esc", "cancel"},
		},
	}
}

// elicitAnswerFor maps the dialog row value to the MCP action. Anything other
// than an explicit approve/decline is a cancel, never an approval.
func elicitAnswerFor(value string) agentcore.ElicitationAnswer {
	switch value {
	case "accept", "decline", "cancel":
		return agentcore.ElicitationAnswer{Action: value}
	default:
		return agentcore.ElicitationAnswer{Action: "cancel"}
	}
}

// deliverElicit sends exactly one answer to the waiting MCP request and
// advances the dialog queue.
func (m *Model) deliverElicit(d approvalDialog, ans agentcore.ElicitationAnswer) {
	if d.elicit != nil {
		select {
		case d.elicit.reply <- ans:
		default:
		}
	}
	m.openNextQueuedApproval()
}
