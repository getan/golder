package tui

import (
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/diagtrace"
	"github.com/getan/golder/internal/judge"
)

// This file implements the scrolling transcript region of the full-screen TUI
// (US-005, SPEC 5.1 transcript, FR-5/FR-10). The transcript owns a
// viewport.Model and an ordered list of rendered blocks (user / assistant /
// system turns). Streaming assistant text arrives as textDeltaMsg values that
// append to the current assistant block; turnEndMsg finalizes it. Content is
// re-flowed through the viewport with theme.WrapToWidth at the live width so CJK
// and emoji never split mid-rune. Tool cards are a later node (#389); this file
// leaves a clean seam (system lines) without building cards.

// blockRole distinguishes the three transcript block kinds so each renders with
// its own theme style.
type blockRole int

const (
	roleUser blockRole = iota
	roleAssistant
	roleSystem
	roleTool
	// roleReview is a standalone permission-gate verdict: one line announcing
	// an automated approval, sandbox routing, denial, or read-only block, plus
	// the reviewer's rationale, styled by severity (warn/error). Verdicts whose
	// tool card is known render inside that card instead (see toolCard.notes);
	// this block role covers notes without a card in the transcript.
	roleReview
	// roleBanner is the startup logo + config splash. Its text is pre-rendered
	// (already colored, already laid out) and emitted verbatim, so reflow neither
	// wraps it nor overrides its colors with a role style.
	roleBanner
	// roleNotice is a harness announcement about the session itself — the
	// context was compacted, auto-compaction is on and just fired — rendered
	// exactly like a gate verdict (roleReview): amber with the same "⚠ " marker,
	// or red on failure. Its text is a finished sentence, not a judge.Note, so
	// none of the note's risk/authorization vocabulary applies.
	//
	// It exists because a plain roleSystem line ("(context compacted)") reads as
	// a footnote, and this is not one: the harness just rewrote the conversation
	// the model is reasoning over, which is the same order of event as a gate
	// approving a call on the user's behalf. Being muted, it was the line users
	// scrolled past and then wondered why the context had changed size.
	roleNotice
	// roleMeta is a plain completion line (run summary / time), rendered in the
	// muted system gray so it stays informative without competing with the answer.
	roleMeta
)

// transcriptBlock is one rendered turn in the transcript. text is the raw
// (unstyled, unwrapped) message body; the role selects the theme style and any
// prefix applied at render time. For roleTool blocks text is unused and card
// points at the live tool card (#389); the pointer lets a later toolEndMsg /
// Ctrl+T mutate the card in place and have it re-render on the next reflow.
type transcriptBlock struct {
	role blockRole
	text string
	// streamBuf accumulates live assistant deltas as bytes. Copying the whole
	// text into a string on every token made long streamed answers quadratic;
	// syncing once per coalesced layout keeps that cost linear in the answer.
	streamBuf []byte
	card      *toolCard
	// group is set for roleTool blocks that hold a run of coalesced
	// exploration calls (explore.go): card is nil then, and the group renders
	// one `Explored` cell whose members are reachable by expanding it.
	group *exploreGroup
	// note is set for roleReview blocks: the verdict determines the color
	// (denied/blocks red, approvals/containment amber).
	note *judge.Note
	// noticeFailure is set for roleNotice blocks: the announcement reports
	// something that did NOT happen (a compaction that failed), which renders in
	// the error color and with the "✗ " marker instead of the warn color.
	noticeFailure bool

	// mdOut caches the rendered Markdown of an assistant block, keyed by the
	// exact source it was rendered from (mdFor), the width it was wrapped to
	// (mdWidth) and the palette generation (mdEpoch). Rendering one answer
	// through glamour costs milliseconds — 3ms for a short one, 40ms for a long
	// one — and a reflow does not mean the live block's text changed: scrolling
	// into deferred history, a tool card starting or finishing, a status change
	// that re-wraps — all of them re-render the tail. Without this the flick that
	// scrolls up while an answer streams would pay a full glamour render per
	// materialized step, which is precisely the stutter the scroll path is trying
	// to avoid. The key is self-verifying (text + width + palette), so no
	// invalidation hook can be forgotten.
	mdOut   string
	mdFor   string
	mdWidth int
	mdEpoch int
	// mdBlocks is the streaming block cache. It is retained only while this
	// block is the active assistant stream; finalization clears it after one
	// reuse so history keeps only the compact mdOut.
	mdBlocks      []markdownBlockRender
	mdBlocksWidth int
	mdBlocksEpoch int
}

func (b *transcriptBlock) syncStreamText() {
	if b.streamBuf != nil {
		b.text = string(b.streamBuf)
	}
}

func (b *transcriptBlock) hasBodyText() bool {
	return len(b.streamBuf) > 0 || b.text != ""
}

// transcript is the scrolling message log. It wraps a viewport.Model and keeps
// the source blocks so it can re-flow on width changes. activeAssistant indexes
// the assistant block currently receiving streaming deltas, or -1 when no turn
// is streaming.
type transcript struct {
	vp    viewport.Model
	theme Theme
	// SSH replays retain source blocks without rendering at width zero, then
	// materialize only the latest block on the first size event. Existing
	// budgeted seed continuations fill the screen and scroll older history.
	fastStart bool

	// totalWidth is the full width the transcript may occupy (terminal columns
	// minus any chrome the model reserves). width (below) is the content width
	// the blocks actually wrap to: it equals totalWidth when the content fits, or
	// totalWidth-1 when it overflows and a scrollbar column must be held back.
	// reflow recomputes width from totalWidth on every content change, so the bar
	// column appears/disappears correctly even as a run streams in new lines.
	totalWidth int

	// width is the content width (terminal columns) the blocks wrap to. It is
	// separate from the viewport's own width so reflow measurements stay stable
	// even before the first size message.
	width int

	blocks          []transcriptBlock
	activeAssistant int

	// sealedThisTurn records that a live tool-call announcement split the
	// streaming assistant text this turn (codex ordering: call row above its
	// result). finalizeTurn then keeps the streamed deltas instead of
	// overwriting the post-card block with the full message text (which would
	// duplicate the pre-card text). Reset on every new user turn.
	sealedThisTurn bool

	// matStart and matEnd bound the materialized window [matStart, matEnd):
	// the blocks whose renders live in prefixLines. Blocks before matStart are
	// deferred history — a huge replay (resumed/imported session) renders only
	// its newest window up front and leaves the rest unrendered until the user
	// scrolls toward the top (extendSeed), so seed time and retained render
	// memory stay proportional to what is actually looked at. matEnd advances
	// as tail blocks become stable (commitStable); matStart is 0 whenever
	// nothing is deferred.
	matStart int
	matEnd   int

	// prefixLines is the materialized window rendered once and reused verbatim
	// by every later layout: the committed prefix that replaced the old
	// per-block render cache map (one contiguous rendered copy instead of one
	// retained string per block). prefixCounts records how many content lines
	// each window block contributed, so card hit-testing can address committed
	// cards without re-rendering them. prefixValid is cleared when the stored
	// wrap no longer matches the content (width change, in-place banner edit,
	// mid-history insertion); prefixWidth is the content width it was laid out
	// at.
	prefixLines  []string
	prefixCounts []int
	prefixValid  bool
	prefixWidth  int

	// batchDepth suspends reflow while a replay appends many blocks
	// (seedTranscript), so the transcript pays for one layout instead of the
	// O(n^2) cost of re-rendering the growing history per block. reflow calls
	// made while batching are dropped; endBatch lays everything out once.
	batchDepth int

	// barReserved records that the last layout overflowed the viewport and one
	// column was handed to the scrollbar. Starting the next layout at the
	// reserved width keeps the stored prefix wrap valid across reflows
	// (probing full width first would re-render the whole window at the other
	// width on each pass).
	barReserved bool

	// lines caches the last full content build (committed prefix + live tail):
	// the transcript's full content lines in order. Mouse selection endpoints
	// anchor into these indices (see selection), so scrolling preserves the
	// highlight instead of clearing it; streaming only appends, keeping earlier
	// indices stable. Materializing deferred history prepends lines, and the
	// model shifts a live selection by the count takePrepend reports.
	lines []string

	// cardSpans maps each tool card to its [first,last] content-line range in
	// the last renderContent, so a mouse click can be routed to the card under the
	// cursor: clicking a card toggles its expanded state (the codex-lacking
	// affordance that lets any card, not just the newest, be expanded).
	cardSpans map[*toolCard][2]int
	// groupSpans does the same for exploration groups (explore.go): a click
	// anywhere in an `Explored` cell re-renders it expanded, showing every call
	// it coalesced.
	groupSpans map[*exploreGroup][2]int

	// follow is the stick-to-bottom intent: while true, every reflow snaps the
	// viewport to the newest line so streamed output stays visible. It is set
	// when the user submits a turn and cleared when they scroll up to read
	// history (re-armed when they scroll back to the bottom). Tracking intent
	// explicitly — rather than sampling viewport.AtBottom() inside reflow — keeps
	// auto-scroll correct across height changes (setSize resizes the viewport
	// before reflow runs, which would make an AtBottom() sample read false).
	follow bool

	// unseen counts content lines that arrived while follow was paused (the user
	// scrolled up). It drives the "N new lines · Ctrl+E" toast and resets
	// whenever the viewport is pinned back to the bottom (scroll-down,
	// jumpToBottom, or a new submitted turn re-arming follow).
	unseen int

	// prepended accumulates content lines inserted above the previous top by
	// the lazy seed since the last takePrepend, so the model can shift a live
	// selection's anchors (see takePrepend).
	prepended int
}

