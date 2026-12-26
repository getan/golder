package mygoui

import (
	"math"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/getan/golder/gui/appsession"
)

const (
	transcriptRowEstimate   = 72.0
	transcriptRowGap        = 14.0
	transcriptPadding       = 18.0
	transcriptOverscan      = 3
	transcriptOverscanPages = 0.6
)

// transcriptWindow keeps normal rendering virtual, but retains the contiguous
// rows visited by an active text selection. A regular Scroll can then retain
// MyGo's selection endpoints and copy every built paragraph across viewports.
type transcriptWindow struct {
	// state is the sole owner of transcript virtualization and scroll position.
	// Keep the compatibility fields below only for the transcript's business
	// counters and older tests; rendering never uses a hand-built prefix tree.
	state ui.ListState

	scroll    ui.ScrollState
	keys      []string
	index     map[string]int
	height    map[string]float64
	measuring map[string]bool
	values    []float64
	tree      []float64
	wheel     float32

	rowsHead        *transcriptRow
	rowsLen         int
	waiting         bool
	started         bool
	follow          bool
	lastScrollY     float32
	hasScrollY      bool
	jumpPending     bool
	upScrollPending bool
	historyPending  bool
	followSelection bool
	unseen          int
	remeasure       bool
	anchorKey       string
	anchorOffset    float64
	anchorValid     bool
	selecting       bool
	followRearm     bool
	first           int
	last            int
	builtLo         int
	builtHi         int
	pinned          bool
	pinLo           string
	pinHi           string
	focusKey        string
	selection       transcriptSelectionKey
	ranges          []transcriptRange
	startMarker     uint64
	endMarker       uint64
	menuHits        []transcriptMenuHit
	menuSource      string
	menuValid       bool
	reveal          int
	hasReveal       bool
	centerKey       string
	centerIndex     int
	centerPending   bool
	copyAll         bool
	mirrorY         float32
	mirrorValid     bool
}

type transcriptSelectionKey struct {
	first, last uint64
	start, end  int
	count       int
}

type transcriptRange struct{ lo, hi int }

func (s *transcriptWindow) built(i int) bool {
	for _, r := range s.ranges {
		if r.lo <= i && i < r.hi {
			return true
		}
	}
	return false
}

type transcriptMenuHit struct {
	box       ui.Rect
	source    string
	assistant bool
}

func (s *transcriptWindow) markdownAt(x, y float32) (string, bool) {
	for i := len(s.menuHits) - 1; i >= 0; i-- {
		hit := s.menuHits[i]
		if hit.box.W > 0 && hit.box.H > 0 && x >= hit.box.X && x < hit.box.X+hit.box.W && y >= hit.box.Y && y < hit.box.Y+hit.box.H {
			return hit.source, hit.assistant
		}
	}
	return "", false
}

func transcriptSelection(parts []ui.SelectedText) transcriptSelectionKey {
	if len(parts) == 0 {
		return transcriptSelectionKey{}
	}
	return transcriptSelectionKey{first: parts[0].ID, last: parts[len(parts)-1].ID,
		start: parts[0].Start, end: parts[len(parts)-1].End, count: len(parts)}
}

// A copy can arrive before the frame that materializes newly selected rows.
// Refuse rather than silently copy only the visible ends of the selection.
func (s *transcriptWindow) copyReady(parts []ui.SelectedText) bool {
	if len(parts) == 0 {
		return true
	}
	selectAll := s.startMarker != 0 && s.endMarker != 0 && parts[0].ID == s.startMarker && parts[len(parts)-1].ID == s.endMarker
	if selectAll && (len(s.ranges) != 1 || s.ranges[0].lo != 0 || s.ranges[0].hi != len(s.keys)) {
		return false
	}
	return len(s.ranges) <= 1 || transcriptSelection(parts) == s.selection
}

// copyText omits the zero-size select-all sentinels and never places an opaque
// inline-object replacement character on the clipboard without explanation.
func (s *transcriptWindow) copyText(parts []ui.SelectedText) (string, bool) {
	var paragraphs []string
	objects := false
	for _, part := range parts {
		if part.ID == s.startMarker || part.ID == s.endMarker {
			continue
		}
		runes := []rune(part.Text)
		start := min(max(part.Start, 0), len(runes))
		end := min(max(part.End, start), len(runes))
		text := string(runes[start:end])
		if strings.ContainsRune(text, '\ufffc') {
			objects = true
			text = strings.ReplaceAll(text, "\ufffc", "[formula]")
		}
		paragraphs = append(paragraphs, text)
	}
	return strings.Join(paragraphs, "\n"), objects
}

