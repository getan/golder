package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/cli/config"
	"github.com/getan/golder/internal/cli/prompts"
	"github.com/getan/golder/internal/cli/ui"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/session"
)

// TestModelQuitKeys verifies Ctrl+D quits idle immediately while Ctrl+C
// needs two presses within the arm window (a single idle press only arms).
func TestModelQuitKeys(t *testing.T) {
	m := NewModel(Options{})
	got, cmd := m.Update(keyPress("ctrl+d"))
	if cmd == nil {
		t.Fatal("ctrl+d: expected a quit command, got nil")
	}
	if msg := cmd(); msg != (tea.QuitMsg{}) {
		t.Errorf("ctrl+d: cmd produced %T, want tea.QuitMsg", msg)
	}
	if !got.(Model).quitting {
		t.Error("ctrl+d: model should be marked quitting")
	}

	m = NewModel(Options{})
	got, cmd = m.Update(keyPress("ctrl+c"))
	if cmd != nil {
		t.Errorf("first ctrl+c: expected nil cmd (arm only), got %v", cmd())
	}
	armed := got.(Model)
	if armed.quitting {
		t.Error("first ctrl+c: must not quit")
	}
	if armed.quitArmedAt.IsZero() {
		t.Error("first ctrl+c: should arm the quit")
	}
	_, cmd = armed.Update(keyPress("ctrl+c"))
	if cmd == nil {
		t.Fatal("second ctrl+c: expected a quit command, got nil")
	}
	if msg := cmd(); msg != (tea.QuitMsg{}) {
		t.Errorf("second ctrl+c: cmd produced %T, want tea.QuitMsg", msg)
	}
}

// TestModelCtrlCArmExpires verifies an expired arm does not quit: the next
// press re-arms instead.
func TestModelCtrlCArmExpires(t *testing.T) {
	m := NewModel(Options{})
	m.quitArmedAt = time.Now().Add(-time.Hour)
	got, cmd := m.Update(keyPress("ctrl+c"))
	if cmd != nil {
		t.Errorf("expired arm + ctrl+c: expected nil cmd, got %v", cmd())
	}
	if got.(Model).quitting {
		t.Error("expired arm + ctrl+c: must not quit")
	}
	if got.(Model).quitArmedAt.IsZero() {
		t.Error("expired arm + ctrl+c: should re-arm")
	}
}

// TestModelQuitArmClearedByOtherInput covers an armed quit that is interrupted
// by ordinary input. A split terminal report used to arrive as an Escape plus
// text: the Escape armed a quit and the text was typed, leaving the arm live
// for a later stray Escape to complete. Typing anything else must cancel the
// arm, so that later Escape only re-arms.
func TestModelQuitArmClearedByOtherInput(t *testing.T) {
	m := NewModel(Options{})
	esc := tea.KeyPressMsg{Code: tea.KeyEscape}
	a := tea.KeyPressMsg{Code: 'a', Text: "a"}
	armed, _ := m.Update(esc)
	if armed.(Model).quitArmedAt.IsZero() {
		t.Fatal("first Esc should arm the quit")
	}
	typed, _ := armed.Update(a)
	if !typed.(Model).quitArmedAt.IsZero() {
		t.Fatal("typing after the armed Esc should clear the quit arm")
	}
	again, cmd := typed.Update(esc)
	if cmd != nil || again.(Model).quitting {
		t.Fatal("an Esc after other input must only re-arm, not quit")
	}
	if again.(Model).quitArmedAt.IsZero() {
		t.Fatal("the later Esc should arm a fresh quit")
	}
}

// TestModelQuitArmIgnoresNonInputMessages pins the regression: background
// refreshes, resize and focus/blur/motion reports must not break a deliberate
// double press. Only person input (or a malformed report) disarms.
func TestModelQuitArmIgnoresNonInputMessages(t *testing.T) {
	esc := tea.KeyPressMsg{Code: tea.KeyEscape}
	for _, tc := range []struct {
		name string
		msg  tea.Msg
	}{
		{"focus", tea.FocusMsg{}},
		{"blur", tea.BlurMsg{}},
		{"mouse motion", tea.MouseMotionMsg{X: 1, Y: 1}},
		{"resize", tea.WindowSizeMsg{Width: 80, Height: 24}},
		{"background message", struct{ Kind string }{Kind: "git refresh"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModel(Options{})
			armed, _ := m.Update(esc)
			if armed.(Model).quitArmedAt.IsZero() {
				t.Fatal("first Esc should arm the quit")
			}
			kept, _ := armed.Update(tc.msg)
			if kept.(Model).quitArmedAt.IsZero() {
				t.Fatalf("%s should not clear the quit arm", tc.name)
			}
			_, cmd := kept.Update(esc)
			if cmd == nil {
				t.Fatalf("the second Esc after %s should quit", tc.name)
			}
			if _, ok := cmd().(tea.QuitMsg); !ok {
				t.Fatalf("the second Esc produced %T, want tea.QuitMsg", cmd())
			}
		})
	}
}

// A malformed report can be the beginning of a split frame; its tail must not
// complete a quit the person did not ask for.
func TestModelQuitArmClearedByMalformedReport(t *testing.T) {
	esc := tea.KeyPressMsg{Code: tea.KeyEscape}
	m := NewModel(Options{})
	armed, _ := m.Update(esc)
	cleared, _ := armed.Update(uv.UnknownEvent("input frame cancelled"))
	if !cleared.(Model).quitArmedAt.IsZero() {
		t.Fatal("a malformed report should clear the quit arm")
	}
	again, cmd := cleared.Update(esc)
	if cmd != nil || again.(Model).quitting {
		t.Fatal("an Esc after a malformed report must only re-arm, not quit")
	}
	if again.(Model).quitArmedAt.IsZero() {
		t.Fatal("the later Esc should arm a fresh quit")
	}
}

