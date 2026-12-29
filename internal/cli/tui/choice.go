package tui

// The ask_user choice card.
//
// It is the approval dialog's sibling: same modal slot, same one-at-a-time
// contract, same reply-channel handshake that blocks the waiting tool call and
// is released fail-closed when the run ends. What differs is the question. An
// approval asks "may this run?", so Esc and a deny row are legitimate answers;
// a choice card asks "which of these?", so there is no dismiss row and Esc does
// nothing — the user must pick an option (Ctrl+C still interrupts the run, the
// same escape hatch the approval dialog leaves open).
//
// Like Claude Code's AskUserQuestion and Qoder's question card, the card always
// appends an Other row: picking it turns the card into a one-line text input so
// the user can answer something the offered options do not cover. The typed
// text comes back as a custom AskUserAnswer.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/ui"
	"github.com/getan/golder/internal/diagtrace"
	"github.com/getan/golder/internal/judge"
)

// choiceRequestMsg is sent from the tool goroutine to the UI when the model
// calls ask_user. The tool call blocks on reply until the user picks an option
// (or the run is cancelled, which closes the card with Index -1).
type choiceRequestMsg struct {
	req   agenttool.AskUserRequest
	reply chan agenttool.AskUserAnswer
}

// choiceOther is the value of the card's auto-appended Other row.
const choiceOther = "other"

// choiceState carries the waiting call's reply channel on the open dialog.
type choiceState struct {
	reply chan agenttool.AskUserAnswer
}

// askUser is the run's interactive choice channel, handed to ask_user through
// run.Gates. It puts the request to the UI goroutine and blocks until the user
// picks an option or the run is cancelled.
func (s *runSession) askUser(ctx context.Context, req agenttool.AskUserRequest) (agenttool.AskUserAnswer, error) {
	ch := s.approvalCh
	if ch == nil {
		return agenttool.AskUserAnswer{}, errors.New("no interactive UI is available")
	}
	reply := make(chan agenttool.AskUserAnswer, 1)
	select {
	case ch <- choiceRequestMsg{req: req, reply: reply}:
	case <-ctx.Done():
		return agenttool.AskUserAnswer{}, ctx.Err()
	}
	select {
	case ans := <-reply:
		if ans.Index < 0 && len(ans.Indexes) == 0 && !ans.Custom {
			return agenttool.AskUserAnswer{}, errors.New("the choice was not answered")
		}
		return ans, nil
	case <-ctx.Done():
		return agenttool.AskUserAnswer{}, ctx.Err()
	}
}

// openChoice arms the dialog for one ask_user call. The options become rows
// with 1-based digit shortcuts that select a row; Enter confirms it. An Other
// row is always appended for a typed answer the options do not cover.
func (m *Model) openChoice(req agenttool.AskUserRequest, reply chan agenttool.AskUserAnswer) {
	diagtrace.Event("approval", "open choice running=%t", m.running)
	m.menu.close()
	rows := make([]approvalRow, len(req.Options))
	labels := make([]string, len(req.Options))
	for i, opt := range req.Options {
		labels[i] = opt.Label
		label := opt.Label
		if opt.Description != "" {
			label += " — " + opt.Description
		}
		rows[i] = approvalRow{
			label: label,
			key:   strconv.Itoa(i + 1),
			value: strconv.Itoa(i),
		}
	}
	rows = append(rows, approvalRow{
		label: "Other — type a different answer",
		key:   "o",
		value: choiceOther,
	})
	detail := "Pick one option and press Enter to confirm."
	selected := 0
	if req.MultiSelect {
		detail = "Space or a number toggles · Enter submits."
	} else {
		// No option is pre-selected: Enter from a pre-existing composer draft
		// must not answer the question before the user has chosen anything.
		selected = -1
	}
	m.approval = approvalDialog{
		active:        true,
		kind:          "choice",
		title:         req.Question,
		detail:        []string{detail},
		rows:          rows,
		choice:        &choiceState{reply: reply},
		choiceLabels:  labels,
		choiceMulti:   req.MultiSelect,
		choiceChecked: make(map[int]bool),
		selected:      selected,
	}
}

// moveChoiceSelection moves the highlighted row by delta. -1 means no row is
// highlighted yet; the first Down selects the first row and Up selects the last.
func (m *Model) moveChoiceSelection(delta int) {
	d := &m.approval
	n := len(d.rows)
	if n == 0 {
		return
	}
	if d.selected < 0 || d.selected >= n {
		if delta > 0 {
			d.selected = 0
		} else {
			d.selected = n - 1
		}
		return
	}
	d.selected = (d.selected + delta + n) % n
}

