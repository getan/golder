package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/browsercontinuation"
	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/cli/dreamcmd"
	goalpkg "github.com/getan/golder/internal/cli/goal"
	"github.com/getan/golder/internal/cli/memstatus"
	"github.com/getan/golder/internal/cli/prompts"
	"github.com/getan/golder/internal/cli/status"
	"github.com/getan/golder/internal/cli/ui"
	"github.com/getan/golder/internal/compaction"
	"github.com/getan/golder/internal/diagtrace"
	"github.com/getan/golder/internal/extensions"
	"github.com/getan/golder/internal/history"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/memory"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/webnet"
)

// submittedDraft snapshots the composer contents a plain user prompt was built
// from, so an interrupt before any visible assistant body text can restore the
// draft verbatim.
type submittedDraft struct {
	raw        string
	prompt     string
	pastes     map[int]string
	images     map[int]string
	blockIndex int
}

// Model is the root Bubble Tea model for the full-screen TUI. It composes a
// scrolling transcript (US-005) with the persistent status bar (#386) and a
// minimal input line, and owns the run lifecycle: on prompt submit it starts an
// agent run through the event bridge (bridge.go) and pumps the resulting tea.Msg
// stream into the transcript one message at a time. Downstream nodes grow the
// input into a full textarea (#390), render tool cards (#389), and wire the real
// session/run assembly (#392); the Init/Update/View contract and the alt-screen
// + quit-key handling stay stable.
type Model struct {
	opts              Options
	theme             Theme
	remoteTerminal    bool
	noTerminalQueries bool

	// width and height track the terminal size reported by tea.WindowSizeMsg.
	// They are zero until the first size message arrives; View degrades to a
	// minimal render in that window.
	width  int
	height int

	// transcript is the scrolling message log (user / assistant / system turns).
	transcript transcript

	// input is the multi-line prompt editor (#390). It wraps a bubbles textarea
	// so CJK / emoji are edited by rune (no dropped-byte bug), Enter submits and
	// Shift+Enter inserts a newline. It stays editable while a run is in flight:
	// Enter then queues the message for mid-run steering (see steerQ).
	input input

	// history holds previously submitted inputs (prompts and slash commands, in
	// order), and histIdx is the browse cursor into it: len(history) means "not
	// browsing — on the live draft", any smaller index points at a recalled entry.
	// histDraft stashes the in-progress buffer when browsing begins so ↓ past the
	// newest entry restores it. ↑/↓ walk history when the caret is on the first /
	// last line of the composer, so multi-line editing is unaffected.
	history   []string
	histIdx   int
	histDraft string
	// histLoaded marks the one-time lazy merge of the global prompt history
	// (opts.HistoryPath) into history: the first browse/search reads the file,
	// so a session that never browses never touches it. Entries recorded before
	// the load are kept — the disk window is merged in front of them.
	histLoaded bool
	// histSearch is the active Ctrl+R reverse-search session (nil = inactive).
	// While set it owns every key press (see handleHistorySearchKey).
	histSearch *histSearch

	// running is true while an agent run is draining through runCh. A submit
	// while it is set queues the message instead of starting a second run.
	running bool
	// resume is the in-flight /resume load: its generation, target id and
	// whether a prompt must wait until it lands or is canceled. See
	// resume_async.go.
	resume resumeState
	// runCh is the bridge channel for the in-flight run, or nil when idle. Update
	// re-issues waitForEvent(runCh) after every bridged msg except runEndMsg.
	runCh chan tea.Msg

	// userShells tracks in-flight `!` passthrough commands (see usershell.go):
	// each has its own process, card, and cancel hook, so several can run
	// alongside an agent run and each repaints independently. userShellGen is
	// the ever-climbing id that routes tick / done messages to the right entry;
	// a message for a gen no longer tracked is stale and ignored.
	userShells   []*userShellState
	userShellGen int

	// startRunFn launches an agent run for the submitted prompt, returning the
	// bridge channel and the first waitForEvent Cmd (see bridge.startRun). It is
	// bound to runSession.startRun by withSession (#392): the real binding
	// constructs an AgentContext + RunConfig from opts and the live session. It is
	// nil for a session-less model (the pure constructor / tests), in which case a
	// submit records the prompt but starts no run.
	startRunFn func(prompt string, skill *agentcore.SkillInvocation) (chan tea.Msg, tea.Cmd)

	// session is the assembled run/persistence state (store, header, growing
	// context, live config). It is nil for a session-less model; when set, the
	// model persists the conversation to ~/.golder/sessions after each turn ends.
	session           *runSession
	computerSuggested string
	remoteStarting    bool
	remoteStartCancel context.CancelFunc
	remoteStartSeq    uint64

	// interruptFn cancels the in-flight run (the first stage of the two-stage
	// interrupt, FR-14): pressing Esc / Ctrl+C while running signals the run to
	// stop rather than quitting the program. It is a seam wired alongside
	// startRunFn by session assembly (#392) — typically the run ctx's cancel
	// func. Until then it may be nil, in which case an interrupt while running is
	// a safe no-op (the pump keeps draining until it ends on its own).
	interruptFn func()

	// sessionOpCancel cancels a blocking session operation (/compact, /dream)
	// that runs off the tea loop without a run channel. Such an op sets running
	// (so no second op starts and submits queue) but has no agent context;
	// without this, Ctrl+C could not stop it and the UI stayed locked in the
	// running state until the op finished. nil when no op is in flight.
	sessionOpCancel     context.CancelFunc
	extensionPreview    string
	extensionSetupText  string // transient operator UI; never persisted or sent to the model
	extensionSetupEpoch uint64
	marketBusy          bool
	marketCancel        context.CancelFunc
	larkProbeEpoch      uint64
	larkProbeCancel     context.CancelFunc
	larkProbeStatus     string
	mcpWizard           *mcpAddWizard // transient operator input; may contain credentials
	mcpOAuth            *mcpOAuthState
	mcpOAuthEpoch       uint64
	larkWizard          *larkSetupWizard // transient operator input; may contain credentials
	docxWizard          *docxInstallWizard
	providerKey         *providerKeyWizard // transient operator input; may contain credentials
	mcpRemoval          *extensions.MCPEdit
	larkUpdate          *larkHelperUpdate

	// steerQ is the mid-run input queue: messages submitted while a run is in
	// flight wait here and the run loop's steering seams deliver them (after
	// the next tool execution, or when the turn settles). withSession binds it
	// to the very queue those seams drain; a session-less model lazily allocates
	// its own on first queue, so queueing is testable without a session. nil is
	// a valid empty queue.
	steerQ *steerQueue

	// quitting is set when a quit key (Ctrl+C / Ctrl+D) is seen, so View can be a
	// no-op on the final frame while the program tears down and restores the
	// terminal.
	quitting bool

	// quitArmedAt marks when the first idle Ctrl+C/Esc armed a quit: a second
	// press within quitArmWindow quits, otherwise the arm expires and the next
	// press re-arms. Zero = disarmed. A single idle press must never quit —
	// too easy to fat-finger away a session. Any other input message clears
	// the arm; only the same quit key again completes it (see
	// disarmQuitOnInput).
	quitArmedAt time.Time
	// quitArmedKey is the key that armed the quit: "esc" or "ctrl+c". A
	// different quit key re-arms rather than completing the other key's arm.
	quitArmedKey string

	// interruptRequested records that this run's interrupt has already been
	// requested, so repeated Ctrl+C/Esc presses during one run stay idempotent:
	// the first press cancels and prints the notice, the rest are absorbed.
	// Without it, a user pressing again because the run had not visibly stopped
	// saw the notice repeat and read it as "the key did nothing". Reset when a
	// run ends (and when one begins), so the next run interrupts normally.
	interruptRequested bool

	// interruptNoticePrinted records that this run has already reported its
	// interrupt settlement (the aborted-turn branch did). The cancellation race
	// decides whether that turn-end event reaches the UI at all — EventStream.Emit
	// drops it when ctx.Done() wins — so runEndMsg prints the settlement only
	// when nothing else has, and the transcript reads the same either way.
	// Reset with interruptRequested.
	interruptNoticePrinted bool

	// quickCancelDraft is the composer draft for a plain user-submitted run in
	// flight. When the user interrupts before any visible assistant body text,
	// runEndMsg rolls the turn back and restores this draft to the composer (the
	// same "no response yet" behavior as Claude Code). Nil for queued, slash,
	// side, goal, and automated runs.
	quickCancelDraft *submittedDraft
	// runResponded records that the in-flight run has shown visible assistant
	// body text (streamed or final). Hidden reasoning/thinking tokens, tool
	// calls and tool results, permission-gate notes, and spinner counts do NOT
	// set it: from the person's perspective a model that has only thought or
	// started a tool has not answered yet, so an interrupt still withdraws the
	// prompt and restores the draft. Once any body text is visible, the
	// interrupted prompt stays in the conversation.
	runResponded bool

	// sideRun marks the in-flight run as a /btw side question: on run end the
	// transcript says the side thread closed and nothing is persisted.
	sideRun bool
	// goalRun marks the in-flight run as an autonomous /goal run: on run end the
	// goal outcome is reported and the turn is persisted like a normal turn.
	goalRun bool
	// pendingTrust is set by withSession when the launch directory has no saved
	// trust decision and --approve did not grant session trust. withSession arms
	// the picker synchronously, before Bubble Tea starts reading any keys.
	pendingTrust bool
	// approval is the tool-call approval dialog (approval.go). While active it
	// owns every key press, so a pending decision cannot be dismissed by
	// typing.
	approval approvalDialog
	// approvalQueue holds requests that arrived while the dialog was busy. One
	// assistant message can run several calls in parallel (or a sequential call
	// can follow them), so more than one call may need a decision at once; the
	// queue opens the next dialog as soon as the current one is answered instead
	// of failing the later calls closed without ever showing them.
	approvalQueue []tea.Msg

	// statusBar renders the persistent bottom line (#386, US-003). It is fed the
	// terminal width, telemetry-derived context usage, and the async git probe
	// result; View renders it just above the input line.
	statusBar  statusBar
	gitRefresh gitRefreshState
	updates    updateState

	// cwd is the launch directory, captured once at construction and reused for
	// the git probe and the status bar's path display.
	cwd string

	// slash is the shared slash-command registry (#383) the TUI consults exactly
	// as the REPL does: /model, /help, user templates, plugin commands and skills.
	// It is bound to live so a /model switch mutates the same config the run loop
	// reads. Built in NewModel (built-ins + disk templates) and rebuilt in
	// withSession against the session's live config.
	slash *runtime.SlashRegistry
	// live is the mutable run configuration the /model command switches. In a
	// session-bound model it is the SAME pointer the run loop reads (set by
	// withSession), so a switch takes effect on the next turn.
	live *cli.LiveConfig
	// menu is the autocomplete popup shown while a "/name" is being typed (#391).
	// It filters slash by the typed prefix; the model intercepts arrow/Tab/Enter
	// keys to drive it before delegating to the textarea.
	menu slashMenu
	// fileMenu is the `@` file-completion popup. It searches the session's
	// working directory (local files only) and shares the slash menu's overlay
	// slot; the model intercepts its navigation keys before the textarea.
	fileMenu fileMenu

	// toolCards indexes the rich tool-call cards (#389, US-006) by tool-call id so
	// a toolEndMsg can locate the card started earlier and flip its state / attach
	// the parsed response. Each card is also appended to the transcript as an
	// ordered block (by pointer), so mutating one here re-renders it inline on the
	// next reflow.
	toolCards map[string]*toolCard
	// lastToolCard points at the most recently started card; Ctrl+T toggles its
	// expanded state and re-flows the transcript.
	lastToolCard *toolCard
	// bashSessions maps a shell session id to the command that started it, so a
	// later write_stdin card can say what it is waiting for instead of showing
	// the session's internal id (see toolCard.writeStdinLead). Filled as bash
	// calls report their bash_id, and pre-filled from history on resume.
	bashSessions map[string]string
	// pendingCardClick remembers a left press that landed on a tool card. If
	// the button is released on the same cell without dragging, the click
	// toggles that card's expanded state — the mouse affordance that lets any
	// card (not just the newest, which Ctrl+T handles) be expanded. Dragging or
	// releasing elsewhere cancels it so text selection keeps working.
	pendingCardClick     *toolCard
	pendingCardClickCell point
	// pendingGroupClick is the same affordance for an exploration group: a
	// click anywhere in an `Explored` cell expands every call it coalesced.
	pendingGroupClick *exploreGroup
	browserUI         browserContinuationUI

	// draggingScrollbar is set while the left mouse button is held after pressing
	// on the transcript scrollbar column, so subsequent motion events drag the
	// thumb (and scroll the viewport) until the button is released.
	draggingScrollbar bool

	// sel is the current mouse text selection over the rendered shell (screen
	// cells). A left-press off the scrollbar starts it, drag extends it, and it
	// persists after release so Ctrl+C can copy the highlighted text.
	sel selection

	// selDragging is true between a left press (plain or shift) and its release.
	// Only motion while dragging extends the selection: after release the cursor
	// stays put so later pointer movement never collapses a finished selection out
	// from under a follow-up shift+click.
	selDragging bool

	// selScrollDir is the edge-autoscroll direction while a text-selection drag
	// is pinned at the transcript's top (-1) or bottom (+1) edge, 0 when off.
	// Terminals clamp drag coordinates to the window, so without this the
	// selection could never extend past the visible page; each selScrollTickMsg
	// scrolls a few lines under the edge-pinned cursor until release or the end.
	selScrollDir int
	// selScrollGen invalidates stale autoscroll ticks: every fresh press or
	// release bumps it, and ticks carrying an older gen are dropped.
	selScrollGen int

	// spinner is the animated "working" indicator (verb + elapsed/token/effort
	// stats) shown on the row above the input while a run is in flight.
	spinner spinner
	// runHadWork records whether the current run started a tool. The completed
	// turn footer follows Codex: only a turn that did concrete work gets a
	// duration, so a pure conversation never grows a divider.
	runHadWork bool
	// runUsage and runGeneration aggregate the in-flight run's normalized token
	// accounting and measured model-response time for the completed-run footer.
	runUsage      runTokenUsage
	runGeneration time.Duration

	// streamRenderArmed is true while a coalescing render tick is in flight:
	// provider deltas keep growing the live assistant block, but no reflow runs
	// until the tick fires. A per-token reflow of a long transcript takes
	// seconds, and queued reflows would starve key handling — Ctrl+C among them
	// — so completions render immediately while the stream itself is batched.
	streamRenderArmed bool
	// streamBlurred slows body rendering for a pane that reported terminal
	// blur; zero value is the familiar focused cadence.
	streamBlurred bool

	// logoRunning is true while ticks keep advancing the startup wordmark's
	// entrance.
	// Only a fresh session (no resumed history) arms it: a resumed banner sits
	// scrolled above the fold, so animating it would reflow the whole history
	// for frames nobody sees. The flag is released once the entrance has
	// played, after which the banner is a static history cell.
	logoRunning bool

	// subagents is the ordered set of live sub-agents dispatched by the `task`
	// tool (SPEC 4.4, US-006). A toolStartMsg with name=="task" adds a row (and
	// records its start time), subagentProgressMsg refreshes activity/tokens, and
	// the task's toolEndMsg removes it. View renders it as a multi-line panel just
	// above the spinner; it contributes zero rows when empty.
	subagents       subagentPanel
	swarm           swarmPanel
	background      backgroundPanel
	backgroundRows  int
	backgroundCache backgroundSnapshot

	// pastes stores the full text of collapsed multi-line pastes, keyed by the id
	// shown in the "[Pasted text #N · M lines · size]" placeholder left in the
	// composer.
	// submit expands the placeholders back to their content before sending, so a
	// large paste never floods the editor (mirroring Claude Code).
	pastes map[int]string
	// pasteSeq is the monotonic counter behind the paste placeholder ids. It keeps
	// climbing across submits so ids stay unique for the session.
	pasteSeq int
	// pastePreview is the open Ctrl+O preview of one collapsed paste, or nil. It
	// holds no text: the body lives in pastes, and the rows are rendered from it
	// at view time (see pastepreview.go), so the draft, the caret and the submit
	// path are all untouched by opening a preview.
	pastePreview *pastePreview
	// pasteEdit is the Ctrl+G editor for one collapsed paste, or nil. While set
	// the composer holds the body and pastePreview is hidden; finishPasteEdit
	// restores the draft and swaps the updated body back into pastes.
	pasteEdit *pasteEdit

	// images maps the id shown in an "[Image #N]" placeholder to the temp PNG a
	// Ctrl+V / Cmd+V image paste was saved to. submit expands the placeholder to an
	// "@image:<path>" reference so BuildUserContent attaches the image as
	// multimodal content (mirroring Claude Code's image paste).
	images map[int]string
	// imageSeq is the monotonic counter behind the image placeholder ids.
	imageSeq int

	// unseenToastUntil is the deadline of the transient bottom-right "N new
	// lines" toast. The zero value means no toast is scheduled; once the
	// deadline passes the unseen watch clears it. With unseenNotified it makes
	// the notice appear at most once per scroll-away period instead of nagging
	// on every streamed line.
	unseenToastUntil time.Time
	// unseenNotified records that the toast has already been shown for the
	// current scroll-away period (the user scrolled up and has not returned to
	// the bottom yet), so continuous output does not re-pop it.
	unseenNotified bool
	// unseenWatchActive is true while an unseenWatchMsg tick chain is running.
	// The chain runs only while the transcript is scrolled away from the
	// bottom, so an idle screen costs no wakeups.
	unseenWatchActive bool
	// unseenWatchGen invalidates ticks from a superseded chain (cleared watch,
	// jump to bottom, or a fresh arm) so a stale tick cannot re-pop the toast.
	unseenWatchGen int

	// todoHintUntil / todoHintNotifiedAt drive the transient
	// "↑ todo is above · Ctrl+L" notice. It appears once the newest todo card
	// sits at least todoHintScreens screens above the view, then repeats on an
	// interval that tightens with distance (todoHintIntervalFor): the farther
	// the plan has scrolled away, the more often the key is worth naming.
	todoHintUntil      time.Time
	todoHintNotifiedAt time.Time

	// seedMoreActive is true while a seedMoreMsg tick chain is running: deferred
	// history remains above the materialized window and the user is scrolled into
	// the top of it. The chain stops itself when the history is exhausted or the
	// viewport leaves the top, so a settled screen costs no wakeups.
	seedMoreActive bool
	// seedMoreGen invalidates ticks from a superseded chain (a fresh arm, a jump
	// back to the live tail).
	seedMoreGen int
}

// NewModel builds the root model from the assembled Options. It reads the
// current working directory (for the status bar's path display and git probe)
// and assembles the shared slash-command registry (#391), which reads the user
// prompt-template dirs (~/.golder/{commands,prompts}) and the pre-loaded skills;
// missing dirs are not an error. The registry is bound here to a live config
// derived from Options; withSession rebinds it to the session's live config so a
// /model switch reaches the run loop.
func NewModel(opts Options) Model {
	return newModelForSession(opts, nil)
}

// Production already loaded templates, skills and the model catalog while
// opening the session. Don't build a second registry just to discard it.
func newModelForSession(opts Options, s *runSession) Model {
	remote := isSSHSession()
	opts.NoAnimations = opts.NoAnimations || noAnimationsFromEnv()
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	theme := DefaultTheme()
	if s == nil {
		live := &cli.LiveConfig{
			Model:         opts.Model,
			ProviderName:  opts.ProviderName,
			Provider:      opts.Provider,
			BaseURL:       opts.BaseURL,
			Protocol:      opts.Protocol,
			ThinkingLevel: opts.ThinkingLevel,
			ContextWindow: cli.ResolveContextWindow(opts.ProviderName, opts.Model),
		}
		s = &runSession{live: live, slash: newSlashRegistry(opts, live)}
	}
	bar := newStatusBar(theme, opts, cwd)
	if remote {
		bar.ascii, bar.plain = true, true
	}
	return Model{
		opts:              opts,
		theme:             theme,
		transcript:        newTranscript(theme),
		input:             newInput(),
		cwd:               cwd,
		statusBar:         bar,
		gitRefresh:        newGitRefreshState(),
		toolCards:         make(map[string]*toolCard),
		slash:             s.slash,
		live:              s.live,
		remoteTerminal:    remote,
		noTerminalQueries: startupQueriesDisabled(),
		menu:              newSlashMenu(theme),
		fileMenu:          newFileMenu(theme),
		spinner:           newSpinner(theme),
		pastes:            make(map[int]string),
		images:            make(map[int]string),
		bashSessions:      make(map[string]string),
		// A model built without a session (tests, pure construction) still gets
		// a live queue so mid-run input can be typed and previewed; withSession
		// rebinds this to the session's queue, which the loop seams drain.
		steerQ: &steerQueue{},
	}
}

// withSession binds the assembled run session to the model: it wires the real
// run seam (startRunFn) and, for a resumed session, replays the prior history
// into the transcript so the user sees the conversation so far before entering
// interactive mode. Run calls it right after NewModel; the session-less
// constructor path (tests, pure construction) leaves startRunFn nil.
func (m Model) withSession(s *runSession, history []agentcore.Message) Model {
	m.session = s
	m.startRunFn = s.startRun
	m.interruptFn = s.interrupt
	m.steerQ = s.steerQ
	// Rebind the registry to the session's own one (assembled against s.live, the
	// very config the run loop reads via buildConfig) so /model mutates the live
	// config, /trust reaches the session's trust manager (registered in
	// newRunSessionWithStore), and /status can list skill/plugin/user commands.
	m.live = s.live
	m.slash = s.slash
	// Publish the live config before the first frame is drawn: the bar was built
	// from the launch Options, and resuming a session is exactly the case where
	// those two can differ (see syncLiveDisplay).
	m.syncLiveDisplay()
	// A fresh session starts with the wordmark blank so it can type itself in;
	// a resumed one shows the settled word (its banner is history nobody is
	// watching) by starting at the resting frame.
	//
	// A first-run trust question also starts at the resting frame and never
	// animates: the dialog owns the keyboard from construction, so an entrance
	// that repaints the banner every 80ms was hiding the very question the
	// person had to answer. The input box looked dead because it was waiting
	// behind a dialog nobody could see.
	// Ask only when the session itself is still undecided. s.trusted already
	// folds in --approve, a saved Trusted decision and a session-scoped grant, so
	// testing the launch flag here made the question depend on which Options
	// value a caller happened to pass to NewModel rather than on the session's
	// actual trust.
	m.pendingTrust = s.trust != nil && !s.trusted &&
		!s.trust.NearestTrustDecision(m.cwd).Found
	startFrame := 0
	if len(history) > 0 || m.pendingTrust || m.opts.NoAnimations {
		startFrame = logoFrames
	}
	m.addSessionBanner(startFrame)
	m.logoRunning = !m.remoteTerminal && startFrame == 0
	m.transcript.fastStart = m.remoteTerminal
	seedTranscript(&m.transcript, history)
	// Seed the context gauge with the resumed session's inherited context so the
	// very first frame already shows how much of the window was carried over,
	// instead of staying blank until the first run ends.
	if s.initialContextKnown {
		m.setContextUsage(s.initialContextTokens)
	} else {
		m.refreshContextUsage(history)
	}
	if m.pendingTrust {
		// Init commands run asynchronously and race with terminal input. Opening
		// this via a batched trustPromptMsg lost early arrows/typing to the
		// composer, then reset the selection when the dialog finally opened.
		// The first frame and the very first key must already belong to trust.
		m.openTrustApproval()
		m.relayout()
	}
	return m
}

// resumeTitle renders a session's list title: its content preview, or the
// model when the session has no text yet.
func resumeTitle(it cli.ResumeItem) string {
	if it.Preview != "" {
		return it.Preview
	}
	if it.Header.Model != "" {
		return it.Header.Model
	}
	return "(empty session)"
}

// resumeMeta renders the second list line: model, the directory the session ran
// in, and update time. The directory is what tells apart two rows with the same
// preview once --all widens the list past the current project.
func resumeMeta(it cli.ResumeItem) string {
	model := it.Header.Model
	if model == "" {
		model = "?"
	}
	return fmt.Sprintf("%s · %s · %s", model, cli.SessionDirDisplay(it.Header), it.Header.UpdatedAt.Format("01-02 15:04"))
}

// modelsFetchedMsg carries the async live-catalog fetch for the /model
// picker: opening the picker must not block the tea loop on the network.
type modelsFetchedMsg struct {
	ids []string
	err error
	// key names the gateway the fetch was started for (prompts.ModelCatalogKey).
	// A /provider switch can land while the request is in flight, and a picker
	// offering the previous gateway's models under the new provider's name is
	// exactly what a stale result would look like.
	key string
}

// modelPickerHint is the persistent key legend under the /model picker. The
// forced-refresh key is included here (and in the transcript prompt) so it is
// discoverable even when a fresh cache opens without a background fetch.
const modelPickerHint = "↑↓ select · Enter switch · d set default · r refresh · Esc cancel"

// openModelPicker opens immediately with fresh or stale cache (or a bundled
// fallback/default). A stale or missing catalog refreshes off-loop and updates
// the open picker when the result lands.
func (m Model) openModelPicker() (tea.Model, tea.Cmd) {
	if m.session == nil || m.live == nil {
		m.transcript.addSystem("No active session.")
		return m, nil
	}
	ids, fresh := prompts.CachedModelCatalogAny(m.live)
	if len(ids) == 0 {
		ids = provider.FallbackModelCatalog(m.live.ProviderName)
		if len(ids) == 0 {
			if spec, ok := provider.LookupProviderSpec(m.live.ProviderName); ok && spec.DefaultModel != "" {
				ids = []string{spec.DefaultModel}
			}
		}
		if len(ids) == 0 && m.live.Model != "" {
			ids = []string{m.live.Model}
		}
	}
	m.menu.openPickerDetailed(modelPickItems(m.live.ProviderName, ids), m.live.Model, "model")
	m.menu.pickHint = modelPickerHint
	if !fresh {
		m.menu.pickHint += " · refreshing…"
	}
	m.transcript.addSystem("Select a model (↑↓ + Enter, d sets the default, r refreshes, Esc cancels):")
	m.relayout()
	if fresh {
		return m, nil
	}
	return m, func() tea.Msg {
		key := prompts.ModelCatalogKey(m.live)
		ids, err := prompts.RefreshModelCatalog(m.live, m.session.creds)
		return modelsFetchedMsg{ids: ids, err: err, key: key}
	}
}