// TestModelQuitArmSurvivesBackgroundTick: ticks carry no person input, so
// they are the one class that must not break a deliberate double press.
func TestModelQuitArmSurvivesBackgroundTick(t *testing.T) {
	esc := tea.KeyPressMsg{Code: tea.KeyEscape}
	m := NewModel(Options{})
	armed, _ := m.Update(esc)
	ticked, _ := armed.Update(spinnerTickMsg(time.Now()))
	if ticked.(Model).quitArmedAt.IsZero() {
		t.Fatal("a background tick must not clear the quit arm")
	}
	_, cmd := ticked.Update(esc)
	if cmd == nil {
		t.Fatal("the second Esc after a tick should quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("the second Esc produced %T, want tea.QuitMsg", cmd())
	}
}

// TestModelQuitArmNeedsTheSameKey: an Esc followed by Ctrl+C is not a double
// press. The second key replaces the arm; only another Ctrl+C completes it.
func TestModelQuitArmNeedsTheSameKey(t *testing.T) {
	esc := tea.KeyPressMsg{Code: tea.KeyEscape}
	ctrlC := tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	m := NewModel(Options{})
	armed, _ := m.Update(esc)
	other, cmd := armed.Update(ctrlC)
	if cmd != nil || other.(Model).quitting {
		t.Fatal("Esc then Ctrl+C must not quit")
	}
	if other.(Model).quitArmedKey != "ctrl+c" {
		t.Fatalf("Ctrl+C should replace the Esc arm, got %q", other.(Model).quitArmedKey)
	}
	_, cmd = other.Update(ctrlC)
	if cmd == nil {
		t.Fatal("the second Ctrl+C should quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("the second Ctrl+C produced %T, want tea.QuitMsg", cmd())
	}
}

// TestModelCtrlCClearsDraft verifies the shell-like first stage: Ctrl+C with a
// non-empty composer discards the draft (and its paste/image placeholder
// bodies) without arming a quit or producing a command, and only the later
// presses follow the existing two-stage interrupt/quit path.
func TestModelCtrlCClearsDraft(t *testing.T) {
	var mm tea.Model = apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 60, Height: 10})
	for _, r := range "draft" {
		mm, _ = mm.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	drafted := mm.(Model)
	drafted.pastes = map[int]string{1: "pasted body"}
	drafted.images = map[int]string{1: "/tmp/pasted.png"}

	got, cmd := drafted.Update(keyPress("ctrl+c"))
	cleared := got.(Model)
	if v := cleared.input.Value(); v != "" {
		t.Fatalf("ctrl+c with a draft should clear the composer, got %q", v)
	}
	if cmd != nil {
		t.Errorf("clearing press should not produce a command, got %v", cmd())
	}
	if cleared.quitting {
		t.Error("clearing press must not quit")
	}
	if !cleared.quitArmedAt.IsZero() {
		t.Error("clearing press must not arm the quit")
	}
	if len(cleared.pastes) != 0 || len(cleared.images) != 0 {
		t.Errorf("clearing press should drop placeholder bodies, pastes=%v images=%v", cleared.pastes, cleared.images)
	}
	// The discard is acknowledged too: a silent clear is indistinguishable from
	// a keystroke that was never received.
	if joined := strings.Join(blockTexts(cleared.transcript), "\n"); !strings.Contains(joined, ui.DraftDiscardedNotice) {
		t.Errorf("clearing press should be acknowledged with %q, got %q", ui.DraftDiscardedNotice, joined)
	}

	// Post-clear presses run the normal idle path: first arms, second quits.
	got, cmd = cleared.Update(keyPress("ctrl+c"))
	armed := got.(Model)
	if cmd != nil {
		t.Errorf("post-clear ctrl+c: expected nil cmd (arm only), got %v", cmd())
	}
	if armed.quitArmedAt.IsZero() {
		t.Fatal("post-clear ctrl+c should arm the quit")
	}
	_, cmd = armed.Update(keyPress("ctrl+c"))
	if cmd == nil {
		t.Fatal("second post-clear ctrl+c: expected a quit command, got nil")
	}
	if msg := cmd(); msg != (tea.QuitMsg{}) {
		t.Errorf("second post-clear ctrl+c: cmd produced %T, want tea.QuitMsg", msg)
	}
}

// TestModelCtrlCWhileRunningClearsDraftFirst pins the precedence mid-run: a
// non-empty composer absorbs the first press exactly as it does when idle, and
// the run is untouched. A draft is not a request to stop the run — since ↑/↓
// browse the history mid-run, the box mid-run holds recalled entries as often as
// steering text, and a recall must not cost you the turn. The press is
// acknowledged with the running wording, which names the key that does interrupt;
// an empty box and a second press still interrupt (the latter covered by
// TestModelInterruptIsIdempotent).
func TestModelCtrlCWhileRunningClearsDraftFirst(t *testing.T) {
	m := NewModel(Options{})
	interrupted := false
	m.interruptFn = func() { interrupted = true }
	m.running = true
	m.input.SetValue("stray")
	got, cmd := m.Update(keyPress("ctrl+c"))
	m = got.(Model)
	if interrupted {
		t.Error("ctrl+c with a draft must not interrupt the run")
	}
	if v := m.input.Value(); v != "" {
		t.Errorf("ctrl+c with a draft should clear the composer, got %q", v)
	}
	if cmd != nil {
		t.Errorf("the discard press should produce no command, got %v", cmd())
	}
	if joined := strings.Join(blockTexts(m.transcript), "\n"); !strings.Contains(joined, ui.DraftDiscardedRunningNotice) {
		t.Errorf("mid-run discard should be acknowledged with %q, got %q", ui.DraftDiscardedRunningNotice, joined)
	}

	// The empty box is what the run answers to.
	m = apply(t, m, keyPress("ctrl+c"))
	if !interrupted {
		t.Error("a second press with an empty box must interrupt the run")
	}
}

// TestModelViewShell verifies the empty shell renders on the alt-screen and,
// once a size is known, occupies the full terminal height (empty transcript rows
// + status bar + input line), with the real status bar (#386) painting its
// fields.
func TestModelViewShell(t *testing.T) {
	clearSSHEnv(t)
	m := NewModel(Options{Model: "test-model"})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 60, Height: 10})
	view := next.View()
	if !view.AltScreen {
		t.Error("View should request the alt-screen")
	}
	if got := strings.Count(view.Content, "\n"); got != 9 {
		t.Errorf("newline count = %d, want 9 (10 rows)", got)
	}
	if !strings.Contains(view.Content, "test-model") {
		t.Errorf("status bar model field missing from view: %q", view.Content)
	}
}

// TestModelNewlineKeys verifies that Shift+Enter inserts a line break at the
// cursor and preserves the already-typed text, rather than submitting. Plain
// Enter still submits, so it does not leave a newline in the buffer. Shift+Enter
// is the primary newline key (reported distinctly by terminals speaking the
// Kitty disambiguate protocol, which Bubble Tea enables by default); Ctrl+J and
// Alt+Enter are fallbacks for terminals that collapse Shift+Enter to a bare CR.
func TestModelNewlineKeys(t *testing.T) {
	var mm tea.Model = NewModel(Options{})
	mm, _ = mm.Update(tea.WindowSizeMsg{Width: 60, Height: 10})
	for _, r := range "abc" {
		mm, _ = mm.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	mm, _ = mm.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	for _, r := range "def" {
		mm, _ = mm.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	if got := mm.(Model).input.Value(); got != "abc\ndef" {
		t.Errorf("input = %q, want %q", got, "abc\ndef")
	}
}

// TestModelSelectionCopy drives a mouse selection over a transcript line and
// asserts Ctrl+C copies the selected text (over OSC52) and clears the selection.
func TestModelSelectionCopy(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m.transcript.addUser("hello world")

	// Locate the rendered screen cell where the text begins so the test does not
	// hard-code the transcript's bottom-stick row.
	content, _ := m.renderContent()
	rows := strings.Split(content, "\n")
	y, x := -1, -1
	for i, r := range rows {
		plain := stripANSI(r)
		if idx := strings.Index(plain, "hello world"); idx >= 0 {
			y = i
			x = ui.Width(plain[:idx])
			break
		}
	}
	if y < 0 {
		t.Fatal("rendered screen did not contain the transcript text")
	}

	// Select exactly "hello world" (11 display cells) on that row.
	m.sel = selection{active: true, anchor: point{x, y}, cursor: point{x + 11, y}}
	next, cmd := m.Update(keyPress("ctrl+c"))
	if cmd == nil {
		t.Fatal("ctrl+c with a selection should emit a clipboard command")
	}
	if got := fmt.Sprintf("%s", cmd()); got != "hello world" {
		t.Errorf("copied %q, want %q", got, "hello world")
	}
	if !next.(Model).sel.empty() {
		t.Error("selection should be cleared after Ctrl+C copies it")
	}
	// The copy is acknowledged in the transcript: the branch used to be silent,
	// which read as "Ctrl+C did nothing" when the terminal did not surface the
	// OSC52 clipboard write.
	if joined := strings.Join(blockTexts(next.(Model).transcript), "\n"); !strings.Contains(joined, ui.SelectionCopiedNotice) {
		t.Errorf("copy press should be acknowledged with %q, got %q", ui.SelectionCopiedNotice, joined)
	}
}

// TestModelCtrlCFallsBackToQuit verifies Ctrl+C with no selection keeps its
// interrupt/quit role (idle → quit).
func TestModelCtrlCFallsBackToQuit(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	next, cmd := m.Update(keyPress("ctrl+c"))
	if cmd != nil {
		t.Fatal("first ctrl+c without a selection should only arm, not quit")
	}
	next, cmd = next.Update(keyPress("ctrl+c"))
	if cmd == nil || cmd() != (tea.QuitMsg{}) {
		t.Fatal("second ctrl+c without a selection should quit when idle")
	}
	if !next.(Model).quitting {
		t.Error("model should be marked quitting")
	}
}

// TestModelImagePasteInsertsPlaceholder verifies a clipboard image (already saved
// to a temp file) is stashed and shown in the composer as a compact "[Image #N]"
// placeholder, and that expandImages swaps it for an "@image:<path>" reference at
// submit so BuildUserContent attaches it as multimodal content.
func TestModelImagePasteInsertsPlaceholder(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	next, _ := m.Update(clipboardImageMsg{path: "/tmp/golder-clip-1.png", ok: true})
	m = next.(Model)

	if got, want := m.input.Value(), "[Image #1]"; got != want {
		t.Errorf("composer showed %q, want placeholder %q", got, want)
	}
	if got := m.expandImages(m.input.Value()); got != "@image:/tmp/golder-clip-1.png" {
		t.Errorf("expandImages = %q, want the @image reference", got)
	}
}

// TestModelImagePasteFallsBackToText verifies an empty clipboard image reply
// (ok=false) falls back to an OSC52 text read rather than inserting anything.
func TestModelImagePasteFallsBackToText(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	next, cmd := m.Update(clipboardImageMsg{ok: false})
	if cmd == nil {
		t.Fatal("no image on the clipboard should fall back to a text read command")
	}
	if got := next.(Model).input.Value(); got != "" {
		t.Errorf("composer should stay empty on fallback, got %q", got)
	}
}

// TestModelExpandImagesUnknownID verifies an unknown image id is left untouched.
func TestModelExpandImagesUnknownID(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m = apply(t, m, clipboardImageMsg{path: "/tmp/a.png", ok: true})

	got := m.expandImages("see [Image #1] and [Image #7]")
	want := "see @image:/tmp/a.png and [Image #7]"
	if got != want {
		t.Errorf("expandImages = %q, want %q", got, want)
	}
}

// TestModelExpandImagesSeparatesAdjacentText: the @image:<path> form ends at
// whitespace, so a placeholder followed directly by text or another image gets
// a separating space; otherwise the path would swallow the text and the image
// would fail to load at submit.
func TestModelExpandImagesSeparatesAdjacentText(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m = apply(t, m, clipboardImageMsg{path: "/tmp/a.png", ok: true})
	m = apply(t, m, clipboardImageMsg{path: "/tmp/b.png", ok: true})

	cases := []struct{ in, want string }{
		{"[Image #1]和文字", "@image:/tmp/a.png 和文字"},
		{"[Image #1][Image #2]", "@image:/tmp/a.png @image:/tmp/b.png"},
		{"[Image #1]\n下一行", "@image:/tmp/a.png\n下一行"},
		{"看[Image #1]", "看@image:/tmp/a.png"},
	}
	for _, tc := range cases {
		if got := m.expandImages(tc.in); got != tc.want {
			t.Errorf("expandImages(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestModelImagePasteWithAdjacentTextAttachesImage is the end-to-end path: a
// pasted image whose placeholder is followed directly by text must submit a
// prompt that parses back into image content.
func TestModelImagePasteWithAdjacentTextAttachesImage(t *testing.T) {
	dir := t.TempDir()
	png := filepath.Join(dir, "golder-clip-1.png")
	if err := os.WriteFile(png, []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, 0o600); err != nil {
		t.Fatal(err)
	}
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 60, Height: 16})
	m = apply(t, m, clipboardImageMsg{path: png, ok: true})
	m.input.SetValue("[Image #1]和文字")

	var got string
	m.startRunFn = func(prompt string, _ *agentcore.SkillInvocation) (chan tea.Msg, tea.Cmd) {
		got = prompt
		return make(chan tea.Msg, 1), tea.Cmd(nil)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if want := "@image:" + png + " 和文字"; got != want {
		t.Fatalf("submitted prompt = %q, want %q", got, want)
	}
	content, err := ui.BuildUserContent(got)
	if err != nil {
		t.Fatalf("BuildUserContent: %v", err)
	}
	if len(content) == 0 {
		t.Fatal("empty content")
	}
	if _, ok := content[0].(agentcore.ImageContent); !ok {
		t.Fatalf("content[0] = %T, want ImageContent (content=%#v)", content[0], content)
	}
}

// keyPress builds a KeyPressMsg matching String()==s for the simple keys used
// in these tests (ctrl+<letter>).
func keyPress(s string) tea.KeyPressMsg {
	switch s {
	case "ctrl+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	case "ctrl+d":
		return tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl}
	case "ctrl+e":
		return tea.KeyPressMsg{Code: 'e', Mod: tea.ModCtrl}
	case "ctrl+y":
		return tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl}
	case "super+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModSuper}
	case "super+v":
		return tea.KeyPressMsg{Code: 'v', Mod: tea.ModSuper}
	default:
		return tea.KeyPressMsg{}
	}
}

// TestModelPasteSingleLineInsertsVerbatim verifies a single-line bracketed paste
// is inserted into the editor as-is (no placeholder collapsing).
func TestModelPasteSingleLineInsertsVerbatim(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m = apply(t, m, tea.PasteMsg{Content: "hello world"})
	if got := m.input.Value(); got != "hello world" {
		t.Errorf("input after paste = %q, want %q", got, "hello world")
	}
}

// TestModelEnterKeepsTranscriptPosition pins the single-responsibility split:
// Enter submits and nothing else — even with an empty composer it must not move
// the reader's scroll position (Ctrl+E is the jump key).
func TestModelEnterKeepsTranscriptPosition(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 10})
	for i := 0; i < 40; i++ {
		m.transcript.addUser(fmt.Sprintf("line %d", i))
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyPgUp})
	if m.transcript.vp.AtBottom() {
		t.Fatal("precondition: PgUp should move the transcript off the bottom")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.transcript.vp.AtBottom() {
		t.Fatal("Enter must keep its submit-only meaning and not jump the transcript")
	}
}

// TestModelCtrlEJumpsTranscript pins the jump key's contract: it works with or
// without a draft while the reader is scrolled up (a half-typed prompt is never
// lost to the jump), and at the bottom it delegates to the editor's line-end
// binding instead of being swallowed.
func TestModelCtrlEJumpsTranscript(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 10})
	for i := 0; i < 40; i++ {
		m.transcript.addUser(fmt.Sprintf("line %d", i))
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyPgUp})
	if m.transcript.vp.AtBottom() {
		t.Fatal("precondition: PgUp should move the transcript off the bottom")
	}
	m = apply(t, m, keyPress("ctrl+e"))
	if !m.transcript.vp.AtBottom() {
		t.Fatal("Ctrl+E with an empty composer should jump the transcript to the bottom")
	}

	// A draft does not block the jump: scrolled up mid-typing is exactly when the
	// key is needed, and the buffer must survive it untouched.
	m = apply(t, m, tea.PasteMsg{Content: "draft"})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyPgUp})
	if m.transcript.vp.AtBottom() {
		t.Fatal("precondition: PgUp should move the transcript off the bottom")
	}
	m = apply(t, m, keyPress("ctrl+e"))
	if !m.transcript.vp.AtBottom() {
		t.Fatal("Ctrl+E with a draft should still jump the transcript to the bottom")
	}
	if got := m.input.Value(); got != "draft" {
		t.Fatalf("the draft must survive the jump, got %q", got)
	}

	// At the bottom the key is not consumed: it reaches the editor and keeps its
	// readline meaning (move the caret to the end of the line).
	m.input.SetValue("hello\nworld")
	m.input.ta.CursorUp()
	m.input.ta.SetCursorColumn(0)
	if got := m.input.ta.Column(); got != 0 {
		t.Fatalf("precondition: caret column = %d, want 0", got)
	}
	m = apply(t, m, keyPress("ctrl+e"))
	if got := m.input.ta.Column(); got != 5 {
		t.Fatalf("at the bottom Ctrl+E should move to the line end (column 5), got %d", got)
	}
}