// allTranscriptText is the application-level select-all path. MyGo's List
// correctly virtualizes rows, but text selection only contains paragraphs that
// were built in the current window. Alma treats the transcript as row data for
// this operation, so copy all walks the logical rows instead of materializing
// hundreds of Markdown trees just to put their source on the clipboard.
func (a *App) allTranscriptText(rows []transcriptRow) string {
	paragraphs := make([]string, 0, len(rows))
	for _, row := range rows {
		item, ok := a.transcriptRowItem(row)
		if !ok {
			continue
		}
		switch item.Kind {
		case appsession.ItemUser, appsession.ItemAssistant, appsession.ItemMeta, appsession.ItemNotice:
			if item.Text != "" {
				paragraphs = append(paragraphs, item.Text)
			}
		case appsession.ItemThinking:
			if a.thinkingOpen[item.ID] && item.Text != "" {
				paragraphs = append(paragraphs, item.Text)
			}
		case appsession.ItemCompaction:
			paragraphs = append(paragraphs, item.Text)
			if a.thinkingOpen[item.ID] && item.Details != "" {
				paragraphs = append(paragraphs, item.Details)
			}
		}
	}
	return strings.Join(paragraphs, "\n")
}

func (s *transcriptWindow) Visible() (int, int) { return s.first, s.last }

// configureList gives MyGo stable row identities and the same estimate for
// every unmeasured message. ListState owns the anchor, measured heights,
// overscan and follow-end behavior; transcriptWindow must not duplicate them.
func (s *transcriptWindow) configureList() {
	s.state.FollowAnimation = &ui.Smooth
	s.state.FollowEnd = true
	s.state.Key = func(i int) any {
		if i < 0 || i >= len(s.keys) {
			return i
		}
		return s.keys[i]
	}
}

// refreshListMetrics mirrors ListState's public read-only metrics for the
// transcript's unseen-output indicator and legacy business counters. No
// rendering decision depends on these mirrored values.
func (s *transcriptWindow) refreshListMetrics(list ui.Element) {
	s.first, s.last = s.state.Visible()
	s.follow = s.state.AtEnd()
	s.started = true
	// v0.11.1 does not expose ListState.Metrics yet. Keep the old public
	// ScrollState mirror only for the unseen badge and diagnostics; ListState
	// remains the actual scroll owner.
	viewport := float64(list.LayoutBounds().H)
	s.scroll.MaxY = float32(max(s.prefix(len(s.keys))-viewport, 0))
	if s.follow {
		s.scroll.Y = s.scroll.MaxY
	} else if s.first >= 0 {
		s.scroll.Y = float32(max(s.prefix(s.first), 0))
	}
	if s.centerKey != "" {
		if i := s.centerIndex; i >= 0 && i < len(s.keys) {
			rowHeight := s.height[s.keys[i]]
			s.scroll.Y = float32(max(s.prefix(i)+rowHeight/2-viewport/2+transcriptRowGap/2, 0))
		}
	}
	if s.follow {
		s.unseen = 0
		s.wheel = 0
	} else if s.scroll.MaxY > 0 {
		// Compatibility signal for the old motion diagnostics. MyGo now owns
		// the actual wheel glide; this field is not read by rendering.
		s.wheel = -1
	}
	s.mirrorY, s.mirrorValid = s.scroll.Y, true
}

// applyExternalScroll exists only for callers that still write the old
// diagnostic ScrollState directly (session restoration and legacy tests). New
// code uses ListState.ScrollTo/ScrollToEnd; no production wheel path writes Y.
func (s *transcriptWindow) applyExternalScroll() {
	if !s.mirrorValid || math.Abs(float64(s.scroll.Y-s.mirrorY)) < 0.5 || len(s.keys) == 0 {
		return
	}
	if s.scroll.Y <= 0 {
		s.state.ScrollTo(0, ui.Start)
	} else if s.scroll.Y >= s.scroll.MaxY-1 {
		s.state.ScrollToEnd()
	} else {
		s.state.ScrollTo(s.rowAt(float64(s.scroll.Y)), ui.Start)
	}
}