// choiceRowIndexForKey maps a row's single-key shortcut to its index.
func choiceRowIndexForKey(rows []approvalRow, key string) int {
	if key == "" {
		return -1
	}
	for i, row := range rows {
		if strings.EqualFold(row.key, key) {
			return i
		}
	}
	return -1
}

// choiceCardKey handles keys while the option list (not the Other input) owns
// the choice card. Numbers select a row and Enter confirms it, so a stray Enter
// never submits the default option. Typing while the option list is focused
// switches into the Other answer instead of dropping the keystroke, matching
// Codex's request_user_input overlay.
func (m *Model) choiceCardKey(key, text string) bool {
	d := m.approval
	switch key {
	case "up":
		m.moveChoiceSelection(-1)
		return true
	case "down":
		m.moveChoiceSelection(1)
		return true
	case "enter":
		if d.choiceMulti {
			if d.selected == len(d.rows)-1 {
				m.answerChoice(d, choiceOther)
				return true
			}
			m.submitMultiChoice()
			return true
		}
		if d.selected < 0 || d.selected >= len(d.rows) {
			return true
		}
		m.answerApproval(d.rows[d.selected].value)
		return true
	case "space", " ":
		if d.choiceMulti && d.selected >= 0 && d.selected < len(d.choiceLabels) {
			m.toggleChoice(d.selected)
		}
		return true
	case "esc":
		// Mandatory choice: Esc does not dismiss it. Ctrl+C still reaches the
		// shell's interrupt path above.
		return true
	}
	if idx := choiceRowIndexForKey(d.rows, key); idx >= 0 {
		if d.rows[idx].value == choiceOther {
			m.answerChoice(d, choiceOther)
			return true
		}
		if d.choiceMulti {
			m.toggleChoiceIndex(d, d.rows[idx].value)
		} else {
			m.approval.selected = idx
		}
		return true
	}
	if text != "" {
		// Typing while options are focused starts the free-form answer; Enter is
		// still required to send it.
		m.answerChoice(d, choiceOther)
		m.approval.choiceDraft += text
	}
	return true
}

// answerChoice applies a chosen value: Other switches the open card to its
// text input, and any other value delivers the option it names and advances to
// the next queued dialog. A value that names no row releases the call
// unanswered.
func (m *Model) answerChoice(d approvalDialog, value string) {
	if value == choiceOther {
		// Keep the card up with an input line: the user is still answering this
		// question, just not with a listed option.
		d.choiceTyping = true
		d.selected = len(d.rows) - 1
		m.approval = d
		return
	}
	if d.choiceMulti {
		m.toggleChoiceIndex(d, value)
		return
	}
	m.approval = approvalDialog{}
	ans := agenttool.AskUserAnswer{Index: -1}
	if i, err := strconv.Atoi(value); err == nil && i >= 0 && i < len(d.rows) {
		label := d.rows[i].label
		if i < len(d.choiceLabels) {
			label = d.choiceLabels[i]
		}
		ans = agenttool.AskUserAnswer{Index: i, Label: label}
	}
	m.deliverChoice(d, ans)
}

// toggleChoiceIndex toggles the option a row value names and keeps the card
// open. The cursor is left where it is, so Space/arrow and number keys behave
// like a checkbox list.
func (m *Model) toggleChoiceIndex(d approvalDialog, value string) {
	i, err := strconv.Atoi(value)
	if err != nil || i < 0 || i >= len(d.choiceLabels) {
		return
	}
	if d.choiceChecked == nil {
		d.choiceChecked = make(map[int]bool)
	}
	d.choiceChecked[i] = !d.choiceChecked[i]
	m.approval = d
}

// toggleChoice toggles the highlighted option. Space calls this; Enter on an
// option is the submit gesture for the whole set.
func (m *Model) toggleChoice(i int) {
	d := m.approval
	if i < 0 || i >= len(d.choiceLabels) {
		return
	}
	if d.choiceChecked == nil {
		d.choiceChecked = make(map[int]bool)
	}
	d.choiceChecked[i] = !d.choiceChecked[i]
	m.approval = d
}