// TestModelPasteMultilineCollapses verifies a multi-line paste is collapsed to a
// compact "[Pasted text #N · M lines · size]" placeholder in the composer
// (Claude Code style) while the full body is stashed and expanded back at
// submit.
func TestModelPasteMultilineCollapses(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m = apply(t, m, tea.PasteMsg{Content: "line1\nline2\nline3"})

	if got, want := m.input.Value(), "[Pasted text #1 · 3 lines · 17 B]"; got != want {
		t.Errorf("composer showed %q, want placeholder %q", got, want)
	}
	if got := m.expandPastes(m.input.Value()); got != "line1\nline2\nline3" {
		t.Errorf("expandPastes = %q, want the original body", got)
	}
}

// TestModelExpandPastesMultiple verifies several collapsed pastes each expand
// back to their own body, and an unknown id is left untouched.
func TestModelExpandPastesMultiple(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m = apply(t, m, tea.PasteMsg{Content: "aaa\nbbb"})
	m = apply(t, m, tea.PasteMsg{Content: "ccc\nddd"})

	got := m.expandPastes("x [Pasted text #1 · 7 B] y [Pasted text #2 · 7 B] [Pasted text #9 · 99 B]")
	want := "x aaa\nbbb y ccc\nddd [Pasted text #9 · 99 B]"
	if got != want {
		t.Errorf("expandPastes = %q, want %q", got, want)
	}
}

// TestModelClipboardReadInsertsIntoInput verifies an OSC52 clipboard read reply
// (tea.ClipboardMsg, the response to Ctrl+V) is inserted into the editor.
func TestModelClipboardReadInsertsIntoInput(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m = apply(t, m, tea.ClipboardMsg{Content: "pasted"})
	if got := m.input.Value(); got != "pasted" {
		t.Errorf("input after clipboard read = %q, want %q", got, "pasted")
	}
}

// TestModelCopyToClipboard verifies Ctrl+Y emits an OSC52 SetClipboard command
// carrying the current buffer, and is a no-op on an empty buffer.
func TestModelCopyToClipboard(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})

	// Empty buffer: no command.
	if _, cmd := m.Update(keyPress("ctrl+y")); cmd != nil {
		t.Errorf("ctrl+y on empty buffer should be a no-op, got a command")
	}

	m = apply(t, m, tea.PasteMsg{Content: "copy me"})
	_, cmd := m.Update(keyPress("ctrl+y"))
	if cmd == nil {
		t.Fatal("ctrl+y with content should emit a clipboard command")
	}
	// SetClipboard yields an unexported string-underlying message; format it to
	// read its payload without depending on the tea-internal type.
	if got := fmt.Sprintf("%s", cmd()); got != "copy me" {
		t.Errorf("clipboard command carried %q, want %q", got, "copy me")
	}
}

// TestModelSuperCCopiesSelection verifies Cmd+C (super+c) copies the mouse
// selection just like Ctrl+C, but with an empty buffer and no selection it is a
// no-op rather than quitting — Cmd+C is "copy" on macOS, never interrupt/quit.
func TestModelSuperCCopiesSelection(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})

	// No selection, empty buffer: no-op, and never a quit command.
	if next, cmd := m.Update(keyPress("super+c")); cmd != nil {
		t.Errorf("super+c with nothing to copy should be a no-op, got a command")
	} else if next.(Model).quitting {
		t.Error("super+c must never quit")
	}

	// No selection, non-empty buffer: copies the whole buffer.
	m = apply(t, m, tea.PasteMsg{Content: "buffer text"})
	if _, cmd := m.Update(keyPress("super+c")); cmd == nil {
		t.Fatal("super+c with buffer content should emit a clipboard command")
	} else if got := fmt.Sprintf("%s", cmd()); got != "buffer text" {
		t.Errorf("super+c copied %q, want %q", got, "buffer text")
	}
}