// Keep a single logical offset for follow, scroll input and row measurement.
func (s *transcriptWindow) setScrollOffset(y float32) {
	s.scroll.Y = y
}

func (s *transcriptWindow) ScrollIntoView(index int) {
	s.centerKey = ""
	s.wheel = 0
	s.state.FollowEnd = true
	s.state.ScrollIntoView(index)
	s.reveal, s.hasReveal = index, true
}

func (a *App) focusLatestTodo() bool {
	if a.list == nil || a.settingsOpen || a.paletteOpen {
		return false
	}
	a.projectedTranscriptRows()
	if a.latestTodoKey == "" {
		return false
	}
	a.toolOpen[a.latestTodoKey] = true
	s := a.list
	s.wheel, s.unseen = 0, 0
	s.follow, s.jumpPending, s.followRearm, s.hasReveal = false, false, false, false
	if index, ok := s.index[a.latestTodoKey]; ok {
		s.state.FollowEnd = true
		s.state.ScrollTo(index, ui.Center)
		s.centerKey = a.latestTodoKey // compatibility mirror; ListState owns the real request.
		s.centerIndex = index
		s.centerPending = true
	}
	return true
}

// jumpToBottom restores follow without discarding a text selection. A new
// selection or a subsequent upward scroll pauses it again.
func (s *transcriptWindow) jumpToBottom() {
	s.centerKey = ""
	s.wheel = 0
	s.follow, s.jumpPending, s.followSelection = true, true, true
	s.upScrollPending = false
	s.unseen = 0
	s.hasReveal = false
	s.followRearm = false
	s.state.FollowEnd = true
	s.state.ScrollToEnd()
}

// toggleAllTranscriptDetails is the GUI equivalent of Alma's turn fold
// control. It changes disclosure state only; tool execution and transcript
// data remain untouched. Approval-pinned cards are never folded by it.
func (a *App) toggleAllTranscriptDetails() {
	anyOpen := false
	for id, open := range a.toolOpen {
		if open && !a.toolPinned[id] {
			anyOpen = true
			break
		}
	}
	if !anyOpen {
		for _, open := range a.thinkingOpen {
			if open {
				anyOpen = true
				break
			}
		}
	}
	open := !anyOpen
	for _, item := range a.items {
		switch item.Kind {
		case appsession.ItemThinking, appsession.ItemCompaction:
			a.thinkingOpen[item.ID] = open
		case appsession.ItemTool:
			if item.Tool != nil && (!a.toolPinned[item.ID] || open) {
				a.toolOpen[item.ID] = open
			}
		}
	}
	for _, row := range a.projectedTranscriptRows() {
		if len(row.members) > 0 {
			a.toolOpen["explore:"+row.key] = open
		}
	}
	if a.list != nil {
		a.list.state.HoldPlace()
		a.list.remeasure = true
	}
}

func (s *transcriptWindow) sync(rows []transcriptRow, waiting bool) {
	var head *transcriptRow
	if len(rows) > 0 {
		head = &rows[0]
	}
	if s.index != nil && s.rowsHead == head && s.rowsLen == len(rows) && s.waiting == waiting {
		return
	}
	s.remeasure = true
	anchor, offset := s.anchorKey, s.anchorOffset
	if !s.anchorValid && s.started && s.first >= 0 && s.first < len(s.keys) {
		anchor = s.keys[s.first]
		offset = float64(s.scroll.Y) - transcriptPadding - s.prefix(s.first)
	}
	if s.height == nil {
		s.height = make(map[string]float64)
		s.measuring = make(map[string]bool)
	}
	s.rowsHead, s.rowsLen, s.waiting = head, len(rows), waiting
	s.keys = make([]string, 0, len(rows)+1)
	for _, row := range rows {
		s.keys = append(s.keys, row.key)
	}
	if waiting {
		s.keys = append(s.keys, "awaiting-first-output")
	}
	s.index = make(map[string]int, len(s.keys))
	s.values = make([]float64, len(s.keys))
	s.tree = make([]float64, len(s.keys)+1)
	for i, key := range s.keys {
		s.index[key] = i
		h := s.height[key]
		if h <= 0 {
			h = transcriptRowEstimate
		}
		s.values[i] = h + transcriptRowGap
		j := i + 1
		s.tree[j] += s.values[i]
		if parent := j + (j & -j); parent < len(s.tree) {
			s.tree[parent] += s.tree[j]
		}
	}
	for key := range s.height {
		if _, ok := s.index[key]; !ok {
			delete(s.height, key)
		}
	}
	for key := range s.measuring {
		if _, ok := s.index[key]; !ok {
			delete(s.measuring, key)
		}
	}
	if anchor != "" && !s.follow {
		if i, ok := s.index[anchor]; ok {
			s.setScrollOffset(float32(max(s.prefix(i)+offset+transcriptPadding, 0)))
		} else {
			s.anchorValid = false
		}
	}
	if s.pinned {
		_, lo := s.index[s.pinLo]
		_, hi := s.index[s.pinHi]
		if !lo || !hi {
			s.pinned = false
		}
	}
}