// newTranscript builds an empty transcript with the given theme. The viewport
// starts zero-sized; the model drives setSize from the first tea.WindowSizeMsg.
func newTranscript(theme Theme) transcript {
	vp := viewport.New()
	// Horizontal scrolling is disabled on purpose (codex parity): the
	// transcript lays every block out to the exact content width itself, so
	// there is nothing to pan to — letting the viewport track a horizontal
	// offset only lets a stray trackpad swipe (MouseWheelLeft/Right, or
	// Shift+wheel) slide the whole history sideways and hide the tool-card
	// bullets at the left edge. A zero horizontal step turns every horizontal
	// scroll path into a no-op while leaving vertical wheel/page scrolling
	// untouched.
	vp.SetHorizontalStep(0)
	return transcript{
		vp:              vp,
		theme:           theme,
		activeAssistant: -1,
		prefixValid:     true,
		// Start pinned to the bottom: the launch banner and any replayed
		// history fill the viewport downward, and nothing is "waiting below
		// the fold" on a fresh screen — without this the very first reflow
		// would count the banner as unseen output and pop a phantom notice.
		follow: true,
	}
}

// reset clears every block while keeping the viewport, theme, and measured
// widths, so a session switch replays into a clean view without losing the
// terminal geometry. Callers re-add the banner and seed history after.
func (t *transcript) reset() {
	vp, theme, totalWidth, width := t.vp, t.theme, t.totalWidth, t.width
	*t = transcript{vp: vp, theme: theme, totalWidth: totalWidth, width: width, activeAssistant: -1, prefixValid: true, follow: true, fastStart: t.fastStart}
}

// toggleCardExpanded flips a card's expand state and drops the stored wrap when
// the card renders inside the committed prefix. A card inside an exploration
// group is toggled through the group instead: the group renders the detail, so
// opening one member alone would do nothing visible.
func (t *transcript) toggleCardExpanded(c *toolCard) {
	c.toggleExpanded()
	t.invalidateCard(c)
}

// invalidateCard drops the committed wrap when c renders inside the
// materialized window, so the next layout repaints it. Every mutation of a card
// that can already be committed has to call this: commitStable only ever scans
// FORWARD from matEnd, so a block behind that boundary is never re-examined and
// the stored wrap keeps rendering the pre-mutation text. The mutations are a
// click that expands a card long after its block was folded, a gate verdict
// landing on it (addReviewNote), and a state change — the one that bites is an
// exploration cell filling up again: a finished cell is committed, a later call
// folds into it (appendToolBlock drops the wrap, so the cell re-renders as
// `Exploring`), and this is what lets that call's completion settle the header
// back to `Explored`.
//
// `holds`, not `card == c`: a card coalesced into an exploration group renders
// through its block too. A card outside the window needs nothing — deferred
// blocks render on first materialization, and tail blocks render every layout.
func (t *transcript) invalidateCard(c *toolCard) {
	for i := t.matStart; i < t.matEnd; i++ {
		if t.blocks[i].holds(c) {
			t.prefixValid = false
			return
		}
	}
}

// invalidateGroup is invalidateCard for a whole exploration cell, whose
// collapsed render depends on every member rather than on one card.
func (t *transcript) invalidateGroup(g *exploreGroup) {
	for i := t.matStart; i < t.matEnd; i++ {
		if t.blocks[i].group == g {
			t.prefixValid = false
			return
		}
	}
}

// toggleGroupExpanded flips an exploration group between its summary and the
// full detail of every call it coalesced, dropping the committed wrap when the
// group already sits inside the prefix.
func (t *transcript) toggleGroupExpanded(g *exploreGroup) {
	g.toggleExpanded()
	t.invalidateGroup(g)
}

// setSize resizes the transcript's viewport and re-flows the blocks to the new
// width. A non-positive dimension is clamped to zero so the viewport never sees
// a negative extent. width is the total space available; reflow decides whether
// to spend one column on the scrollbar based on whether the content overflows.
func (t *transcript) setSize(width, height int) {
	if width < 0 {
		width = 0
	}
	if height < 0 {
		height = 0
	}
	t.totalWidth = width
	t.vp.SetHeight(height)
	t.reflow()
}

// addUser appends a user turn and closes any streaming assistant block, then
// re-flows. Submitting a prompt is an explicit action where the user always
// wants to see their new turn and the response that follows, so it re-arms
// follow: the viewport snaps to the bottom even if the user had scrolled up
// (e.g. reading the startup banner) — otherwise the streamed reply would
// accumulate off-screen and look like nothing happened. Subsequent streaming
// deltas keep the bottom via follow, which the user can pause by scrolling up.
func (t *transcript) addUser(text string) {
	t.blocks = append(t.blocks, transcriptBlock{role: roleUser, text: text})
	t.activeAssistant = -1
	t.sealedThisTurn = false
	t.follow = true
	t.reflow()
}

// removeUserBlock withdraws the user block added for a submitted prompt when
// the run is interrupted before any visible assistant body text and the draft
// is restored to the composer. The recorded index is preferred; a tail search
// for the same text keeps the withdrawal working if earlier system notices
// shifted blocks.
func (t *transcript) removeUserBlock(idx int, text string) bool {
	if idx >= 0 && idx < len(t.blocks) && t.blocks[idx].role == roleUser && t.blocks[idx].text == text {
		return t.removeBlockAt(idx)
	}
	for i := len(t.blocks) - 1; i >= 0; i-- {
		if t.blocks[i].role == roleUser && t.blocks[i].text == text {
			return t.removeBlockAt(i)
		}
	}
	return false
}

// removeBlockAt removes one source block and repairs the streaming cursor,
// materialized-window bounds, and committed prefix before reflowing.
func (t *transcript) removeBlockAt(i int) bool {
	if i < 0 || i >= len(t.blocks) {
		return false
	}
	t.blocks = slices.Delete(t.blocks, i, i+1)
	switch {
	case t.activeAssistant == i:
		t.activeAssistant = -1
	case t.activeAssistant > i:
		t.activeAssistant--
	}
	switch {
	case i < t.matStart:
		t.matStart--
		t.matEnd--
	case i < t.matEnd:
		t.matEnd--
		t.rebuildPrefix()
	}
	t.reflow()
	return true
}

// addSystem appends a system / meta notice (used for run lifecycle and other
// inline notes).
func (t *transcript) addSystem(text string) {
	t.blocks = append(t.blocks, transcriptBlock{role: roleSystem, text: text})
	t.reflow()
}

// addMeta appends plain task metadata at the current end of the transcript.
func (t *transcript) addMeta(text string) {
	t.blocks = append(t.blocks, transcriptBlock{role: roleMeta, text: text})
	t.reflow()
}

// addNotice appends a harness announcement about the session itself, rendered
// like a gate verdict: amber with the "⚠ " marker, or red with "✗ " when
// failure is set. It is the shape for "the harness did something to your
// conversation", as opposed to addSystem's gray aside.
func (t *transcript) addNotice(text string, failure bool) {
	t.blocks = append(t.blocks, transcriptBlock{
		role:          roleNotice,
		text:          noticeMarker(failure) + text,
		noticeFailure: failure,
	})
	t.reflow()
}