// TestModelSuperVPastes verifies Cmd+V (super+v) requests the clipboard over
// OSC52 when idle, like Ctrl+V.
func TestModelSuperVPastes(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	if _, cmd := m.Update(keyPress("super+v")); cmd == nil {
		t.Fatal("super+v should emit a clipboard read command when idle")
	}
}

// TestModelSubagentPanelLifecycle drives the sub-agent status panel through a
// task tool's lifecycle on the running model: a toolStartMsg(name=="task") opens
// a row, subagentProgressMsg refreshes it and it appears in the rendered View
// above the input, and the task's toolEndMsg retires it (empty panel → no rows).
func TestModelSubagentPanelLifecycle(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.running = true // the panel only renders while a run is in flight
	m.spinner.begin(time.Now(), "")

	m = apply(t, m, toolStartMsg{id: "task-1", name: "task", input: map[string]any{"description": "build parser"}})
	if got := m.subagents.active(); got != 1 {
		t.Fatalf("active after task start = %d, want 1", got)
	}

	m = apply(t, m, subagentProgressMsg{id: "task-1", desc: "build parser", activity: "Editing", tokens: 64})
	if row := m.subagents.byID["task-1"]; row == nil || row.activity != "Editing" {
		t.Fatalf("row after progress = %+v, want activity=Editing", row)
	}
	// The panel line is identified by its ⏺ glyph (distinct from the tool card,
	// which also mentions the description) plus the live activity.
	if view := m.View().Content; !strings.Contains(view, "⏺") || !strings.Contains(view, "Editing") {
		t.Errorf("view missing panel line: %q", view)
	}

	// A non-task tool must not open a panel row.
	m = apply(t, m, toolStartMsg{id: "read-1", name: "read_file", input: map[string]any{"path": "/x"}})
	if got := m.subagents.active(); got != 1 {
		t.Errorf("active after non-task start = %d, want 1", got)
	}

	m = apply(t, m, toolEndMsg{id: "task-1", ok: true, result: "done"})
	if got := m.subagents.active(); got != 0 {
		t.Errorf("active after task end = %d, want 0", got)
	}
	if view := m.View().Content; strings.Contains(view, "⏺") {
		t.Errorf("view still shows retired panel line: %q", view)
	}
}

// TestModelCompactionIndicator verifies compactionStartMsg pins the spinner to
// "Compacting conversation…" while summarization runs, and compactionMsg clears
// the label and records an announcement carrying the figures the loop reported.
//
// The announcement is a NOTICE, not a system aside: it is the harness rewriting
// the conversation the model reasons over, and it used to be the muted gray
// "(context compacted)" line — the one shape of that event a user could scroll
// past without noticing.
func TestModelCompactionIndicator(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.running = true
	m.spinner.begin(time.Now(), "")

	m = apply(t, m, compactionStartMsg{})
	if view := stripANSI(m.spinner.view(120)); !strings.Contains(view, "Compacting conversation…") {
		t.Errorf("spinner view %q should show the compaction label", view)
	}

	m = apply(t, m, compactionMsg{reason: "threshold", tokensBefore: 160_000, tokensAfter: 24_000, summarized: 12, kept: 8})
	if m.spinner.pinned != "" {
		t.Errorf("compactionMsg should unpin the spinner, got %q", m.spinner.pinned)
	}
	joined := strings.Join(blockTexts(m.transcript), "\n")
	for _, want := range []string{"⚠ ", "auto-compacted", "160,000", "24,000", "12 summarized", "8 kept"} {
		if !strings.Contains(joined, want) {
			t.Errorf("compaction announcement missing %q, got:\n%s", want, joined)
		}
	}

	// A failed compaction must read as a failure, not as "(context compacted)".
	m = apply(t, m, compactionStartMsg{})
	m = apply(t, m, compactionMsg{err: "summarizer down"})
	joined = strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, "compaction failed: summarizer down") {
		t.Errorf("transcript should report the failure, got:\n%s", joined)
	}
	if !strings.Contains(joined, "✗ ") {
		t.Errorf("a failed compaction should carry the failure marker, got:\n%s", joined)
	}
	// And it must render in the error color, like a denied gate verdict: the one
	// thing this line may never do is look like the success above it.
	block := m.transcript.blocks[len(m.transcript.blocks)-1]
	if !block.noticeFailure {
		t.Error("the failure notice must be flagged as a failure so it renders red")
	}
}

// TestModelSubagentPanelHeightReservation verifies the panel's rows are reserved
// out of the transcript height so the total shell height is unchanged whether or
// not sub-agents are active.
func TestModelSubagentPanelHeightReservation(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m.relayout()
	base := m.transcript.viewportHeight()

	m = apply(t, m, toolStartMsg{id: "t1", name: "task", input: map[string]any{"description": "a"}})
	m = apply(t, m, toolStartMsg{id: "t2", name: "task", input: map[string]any{"description": "b"}})
	if got := m.transcript.viewportHeight(); got != base-2 {
		t.Errorf("transcript height with 2 panel rows = %d, want %d (base %d - 2)", got, base-2, base)
	}
	// Every rendered frame stays exactly Height rows tall regardless of the panel.
	if got := strings.Count(m.View().Content, "\n"); got != 19 {
		t.Errorf("newline count = %d, want 19 (20 rows)", got)
	}
}

// TestModelSubagentPanelNavigation verifies that while a run streams and the
// composer is empty, ↓/↑ move the panel cursor, Enter expands the selected row's
// accumulated output inline (fed by tool-update deltas), and Esc collapses/clears
// the selection rather than interrupting the run.
func TestModelSubagentPanelNavigation(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, toolStartMsg{id: "a", name: "task", input: map[string]any{"description": "task A"}})
	m = apply(t, m, toolStartMsg{id: "b", name: "task", input: map[string]any{"description": "task B"}})
	// A sub-agent's forwarded text arrives as an incremental tool-update delta.
	m = apply(t, m, toolUpdateMsg{id: "b", partial: "output of B"})

	// ↓ selects the top row, a second ↓ moves to row b.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if !m.subagents.hasSelection() || m.subagents.selected != 0 {
		t.Fatalf("after down: selected=%d hasSel=%v, want 0/true", m.subagents.selected, m.subagents.hasSelection())
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})

	// Enter expands the selected row; its accumulated output shows in the render.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := m.subagents.expandedID(); got != "b" {
		t.Fatalf("expandedID after enter = %q, want b", got)
	}
	if !strings.Contains(renderContentStr(m), "output of B") {
		t.Errorf("expanded render missing sub-agent output:\n%s", renderContentStr(m))
	}

	// Esc collapses/clears the selection and does NOT quit (no quit command).
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	if m.subagents.hasSelection() {
		t.Error("esc should clear the panel selection")
	}
	if cmd != nil {
		if _, isQuit := cmd().(tea.QuitMsg); isQuit {
			t.Error("esc with an active selection should not quit the program")
		}
	}
}

// TestModelSubagentEscReturnsToInput verifies the one-key escape ("escape hatch:
// one key back to the input box"): the composer stays focused while a sub-agent
// run streams (mid-run typing is allowed), arrowing into the panel selects a row
// without stealing focus, and a single Esc clears the selection — so returning
// to the composer never requires more than one press and never interrupts the
// run.
func TestModelSubagentEscReturnsToInput(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, toolStartMsg{id: "a", name: "task", input: map[string]any{"description": "task A"}})

	// Arrow into the panel: a selection is active while the composer keeps focus.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if !m.subagents.hasSelection() {
		t.Fatal("down should select a sub-agent row")
	}
	if !m.input.Focused() {
		t.Fatal("the composer stays focused while a sub-agent run streams (mid-run typing)")
	}

	// One Esc escapes: selection cleared, composer still focused, in a single
	// press, without interrupting the run.
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	if m.subagents.hasSelection() {
		t.Error("one Esc should clear the panel selection")
	}
	if !m.input.Focused() {
		t.Error("one Esc should re-focus the input box (return to the composer)")
	}
	if !m.running {
		t.Error("escaping the panel selection must not interrupt the run")
	}
}

// TestModelPromptHistoryNavigation verifies shell-like prompt history: after
// submitting two prompts, ↑ from an empty composer recalls the most recent, a
// second ↑ walks further back, ↓ walks forward again, and a final ↓ restores the
// (empty) live draft. With no run starter wired, submit records history and
// leaves the composer idle/focused, so the arrow keys route to historyPrev /
// historyNext.
func TestModelPromptHistoryNavigation(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 12})

	submit := func(s string) {
		for _, r := range s {
			m = apply(t, m, runeKey(r))
		}
		m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	submit("first prompt")
	submit("second prompt")

	if m.input.Value() != "" {
		t.Fatalf("composer should be empty after submit, got %q", m.input.Value())
	}

	// ↑ recalls the newest entry, a second ↑ the older one.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if got := m.input.Value(); got != "second prompt" {
		t.Errorf("first ↑ recalled %q, want %q", got, "second prompt")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if got := m.input.Value(); got != "first prompt" {
		t.Errorf("second ↑ recalled %q, want %q", got, "first prompt")
	}

	// ↓ walks forward to the newer entry, then past it to restore the live draft.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if got := m.input.Value(); got != "second prompt" {
		t.Errorf("↓ walked to %q, want %q", got, "second prompt")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if got := m.input.Value(); got != "" {
		t.Errorf("↓ past newest should restore the empty draft, got %q", got)
	}
}