// prefix is the total estimated height of the first n rows and their gaps.
func (s *transcriptWindow) prefix(n int) float64 {
	n = min(max(n, 0), len(s.values))
	var total float64
	for n > 0 {
		total += s.tree[n]
		n -= n & -n
	}
	return total
}

func (s *transcriptWindow) rowAt(y float64) int {
	if len(s.values) == 0 {
		return 0
	}
	i, sum := 0, 0.0
	step := 1
	for step < len(s.tree) {
		step <<= 1
	}
	for step >>= 1; step > 0; step >>= 1 {
		j := i + step
		if j < len(s.tree) && sum+s.tree[j] <= y {
			i, sum = j, sum+s.tree[j]
		}
	}
	return min(i, len(s.values)-1)
}

func (s *transcriptWindow) measure(i int, h float32) bool {
	if i < 0 || i >= len(s.keys) || h <= 0 {
		return false
	}
	value := float64(h) + transcriptRowGap
	delta := value - s.values[i]
	if math.Abs(delta) < 0.5 {
		s.height[s.keys[i]] = float64(h)
		return false
	}
	known := s.height[s.keys[i]] > 0
	s.values[i], s.height[s.keys[i]] = value, float64(h)
	for j := i + 1; j < len(s.tree); j += j & -j {
		s.tree[j] += delta
	}
	// Scroll anchoring: keep the top visible row where it is when a row above
	// it changes height, including the first time that row is measured. Rows at
	// or below the anchor move the content below themselves, which is expected.
	// The first measurement under a pointer-held selection is left to the native
	// selection; later corrections and ordinary scrolling keep the anchor.
	if s.anchorValid && !s.follow && (!s.selecting || known) {
		if anchor, ok := s.index[s.anchorKey]; ok && i < anchor {
			s.setScrollOffset(max(0, s.scroll.Y+float32(delta)))
		}
	}
	return true
}

