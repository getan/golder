package mygoui

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/getan/golder/gui/appsession"
	"github.com/getan/golder/internal/explore"
)

type explorePresentation struct {
	running, failed bool
	pending         int
	envelope        string
	mixed           bool
	summary         []explore.Row
	moreCalls       int
}

type explorePresentationCache struct {
	signature string
	present   explorePresentation
}

func exploreEnvelope(st *appsession.ToolState) string {
	if st == nil {
		return ""
	}
	env, _ := st.Details["envelope"].(string)
	if env == "sandbox" || env == "bare" {
		return env
	}
	return ""
}

func exploreEnvelopeMarker(env string) string {
	switch env {
	case "sandbox":
		return "·sandbox"
	case "bare":
		return "·unconfined"
	default:
		return ""
	}
}

func (a *App) explorePresentation(row transcriptRow) explorePresentation {
	if a.exploreCache == nil {
		a.exploreCache = map[string]explorePresentationCache{}
	}
	var signature strings.Builder
	signature.WriteString(row.key)
	for _, member := range row.members {
		item, ok := a.transcriptRowItem(member)
		if !ok || item.Tool == nil {
			continue
		}
		st := item.Tool
		fmt.Fprintf(&signature, "\x00%s:%s:%t:%t:%t:%d:%s:%v", item.ID, st.Name, st.Running, st.Error, item.Done, len(member.approvals), exploreEnvelope(st), st.Input)
	}
	sig := signature.String()
	if cached, ok := a.exploreCache[row.key]; ok && cached.signature == sig {
		return cached.present
	}
	var result explorePresentation
	var summary explore.Builder
	shown := 0
	for _, member := range row.members {
		item, ok := a.transcriptRowItem(member)
		if !ok || item.Tool == nil {
			continue
		}
		st := item.Tool
		result.running = result.running || st.Running
		result.failed = result.failed || st.Error || item.Failed
		result.pending += len(member.approvals)
		env := exploreEnvelope(st)
		if env != "" {
			if result.envelope == "" {
				result.envelope = env
			} else if result.envelope != env {
				result.mixed = true
			}
		}
		// A long run is one list row. Bound the text assembled for its preview
		// while still scanning every call for status, approvals and envelopes.
		if shown < 128 {
			summary.Add(st.Name, st.Input, env)
			shown++
		} else {
			result.moreCalls++
		}
	}
	result.summary = summary.Finish()
	if len(a.exploreCache) >= 1024 {
		a.exploreCache = map[string]explorePresentationCache{}
	}
	a.exploreCache[row.key] = explorePresentationCache{signature: sig, present: result}
	return result
}

// exploreGroupView folds a run into one list row. A pending decision and every
// non-routine verdict stay visible even while the individual calls are folded.
func (a *App) exploreGroupView(c *ui.Context, row transcriptRow) {
	t := c.Theme()
	group := a.explorePresentation(row)
	head := "Explored"
	if group.running {
		head = "Exploring"
	}
	if len(row.members) > 1 {
		head += fmt.Sprintf(" · %d calls", len(row.members))
	}
	if group.failed {
		head += " · failed"
	}
	if group.pending > 0 {
		head += " · approval required"
	}
	if group.mixed {
		head += " · mixed sandbox/unconfined"
	} else {
		if marker := exploreEnvelopeMarker(group.envelope); marker != "" {
			head += " " + marker
		}
	}
	key := "explore:" + row.key
	// Keep activity runs compact even while they stream. The summary and any
	// pending approval remain visible; the reader can open the rail when they
	// need individual calls. This matches Alma's activity segment more closely
	// than expanding every read/search in the middle of a turn.
	open := a.toolOpen[key]
	ui.Column(c.Key(key)).Gap(4).Children(func() {
		disclosure := ui.Collapsible(c.Key("header"), head, &open, func() {
			if !open {
				return
			}
			for i, member := range row.members {
				item, ok := a.transcriptRowItem(member)
				if ok {
					// A long settled activity rail keeps its headers cheap. Only
					// live/approval members and the newest few details are built;
					// older completed output remains available by opening its card.
					defaultOpen := len(row.members) <= 12 || toolIsLive(item) || len(member.approvals) > 0 || i >= len(row.members)-4
					a.toolCardDetailsWithDefault(c, item, member.notes, member.approvals, defaultOpen)
				}
			}
		})
		if group.failed {
			disclosure.TextColor(t.Danger)
		}
		a.toolOpen[key] = open
		if open {
			return
		}
		// Bound the collapsed preview: the full, selectable calls and outputs
		// are available by expanding, without making a long search burst tall.
		ui.Column(c.Key("summary")).MarginStart(20).Gap(3).Children(func() {
			const maxRows = 4
			for _, line := range group.summary[:min(len(group.summary), maxRows)] {
				ui.Row(c).Gap(5).MinWidth(0).Children(func() {
					ui.Text(c, oneLine(line.Text, 320)).Grow(1).MinWidth(0).FontSize(11.5).TextColor(t.TextMuted).SingleLine().Ellipsis("…")
					if group.mixed {
						if marker := exploreEnvelopeMarker(line.Envelope); marker != "" {
							ui.Text(c, marker).FontSize(11.5).TextColor(t.TextMuted).SingleLine()
						}
					}
				})
			}
			if more := len(group.summary) - maxRows; more > 0 {
				ui.Text(c, fmt.Sprintf("… %d more steps", more)).FontSize(11).TextColor(t.TextMuted)
			}
			if group.moreCalls > 0 {
				ui.Text(c, fmt.Sprintf("… %d more calls", group.moreCalls)).FontSize(11).TextColor(t.TextMuted)
			}
			if group.running {
				ui.Text(c, "◌ Following the thread").FontSize(11).TextColor(t.TextMuted)
			}
			for _, member := range row.members {
				for _, index := range member.notes {
					if index >= 0 && index < len(a.items) {
						a.noteLine(c, a.items[index])
					}
				}
				for _, index := range member.approvals {
					if index >= 0 && index < len(a.pending) {
						a.approvalCard(c, a.pending[index])
					}
				}
			}
		})
	})
}