// TestModelPromptHistoryDedupsAndStashesDraft verifies two shell-like behaviors:
// a consecutive-duplicate submit is not stored twice, and an in-progress draft is
// stashed when browsing begins so ↓ past the newest entry brings it back.
func TestModelPromptHistoryDedupsAndStashesDraft(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 12})

	submit := func(s string) {
		for _, r := range s {
			m = apply(t, m, runeKey(r))
		}
		m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	submit("same")
	submit("same") // consecutive duplicate — must not be stored twice
	if len(m.history) != 1 {
		t.Fatalf("history = %v, want a single deduped entry", m.history)
	}

	// Type a fresh draft, then browse: ↑ stashes the draft and recalls history,
	// ↓ past the newest entry restores the stashed draft verbatim.
	for _, r := range "draft" {
		m = apply(t, m, runeKey(r))
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if got := m.input.Value(); got != "same" {
		t.Errorf("↑ recalled %q, want %q", got, "same")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if got := m.input.Value(); got != "draft" {
		t.Errorf("↓ should restore the stashed draft %q, got %q", "draft", got)
	}
}

// TestHistoryRecallKeepsPopupClosed guards the history-browsing fix: recalling
// a "/command" entry must not reopen the slash autocomplete. The popup, once
// open, captures the next ↑/↓ for candidate navigation, so the user could not
// keep scrolling history until they pressed Esc. Tab stays the deliberate
// completion gesture.
func TestHistoryRecallKeepsPopupClosed(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 12})
	m.history = []string{"older prompt", "/model", "newest prompt"}
	m.histIdx = len(m.history)

	up := tea.KeyPressMsg{Code: tea.KeyUp}
	m = apply(t, m, up)
	if got := m.input.Value(); got != "newest prompt" {
		t.Fatalf("first ↑ recalled %q", got)
	}
	m = apply(t, m, up)
	if got := m.input.Value(); got != "/model" {
		t.Fatalf("second ↑ recalled %q, want /model", got)
	}
	if m.menu.active {
		t.Fatal("recalling /model must not open the slash popup")
	}

	// Tab is the explicit completion gesture while the popup stays closed.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.input.Value(); got != "/model " {
		t.Fatalf("Tab after recall = %q, want the completed command", got)
	}
	if m.menu.active {
		t.Error("the popup must close again once the command is completed")
	}

	// With no popup in the way, ↑ keeps walking the history.
	m = apply(t, m, up)
	if got := m.input.Value(); got != "older prompt" {
		t.Fatalf("third ↑ = %q, want the oldest entry (↑ must keep scrolling)", got)
	}
}

// TestResumeSessionGuards verifies /resume refuses while a run is in flight
// and reports cleanly with no active session.
func TestResumeSessionGuards(t *testing.T) {
	running := NewModel(Options{})
	running.running = true
	got, _ := running.runSlash("/resume abc")
	joined := strings.Join(blockTexts(got.(Model).transcript), "\n")
	if !strings.Contains(joined, "Interrupt the current run") {
		t.Errorf("running /resume should refuse, got %q", joined)
	}

	m := NewModel(Options{})
	got, _ = m.runSlash("/resume abc")
	joined = strings.Join(blockTexts(got.(Model).transcript), "\n")
	if !strings.Contains(joined, "No active session") {
		t.Errorf("session-less /resume should report, got %q", joined)
	}
}

// TestModelPickerSelectSwitches drives the bare-/model picker end to end:
// cached catalog opens the picker synchronously, arrows move, and Enter moves
// to the reasoning-level stage (the codex-style second step) instead of
// switching immediately.
func TestModelPickerSelectSwitches(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	m := NewModel(Options{})
	m.session = &runSession{}
	m.live.FetchedModels = []string{"m-a", "m-b"}
	m.live.Model = "m-a"
	m.live.ProviderName = "openai"

	got, cmd := m.runSlash("/model")
	if cmd != nil {
		t.Fatalf("cached picker: expected nil cmd, got %T", cmd)
	}
	gm := got.(Model)
	if !gm.menu.picking() {
		t.Fatal("bare /model should open the picker")
	}
	for i, it := range gm.menu.pick {
		if it.Value == "m-b" {
			gm.menu.selected = i
			break
		}
	}
	got2, _ := gm.submitSlashSelected()
	gm2 := got2.(Model)
	if !gm2.menu.picking() || gm2.menu.pickKind != "model-level" {
		t.Fatalf("stage 1 confirm should open the level picker, picking=%v kind=%q", gm2.menu.picking(), gm2.menu.pickKind)
	}
	if gm2.menu.pickModel != "m-b" {
		t.Errorf("pending model = %q, want m-b", gm2.menu.pickModel)
	}
	if gm2.live.Model != "m-a" {
		t.Errorf("stage 1 must not switch before the level confirm, live.Model = %q", gm2.live.Model)
	}
}

// TestModelPickerTwoStageConfirm drives both stages: choosing a model opens
// the levels (with the current one marked), confirming a level switches the
// model and applies the level in one step, and Esc on stage 2 returns to the
// model picker before a second Esc cancels.
func TestModelPickerTwoStageConfirm(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	m := NewModel(Options{})
	m.session = &runSession{}
	m.live.FetchedModels = []string{"m-a", "m-b"}
	m.live.Model = "m-a"
	m.live.ProviderName = "openai"
	m.live.ThinkingLevel = agentcore.ThinkingHigh

	got, _ := m.runSlash("/model")
	gm := got.(Model)
	for i, it := range gm.menu.pick {
		if it.Value == "m-b" {
			gm.menu.selected = i
			break
		}
	}
	got2, _ := gm.submitSlashSelected()
	gm2 := got2.(Model)
	if gm2.menu.pickMark != "high" {
		t.Errorf("level picker mark = %q, want the current level high", gm2.menu.pickMark)
	}

	// Esc on stage 2 goes back to the model picker and changes no live state.
	back, _ := gm2.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	gmBack := back.(Model)
	if !gmBack.menu.picking() || gmBack.menu.pickKind != "model" {
		t.Fatalf("Esc should return to the model picker: picking=%v kind=%q", gmBack.menu.picking(), gmBack.menu.pickKind)
	}
	if gmBack.live.Model != "m-a" || gmBack.live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Errorf("back changed state: model=%q level=%q", gmBack.live.Model, gmBack.live.ThinkingLevel)
	}
	// A second Esc closes the menu entirely.
	closed, _ := gmBack.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if closed.(Model).menu.picking() {
		t.Error("second Esc should close the menu")
	}

	// Confirm the highlighted level (the fallback ladder starts at low ...).
	gm2.menu.moveDown()
	gm2.menu.moveDown() // high
	got3, cmd := gm2.submitSlashSelected()
	gm3 := got3.(Model)
	if cmd != nil {
		t.Fatalf("stage 2 confirm returned cmd %T, want nil", cmd)
	}
	if gm3.live.Model != "m-b" {
		t.Errorf("live.Model = %q, want m-b", gm3.live.Model)
	}
	if gm3.live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Errorf("live.ThinkingLevel = %q, want high", gm3.live.ThinkingLevel)
	}
	if gm3.menu.picking() {
		t.Error("picker should close after the level confirm")
	}
}

// TestModelPickerDKeySavesDefault: `d` on a model opens the default-level
// stage; Enter there persists model + level without switching this session.
func TestModelPickerDKeySavesDefault(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	m := NewModel(Options{})
	m.session = &runSession{}
	m.live.FetchedModels = []string{"m-a", "m-b"}
	m.live.Model = "m-a"
	m.live.ProviderName = "openai"
	m.live.ThinkingLevel = agentcore.ThinkingHigh

	got, _ := m.runSlash("/model")
	gm := got.(Model)
	if view := gm.menu.view(80); !strings.Contains(view, "d set default") {
		t.Errorf("model picker missing the d-key hint:\n%s", view)
	}
	for i, it := range gm.menu.pick {
		if it.Value == "m-b" {
			gm.menu.selected = i
			break
		}
	}
	got2, _ := gm.Update(tea.KeyPressMsg{Code: 'd', Text: "d"})
	gm2 := got2.(Model)
	if !gm2.menu.picking() || gm2.menu.pickKind != "model-level" || !gm2.menu.pickDefault {
		t.Fatalf("d should open the default-level stage: picking=%v kind=%q default=%v",
			gm2.menu.picking(), gm2.menu.pickKind, gm2.menu.pickDefault)
	}
	for i, it := range gm2.menu.pick {
		if it.Value == "high" {
			gm2.menu.selected = i
			break
		}
	}
	got3, _ := gm2.submitSlashSelected()
	gm3 := got3.(Model)
	if prompts.DefaultModelName() != "m-b" {
		t.Errorf("default model = %q, want m-b", prompts.DefaultModelName())
	}
	if level, _ := config.DefaultThinkingLevelFor("openai", "m-b"); level != "high" {
		t.Errorf("scoped default level = %q, want high", level)
	}
	if gm3.live.Model != "m-a" || gm3.live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Errorf("setting the default moved the live session: model=%q level=%q",
			gm3.live.Model, gm3.live.ThinkingLevel)
	}
}