// noticeMarker is the glyph a session notice leads with. It is the same "⚠ " the
// gate's approval line carries (judge.FormatNote's), kept here so a harness
// announcement and a gate verdict are marked identically rather than each
// spelling its own icon; failure announcements take the denial marker.
func noticeMarker(failure bool) string {
	if failure {
		return "✗ "
	}
	return "⚠ "
}

// addBanner appends a pre-rendered splash block (startup logo + config). It is
// emitted verbatim by renderBlock, so its colors and horizontal layout survive
// reflow untouched.
func (t *transcript) addBanner(text string) {
	t.blocks = append(t.blocks, transcriptBlock{role: roleBanner, text: text})
	t.reflow()
}

// setBannerText replaces the startup splash's pre-rendered text in place and
// invalidates the stored prefix so the next reflow repaints it. The model uses
// this to advance the animated wordmark; keeping the block at the same index
// preserves every later block's offset and the scroll/selection anchors that
// point into the rendered lines.
func (t *transcript) setBannerText(text string) {
	for i := len(t.blocks) - 1; i >= 0; i-- {
		if t.blocks[i].role != roleBanner {
			continue
		}
		if t.blocks[i].text == text {
			return
		}
		t.blocks[i].text = text
		// The banner sits at the top of the transcript. Drop the stored wrap so
		// the next layout repaints it — but only when it is actually inside the
		// materialized window: a deferred banner contributes no prefix lines.
		if i >= t.matStart && i < t.matEnd {
			t.prefixValid = false
		}
		t.reflow()
		return
	}
}

// addToolCard appends a rich tool-call card (#389) as an ordered block so it
// renders inline in the transcript. The card is held by pointer, so a later
// state change (toolEndMsg) or expand toggle (Ctrl+T) followed by reflow
// re-renders it in place. A read/list/search call joins the previous block when
// that block is already an exploration group (explore.go), so a burst of
// exploration renders as one cell instead of a card per file.
func (t *transcript) addToolCard(c *toolCard) {
	t.appendToolBlock(c)
}

// addReviewNote attaches a permission-gate verdict to the tool card it decided.
// The card is announced while the call streams — before the gate runs — so the
// note arrives later and is folded into that card, which renders it directly
// below the command and above the output (see toolCard.renderNotes): the
// verdict stays next to the command no matter how long the output or diff
// grows. A note whose card is unknown (a task child's gate decision, or a
// card-less replay edge) is filed as a standalone block at the end.
func (t *transcript) addReviewNote(n judge.Note) {
	if n.ToolCallID != "" {
		for i := range t.blocks {
			b := t.blocks[i]
			card := b.toolCardByID(n.ToolCallID)
			if card != nil {
				card.addNote(n)
				// The card may already sit inside the committed prefix, whose
				// stored wrap predates the note; drop it so the next layout
				// repaints the card with the verdict.
				t.invalidateCard(card)
				t.reflow()
				return
			}
		}
	}
	t.blocks = append(t.blocks, transcriptBlock{role: roleReview, note: &n})
	t.reflow()
}

// toolCardByID returns the card this block holds with the given call id: the
// block's own card, or a member of its exploration group.
func (b transcriptBlock) toolCardByID(id string) *toolCard {
	if b.card != nil && b.card.id == id {
		return b.card
	}
	if b.group != nil {
		for _, c := range b.group.cards {
			if c.id == id {
				return c
			}
		}
	}
	return nil
}

// holds reports whether the block renders the given card (its own, or as a
// group member).
func (b transcriptBlock) holds(c *toolCard) bool {
	if b.card == c {
		return true
	}
	if b.group != nil {
		for _, m := range b.group.cards {
			if m == c {
				return true
			}
		}
	}
	return false
}

// announceToolCard inserts a live tool-call card at the current transcript end
// while a turn is still streaming: the in-progress assistant text block is
// sealed (later deltas open a fresh block after the card), so the call row
// renders above the text it produces — the codex call/result order — instead
// of all cards landing after the finished answer.
func (t *transcript) announceToolCard(c *toolCard) {
	if t.activeAssistant >= 0 && t.blocks[t.activeAssistant].hasBodyText() {
		t.blocks[t.activeAssistant].syncStreamText()
		t.blocks[t.activeAssistant].streamBuf = nil
		t.sealedThisTurn = true
		t.activeAssistant = -1
	}
	t.appendToolBlock(c)
}

// appendToolBlock appends a tool card as a block, or folds it into the trailing
// exploration group. Folding mutates a block that may already sit inside the
// committed prefix, so the stored wrap is dropped for the next layout to
// rebuild.
func (t *transcript) appendToolBlock(c *toolCard) {
	if c.skillName == "" && isExploreTool(c.name) {
		if n := len(t.blocks); n > 0 && t.blocks[n-1].group != nil {
			g := t.blocks[n-1].group
			g.cards = append(g.cards, c)
			if n-1 >= t.matStart && n-1 < t.matEnd {
				t.prefixValid = false
			}
			t.reflow()
			return
		}
		t.blocks = append(t.blocks, transcriptBlock{role: roleTool, group: &exploreGroup{cards: []*toolCard{c}}})
		t.reflow()
		return
	}
	t.blocks = append(t.blocks, transcriptBlock{role: roleTool, card: c})
	t.reflow()
}

// separateSkillCard promotes a completed read in place. A parallel batch can
// already have grouped the reads on either side, so retain both groups and
// their original order without duplicating the card or its review notes.
func (t *transcript) separateSkillCard(c *toolCard) {
	for i := len(t.blocks) - 1; i >= 0; i-- {
		group := t.blocks[i].group
		if group == nil {
			continue
		}
		j := slices.Index(group.cards, c)
		if j < 0 {
			continue
		}
		var blocks []transcriptBlock
		addGroup := func(cards []*toolCard) {
			if len(cards) > 0 {
				blocks = append(blocks, transcriptBlock{role: roleTool, group: &exploreGroup{cards: slices.Clone(cards), expanded: group.expanded}})
			}
		}
		addGroup(group.cards[:j])
		blocks = append(blocks, transcriptBlock{role: roleTool, card: c})
		addGroup(group.cards[j+1:])
		t.blocks = slices.Replace(t.blocks, i, i+1, blocks...)
		delta := len(blocks) - 1
		if t.activeAssistant > i {
			t.activeAssistant += delta
		}
		if i < t.matStart {
			t.matStart += delta
		}
		if i < t.matEnd {
			t.matEnd += delta
			t.prefixValid = false
		}
		return
	}
}

// appendDeltaText grows the current assistant block by delta, creating the
// block on the first delta of a turn, without reflowing. High-rate provider
// deltas are coalesced by the model (see streamRenderTickMsg) so per-token
// reflows cannot pin the UI.
func (t *transcript) appendDeltaText(delta string) {
	if t.activeAssistant < 0 {
		t.blocks = append(t.blocks, transcriptBlock{role: roleAssistant})
		t.activeAssistant = len(t.blocks) - 1
	}
	blk := &t.blocks[t.activeAssistant]
	if blk.streamBuf == nil {
		if blk.text != "" {
			blk.streamBuf = append(make([]byte, 0, len(blk.text)+len(delta)), blk.text...)
		} else {
			blk.streamBuf = make([]byte, 0, max(64, len(delta)))
		}
	}
	blk.streamBuf = append(blk.streamBuf, delta...)
}

// appendDelta grows the current assistant block by delta and re-flows in the
// same step. The re-flow auto-sticks to the bottom when the user has not
// scrolled up. Synchronous callers (tests, scripts) use this; the live run
// path appends with appendDeltaText and renders on its coalescing tick.
func (t *transcript) appendDelta(delta string) {
	t.appendDeltaText(delta)
	t.reflow()
}