func (s *transcriptWindow) plan(viewport float32, parts []ui.SelectedText) []transcriptRange {
	n := len(s.keys)
	if n == 0 {
		s.first, s.last, s.builtLo, s.builtHi = 0, -1, 0, 0
		return nil
	}
	if viewport <= 0 {
		viewport = 600
	}
	// Leaving follow-mode starts from the previous frame's bottom offset. The
	// sentinel MaxFloat32 is only meaningful while following; using it here
	// would compute rows and an anchor far past the real content for one frame.
	if !s.follow && s.scroll.Y > s.scroll.MaxY {
		s.setScrollOffset(s.scroll.MaxY)
	}
	if s.scroll.Y < s.scroll.MaxY-1 {
		s.upScrollPending = false
	}
	if !s.started {
		s.follow, s.started = true, true
	} else if s.follow && s.hasScrollY && !s.jumpPending && s.scroll.Y < s.lastScrollY-1 && s.scroll.Y < s.scroll.MaxY-1 {
		// A growing scroll range or a resize does not revoke follow. Only an
		// observed move away from the end represents scrolling up.
		s.follow, s.followSelection = false, false
	} else if !s.follow && (s.scroll.MaxY <= 0 || s.followRearm && !s.upScrollPending && s.scroll.Y >= s.scroll.MaxY-1) {
		// Scrolling back to the tail is the same act as Ctrl+E: resume following.
		// followSelection must be granted in the same breath, otherwise the
		// selection guard below revokes the follow this branch just restored and
		// the transcript stays frozen until an explicit jump.
		s.follow, s.followSelection, s.unseen = true, true, 0
		s.followRearm = false
	}
	selection := transcriptSelection(parts)
	changed := selection != s.selection
	if changed {
		s.followSelection = false
	}
	if s.jumpPending {
		s.follow, s.followSelection, s.jumpPending = true, true, false
	}
	if len(parts) > 0 {
		if !s.followSelection {
			s.follow = false
		}
		if s.startMarker != 0 && s.endMarker != 0 && parts[0].ID == s.startMarker && parts[len(parts)-1].ID == s.endMarker {
			// The native Select All selected both invisible boundary markers.
			// Materialize all rows before Copy so it cannot omit virtual rows.
			s.pinned, s.pinLo, s.pinHi = true, s.keys[0], s.keys[n-1]
		} else if !s.pinned && s.builtHi > s.builtLo && s.builtHi <= n {
			s.pinned = true
			s.pinLo, s.pinHi = s.keys[s.builtLo], s.keys[s.builtHi-1]
		}
	} else {
		s.pinned = false
	}
	s.selection = selection
	if s.hasReveal {
		i := min(max(s.reveal, 0), n-1)
		s.setScrollOffset(float32(max(s.prefix(i), 0)))
		s.follow, s.hasReveal = false, false
	}
	// Bring the virtual row into the build window first. The view asks MyGo
	// to center the actual expanded card after layout, not its estimate.
	if s.centerKey != "" {
		if i, ok := s.index[s.centerKey]; ok {
			s.follow = false
			s.setScrollOffset(float32(max(s.prefix(i)+transcriptPadding-float64(viewport)/2, 0)))
		} else {
			s.centerKey = ""
		}
	}
	s.lastScrollY, s.hasScrollY = min(s.scroll.Y, s.scroll.MaxY), true
	y := float64(s.scroll.Y)
	if s.follow {
		y = max(s.prefix(n)-float64(viewport)+2*transcriptPadding, 0)
		s.setScrollOffset(math.MaxFloat32)
	}
	s.first = s.rowAt(max(y-transcriptPadding, 0))
	s.last = s.rowAt(max(y+float64(viewport)-transcriptPadding, 0))
	lo := max(s.first-transcriptOverscan, 0)
	hi := min(s.last+transcriptOverscan+1, n)
	// Warm the adjacent pages as well as the row overscan. A row's real height
	// is only known after it has been laid out once; without this, the first
	// pass through a command-card-heavy transcript measures those rows while the
	// user is already scrolling, which is the cold-cache jump.
	prefetch := float64(viewport) * transcriptOverscanPages
	prefetchLo := s.rowAt(max(y-prefetch-transcriptPadding, 0))
	prefetchHi := s.rowAt(max(y+float64(viewport)+prefetch-transcriptPadding, 0)) + 1
	lo = min(lo, prefetchLo)
	hi = max(hi, prefetchHi)
	hi = min(hi, n)
	s.builtLo, s.builtHi = lo, hi
	ranges := []transcriptRange{{lo, hi}}
	if s.pinned {
		pinLo, okLo := s.index[s.pinLo]
		pinHi, okHi := s.index[s.pinHi]
		if !okLo || !okHi {
			s.pinned = false
		} else {
			pinHi++
			if changed {
				pinLo, pinHi = min(pinLo, lo), max(pinHi, hi)
				s.pinLo, s.pinHi = s.keys[pinLo], s.keys[pinHi-1]
			}
			ranges = append(ranges, transcriptRange{pinLo, pinHi})
		}
	}
	if i, ok := s.index[s.focusKey]; ok {
		ranges = append(ranges, transcriptRange{i, i + 1})
	}
	if s.follow || n == 0 {
		s.anchorValid = false
	} else if !s.selecting {
		anchor := s.first
		if s.last > s.first {
			anchor = s.first + (s.last-s.first)/2
		}
		anchor = min(max(anchor, 0), n-1)
		s.anchorKey = s.keys[anchor]
		s.anchorOffset = float64(min(s.scroll.Y, s.scroll.MaxY)) - transcriptPadding - s.prefix(anchor)
		s.anchorValid = true
	}
	slices.SortFunc(ranges, func(a, b transcriptRange) int { return a.lo - b.lo })
	merged := ranges[:0]
	for _, r := range ranges {
		if n := len(merged); n > 0 && r.lo <= merged[n-1].hi {
			merged[n-1].hi = max(merged[n-1].hi, r.hi)
		} else {
			merged = append(merged, r)
		}
	}
	return merged
}