// TestLevelPickerDKeySavesDefaultLevel: `d` on a level row saves only the
// default level; the model and the live session stay where they were.
func TestLevelPickerDKeySavesDefaultLevel(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	m := NewModel(Options{})
	m.session = &runSession{}
	m.live.FetchedModels = []string{"m-a", "m-b"}
	m.live.Model = "m-a"
	m.live.ProviderName = "openai"
	m.live.ThinkingLevel = agentcore.ThinkingHigh

	got, _ := m.runSlash("/model")
	gm := got.(Model)
	for i, it := range gm.menu.pick {
		if it.Value == "m-b" {
			gm.menu.selected = i
			break
		}
	}
	got2, _ := gm.submitSlashSelected()
	gm2 := got2.(Model)
	for i, it := range gm2.menu.pick {
		if it.Value == "medium" {
			gm2.menu.selected = i
			break
		}
	}
	got3, _ := gm2.Update(tea.KeyPressMsg{Code: 'd', Text: "d"})
	gm3 := got3.(Model)
	if level, _ := config.DefaultThinkingLevelFor("openai", "m-b"); level != "medium" {
		t.Errorf("scoped default level = %q, want medium", level)
	}
	if level, _ := config.DefaultThinkingLevelFor("commandcode", "m-b"); level != "" {
		t.Errorf("another provider inherited level %q", level)
	}
	if prompts.DefaultModelName() != "" {
		t.Errorf("setting the level must not set a model: %q", prompts.DefaultModelName())
	}
	if gm3.live.ThinkingLevel != agentcore.ThinkingHigh || gm3.live.Model != "m-a" {
		t.Errorf("setting the default level moved the live session: model=%q level=%q",
			gm3.live.Model, gm3.live.ThinkingLevel)
	}
}

// TestModelPickItemsMarksOnlyItsProviderDefault: a default saved under one
// gateway must not mark the same-looking row under another. The two built-in
// gateways spell the same DeepSeek model differently, which is what exposed the
// old global comparison.
func TestModelPickItemsMarksOnlyItsProviderDefault(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	if err := config.SetDefaultModelFor("commandcode", "cc-model", ""); err != nil {
		t.Fatal(err)
	}
	if err := config.SetDefaultModelFor("opencode-go", "oc-model", ""); err != nil {
		t.Fatal(err)
	}
	marked := func(providerName string, ids []string) map[string]bool {
		out := map[string]bool{}
		for _, it := range modelPickItems(providerName, ids) {
			out[it.Value] = it.Default
		}
		return out
	}
	cc := marked("commandcode", []string{"cc-model", "oc-model"})
	if !cc["cc-model"] || cc["oc-model"] {
		t.Errorf("commandcode marks = %+v", cc)
	}
	oc := marked("opencode-go", []string{"cc-model", "oc-model"})
	if oc["cc-model"] || !oc["oc-model"] {
		t.Errorf("opencode marks = %+v", oc)
	}
}

// TestModelPickItemsMarksTheBuiltInDefault: before the user saves anything,
// `(default)` still describes the model a switch to this gateway starts with.
func TestModelPickItemsMarksTheBuiltInDefault(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	marked := func(providerName string, ids []string) map[string]bool {
		out := map[string]bool{}
		for _, it := range modelPickItems(providerName, ids) {
			out[it.Value] = it.Default
		}
		return out
	}
	oc := marked("opencode-go", []string{"deepseek-v4.1-flash", "glm-5.3"})
	if !oc["deepseek-v4.1-flash"] || oc["glm-5.3"] {
		t.Errorf("opencode built-in marks = %+v", oc)
	}
	cc := marked("commandcode", []string{"deepseek/deepseek-v4.1-flash", "gpt-5.4"})
	if !cc["deepseek/deepseek-v4.1-flash"] || cc["gpt-5.4"] {
		t.Errorf("commandcode built-in marks = %+v", cc)
	}
}

// TestCtrlCClosesThePicker: a picker holds focus with an empty composer — the
// command that opened it was submitted, so the box is empty by then — and Ctrl+C
// must get out of it, exactly like Esc. It used to fall through to the global
// Ctrl+C, whose empty-box branch arms the quit: the selection box stayed, and a
// second press quit the program.
func TestCtrlCClosesThePicker(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 90, Height: 24})
	m.session = &runSession{}
	m.live.FetchedModels = []string{"m-a", "m-b"}
	m.live.ProviderName = "openai"

	got, _ := m.runSlash("/model") // a cached catalog opens the picker synchronously
	m = got.(Model)
	if !m.menu.picking() {
		t.Fatal("bare /model should open the picker")
	}
	if m.input.Value() != "" {
		t.Fatalf("the composer should be empty while the picker is up, got %q", m.input.Value())
	}

	got, cmd := m.Update(keyPress("ctrl+c"))
	m = got.(Model)
	if m.menu.picking() {
		t.Error("ctrl+c should close the picker")
	}
	if m.quitting {
		t.Error("ctrl+c must not arm the quit while it is closing a picker")
	}
	if cmd != nil {
		if msg := cmd(); msg == (tea.QuitMsg{}) {
			t.Error("ctrl+c must not quit while it is closing a picker")
		}
	}
}

// TestProviderSwitchDropsTheFetchedCatalog: a model list belongs to the gateway
// that served it. After /provider, bare /model must not offer the previous
// lineup — with nothing cached for the new gateway it fetches, and any list it
// does show comes from that gateway.
func TestProviderSwitchDropsTheFetchedCatalog(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{Model: "glm-5.3", ProviderName: "opencode-go", Approve: true})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	m := NewModel(Options{Model: "glm-5.3", ProviderName: "opencode-go"}).withSession(s, nil)
	m.live.FetchedModels = []string{"glm-5.1", "glm-5.3"}
	m.live.FetchedAt = time.Now()
	m.live.FetchedKey = provider.ModelCatalogCacheKey("opencode-go", "https://opencode.ai/zen/go/v1")

	got, _ := m.runSlash("/provider deepseek")
	m = got.(Model)
	if m.live.ProviderName != "deepseek" {
		t.Fatalf("provider = %q, want deepseek", m.live.ProviderName)
	}
	if m.statusBar.provider != "deepseek" || m.statusBar.model != "deepseek-v4-flash" {
		t.Errorf("status bar = (%q, %q), want the switched (deepseek, deepseek-v4-flash)",
			m.statusBar.provider, m.statusBar.model)
	}
	if len(m.live.FetchedModels) != 0 || m.live.FetchedKey != "" {
		t.Errorf("the previous gateway's catalog survived the switch: %v (key %q)",
			m.live.FetchedModels, m.live.FetchedKey)
	}

	got, cmd := m.runSlash("/model")
	m = got.(Model)
	if m.menu.picking() {
		var rows []string
		for _, it := range m.menu.pick {
			rows = append(rows, it.Value)
		}
		if len(rows) == 0 {
			t.Error("bare /model opened an empty picker after the provider switch")
		}
		for _, row := range rows {
			if strings.Contains(row, "glm-") {
				t.Errorf("bare /model offered %v; the previous gateway's lineup must not come back", rows)
				break
			}
		}
	}
	if cmd == nil {
		t.Error("expected the async fetch for the new gateway")
	}
}

// TestStaleModelFetchDoesNotOpenThePicker: a fetch result that belongs to the
// gateway the session just left must not open the model picker — its rows would
// carry the previous provider's ids under the new provider's name.
func TestStaleModelFetchDoesNotOpenThePicker(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	m := NewModel(Options{Model: "glm-5.3", ProviderName: "opencode-go"})
	m.session = &runSession{}

	stale := provider.ModelCatalogCacheKey("opencode-go", "https://api.example.test/v1")
	got, _ := m.applyModelsFetched(modelsFetchedMsg{ids: []string{"glm-5.1", "glm-5.3"}, key: stale})
	m = got.(Model)
	if m.menu.picking() {
		t.Error("a stale fetch must not open the model picker")
	}

	live := prompts.ModelCatalogKey(m.live)
	// The picker is opened by the cached/fallback path before the refresh
	// lands; a subsequent result updates that open picker in place.
	opened, _ := m.runSlash("/model")
	m = opened.(Model)
	got, _ = m.applyModelsFetched(modelsFetchedMsg{ids: []string{"glm-5.1"}, key: live})
	m = got.(Model)
	if !m.menu.picking() {
		t.Error("a fetch for the live gateway should keep the picker open")
	}
}