// finalizeTurn closes the streaming assistant block. When the final message
// carries text it becomes the block's authoritative body (covering turns that
// arrive without incremental deltas); otherwise the accumulated deltas stand.
func (t *transcript) finalizeTurn(msg agentcore.AssistantMessage) {
	text := agentcore.ContentToText(msg.Content)
	if t.activeAssistant >= 0 {
		t.blocks[t.activeAssistant].syncStreamText()
		// A split turn keeps its streamed deltas: overwriting the post-card
		// block with the full text would duplicate the sealed pre-card text.
		if text != "" && !t.sealedThisTurn {
			t.blocks[t.activeAssistant].text = text
		}
		t.blocks[t.activeAssistant].streamBuf = nil
	} else if text != "" && !t.sealedThisTurn {
		// No block is streaming and no deltas arrived for this turn: the text
		// has not been rendered yet, so add it. A sealed turn is the
		// exception — a live tool announcement already put this turn's
		// narration above its card, and the full message carries that same
		// text again; appending it here would print every command's narration
		// twice (once above the card, once below).
		t.blocks = append(t.blocks, transcriptBlock{role: roleAssistant, text: text})
	}
	t.activeAssistant = -1
	t.sealedThisTurn = false
	t.reflow()
}

// update forwards a message (typically a key press or scroll) to the viewport so
// PgUp/PgDn/arrow scrolling works, then re-syncs the follow intent: scrolling up
// off the bottom pauses auto-scroll, and scrolling back to the bottom re-arms it.
func (t *transcript) update(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	t.vp, cmd = t.vp.Update(msg)
	t.syncFollow()
	t.extendSeed()
	return cmd
}

// syncFollow re-reads the viewport position into the follow intent and clears
// the unseen counter when the viewport is (back) at the bottom. Every scroll
// path funnels through here so "reached the bottom" always re-arms stick-to-
// bottom without leaving a stale "new lines" notice behind.
func (t *transcript) syncFollow() {
	t.follow = t.vp.AtBottom()
	if t.follow {
		t.unseen = 0
	}
}

// jumpToBottom re-arms stick-to-bottom and snaps the viewport to the newest
// line. It backs the Ctrl+E key after the user scrolled up: they return to the
// live tail immediately instead of hunting for the bottom. It is a no-op when
// the transcript is already pinned, apart from clearing the notice.
func (t *transcript) jumpToBottom() {
	t.follow = true
	t.unseen = 0
	t.vp.GotoBottom()
}

// latestTodoBlock returns the block index and card of the newest todo card, or
// ok=false when the transcript holds none. todo renders as its own card (it is
// not an exploration tool), so a plain backward scan is exact.
func (t transcript) latestTodoBlock() (int, *toolCard, bool) {
	for i := len(t.blocks) - 1; i >= 0; i-- {
		if c := t.blocks[i].card; c != nil && c.name == "todo" {
			return i, c, true
		}
	}
	return 0, nil, false
}

// focusLatestTodo scrolls the newest todo card to the vertical middle of the
// viewport and clears stick-to-bottom, so the plan stays in view while the run
// keeps streaming below it. Deferred history above the materialized window is
// rendered first; a todo card is normally near the tail, so that costs at most a
// chunk or two. It reports false when there is no todo card at all.
func (t *transcript) focusLatestTodo() bool {
	idx, card, ok := t.latestTodoBlock()
	if !ok {
		return false
	}
	t.materializeThrough(idx)
	t.follow = false
	t.reflow()
	span, ok := t.cardSpans[card]
	if !ok {
		return false
	}
	t.centerSpan(span)
	return true
}

// materializeThrough renders deferred history until block idx is inside the
// materialized window. It is bounded by the chunks materializeChunk returns:
// each call makes progress, and the target is the newest todo card.
func (t *transcript) materializeThrough(idx int) {
	for t.matStart > idx {
		deadline := time.Now().Add(lazySeedBudget)
		if t.materializeChunk(deadline) == 0 {
			return
		}
	}
}

// centerSpan scrolls so the line range [first,last] sits in the middle of the
// viewport, clamped to the scrollable range. The span indexes the content built
// by the last reflow, so callers lay out first.
func (t *transcript) centerSpan(span [2]int) {
	h := t.vp.Height()
	if h <= 0 {
		return
	}
	total := t.vp.TotalLineCount()
	mid := (span[0] + span[1]) / 2
	off := mid - h/2
	if max := total - h; off > max {
		off = max
	}
	if off < 0 {
		off = 0
	}
	t.vp.SetYOffset(off)
	// A focus jump is a deliberate position, not a request to resume following.
	// syncFollow would re-arm follow whenever the card sits near the tail, which
	// is exactly the case where the next streamed line would push it away again.
	t.follow = false
	t.extendSeed()
}

// todoSpan returns the rendered line range of the newest todo card in the last
// layout. ok=false means no todo card has been rendered yet.
func (t transcript) todoSpan() (span [2]int, ok bool) {
	_, card, found := t.latestTodoBlock()
	if !found {
		return span, false
	}
	span, ok = t.cardSpans[card]
	return span, ok
}

// todoHintScreens is how many full screens the newest todo card must sit above
// the view before the Ctrl+L hint is worth showing. The hint is not decoration:
// it exists for the moment the plan has scrolled genuinely out of reach. Two
// screens is the floor — a card one screen up is a single flick of the wheel —
// and the repeat rate tightens only as the gap grows past that floor, so a
// reader who stays near the plan is not nagged.
const todoHintScreens = 2

// todoScreensAbove reports how many full viewport heights the newest todo card
// sits above the top of the visible range, or 0 when any part of the card is on
// screen, the view is pinned to the bottom, or there is no card yet. The card's
// first line is the reference: "the plan is three screens up" means its heading
// is three screens away, which is how a reader judges the distance.
func (t transcript) todoScreensAbove() int {
	span, ok := t.todoSpan()
	if !ok {
		return 0
	}
	h := t.vp.Height()
	if h <= 0 || t.follow {
		return 0
	}
	gap := t.vp.YOffset() - span[0]
	if gap <= 0 {
		return 0
	}
	return gap / h
}

// todoFarAbove reports whether the card is far enough above that reaching it by
// scrolling is real work (see todoHintScreens).
func (t transcript) todoFarAbove() bool {
	return t.todoScreensAbove() >= todoHintScreens
}

// scrollToRow positions the viewport so the scrollbar thumb aligns with the
// given viewport row y (0-based). It is the inverse of the thumb-position math
// in scrollbar(): pressing or dragging on row y maps that row to the matching
// scroll offset, so clicking the gutter jumps there and dragging the thumb
// tracks the cursor. It is a no-op when the content fits (nothing to scroll).
func (t *transcript) scrollToRow(y int) {
	h := t.vp.Height()
	if h <= 0 {
		return
	}
	total := t.vp.TotalLineCount()
	if total <= h {
		return
	}
	thumb := h * h / total
	if thumb < 2 {
		thumb = 2
	}
	if thumb > h {
		thumb = h
	}
	span := h - thumb // rows the thumb top can occupy
	if span <= 0 {
		return
	}
	// Center the grab on the thumb: aim its top at y minus half its body so the
	// cursor sits roughly mid-thumb, then clamp into the track.
	top := y - thumb/2
	if top < 0 {
		top = 0
	}
	if top > span {
		top = span
	}
	maxOff := total - h
	t.vp.SetYOffset(top * maxOff / span)
	t.syncFollow()
	t.extendSeed()
}

// viewportHeight reports the number of visible transcript rows, so the model can
// tell whether a mouse Y falls within the scrollable region.
func (t transcript) viewportHeight() int { return t.vp.Height() }

// overflowing reports whether the transcript has more content than fits in the
// viewport, i.e. there is history to scroll. relayout uses this to reserve the
// scrollbar column only when scrolling is possible, and view uses it to decide
// whether to attach the thumb at all.
func (t transcript) overflowing() bool {
	return t.vp.Height() > 0 && t.vp.TotalLineCount() > t.vp.Height()
}