// refreshModelPicker starts a forced catalog fetch for an already-open /model
// picker. It deliberately bypasses the TTL and session cache; the old rows stay
// visible (and selectable) until the response updates the picker in place.
func (m Model) refreshModelPicker() (tea.Model, tea.Cmd) {
	if m.session == nil || m.live == nil {
		return m, nil
	}
	m.menu.pickHint = modelPickerHint + " · refreshing…"
	m.relayout()
	return m, func() tea.Msg {
		key := prompts.ModelCatalogKey(m.live)
		ids, err := prompts.RefreshModelCatalog(m.live, m.session.creds)
		return modelsFetchedMsg{ids: ids, err: err, key: key}
	}
}

// applyModelsFetched updates an already-open model picker in place. It never
// blocks the picker on the network and never reopens a picker the user closed.
func (m Model) applyModelsFetched(msg modelsFetchedMsg) (tea.Model, tea.Cmd) {
	if msg.key != "" && msg.key != prompts.ModelCatalogKey(m.live) {
		// The gateway changed while the list was in flight; the fetch itself
		// refuses to adopt it (see fetchModelCatalogIDs), so there is nothing to
		// show and nothing to say.
		return m, nil
	}
	if msg.err != nil {
		if m.menu.picking() && m.menu.pickKind == "model" {
			m.menu.pickHint = modelPickerHint + " · refresh failed"
			m.transcript.addSystem(fmt.Sprintf("Model refresh failed; keeping cached list: %v", msg.err))
			m.relayout()
		}
		return m, nil
	}
	if len(msg.ids) == 0 {
		return m, nil
	}
	if !m.menu.picking() || m.menu.pickKind != "model" {
		return m, nil
	}
	current := ""
	if m.live != nil {
		current = m.live.Model
	}
	selected := ""
	if m.menu.selected >= 0 && m.menu.selected < len(m.menu.pick) {
		selected = m.menu.pick[m.menu.selected].Value
	}
	m.menu.openPickerDetailed(modelPickItems(m.live.ProviderName, msg.ids), current, "model")
	if selected != "" {
		for i, item := range m.menu.pick {
			if !item.Heading && item.Value == selected {
				m.menu.selected = i
				break
			}
		}
	}
	m.menu.pickHint = modelPickerHint
	m.relayout()
	return m, nil
}

// modelPickItems builds the stage-1 model rows, annotating each id with the
// reasoning levels models.dev advertises for it (only when known, so the
// fallback ladder never masquerades as catalog data).
func modelPickItems(providerName string, ids []string) []pickItem {
	// Scope the tag to the gateway that owns the default: commandcode's
	// `deepseek/deepseek-v4.1-flash` and opencode's `deepseek-v4.1-flash` are
	// different ids, and a global string comparison marked neither or both.
	defaultModel := prompts.DefaultModelForProvider(providerName)
	items := make([]pickItem, 0, len(ids))
	for _, id := range provider.OrderModelIDs(ids) {
		it := pickItem{Title: id, Value: id, Default: id == defaultModel}
		var detail []string
		// The catalog's context window, when it knows the model: the same
		// number the status-bar percentage and auto-compaction are measured
		// against, so it belongs next to the model it constrains.
		if w := provider.ContextWindowFor(providerName, id); w > 0 {
			detail = append(detail, cli.FormatContextWindow(w)+" context")
		}
		if lv := provider.KnownReasoningLevels(providerName, id); len(lv) > 0 {
			detail = append(detail, "reasoning: "+joinLevels(lv))
		}
		it.Detail = strings.Join(detail, " · ")
		items = append(items, it)
	}
	return items
}

// joinLevels renders reasoning levels as "low|high|max".
func joinLevels(levels []agentcore.ThinkingLevel) string {
	parts := make([]string, len(levels))
	for i, l := range levels {
		parts[i] = string(l)
	}
	return strings.Join(parts, "|")
}

// openProviderPicker shows the interactive provider picker: each row names the
// provider with a colored credential badge (key set / key needed / keyless),
// and the highlighted row's detail block shows what it can be configured with
// — the key variable(s), the optional base-url variable(s) with the effective
// endpoint and its source, and the proxy route (names only, never values).
// Confirming re-runs /provider <name>, so the switch logic (default model,
// endpoint override clearing, catalog reset) stays in the shared registry
// action.
func (m Model) openProviderPicker() (tea.Model, tea.Cmd) {
	if m.session == nil {
		m.transcript.addSystem("No active session.")
		return m, nil
	}
	// golder-gateway is pinned first; other providers keep ready-first order.
	specs := prompts.ProvidersAvailableFirst(m.session.creds)
	// The default lives in config.toml and applies to NEW sessions, so it is a
	// separate tag from "current": one row can carry both, and the picker says
	// which one a switch has changed.
	defaultName := prompts.DefaultProviderName()
	picks := make([]pickItem, 0, len(specs))
	for _, spec := range specs {
		status, tone := providerBadge(m.session.creds, spec)
		picks = append(picks, pickItem{
			Title:      provider.DisplayProviderName(spec.Name),
			Status:     status,
			StatusTone: tone,
			Value:      spec.Name,
			Current:    spec.Name == m.live.ProviderName,
			Default:    spec.Name == defaultName,
			Info:       providerPickInfo(m.live, spec, m.session.creds),
		})
	}
	// The decision model is listed too, under its own heading and after the
	// conversation providers: it is not switchable, but its key and its proxy
	// route are real state the user configures, and a picker that silently
	// omitted it made it look absent rather than set apart. Entering it runs the
	// same /provider <name> the text path does, which answers with the refusal
	// and the /proxy route — so the row explains itself either way.
	if decision := prompts.DecisionModelSpecs(); len(decision) > 0 {
		picks = append(picks, pickItem{
			Heading: true,
			Title:   "reviewer only · not a chat provider",
		})
		for _, spec := range decision {
			status, tone := providerBadge(m.session.creds, spec)
			picks = append(picks, pickItem{
				Title:      spec.Name,
				Status:     status,
				StatusTone: tone,
				Value:      spec.Name,
				Info:       providerPickInfo(m.live, spec, m.session.creds),
			})
		}
	}
	m.menu.openPickerDetailed(picks, m.live.ProviderName, "provider")
	m.menu.pickHint = "↑↓ select · Enter confirm · d set default · Esc cancel"
	m.transcript.addSystem("Select a provider (↑↓ + Enter; a provider that needs a key prompts for it, d sets the default, Esc cancels):")
	m.relayout()
	return m, nil
}

// setPickerDefaultProvider persists the highlighted provider as the default for
// new sessions and reopens the picker, so the tag it just wrote is visible in
// place. It is the picker's second verb: Enter switches this session, `d`
// changes what the next session opens with.
func (m Model) setPickerDefaultProvider() (tea.Model, tea.Cmd) {
	name, ok := m.menu.pickCurrent()
	if !ok {
		return m, nil
	}
	var creds *provider.CredentialStore
	if m.session != nil {
		creds = m.session.creds
	}
	m.transcript.addSystem(prompts.SetDefaultProviderText(name, creds))
	next, cmd := m.openProviderPicker()
	if nm, ok := next.(Model); ok {
		// Keep the highlight on the row the action was about: reopening resets
		// it to the first selectable row, and the user's cursor moving on its
		// own reads as a lost selection.
		for i, it := range nm.menu.pick {
			if !it.Heading && it.Value == name {
				nm.menu.selected = i
				break
			}
		}
		return nm, cmd
	}
	return next, cmd
}

// setPickerDefaultModel persists the highlighted model as the default for new
// sessions. When the model advertises reasoning levels it opens the level stage
// first, so the model and its level are saved as one answer; Enter there saves
// both, and `d` on the level row saves only the level.
func (m Model) setPickerDefaultModel() (tea.Model, tea.Cmd) {
	model, ok := m.menu.pickCurrent()
	if !ok || m.live == nil {
		return m, nil
	}
	if levels := provider.ReasoningLevels(m.live.ProviderName, model); len(levels) > 0 {
		m.menu.openDefaultLevelPicker(model, levels, m.live.ThinkingLevel,
			prompts.DefaultThinkingLevelForProviderModel(m.live.ProviderName, model))
		m.transcript.addSystem(fmt.Sprintf("Default reasoning level for %s (↑↓ + Enter, Esc cancels):", model))
		m.relayout()
		return m, nil
	}
	m.transcript.addSystem(prompts.SetDefaultModelText(model, m.live.ThinkingLevel, m.live))
	return m.reopenModelPickerKeeping(model)
}

// setPickerDefaultLevel persists the highlighted level as the default reasoning
// level without changing the model or this session.
func (m Model) setPickerDefaultLevel() (tea.Model, tea.Cmd) {
	level, ok := m.menu.pickCurrent()
	if !ok || m.live == nil {
		return m, nil
	}
	model := m.menu.pickModel
	if model == "" {
		model = m.live.Model
	}
	m.transcript.addSystem(prompts.SetDefaultThinkingText(m.live.ProviderName, model, agentcore.ThinkingLevel(level)))
	for i := range m.menu.pick {
		m.menu.pick[i].Default = m.menu.pick[i].Value == level
	}
	m.relayout()
	return m, nil
}

// reopenModelPickerKeeping rebuilds the model picker and keeps the highlight on
// the row the default action was about.
func (m Model) reopenModelPickerKeeping(model string) (tea.Model, tea.Cmd) {
	next, cmd := m.openModelPicker()
	if nm, ok := next.(Model); ok {
		for i, it := range nm.menu.pick {
			if !it.Heading && it.Value == model {
				nm.menu.selected = i
				break
			}
		}
		return nm, cmd
	}
	return next, cmd
}

// providerBadge is the picker row's short credential state: what the user
// needs to know before picking, nothing more.
func providerBadge(creds *provider.CredentialStore, spec provider.ProviderSpec) (string, pickTone) {
	switch {
	case len(spec.EnvVars) == 0:
		return "keyless", pickMuted
	case prompts.CredentialAvailable(creds, spec.Name):
		return "key set", pickOK
	default:
		return "key needed", pickWarn
	}
}

// providerPickInfo builds the highlighted provider's labeled detail block: the
// key variable and whether it is configured, the optional base-url variables
// with the effective endpoint and its source, and the proxy route. Labels name
// what can be set; notes state what is set and which layer wins (retaining
// named-credential vs override provenance for the shared CredentialStore).
func providerPickInfo(live *cli.LiveConfig, spec provider.ProviderSpec, creds *provider.CredentialStore) []pickInfoLine {
	envVar, base, source, route := prompts.ProviderEndpointParts(live, spec)

	keyValue := strings.Join(spec.EnvVars, " / ")
	keyNote, keyTone := "no key needed", pickMuted
	switch {
	case len(spec.EnvVars) == 0:
	default:
		summary := prompts.CredentialSummary(creds, spec.Name)
		if summary == "not set" {
			keyNote, keyTone = "not set", pickWarn
		} else {
			keyNote, keyTone = summary, pickOK
		}
	}
	if keyValue == "" {
		keyValue = "—"
	}

	urlTone := pickMuted
	if source != "default" {
		urlTone = pickOK
	}
	routeTone := pickMuted
	if route != "direct" {
		routeTone = pickOK
	}
	return []pickInfoLine{
		{Label: "key", Value: keyValue, Note: keyNote, Tone: keyTone},
		{Label: "url (optional)", Value: envVar, Note: base + " · " + source, Tone: urlTone},
		{Label: "proxy", Note: route, Tone: routeTone},
	}
}

// openProxyPicker persists each toggle immediately. Staying in the picker lets
// users select several providers without retyping the command.
func (m Model) openProxyPicker(focus string) (tea.Model, tea.Cmd) {
	return m.reopenProxyPicker(focus, true)
}

// reopenProxyPicker rebuilds the proxy picker after a toggle. The usage hint
// is transcript history, so it is announced only on the initial open;
// re-announcing on every toggle would stack a duplicate hint per Enter.
func (m Model) reopenProxyPicker(focus string, announce bool) (tea.Model, tea.Cmd) {
	cfg, err := provider.ProxySettings()
	if err != nil {
		m.transcript.addSystem("proxy: " + err.Error())
		return m, nil
	}
	address := provider.DisplayProxyURL(provider.ProxyURL())
	if address == "" {
		address = "not configured"
	}
	picks := []pickItem{
		{Title: "Proxy address", Detail: address + " · Enter to edit", Value: "url"},
		{Heading: true, Title: "Web tools (webfetch / websearch)"},
	}
	selected := 0
	webMark, webAction, webMode := "[ ] ", " on", "environment"
	if cfg.Web != nil {
		if *cfg.Web {
			webMark, webAction, webMode = "[x] ", " off", "proxy"
		} else {
			webAction, webMode = " env", "direct"
		}
	}
	if focus == "web" {
		selected = len(picks)
	}
	picks = append(picks, pickItem{
		Title: webMark + "web (" + webMode + ")", Value: "web" + webAction,
		Detail: webnet.Status(cfg) + " · Enter cycles environment / proxy / direct · applies on next request",
	})
	picks = append(picks, pickItem{Heading: true, Title: "Browser pane (Chromium)"})
	browserMark, browserAction := "[ ] ", " on"
	if cfg.Browser {
		browserMark, browserAction = "[x] ", " off"
	}
	if focus == "browser" {
		selected = len(picks)
	}
	picks = append(picks, pickItem{
		Title: browserMark + "browser", Value: "browser" + browserAction,
		Detail: provider.BrowserProxyStatus() + " · Chromium panes · applies on next launch",
	})
	picks = append(picks, pickItem{Heading: true, Title: "Providers (chat and model discovery)"})
	for _, spec := range prompts.ProxyProvidersSelectedFirst(cfg.Providers) {
		mark, action := "[ ] ", " on"
		if slices.Contains(cfg.Providers, spec.Name) {
			mark, action = "[x] ", " off"
		}
		if spec.Name == focus {
			selected = len(picks)
		}
		picks = append(picks, pickItem{
			Title: mark + spec.Name, Value: spec.Name + action,
			Detail: provider.ProxyStatus(spec.Name, spec.DefaultBaseURL),
		})
	}
	m.menu.openPickerDetailed(picks, "", "proxy")
	m.menu.selected = selected
	m.menu.pickHint = "↑↓ select · Enter toggle and save · browser applies on the next launch · Esc close"
	if announce {
		m.transcript.addSystem("Proxy: ↑↓ + Enter changes and saves; Esc closes. Web cycles environment / proxy / direct; provider and web changes apply to the next request; browser changes to the next browser launch.")
	}
	m.relayout()
	return m, nil
}

// openTrustPicker asks the first-run trust question through the approval
// dialog, so the launch prompt and a mid-run approval are one UI (the REPL's
// equivalent is the stdin prompt in internal/trust).
func (m Model) openTrustPicker() (tea.Model, tea.Cmd) {
	if m.session == nil || m.session.trust == nil {
		return m, nil
	}
	// A first-run question is not something to hide behind an entrance
	// animation. Settle the wordmark before the dialog takes the screen; this
	// also covers a caller that opened the picker from a resized/resumed model
	// where the animation was still armed.
	if m.logoRunning {
		m.logoRunning = false
		m.transcript.setBannerText(renderBannerFrame(m.theme, m.bannerOptions(), m.cwd, logoFrames))
	}
	m.openTrustApproval()
	m.relayout()
	return m, nil
}

// openPermissionsPicker shows the four approval modes with their descriptions
// (the codex permissions-preset parity), marking the active one. Path grants
// live under /boundary now: the mode picker answers "how are calls graded" and
// nothing else, the same one-subject-per-command split the text commands use.
// The picker is intentionally English-only — the canonical mode names and short
// preset descriptions read the same for every user — while the verdict notes and
// the slash-command status keep following the conversation language.
func (m Model) openPermissionsPicker() (tea.Model, tea.Cmd) {
	if m.session == nil {
		m.transcript.addSystem("No active session.")
		return m, nil
	}
	current := permissions.Auto.String()
	if m.session.perms != nil {
		current = m.session.perms.Mode().String()
	}
	modes := []permissions.Mode{permissions.ReadOnly, permissions.Ask, permissions.Auto, permissions.FullAccess}
	picks := make([]pickItem, 0, len(modes))
	for _, mode := range modes {
		picks = append(picks, pickItem{Title: mode.Label("en"), Detail: mode.Description("en"), Value: mode.String()})
	}
	m.menu.openPickerDetailed(picks, current, "permissions")
	m.transcript.addSystem("Select a permission mode (↑↓ + Enter, Esc cancels):")
	m.relayout()
	return m, nil
}

// writableAddPick is the picker row that hands the path back to the composer;
// no granted path can equal it (they are absolute or start with "~/").
const writableAddPick = "@add"

// openWritablePathsPicker shows the sandbox writable-path grants: the
// config.toml seed, the remembered rows in grants.json, and this session's
// approval-dialog grants, in one list. Enter on a path revokes it; Enter on
// "Add path…" drops "/boundary writable add " into the composer so the
// path is typed (and its existence checked) by the same registry action the
// REPL runs.
func (m Model) openWritablePathsPicker() (tea.Model, tea.Cmd) {
	return m.reopenWritablePathsPicker(true)
}

// reopenWritablePathsPicker rebuilds the picker after a revoke. Like the proxy
// picker, the usage hint is announced only on the initial open — every Enter
// would otherwise stack a duplicate hint.
func (m Model) reopenWritablePathsPicker(announce bool) (tea.Model, tea.Cmd) {
	entries, warnings := cli.ListWritablePaths()
	picks := []pickItem{{
		Title:  "Add path…",
		Detail: "Grant read+write inside the sandbox and persist it",
		Value:  writableAddPick,
	}}
	for _, e := range entries {
		picks = append(picks, pickItem{
			Title:  cli.DisplayHomePath(e.Path),
			Detail: e.Source + " · Enter removes",
			Value:  e.Path,
		})
	}
	m.menu.openPickerDetailed(picks, "", "boundary-writable")
	if announce {
		m.transcript.addSystem("Sandbox writable paths: ↑↓ + Enter removes one, \"Add path…\" starts /boundary writable add. Esc closes.")
	}
	for _, w := range warnings {
		m.transcript.addSystem("boundary: " + w)
	}
	m.relayout()
	return m, nil
}

// resumeSession implements /resume: it swaps the active session without
// leaving the TUI, following runSession.switchTo (persist current, load target,
// keep serving with the live run configuration). The transcript is reset and
// reseeded from the loaded history. Refused while a run is in flight.
//
// The switch ends by republishing the live config (see syncLiveDisplay) and by
// re-drawing the banner from it, so the bar, the splash panel and the gauge all
// describe the conversation now in the pane — the same state a launch on this
// session would have shown.
//
// A bare /resume lists the current project's recent sessions; --all widens the
// list to every project, and a literal id — which is unique across the store —
// always resolves globally.
func (m Model) resumeSession(arg string) (tea.Model, tea.Cmd) {
	if m.running {
		m.transcript.addSystem("Interrupt the current run first, then /resume.")
		return m, nil
	}
	if m.session == nil {
		m.transcript.addSystem("No active session to switch from.")
		return m, nil
	}
	scope, sel := cli.ParseResumeArg(arg, m.cwd)
	if sel == "" {
		items, err := cli.RecentSessionsWithPreview(m.session.store, scope, cli.ResumeListN)
		if err != nil {
			m.transcript.addSystem(fmt.Sprintf("resume: list sessions: %v", err))
			return m, nil
		}
		if len(items) == 0 {
			m.transcript.addSystem(cli.ResumeEmptyMessage(m.session.store, scope))
			return m, nil
		}
		picks := make([]pickItem, 0, len(items))
		for _, it := range items {
			picks = append(picks, pickItem{Title: resumeTitle(it), Detail: resumeMeta(it), Value: it.Header.ID})
		}
		m.menu.openPickerDetailed(picks, m.session.header.ID, "resume")
		header := fmt.Sprintf("Sessions in %s (↑↓ + Enter, Esc cancels):", cli.ResumeScopeLabel(scope))
		if hint := cli.ResumeHiddenHint(m.session.store, scope, len(items)); hint != "" {
			header = fmt.Sprintf("Sessions in %s (%s):", cli.ResumeScopeLabel(scope), hint)
		}
		m.transcript.addSystem(header)
		m.relayout()
		return m, nil
	}
	id, err := cli.ResolveResumeID(m.session.store, arg, m.cwd)
	if err != nil {
		m.transcript.addSystem(fmt.Sprintf("resume: %v", err))
		return m, nil
	}
	return m.startResume(id)
}

// Init implements tea.Model. It kicks off the async git probe so the status bar
// can show the branch/dirty state as soon as it resolves; the screen mode is
// requested declaratively via the AltScreen field on the View returned by View.
func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{func() tea.Msg { return gitRefreshStartMsg{} }, m.input.Focus(), browserContinuationTickCmd()}
	if m.session != nil && m.session.trusted && m.live != nil && !m.pendingTrust {
		if warm := provider.PrewarmFunc(m.live.Provider); warm != nil {
			cmds = append(cmds, func() tea.Msg { warm(context.Background()); return nil })
		}
	}
	if cmd := m.waitUpdateTick(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := workspaceSyncOutput(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if !m.noTerminalQueries {
		cmds = append(cmds, func() tea.Msg { return tea.RequestBackgroundColor() })
	}
	diagtrace.Event("tui", "terminal policy minimal=%t automatic_queries_disabled=%t", m.remoteTerminal, m.noTerminalQueries)
	// The wordmark's entrance is armed by withSession before Init runs, so the
	// first tick is scheduled here; the chain stops itself on the final frame.
	if m.logoRunning {
		cmds = append(cmds, m.tickLogo(1))
	}
	return tea.Batch(cmds...)
}

// Update implements tea.Model. It tracks the terminal size, drives the minimal
// input line, starts runs on submit, and pumps bridged run events into the
// transcript and status bar. It quits on the standard exit keys (Ctrl+C /
// Ctrl+D).
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.update(msg)
	model, ok := next.(Model)
	if !ok {
		return next, cmd
	}
	// A due reminder is an ordinary user turn. Delivery happens here rather
	// than in update's switch because it starts a run and replaces the model.
	if _, isWake := msg.(scheduleWakeMsg); isWake {
		next, cmd = model.handleScheduleWake()
		model, _ = next.(Model)
	}
	// Every message that can leave the session idle re-arms the one timer, so
	// a new settle exit cannot silently forget scheduled reminders.
	model.rearmScheduleWakeAfter(msg)
	// Background shells can start or exit without a dedicated UI message, and
	// the runtime can deliver a reminder between UI events. Reconcile the
	// reserved rows only after a real snapshot scan, never on every token.
	if model.refreshBackground(model.background.open != m.background.open || backgroundEventAffects(msg)) {
		if !model.approval.active && model.width > 0 && model.height >= 8 &&
			model.backgroundReservedRows() != model.backgroundRows {
			model.relayout()
		}
	}
	model.publishMobileSnapshot()
	return model, cmd
}