// TestModelPickerAsyncFetch verifies the uncached path opens immediately and
// returns a fetch Cmd, then keeps the picker open when the refresh fails.
func TestModelPickerAsyncFetch(t *testing.T) {
	m := NewModel(Options{})
	m.session = &runSession{}
	m.live.ProviderName = "" // unknown provider: fetch fails without network

	got, cmd := m.runSlash("/model")
	if cmd == nil {
		t.Fatal("uncached picker: expected a fetch cmd, got nil")
	}
	gm := got.(Model)
	if !gm.menu.picking() {
		t.Fatal("picker must open immediately")
	}
	msg := cmd()
	fm, ok := msg.(modelsFetchedMsg)
	if !ok {
		t.Fatalf("fetch cmd produced %T, want modelsFetchedMsg", msg)
	}
	if fm.err == nil {
		t.Fatal("fetch against unknown provider should error")
	}
	got2, _ := gm.Update(fm)
	if !got2.(Model).menu.picking() {
		t.Error("picker must stay open on refresh error")
	}
	if hint := got2.(Model).menu.pickHint; !strings.Contains(hint, "r refresh") || !strings.Contains(hint, "refresh failed") {
		t.Errorf("error hint = %q, want r refresh and refresh failed", hint)
	}
	joined := strings.Join(blockTexts(got2.(Model).transcript), "\n")
	if !strings.Contains(joined, "keeping cached list") {
		t.Errorf("error should keep the cached list visible, got %q", joined)
	}
}

// TestModelPickerForceRefreshKey: `r` triggers a live catalog refresh even when
// the cache is fresh, shows the refreshing hint, and updates the open picker in
// place while keeping the highlighted model selected.
func TestModelPickerForceRefreshKey(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	m := NewModel(Options{})
	m.session = &runSession{}
	m.live.FetchedModels = []string{"m-a", "m-b"}
	m.live.Model = "m-a"
	m.live.ProviderName = "openai"

	got, cmd := m.runSlash("/model")
	if cmd != nil {
		t.Fatalf("fresh cache: expected nil cmd, got %T", cmd)
	}
	m = got.(Model)
	if !m.menu.picking() || m.menu.pickKind != "model" {
		t.Fatalf("bare /model should open the model picker: picking=%v kind=%q", m.menu.picking(), m.menu.pickKind)
	}
	if !strings.Contains(m.menu.pickHint, "r refresh") {
		t.Fatalf("model picker hint missing r refresh: %q", m.menu.pickHint)
	}
	for i, item := range m.menu.pick {
		if item.Value == "m-b" {
			m.menu.selected = i
			break
		}
	}

	got, cmd = m.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
	m = got.(Model)
	if cmd == nil {
		t.Fatal("r on the model picker should start a forced refresh")
	}
	if !strings.Contains(m.menu.pickHint, "r refresh") || !strings.Contains(m.menu.pickHint, "refreshing") {
		t.Fatalf("refreshing hint = %q, want r refresh and refreshing", m.menu.pickHint)
	}
	if m.input.Value() != "" {
		t.Fatalf("r leaked into the composer: %q", m.input.Value())
	}

	got, _ = m.applyModelsFetched(modelsFetchedMsg{
		ids: []string{"m-c", "m-b"},
		key: prompts.ModelCatalogKey(m.live),
	})
	m = got.(Model)
	if !m.menu.picking() {
		t.Fatal("refresh result should keep the model picker open")
	}
	var foundC, foundB, foundA bool
	for _, item := range m.menu.pick {
		switch item.Value {
		case "m-c":
			foundC = true
		case "m-b":
			foundB = true
		case "m-a":
			foundA = true
		}
	}
	if !foundC || !foundB || foundA {
		t.Fatalf("refreshed rows = %+v, want m-c and m-b but not m-a", m.menu.pick)
	}
	if m.menu.selected < 0 || m.menu.selected >= len(m.menu.pick) || m.menu.pick[m.menu.selected].Value != "m-b" {
		t.Fatalf("refresh lost the selected row: selected=%d pick=%+v", m.menu.selected, m.menu.pick)
	}
	if m.menu.pickHint != modelPickerHint {
		t.Errorf("hint after refresh = %q, want %q", m.menu.pickHint, modelPickerHint)
	}
}

// TestProviderPickerSelectSwitches drives the bare-/provider picker end to
// end: it opens synchronously from the registry (no network), rows carry the
// env var names and a credential marker, arrows move, and Enter switches the
// live provider through the shared /provider action (default model applied).
func TestProviderPickerSelectSwitches(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_WIRE_PROBE", "off")
	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	m := NewModel(Options{})
	m.session = &runSession{}
	m.live.Model = "muse-spark-1.3-contributor"
	m.live.ProviderName = "opencode-go"

	got, cmd := m.runSlash("/provider")
	if cmd != nil {
		t.Fatalf("provider picker: expected nil cmd, got %T", cmd)
	}
	gm := got.(Model)
	if !gm.menu.picking() || gm.menu.pickKind != "provider" {
		t.Fatalf("picker not open: picking=%v kind=%q", gm.menu.picking(), gm.menu.pickKind)
	}
	if gm.menu.pickMark != "opencode-go" {
		t.Errorf("pickMark = %q, want the current provider", gm.menu.pickMark)
	}
	if len(gm.menu.pick) == 0 || gm.menu.pick[0].Value != provider.GolderGatewayProvider || gm.menu.pick[0].Title != "golder-gateway" {
		t.Fatalf("first provider picker row = %+v, want golder-gateway", gm.menu.pick)
	}
	// Rows carry a credential badge; the highlighted row's labeled detail
	// block names the env var it can be configured with (value-free) and the
	// optional endpoint override, so the picker is self-explanatory.
	found := ""
	for _, it := range gm.menu.pick {
		if it.Value == "deepseek" {
			found = it.Status
			for _, line := range it.Info {
				if line.Label == "key" {
					found += " " + line.Value + " " + line.Note
				}
				if strings.HasPrefix(line.Label, "url") {
					found += " " + line.Value + " " + line.Note
				}
			}
		}
	}
	for _, want := range []string{"DEEPSEEK_API_KEY", "DEEPSEEK_BASE_URL"} {
		if !strings.Contains(found, want) {
			t.Errorf("deepseek row info = %q, want %q", found, want)
		}
	}
	if !strings.Contains(found, "key needed") && !strings.Contains(found, "key set") {
		t.Errorf("deepseek row = %q, want a credential badge", found)
	}

	// Move from the first row to deepseek (registry order), then confirm. A
	// provider with a configured key first shows the action popup; its default
	// "Use this provider" row switches on the next Enter.
	for i := 0; i < len(gm.menu.pick); i++ {
		if gm.menu.pick[gm.menu.selected].Value == "deepseek" {
			break
		}
		gm.menu.moveDown()
	}
	got2, _ := gm.submitSlashSelected()
	gm2 := got2.(Model)
	if !gm2.menu.picking() || gm2.menu.pickKind != "provider-action" || gm2.menu.pickProvider != "deepseek" {
		t.Fatalf("existing-key provider did not open its action picker: picking=%v kind=%q provider=%q", gm2.menu.picking(), gm2.menu.pickKind, gm2.menu.pickProvider)
	}
	if sel, ok := gm2.menu.pickCurrent(); !ok || sel != "use" {
		t.Fatalf("existing-key action default = %q, %v; want use", sel, ok)
	}
	got3, _ := gm2.submitSlashSelected()
	gm3 := got3.(Model)
	if gm3.live.ProviderName != "deepseek" {
		t.Errorf("live.ProviderName = %q, want deepseek", gm3.live.ProviderName)
	}
	if gm3.live.Model != "deepseek-v4-flash" {
		t.Errorf("live.Model = %q, want the deepseek default model", gm3.live.Model)
	}
	// The bar is the surface the user reads: both blocks move with the live
	// configuration, so the model must not keep naming the gateway just left.
	if gm3.statusBar.provider != "deepseek" || gm3.statusBar.model != "deepseek-v4-flash" {
		t.Errorf("status bar = (%q, %q), want the switched (deepseek, deepseek-v4-flash)",
			gm3.statusBar.provider, gm3.statusBar.model)
	}
	if gm3.menu.picking() {
		t.Error("picker should close after confirm")
	}
}

// TestProviderSwitchToDefaultGatewayMovesTheModel pins the reported experience:
// a /provider switch must land on the new gateway's model, not keep the one the
// previous gateway was serving. opencode-go is the multi-vendor gateway golder
// launches on; without a declared default it kept the old model, so only the
// provider block moved and the status bar still read e.g. gpt-6-astra.
func TestProviderSwitchToDefaultGatewayMovesTheModel(t *testing.T) {
	m := NewModel(Options{Model: "gpt-6-astra", ProviderName: "openai"})
	m.session = &runSession{}

	got, _ := m.runSlash("/provider opencode-go")
	m = got.(Model)

	if m.live.ProviderName != "opencode-go" {
		t.Fatalf("live.ProviderName = %q, want opencode-go", m.live.ProviderName)
	}
	if m.live.Model != "deepseek-v4.1-flash" {
		t.Errorf("live.Model = %q, want the gateway's default deepseek-v4.1-flash", m.live.Model)
	}
	if m.statusBar.provider != "opencode-go" || m.statusBar.model != "deepseek-v4.1-flash" {
		t.Errorf("status bar = (%q, %q), want the switched (opencode-go, deepseek-v4.1-flash)",
			m.statusBar.provider, m.statusBar.model)
	}
}