// view renders the current visible slice of the transcript. When the content
// overflows the viewport a one-column vertical scrollbar is drawn down the right
// edge (FR-10): each viewport row is normalized to exactly the content width
// before the scrollbar cell is appended, so the bar sits flush against the
// terminal's right edge and a dangling SGR from Markdown rendering can never
// bleed into (and hide) the bar column. When everything fits there is nothing to
// scroll, so no bar is drawn and the viewport uses the full width (relayout
// releases the reserved column in that case).
//
// The window is sliced straight out of the content lines instead of going
// through viewport.View(): that call re-joins the visible lines and pushes them
// through a width+height lipgloss style (a full cell buffer parse and re-emit of
// every row) on every frame, and Bubble Tea asks for a frame after EVERY message
// it dispatches — motion events included. Slicing and padding by hand was
// verified byte-identical to what the two lipgloss passes produced, row for row,
// across the widths, heights, scroll offsets and block kinds of a full
// transcript, and costs a tenth of it (39µs against 422µs for a 40-row frame,
// 219 allocations against 7731): that is what a fast two-finger flick on a
// trackpad needs, because the event rate is far above the frame rate and every
// event pays this.
func (t transcript) view() string {
	h := t.vp.Height()
	if h <= 0 {
		// No rows to lay out (before the first size message): the viewport's own
		// empty view is the honest answer.
		return t.vp.View()
	}

	var bar []string
	if t.overflowing() {
		bar = t.scrollbarRows()
	} else if t.width <= 0 {
		// Degenerate geometry: a frame with no content column and nothing to
		// scroll. There is no row to pad and no bar to attach.
		return t.vp.View()
	}
	lines := t.lines
	off := t.vp.YOffset()
	if off < 0 {
		off = 0
	}
	if off > len(lines) {
		off = len(lines)
	}

	var b strings.Builder
	b.Grow(h * (t.width + 1))
	for i := 0; i < h; i++ {
		if i > 0 {
			b.WriteByte('\n')
		}
		if j := off + i; j < len(lines) {
			writeRow(&b, lines[j], t.width)
		} else {
			writePad(&b, t.width)
		}
		if bar != nil {
			b.WriteString(bar[i])
		}
	}
	return b.String()
}

// writeRow writes one content line normalized to exactly width cells: an
// ANSI-aware pad when it is short, a cell-boundary cut when it is long. A line
// that is already exactly width cells is written through untouched, which is the
// common case for a full-width row (a code block, a user bar) and the reason
// this is not left to lipgloss: re-emitting a row through a style costs a cell
// buffer parse for every row of every frame.
//
// A line that ends with a style still open is closed before the padding (and,
// when the transcript overflows, before the scrollbar cell) is written: without
// that the style would paint the pad and the bar, which is the dangling-SGR
// symptom the old two-pass build closed by re-emitting every row through a
// style. Every producer the transcript has (a role's theme style, glamour, a
// card) closes its own runs, so this is a guard rather than a common path — the
// banner, whose text is emitted verbatim, is the block kind that can reach it.
func writeRow(b *strings.Builder, line string, width int) {
	if width <= 0 {
		// A zero-column frame has no cells to paint: emitting the row's escapes
		// with no cells under them would write a dangling SGR into the frame.
		return
	}
	if line == "" {
		writePad(b, width)
		return
	}
	w := ansi.StringWidth(line)
	if w > width {
		b.WriteString(ansi.Truncate(line, width, ""))
		return
	}
	b.WriteString(line)
	if leavesStyleOpen(line) {
		b.WriteString(rowReset)
	}
	if w < width {
		writePad(b, width-w)
	}
}

// rowReset is the SGR reset written after a row that ends with a style still
// open. It is the form lipgloss itself emits between runs, so a row closed this
// way is byte-identical to what the old per-row style pass produced.
const rowReset = "\x1b[m"

// leavesStyleOpen reports whether line carries escapes and does not end with a
// reset — i.e. whether whatever it painted would bleed into the next cells
// written on the row.
func leavesStyleOpen(line string) bool {
	if strings.IndexByte(line, 0x1b) < 0 {
		return false
	}
	return !strings.HasSuffix(line, rowReset) && !strings.HasSuffix(line, "\x1b[0m")
}

// rowSpaces is the padding writePad draws from, so padding a row does not
// allocate a string per call. Widths above its length are covered in steps.
const rowSpaces = "                                                                "

// writePad writes n spaces.
func writePad(b *strings.Builder, n int) {
	for n > 0 {
		k := n
		if k > len(rowSpaces) {
			k = len(rowSpaces)
		}
		b.WriteString(rowSpaces[:k])
		n -= k
	}
}

// scrollLines moves the viewport by n content lines (negative scrolls up)
// without touching the selection: it is the drag-autoscroll path used while a
// mouse selection is pinned at the transcript edge. Follow intent is re-synced
// from the new position (reaching the bottom re-arms stick-to-bottom) so a
// drag that ends at the bottom leaves the transcript pinned. It returns false
// when already clamped at that end (no movement), so the caller can stop the
// tick loop instead of spinning forever.
func (t *transcript) scrollLines(n int) bool {
	before := t.vp.YOffset()
	if n > 0 {
		t.vp.ScrollDown(n)
	} else if n < 0 {
		t.vp.ScrollUp(-n)
	}
	t.syncFollow()
	t.extendSeed()
	return t.vp.YOffset() != before
}

// scrollbar renders the one-column vertical scrollbar the height of the
// viewport. A proportional thumb marks the visible window and its position marks
// the scroll offset, so scrolling up through history moves the thumb; the
// remaining rows draw a thin groove (│). The thumb is drawn as a capsule like
// the macOS system scrollbar: a lower-half block ▄ caps the top and an upper-half
// block ▀ caps the bottom (their filled halves sit on the inner edges so the
// outer ends taper to rounded), with the full block █ filling the body rows
// between the caps. The thumb is never shorter than three rows, so the capsule
// always shows a body between its two rounded caps rather than collapsing to a
// flat blob. When the content fits (no overflow) the capsule fills the full
// height.
func (t transcript) scrollbar() string {
	return strings.Join(t.scrollbarRows(), "\n")
}

// scrollbarRows renders the bar as one cell per viewport row, which is the form
// view() needs: the bar is appended to each row in the same pass that writes the
// row, so neither side has to split a joined block apart again per frame. It
// returns exactly Height() cells. See scrollbar for the shape.
func (t transcript) scrollbarRows() []string {
	h := t.vp.Height()
	if h <= 0 {
		return nil
	}
	total := t.vp.TotalLineCount()
	thumb := h
	pos := 0
	if total > h {
		thumb = h * h / total
		// Keep the capsule shape (rounded cap + body + rounded cap) by never
		// letting the thumb shrink below three rows; clamp down to the viewport
		// height when it is shorter than that.
		if thumb < 3 {
			thumb = 3
		}
		if thumb > h {
			thumb = h
		}
		maxOff := total - h
		off := t.vp.YOffset()
		if off > maxOff {
			off = maxOff
		}
		if maxOff > 0 {
			pos = off * (h - thumb) / maxOff
		}
	}
	rows := make([]string, h)
	for i := 0; i < h; i++ {
		switch {
		case i < pos || i >= pos+thumb:
			rows[i] = t.theme.ScrollTrack.Render("│")
		case thumb >= 2 && i == pos:
			rows[i] = t.theme.ScrollThumb.Render("▄")
		case thumb >= 2 && i == pos+thumb-1:
			rows[i] = t.theme.ScrollThumb.Render("▀")
		default:
			rows[i] = t.theme.ScrollThumb.Render("█")
		}
	}
	return rows
}

// reflow re-renders every block to the current width and pushes the joined
// content into the viewport. When the follow intent is set it snaps to the
// bottom so new content auto-scrolls; otherwise the offset is preserved so
// reading history is not interrupted. follow is tracked in update/scrollToRow
// (user scroll) and addUser (new turn) rather than sampled here, because setSize
// resizes the viewport before reflow runs and an AtBottom() sample would misread.
//
// Width is decided here rather than in setSize so it stays correct as a run
// streams in new lines (which reach reflow via appendDelta/finalizeTurn, not
// setSize). The last layout's overflow state is remembered in barReserved: once
// the content overflows, the next reflow starts at totalWidth-1 directly, so
// the stored prefix wrap survives from one reflow to the next instead of being
// invalidated by a full-width probe on every pass. The content only re-probes
// the full width when it fits again at totalWidth-1 (session switch, cleared
// transcript).
func (t *transcript) reflow() {
	if t.batchDepth > 0 {
		return
	}
	if t.fastStart && (t.totalWidth <= 0 || t.vp.Height() <= 0) {
		return // never render a resumed history at a provisional width
	}
	t.syncActiveText()
	defer diagtrace.Span("tui", "reflow")()
	// Fold everything stable into the prefix first: the layout below then only
	// re-renders the live tail on top of one reused string.
	t.commitStable()
	if t.totalWidth > 0 && t.barReserved {
		t.layoutAt(t.totalWidth - 1)
		if t.vp.TotalLineCount() <= t.vp.Height() {
			// The content no longer overflows: hand the column back.
			t.barReserved = false
			t.layoutAt(t.totalWidth)
		}
	} else {
		t.barReserved = false
		t.layoutAt(t.totalWidth)
		// A narrower width never reduces the line count, so an overflow at the
		// full width is final: reserve the scrollbar column and re-lay the
		// blocks so the body never sits under the bar.
		if t.totalWidth > 0 && t.vp.TotalLineCount() > t.vp.Height() {
			t.barReserved = true
			t.layoutAt(t.totalWidth - 1)
		}
	}

	if t.follow {
		t.vp.GotoBottom()
	}
}