// submitMultiChoice sends every checked option in request order. An empty set
// does nothing: the card is mandatory, and the user must pick at least one.
func (m *Model) submitMultiChoice() {
	d := m.approval
	if !d.choiceMulti {
		return
	}
	var indexes []int
	var labels []string
	for i, label := range d.choiceLabels {
		if d.choiceChecked[i] {
			indexes = append(indexes, i)
			labels = append(labels, label)
		}
	}
	if len(indexes) == 0 {
		return
	}
	m.approval = approvalDialog{}
	m.deliverChoice(d, agenttool.AskUserAnswer{
		Index:   indexes[0],
		Indexes: indexes,
		Label:   strings.Join(labels, ", "),
	})
}

// deliverChoice sends the picked answer to the waiting tool call and opens the
// next queued dialog.
func (m *Model) deliverChoice(d approvalDialog, ans agenttool.AskUserAnswer) {
	if d.choice != nil {
		select {
		case d.choice.reply <- ans:
		default:
		}
	}
	m.openNextQueuedApproval()
}

// choiceTypingKey owns every key while the Other answer is being typed. Enter
// sends a non-empty answer, Esc returns to the option list, backspace deletes
// a rune, and anything else with text appends it. The caller has already let
// Ctrl+C through to the run's interrupt path.
func (m *Model) choiceTypingKey(key, text string) {
	d := &m.approval
	switch key {
	case "enter":
		m.submitChoiceDraft()
	case "esc":
		d.choiceTyping = false
	case "backspace":
		if r := []rune(d.choiceDraft); len(r) > 0 {
			d.choiceDraft = string(r[:len(r)-1])
		}
	default:
		if text != "" {
			d.choiceDraft += text
		}
	}
}

// handleApprovalPaste keeps pasted text in the active modal. Only the choice
// card's Other field accepts it; other dialogs must not leak it to the composer
// or interpret it as a shortcut. Pasting never submits an answer.
func (m Model) handleApprovalPaste(content string) (tea.Model, tea.Cmd) {
	if m.approval.kind == "choice" && m.approval.choiceTyping {
		m.approval.choiceDraft += content
		m.relayout()
	}
	return m, reassertKeyboardProtocol()
}

// choiceDraftPreview keeps the custom answer's preview on one terminal row
// without changing the text that will be sent to the waiting tool call.
func choiceDraftPreview(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		switch r {
		case '\n', '\r':
			return '↵'
		case '\t':
			return '⇥'
		default:
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}
	}, text)
}

// choiceDraftVisible returns the one-row draft clipped to the cells available
// after the "› " prompt. The renderer and the IME cursor anchor share this so
// the caret lands exactly at the end of the visible text.
func choiceDraftVisible(text string, width int) string {
	if width <= 0 {
		width = 80
	}
	return TruncateToWidth(choiceDraftPreview(text), max(0, width-2))
}

// choiceTypingCursorX returns the terminal column at the end of the Other
// draft. CJK runes are two cells wide, so this must go through ui.Width rather
// than counting runes.
func choiceTypingCursorX(text string, width int) int {
	if width <= 0 {
		width = 80
	}
	x := 2 + ui.Width(choiceDraftVisible(text, width))
	if x >= width {
		x = width - 1
	}
	if x < 0 {
		x = 0
	}
	return x
}

// submitChoiceDraft sends the typed Other answer when it is not blank and
// closes the card. A blank Enter keeps the input open, so the mandatory pick
// cannot be satisfied with nothing.
func (m *Model) submitChoiceDraft() {
	d := m.approval
	text := strings.TrimSpace(d.choiceDraft)
	if text == "" {
		return
	}
	m.approval = approvalDialog{}
	m.deliverChoice(d, agenttool.AskUserAnswer{Index: -1, Label: text, Custom: true})
}

// failClosedPrompt releases a queued interactive request whose run is gone.
// The waiting goroutine only needs its channel to unblock: a zero approval
// answer is "not answered", and Index -1 means the same for a choice.
func failClosedPrompt(msg tea.Msg) {
	switch msg := msg.(type) {
	case approvalRequestMsg:
		select {
		case msg.reply <- judge.ApprovalAnswer{}:
		default:
		}
	case choiceRequestMsg:
		select {
		case msg.reply <- agenttool.AskUserAnswer{Index: -1}:
		default:
		}
	case elicitRequestMsg:
		select {
		case msg.reply <- agentcore.ElicitationAnswer{Action: "cancel"}:
		default:
		}
	}
}