// TestResumePickerSelectSwitches drives the bare-/resume picker end to end:
// the recent list opens as a picker, and confirming switches the session. The
// sessions carry the model's launch directory, since a bare /resume lists the
// current project only.
func TestResumePickerSelectSwitches(t *testing.T) {
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	now := time.Now().UTC()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	mkHeader := func(id, model string, at time.Time) session.SessionHeader {
		return session.SessionHeader{ID: id, CreatedAt: at, UpdatedAt: at, Model: model, Provider: "prov", Cwd: cwd}
	}
	mkMsgs := func(text string) agentcore.MessageList {
		if text == "" {
			return nil
		}
		return agentcore.MessageList{agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
		}}
	}
	if err := store.Save(mkHeader("sess-a", "m", now), mkMsgs("")); err != nil {
		t.Fatalf("Save A: %v", err)
	}
	if err := store.Save(mkHeader("sess-b", "m", now.Add(time.Second)), mkMsgs("hello b")); err != nil {
		t.Fatalf("Save B: %v", err)
	}

	m := NewModel(Options{})
	m.live = &cli.LiveConfig{Model: "m", ProviderName: "prov"}
	m.session = &runSession{
		store:    store,
		header:   mkHeader("sess-a", "m", now),
		agentCtx: &agentcore.AgentContext{},
		live:     m.live,
	}

	got, _ := m.runSlash("/resume")
	gm := got.(Model)
	if !gm.menu.picking() {
		t.Fatal("bare /resume should open the picker")
	}
	if gm.menu.pickKind != "resume" {
		t.Errorf("pickKind = %q, want resume", gm.menu.pickKind)
	}
	item, ok := gm.menu.pickCurrent()
	if !ok || item != "sess-b" {
		t.Fatalf("initial pick = (%q, %v), want newest sess-b", item, ok)
	}
	got2, load := gm.submitSlashSelected()
	gm2 := got2.(Model)
	if load == nil {
		t.Fatal("resume returned no background load")
	}
	gm2 = apply(t, gm2, load())
	if gm2.session.header.ID != "sess-b" {
		t.Errorf("header.ID = %q, want sess-b", gm2.session.header.ID)
	}
	if gm2.menu.picking() {
		t.Error("picker should close after confirm")
	}
	if len(gm2.session.agentCtx.Messages) != 1 {
		t.Errorf("messages = %d, want 1 replayed", len(gm2.session.agentCtx.Messages))
	}
}

// TestModelAnnounceInterleavesCard verifies codex ordering: a live-announced
// call opens its card between the text streamed before and after it, the later
// executor start completes setup without a second block, and finalize does not
// duplicate the pre-card text.
func TestModelAnnounceInterleavesCard(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 60, Height: 24})

	m = apply(t, m, textDeltaMsg{delta: "checking "})
	m = apply(t, m, toolAnnounceMsg{id: "ws-1", name: "web_search", input: map[string]any{"query": "muse docs"}})
	m = apply(t, m, textDeltaMsg{delta: "found it"})
	m = apply(t, m, toolStartMsg{id: "ws-1", name: "web_search", input: map[string]any{"query": "muse docs"}})
	m = apply(t, m, toolEndMsg{id: "ws-1", ok: true, result: "hosted: web_search(muse docs)"})
	m = apply(t, m, turnEndMsg{msg: agentcore.AssistantMessage{
		Content: agentcore.ContentList{
			agentcore.NewTextContent("checking found it"),
			agentcore.NewServerToolCallContent("ws-1", "web_search", json.RawMessage(`{"query":"muse docs"}`)),
		},
	}})

	// Exactly one tool block for ws-1 despite announce + start.
	cards := 0
	for _, b := range m.transcript.blocks {
		if b.role == roleTool && b.card != nil && b.card.id == "ws-1" {
			cards++
		}
	}
	if cards != 1 {
		t.Errorf("tool blocks for ws-1 = %d, want 1", cards)
	}
	// Block order: pre-card text, card, post-card text (no duplication).
	var order []string
	for _, b := range m.transcript.blocks {
		switch b.role {
		case roleAssistant:
			order = append(order, "text:"+b.text)
		case roleTool:
			order = append(order, "card")
		}
	}
	want := []string{"text:checking ", "card", "text:found it"}
	if fmt.Sprintf("%v", order) != fmt.Sprintf("%v", want) {
		t.Errorf("block order = %v, want %v", order, want)
	}
	if card := m.toolCards["ws-1"]; card == nil || card.state != cardSuccess {
		t.Errorf("card state = %+v, want success", card)
	}
}

// renderContentStr unwraps renderContent's text for assertions that only need
// the string (the input-row offset is covered by dedicated cursor tests).
func renderContentStr(m Model) string {
	s, _ := m.renderContent()
	return s
}

// TestModelViewCursorAnchorsIME verifies the frame View parks the real cursor
// on the input caret row (the anchor the IME candidate window follows), not at
// the end of the render where the old virtual cursor left it.
func TestModelViewCursorAnchorsIME(t *testing.T) {
	m := NewModel(Options{Model: "test-model"})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 60, Height: 10})
	mm := next.(Model)
	view := mm.View()
	if view.Cursor == nil {
		t.Fatal("View must attach a real cursor while the composer is focused")
	}
	// The caret row is the editor's first text row: find the placeholder line.
	caretRow := -1
	for i, r := range strings.Split(view.Content, "\n") {
		if strings.Contains(stripANSI(r), "Type a message") {
			caretRow = i
			break
		}
	}
	if caretRow < 0 {
		t.Fatalf("placeholder line missing from view:\n%s", view.Content)
	}
	if view.Cursor.Position.Y != caretRow {
		t.Errorf("cursor Y = %d, want caret row %d", view.Cursor.Position.Y, caretRow)
	}
	if view.Cursor.Position.X != 2 {
		t.Errorf("cursor X = %d, want 2 (after prompt)", view.Cursor.Position.X)
	}
}

// TestProviderPickerListsDecisionModelApart pins what the user sees: the
// reviewer's decision model appears in the picker under a heading of its own,
// the arrow keys step over that heading, and highlighting the row is possible
// while Enter answers with the refusal and the /proxy route (the same answer the
// text listing gives). It used to be left out of the picker entirely, on the
// reasoning that a switch which cannot work should not be offered — but the row
// is not an offer, it is the only place the TUI names the endpoint whose key and
// proxy route the user configures, and leaving it out read as an oversight.
func TestProviderPickerListsDecisionModelApart(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	m := NewModel(Options{})
	m.session = &runSession{}
	m.live.Model = "muse-spark-1.3-contributor"
	m.live.ProviderName = "opencode-go"

	got, _ := m.runSlash("/provider")
	m = got.(Model)

	headingAt, typesafeAt := -1, -1
	for i, item := range m.menu.pick {
		switch {
		case item.Heading:
			if headingAt < 0 {
				headingAt = i
			}
		case item.Title == "typesafe":
			typesafeAt = i
		}
	}
	if headingAt < 0 {
		t.Fatal("picker has no section heading for the decision model")
	}
	if typesafeAt != headingAt+1 {
		t.Fatalf("typesafe at %d, heading at %d: want it directly under its heading", typesafeAt, headingAt)
	}
	if headingAt != len(m.menu.pick)-2 {
		t.Errorf("heading at %d, want the section last (pick has %d rows)", headingAt, len(m.menu.pick))
	}

	// Navigation steps over the heading: from the row before it, down lands on
	// typesafe rather than on the heading.
	m.menu.selected = headingAt - 1
	m.menu.moveDown()
	if m.menu.selected == headingAt {
		t.Error("down landed on the heading, which cannot be chosen")
	}
	if m.menu.selected != typesafeAt {
		t.Errorf("selected = %d, want %d (typesafe)", m.menu.selected, typesafeAt)
	}
	m.menu.moveDown()
	if m.menu.pick[m.menu.selected].Heading {
		t.Error("wrapping down landed on the heading")
	}

	// The heading itself submits nothing, so Enter on it is inert.
	m.menu.selected = headingAt
	if _, ok := m.menu.pickCurrent(); ok {
		t.Error("the heading must not be selectable")
	}

	// And choosing the decision model answers with the explanation, not a switch.
	m.menu.selected = typesafeAt
	got, _ = m.submitSlashSelected()
	m = got.(Model)
	if m.live.ProviderName != "opencode-go" {
		t.Errorf("provider switched to %q; the decision model must not be selectable", m.live.ProviderName)
	}
	if !strings.Contains(m.transcriptText(), "/proxy") {
		t.Errorf("the answer should name the /proxy route:\n%s", m.transcriptText())
	}
}