func (t *transcript) syncActiveText() {
	if t.activeAssistant >= 0 && t.activeAssistant < len(t.blocks) {
		t.blocks[t.activeAssistant].syncStreamText()
	}
}

// Deferred-history (lazy seed) tuning. The trigger is deliberately far above
// anything a live run produces between two commits — a turn commits a handful
// of blocks, one card at a time — so only a replay, a resumed or imported
// session landing its whole history in one batch, turns lazy seeding on.
const (
	lazySeedTrigger   = 128 // stable blocks in one commit pass before deferring
	lazySeedWindow    = 64  // newest blocks rendered up front / per scroll chunk
	lazySeedMaxChunks = 16  // chunks one extendSeed call materializes at most
)

// lazySeedBudget bounds the rendering ONE scroll event may spend materializing
// deferred history. A chunk is otherwise as large as lazySeedWindow blocks, and a
// block can cost milliseconds to render (an answer through glamour, a card with a
// long body): materializing 64 of them in one step is the two-second freeze a
// fast flick used to hit when it reached the top of the materialized window of a
// resumed session. The budget cuts the step short instead, and the next scroll
// event (or the seed continuation the model arms, see seedMoreMsg) picks up where
// it left off — so history fills in as the user scrolls rather than blocking the
// event loop in one lump. It is a budget, not a limit on what gets materialized:
// at least one block always lands, so a loop over it always makes progress
// whatever a single block costs.
//
// It is a variable so tests can pin it (zero cuts every step to a single block),
// which is how the budget's contract is tested without making a test wait.
var lazySeedBudget = 8 * time.Millisecond

// commitStable folds every newly stable block into the prefix. The scan walks
// from the current boundary and stops at the first still-active block (the
// streaming assistant block or a running card), so an active block also pins
// everything after it out of the prefix.
func (t *transcript) commitStable() {
	k := t.matEnd
	for k < len(t.blocks) && stableBlock(t.blocks[k], k == t.activeAssistant) {
		k++
	}
	if k == t.matEnd {
		return
	}
	if k-t.matEnd > lazySeedTrigger || t.fastStart && t.matEnd == 0 && k > 1 {
		// A replay landed in one pass: keep only its newest window and defer
		// the rest. The scan just proved [matEnd, k) stable, so deferring part
		// of it is safe; a previously materialized window (if any) is dropped
		// too and re-materialized from its source blocks when the user scrolls
		// back up.
		window := lazySeedWindow
		if t.fastStart {
			window = 1
		}
		t.matStart = max(0, k-window)
		t.matEnd = t.matStart
		clear(t.prefixLines)
		t.prefixLines = t.prefixLines[:0]
		t.prefixCounts = t.prefixCounts[:0]
		t.prefixValid = true
	}
	if !t.prefixValid || t.prefixWidth != t.width {
		t.rebuildPrefix()
	}
	for i := t.matEnd; i < k; i++ {
		before := len(t.prefixLines)
		t.prefixLines = t.appendBlockLines(t.prefixLines, i)
		t.prefixCounts = append(t.prefixCounts, len(t.prefixLines)-before)
	}
	t.matEnd = k
}

// rebuildPrefix re-renders the materialized window into prefixLines at the
// current content width. It runs on a width change (resize, scrollbar column
// handoff) and on in-place edits inside the committed region.
func (t *transcript) rebuildPrefix() {
	// Reslicing does not release string references in the old backing array.
	// A collapsed card can replace tens of thousands of lines with three;
	// stale entries would otherwise keep its entire expanded render alive.
	clear(t.prefixLines)
	t.prefixLines = t.prefixLines[:0]
	t.prefixCounts = t.prefixCounts[:0]
	for i := t.matStart; i < t.matEnd; i++ {
		before := len(t.prefixLines)
		t.prefixLines = t.appendBlockLines(t.prefixLines, i)
		t.prefixCounts = append(t.prefixCounts, len(t.prefixLines)-before)
	}
	t.prefixLines = compactRenderLines(t.prefixLines)
	t.prefixValid = true
	t.prefixWidth = t.width
}

// extendSeed materializes deferred history when the viewport sits near the top
// of the materialized window: the next chunk of older blocks is rendered,
// prepended, and the offset is slid down by the same amount so the content
// under the cursor does not move. One call materializes enough to leave a
// screen of fresh history above the user's position, and never renders for
// longer than lazySeedBudget — the remainder waits for the next scroll event,
// so scrolling up through a long resumed session stays smooth instead of
// freezing on one oversized chunk.
func (t *transcript) extendSeed() {
	if t.batchDepth > 0 || t.matStart == 0 || t.width <= 0 {
		return
	}
	if t.vp.Height() <= 0 {
		return
	}
	// Pinned to a scrollable bottom: the user is watching the live tail, not
	// history. A pinned transcript that does not overflow is the exception —
	// its top and bottom are the same place, and materializing is the only way
	// to reveal that there is more above.
	if t.follow && t.overflowing() {
		return
	}
	base := t.vp.YOffset()
	margin := t.vp.Height()
	deadline := time.Now().Add(lazySeedBudget)
	added := 0
	for i := 0; i < lazySeedMaxChunks && t.matStart > 0; i++ {
		// Stop as soon as a screen of fresh history sits above the position the
		// user is looking at: base lines were already above them, added are the
		// ones this call brought in.
		if base+added >= margin {
			break
		}
		n := t.materializeChunk(deadline)
		if n == 0 {
			break
		}
		added += n
	}
	if added == 0 {
		return
	}
	t.reflow()
	// Everything new landed above the previous first line, so sliding the
	// offset down by exactly that many lines keeps the view on the same text.
	t.vp.SetYOffset(base + added)
	// Growth above the fold is not "new output": undo the unseen count
	// setContent just attributed to it.
	t.unseen -= added
	if t.unseen < 0 {
		t.unseen = 0
	}
	t.prepended += added
}

// materializeChunk renders the next deferred blocks above the materialized
// window, prepends their lines (and per-block line counts) to the prefix, and
// returns the number of lines added. It stops at whichever comes first: a screen
// of added lines (enough fresh history to scroll through), lazySeedWindow blocks,
// or the deadline the caller set — checking the clock between blocks so one
// expensive block cannot push the step far past its budget. At least one block
// is always rendered, so a caller looping on this makes progress.
func (t *transcript) materializeChunk(deadline time.Time) int {
	if t.matStart == 0 {
		return 0
	}
	if !t.prefixValid || t.prefixWidth != t.width {
		t.rebuildPrefix()
	}
	// Walk the deferred blocks newest-first — that is the direction the offset
	// moves — collecting each block's lines on their own, then prepend them
	// oldest-first.
	screen := t.vp.Height()
	from := t.matStart
	var chunks [][]string
	added := 0
	for from > 0 && len(chunks) < lazySeedWindow && added < screen {
		from--
		block := t.appendBlockLines(nil, from)
		chunks = append(chunks, block)
		added += len(block)
		if time.Now().After(deadline) {
			break
		}
	}
	if len(chunks) == 0 {
		return 0
	}
	counts := make([]int, 0, len(chunks))
	var head []string
	for i := len(chunks) - 1; i >= 0; i-- {
		counts = append(counts, len(chunks[i]))
		head = append(head, chunks[i]...)
	}
	t.prefixLines = append(head, t.prefixLines...)
	t.prefixCounts = append(counts, t.prefixCounts...)
	t.matStart = from
	return added
}

// takePrepend returns and clears the number of content lines the lazy seed
// inserted above the previous top since the last call. The model uses it to
// shift a live selection's content-line anchors so the highlight keeps pointing
// at the same text.
func (t *transcript) takePrepend() int {
	n := t.prepended
	t.prepended = 0
	return n
}