func (m Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m = m.disarmQuitOnInput(msg)
	nextBrowser, browserCmd, browserHandled := m.browserContinuationEvent(msg)
	m = nextBrowser.(Model)
	if browserHandled {
		return m, browserCmd
	}
	// The lazy seed may have materialized older history above the viewport
	// since the last event; keep a live content-anchored selection on the text
	// it points at before this event reads or moves its endpoints.
	m.syncSeedShift()
	switch msg := msg.(type) {
	case swarmOpenedMsg:
		return m.finishSwarmOpen(msg)
	case swarmRefreshMsg:
		return m.updateSwarm(msg)
	case swarmReviewedMsg:
		return m.finishSwarmReview(msg)
	case swarmBoardPostedMsg:
		return m.finishSwarmBoardPost(msg)
	case mobileStartMsg:
		return m.finishMobileRemote(msg)
	case mobileActionMsg:
		return m.handleMobileAction(msg)
	case mobilePairMsg:
		if m.session != nil && m.session.remote != nil && m.session.remote.secure == msg.server {
			rs := m.session.remote
			if rs.closeQR != nil {
				rs.closeQR()
				rs.closeQR = nil
			}
			rs.pair = &msg.request
			m.transcript.addSystem(fmt.Sprintf("Pairing request from %s. Compare code %s on the phone, then enter /remote-control approve %s or /remote-control deny.", msg.request.DeviceName, msg.request.Code, msg.request.Code))
			m.relayout()
		}
		return m, nil
	case mobileStoppedMsg:
		if m.session != nil && m.session.remote != nil && m.session.remote.secure == msg.server {
			if m.approval.active && m.approval.remoteAnswerable() {
				dialog := m.approval
				m.approval = approvalDialog{}
				m.deliverApproval(dialog, judge.ApprovalAnswer{})
			}
			m.session.stopRemote()
			m.transcript.addSystem("Remote control stopped or its Tailscale route changed.")
			m.relayout()
		}
		return m, nil
	case mcpAddDoneMsg:
		return m.finishMCPAdd(msg)
	case mcpOAuthReviewMsg:
		return m.reviewMCPAuthorization(msg)
	case mcpOAuthProgressMsg:
		return m.progressMCPAuthorization(msg)
	case mcpOAuthDoneMsg:
		return m.finishMCPAuthorization(msg)
	case larkWizardDoneMsg:
		return m.finishLarkWizardOperation(msg)
	case docxInstallEventMsg:
		return m.finishDocxInstall(msg)
	case larkHelperDoneMsg:
		return m.finishLarkHelperUpdate(msg)
	case larkHelperProgressMsg:
		if m.larkUpdate == nil || m.larkUpdate.phase != "installing" {
			return m, nil
		}
		return m.showLarkUpdate(), m.waitLarkProgress()
	case computerRequestedMsg:
		if m.running && !m.sideRun && m.session != nil && m.session.header.ID == msg.sessionID {
			m.computerSuggested = msg.application
		} else if m.session != nil && m.session.computerRequest != nil {
			m.session.computerRequest.Reset()
		}
		return m, m.pumpNext()
	case computerTargetsMsg:
		return m.computerTargetsReady(msg)
	case computerStartedMsg:
		return m.computerStarted(msg)
	case computerEndedMsg:
		return m.computerEnded(msg)
	case extensionDoneMsg:
		return m.extensionDone(msg)
	case larkProbeDoneMsg:
		return m.finishLarkProbe(msg)
	case marketOperationMsg:
		return m.finishMarketOperation(msg)
	case extensionSetupProgressMsg:
		if msg.epoch != m.extensionSetupEpoch {
			return m, nil
		}
		m.extensionSetupText = msg.text
		return m, waitExtensionSetup(msg.next, msg.epoch)
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		if msg.Height > 0 && msg.Height < 8 {
			m.background = backgroundPanel{}
		}
		if m.mcpWizard != nil {
			m.mcpWizard.input.SetWidth(max(10, msg.Width-8))
		}
		if m.larkWizard != nil {
			m.larkWizard.input.SetWidth(max(10, msg.Width-8))
		}
		if m.providerKey != nil {
			m.providerKey.input.SetWidth(max(10, msg.Width-8))
		}
		// Re-wrapping re-indexes every content line, so a live selection would
		// point at the wrong text: drop it (and any autoscroll loop).
		m.sel = selection{}
		m.selDragging = false
		m.selScrollDir = 0
		m.selScrollGen++
		m.relayout()
		// The first frame — and any resize — can leave a long value elided: give it
		// one pass of motion so the whole thing is seen once.
		watch, reveal := m.armUnseenWatch(), m.startStatusReveal()
		return m, tea.Batch(watch, reveal, m.armSeedMore())

	case tea.ResumeMsg:
		// The program just came back from a Ctrl+Z suspension: the terminal may
		// have been resized while the process was stopped (bubbletea re-syncs
		// the size on resume), so re-lay out before the first repainted frame.
		m.relayout()
		return m, nil

	case unseenWatchMsg:
		return m, m.stepUnseenWatch(msg)

	case seedMoreMsg:
		return m, m.stepSeedMore(msg)

	case updateTickMsg:
		if m.quitting {
			return m, nil
		}
		cmd := m.beginUpdateCheck(false)
		return m, tea.Batch(cmd, m.waitUpdateTick())

	case updateCheckedMsg:
		return m.finishUpdateCheck(msg)

	case gitRefreshStartMsg:
		cmd := m.startGitRefresh()
		return m, cmd

	case gitRefreshTickMsg:
		cmd := m.tickGitRefresh(msg)
		return m, cmd

	case tea.FocusMsg:
		m.streamBlurred = false
		cmd := m.setGitFocus(true)
		return m, cmd

	case tea.BlurMsg:
		m.streamBlurred = true
		cmd := m.setGitFocus(false)
		return m, cmd

	case gitInfoMsg:
		cmd := m.finishGitRefresh(msg)
		return m, cmd

	case trustPromptMsg:
		return m.openTrustPicker()

	case approvalRequestMsg:
		// A tool call is waiting on the user's decision: arm the dialog and
		// keep the event reader armed. The run goroutine is blocked on the
		// reply channel until the user answers (or the run is cancelled), so
		// nothing arrives while the dialog asks — but the events it emits the
		// moment the gate resumes (the decision note, the tool result, the
		// next turn, and eventually runEndMsg) must find a waiting reader, or
		// answering the dialog freezes the UI with the run still in flight.
		if m.approval.active {
			// Exactly one dialog at a time (the dialog contract): a request
			// that arrives while one is pending waits in the queue and opens
			// when the current decision is delivered. Replacing the open
			// dialog would strand the first gate; answering the newcomer
			// fail-closed would deny a call the user never saw.
			m.approvalQueue = append(m.approvalQueue, msg)
			return m, m.pumpNext()
		}
		m.openApproval(msg.req, msg.reply)
		m.approval.remoteCallID = msg.toolCallID
		m.relayout()
		return m, m.pumpNext()

	case choiceRequestMsg:
		// The model called ask_user and the tool call is waiting on the user's
		// selection. Same modal contract as an approval: one dialog at a time,
		// a request that arrives while one is open waits in the queue, and the
		// pump stays armed so the events the answer unblocks have a reader.
		if m.approval.active {
			m.approvalQueue = append(m.approvalQueue, msg)
			return m, m.pumpNext()
		}
		m.openChoice(msg.req, msg.reply)
		m.relayout()
		return m, m.pumpNext()

	case elicitRequestMsg:
		// An extension asked the person a question through MCP elicitation while
		// its tool call is blocked. Same modal contract as the approval and
		// choice cards: one dialog at a time, the rest wait in the queue.
		if m.approval.active {
			m.approvalQueue = append(m.approvalQueue, msg)
			return m, m.pumpNext()
		}
		m.openElicit(msg.req, msg.reply)
		m.relayout()
		return m, m.pumpNext()

	case modelsFetchedMsg:
		return m.applyModelsFetched(msg)

	case tea.BackgroundColorMsg:
		if m.noTerminalQueries {
			return m, nil // ignore stale unsolicited replies; keep the fallback palette
		}
		// Feed the terminal's real background to the Markdown renderer so glamour
		// picks a matching light/dark palette WITHOUT issuing its own terminal
		// query (which would leak its reply into the input — see SetMarkdownDark).
		// Re-flow so any already-finalized assistant block re-renders in the right
		// palette.
		SetMarkdownDark(msg.IsDark())
		m.transcript.reflow()
		return m, nil

	case tea.ColorProfileMsg:
		// The terminal's color capability decides how the status bar draws itself:
		// its ribbon spends a distinct background per field, which needs 256 colors
		// to keep the fields apart (see statusBar.SetColorProfile for what a
		// 16-color approximation did instead). Bubble Tea detects the profile and
		// sends this at startup, so the bar settles on the right form on the first
		// frame it can.
		m.statusBar.SetColorProfile(msg.Profile)
		return m, nil

	case tea.MouseWheelMsg:
		if m.swarmViewActive() {
			return m, nil
		}
		// Mouse-wheel scrolling reaches the transcript viewport whether idle or
		// running, so history stays scrollable with the wheel — not just PgUp/PgDn.
		// The viewport (MouseWheelEnabled by default) turns the wheel event into a
		// scroll; enabling MouseModeCellMotion in View is what makes the terminal
		// deliver these events under the alt-screen at all.
		//
		// A content-anchored selection survives the scroll untouched (endpoints
		// are content lines, so the highlight tracks the text instead of being
		// cleared); only an explicit drag or click moves it. A below-transcript
		// selection keeps the legacy behavior (cleared: its screen rows no longer
		// mean anything). Cross-page extension is the edge-drag's job.
		m.pendingCardClick = nil
		m.pendingGroupClick = nil
		if m.sel.active && !m.sel.below {
			cmd := m.transcript.update(msg)
			return m, tea.Batch(cmd, m.armUnseenWatch(), m.armSeedMore())
		}
		cmd := m.transcript.update(msg)
		m.sel = selection{}
		return m, tea.Batch(cmd, m.armUnseenWatch(), m.armSeedMore())

	case tea.MouseClickMsg:
		// A left press on the scrollbar column grabs the thumb (jump + drag). A left
		// press anywhere else begins a text selection at that cell, replacing any
		// prior one; a bare click (no drag) leaves it empty so it clears the old
		// highlight without starting a copyable range. Shift+left-click instead
		// extends the live selection: the anchor stays where the previous press
		// put it and the cursor jumps here, selecting everything in between —
		// across pages, either direction — with no edge aiming.
		if m.swarmViewActive() {
			if msg.Button != tea.MouseLeft {
				return m, nil
			}
			if msg.Mod&tea.ModShift == 0 && m.swarmOverviewTaskToggleRow(m.width) == msg.Y {
				m.swarm.overviewTasksExpanded = !m.swarm.overviewTasksExpanded
				return m, nil
			}
			m.pendingCardClick, m.pendingGroupClick = nil, nil
			click := clampSelectionPoint(msg.X, msg.Y)
			if msg.Mod&tea.ModShift != 0 && m.sel.active && m.sel.below {
				m.sel.cursor = click
			} else {
				m.sel = selection{active: true, anchor: click, cursor: click, below: true}
			}
			m.selDragging = true
			m.selScrollDir = 0
			m.selScrollGen++
			return m, nil
		}
		if msg.Button == tea.MouseLeft {
			// A left press on the status bar works the fold: it pins the segment
			// under the pointer open, and a second press (or a press on the bar's
			// background) releases it. It never starts a text selection, which is
			// the one thing the bar gives up for it — every field is still
			// reachable in full through /status.
			if m.onStatusBar(msg.Y) {
				m.statusBar.pin = m.pinnedAfterClick(msg.X)
				return m, nil
			}
			if msg.Mod&tea.ModShift == 0 && m.swarmMainWorkersToggleRow(m.width) == msg.Y {
				m.swarm.mainWorkersExpanded = !m.swarm.mainWorkersExpanded
				m.pendingCardClick, m.pendingGroupClick = nil, nil
				m.relayout()
				return m, nil
			}
			m.pendingCardClick = nil
			if m.onScrollbar(msg.X, msg.Y) {
				m.draggingScrollbar = true
				m.transcript.scrollToRow(msg.Y)
				return m, m.armUnseenWatch()
			}
			// A press on a tool card arms a click-toggle (see pendingCardClick);
			// the release handler fires it only if the cell did not move, so a
			// drag across the card still selects its text.
			if msg.Mod&tea.ModShift == 0 {
				if p, below := m.screenToSel(msg.X, msg.Y); !below {
					if group := m.transcript.exploreGroupAt(p.y); group != nil {
						m.pendingGroupClick = group
						m.pendingCardClickCell = point{msg.X, msg.Y}
					} else if card := m.transcript.toolCardAt(p.y); card != nil {
						m.pendingCardClick = card
						m.pendingCardClickCell = point{msg.X, msg.Y}
					}
				}
			}
			if msg.Mod&tea.ModShift != 0 && m.sel.active {
				click, below := m.dragToSel(msg.X, msg.Y)
				m.sel.cursor = click
				m.sel.below = below
			} else {
				click, below := m.screenToSel(msg.X, msg.Y)
				m.sel = selection{active: true, anchor: click, cursor: click, below: below}
			}
			// Any press orphans autoscroll ticks from an earlier drag, and
			// pauses stick-to-bottom so streamed lines do not yank the content
			// out from under the selection.
			m.selDragging = true
			m.selScrollDir = 0
			m.selScrollGen++
			m.transcript.follow = false
			return m, m.armUnseenWatch()
		}
		return m, nil

	case tea.MouseMotionMsg:
		if m.swarmViewActive() {
			if m.sel.active && m.selDragging {
				m.sel.cursor = clampSelectionPoint(msg.X, msg.Y)
			}
			return m, nil
		}
		// While the thumb is grabbed, vertical motion drags it regardless of the
		// cursor's column. Otherwise, motion after a left press extends the text
		// selection to the current cell.
		if m.draggingScrollbar {
			m.transcript.scrollToRow(msg.Y)
			return m, m.armUnseenWatch()
		}
		if m.sel.active && m.selDragging {
			// Motion after the press means a drag, not a click: cancel the
			// card toggle so the gesture becomes a text selection.
			m.pendingCardClick = nil
			m.pendingGroupClick = nil
			m.sel.cursor, m.sel.below = m.dragToSel(msg.X, msg.Y)
			return m, m.updateSelAutoscroll()
		}
		// Cell-motion reporting only sends motion while a button is held, so any
		// remaining event has nothing to extend. In particular it must not change
		// the status bar's click-pinned segment.
		return m, nil

	case tea.MouseReleaseMsg:
		if m.swarmViewActive() {
			m.draggingScrollbar = false
			m.selDragging = false
			m.selScrollDir = 0
			m.selScrollGen++
			if m.sel.active {
				m.sel.cursor = clampSelectionPoint(msg.X, msg.Y)
			}
			return m, nil
		}
		m.draggingScrollbar = false
		m.selDragging = false
		// Release ends edge-autoscroll: the selection persists for Ctrl+C, but
		// no further ticks should move the viewport under it.
		m.selScrollDir = 0
		m.selScrollGen++
		if m.sel.active {
			m.sel.cursor, m.sel.below = m.dragToSel(msg.X, msg.Y)
		}
		// A press that landed on a card and released on the same cell — no
		// drag in between — is a click: toggle the card's expand/collapse.
		if group := m.pendingGroupClick; group != nil {
			cell := m.pendingCardClickCell
			m.pendingGroupClick = nil
			if msg.X == cell.x && msg.Y == cell.y {
				m.transcript.toggleGroupExpanded(group)
				m.transcript.reflow()
				return m, nil
			}
		}
		if card := m.pendingCardClick; card != nil {
			cell := m.pendingCardClickCell
			m.pendingCardClick = nil
			if msg.X == cell.x && msg.Y == cell.y {
				m.transcript.toggleCardExpanded(card)
				m.transcript.reflow()
				return m, nil
			}
		}
		return m, nil

	case statusRevealMsg:
		// One step of the pass a changed value makes. It ends by itself: the tick
		// is re-armed only while the reveal is still running.
		if !m.opts.NoAnimations && m.statusBar.AdvanceReveal() {
			return m, statusRevealTick()
		}
		return m, nil

	case selScrollTickMsg:
		// Stale tick (older drag), released button, or scrolling switched off:
		// drop it so no orphaned loop survives.
		if msg.gen != m.selScrollGen || !m.sel.active || m.selScrollDir == 0 {
			return m, nil
		}
		if m.transcript.viewportHeight() <= 0 {
			m.selScrollDir = 0
			return m, nil
		}
		// Scroll under the content-anchored cursor: endpoints are content lines,
		// so moving the viewport while they stay put extends the highlight
		// across pages; Ctrl+C later copies the content lines in range.
		if !m.transcript.scrollLines(m.selScrollDir * selScrollStep) {
			m.selScrollDir = 0
			return m, nil
		}
		return m, tea.Batch(selScrollTick(m.selScrollGen), m.armUnseenWatch(), m.armSeedMore())

	case tea.PasteMsg:
		m.settleLogo()
		if m.mcpOAuth != nil {
			return m, nil
		}
		if m.mcpWizard != nil {
			return m.mcpWizardPaste(msg.Content)
		}
		if m.larkWizard != nil {
			return m.larkWizardPaste(msg.Content)
		}
		if m.providerKey != nil {
			return m.providerKeyPaste(msg.Content)
		}
		if m.approval.active {
			return m.handleApprovalPaste(msg.Content)
		}
		if m.swarm.open && m.swarm.boardPosting && m.session != nil && m.session.swarm != nil {
			m.appendSwarmBoardDraft(msg.Content)
			m.relayout()
			return m, nil
		}
		// Bracketed paste (e.g. Cmd+V / right-click paste): the terminal delivers
		// the whole clipboard payload as one message. A multi-line paste is
		// collapsed to a compact placeholder (expanded at submit); a single-line
		// paste is inserted verbatim. See handlePaste. Works mid-run too: the
		// composer stays editable while a run streams.
		return m.handlePaste(msg.Content)

	case tea.ClipboardMsg:
		if m.mcpOAuth != nil {
			return m, nil
		}
		if m.mcpWizard != nil {
			return m.mcpWizardPaste(msg.Content)
		}
		if m.larkWizard != nil {
			return m.larkWizardPaste(msg.Content)
		}
		if m.providerKey != nil {
			return m.providerKeyPaste(msg.Content)
		}
		if m.approval.active {
			return m.handleApprovalPaste(msg.Content)
		}
		if m.swarm.open && m.swarm.boardPosting && m.session != nil && m.session.swarm != nil {
			m.appendSwarmBoardDraft(msg.Content)
			m.relayout()
			return m, nil
		}
		// OSC52 clipboard read reply (from tea.ReadClipboard on Ctrl+V / Cmd+V).
		// Route through the same collapse-or-insert path as bracketed paste.
		return m.handlePaste(msg.Content)

	case clipboardImageMsg:
		// Reply to a Ctrl+V / Cmd+V image-read attempt. With an image, drop an
		// "[Image #N]" placeholder (expanded to an @image reference at submit); with
		// none, fall back to a normal OSC52 text read so plain-text paste still works.
		if msg.ok {
			return m.handleImagePaste(msg.path)
		}
		return m, tea.ReadClipboard

	case fileIndexMsg:
		// The @ picker's asynchronous index build finished. Stale results are
		// ignored by handleFileIndex when the session root changed.
		return m.handleFileIndex(msg)

	case tea.KeyPressMsg:
		// Never spend another entrance frame once the person starts interacting.
		// Keep handling this same key: stopping the animation must not eat input.
		m.settleLogo()
		if m.resume.pending && msg.String() == "esc" {
			return m.cancelResume(), nil
		}
		if !m.approval.active && !m.pendingTrust && !m.privateOperation() {
			if m.swarm.open && m.swarm.boardPosting {
				if handled, cmd := m.swarmBoardKey(msg); handled {
					m.relayout()
					return m, cmd
				}
			}
			if handled, cmd := m.swarmKey(msg.String()); handled {
				m.relayout()
				return m, cmd
			}
		}
		return m.handleKey(msg)

	case resumeLoadedMsg:
		return m.finishResume(msg)

	case spinnerTickMsg:
		// Advance the working animation and schedule the next frame, but only while
		// a run is in flight; once idle the tick is not re-issued so the spinner
		// stops without a lingering goroutine.
		if !m.running {
			return m, nil
		}
		m.spinner.tick(time.Time(msg), !m.opts.NoAnimations)
		return m, m.tickSpinner()

	case userShellTickMsg:
		// A streaming `!` command repaints its card from its buffered output;
		// the tick only keeps coming while the command is still tracked.
		return m.refreshUserShell(msg.gen)

	case userShellDoneMsg:
		// A `!` command settled: close its card and record the result in the
		// conversation (parked until the run drains, if one is active).
		return m.finishUserShell(msg)

	case streamRenderTickMsg:
		// The coalescing window elapsed: lay out every delta that arrived since
		// the tick was armed in one pass, then allow the next tick.
		m.streamRenderArmed = false
		m.transcript.reflow()
		return m, nil

	case logoFrameMsg:
		// Advance the wordmark's entrance one frame. The final frame is the
		// settled word, the animation disarms itself, and the banner stays
		// behind as a static history cell.
		if !m.logoRunning {
			return m, nil
		}
		if msg.frame >= logoFrames {
			m.logoRunning = false
			m.transcript.setBannerText(renderBannerFrame(m.theme, m.bannerOptions(), m.cwd, logoFrames))
			return m, nil
		}
		m.transcript.setBannerText(renderBannerFrame(m.theme, m.bannerOptions(), m.cwd, msg.frame))
		return m, m.tickLogo(msg.frame + 1)

	case textDeltaMsg:
		if strings.TrimSpace(msg.delta) != "" {
			m.runResponded = true
		}
		m.spinner.addTokens(msg.delta)
		// Append without reflow and render on a coalescing tick: a full layout
		// of a long transcript costs far more than the delta interval, so a
		// per-token reflow would queue seconds of work ahead of every key
		// press (Ctrl+C included). The text is already in the block, so any
		// interleaved event that reflows (tool end, turn end) renders it too.
		m.transcript.appendDeltaText(msg.delta)
		m.remoteEcho(msg.delta)
		if m.streamRenderArmed {
			return m, m.pumpNext()
		}
		m.streamRenderArmed = true
		return m, tea.Batch(m.pumpNext(), m.streamRenderTick())

	case tokenDeltaMsg:
		// Spinner-only accounting: reasoning text and tool-call argument JSON
		// (visible text is accounted in textDeltaMsg). No transcript work, so
		// no reflow is needed — the next spinner tick renders the new count.
		m.spinner.addTokenChars(msg.chars)
		return m, m.pumpNext()

	case turnEndMsg:
		if strings.TrimSpace(agentcore.ContentToText(msg.msg.Content)) != "" {
			m.runResponded = true
		}
		m.runUsage.add(msg.msg.Usage)
		if msg.generation > 0 {
			m.runGeneration += msg.generation
		}
		m.transcript.finalizeTurn(msg.msg)
		// A due reminder may have been delivered by the run's settle pull.
		// Reconcile the reserved rows before painting its updated summary.
		m.relayout()
		// Surface a failed or empty turn so a provider/API error is never silent.
		// The loop delivers request failures (e.g. a 4xx from the endpoint) as a
		// terminal assistant message with stopReason error/aborted via TurnEndEvent
		// — not as the run's result error (runEndMsg.err) — so without this check
		// the TUI would finalize an empty turn and return to the prompt with no
		// output at all. Mirrors the headless driver and the line-based REPL.
		switch msg.msg.StopReason {
		case agentcore.StopReasonError:
			reason := strings.TrimSpace(msg.msg.ErrorMessage)
			if reason == "" {
				reason = "the provider returned an error with no message"
			}
			m.transcript.addSystem("error: " + reason)
		case agentcore.StopReasonAborted:
			// The same line the press eventually settles on, in both front-ends:
			// an interrupted turn is a normal outcome, not a provider error.
			m.transcript.addSystem(ui.InterruptNotice)
			m.interruptNoticePrinted = true
		default:
			// A turn that ends cleanly (end_turn) but produces nothing the person can
			// act on has two shapes and they need different words. No content at all
			// means the endpoint accepted the request and sent back nothing usable
			// (e.g. a 200 whose body was not in the wire format this protocol
			// expects); reasoning with nothing else is a model that never turned its
			// thinking into an answer. Testing "is there any content?" is what let
			// both settle in silence.
			if len(msg.results) == 0 && !msg.msg.HasVisibleOutput() {
				if msg.msg.HasThinking() {
					m.transcript.addSystem("note: the model ended this turn with reasoning only — " +
						"no answer and no tool call. Send another message to have it carry on.")
				} else {
					m.transcript.addSystem("note: empty response from the model (no content). " +
						"Check that --model, --base-url and --protocol match the same provider.")
				}
			}
		}
		return m, m.pumpNext()

	case judgeNoteMsg:
		// A permission-gate decision (approval, sandbox routing, denial,
		// read-only block) with its rationale; it renders right above the
		// tool card it decided.
		if msg.note.Kind == judge.NoteApproved && !ui.DebugEnabled() {
			return m, m.pumpNext()
		}
		m.transcript.addReviewNote(msg.note)
		m.relayout()
		return m, m.pumpNext()

	case toolAnnounceMsg:
		m.runHadWork = true
		// A call seen live in a streaming partial opens its card immediately
		// (codex Running order: call row above the text it produces). The
		// transcript seals the in-progress text so later deltas render after
		// the card. The executor's later start for the same id only completes
		// setup; a repeated announce is a no-op.
		if card, ok := m.toolCards[msg.id]; ok {
			if card.input == nil && msg.input != nil {
				card.setInput(msg.input)
				m.transcript.reflow()
			}
			// A re-announced id (a provider recycling call ids across runs,
			// or a replayed partial) must still re-arm the pump: this message
			// came from the run channel, and dropping the reader freezes the
			// whole run — the same failure the approval dialog had.
			return m, m.pumpNext()
		}
		card := &toolCard{
			id:       msg.id,
			name:     msg.name,
			input:    msg.input,
			state:    cardRunning,
			expanded: defaultCardExpanded(msg.name),
		}
		labelBashSession(card, m.bashSessions)
		m.toolCards[msg.id] = card
		m.lastToolCard = card
		m.transcript.announceToolCard(card)
		return m, m.pumpNext()

	case toolStartMsg:
		m.runHadWork = true
		// The executor phase completes what the live announce skipped (full
		// args, echo, sub-agent row) without adding a second transcript block;
		// a call never announced takes the full legacy create path (#389).
		if card, ok := m.toolCards[msg.id]; ok {
			card.setInput(msg.input)
			labelBashSession(card, m.bashSessions)
			m.lastToolCard = card
			m.transcript.reflow()
			m.remoteEcho("\n· " + msg.name + "\n")
			if msg.name == "task" {
				m.subagents.add(msg.id, taskDescription(msg.input), time.Now())
				m.relayout()
			}
			return m, m.pumpNext()
		}
		// Create a rich tool-call card, index it by id for the later end event, and
		// append it as an ordered transcript block so it renders inline (#389).
		card := &toolCard{
			id:       msg.id,
			name:     msg.name,
			input:    msg.input,
			state:    cardRunning,
			expanded: defaultCardExpanded(msg.name),
		}
		labelBashSession(card, m.bashSessions)
		m.toolCards[msg.id] = card
		m.lastToolCard = card
		m.transcript.addToolCard(card)
		m.remoteEcho("\n· " + msg.name + "\n")
		// A `task` tool call dispatches a sub-agent: open a status-panel row keyed by
		// the tool-call id (matching the later progress/end events) and record its
		// start so elapsed can be shown live (SPEC 4.4).
		if msg.name == "task" {
			m.subagents.add(msg.id, taskDescription(msg.input), time.Now())
			m.relayout() // the new panel row shrinks the transcript to fit
		}
		return m, m.pumpNext()

	case toolUpdateMsg:
		// A `task` sub-agent forwards its text as incremental tool-update deltas;
		// accumulate them onto the matching panel row so the expanded view can show
		// the running output. appendOutput is a no-op for non-task ids (nothing to
		// attach to), so ordinary tool updates are unaffected. Relayout only when the
		// delta lands on the currently expanded row, whose growing output changes the
		// panel height; other rows' output is buffered without touching the layout.
		m.subagents.appendOutput(msg.id, msg.partial)
		if m.subagents.expandedID() == msg.id {
			m.relayout()
		}
		return m, m.pumpNext()

	case subagentProgressMsg:
		// A running sub-agent reported structured progress: refresh its panel row's
		// activity/tokens. update adds the row if it is missing so a late/out-of-order
		// progress (arriving before the task's start) is still shown (SPEC 5.4).
		m.subagents.update(msg.id, msg.desc, msg.activity, msg.tokens, time.Now())
		if row := m.subagents.byID[msg.id]; row != nil {
			row.usage = msg.usage
		}
		m.relayout() // a first-seen id adds a row; keep the transcript sized to it
		return m, m.pumpNext()

	case skillLoadedMsg:
		m.transcript.addToolCard(loadedSkillCard(msg.name))
		return m, m.pumpNext()

	case toolEndMsg:
		m.runHadWork = true
		if browser, generation, ok := browsercontinuation.WaitingTarget(msg.details); ok && m.session != nil && m.running && !m.interruptRequested {
			m.browserUI.waitSession = m.session.header.ID
			m.browserUI.waitBrowser, m.browserUI.waitGeneration = browser, generation
		}
		// Flip the card's state and attach the parsed response tree. The card is
		// held by pointer in the transcript, so a reflow re-renders it in place —
		// but only while the card is still in the live tail. A card inside an
		// exploration cell can already be committed (the cell finished, then a
		// later call folded into it and re-rendered it as `Exploring`), and that
		// block is now behind the commit boundary, which commitStable never
		// rescans. Dropping the stored wrap is what settles the header on
		// `Explored` instead of leaving it stuck.
		card, known := m.toolCards[msg.id]
		if !known && msg.name == "read" && agentcore.SkillNameFromDetails(msg.details) != "" {
			// A rejected call can end without a streaming announcement or start.
			card = &toolCard{id: msg.id, name: msg.name}
			m.toolCards[msg.id], m.lastToolCard = card, card
		}
		if card != nil {
			wasSkill := card.skillName != ""
			if row := m.subagents.byID[msg.id]; row != nil {
				card.subagentUsage = row.usage
			}
			card.complete(msg.ok, msg.result, msg.details)
			if !known {
				m.transcript.announceToolCard(card)
			} else if !wasSkill && card.skillName != "" {
				m.transcript.separateSkillCard(card)
			}
			m.transcript.invalidateCard(card)
			// A bash call that handed back a session id names that session for
			// every later write_stdin card (see toolCard.writeStdinLead).
			if id, command, ok := bashSessionEntry(card, msg.details); ok {
				if m.bashSessions == nil {
					m.bashSessions = make(map[string]string)
				}
				m.bashSessions[id] = command
			}
			m.transcript.reflow()
		}
		// Retire the sub-agent's status-panel row (a no-op for non-task tools whose id
		// was never added), reclaiming its reserved height.
		if _, wasSub := m.subagents.byID[msg.id]; wasSub {
			m.subagents.remove(msg.id)
			m.relayout()
		}
		return m, m.pumpNext()

	case telemetryMsg:
		// Feed the status bar's context-usage readout, and retain the event on the
		// session's telemetry holder so /status can render the cumulative + last-run
		// telemetry report (US-002, #292). Then keep the pump running.
		m.statusBar.SetTelemetry(telemetryEventView{
			util:   msg.ev.ContextUtilization,
			window: msg.ev.ContextWindow,
			tokens: msg.ev.ContextTokens,
		})
		if m.session != nil && m.session.telemetry != nil {
			m.session.telemetry.Fold(msg.ev)
			// Show the same context reading on the multiplexer's rail. It is
			// display only and carries its own lifetime, so a session that stops
			// reporting leaves nothing stale behind.
			m.session.hostMeta()
		}
		return m, m.pumpNext()

	case contextUsageMsg:
		// Mid-run context-gauge refresh: the loop reports usage at every turn
		// boundary, so a long multi-tool run no longer shows a stale percentage
		// until the run ends (Codex refreshes per sampling step the same way).
		// A window-less update clears the gauge, mirroring the run-end handler.
		util := 0.0
		if msg.window > 0 {
			util = float64(msg.tokens) / float64(msg.window)
		}
		m.statusBar.SetTelemetry(telemetryEventView{
			util:   util,
			window: msg.window,
			tokens: msg.tokens,
		})
		return m, m.pumpNext()

	case compactionStartMsg:
		m.spinner.pin("Compacting conversation")
		return m, m.pumpNext()

	case providerNoticeMsg:
		// A retry is in flight: say who was cut and why, so the spinner's wait
		// has an explanation. addNotice reflows the transcript itself.
		m.transcript.addNotice(providerNoticeText(msg.ev, m.conversationLang()), false)
		return m, m.pumpNext()

	case noticeMsg:
		// A harness-reported issue that does not end the run, such as an image
		// reference that could not be read and was sent as plain text instead.
		m.transcript.addNotice(msg.text, msg.isErr)
		return m, m.pumpNext()

	case compactionMsg:
		m.spinner.unpin()
		if msg.err != "" {
			// Compaction failure is non-fatal (the context is unchanged), but it
			// must not look like success: without this line the transcript said
			// the context was compacted for a run whose summary never landed.
			// It takes the notice's failure style (red, ✗) for the same reason:
			// this is the harness reporting on the conversation itself.
			if m.conversationLang() == "zh" {
				m.transcript.addNotice("上下文压缩失败："+msg.err+"（上下文未改动）", true)
				return m, m.pumpNext()
			}
			m.transcript.addNotice("Context compaction failed: "+msg.err+" (context left unchanged)", true)
			return m, m.pumpNext()
		}
		// An announcement, not an aside: auto-compaction rewrote the
		// conversation the model reasons over, which is the same order of event
		// as a gate approving a call — and it was previously the one such event
		// rendered in the muted system gray, where users scrolled past it and
		// then wondered why the context had shrunk.
		m.transcript.addNotice(compactionNotice(msg, m.conversationLang()), false)
		return m, m.pumpNext()

	case rebuildDoneMsg:
		// A manual /compact finished: clear the pinned spinner (no run is
		// pumping, so stop it and drop out of the running state) and report the
		// outcome. The op already persisted and applied its context change.
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		m.sessionOpCancel = nil
		if msg.err != nil {
			m.transcript.addSystem(msg.label + " failed: " + msg.err.Error() + " (context left unchanged)")
		} else {
			m.transcript.addSystem(msg.summary)
			// A manual /compact rewrote the context: refresh the gauge now so it
			// reflects the shrunken window without waiting for the next run's
			// turn-boundary update.
			if m.session != nil && m.session.agentCtx != nil {
				m.refreshContextUsage(m.session.agentCtx.Messages)
			}
		}
		m.relayout()
		if next, cmd, ok := m.startQueuedSteer(); ok {
			return next, cmd
		}
		return m, nil

	case dreamDoneMsg:
		// A manual /dream finished: clear the pinned spinner and render either
		// the notice (already-running), the failure, or the full report table.
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		m.sessionOpCancel = nil
		switch {
		case msg.err != nil:
			m.transcript.addSystem("dream failed: " + msg.err.Error())
		case msg.summary != "":
			m.transcript.addSystem(msg.summary)
		default:
			var buf bytes.Buffer
			dreamcmd.RenderReportTable(&buf, msg.report)
			m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
		}
		m.relayout()
		if next, cmd, ok := m.startQueuedSteer(); ok {
			return next, cmd
		}
		return m, nil

	case usageDoneMsg:
		// /usage finished. The report is text (either the quota table or the
		// explanation for a provider with no endpoint), so it lands in the
		// transcript like any other command's outcome.
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		m.sessionOpCancel = nil
		switch {
		case msg.err != nil:
			m.transcript.addSystem("usage: could not read the quota: " + msg.err.Error())
		default:
			m.transcript.addSystem(strings.TrimRight(msg.text, "\n"))
		}
		m.relayout()
		if next, cmd, ok := m.startQueuedSteer(); ok {
			return next, cmd
		}
		return m, nil

	case runEndMsg:
		diagtrace.Event("run", "end received failed=%t cancelled=%t interrupt_requested=%t", msg.err != nil, errors.Is(msg.err, context.Canceled), m.interruptRequested)
		// Capture before the reset: the settlement below reports an interrupt
		// differently depending on whether the press already announced it, and
		// whether the aborted-turn event survived the cancellation race.
		wasInterrupted := m.interruptRequested
		noticePrinted := m.interruptNoticePrinted
		draft := m.quickCancelDraft
		responded := m.runResponded
		m.quickCancelDraft = nil
		m.runResponded = false
		m.running = false
		if m.session != nil {
			m.session.promptSaved = nil // the run goroutine has finished saving
		}
		if m.session != nil && m.session.computerTool != nil && !m.session.computerTool.Session.Status().Active {
			m.session.removeComputerTool()
		}
		m.runCh = nil
		m.interruptRequested = false
		m.interruptNoticePrinted = false
		m.spinner.stop()
		// No further deltas will arrive; a still-pending render tick just
		// reflows once below. Clearing the arm lets the next run batch cleanly.
		m.streamRenderArmed = false
		// A run that ended with an approval dialog still open (interrupt, or a
		// cancelled gate) leaves the decision moot: close it so the dialog does
		// not outlive the call it was asking about. The run goroutine is gone,
		// so no reply is delivered. Queued requests go with it, released
		// fail-closed: their gates were cancelled too.
		if m.approval.active {
			diagtrace.Event("approval", "close reason=run_end")
		}
		m.approval = approvalDialog{}
		m.dismissApprovalQueue()
		// The run is over: any still-open sub-agent rows are stale (their tasks ended
		// with the run), so clear the panel to reclaim its height.
		m.subagents = subagentPanel{}
		// Any card still marked running never received its end event — the run
		// was interrupted, or it ended while a tool was pending. Leaving it as
		// "Running" would promise output that will never arrive, so close it as
		// a warn (the transcript keeps the call and its partial output). The close
		// is a state change like any completion, so it also has to drop a
		// committed wrap the card renders through (invalidateCard): an
		// exploration cell that took a late member while it was already committed
		// would otherwise keep the header on `Exploring`.
		for _, card := range m.toolCards {
			card.abort()
			m.transcript.invalidateCard(card)
		}
		// An interrupt that lands before any visible assistant body text takes
		// the prompt back out of the conversation (Claude Code's pre-response
		// behavior): withdraw its transcript block, roll back the session below,
		// and restore the draft to the composer. Once any body text has arrived,
		// the interrupted prompt stays exactly as before.
		quickCancel := wasInterrupted && !responded && !m.sideRun && !m.goalRun && draft != nil
		rollbackTurn := quickCancel && m.session != nil
		if quickCancel {
			m.transcript.removeUserBlock(draft.blockIndex, draft.prompt)
		}
		m.relayout()
		// One settlement line, decided here rather than by which events happened
		// to survive the cancellation: an interrupt reports the same way whether
		// the aborting turn-end reached the UI before the cancel did or not.
		//
		// The multiplexer hears the same verdict: a run that stopped on an
		// error is not a finished turn, and an interrupt is a person's own
		// choice rather than a failure, so neither claims golder finished its
		// work.
		interrupted := wasInterrupted || errors.Is(msg.err, context.Canceled)
		if interrupted && !m.quitArmedAt.IsZero() {
			// Keep the second Ctrl+C reachable after a long unwind: the arm
			// starts counting from the run's settlement, not from the press.
			m.quitArmedAt = time.Now()
		}
		if interrupted || msg.err != nil {
			m.browserUI.waitSession, m.browserUI.ready = "", false
		}
		if m.session != nil {
			m.session.hostTurnEnd(msg.err != nil && !interrupted)
		}
		switch {
		case interrupted:
			if !noticePrinted {
				m.transcript.addSystem(ui.InterruptNotice)
			}
		case msg.err != nil:
			m.transcript.addSystem("Run ended: " + msg.err.Error())
		}
		var footer string
		var stamped agentcore.AssistantMessage
		var stampedOK bool
		if !interrupted && msg.err == nil && !m.sideRun && !m.spinner.start.IsZero() {
			completedAt := time.Now()
			duration := completedAt.Sub(m.spinner.start)
			if duration < 0 {
				duration = 0
			}
			pricing, priced := m.runModelCost()
			cost := 0.0
			if priced {
				cost = m.runUsage.costUSD(pricing)
			}
			footer = completedRunFooter(m.runHadWork, m.spinner.start, completedAt, m.runUsage, m.runGeneration, cost, priced)
			if m.session != nil && m.session.agentCtx != nil && duration > 0 {
				if m.runHadWork {
					if workedMsg, ok := stampTurnFooter(m.session.agentCtx.Messages, completedAt, duration); ok {
						stamped, stampedOK = workedMsg, true
					}
				}
				stats := newTurnStats(duration, m.runGeneration, m.runUsage, cost, priced)
				if statsMsg, ok := stampTurnStats(m.session.agentCtx.Messages, stats); ok {
					stamped, stampedOK = statsMsg, true
				}
			}
		}
		// Persist the turn's new messages as a branch so the conversation survives
		// exit and can be resumed (FR-16). This is race-free: the pump goroutine
		// owns agentCtx.Messages during the run and only sends runEndMsg after
		// DrainStream returns (loop done), so no goroutine is still writing the
		// context when persist reads it here on the tea goroutine. A save failure
		// is surfaced but non-fatal.
		if m.session != nil {
			// The run is fully drained (runEndMsg is sent last), so no gate
			// can publish another note into this run's channel: drop the
			// handler before the next run installs its own. The approval
			// channel goes with it: while it points at a dead run channel a
			// gate firing outside a run would park forever waiting for a UI
			// that is no longer pumping; nil makes confirmApproval fail closed
			// instead.
			if m.session.notes != nil {
				m.session.notes.Set(nil)
			}
			m.session.approvalCh = nil
			rolledBack := false
			if rollbackTurn {
				// Undo the prompt before merging any `!` records that settled
				// during the run: rollbackPreTurn restores the pre-turn context
				// snapshot, so those records must be appended after it.
				if err := m.session.rollbackPreTurn(); err != nil {
					m.transcript.addSystem("Session save failed: " + err.Error())
				}
				rolledBack = true
			}
			// Any `!` command that settled mid-run belongs to the main
			// conversation: merge its record before persist so this turn's
			// branch carries it (and the run goroutine, which owned the
			// context during the run, is done writing).
			m.session.mergePendingUserShell()
			if m.sideRun {
				// A /btw side run never touches the main conversation or disk.
				m.transcript.addSystem("(end of side thread — the main conversation is unchanged)")
			} else {
				if err := m.session.persist(); err != nil {
					m.transcript.addSystem("Session save failed: " + err.Error())
				}
				if stampedOK {
					m.session.updateTurnFooter(stamped)
				}
				// Group this turn's file mutations into a rewind restore point.
				if !rolledBack {
					m.session.commitRewindPoint()
				}
				if m.goalRun {
					// An interrupted goal stays resumable: mark it paused before
					// reporting, mirroring the REPL's interrupt handling.
					if msg.err != nil {
						if m.session.Goal().Snapshot().Status == agenttool.GoalActive {
							m.session.Goal().SetStatus(agenttool.GoalPaused)
						}
					}
					var buf bytes.Buffer
					goalpkg.RenderOutcome(&buf, m.session.Goal().Snapshot())
					if s := strings.TrimRight(buf.String(), "\n"); s != "" {
						m.transcript.addSystem(s)
					}
				}
			}
			m.session.clearPreTurnSnapshot()
		}
		if footer != "" {
			m.transcript.addMeta(footer)
		}
		m.sideRun = false
		m.goalRun = false
		if m.computerSuggested != "" {
			suggested := m.computerSuggested
			m.computerSuggested = ""
			if interrupted || msg.err != nil {
				if m.session != nil && m.session.computerRequest != nil {
					m.session.computerRequest.Reset()
				}
			} else {
				return m.openComputerPickerFor(suggested, false)
			}
		}
		if quickCancel {
			m.restoreSubmittedDraft(draft)
		}
		// A message submitted mid-run that the loop never drained — typed after
		// its last steering pull, or queued when the run was interrupted before
		// another tool call — must not be lost. Start exactly one as the next
		// turn (codex's "interrupt & send now" / next-queued-input behavior);
		// the rest stay queued and ride the new run's steering seams.
		if next, cmd, ok := m.startQueuedSteer(); ok {
			return next, cmd
		}
		// Keep the composer ready for the next prompt (it stays focused across
		// runs now, so this is normally a no-op) and re-probe git since a run may
		// have changed the working tree.
		focus := m.input.Focus()
		git := m.requestGitRefresh(true)
		return m, tea.Batch(focus, git)

	case steerInjectedMsg:
		// The loop drained mid-run input from the steer queue and injected it
		// into the conversation: it is a real user turn now, so render the user
		// block(s) and drop them from the queued preview.
		for _, text := range msg.texts {
			m.transcript.addUser(text)
			m.remoteEcho("\n> " + text + "\n")
		}
		m.relayout()
		return m, m.pumpNext()

	case remoteInputMsg:
		// A prompt arrived from the paired browser (remote-control). Always re-issue
		// the listener so successive remote prompts keep arriving. While a run is in
		// flight the prompt is refused with a note (mirroring the local single-run
		// gate); when idle it is echoed as a user block and run — as a slash command
		// if it starts with "/", else a normal prompt.
		text := strings.TrimSpace(msg.text)
		privateOperation := m.mcpWizard != nil || m.larkWizard != nil || m.docxWizard != nil || m.providerKey != nil || m.mcpRemoval != nil || m.larkUpdate != nil || m.extensionSetupText != ""
		if m.running || privateOperation || text == "" {
			if text != "" {
				if m.running {
					m.transcript.addSystem("(remote input ignored: a run is in progress)")
				} else {
					m.transcript.addSystem("(remote input ignored: a private operation is in progress)")
				}
				m.relayout()
			}
			return m, m.waitRemoteInput()
		}
		var cmd tea.Cmd
		var next tea.Model = m
		if strings.HasPrefix(text, "/") {
			next, cmd = m.runSlash(text)
		} else {
			m.transcript.addUser(text)
			m.remoteEcho("\n> " + text + "\n")
			m.relayout()
			next, cmd = m.startPrompt(text)
		}
		m = next.(Model)
		return m, tea.Batch(cmd, m.waitRemoteInput())
	}
	return m, nil
}