// seedPending reports whether a seed step would actually materialize something:
// deferred history is left above the materialized window AND the viewport still
// sits inside the top screen, which is where a step fills from (extendSeed stops
// as soon as a screen of fresh history is above the position, so an offset at or
// past the viewport height has nothing to gain from another step — the chain must
// not spin on it). It is false while the transcript is pinned to the live tail —
// reading history is what materializing is for — and before the first layout, so
// an idle screen never keeps a tick chain alive.
func (t transcript) seedPending() bool {
	if t.matStart == 0 || t.width <= 0 || t.vp.Height() <= 0 {
		return false
	}
	if t.follow && t.overflowing() {
		return false
	}
	return t.vp.YOffset() < t.vp.Height()
}

// layoutAt lays the prefix + live tail out at width w and pushes the render
// into the viewport. A width change invalidates the stored prefix wrap, so the
// window is re-rendered at the new width on the next content build.
func (t *transcript) layoutAt(w int) {
	if w != t.width {
		t.prefixValid = false
	}
	t.width = w
	t.vp.SetWidth(w)
	t.setContent()
}

// beginBatch suspends reflow until endBatch so a bulk append (seedTranscript
// replaying hundreds of blocks) pays for one layout pass instead of one per
// block. Nesting is counted; only the outermost endBatch re-renders.
func (t *transcript) beginBatch() { t.batchDepth++ }

// endBatch closes the outermost batch and lays the transcript out once.
func (t *transcript) endBatch() {
	if t.batchDepth > 0 {
		t.batchDepth--
	}
	if t.batchDepth == 0 {
		t.reflow()
	}
}

// setContent renders the full content (committed prefix + live tail) into the
// viewport and caches its lines for content-anchored mouse selection (see
// lines).
func (t *transcript) setContent() {
	before := t.vp.TotalLineCount()
	t.lines = t.renderContent()
	// Hand the viewport the slice the transcript already split instead of the
	// raw string: SetContent would split the whole body a second time on every
	// streaming reflow. Neither side mutates the slice.
	t.vp.SetContentLines(t.lines)
	if t.follow {
		// Pinned: nothing can be waiting below the fold.
		t.unseen = 0
		return
	}
	// Only growth the viewport cannot show is "unseen". When everything still
	// fits (or the offset was clamped back to the end), AtBottom is true and
	// there is nothing below the fold to announce — counting it anyway is what
	// raised the phantom "N new lines" notice on startup, when the banner
	// itself briefly filled a not-yet-pinned viewport.
	if t.vp.AtBottom() {
		t.unseen = 0
		return
	}
	if after := t.vp.TotalLineCount(); after > before {
		// Approximate, but that is all the notice needs: line-count growth is a
		// faithful signal that new output landed while the user was reading
		// history (width re-wraps may over-count slightly; harmless).
		t.unseen += after - before
	}
}

// contentLines returns the cached full-content lines the selection anchors
// into. Empty before the first reflow.
func (t *transcript) contentLines() []string { return t.lines }

// renderContent builds the transcript's full content lines: the committed
// prefix followed by the live tail, which alone is re-rendered every pass.
// Committed blocks never re-render on the streaming path — a delta only pays
// for the streaming assistant block and any running cards. cardSpans is rebuilt
// in the same walk so a click routes to the card under the cursor, committed or
// live.
func (t *transcript) renderContent() []string {
	if !t.prefixValid || t.prefixWidth != t.width {
		t.rebuildPrefix()
	}
	if t.cardSpans == nil {
		t.cardSpans = map[*toolCard][2]int{}
	} else {
		clear(t.cardSpans)
	}
	if t.groupSpans == nil {
		t.groupSpans = map[*exploreGroup][2]int{}
	} else {
		clear(t.groupSpans)
	}
	lines := append(t.lines[:0], t.prefixLines...)
	cursor := 0
	for j, count := range t.prefixCounts {
		i := t.matStart + j
		t.recordSpan(i, cursor, cursor+count-1)
		cursor += count
	}
	for i := t.matEnd; i < len(t.blocks); i++ {
		lines = t.appendBlockLines(lines, i)
		t.recordSpan(i, cursor, len(lines)-1)
		cursor = len(lines)
	}
	if len(lines) < len(t.lines) {
		clear(t.lines[len(lines):])
	}
	t.lines = compactRenderLines(lines)
	return t.lines
}

// Keep ordinary frame reuse cheap, but do not retain a huge pointer array
// after a large output/expanded card shrinks. No source/history is removed.
func compactRenderLines(lines []string) []string {
	if cap(lines) > 4096 && len(lines) < cap(lines)/4 {
		return append([]string(nil), lines...)
	}
	return lines
}

// recordSpan records the content-line range block i rendered into, so a click
// can be routed to the card or exploration group under the cursor. The range
// starts after a leading blank separator, which belongs to the layout, not the
// block.
func (t *transcript) recordSpan(i, first, last int) {
	blk := t.blocks[i]
	if blk.role != roleTool {
		return
	}
	if blockLeadBlank(t.blocks, i) {
		first++
	}
	if first > last {
		return
	}
	if blk.group != nil {
		t.groupSpans[blk.group] = [2]int{first, last}
		return
	}
	if blk.card != nil {
		t.cardSpans[blk.card] = [2]int{first, last}
	}
}

// appendBlockLines appends block i's rendered contribution to dst: the block's
// own lines plus, when the user-adjacency rule calls for it, a leading blank
// line separating it from the previous block. This reproduces exactly the lines
// the old full-string join produced for the block, so a prefix built
// incrementally and a tail rendered per frame concatenate into the same
// transcript. User turns keep a blank line on both sides so the bar breathes
// like codex's history cell.
func (t *transcript) appendBlockLines(dst []string, i int) []string {
	if blockLeadBlank(t.blocks, i) {
		dst = append(dst, "")
	}
	return append(dst, strings.Split(t.renderBlock(i), "\n")...)
}

// blockLeadBlank reports whether block i renders with a leading blank
// separator: the user-adjacency rule that gives a user bar room on both sides.
// Card hit-testing skips this line so a click maps to the card's own rows.
func blockLeadBlank(blocks []transcriptBlock, i int) bool {
	return i > 0 && (blocks[i].role == roleUser || blocks[i-1].role == roleUser)
}

// toolCardAt returns the tool card whose rendered block covers content line
// index line, or nil when that line belongs to another block. It reads the
// spans recorded by the last renderContent, so it is only meaningful for clicks
// after the first reflow.
func (t transcript) toolCardAt(line int) *toolCard {
	for card, span := range t.cardSpans {
		if line >= span[0] && line <= span[1] {
			return card
		}
	}
	return nil
}

// exploreGroupAt returns the exploration group whose rendered cell covers
// content line index line, or nil. Like toolCardAt it reads the spans recorded
// by the last renderContent.
func (t transcript) exploreGroupAt(line int) *exploreGroup {
	for g, span := range t.groupSpans {
		if line >= span[0] && line <= span[1] {
			return g
		}
	}
	return nil
}

// groupOf returns the exploration group a card was coalesced into, or nil when
// the card renders as its own block.
func (t transcript) groupOf(c *toolCard) *exploreGroup {
	for i := range t.blocks {
		if g := t.blocks[i].group; g != nil {
			for _, m := range g.cards {
				if m == c {
					return g
				}
			}
		}
	}
	return nil
}

// stableBlock reports whether a block's render is immutable: user/system/banner
// turns and finalized assistant turns never change after they are sealed, and a
// finished tool card changes only when the user expands it (toggleCardExpanded
// invalidates the committed prefix). The streaming assistant block and running
// cards must re-render every pass.
func stableBlock(blk transcriptBlock, streaming bool) bool {
	if streaming {
		return false
	}
	switch blk.role {
	case roleUser, roleSystem, roleBanner, roleNotice, roleMeta:
		return true
	case roleReview:
		return true
	case roleAssistant:
		return true
	case roleTool:
		if blk.group != nil {
			return blk.group.stable()
		}
		return blk.card != nil && blk.card.state != cardRunning
	default:
		return false
	}
}

// renderBlock wraps a block's text to the content width and applies the role's
// theme style. Wrapping happens on the raw text (measured in display columns via
// WrapToWidth) before styling so ANSI escapes never confuse the width math and
// no double-width rune is split. Assistant blocks render as Markdown in BOTH
// phases (codex parity): the still-streaming block goes through the same
// renderAssistant as the finalized one, so colors appear incrementally and the
// turn-end render is a no-op instead of a plain→styled flash. Partial Markdown
// (an unclosed fence or emphasis run) renders transiently and converges as more
// text arrives; glamour tolerates the prefix without error.
//
// i is the block's index rather than a copy of it: the assistant path writes its
// render back into the block (see renderAssistant), which needs the element.
func (t *transcript) renderBlock(i int) string {
	blk := t.blocks[i]
	if blk.group != nil {
		return blk.group.render(t.theme, t.width)
	}
	if blk.role == roleTool && blk.card != nil {
		return blk.card.render(t.theme, t.width)
	}
	switch blk.role {
	case roleReview:
		return t.renderReviewBlock(blk)
	case roleNotice:
		return renderNoticeLine(t.theme, t.width, blk.text, blk.noticeFailure)
	case roleBanner:
		return blk.text
	case roleUser:
		return renderUserBlock(t.theme, blk.text, t.width)
	case roleSystem:
		// A system notice carries no marker of its own, so it takes the same
		// content column everything else uses: a user turn leads with "› " and a
		// tool card with "• ", both continuing at two columns. Flush against the
		// margin it was the one row that broke that column — most visibly for an
		// interrupt, which lands directly under the card it stopped.
		return t.theme.System.Render(indentBlock(WrapToWidth(blk.text, contentWidth(t.width)), contentIndent))
	case roleMeta:
		return t.theme.System.Render(indentBlock(WrapToWidth(blk.text, contentWidth(t.width)), contentIndent))
	default:
		return t.renderAssistant(i, blk)
	}
}

// renderAssistant renders an assistant block as Markdown, reusing the previous
// render when the source text, the wrap width and the palette generation are all
// unchanged. While the block is streaming, completed top-level Markdown blocks
// are also reused individually, so a growing answer does not re-run glamour and
// chroma over its already-finished paragraphs/code blocks.
//
// This is the expensive render in the transcript — glamour with syntax
// highlighting costs a few milliseconds for a short answer and tens of
// milliseconds for a long one — and most reflows do not change the block they
// re-render: scrolling into deferred history, a tool card starting or finishing,
// an approval dialog opening, a resize that lands back on the same width. The
// live block is the one case that genuinely changes per reflow, and there the
// text key misses on purpose: the frame it produces is the point.
func (t *transcript) renderAssistant(i int, blk transcriptBlock) string {
	epoch := markdownEpoch()
	streaming := i == t.activeAssistant
	if blk.mdOut != "" && blk.mdFor == blk.text && blk.mdWidth == t.width && blk.mdEpoch == epoch &&
		(streaming || len(blk.mdBlocks) == 0) {
		return blk.mdOut
	}
	var cached []markdownBlockRender
	if blk.mdBlocksWidth == t.width && blk.mdBlocksEpoch == epoch {
		cached = blk.mdBlocks
	}
	var out string
	var blocks []markdownBlockRender
	var ok bool
	if streaming {
		out, blocks, ok = renderMarkdownIncremental(blk.text, t.width, cached)
	}
	if !ok {
		out = renderMarkdown(blk.text, t.width)
		blocks = nil
	}
	t.blocks[i].mdOut = out
	t.blocks[i].mdFor = blk.text
	t.blocks[i].mdWidth = t.width
	t.blocks[i].mdEpoch = epoch
	if streaming {
		t.blocks[i].mdBlocks = blocks
		t.blocks[i].mdBlocksWidth = t.width
		t.blocks[i].mdBlocksEpoch = epoch
	} else {
		t.blocks[i].mdBlocks = nil
		t.blocks[i].mdBlocksWidth = 0
		t.blocks[i].mdBlocksEpoch = 0
	}
	return out
}

// contentIndent is the column the transcript's content starts at: one marker
// cell plus its space ("› ", "• ", "  │ ", "  └ "). Blocks that carry no marker
// indent by this much so their text lines up with the marked ones.
const contentIndent = "  "

// contentWidth is the wrap width for an indented block: the pane minus the
// indent, so an indented line can never overflow into the pane's edge.
func contentWidth(width int) int {
	if width <= len(contentIndent) {
		return width
	}
	return width - len(contentIndent)
}

// indentBlock prefixes every non-empty line with indent, so a multi-line block
// (a notice, a wrapped verdict) sits in the content column as a whole. Blank
// lines stay blank rather than becoming trailing whitespace.
func indentBlock(text, indent string) string {
	lines := splitLines(text)
	for i, ln := range lines {
		if ln == "" {
			continue
		}
		lines[i] = indent + ln
	}
	return joinLines(lines)
}

// renderReviewBlock paints one standalone verdict block (a note whose tool
// card could not be found). Card-attached notes render through
// toolCard.renderNotes instead; both share renderNoteLine.
func (t *transcript) renderReviewBlock(blk transcriptBlock) string {
	if blk.note == nil {
		return ""
	}
	return renderNoteLine(t.theme, t.width, *blk.note)
}

// renderNoteLine paints one gate verdict: white for an allow (a normal
// outcome), a warn color for containment, and an error color for denials and
// blocks. The line wraps to the transcript width; the icon leads.
func renderNoteLine(theme Theme, width int, n judge.Note) string {
	style := theme.Warn
	if n.Kind == judge.NoteApproved {
		style = theme.Approved
	}
	if n.Kind.Failure() {
		style = theme.Error
	}
	return renderNoticeStyled(theme, width, judge.FormatNote(n), style)
}

// renderNoticeLine paints one harness/gate announcement: a warn color for
// approvals and containment (the call proceeds), an error color for denials,
// blocks, and failed announcements. The line wraps to the transcript width; the
// icon leads, and it sits in the content column so it lines up with the call it
// is about.
//
// Both note verdicts and session notices come through here, which is what makes
// "the compaction line looks like the approval line" a property of the code
// rather than a coincidence of two copies of a style choice.
func renderNoticeLine(theme Theme, width int, text string, failure bool) string {
	style := theme.Warn
	if failure {
		style = theme.Error
	}
	return renderNoticeStyled(theme, width, text, style)
}

func renderNoticeStyled(theme Theme, width int, text string, style lipgloss.Style) string {
	// A verdict belongs to the call it graded, so it sits in the same content
	// column as that call's headline, body and gutter — a note flush against the
	// margin read as unrelated to the card it was about.
	return style.Render(indentBlock(WrapToWidth(text, contentWidth(width)), contentIndent))
}

// renderUserBlock renders a user turn as a full-width bar like codex's history
// cell: only the first wrapped line carries the `› ` gutter, continuation lines
// are indented two cells to align, all painted on the User background and padded
// to the transcript width so the background spans edge to edge. A one-line
// vertical padding above and below makes the bar breathe instead of hugging the
// text, while assistant text stays bar-free.
func renderUserBlock(theme Theme, text string, width int) string {
	text = clipRenderText(text)
	avail := width - 2
	if avail < 1 {
		avail = 1
	}
	lines := strings.Split(wrapWebText(text, avail), "\n")
	if width <= 0 {
		for i, ln := range lines {
			if i == 0 {
				lines[i] = theme.User.Render("› " + ln)
			} else {
				lines[i] = theme.User.Render("  " + ln)
			}
		}
		return joinLines(lines)
	}
	content := make([]string, len(lines))
	for i, ln := range lines {
		if i == 0 {
			content[i] = "› " + ln
		} else {
			content[i] = "  " + ln
		}
	}
	bar := theme.User.Width(width).MaxWidth(width).Padding(1, 0, 1, 0)
	return bar.Render(joinLines(content))
}

// splitLines splits on newline without trimming, keeping empty lines so
// multi-paragraph prompts survive the gutter pass.
func splitLines(s string) []string {
	if s == "" {
		return []string{""}
	}
	out := []string{}
	cur := ""
	for _, r := range s {
		if r == '\n' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	out = append(out, cur)
	return out
}

// joinLines is strings.Join(lines, "\n") without importing strings at the
// call site (transcript.go already imports strings, but keep the helper
// dependency-free for tests).
func joinLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	n := 0
	for _, l := range lines {
		n += len(l) + 1
	}
	b := make([]byte, 0, n)
	for i, l := range lines {
		if i > 0 {
			b = append(b, '\n')
		}
		b = append(b, l...)
	}
	return string(b)
}