// handleKey processes a key press. It resolves the keys the shell owns —
// two-stage interrupt/quit, prompt submit, transcript scrolling — and delegates
// everything else (character entry, in-buffer cursor movement, Shift+Enter
// newline) to the input editor while idle. Keys are matched via KeyPressMsg
// .String() so the mapping is terminal-independent.
func (m Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "ctrl+c" || msg.String() == "esc" {
		m.browserUI.waitSession, m.browserUI.ready = "", false
		// Record action/state only, never the key text or draft/selection content.
		diagtrace.Event("interrupt", "received running=%t approval=%t selection=%t draft=%t session_op=%t menu=%t", m.running, m.approval.active, !m.sel.empty(), m.input.Value() != "", m.sessionOpCancel != nil, m.menu.active)
	}
	// Ctrl+Z suspends the whole program into the shell's job control (fg brings
	// it back), exactly like codex and every other terminal UI: bubbletea
	// releases the terminal, raises SIGTSTP, and repaints on resume. It works in
	// every state — mid-run, mid-dialog — because suspension is the user's
	// emergency brake, not an app-level action.
	if msg.String() == "ctrl+z" {
		return m, tea.Suspend
	}
	if m.mcpOAuth != nil {
		return m.handleMCPAuthorizationKey(msg)
	}
	if m.mcpWizard != nil {
		return m.handleMCPWizardKey(msg)
	}
	if m.larkWizard != nil {
		return m.handleLarkWizardKey(msg)
	}
	if m.docxWizard != nil {
		return m.handleDocxInstallKey(msg)
	}
	if m.providerKey != nil {
		return m.handleProviderKeyKey(msg)
	}
	// A pending tool-call approval owns every key except Ctrl+C: the decision
	// must not be dismissed or answered accidentally, and typing behind it
	// would be lost input anyway once the dialog closes. Ctrl+C stays the
	// shell's hard interrupt so a pending dialog can never dead-lock the
	// keyboard; cancelling the run resolves the dialog fail-closed.
	if m.approval.active {
		if m.approval.kind == "choice" && m.approval.choiceTyping && (msg.String() == "ctrl+v" || msg.String() == "super+v") {
			return m, tea.ReadClipboard
		}
		if m.approvalKey(msg.String(), msg.Text) {
			m.relayout()
			return m, nil
		}
	}
	if !m.approval.active && m.background.open {
		return m.backgroundKey(msg)
	}
	if !m.approval.active && !m.pendingTrust && msg.String() == "f6" && m.session != nil && m.session.swarm != nil &&
		!m.resume.pending && m.histSearch == nil && m.pasteEdit == nil && !m.menu.active && !m.fileMenu.active && !m.privateOperation() {
		m.openNextSwarmReview()
		m.relayout()
		return m, nil
	}
	if !m.approval.active && !m.pendingTrust && msg.String() == "f7" && m.session != nil && m.session.swarm != nil &&
		!m.resume.pending && m.histSearch == nil && m.pasteEdit == nil && !m.menu.active && !m.fileMenu.active && !m.privateOperation() {
		m.clearSelection()
		m.swarm.open = true
		return m, nil
	}
	if !m.approval.active && msg.String() == "f8" && m.histSearch == nil && m.pasteEdit == nil && !m.privateOperation() && (m.height <= 0 || m.height >= 8) {
		m.background.open = true
		m.menu.close()
		m.fileMenu.close()
		m.relayout()
		return m, nil
	}
	// An active Ctrl+R search owns every key until accepted or cancelled:
	// printable keys edit the query, Ctrl+R/↑ and Ctrl+S/↓ walk matches, Enter
	// accepts the preview, Esc/Ctrl+C restores the pre-search draft. Routing
	// here — before the quit keys and the composer — keeps the search from
	// leaking characters into the buffer or firing other bindings.
	if m.histSearch != nil {
		return m.handleHistorySearchKey(msg)
	}
	// Ctrl+G editing owns every key but the global suspend above: Enter/Ctrl+G
	// save, Esc/Ctrl+C cancel, and everything else is ordinary textarea editing
	// so the body can be changed with the same keys as the composer.
	if m.pasteEdit != nil {
		return m.handlePasteEditKey(msg)
	}
	// An open paste preview owns Esc and the scroll keys while it is up: Esc
	// closes it (a second Esc reaches the interrupt/quit arm as usual), PgUp/PgDn
	// page the body, and ↑/↓ move it a line at a time. Everything else — typing,
	// submit — keeps working, so the preview is a reading aid rather than a mode.
	//
	// The arrows are taken on purpose. While a preview is open the user's
	// attention is on the body, and ↑ in an idle composer means "recall the
	// previous prompt" — which REPLACES the draft, taking the paste token with
	// it and closing the preview. Reading a paste must not be one keystroke away
	// from destroying it. Esc gives the arrows back to the composer.
	//
	// The modifier-tolerant spellings (shift+↑/↓, shift+PgUp/PgDn) are here
	// because a terminal may report the same physical key with shift folded in
	// (measured through a multiplexer: shift+↑ arrives as its own key), and a
	// reader pressing PageDown should get a page, not silence. The slash menu
	// wins the slot when it is open (it is the composer's own popup and Esc
	// belongs to it).
	if m.pastePreview != nil && !m.menu.active && !m.fileMenu.active {
		switch msg.String() {
		case "esc":
			m.pastePreview = nil
			m.relayout()
			return m, nil
		case "pgup", "shift+pgup":
			m = m.scrollPastePreview(-1, pastePreviewMaxRows(m.height))
			m.relayout()
			return m, nil
		case "pgdown", "shift+pgdown":
			m = m.scrollPastePreview(1, pastePreviewMaxRows(m.height))
			m.relayout()
			return m, nil
		case "up", "shift+up":
			m = m.scrollPastePreview(-1, 1)
			m.relayout()
			return m, nil
		case "down", "shift+down":
			m = m.scrollPastePreview(1, 1)
			m.relayout()
			return m, nil
		}
	}
	// With the autocomplete popup open, the arrow / Tab / Esc keys drive the menu
	// instead of the transcript or textarea (FR-15). Enter is left to the main
	// switch below, which routes through submit → runSlash so the selected/typed
	// command runs. These are matched via KeyPressMsg.String() so the mapping is
	// terminal-independent. The popup works mid-run like it does when idle: it
	// opens on a "/prefix" the user is typing, and most commands are meaningful
	// then (a model switch, /permissions, the /status family) — the ones that
	// would disturb the run refuse themselves in runSlash.
	if m.fileMenu.active {
		switch msg.String() {
		case "up", "ctrl+p":
			m.fileMenu.moveUp()
			m.relayout()
			return m, nil
		case "down", "ctrl+n":
			m.fileMenu.moveDown()
			m.relayout()
			return m, nil
		case "tab":
			// Tab is the "insert this path" gesture; with no match there is
			// nothing to complete and the key is consumed so it cannot fall
			// through to slash completion.
			if next, ok := m.insertFileSelection(); ok {
				return next, nil
			}
			return m, nil
		case "enter":
			// Enter inserts the highlighted path. With no match it closes the
			// popup and falls through to the normal submit path, matching
			// codex: a bare "@" with no file selected is still submit-able.
			if next, ok := m.insertFileSelection(); ok {
				return next, nil
			}
			m.fileMenu.close()
			m.relayout()
		case "esc", "ctrl+c":
			m.fileMenu.dismiss()
			m.relayout()
			return m, nil
		}
	}

	if m.menu.active {
		switch msg.String() {
		case "up":
			m.menu.moveUp()
			return m, nil
		case "down":
			m.menu.moveDown()
			return m, nil
		case "tab":
			m = m.completeSlash()
			m.relayout()
			return m, nil
		case "d":
			// The pickers' second verb: make the highlighted row the default
			// for NEW sessions. Guarded to picker mode, because "d" is otherwise
			// an ordinary character (it filters the command list); falling out
			// of the switch leaves it for the composer.
			if m.menu.picking() {
				switch m.menu.pickKind {
				case "provider":
					return m.setPickerDefaultProvider()
				case "model":
					return m.setPickerDefaultModel()
				case "model-level":
					return m.setPickerDefaultLevel()
				}
			}
		case "r", "R":
			// Force a live catalog refresh even when the cache is fresh. Only
			// the model picker owns this key; in the slash menu and other
			// pickers it keeps its normal behavior.
			if m.menu.picking() && m.menu.pickKind == "model" {
				return m.refreshModelPicker()
			}
		case "esc", "ctrl+c":
			// Ctrl+C is the shell's way out of a prompt, so with the popup or a
			// picker open it closes that first — exactly like Esc. Without this it
			// fell through to the global Ctrl+C, which with an empty composer arms
			// the quit (a picker is opened by a submitted command, so the box is
			// empty by then), leaving a selection box only Esc could dismiss and a
			// second press that quit the program outright.
			if (m.menu.pickKind == "computer-application" || m.menu.pickKind == "computer-target" || m.menu.pickKind == "computer-grant") && m.session != nil {
				m.session.cancelComputerSetup()
			}
			if m.menu.popPicker() {
				m.relayout()
				return m, nil
			}
			m.menu.close()
			m.relayout()
			return m, nil
		case "enter":
			return m.submitSlashSelected()
		}
	}

	// While a sub-agent run is streaming, the composer is disabled (no typing until
	// the run ends), so ↑/↓ drive a selection cursor over the live sub-agent status
	// rows and Enter expands the selected row to show its accumulated output inline.
	// Esc is the one-key escape back to the composer: with a row selected it drops
	// the selection AND re-focuses the input box in a single press, so arrowing into
	// the panel is never a trap. With no selection Esc falls through to its
	// two-stage interrupt role below. The Value()=="" guard is a safety net for the
	// rare case where text reached the buffer (e.g. a paste): then arrows edit the
	// buffer rather than the panel.
	if m.running && m.subagents.active() > 0 && m.input.Value() == "" {
		switch msg.String() {
		case "up":
			m.subagents.selectUp()
			m.relayout()
			return m, nil
		case "down":
			m.subagents.selectDown()
			m.relayout()
			return m, nil
		case "enter":
			m.subagents.toggleExpand()
			m.relayout()
			return m, nil
		case "esc":
			if m.subagents.hasSelection() {
				m.subagents.clearSelection()
				focus := m.input.Focus()
				m.relayout()
				return m, focus
			}
		}
	}

	// Some terminals encode the newline gestures in shapes the textarea's key
	// bindings do not spell. Shift+Enter sent with associated text decodes with
	// Text "\r" and String() "\r"; xterm modifyOtherKeys encodes Ctrl+J as key
	// code 10, whose String() is "ctrl+\n". Both are the gesture the user made,
	// so normalize them to the binding the editor knows instead of letting them
	// fall through as unhandled keys (the "nothing happens" case).
	if newlineKey(msg) {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
		m.menu.refresh(m.input.Value(), m.slash)
		if fileCmd := m.refreshFileMenu(); fileCmd != nil {
			cmd = tea.Batch(cmd, fileCmd)
		}
		m.relayout()
		return m, cmd
	}

	switch msg.String() {
	case "ctrl+c":
		// Ctrl+C copies the current mouse selection when there is one (over OSC52),
		// clearing it afterward. With no selection, a non-empty composer is
		// discarded first — like a shell — so a half-typed prompt is never lost to
		// the quit arm and the interrupt/quit path only runs on an empty box. That
		// holds mid-run too: the box can hold a recalled history entry or a
		// steering draft, and neither is a request to stop the run. Esc, or a
		// second press, is the interrupt. Copying works even mid-run, so grabbing
		// streamed output never interrupts the run.
		if text, ok := m.copyMouseSelection(); ok {
			if text != "" {
				return m, tea.SetClipboard(text)
			}
			return m, nil
		}
		if m.input.Value() != "" {
			// The shell-like first stage: discard the draft and say so. Mid-run
			// the acknowledgement also names the interrupt key, because the run
			// is still going and the press may well have been aimed at it.
			m = m.clearDraft()
			notice := ui.DraftDiscardedNotice
			if m.running {
				notice = ui.DraftDiscardedRunningNotice
			}
			m.transcript.addSystem(notice)
			return m, nil
		}
		return m.interruptOrQuit("ctrl+c")
	case "super+c":
		// Cmd+C on macOS is the platform-standard copy: copy the mouse selection
		// when there is one (clearing it), else the whole input buffer. Unlike
		// Ctrl+C it never interrupts/quits — Cmd+C means "copy" on macOS. Most
		// terminals intercept Cmd+C for their own native copy and never deliver it
		// here; this branch serves terminals that forward the Super modifier.
		if text, ok := m.copyMouseSelection(); ok {
			if text != "" {
				return m, tea.SetClipboard(text)
			}
			return m, nil
		}
		if !m.running {
			if v := m.input.Value(); v != "" {
				return m, tea.SetClipboard(v)
			}
		}
		return m, nil
	case "esc":
		return m.interruptOrQuit("esc")
	case "ctrl+t":
		// Toggle the most-recent tool card between its one-line summary and the
		// full detail, then re-flow so the change shows inline (#389, codex
		// parity: ctrl+t expands collapsed output). When that card was coalesced
		// into an exploration group, the group is what toggles: it owns the
		// rendered cell, so expanding the card alone would change nothing.
		if m.lastToolCard != nil {
			if g := m.transcript.groupOf(m.lastToolCard); g != nil {
				m.transcript.toggleGroupExpanded(g)
			} else {
				m.transcript.toggleCardExpanded(m.lastToolCard)
			}
			m.transcript.reflow()
		}
		return m, nil
	case "ctrl+o":
		// Read a collapsed paste without submitting it: the rows appear inside
		// the composer's frame, under the draft (see pastepreview.go).
		return m.togglePastePreview()
	case "ctrl+r":
		// Open shell-style reverse history search over this and earlier
		// sessions' prompts (the global history file). Idle only: the composer
		// is disabled mid-run, so there is no draft to search from.
		if !m.running {
			return m.beginHistorySearch()
		}
		return m, nil
	case "ctrl+d":
		// Ctrl+D quits only when idle; mid-run it is ignored so a run is never
		// dropped by a stray EOF key.
		m.traceExit("ctrl_d", !m.running)
		if !m.running {
			m.shutdownRemote()
			m.quitting = true
			return m, tea.Quit
		}
		return m, nil
	case "ctrl+g":
		// Edit the paste the caret/preview is on, or the newest one in the draft.
		// Enter or a second Ctrl+G saves; Esc/Ctrl+C restores the draft.
		return m.beginPasteEdit()
	case "enter":
		// Enter submits the composed buffer (FR-13); while a run is in flight it
		// queues the message for mid-run delivery instead (see submit). Shift+Enter
		// inserts a newline (rebound in newInput) so the editor is a true multi-line
		// composer; when the slash menu is open, Enter runs the highlighted command
		// (handled above), so this branch is only reached with the menu closed.
		// Submit is Enter's only job: the jump key is Ctrl+E (see below).
		return m.submit()
	case "ctrl+e":
		// Ctrl+E is the jump-to-live-tail key, and it deliberately works with a
		// draft in the composer too: having scrolled up mid-typing is exactly when
		// the jump is needed, and a half-written prompt must not stand in its way
		// (pressing it clears nothing). "Scrolled away from the bottom" is the
		// condition, not "new lines arrived", so the key works even in the moment
		// before fresh output lands. While already at the bottom there is nothing
		// to jump to, so the key falls through to the textarea, where it keeps its
		// readline meaning (move the caret to the end of the line).
		if !m.transcript.follow {
			m.transcript.jumpToBottom()
			m.clearUnseenNotice()
			return m, nil
		}
	case "ctrl+l":
		// Ctrl+L jumps to the newest todo card and centers it. Reading a long
		// transcript to find the plan is the one thing Ctrl+E cannot help with:
		// the plan sits above the live tail, and it may still be running.
		if !m.transcript.focusLatestTodo() {
			// No todo card yet: leave the editor alone rather than swallowing the
			// key for nothing.
			break
		}
		m.clearUnseenNotice()
		return m, tea.Batch(m.armUnseenWatch(), m.armSeedMore())
	case "pgup", "pgdown":
		// Page scrolling reaches the transcript viewport whether idle or running,
		// so history stays readable while a run streams. A content-anchored
		// selection survives it untouched (same rule as the wheel handler);
		// a below-transcript one is dropped. Line-oriented keys (up / down /
		// home / end) belong to the multi-line editor and are delegated below.
		if m.sel.active && !m.sel.below {
			cmd := m.transcript.update(msg)
			return m, tea.Batch(cmd, m.armUnseenWatch(), m.armSeedMore())
		}
		m.sel = selection{}
		cmd := m.transcript.update(msg)
		return m, tea.Batch(cmd, m.armUnseenWatch(), m.armSeedMore())
	case "ctrl+v":
		// Explicit paste key: first try to pull an image off the clipboard (Claude
		// Code-style image paste); the reply arrives as clipboardImageMsg and, when
		// no image is present, falls back to an OSC52 text read (tea.ClipboardMsg).
		// This is intercepted before textarea so its own Ctrl+V binding — which reads
		// via an external process and returns an unexported message the model can't
		// route — is bypassed. Works mid-run like typing does. The common Cmd+V path
		// does not reach here; it arrives as a bracketed tea.PasteMsg handled in Update.
		return m, readClipboardImage
	case "super+v":
		// Cmd+V on macOS is the platform-standard paste. Most terminals turn it
		// into a bracketed paste (tea.PasteMsg, handled in Update); this branch
		// covers terminals that instead forward the Super modifier as a key. Try an
		// image read first, falling back to an OSC52 text read when none is present.
		return m, readClipboardImage
	case "ctrl+y":
		// Copy: the editor has no text selection, so this copies the whole buffer
		// to the system clipboard over OSC52. A no-op on an empty buffer.
		if v := m.input.Value(); v != "" {
			return m, tea.SetClipboard(v)
		}
		return m, nil
	}

	// Everything else edits the composer, idle or mid-run: typing stays enabled
	// while a run streams so a steering message can be composed and queued
	// (submit handles the running case). textarea handles CJK / emoji by rune and
	// Shift+Enter as a newline.
	// ↑/↓ walk the submitted-prompt history when the caret is at the top / bottom
	// edge of the composer, and Tab completes a slash command. Both work mid-run:
	// the composer is a live editor while a run streams (typing is enabled so a
	// steering message can be composed), and recalling what was sent earlier is
	// exactly what a long run makes you want. historyPrev/historyNext keep the
	// multi-line caret semantics themselves — a draft with the caret on an inner
	// line moves the caret instead — and the sub-agent panel above has already
	// claimed the keys when it has rows and the composer is empty.
	switch msg.String() {
	case "up":
		return m.historyPrev(msg)
	case "down":
		return m.historyNext(msg)
	case "tab":
		// History recall deliberately leaves the autocomplete popup closed,
		// so Tab is the explicit "complete this /command" gesture. Opening
		// on the current "/prefix" and completing to the highlighted
		// candidate matches what Tab does while the popup is open; a
		// non-slash buffer falls through to the textarea.
		if _, ok := slashToken(m.input.Value()); ok {
			m.menu.refresh(m.input.Value(), m.slash)
			m = m.completeSlash()
			m.relayout()
			return m, nil
		}
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	// Refresh the popup against the buffer the key produced. It is keyed on a
	// "/prefix" and no-ops while a picker owns the menu (see slashMenu.refresh),
	// so a run in flight needs no special case.
	m.menu.refresh(m.input.Value(), m.slash)
	if fileCmd := m.refreshFileMenu(); fileCmd != nil {
		cmd = tea.Batch(cmd, fileCmd)
	}
	m.relayout()
	return m, cmd
}

// newlineKey reports whether a key press is a newline gesture encoded in a
// shape the textarea's InsertNewline binding does not spell. Plain Enter has no
// modifier and is deliberately excluded (it submits).
func newlineKey(msg tea.KeyPressMsg) bool {
	switch msg.Code {
	case tea.KeyEnter:
		// Shift+Enter is the documented binding; Alt/Ctrl+Enter are the
		// protocol-free fallbacks. Matching the code and modifiers keeps
		// associated text ("\r") from turning the key into an unknown String().
		return msg.Mod&(tea.ModShift|tea.ModAlt|tea.ModCtrl) != 0
	case 10: // LF: Ctrl+J, including xterm modifyOtherKeys' code-10 encoding
		return msg.Mod&tea.ModCtrl != 0 || msg.Mod == 0
	case 'j':
		return msg.Mod&tea.ModCtrl != 0
	}
	return false
}

// submit starts a run for the current buffer: it appends the user block, clears
// and blurs the editor, flips to running, and — when a run starter is wired —
// returns the first pump Cmd. With no starter (pre-#392) it records the prompt
// and a system note without launching anything, and leaves the editor ready for
// the next line.
func (m Model) submit() (tea.Model, tea.Cmd) {
	if m.approval.active {
		return m, nil
	}
	prompt := strings.TrimSpace(m.expandImages(m.expandPastes(m.input.Value())))
	if prompt == "" {
		return m, nil
	}
	if next, cmd, handled := m.browserConfirmation(prompt); handled {
		model := next.(Model)
		model.input.Clear()
		return model, cmd
	}
	if (m.remoteStarting || m.session != nil && m.session.remote != nil && m.session.remote.pairing) && prompt != "/remote-control" && !strings.HasPrefix(prompt, "/remote-control ") {
		m.transcript.addSystem("Finish or cancel remote pairing before starting another operation.")
		return m, nil
	}
	// A "!command" line is the passthrough escape hatch (codex parity): it runs
	// locally — no model call, no approval, no sandbox — and is never sent to the
	// agent. It is placed before the mid-run queue on purpose: unlike a prompt,
	// it does not steer the run, it runs side by side with it (its settled
	// record joins the conversation when the run drains).
	if strings.HasPrefix(prompt, "!") {
		return m.submitUserShell(prompt)
	}
	// A "/name ..." line is a slash-command invocation, never a model prompt, so
	// it is resolved here whether or not a run is in flight — queueMidRun is for
	// steering text, and a command queued as prose would reach the model as
	// literal text. Commands that would disturb the run guard themselves (see
	// runSlash), and one that would start a second run is refused there with the
	// buffer kept.
	if strings.HasPrefix(prompt, "/") {
		return m.submitSlash(prompt)
	}
	// Mid-run Enter queues the message instead of starting a run: the loop's
	// steering seams deliver it after the next tool execution (or when the turn
	// settles), so a streaming run can be steered without interrupting it.
	if m.running {
		return m.queueMidRun(prompt)
	}
	// Record the input into the browse history, then exit browse mode. The
	// EXPANDED prompt is stored (not the raw text with "[Pasted text #N]"
	// placeholders): the paste bodies and image paths are dropped right after
	// submit, so a recalled placeholder could never be re-expanded and would be
	// sent literally.
	m.recordHistory(prompt)
	draft := &submittedDraft{
		raw:        m.input.Value(),
		prompt:     prompt,
		pastes:     cloneDraftMap(m.pastes),
		images:     cloneDraftMap(m.images),
		blockIndex: len(m.transcript.blocks),
	}
	// The placeholders have been expanded into the prompt, so the stored paste
	// bodies and image paths are consumed; drop them (the id counters keep climbing).
	m.pastes = make(map[int]string)
	m.images = make(map[int]string)
	m.pastePreview = nil
	m.pasteEdit = nil
	m.transcript.addUser(prompt)
	m.remoteEcho("\n> " + prompt + "\n")
	m.input.Clear()
	m.menu.close()
	m.fileMenu.close()
	m.relayout()
	return m.startPromptWithDraft(prompt, nil, draft)
}

// submitSlash resolves a "/name ..." line against the shared registry (same as
// the REPL) instead of sending it to the agent verbatim. It is the one submit
// path a run in flight does not divert to the steer queue: slash lines are
// commands, and queuing one would deliver it to the model as literal prose.
// Whether a given command may actually run mid-run is decided in runSlash,
// which is also where the refusal keeps the buffer so the line can be run after
// an interrupt.
func (m Model) submitSlash(line string) (tea.Model, tea.Cmd) {
	// Record the input into the browse history. The EXPANDED line is stored (not
	// the raw text with "[Pasted text #N]" placeholders): the paste bodies and
	// image paths are dropped right after submit, so a recalled placeholder could
	// never be re-expanded and would be sent literally.
	m.recordHistory(line)
	// The placeholders have been expanded into the line, so the stored paste
	// bodies and image paths are consumed; drop them (the id counters keep climbing).
	m.pastes = make(map[int]string)
	m.images = make(map[int]string)
	m.pastePreview = nil
	m.pasteEdit = nil
	return m.runSlash(line)
}

// queueMidRun appends a message typed while a run is in flight to the steer
// queue. The message shows up in the queued-messages preview above the composer
// (not in the transcript yet — the user block is added when the loop actually
// injects it, via steerInjectedMsg), is recorded for ↑ recall, and the composer
// is cleared so the next message can be typed. Only prompts reach it: submit
// routes "/name ..." lines to submitSlash first.
func (m Model) queueMidRun(prompt string) (tea.Model, tea.Cmd) {
	m.recordHistory(prompt)
	// The placeholders have been expanded into the queued prompt, so the stored
	// paste bodies and image paths are consumed; drop them (ids keep climbing).
	m.pastes = make(map[int]string)
	m.images = make(map[int]string)
	m.pastePreview = nil
	m.pasteEdit = nil
	if m.steerQ == nil {
		m.steerQ = &steerQueue{}
	}
	m.steerQ.push(prompt)
	m.input.Clear()
	m.menu.close()
	m.fileMenu.close()
	m.relayout()
	return m, nil
}

// completeSlash fills the buffer with the highlighted candidate's "/name " so the
// user can go on to type arguments; the trailing space ends name-completion, so
// the refresh closes the popup. It is the Tab action while the menu is open.
func (m Model) completeSlash() Model {
	m.traceCompletion("begin")
	if m.menu.picking() {
		m.traceCompletion("skip_picker")
		return m
	}
	if c, ok := m.menu.current(); ok {
		m.traceCompletion("apply")
		m.input.SetValue("/" + c.Name + " ")
		m.menu.refresh(m.input.Value(), m.slash)
	}
	m.traceCompletion("end")
	return m
}

// submitSlashSelected runs the command the popup highlights (Enter while the
// menu is open). Navigating with the arrows then pressing Enter runs the
// selected command even if the typed prefix is shorter; with no selection it
// falls back to the raw buffer so a fully-typed "/name" still runs.
func (m Model) submitSlashSelected() (tea.Model, tea.Cmd) {
	if m.menu.picking() {
		kind := m.menu.pickKind
		if kind == "" {
			kind = "model"
		}
		item, ok := m.menu.pickCurrent()
		if kind == "computer-application" && ok {
			return m.chooseComputerApplication(item)
		}
		if kind == "computer-target" && ok {
			return m.chooseComputerTarget(item)
		}
		if kind == "computer-grant" && ok {
			return m.chooseComputerGrant(item)
		}
		if kind == "extensions" && ok {
			return m.chooseExtension(item)
		}
		if kind == "update" && ok {
			return m.chooseUpdate(item)
		}
		if kind == "proxy" && ok {
			m.menu.close()
			m.input.Clear()
			if item == "url" {
				m.input.SetValue("/proxy url ")
				m.relayout()
				return m, nil
			}
			out, err := m.slash.ResolveOutcome("/proxy " + item)
			if err != nil {
				m.transcript.addSystem("proxy: " + err.Error())
			} else {
				m.transcript.addSystem(out.Message)
			}
			return m.reopenProxyPicker(strings.Fields(item)[0], false)
		}
		if kind == "provider-action" && ok {
			name := m.menu.pickProvider
			m.menu.close()
			m.input.Clear()
			if item == "edit" {
				return m.openProviderEditWizard(name)
			}
			if m.live != nil && m.live.ProviderName == name {
				m.relayout()
				return m, nil
			}
			m.recordHistory("/provider " + name)
			return m.runSlash("/provider " + name)
		}
		if kind == "provider" && ok && m.session != nil {
			if spec, found := provider.LookupProviderSpec(item); found && !spec.DecisionOnly {
				if len(spec.EnvVars) > 0 && !prompts.CredentialAvailable(m.session.creds, spec.Name) {
					return m.openProviderKeyWizard(spec.Name, m.live != nil && m.live.ProviderName != spec.Name)
				}
				return m.openProviderActionPicker(spec.Name)
			}
		}
		// Stage 1 of the /model flow: after the model, pick its reasoning level
		// when the catalog (or the family fallback) says it has one — the
		// codex-style two-step. The switch itself runs at stage 2 so Esc on the
		// level picker leaves the live model untouched.
		if kind == "model" && ok && m.live != nil {
			if levels := provider.ReasoningLevels(m.live.ProviderName, item); len(levels) > 0 {
				m.menu.openLevelPicker(item, levels, m.live.ThinkingLevel,
					prompts.DefaultThinkingLevelForProviderModel(m.live.ProviderName, item))
				m.transcript.addSystem(fmt.Sprintf("Select a reasoning level for %s (↑↓ + Enter, d sets the default, Esc goes back):", item))
				m.relayout()
				return m, nil
			}
		}
		// Stage 2: run the switch and the level as one /model <id> <level>.
		if kind == "model-level" && ok {
			model := m.menu.pickModel
			if m.menu.pickDefault {
				// The model picker's `d` flow: save model + level as the
				// default without moving this session.
				m.menu.close()
				m.input.Clear()
				m.transcript.addSystem(prompts.SetDefaultModelText(model, agentcore.ThinkingLevel(item), m.live))
				return m.reopenModelPickerKeeping(model)
			}
			m.menu.close()
			m.input.Clear()
			m.relayout()
			if model == "" {
				return m, nil
			}
			line := "/model " + model + " " + item
			m.recordHistory(line)
			return m.runSlash(line)
		}
		// Sandbox writable paths: Enter on a path revokes it (and rebuilds the
		// picker so the list reflects the removal); the Add row hands the
		// composer "/boundary writable add " for typing the path.
		if kind == "boundary-writable" && ok {
			m.menu.close()
			m.input.Clear()
			if item == writableAddPick {
				m.input.SetValue("/boundary writable add ")
				m.relayout()
				return m, nil
			}
			res, err := cli.RemoveWritablePath(item)
			if err != nil {
				m.transcript.addSystem("boundary: " + err.Error())
				return m.reopenWritablePathsPicker(false)
			}
			msg := "Revoked " + cli.DisplayHomePath(res.Path) + " for this session"
			if res.WasRemembered {
				msg += ", forgotten (grants.json)"
			}
			m.transcript.addSystem(msg + ".")
			return m.reopenWritablePathsPicker(false)
		}
		if item, ok := m.menu.pickCurrent(); ok {
			m.menu.close()
			m.input.Clear()
			m.relayout()
			m.recordHistory("/" + kind + " " + item)
			return m.runSlash("/" + kind + " " + item)
		}
		m.menu.close()
		m.relayout()
		return m, nil
	}
	line := strings.TrimSpace(m.input.Value())
	if c, ok := m.menu.current(); ok {
		line = "/" + c.Name
	}
	m.recordHistory(line)
	return m.runSlash(line)
}

// runSlash resolves a slash-command line against the shared registry and folds
// its outcome into the transcript, mirroring the REPL's dispatch: the invocation
// is echoed as a user block; an action command's status (e.g. /help, /model)
// renders as a system block; a prompt/skill command's expanded text starts a
// run; a hybrid (plugin) command shows its notifications then runs its prompt.
// An unknown command surfaces the resolver error as a system block.
func (m Model) runSlash(line string) (tea.Model, tea.Cmd) {
	if (m.remoteStarting || m.session != nil && m.session.remote != nil && m.session.remote.pairing) && line != "/remote-control" && !strings.HasPrefix(line, "/remote-control ") {
		m.transcript.addSystem("Finish or cancel remote pairing before starting another operation.")
		return m, nil
	}
	if line == "/swarm" {
		return m.openSwarm()
	}
	if line == "/swarm on" || line == "/swarm off" {
		return m.setSwarmMode(line == "/swarm on")
	}
	if line == "/bg" {
		if m.height > 0 && m.height < 8 {
			m.transcript.addSystem("The background panel needs at least 8 rows.")
			return m, nil
		}
		m.input.Clear()
		m.menu.close()
		m.background.open = true
		m.relayout()
		return m, nil
	}
	// /exit terminates the TUI, mirroring the REPL loop which intercepts it
	// before slash resolution. It registers only as a no-op /help builtin, so
	// without this the registry would resolve it to an empty action.
	if line == "/exit" {
		// Quitting mid-run would abandon the turn: it is persisted when the run
		// settles, not before, so the in-flight answer would be lost — the same
		// reason Ctrl+D is ignored while running. Esc/Ctrl+C settles the run and
		// saves it, and a second press quits.
		m.traceExit("slash_exit", !m.running)
		if m.running {
			m.transcript.addSystem("Interrupt the current run first, then /exit.")
			m.relayout()
			return m, nil
		}
		m.shutdownRemote()
		m.quitting = true
		return m, tea.Quit
	}
	if line == "/update" || strings.HasPrefix(line, "/update ") {
		return m.runUpdate(line)
	}
	// /resume switches the active session in place (see runSession.switchTo).
	// A bare /resume lists recent sessions; switching mid-run is refused so an
	// in-flight run is never torn down.
	if line == "/resume" || strings.HasPrefix(line, "/resume ") {
		return m.resumeSession(strings.TrimSpace(strings.TrimPrefix(line, "/resume")))
	}
	if line == "/computer" || strings.HasPrefix(line, "/computer ") {
		return m.runComputer(line)
	}
	if extensionCommand(line) {
		kind := strings.TrimPrefix(commandToken(line), "/")
		args := strings.Fields(strings.TrimSpace(strings.TrimPrefix(line, commandToken(line))))
		if len(args) == 0 {
			return m.openExtensions(kind)
		}
		if kind != "skills" || args[0] != "use" {
			return m.runExtension(kind, args)
		}
		// /skills use produces a prompt just like /<skill-name>.
	}
	// Bare /model opens the interactive model picker (arrow keys + Enter)
	// instead of printing a text list; /model <n|id|think…> still resolves
	// through the registry below.
	if line == "/model" {
		return m.openModelPicker()
	}
	// Bare /provider opens the interactive provider picker (each row shows the
	// env vars the provider reads and whether one is set);
	// /provider <name> still resolves through the registry below.
	if line == "/provider" {
		return m.openProviderPicker()
	}
	if line == "/proxy" {
		return m.openProxyPicker("")
	}
	// Bare /permissions opens the interactive mode picker (arrow keys +
	// Enter) with the codex-style preset list and descriptions;
	// /permissions <mode> still resolves through the registry below.
	if line == "/permissions" {
		return m.openPermissionsPicker()
	}
	// /boundary writable opens the path picker. It lives under /boundary, not
	// under /permissions: the mode picker answers "how are calls graded", while
	// this list is the path consent boundary. The subcommands
	// (/boundary writable add <path>, …) resolve through the registry below,
	// whose text output is the same the REPL prints.
	if line == "/boundary writable" {
		return m.openWritablePathsPicker()
	}
	// /memory is intercepted before registry resolution (like /compact): it
	// prints the persistent-memory + infinite-context report, reading the live
	// memory store, memory root, session id, and messages that a slash Action
	// closure (string→string) cannot reach.
	if line == "/memory" || strings.HasPrefix(line, "/memory ") {
		if m.running {
			return m.refuseContextReport(line)
		}
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		var buf bytes.Buffer
		if memstatus.RunMemoryRecall(&buf, strings.TrimSpace(strings.TrimPrefix(line, "/memory")), m.session.reminders) {
			m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
			m.relayout()
			return m, nil
		}
		var store *memory.Store
		var memoryRoot, sessionID string
		var msgs agentcore.MessageList
		window := m.live.ContextWindow
		if m.session != nil {
			store = m.session.memstore
			memoryRoot = m.session.memoryRoot
			sessionID = m.session.header.ID
			msgs = m.session.agentCtx.Messages
		}
		memstatus.RunMemory(&buf, store, memoryRoot, sessionID, msgs, window, m.live.CompactionSettings())
		m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
		m.relayout()
		return m, nil
	}
	// /status is intercepted before registry resolution (like /memory): it prints
	// the shared runtime/context/project/credentials/telemetry report, which reads
	// the session's live collaborators (live config, trust manager, telemetry
	// holder, slash registry) that a slash Action closure (string→string) cannot
	// reach. The rendering lives in the shared status package so the TUI and the
	// REPL produce byte-identical output.
	if line == "/status" || strings.HasPrefix(line, "/status ") {
		if m.running {
			return m.refuseContextReport(line)
		}
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		if m.session == nil {
			m.transcript.addSystem("(status unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		var buf bytes.Buffer
		status.RunStatus(&buf, m.session)
		m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
		m.relayout()
		return m, nil
	}
	// /compact and /dream do their work off the tea loop (a summarization call or
	// the dream subprocess can take a while), so they arm the spinner and report
	// through a done message. Each replaces context or consolidates memory in
	// place — work a string→string Action closure cannot do.
	if line == "/compact" {
		return m.startSessionOp(line, "Compacting conversation", func(ctx context.Context) tea.Cmd {
			return m.session.compactCmd(ctx)
		})
	}
	// /usage asks the provider's billing endpoint what is left of the plan. It is
	// a network call, so it rides the same off-loop session-op path as /compact:
	// the spinner says what is happening and Ctrl+C cancels it.
	if line == "/usage" || strings.HasPrefix(line, "/usage ") {
		return m.startSessionOp(line, "Checking quota", func(ctx context.Context) tea.Cmd {
			return m.session.usageCmd(ctx)
		})
	}
	if line == "/dream" || strings.HasPrefix(line, "/dream ") {
		dryRun := dreamcmd.HasDryRun(line)
		return m.startSessionOp(line, "Dreaming (consolidating memory)", func(ctx context.Context) tea.Cmd {
			return m.session.dreamCmd(ctx, dryRun)
		})
	}
	// /export writes the live session to a file; it must persist the current turn
	// first so unsaved messages are included.
	if line == "/export" || strings.HasPrefix(line, "/export ") {
		return m.runExport(line)
	}
	// /import materializes a JSONL export as a fresh session and switches to it,
	// swapping the header and context in place — work a slash Action cannot do.
	if line == "/import" || strings.HasPrefix(line, "/import ") {
		return m.runImport(line)
	}
	// /clone duplicates the current conversation into a new independent session
	// and switches to it (the same branch swap /resume performs).
	if line == "/clone" {
		return m.runClone(line)
	}
	// /fork branches from before a chosen historical message: bare /fork opens a
	// picker, /fork <n> performs the branch and switches to it.
	if line == "/fork" || strings.HasPrefix(line, "/fork ") {
		return m.runFork(line)
	}
	// /tree shows the session branch tree as a picker; /tree <n> switches the
	// active branch to the n-th node and rebuilds the context from its path.
	if line == "/tree" || strings.HasPrefix(line, "/tree ") {
		return m.runTree(line)
	}
	// /rewind rolls files and the conversation back to before an earlier turn:
	// bare /rewind opens the restore-point picker, /rewind <n> performs it.
	if line == "/rewind" || strings.HasPrefix(line, "/rewind ") {
		return m.runRewind(line)
	}
	// /btw asks a side question against a copy of the conversation: the answer
	// streams into the transcript but nothing is saved or sent to the model as
	// part of the main conversation.
	if line == "/btw" || strings.HasPrefix(line, "/btw ") {
		return m.runBtw(line)
	}
	// /goal drives the autonomous goal loop: bare /goal shows status, pause and
	// clear act on the state, and an objective (or resume) starts the run
	// through the same goal package the REPL uses.
	if line == "/goal" || strings.HasPrefix(line, "/goal ") {
		return m.runGoal(line)
	}
	// /remote-control is intercepted before registry resolution (like /compact):
	// it starts/stops the secure server, which owns session state and listener
	// commands a string→string slash Action cannot hold.
	if line == "/remote-control" || strings.HasPrefix(line, "/remote-control ") {
		return m.runRemoteControl(line)
	}
	// A command that expands to a prompt starts an agent turn, and starting one
	// while a run is in flight would tear the run down — startPrompt → beginRun
	// swaps the run channel and resets the per-run card index. Those commands are
	// therefore refused mid-run, with the composer left intact so the line can be
	// run after an interrupt. The registry is asked WITHOUT resolving, so the
	// refusal lands before the invocation is echoed as a user block or the
	// composer is cleared. Commands that only inspect or adjust live state
	// (pickers, /help, /status) carry an Action and pass through; the ones that
	// rebuild the context or start a run of their own are intercepted above and
	// each guards itself.
	if m.running && m.slash != nil {
		if name, startsRun := promptCommandName(m.slash, line); startsRun {
			m.transcript.addSystem(fmt.Sprintf("(/%s starts a new run, and one is already in progress — press Esc to interrupt first)", name))
			m.relayout()
			return m, nil
		}
	}
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	m.relayout()
	if m.slash == nil {
		m.transcript.addSystem("Slash commands unavailable")
		return m, nil
	}
	outcome, err := m.slash.ResolveOutcome(line)
	if err != nil {
		m.transcript.addSystem(err.Error())
		return m, nil
	}
	if outcome.Message != "" && (outcome.SkillName == "" || strings.TrimSpace(outcome.Prompt) == "") {
		m.transcript.addSystem(outcome.Message)
	}
	// A live-state command (/model, /provider, and their `think` form) may have
	// mutated m.live; republish it so every surface that shows it reflects the
	// switch immediately.
	m.syncLiveDisplay()
	// An action command is complete once its status is shown; a hybrid with no
	// prompt (notifications only) likewise starts no run.
	if outcome.Kind == runtime.SlashAction || outcome.Prompt == "" {
		// A command that moved the model (or adopted a session) republished the
		// bar's configuration: let a changed value show itself once.
		cmd := m.startStatusReveal()
		return m, cmd
	}
	if outcome.SkillName != "" && strings.TrimSpace(outcome.Prompt) != "" {
		return m.startPromptWithSkill(outcome.Prompt, &agentcore.SkillInvocation{Name: outcome.SkillName, Command: line})
	}
	return m.startPrompt(outcome.Prompt)
}

// promptCommandName reports the command a line invokes when that command
// produces prompt text — i.e. would start an agent turn — so runSlash can
// refuse it while a run is in flight. A command that carries an Action runs a
// side effect and returns a status instead, and a hybrid (Run) is treated as
// prompt-producing because its returned prompt starts a turn. The name is
// looked up without resolving, so asking costs no side effect and the caller can
// refuse before echoing the invocation. An unknown name is not a prompt command:
// it resolves to the resolver error the generic path already reports.
func promptCommandName(reg *runtime.SlashRegistry, line string) (string, bool) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", false
	}
	name := strings.TrimPrefix(fields[0], "/")
	if name == "" {
		return "", false
	}
	c, ok := reg.Lookup(name)
	if !ok || c.Action != nil {
		return "", false
	}
	return name, true
}

// startSessionOp echoes a session operation that does its work off the tea loop
// (rebuild, compact, dream): the invocation is recorded, the spinner is armed
// and pinned to label, and the op's done message reports the outcome into the
// transcript when it lands. The op gets a cancelable context the model keeps,
// so Ctrl+C/Esc stops it exactly like an agent run — a hung summarization call
// or dream subprocess must never leave the UI locked in the running state.
func (m Model) startSessionOp(line, label string, cmd func(ctx context.Context) tea.Cmd) (tea.Model, tea.Cmd) {
	if m.running {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		m.transcript.addSystem("Interrupt the current run first, then " + commandToken(line) + ".")
		m.relayout()
		return m, nil
	}
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	if m.session == nil {
		m.transcript.addSystem("(" + strings.TrimPrefix(commandToken(line), "/") + " unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	m.spinner.begin(time.Now(), m.thinkingLabel())
	m.spinner.pin(label)
	m.running = true
	ctx, cancel := context.WithCancel(context.Background())
	m.sessionOpCancel = cancel
	m.relayout()
	return m, tea.Batch(cmd(ctx), m.tickSpinner())
}

// commandToken returns the leading "/name" token of a slash line.
func commandToken(line string) string {
	name := strings.TrimPrefix(strings.TrimSpace(line), "/")
	if i := strings.IndexAny(name, " \t"); i >= 0 {
		name = name[:i]
	}
	return "/" + name
}

// refuseContextReport declines /status and /memory while a run is in flight, and
// says why. Neither command is idle-only by design: they are refused because
// both read agentCtx.Messages, and the run goroutine owns that list until the run
// settles (see the runEndMsg handler). Reading it from the TUI goroutine mid-run
// would race the loop's own appends, and the token figures they print would be a
// moving target anyway. Nothing is lost by waiting: the status bar's context
// gauge shows the same number mid-run, because the loop reports it at every turn
// boundary. The composer keeps the line, so it can be run after an interrupt.
func (m Model) refuseContextReport(line string) (tea.Model, tea.Cmd) {
	m.transcript.addSystem("Interrupt the current run first, then " + commandToken(line) +
		": it reads the conversation the run is still writing (the status bar's context gauge already tracks it).")
	m.relayout()
	return m, nil
}

// runExport handles /export [path]: persist the live turn so unsaved messages
// are included, then write the session to path (default <session-id>.jsonl in
// the working directory; a .html extension writes a self-contained transcript).
func (m Model) runExport(line string) (tea.Model, tea.Cmd) {
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	if m.running {
		m.transcript.addSystem("Interrupt the current run first, then /export.")
		m.relayout()
		return m, nil
	}
	if m.session == nil {
		m.transcript.addSystem("(export unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	path := strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "/export")), `"`)
	if path == "" {
		path = m.session.header.ID + ".jsonl"
	}
	if err := m.session.persist(); err != nil {
		m.transcript.addSystem("export: save current session: " + err.Error())
		m.relayout()
		return m, nil
	}
	n, err := m.session.store.Export(m.session.header.ID, path)
	if err != nil {
		m.transcript.addSystem("export failed: " + err.Error())
	} else {
		m.transcript.addSystem(fmt.Sprintf("exported %d entries to %s", n, path))
	}
	m.relayout()
	return m, nil
}

// runImport handles /import <path>: materialize a JSONL export as a fresh
// independent session and switch the transcript to it.
func (m Model) runImport(line string) (tea.Model, tea.Cmd) {
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	if m.session == nil {
		m.transcript.addSystem("(import unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	if m.running {
		m.transcript.addSystem("Interrupt the current run first, then /import.")
		m.relayout()
		return m, nil
	}
	path := strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "/import")), `"`)
	if path == "" {
		m.transcript.addSystem(m.slash.UsageLine("import"))
		m.relayout()
		return m, nil
	}
	msgs, err := m.session.importSession(path)
	if err != nil {
		m.transcript.addSystem("import failed: " + err.Error())
		m.relayout()
		return m, nil
	}
	m.reseedTranscript(msgs, fmt.Sprintf("Imported session %s from %s (%d messages).", m.session.header.ID, path, len(msgs)))
	return m, nil
}

// runClone handles /clone: duplicate the current conversation at its active leaf
// into a new independent session and switch to it.
func (m Model) runClone(line string) (tea.Model, tea.Cmd) {
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	if m.session == nil {
		m.transcript.addSystem("(clone unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	if m.running {
		m.transcript.addSystem("Interrupt the current run first, then /clone.")
		m.relayout()
		return m, nil
	}
	prev := m.session.header.ID
	msgs, err := m.session.cloneSession()
	if err != nil {
		m.transcript.addSystem("clone: " + err.Error())
		m.relayout()
		return m, nil
	}
	m.reseedTranscript(msgs, fmt.Sprintf("Cloned session %s → %s (%d messages).", prev, m.session.header.ID, len(msgs)))
	return m, nil
}

// runFork handles /fork [n]: bare /fork opens the picker of historical user
// messages; /fork <n> branches from before the n-th message and switches to the
// new branch.
func (m Model) runFork(line string) (tea.Model, tea.Cmd) {
	arg := strings.TrimSpace(strings.TrimPrefix(line, "/fork"))
	if m.session == nil {
		m.transcript.addUser(line)
		m.input.Clear()
		m.transcript.addSystem("(fork unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	if m.running {
		m.transcript.addUser(line)
		m.input.Clear()
		m.transcript.addSystem("Interrupt the current run first, then /fork.")
		m.relayout()
		return m, nil
	}
	if arg == "" {
		m.input.Clear()
		m.menu.close()
		users, err := m.session.forkCandidates()
		if err != nil {
			m.transcript.addSystem("fork: " + err.Error())
			m.relayout()
			return m, nil
		}
		if len(users) == 0 {
			m.transcript.addSystem("no user messages to fork from")
			m.relayout()
			return m, nil
		}
		picks := make([]pickItem, 0, len(users))
		for n, text := range users {
			picks = append(picks, pickItem{
				Title: fmt.Sprintf("%d. %s", n+1, text),
				Value: strconv.Itoa(n + 1),
			})
		}
		m.menu.openPickerDetailed(picks, "", "fork")
		m.transcript.addSystem("Fork from which message? (↑↓ + Enter, Esc cancels)")
		m.relayout()
		return m, nil
	}
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	n, err := strconv.Atoi(arg)
	if err != nil {
		m.transcript.addSystem(fmt.Sprintf("fork: invalid selection %q — run /fork to list messages", arg))
		m.relayout()
		return m, nil
	}
	prev := m.session.header.ID
	msgs, err := m.session.forkAt(n)
	if err != nil {
		m.transcript.addSystem("fork: " + err.Error())
		m.relayout()
		return m, nil
	}
	m.reseedTranscript(msgs, fmt.Sprintf("Forked session %s → %s (%d messages).", prev, m.session.header.ID, len(msgs)))
	return m, nil
}

// runTree handles /tree [n]: bare /tree opens the branch picker; /tree <n>
// switches the active branch to the n-th node and rebuilds the context from it.
func (m Model) runTree(line string) (tea.Model, tea.Cmd) {
	arg := strings.TrimSpace(strings.TrimPrefix(line, "/tree"))
	if m.session == nil {
		m.transcript.addUser(line)
		m.input.Clear()
		m.transcript.addSystem("(tree unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	if m.running {
		m.transcript.addUser(line)
		m.input.Clear()
		m.transcript.addSystem("Interrupt the current run first, then /tree.")
		m.relayout()
		return m, nil
	}
	if arg == "" {
		m.input.Clear()
		m.menu.close()
		lines, err := m.session.treeLines()
		if err != nil {
			m.transcript.addSystem("tree: " + err.Error())
			m.relayout()
			return m, nil
		}
		if len(lines) == 0 {
			m.transcript.addSystem("session tree is empty — send a message first")
			m.relayout()
			return m, nil
		}
		picks := make([]pickItem, 0, len(lines))
		mark := ""
		for i, l := range lines {
			value := strconv.Itoa(i + 1)
			if l.Current {
				mark = value
			}
			picks = append(picks, pickItem{Title: l.Text, Value: value})
		}
		m.menu.openPickerDetailed(picks, mark, "tree")
		m.transcript.addSystem("Session tree — pick a branch to switch to (↑↓ + Enter, Esc cancels)")
		m.relayout()
		return m, nil
	}
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	n, err := strconv.Atoi(arg)
	if err != nil {
		m.transcript.addSystem(fmt.Sprintf("tree: invalid selection %q — run /tree to list nodes", arg))
		m.relayout()
		return m, nil
	}
	msgs, err := m.session.switchBranchIndex(n)
	if err != nil {
		m.transcript.addSystem("tree: " + err.Error())
		m.relayout()
		return m, nil
	}
	m.reseedTranscript(msgs, fmt.Sprintf("Switched to branch at node %d (%d messages).", n, len(msgs)))
	return m, nil
}

// runRewind handles /rewind [n]: bare /rewind opens the restore-point picker;
// /rewind <n> restores the files and conversation to before the n-th point.
func (m Model) runRewind(line string) (tea.Model, tea.Cmd) {
	arg := strings.TrimSpace(strings.TrimPrefix(line, "/rewind"))
	if m.session == nil {
		m.transcript.addUser(line)
		m.input.Clear()
		m.transcript.addSystem("(rewind unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	if m.running {
		m.transcript.addUser(line)
		m.input.Clear()
		m.transcript.addSystem("Interrupt the current run first, then /rewind.")
		m.relayout()
		return m, nil
	}
	if arg == "" {
		m.input.Clear()
		m.menu.close()
		points := m.session.rewindPoints()
		if len(points) == 0 {
			m.transcript.addUser(line)
			m.transcript.addSystem("no restore points yet — file edits create them")
			m.relayout()
			return m, nil
		}
		picks := make([]pickItem, 0, len(points))
		for i, p := range points {
			files := fmt.Sprintf("%d files", len(p.Snapshots))
			if len(p.Snapshots) == 1 {
				files = "1 file"
			}
			label := p.Label
			if label == "" {
				label = "(no prompt)"
			}
			picks = append(picks, pickItem{
				Title: fmt.Sprintf("%d. %s  %s  %s", i+1, p.Time.Local().Format(time.Kitchen), files, label),
				Value: strconv.Itoa(i + 1),
			})
		}
		m.menu.openPickerDetailed(picks, "", "rewind")
		m.transcript.addSystem("Restore points — pick one to roll files + conversation back to before it (↑↓ + Enter, Esc cancels)")
		m.relayout()
		return m, nil
	}
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	n, err := strconv.Atoi(arg)
	if err != nil {
		m.transcript.addSystem(fmt.Sprintf("rewind: invalid selection %q — run /rewind to list points", arg))
		m.relayout()
		return m, nil
	}
	if n < 1 || n > len(m.session.rewindPoints()) {
		m.transcript.addSystem(fmt.Sprintf("rewind: selection %d out of range (1..%d)", n, len(m.session.rewindPoints())))
		m.relayout()
		return m, nil
	}
	restored, warnings, msgs, err := m.session.rewindTo(n)
	if err != nil {
		m.transcript.addSystem("rewind failed: " + err.Error())
		m.relayout()
		return m, nil
	}
	notice := fmt.Sprintf("Rewound to before point %d — next prompt continues from here.", n)
	if len(restored) > 0 {
		notice += fmt.Sprintf("\nRestored %d file(s):", len(restored))
		for _, p := range restored {
			notice += "\n  " + p
		}
	} else {
		notice += "\nNo files to restore for this point."
	}
	for _, w := range warnings {
		notice += "\n  warning: " + w
	}
	m.transcript.reset()
	m.clearSelection()
	m.addSessionBanner(logoFrames)
	seedTranscript(&m.transcript, msgs)
	m.refreshContextUsage(m.session.agentCtx.Messages)
	m.transcript.addSystem(notice)
	m.logoRunning = false
	m.relayout()
	return m, nil
}

// runBtw handles /btw [question]: a question starts a side run against a copy of
// the conversation (streamed into the transcript, never persisted); a bare /btw
// replays the most recent side thread.
func (m Model) runBtw(line string) (tea.Model, tea.Cmd) {
	arg := strings.TrimSpace(strings.TrimPrefix(line, "/btw"))
	if m.session == nil {
		m.transcript.addUser(line)
		m.input.Clear()
		m.transcript.addSystem("(btw unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	if m.running {
		m.transcript.addUser(line)
		m.input.Clear()
		m.transcript.addSystem("Interrupt the current run first, then /btw.")
		m.relayout()
		return m, nil
	}
	if arg == "" {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		if m.session.lastBtw == nil {
			m.transcript.addSystem(m.slash.UsageLine("btw"))
			m.relayout()
			return m, nil
		}
		m.transcript.addSystem("Side thread (not part of the conversation):")
		seedTranscript(&m.transcript, m.session.lastBtw.Messages[m.session.lastBtwBase:])
		m.relayout()
		return m, nil
	}
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	m.transcript.addSystem("Side thread — this exchange is not saved to the conversation.")
	m.cancelPendingComputerForRun()
	ch, cmd := m.session.startBtwRun(arg)
	m.beginRun(ch)
	m.sideRun = true
	m.spinner.begin(time.Now(), m.thinkingLabel())
	m.relayout()
	return m, tea.Batch(cmd, m.tickSpinner())
}

// runGoal handles /goal [--tokens N] <objective> | pause | resume | clear: the
// state actions render immediately, while an objective (or resume) starts the
// autonomous run through the shared goal package.
func (m Model) runGoal(line string) (tea.Model, tea.Cmd) {
	args := strings.TrimSpace(strings.TrimPrefix(line, "/goal"))
	if m.session == nil {
		m.transcript.addUser(line)
		m.input.Clear()
		m.transcript.addSystem("(goal unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	if m.running {
		m.transcript.addUser(line)
		m.input.Clear()
		m.transcript.addSystem("Interrupt the current run first, then /goal.")
		m.relayout()
		return m, nil
	}
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	var buf bytes.Buffer
	startRun := false
	runLabel := ""
	switch {
	case args == "":
		goalpkg.RenderStatus(&buf, m.session.Goal())
	case args == "clear":
		m.session.Goal().Clear()
		buf.WriteString("goal cleared")
	case args == "pause":
		snap := m.session.Goal().Snapshot()
		if snap.Status != agenttool.GoalActive && snap.Status != agenttool.GoalPaused {
			buf.WriteString("no active goal to pause")
		} else {
			m.session.Goal().SetStatus(agenttool.GoalPaused)
			buf.WriteString("goal paused — run /goal resume to continue")
		}
	case args == "resume":
		snap := m.session.Goal().Snapshot()
		if snap.Status != agenttool.GoalPaused && snap.Status != agenttool.GoalBudgetLimited {
			buf.WriteString("no paused goal to resume")
		} else {
			m.session.Goal().Resume()
			fmt.Fprintf(&buf, "resuming goal: %s", ui.OneLine(snap.Objective))
			startRun = true
			runLabel = "goal resume"
		}
	default:
		objective, budget, err := goalpkg.ParseObjective(args)
		if err != nil {
			buf.WriteString("golder: " + err.Error())
		} else if strings.TrimSpace(objective) == "" {
			buf.WriteString(m.slash.UsageLine("goal"))
		} else {
			goalpkg.Start(m.session.Goal(), objective, budget)
			if budget > 0 {
				fmt.Fprintf(&buf, "goal set (token budget %d): %s", budget, ui.OneLine(objective))
			} else {
				fmt.Fprintf(&buf, "goal set: %s", ui.OneLine(objective))
			}
			startRun = true
			runLabel = "goal: " + ui.OneLine(objective)
		}
	}
	if s := strings.TrimRight(buf.String(), "\n"); s != "" {
		m.transcript.addSystem(s)
	}
	if !startRun {
		m.relayout()
		return m, nil
	}
	m.cancelPendingComputerForRun()
	ch, cmd := m.session.startGoalRun(runLabel)
	m.beginRun(ch)
	m.goalRun = true
	m.spinner.begin(time.Now(), m.thinkingLabel())
	m.relayout()
	return m, tea.Batch(cmd, m.tickSpinner())
}

// reseedTranscript rebuilds the display from the freshly adopted branch's raw
// history, not the model window: the banner, turns, and a one-line notice. The banner
// is drawn from the live config and the bar is republished with it, so a
// session adopted mid-flight (/clone, /fork, /import, a branch switch) is
// described by the same provider/model the next turn will run on.
func (m *Model) reseedTranscript(history []agentcore.Message, notice string) {
	m.transcript.reset()
	m.clearSelection()
	m.addSessionBanner(logoFrames)
	seedTranscript(&m.transcript, history)
	m.syncLiveDisplay()
	m.transcript.addSystem(notice)
	m.logoRunning = false
	m.relayout()
}

// compactionNotice renders the line that announces a completed compaction: what
// the context measured before, what it measures now, and how much of it was
// folded into the summary. The numbers come from the loop's CompactionEvent, so
// the line reports what happened rather than merely that something did — which
// is the question a user actually has when their context changes size mid-run.
//
// Only the automatic paths reach here ("threshold", "requested"): a manual
// /compact prints its own result as command output, the way every other slash
// command does.
func compactionNotice(msg compactionMsg, lang string) string {
	if lang == "zh" {
		return fmt.Sprintf("上下文已自动压缩：%s → %s tokens（摘要 %d 条，保留 %d 条）",
			humanizeInt(msg.tokensBefore), humanizeInt(msg.tokensAfter), msg.summarized, msg.kept)
	}
	return fmt.Sprintf("Context auto-compacted: %s → %s tokens (%d summarized, %d kept)",
		humanizeInt(msg.tokensBefore), humanizeInt(msg.tokensAfter), msg.summarized, msg.kept)
}

// conversationLang reports the language the session's own output follows (see
// runSession.lang), so a notice about the session is written in the language
// the session is held in. A model with no session reads as English.
func (m Model) conversationLang() string { return m.session.lang() }

// refreshContextUsage seeds the status bar's context gauge from the messages
// the session now holds: the inherited context at startup (a resumed session),
// and the rebuilt context after /resume, /clone, /fork, /import, or /rewind.
// It uses the same estimate the loop publishes at every turn boundary, so the
// first frame already shows how much of the window was carried over. An
// unknown window or an empty context hides the gauge, so a fresh session
// starts blank rather than at a fake 0%.
func (m *Model) refreshContextUsage(msgs []agentcore.Message) {
	if m.live == nil || m.live.ContextWindow <= 0 {
		return
	}
	defer diagtrace.Span("tui", "context_estimate")()
	tokens := compaction.EstimateContextTokens(msgs).Tokens
	m.setContextUsage(tokens)
}

func (m *Model) setContextUsage(tokens int) {
	if m.live == nil || m.live.ContextWindow <= 0 {
		return
	}
	if tokens <= 0 {
		m.statusBar.SetTelemetry(telemetryEventView{window: 0})
		return
	}
	m.statusBar.SetTelemetry(telemetryEventView{
		util:   float64(tokens) / float64(m.live.ContextWindow),
		window: m.live.ContextWindow,
		tokens: tokens,
	})
}

// syncLiveDisplay republishes the live run configuration onto the status bar:
// the provider, model and thinking segments plus the context gauge. It exists
// because commands move that configuration behind the bar's back — /model and
// /provider mutate cli.LiveConfig through the slash registry — and because a
// session adopted mid-flight (/resume, /clone, /fork, /import, a branch switch)
// can leave the bar describing the conversation this process was launched on
// rather than the one in the pane. Every such command calls this, and so does
// withSession, so the first frame and every later one describe the same session.
func (m *Model) syncLiveDisplay() {
	if m.live == nil {
		return
	}
	m.statusBar.SetProvider(m.live.ProviderName)
	m.statusBar.SetModel(m.live.Model)
	m.statusBar.SetThinking(string(m.live.ThinkingLevel))
	// The protocol segment follows the live provider, not the launch flag: a
	// /provider or /model switch replaces the provider (and its adaptive wire
	// fallback), and the status bar must read the new one's current wire.
	m.statusBar.protocol = protocolSource(m.live.Provider, m.live.Protocol)
	// The approval mode is session policy rather than live model config, so it
	// is published from the session — and from here rather than from the
	// /permissions handler alone, because adopting a session (/resume, /fork)
	// brings its mode with it and the bar must not keep describing the old one.
	if m.session != nil && m.session.perms != nil {
		m.statusBar.SetMode(m.session.perms.Mode().String())
	}
	// A switch can also change the context window; recompute the gauge against
	// the new budget so a stale percentage is not shown until the next turn.
	// Mid-run the messages belong to the run goroutine (a read here would race
	// its appends), and the loop reports usage at every turn boundary anyway —
	// against the window as it was when the run started, which is the window
	// this run is actually working against. The gauge catches up on the first
	// turn boundary after the switch.
	if !m.running && m.session != nil && m.session.agentCtx != nil {
		m.refreshContextUsage(m.session.agentCtx.Messages)
	}
}

// bannerOptions returns the Options the splash panel is drawn from: the launch
// Options with the live run configuration layered over them. The panel lists the
// conversation's model, provider, protocol and thinking level, and every one of
// those can move after launch (/model, /provider, and the /resume that adopts
// another session's configuration) — so re-drawing it from the launch snapshot
// alone would print a provider the pane is no longer talking to. BaseURL and
// Protocol follow the live values for the same reason: a provider switch clears
// the launch overrides, and the protocol row is derived from them.
func (m Model) bannerOptions() Options {
	opts := m.opts
	if m.live == nil {
		return opts
	}
	if m.live.ProviderName != "" {
		opts.ProviderName = m.live.ProviderName
	}
	if m.live.Model != "" {
		opts.Model = m.live.Model
	}
	if m.live.ThinkingLevel != "" {
		opts.ThinkingLevel = m.live.ThinkingLevel
	}
	opts.BaseURL = m.live.BaseURL
	opts.Protocol = m.live.Protocol
	return opts
}

// recordHistory appends an submitted input to the browse history (skipping a
// consecutive duplicate, like a shell) and resets the browse cursor to the live
// draft, so the next ↑ starts from the most recent entry and any stashed draft is
// dropped. A blank entry is never stored. The entry is also appended to the
// global history file (best-effort) so the next session can browse it.
func (m *Model) recordHistory(entry string) {
	entry = strings.TrimSpace(entry)
	if entry != "" && (len(m.history) == 0 || m.history[len(m.history)-1] != entry) {
		m.history = append(m.history, entry)
	}
	m.histIdx = len(m.history)
	m.histDraft = ""
	m.appendHistoryFile(entry)
}

// ensureHistoryLoaded lazily merges the global prompt history into the browse
// list, once: the first ↑ / Ctrl+R reads the file so a session that never
// browses never touches it. The disk window (newest first N) lands in front of
// anything recorded in this session, and consecutive duplicates are collapsed
// so resubmitting a just-recalled entry does not show twice.
func (m *Model) ensureHistoryLoaded() {
	if m.histLoaded {
		return
	}
	m.histLoaded = true
	if m.opts.HistoryPath == "" {
		return
	}
	// Backfill from the session store the first time the history is used, so
	// prompts from sessions that predate the history file are recallable too.
	if m.session != nil {
		seedPromptHistoryFromSessions(m.session.store, m.opts.HistoryPath)
	}
	entries, err := history.Load(m.opts.HistoryPath, history.MaxEntries)
	if err != nil {
		return
	}
	texts := make([]string, 0, len(entries))
	for _, e := range entries {
		if t := strings.TrimSpace(e.Text); t != "" {
			texts = append(texts, t)
		}
	}
	m.history = dedupConsecutive(append(texts, m.history...))
	m.histIdx = len(m.history)
}

// appendHistoryFile persists one submitted input to the global history file.
// Failures are deliberately silent: history is a convenience, and a prompt
// must never fail to submit because its history write did.
func (m *Model) appendHistoryFile(entry string) {
	if entry == "" || m.opts.HistoryPath == "" {
		return
	}
	sessionID := ""
	if m.session != nil {
		sessionID = m.session.header.ID
	}
	_ = history.Append(m.opts.HistoryPath, history.Entry{
		TS:        time.Now().Unix(),
		SessionID: sessionID,
		Cwd:       m.cwd,
		Text:      entry,
	})
}

// dedupConsecutive collapses runs of identical entries (like a shell's
// ignore-dups), keeping the first occurrence of each run.
func dedupConsecutive(entries []string) []string {
	out := entries[:0]
	for _, e := range entries {
		if len(out) == 0 || out[len(out)-1] != e {
			out = append(out, e)
		}
	}
	return out
}

// historyPrev recalls the previous submitted input into the composer, but only
// when the caret is on the first line — otherwise ↑ moves the caret within a
// multi-line draft. The first recall stashes the live draft so historyNext can
// restore it, and the cursor lands past the newest entry (len(history)) initially.
//
// Recalling is navigation, not typing: it must never (re)open the slash
// autocomplete. Doing so used to strand the user mid-history — a recalled
// "/command" popped the popup open, and an open popup captures the next ↑/↓
// for candidate navigation, so they had to press Esc before they could keep
// scrolling. The popup still opens on real edits, and Tab is the deliberate
// completion gesture (see handleKey).
func (m Model) historyPrev(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.input.Line() != 0 {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.relayout()
		return m, cmd
	}
	m.ensureHistoryLoaded()
	if len(m.history) == 0 {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.relayout()
		return m, cmd
	}
	if m.histIdx == len(m.history) {
		m.histDraft = m.input.Value()
	}
	if m.histIdx > 0 {
		m.histIdx--
	}
	m.input.SetValue(m.history[m.histIdx])
	m.relayout()
	return m, nil
}

// historyNext walks forward toward more recent inputs — restoring the stashed
// draft once it steps past the newest entry — but only while browsing and with
// the caret on the last line; otherwise ↓ moves the caret within a multi-line
// draft.
func (m Model) historyNext(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.histIdx >= len(m.history) || m.input.Line() != m.input.LineCount()-1 {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.relayout()
		return m, cmd
	}
	m.histIdx++
	if m.histIdx == len(m.history) {
		m.input.SetValue(m.histDraft)
	} else {
		m.input.SetValue(m.history[m.histIdx])
	}
	m.relayout()
	return m, nil
}

// bashSessionEntry reports the shell session a completed bash call started (the
// bash_id its result reported) and the command it ran. ok=false for any other
// call, or one that finished without handing back a session. It is the single
// reading of that pairing, so the live path and the resume replay cannot
// disagree about which command a session is running.
func bashSessionEntry(card *toolCard, details any) (id, command string, ok bool) {
	if card == nil || !strings.EqualFold(strings.TrimSpace(card.name), "bash") {
		return "", "", false
	}
	d, isMap := details.(map[string]any)
	if !isMap {
		return "", "", false
	}
	id, _ = d["bash_id"].(string)
	command = argString(card.input["command"])
	if id == "" || command == "" {
		return "", "", false
	}
	return id, command, true
}

// labelBashSession attaches the session's command to a card that interacts with
// it (write_stdin). A card with no bash_id — or one whose session was started
// before this model saw it — keeps an empty label, and the headline says what
// the call did without naming the command.
func labelBashSession(card *toolCard, sessions map[string]string) {
	if card == nil || card.sessionLabel != "" {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(card.name), "write_stdin") {
		return
	}
	id := argString(card.input["bash_id"])
	if id == "" {
		return
	}
	label := sessions[id]
	if label != "" && card.sessionLabel != label {
		card.sessionLabel = label
		card.touch()
	}
}

// beginRun arms the shared state for an agent run about to start: the event
// channel the pump will drain and a fresh tool-card index. Resetting the index
// is what keeps a provider that recycles tool-call ids across runs (or a
// replayed partial) from resolving a new call against a finished card — which
// would silently swallow the new call's transcript block and leave the old
// card's aborted state on screen. The finished cards stay in the transcript
// (blocks hold the card pointers); only the lookup index is rebuilt.
func (m *Model) beginRun(ch chan tea.Msg) {
	m.runCh = ch
	m.running = true
	m.runHadWork = false
	m.runResponded = false
	m.quickCancelDraft = nil
	m.runUsage = runTokenUsage{}
	m.runGeneration = 0
	m.quitArmedAt = time.Time{}
	m.quitArmedKey = ""
	m.interruptRequested = false
	m.interruptNoticePrinted = false
	m.toolCards = make(map[string]*toolCard)
	m.lastToolCard = nil
}

func (m *Model) cancelPendingComputerForRun() {
	if m.session == nil || m.session.computerSetup == nil {
		return
	}
	m.session.cancelComputerSetup()
	if m.menu.pickKind == "computer-application" || m.menu.pickKind == "computer-target" || m.menu.pickKind == "computer-grant" {
		m.menu.close()
	}
	m.transcript.addSystem("Pending Computer Use setup canceled because a new turn started.")
}

// startPrompt launches an agent run for prompt and flips to running when a run
// starter is wired; the composer stays focused so typing can continue into the
// steer queue. With no starter (pre-session model / tests) it records the
// pre-#392 system note and stays idle. It is shared by a plain submit and by a
// slash prompt/skill command.
func (m Model) startPrompt(prompt string) (tea.Model, tea.Cmd) {
	return m.startPromptWithSkill(prompt, nil)
}

func (m Model) startPromptWithSkill(prompt string, skill *agentcore.SkillInvocation) (tea.Model, tea.Cmd) {
	return m.startPromptWithDraft(prompt, skill, nil)
}

// startPromptWithDraft is startPromptWithSkill with an optional composer draft
// to restore if the launch is interrupted before visible assistant body text.
func (m Model) startPromptWithDraft(prompt string, skill *agentcore.SkillInvocation, draft *submittedDraft) (tea.Model, tea.Cmd) {
	if prompt != browserContinuePrompt {
		m.browserUI.waitSession, m.browserUI.ready = "", false
	}
	if m.resume.pending {
		m.transcript.addSystem("Still resuming; esc cancels the load before sending.")
		m.relayout()
		return m, nil
	}
	if m.startRunFn == nil {
		m.transcript.addSystem("(run not wired up: see session assembly in #392)")
		return m, nil
	}
	m.cancelPendingComputerForRun()
	ch, cmd := m.startRunFn(prompt, skill)
	m.beginRun(ch)
	m.quickCancelDraft = draft
	m.spinner.begin(time.Now(), m.thinkingLabel())
	m.relayout()
	return m, tea.Batch(cmd, m.tickSpinner())
}

func cloneDraftMap(src map[int]string) map[int]string {
	dst := make(map[int]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// restoreSubmittedDraft puts a prompt interrupted before any visible assistant
// body text back into the composer so it can be edited and resubmitted instead
// of retyped. It never overwrites text the user typed while the run was
// unwinding.
func (m *Model) restoreSubmittedDraft(d *submittedDraft) {
	if d == nil || m.quitting || m.input.Value() != "" {
		return
	}
	m.pastes = cloneDraftMap(d.pastes)
	m.images = cloneDraftMap(d.images)
	m.pastePreview = nil
	m.pasteEdit = nil
	m.input.SetValue(d.raw)
	m.histIdx = len(m.history)
	m.histDraft = ""
	m.relayout()
}

// startQueuedSteer starts the oldest message typed while an operation was in
// flight as the next turn — codex's "interrupt & send now" / queued-input
// handoff. It is shared by run end and by the done paths of the session ops
// (/compact, /dream): those ops also accept mid-flight input into the same
// steer queue, and without this handoff a message typed during a compaction
// would sit in the queue until the user sent another prompt. Reports false
// when nothing is queued.
func (m Model) startQueuedSteer() (tea.Model, tea.Cmd, bool) {
	text, ok := m.steerQ.pop()
	if !ok {
		return m, nil, false
	}
	m.transcript.addUser(text)
	m.remoteEcho("\n> " + text + "\n")
	next, cmd := m.startPrompt(text)
	model := next.(Model)
	git := model.requestGitRefresh(true)
	return model, tea.Batch(cmd, git), true
}

// thinkingLabel returns the current thinking-effort label for the spinner stats
// (e.g. "medium"), or "" when no thinking level is configured so the stat is
// omitted. It reads the live config the /model command mutates, falling back to
// the launch Options.
func (m Model) thinkingLabel() string {
	if m.live != nil && m.live.ThinkingLevel != "" {
		return string(m.live.ThinkingLevel)
	}
	return string(m.opts.ThinkingLevel)
}

// taskDescription pulls the human-readable "description" out of a `task` tool
// call's decoded arguments for the sub-agent panel's row label. It returns ""
// when absent or non-string (the description field is optional in the schema),
// in which case the panel row leads with the activity instead.
func taskDescription(input map[string]any) string {
	if s, ok := input["description"].(string); ok {
		return s
	}
	return ""
}

// tickSpinner schedules the next spinner animation frame. The model re-issues it
// on each spinnerTickMsg while running, so the animation self-sustains until the
// run ends (the tick is simply not re-issued once idle).
func (m Model) tickSpinner() tea.Cmd {
	interval := spinnerInterval
	if m.opts.NoAnimations {
		// Retain elapsed-time updates without the high-frequency sparkle/verb
		// animation, especially on a high-latency SSH link.
		interval = time.Second
	}
	return tea.Tick(interval, func(t time.Time) tea.Msg {
		return spinnerTickMsg(t)
	})
}

// streamRenderInterval bounds how often streamed assistant deltas are laid
// out: deltas arrive per token, while a full reflow of a long transcript can
// cost hundreds of milliseconds, so rendering at most ~20 fps keeps the Update
// loop answering keys (Ctrl+C included) while the reply still streams.
const streamRenderInterval = 50 * time.Millisecond

// Reduced motion is automatic over SSH. Coalesce the BODY as well as the
// spinner there: ~7 frames/s rather than ~20, without delaying any key/approval
// handling or dropping a token. Turn/tool completion still flushes immediately.
const reducedMotionStreamRenderInterval = 150 * time.Millisecond

// Unfocused panes (e.g. another tuios window is active) need not repaint the
// transcript at the focused cadence; they still receive every token and flush
// immediately on completion/tool events.
const unfocusedStreamRenderInterval = 250 * time.Millisecond

func (m Model) streamRenderDelay() time.Duration {
	if m.streamBlurred {
		return unfocusedStreamRenderInterval
	}
	if m.opts.NoAnimations {
		return reducedMotionStreamRenderInterval
	}
	return streamRenderInterval
}

// streamRenderTick schedules the coalescing reflow that follows a burst of
// streamed deltas (see Model.streamRenderArmed).
func (m Model) streamRenderTick() tea.Cmd {
	return tea.Tick(m.streamRenderDelay(), func(time.Time) tea.Msg { return streamRenderTickMsg{} })
}

// seedMoreInterval is how often the lazy seed's continuation steps while
// deferred history is still filling in above the position the user scrolled to.
// Each step renders for at most lazySeedBudget, so the interval is the pause
// between budgeted steps: short enough to read as continuous filling, long
// enough that the fill never owns the event loop — a flick still gets its wheels
// and keys answered while history streams in above.
const seedMoreInterval = 30 * time.Millisecond

// seedMoreTick schedules the next step of the lazy seed's continuation.
func seedMoreTick(gen int) tea.Cmd {
	return tea.Tick(seedMoreInterval, func(time.Time) tea.Msg { return seedMoreMsg{gen: gen} })
}

// armSeedMore starts the lazy seed's continuation when a scroll left deferred
// history above the materialized window and no chain is running. Scroll paths
// call it unconditionally; it is a no-op for every other position, and a no-op
// while a chain is already live (the chain re-checks its own condition each
// step), so a burst of wheel events starts exactly one.
func (m *Model) armSeedMore() tea.Cmd {
	if m.seedMoreActive || !m.transcript.seedPending() {
		return nil
	}
	m.seedMoreActive = true
	m.seedMoreGen++
	return seedMoreTick(m.seedMoreGen)
}

// stepSeedMore advances the continuation by one budgeted step and stops the
// chain once there is nothing left to fill, so a settled screen costs no
// wakeups. A step that finds the viewport away from the top (the user scrolled
// back down) stops the chain the same way.
func (m *Model) stepSeedMore(msg seedMoreMsg) tea.Cmd {
	if msg.gen != m.seedMoreGen {
		return nil
	}
	if !m.transcript.seedPending() {
		m.seedMoreActive = false
		return nil
	}
	m.transcript.extendSeed()
	if !m.transcript.seedPending() {
		m.seedMoreActive = false
		return nil
	}
	return seedMoreTick(m.seedMoreGen)
}

// disarmQuitOnInput cancels a pending two-stage quit only on person input that
// is not the same quit key again. Background traffic — git/status refreshes,
// history seeding, terminal resize/focus/blur reports and mouse motion — must
// not break a deliberate double press. Malformed terminal reports still clear
// the arm: they can be the tail of a split quit-key frame.
func (m Model) disarmQuitOnInput(msg tea.Msg) Model {
	if m.quitArmedAt.IsZero() {
		return m
	}
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc", "ctrl+c":
			return m
		}
	case tea.KeyReleaseMsg, tea.FocusMsg, tea.BlurMsg, tea.MouseMotionMsg:
		// These carry no new person action. A release is part of the very quit
		// press that armed the arm, and focus/blur/motion can arrive at any time.
		return m
	case tea.PasteMsg, tea.MouseClickMsg, tea.MouseReleaseMsg, tea.MouseWheelMsg:
		// Person input that is not the quit key: fall through and clear.
	case uv.UnknownEvent:
		// A cancelled/split report may be followed by its tail. Clear so that
		// tail cannot complete a quit the person did not ask for.
	default:
		// Ticks, resize, git/status updates and message types added later are
		// background traffic; they must not make a double press impossible.
		return m
	}
	if _, ok := msg.(uv.UnknownEvent); ok {
		diagtrace.Event("tui", "dropped malformed report")
	}
	diagtrace.Event("tui", "exit arm cleared by input")
	m.quitArmedAt = time.Time{}
	m.quitArmedKey = ""
	return m
}

// quitArmWindow is how long an armed quit stays live: a second idle Ctrl+C /
// Esc within this window quits; after it the arm expires.
const quitArmWindow = 3 * time.Second

// clearDraft discards the composer, its paste/image placeholder bodies included,
// and closes the slash menu, reflowing for the shorter editor. It is the
// shell-like first stage of Ctrl+C: a lone press with text in the box has no
// other side effect, so a quit arm is never set and no run is touched.
//
// Discarding also ends a history browse. The recalled entry is gone, so leaving
// the cursor parked where that recall put it would make the next ↑ continue
// walking up from there — skipping the entries newer than the one just thrown
// away. An empty box means "not browsing", which is the same state a fresh
// session is in (histIdx at the end of the list, nothing stashed).
func (m Model) clearDraft() Model {
	m.input.Clear()
	m.menu.close()
	m.fileMenu.close()
	m.histIdx = len(m.history)
	m.histDraft = ""
	m.pastes = make(map[int]string)
	m.images = make(map[int]string)
	m.pastePreview = nil
	m.pasteEdit = nil
	m.relayout()
	return m
}

// interruptOrQuit is the shared Esc / bare-Ctrl+C action: a two-stage interrupt
// (FR-14) that stops an in-flight run on the first press and stays in the
// program. When idle the first press only arms a quit (with a visible hint);
// a second press within quitArmWindow quits.
//
// Repeated presses during one run are idempotent: the interrupt is a request
// and the first press already said so, so further presses neither repeat the
// notice nor pretend something new happened. That mattered in practice — a
// user who pressed again because the run had not visibly stopped got a second
// "(interrupting…)" line and read the pair as "the key did nothing".
func (m Model) interruptOrQuit(source string) (tea.Model, tea.Cmd) {
	// A quit armed by the first Ctrl+C/Esc completes on the same key again.
	// While a run is still unwinding, the second press exits regardless of how
	// long the cancellation took; the window only governs the idle case.
	if !m.quitArmedAt.IsZero() && m.quitArmedKey == source &&
		(m.running || time.Since(m.quitArmedAt) < quitArmWindow) {
		m.traceExit("double_interrupt", true)
		m.shutdownRemote()
		m.quitting = true
		return m, tea.Quit
	}
	if m.running {
		diagtrace.Event("interrupt", "cancel requested session_op=%t run_cancel=%t already_requested=%t", m.sessionOpCancel != nil, m.interruptFn != nil, m.interruptRequested)
		// A session op (/compact, /dream) has no run ctx of its own; cancel it
		// first so the interrupt reaches whatever is actually in flight.
		if m.sessionOpCancel != nil {
			m.sessionOpCancel()
		}
		// A passthrough `!` command is its own process: one Ctrl+C stops it too,
		// so a single press interrupts everything this session has in flight.
		// Its card settles as aborted when the kill propagates.
		m.cancelUserShells()
		if m.interruptFn != nil {
			m.interruptFn()
		}
		// Arm the exit on the first press. Repeated presses then quit instead of
		// being absorbed forever; the interrupt notice still appears once.
		m.quitArmedAt = time.Now()
		m.quitArmedKey = source
		if m.interruptRequested {
			return m, nil
		}
		m.interruptRequested = true
		// With messages queued, interrupting doubles as "send them now": the
		// cancelled run ends and runEndMsg starts the oldest queued message as
		// the next turn, instead of waiting for a tool call that will never come.
		if len(m.steerQ.snapshot()) > 0 {
			m.transcript.addSystem(ui.InterruptingQueuedNotice)
		} else {
			m.transcript.addSystem(ui.InterruptingNotice)
		}
		return m, nil
	}
	// No agent run, but a passthrough command is in flight: the press was for
	// the command, so kill it and never arm the quit. Once it settles (a moment
	// later) Ctrl+C is the ordinary idle quit again.
	if len(m.userShells) > 0 {
		m.cancelUserShells()
		m.transcript.addSystem(ui.ShellInterruptingNotice)
		m.relayout()
		return m, nil
	}
	m.quitArmedAt = time.Now()
	m.quitArmedKey = source
	diagtrace.Event("tui", "exit armed source=interrupt key=%s", source)
	m.transcript.addSystem(ui.QuitArmedNotice)
	return m, nil
}

// shutdownRemote stops the remote-control server on quit so the listener and
// WebSocket are released cleanly. A no-op when remote control is off or no
// session is bound.
func (m Model) shutdownRemote() {
	if m.remoteStartCancel != nil {
		m.remoteStartCancel()
	}
	if m.session != nil {
		m.session.stopRemote()
	}
}

// feedInput forwards a message (a paste payload) to the editor, then refreshes
// the slash menu and re-lays out because inserted text can add lines (growing
// the editor) or begin a "/name". It is the shared tail of the paste handlers.
func (m Model) feedInput(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.menu.refresh(m.input.Value(), m.slash)
	if fileCmd := m.refreshFileMenu(); fileCmd != nil {
		cmd = tea.Batch(cmd, fileCmd)
	}
	m.relayout()
	return m, tea.Batch(cmd, reassertKeyboardProtocol())
}

// reassertKeyboardProtocol restores the key-disambiguation state after a paste.
// A terminal or multiplexer that handles the paste by pushing/popping its
// keyboard flags can leave Shift+Enter encoded as a bare Enter — which the
// composer submits, so it cannot insert a newline. Re-sending the same flags
// Bubble Tea requested at startup is a no-op when they survived, and restores
// them when they did not. Ctrl+J remains the protocol-free fallback.
func reassertKeyboardProtocol() tea.Cmd {
	return tea.Raw("\x1b[=1;1u\x1b[>4;2m")
}

// pastePlaceholderRe matches the "[Pasted text #N · …]" tokens handlePaste
// leaves in the composer, capturing the id so expandPastes can swap the stored
// body back in at submit. The tail after the id is deliberately not matched
// piecewise: the token has carried a line count, then a size, and a user who
// edits it (or a build that writes a new shape) should still be recognized by
// its id.
var pastePlaceholderRe = regexp.MustCompile(`\[Pasted text #(\d+)[^\]]*\]`)

// handlePaste inserts a pasted payload into the editor. A multi-line paste, or
// a single line past pasteCollapseChars, is collapsed to a compact
// "[Pasted text #N · …]" placeholder (the full body stashed in m.pastes for
// expansion at submit), so a large paste does not flood the composer —
// mirroring Claude Code. Anything smaller is inserted verbatim.
func (m Model) handlePaste(content string) (tea.Model, tea.Cmd) {
	if content == "" {
		return m, nil
	}
	if m.pasteEdit != nil {
		// Editing a paste body: a nested paste is literal text, not a new token.
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(tea.PasteMsg{Content: content})
		m.menu.close()
		m.relayout()
		return m, tea.Batch(cmd, reassertKeyboardProtocol())
	}
	// Two shapes flood the composer and are collapsed: a multi-line paste (any
	// number of lines — that is the long-standing rule) and a single line past
	// the character cutoff (a base64 blob, a minified bundle, a one-line log).
	// The line test counts like the token and the preview do, so a one-line
	// selection that merely carries its terminating newline stays inline instead
	// of collapsing into a token with nothing to say.
	if pasteLineCount(content) > 1 || len([]rune(content)) > pasteCollapseChars {
		if m.pastes == nil {
			m.pastes = make(map[int]string)
		}
		m.pasteSeq++
		id := m.pasteSeq
		m.pastes[id] = content
		return m.feedInput(tea.PasteMsg{Content: pastePlaceholder(id, content)})
	}
	return m.feedInput(tea.PasteMsg{Content: content})
}

// expandPastes replaces every paste placeholder in s with its stored body, so
// the submitted prompt carries the real pasted text rather than the compact
// token the user saw in the composer. An unknown id (e.g. the user edited the
// token) is left as-is. It returns s unchanged when no pastes are stashed.
func (m Model) expandPastes(s string) string {
	if len(m.pastes) == 0 {
		return s
	}
	return pastePlaceholderRe.ReplaceAllStringFunc(s, func(tok string) string {
		sm := pastePlaceholderRe.FindStringSubmatch(tok)
		id, err := strconv.Atoi(sm[1])
		if err != nil {
			return tok
		}
		if body, ok := m.pastes[id]; ok {
			return body
		}
		return tok
	})
}

// handleImagePaste stashes a pasted image (already saved to a temp PNG at path)
// and drops a compact "[Image #N]" placeholder into the composer, mirroring the
// text-paste placeholder. submit expands it into an "@image:<path>" reference so
// BuildUserContent attaches the image as multimodal content. An empty path falls
// back to a plain text read.
func (m Model) handleImagePaste(path string) (tea.Model, tea.Cmd) {
	if path == "" {
		return m, tea.ReadClipboard
	}
	if m.images == nil {
		m.images = make(map[int]string)
	}
	m.imageSeq++
	id := m.imageSeq
	m.images[id] = path
	placeholder := fmt.Sprintf("[Image #%d]", id)
	return m.feedInput(tea.PasteMsg{Content: placeholder})
}

// imagePlaceholderRe matches the "[Image #N]" tokens handleImagePaste leaves in
// the composer, capturing the id so expandImages can swap the stored temp path
// back in as an "@image:<path>" reference at submit.
var imagePlaceholderRe = regexp.MustCompile(`\[Image #(\d+)\]`)

// expandImages replaces every image placeholder in s with an "@image:<path>"
// reference so BuildUserContent reads and attaches the pasted image. An unknown id
// (e.g. the user edited the token) is left as-is. It returns s unchanged when no
// images are stashed.
//
// The @image:<path> syntax ends the path at whitespace, so text that follows a
// placeholder directly (or a second image placeholder) gets a separating space
// after the expanded path. Without it the following text would be read as part
// of the path and the image could not be loaded.
func (m Model) expandImages(s string) string {
	if len(m.images) == 0 {
		return s
	}
	locs := imagePlaceholderRe.FindAllStringSubmatchIndex(s, -1)
	if locs == nil {
		return s
	}
	var b strings.Builder
	prev := 0
	for _, loc := range locs {
		b.WriteString(s[prev:loc[0]])
		prev = loc[1]
		id, err := strconv.Atoi(s[loc[2]:loc[3]])
		if err != nil {
			b.WriteString(s[loc[0]:loc[1]])
			continue
		}
		p, ok := m.images[id]
		if !ok {
			b.WriteString(s[loc[0]:loc[1]])
			continue
		}
		b.WriteString("@image:")
		b.WriteString(p)
		if loc[1] < len(s) && !isImageRefSpace(s[loc[1]]) {
			b.WriteByte(' ')
		}
	}
	b.WriteString(s[prev:])
	return b.String()
}

// isImageRefSpace reports whether b terminates an @image:<path> reference, the
// same whitespace set the reference pattern's \S+ stops at.
func isImageRefSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	}
	return false
}

// pumpNext re-issues waitForEvent for the in-flight run so the next bridged msg
// is pulled. It returns nil once the run has ended (runCh cleared), stopping the
// pump.
func (m Model) pumpNext() tea.Cmd {
	if m.running && m.runCh != nil {
		return waitForEvent(m.runCh)
	}
	return nil
}

var traceFirstView sync.Once

// View implements tea.Model. It renders the shell: the scrolling transcript
// filling the top rows, then the autocomplete popup (when open) and the
// multi-line input editor, and finally the persistent status bar (#386) on the
// very bottom row — below the input, per the layout fix. The returned View
// requests the alternate screen by default (including over SSH), while
// --no-alt-screen opts into inline rendering, so Bubble Tea can restore the
// user's scrollback on quit.
func (m Model) View() tea.View {
	v := m.view()
	if m.width > 0 && m.height > 0 && diagtrace.Enabled() {
		traceFirstView.Do(func() {
			diagtrace.Event("tui", "first_sized_view_ms=%d", time.Since(diagtrace.Started()).Milliseconds())
		})
	}
	// A standalone local terminal can report its own focus; in workspace,
	// tuios-mini reports pane focus using the same DEC 1004 protocol. SSH
	// sessions leave focus reporting off: the bastion terminal emulator may not
	// understand DEC 1004 and the queryOutput layer also suppresses its switch.
	v.ReportFocus = !m.quitting && !m.remoteTerminal
	return v
}

// altScreen reports whether this View should request the alternate screen.
// Alt-screen is the default, including over SSH; --no-alt-screen opts into
// inline rendering. --alt-screen remains an explicit compatibility override.
func (m Model) altScreen() bool {
	return m.opts.ForceAltScreen || !m.opts.NoAltScreen
}

// mouseMode enables mouse tracking by default, including over SSH. --no-mouse
// opts out when a hard-disconnect terminal is known to keep emitting SGR
// reports into the dead shell.
func (m Model) mouseMode() tea.MouseMode {
	if m.opts.NoMouse {
		return tea.MouseModeNone
	}
	return tea.MouseModeCellMotion
}

func (m Model) swarmViewActive() bool {
	return m.swarm.open && m.session != nil && m.session.swarm != nil && !m.approval.active && !m.pendingTrust
}

func (m Model) view() tea.View {
	if m.quitting {
		return tea.View{AltScreen: m.altScreen()}
	}
	if m.extensionSetupText != "" {
		return tea.View{Content: "Extension authorization · operator-only\n\n" + m.extensionSetupText + "\n\nCtrl+C cancels. Authorization content is not sent to the model or session history.", AltScreen: m.altScreen()}
	}
	if m.mcpOAuth != nil {
		return tea.View{Content: m.mcpOAuth.view(), AltScreen: m.altScreen()}
	}
	if m.mcpWizard != nil {
		return tea.View{Content: m.mcpWizard.view(m.width, m.height), AltScreen: m.altScreen()}
	}
	if m.larkWizard != nil {
		return tea.View{Content: m.larkWizard.view(), AltScreen: m.altScreen()}
	}
	if m.docxWizard != nil {
		return tea.View{Content: m.docxWizard.view(), AltScreen: m.altScreen()}
	}
	if m.providerKey != nil {
		return tea.View{Content: m.providerKey.view(), AltScreen: m.altScreen()}
	}
	if m.swarmViewActive() {
		v := tea.View{Content: m.applySelection(m.swarmView()), AltScreen: m.altScreen(), MouseMode: m.mouseMode()}
		if cur := m.swarmBoardCursor(max(1, m.width)); cur != nil {
			v.Cursor = cur
		}
		return v
	}

	content, anchors := m.renderContentWithAnchors()
	content = m.applySelection(content)

	// MouseModeCellMotion enables click/release/wheel events. It is off by
	// default over SSH: after a hard pty disconnect the local terminal can keep
	// emitting SGR mouse reports into the dead shell. --mouse opts in; local
	// sessions keep the full mouse path. Without it the alt-screen swallows the
	// wheel, so SSH users scroll with PgUp/PgDn.
	//
	// CellMotion (xterm 1002) carries click, release, wheel and motion while a
	// button is held — everything the TUI acts on. AllMotion (1003) would add
	// motion with no button held, only to expand a status segment on hover; that
	// cost is not worth the event volume, especially over SSH, so a click pins the
	// segment open instead.
	v := tea.View{Content: content, AltScreen: m.altScreen(), MouseMode: m.mouseMode()}
	// Park the REAL terminal cursor on the input caret: this is the anchor the
	// IME candidate window follows (the old virtual cursor hid the real one, so
	// the candidate popup landed in the wrong place). inputRow counts the frame
	// rows above the editor; Cursor() already includes the wrapper's top rule.
	// The choice card's Other draft lives in the modal slot above the composer,
	// so renderContentWithAnchors records its row separately.
	if m.approval.active && anchors.choiceTypingRow >= 0 {
		cur := tea.NewCursor(choiceTypingCursorX(m.approval.choiceDraft, m.width), anchors.choiceTypingRow)
		if cur.Position.Y >= 0 && (m.height <= 0 || cur.Position.Y < m.height) {
			v.Cursor = cur
		}
	} else if !m.approval.active {
		if cur := m.input.Cursor(); cur != nil {
			cur.Position.Y += anchors.inputRow
			if cur.Position.Y >= 0 && (m.height <= 0 || cur.Position.Y < m.height) {
				v.Cursor = cur
			}
		}
	}
	return v
}

// renderContent builds the full-screen shell string (transcript, autocomplete
// popup, input editor, status bar) without any selection overlay. View wraps it
// with applySelection for display, and selectedText reuses it to extract the
// copied text from the exact rows the user sees. It also returns inputRow, the
// zero-based frame row where the input editor starts, so View can offset the
// real cursor onto the caret (the IME anchor).
func (m Model) renderContent() (string, int) {
	content, anchors := m.renderContentWithAnchors()
	return content, anchors.inputRow
}

// frameAnchors records the frame rows where View must report a real terminal
// cursor. choiceTypingRow is -1 unless the ask_user Other field is active.
type frameAnchors struct {
	inputRow        int
	choiceTypingRow int
}

func (m Model) renderContentWithAnchors() (string, frameAnchors) {
	width := m.width
	if width <= 0 {
		width = 80
	}
	height := m.height
	if height <= 0 {
		height = 24
	}

	status := m.statusBar.Render(width)

	// The input editor renders its own prompt column and cursor across as many
	// rows as the buffer currently spans (up to maxInputRows), with the open
	// paste preview appended inside the same frame.
	input := m.input.ViewWith(m.composerExtraLines(width))

	// Fallback transcript rows before the first size message; once sized the
	// viewport is pre-sized by relayout and pads its own content.
	rows := transcriptHeight(height)
	sized := m.width > 0 && m.height > 0

	var b strings.Builder
	inputRow := 0
	choiceTypingRow := -1
	countRows := func(s string) int {
		if s == "" {
			return 0
		}
		return strings.Count(s, "\n") + 1
	}
	if sized {
		// The viewport pads its content to exactly the rows relayout reserved.
		tv := m.transcript.view()
		// The transient "N new lines" toast floats over the bottom-right of the
		// transcript region (never the status bar, which stays reserved for the
		// persistent readout). It is rendered only while content is actually
		// waiting below the fold and its TTL has not expired; the watch tick
		// clears the state, this just stops painting it.
		if toast := m.toastBlock(); toast != "" {
			tv = overlayToast(tv, toast, width)
		}
		b.WriteString(tv)
		b.WriteByte('\n')
		inputRow += countRows(tv)
	} else {
		for i := 0; i < rows; i++ {
			b.WriteByte('\n')
		}
		inputRow += rows
	}
	for _, line := range m.swarmLines(width) {
		b.WriteString(line)
		b.WriteByte('\n')
		inputRow++
	}
	for _, line := range m.backgroundLines(width) {
		b.WriteString(line)
		b.WriteByte('\n')
		inputRow++
	}
	// The working spinner sits on its own row just above the input while a run is
	// in flight (relayout reserves the row so the transcript shrinks to fit). The
	// sub-agent status panel, when any `task` sub-agents are live, renders on the
	// rows just ABOVE the spinner: one line each, elapsed refreshed every tick.
	if m.running {
		if panel := m.subagents.view(m.theme, width, m.spinner.start.Add(m.spinner.elapsed)); panel != "" {
			b.WriteString(panel)
			b.WriteByte('\n')
			inputRow += countRows(panel)
		}
		if line := m.spinner.view(width); line != "" {
			b.WriteString(line)
			b.WriteByte('\n')
			inputRow += countRows(line)
		}
		// Mid-run messages waiting in the steer queue render just above the
		// composer (codex's pending-input preview): one dim line per message,
		// capped. The header names the delivery point so "queued" is never
		// ambiguous.
		if lines := m.queuedPreviewLines(width); len(lines) > 0 {
			preview := strings.Join(lines, "\n")
			b.WriteString(preview)
			b.WriteByte('\n')
			inputRow += len(lines)
		}
	}
	// The approval dialog takes precedence in the overlay slot: while a
	// decision is pending the composer is unusable, so the slash menu (if it
	// was open) is suppressed rather than stacked above it.
	if dialog := m.approvalView(width); dialog != "" {
		if m.approval.kind == "choice" && m.approval.choiceTyping {
			// Choice-typing layout is title + hint + draft; the last row is the
			// draft input whose end anchors the IME cursor.
			choiceTypingRow = inputRow + countRows(dialog) - 1
		}
		b.WriteString(dialog)
		b.WriteByte('\n')
		inputRow += countRows(dialog)
	} else if dialog := m.swarmReviewView(width); dialog != "" {
		b.WriteString(dialog)
		b.WriteByte('\n')
		inputRow += countRows(dialog)
	} else if menu := m.fileMenu.view(width); menu != "" {
		// The @ file picker and the slash menu share the overlay slot. They are
		// mutually exclusive in practice (an @token only appears in prompt text,
		// never in a /name being completed), so the file picker wins if both
		// states ever overlap.
		b.WriteString(menu)
		b.WriteByte('\n')
		inputRow += countRows(menu)
	} else if menu := m.menu.view(width); menu != "" {
		// The autocomplete popup renders just above the input line as an
		// overlay (it contributes no rows while idle, so the empty-shell
		// layout is unchanged).
		b.WriteString(menu)
		b.WriteByte('\n')
		inputRow += countRows(menu)
	}
	// The reverse-search line replaces the popup slot while Ctrl+R is active:
	// one row showing the query, the match position, and the key hints.
	if line := m.histSearchView(width); line != "" {
		b.WriteString(line)
		b.WriteByte('\n')
		inputRow += countRows(line)
	}
	if lines := m.browserCardLines(width); len(lines) > 0 {
		for _, pending := range m.browserUI.views {
			m.browserUI.service.Displayed(pending.ID)
		}
		b.WriteString(strings.Join(lines, "\n"))
		b.WriteByte('\n')
		inputRow += len(lines)
	}
	b.WriteString(input)
	b.WriteByte('\n')
	// The status bar is the final line, pinned to the very bottom of the shell
	// below the input editor.
	b.WriteString(status)
	return b.String(), frameAnchors{inputRow: inputRow, choiceTypingRow: choiceTypingRow}
}

// queuedPreviewMaxLines caps how many message rows the mid-run queue preview
// paints; anything longer ends with an ellipsis row.
const queuedPreviewMaxLines = 3

// queuedPreviewLines renders the mid-run steer queue as the dim preview shown
// just above the composer while a run is in flight (codex's pending-input
// preview). The header names the delivery point; each queued message follows
// with a "↳ " prefix, wrapped to the terminal width, capped at
// queuedPreviewMaxLines rows. It returns nil when nothing is queued, so an
// empty queue reserves no rows.
func (m Model) queuedPreviewLines(width int) []string {
	texts := m.steerQ.snapshot()
	if len(texts) == 0 || width <= 0 {
		return nil
	}
	const indent = "  "
	header := fmt.Sprintf("%sMessages to be submitted after the next tool call (%d):", indent, len(texts))
	lines := []string{m.theme.System.Render(TruncateToWidth(header, width))}
	for _, text := range texts {
		// Both the first row's arrow and the continuation indent use two
		// columns. Reserve them BEFORE wrapping rather than adding them after.
		segments := wrapToWidth(ui.OneLine(text), max(1, width-len(indent)-2))
		for i, segment := range segments {
			prefix := indent + "  "
			if i == 0 {
				prefix = indent + "↳ "
			}
			lines = append(lines, m.theme.ToolBody.Render(TruncateToWidth(prefix+segment, width)))
		}
		if len(lines) > queuedPreviewMaxLines {
			break
		}
	}
	if len(lines) > queuedPreviewMaxLines {
		lines = append(lines[:queuedPreviewMaxLines-1], m.theme.ToolBody.Render(TruncateToWidth(indent+"↳ …", width)))
	}
	return lines
}

// queuedPreviewRows counts the rows queuedPreviewLines will paint, so relayout
// reserves exactly that height above the composer.
func (m Model) queuedPreviewRows(width int) int {
	return len(m.queuedPreviewLines(width))
}

// applySelection overlays the mouse selection highlight onto the rendered
// content, inverting the selected cells like a terminal's own selection. Only
// rows the selection intersects are rewritten (as plain text with the span
// inverted); untouched rows keep their original coloring. It is a no-op when the
// selection is empty.
func (m Model) applySelection(content string) string {
	if m.sel.empty() {
		return content
	}
	start, end := m.sel.ordered()
	hi := lipgloss.NewStyle().Reverse(true)
	rows := strings.Split(content, "\n")
	if m.sel.below {
		// Legacy screen-row highlight for below-transcript selections.
		for y := start.y; y <= end.y && y < len(rows); y++ {
			if y < 0 {
				continue
			}
			c0, c1, ok := rowRange(start, end, y)
			if !ok {
				continue
			}
			rows[y], _ = selectRow(rows[y], c0, c1, hi)
		}
		return strings.Join(rows, "\n")
	}
	// Content-anchored highlight: map each in-range content line to its current
	// screen row (line minus viewport offset), skipping lines scrolled out of
	// view. Only the transcript's top vh rows are addressable this way.
	vh := m.transcript.viewportHeight()
	off := m.transcript.vp.YOffset()
	for line := start.y; line <= end.y; line++ {
		row := line - off
		if row < 0 || row >= vh || row >= len(rows) {
			continue
		}
		c0, c1 := 0, maxCol
		if line == start.y {
			c0 = start.x
		}
		if line == end.y {
			c1 = end.x
		}
		if c1 < c0 {
			c1 = c0
		}
		rows[row], _ = selectRow(rows[row], c0, c1, hi)
	}
	return strings.Join(rows, "\n")
}

// selectedText extracts the plain text under the current selection from the rows
// the user sees, joining rows with newlines and trimming each row's trailing
// padding so copied text has no ragged whitespace tail. It returns "" when the
// selection is empty.
func (m Model) selectedText() string {
	if m.sel.empty() {
		return ""
	}
	start, end := m.sel.ordered()
	// Content-anchored copy reads the transcript's full content lines (not just
	// the visible frame), so a selection spanning pages copies everything in
	// range. Indices clamp into the live content.
	if !m.sel.below {
		lines := m.transcript.contentLines()
		if len(lines) == 0 {
			return ""
		}
		a, b := start.y, end.y
		if a < 0 {
			a = 0
		}
		if b >= len(lines) {
			b = len(lines) - 1
		}
		var sb strings.Builder
		for line := a; line <= b; line++ {
			c0, c1 := 0, maxCol
			if line == a {
				c0 = start.x
			}
			if line == b {
				c1 = end.x
			}
			if c1 < c0 {
				c1 = c0
			}
			_, text := selectRow(lines[line], c0, c1, lipgloss.Style{})
			if line > a {
				sb.WriteByte('\n')
			}
			sb.WriteString(strings.TrimRight(text, " "))
		}
		return sb.String()
	}
	var content string
	if m.swarmViewActive() {
		content = m.swarmView()
	} else {
		content, _ = m.renderContent()
	}
	rows := strings.Split(content, "\n")
	var b strings.Builder
	wrote := false
	for y := start.y; y <= end.y && y < len(rows); y++ {
		if y < 0 {
			continue
		}
		c0, c1, ok := rowRange(start, end, y)
		if !ok {
			continue
		}
		_, text := selectRow(rows[y], c0, c1, lipgloss.Style{})
		if wrote {
			b.WriteByte('\n')
		}
		b.WriteString(strings.TrimRight(text, " "))
		wrote = true
	}
	return b.String()
}

// copyMouseSelection copies the current mouse selection through the same
// selectedText path used by the transcript, clears the highlight, and reports
// whether there was a selection at all. In the full-screen Swarm view the
// acknowledgement belongs to that panel instead of the hidden transcript.
func (m *Model) copyMouseSelection() (string, bool) {
	if m.sel.empty() {
		return "", false
	}
	inSwarm := m.swarmViewActive()
	text := m.selectedText()
	m.sel = selection{}
	if text == "" {
		return "", true
	}
	if inSwarm {
		m.swarm.issue = ui.SelectionCopiedNotice
	} else {
		m.transcript.addSystem(ui.SelectionCopiedNotice)
	}
	return text, true
}

// selScrollInterval is the edge-autoscroll heartbeat while a selection drag is
// pinned at the transcript edge; selScrollStep lines per tick (~28 lines/s)
// tracks a held drag without outrunning the user's reading speed.
const (
	selScrollInterval = 70 * time.Millisecond
	selScrollStep     = 2
)

// selScrollTick schedules one edge-autoscroll heartbeat for drag generation gen.
func selScrollTick(gen int) tea.Cmd {
	return tea.Tick(selScrollInterval, func(time.Time) tea.Msg {
		return selScrollTickMsg{gen: gen}
	})
}

// screenToSel maps a screen cell to selection coordinates: inside the
// transcript region it is the content-line index (viewport offset + row), so
// the endpoint survives scrolling; below the transcript it is the raw screen
// row with below=true (legacy single-page behavior).
func (m Model) screenToSel(x, y int) (point, bool) {
	if vh := m.transcript.viewportHeight(); vh > 0 && y >= 0 && y < vh {
		return point{x, m.transcript.vp.YOffset() + y}, false
	}
	return point{x, y}, true
}

// clearSelection drops the mouse highlight and any pending edge-autoscroll
// after the transcript view is rebuilt (session switch, resume, rewind,
// import): content-line indices from the old view no longer mean anything.
func (m *Model) clearSelection() {
	m.sel = selection{}
	m.selDragging = false
	m.selScrollDir = 0
	m.selScrollGen++
}

// syncSeedShift consumes the lazy seed's prepend count and moves a live
// content-anchored selection down by it, so the highlighted text keeps its
// identity when older history is materialized above the viewport. Endpoints
// are content-line indices, so lines inserted above shift every one of them
// equally. Below-transcript selections anchor in screen rows and are left
// alone.
func (m *Model) syncSeedShift() {
	if n := m.transcript.takePrepend(); n > 0 && m.sel.active && !m.sel.below {
		m.sel.anchor.y += n
		m.sel.cursor.y += n
	}
}

// dragToSel maps a drag/shift/release cell for a live selection: a
// content-anchored selection dragged below the transcript — input rows, status
// bar, all the way to the window bottom — pins to the last content line
// (select-to-end) instead of flipping to the screen-row fallback. The whole
// area under the last transcript row is a scroll-down zone, as generous as the
// top edge. A selection that started below the transcript keeps legacy
// behavior and never scrolls the transcript out from under the composer.
func (m Model) dragToSel(x, y int) (point, bool) {
	if !m.sel.below {
		if vh := m.transcript.viewportHeight(); vh > 0 && y >= vh {
			if n := len(m.transcript.contentLines()); n > 0 {
				return point{maxCol, n - 1}, false
			}
		}
	}
	return m.screenToSel(x, y)
}

// updateSelAutoscroll (re)arms edge-autoscroll from the selection cursor: pinned
// at the transcript's top row it scrolls up, at its bottom row down, but only
// while the cursor is inside the transcript region (drags into the input/status
// rows never scroll) and only when there is overflow to move through. Leaving
// the edge — or a clamped end — stops the loop. It returns the tick command to
// chain, or nil.
func (m *Model) updateSelAutoscroll() tea.Cmd {
	dir := 0
	if vh := m.transcript.viewportHeight(); vh > 0 && m.transcript.overflowing() && !m.sel.below {
		// The cursor is a content line; its screen row is the line minus the
		// viewport offset. Below-transcript drags never autoscroll.
		y := m.sel.cursor.y - m.transcript.vp.YOffset()
		switch {
		case y <= 0:
			dir = -1
		case y >= vh-1:
			dir = +1
		}
	}
	if dir == 0 {
		m.selScrollDir = 0
		return nil
	}
	if dir != m.selScrollDir {
		m.selScrollDir = dir
		return selScrollTick(m.selScrollGen)
	}
	return nil
}

// statusRevealInterval is how fast a changed value slides: one column per tick for
// the length of the pass, then the bar is still again.
const statusRevealInterval = 150 * time.Millisecond

// statusRevealTick schedules the next step of a change reveal.
func statusRevealTick() tea.Cmd {
	return tea.Tick(statusRevealInterval, func(time.Time) tea.Msg { return statusRevealMsg{} })
}

// startStatusReveal gives the bar's long values one pass of motion after they
// change, and returns the tick that drives it. It is armed from the three places
// that republish the bar's configuration — a live-state command, a session
// adopted, the first frame at the new width — and it returns nil when nothing on
// the bar is elided, so an ordinary switch costs no timer at all.
func (m *Model) startStatusReveal() tea.Cmd {
	if m.opts.NoAnimations || m.width <= 0 {
		return nil
	}
	m.statusBar.StartReveal(m.width)
	if m.statusBar.revealLeft <= 0 {
		return nil
	}
	return statusRevealTick()
}

// relayout re-sizes the transcript to the rows left after reserving the status
// bar (1 row), the current input editor height, and any open autocomplete popup.
// It hands the transcript the full width; the transcript itself spends one column
// on the scrollbar only while its content overflows (see transcript.reflow), so a
// short conversation uses the whole width and shows no bar, while a scrolling one
// reserves the gutter — and that decision re-runs on every streamed line, not just
// on resize. It is called on every resize and after any edit that changes the
// input height or menu row count.
func (m *Model) relayout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}
	// A preview whose paste was dropped, whose token was edited out of the
	// draft, or whose run has started is no longer a preview: clear the state so
	// the keys and the row accounting agree with what is on screen. The check
	// lives here because every path that can invalidate one (edits, submit,
	// clearDraft, a run starting) re-lays out.
	if m.pastePreview != nil && (m.running || !m.pasteInDraft(m.pastePreview.id)) {
		m.pastePreview = nil
	}
	// Match renderContent's mutually exclusive overlay slot. A hidden menu
	// must not reserve rows behind an approval dialog.
	overlayRows := m.approvalRowsHeight()
	if overlayRows == 0 {
		if dialog := m.swarmReviewView(m.width); dialog != "" {
			overlayRows = strings.Count(dialog, "\n") + 1
		}
	}
	if overlayRows == 0 {
		overlayRows = m.fileMenu.rows(m.width)
	}
	if overlayRows == 0 {
		overlayRows = m.menu.rows(m.width)
	}
	rows := m.height - 1 - m.input.Height() - len(m.composerExtraLines(m.width)) -
		overlayRows - m.histSearchRows() - len(m.browserCardLines(m.width))
	rows -= len(m.swarmLines(m.width))
	m.backgroundRows = m.backgroundReservedRows()
	rows -= m.backgroundRows
	if m.running {
		rows-- // the working spinner occupies the row just above the input
		// The sub-agent panel reserves one status row per live sub-agent, plus the
		// wrapped output lines of the expanded row (if any); an empty panel reserves
		// nothing so the single-run layout is unchanged.
		rows -= m.subagents.lineCount(m.width)
		// Queued mid-run messages render a capped preview above the composer; the
		// transcript shrinks by its rows so the total frame height is unchanged.
		rows -= m.queuedPreviewRows(m.width)
	}
	if rows < 0 {
		rows = 0
	}
	m.transcript.setSize(m.width, rows)
	m.input.SetWidth(m.width)
}

// onScrollbar reports whether the terminal cell (x, y) is the transcript's
// scrollbar: the rightmost column (relayout reserves m.width-1 for content, so
// the bar sits at column m.width-1) within the transcript's visible rows, which
// start at the top of the screen (row 0). It gates click-to-drag so presses in
// the body or on other chrome are left alone. When the content fits there is no
// bar (relayout reclaims the column), so it always returns false.
func (m Model) onScrollbar(x, y int) bool {
	if m.width <= 0 || !m.transcript.overflowing() {
		return false
	}
	h := m.transcript.viewportHeight()
	return x == m.width-1 && y >= 0 && y < h
}

// onStatusBar reports whether a screen row is the status bar's. The bar is the
// last row of the frame: relayout's height arithmetic starts at m.height-1 (that
// one row is the bar) and renderContent writes it last, so its row is always
// m.height-1.
func (m Model) onStatusBar(y int) bool {
	return m.height > 0 && y == m.height-1
}

// statusSegmentAt returns the status bar's folded segment under a screen cell, or
// the zero focus when the cell is off the bar or on its background. The hit test
// runs the same layout the renderer paints (statusBar.segmentAt), so a pointer can
// only land on a segment that is really drawn there.
func (m Model) statusSegmentAt(x, y int) segFocus {
	if !m.onStatusBar(y) || m.width <= 0 {
		return 0
	}
	return m.statusBar.segmentAt(x, m.width)
}

// pinnedAfterClick is the pin a press on the bar leaves behind: a press on a
// segment pins it open, and a press on that same segment again — or on the bar's
// background — releases it.
func (m Model) pinnedAfterClick(x int) segFocus {
	seg := m.statusBar.segmentAt(x, m.width)
	if seg == 0 || seg == m.statusBar.pin {
		return 0
	}
	return seg
}

// transcriptHeight returns the fallback number of rows for the transcript before
// the first size message arrives: the total minus the status bar and a single
// input row, floored at zero so tiny terminals never produce a negative extent.
func transcriptHeight(total int) int {
	h := total - 2
	if h < 0 {
		h = 0
	}
	return h
}
