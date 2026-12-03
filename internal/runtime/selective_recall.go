package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/memory"
	"github.com/getan/golder/internal/redact"
)

var preferenceCue = regexp.MustCompile(`(?i)\b(?:my (?:usual|preferred)|as i usually|across (?:my|our) projects)\b|我(?:平时|平常|惯用|一贯|通常|偏好)|跨项目`)
var historyCue = regexp.MustCompile(`(?i)\b(?:last time|previous(?:ly)?|prior|earlier|existing convention|as before)\b|上次|之前|先前|此前|以往`)
var historyAction = regexp.MustCompile(`(?i)\b(?:reuse|follow|apply|keep|same|carry over)\b|沿用|照着|按照|遵循|复用|保持|承接`)

var decisionCue = regexp.MustCompile(`(?i)\b(?:conventions?|polic(?:y|ies)|decisions?|rules?|standards?|procedures?|workflows?|preferences?|always|must|require[sd]?)\b|约定|惯例|规范|规则|流程|决定|偏好|一律|必须|固定`)

// An intent needs both a historical dependency and a narrow topic. These
// are literal categories, not stopwords or an invitation to search the prompt.
var recallTopics = [][]string{
	{"format", "template", "格式", "模板"},
	{"language", "语言", "用中文", "用英文"},
	{"indentation", "tabs", "spaces", "缩进", "制表符"},
	{"naming", "命名"},
	{"release", "deployment", "发布", "部署"},
	{"installation", "installer", "安装"},
	{"testing", "测试"},
	{"logging", "日志"},
	{"architecture", "架构"},
	{"commit", "提交"},
	{"review", "评审", "审查"},
}

func topicIn(text, term string) bool {
	if term[0] >= 128 {
		return strings.Contains(text, term)
	}
	for _, word := range strings.FieldsFunc(text, func(r rune) bool { return r < 'a' || r > 'z' }) {
		if word == term || word == term+"s" {
			return true
		}
	}
	return false
}

func recallIntent(text string) (memory.Scope, [][]string) {
	var scope memory.Scope
	switch {
	case preferenceCue.MatchString(text):
		scope = memory.ScopeGlobal
	case historyCue.MatchString(text) && historyAction.MatchString(text):
		scope = memory.ScopeProjects // the query may also consider the current session
	default:
		return "", nil
	}
	text = strings.ToLower(text)
	var topics [][]string
	for _, topic := range recallTopics {
		for _, term := range topic {
			if topicIn(text, term) {
				topics = append(topics, topic)
				break
			}
		}
	}
	if len(topics) == 0 || len(topics) > 2 {
		return "", nil
	}
	return scope, topics
}

// A matching earlier answer is sufficient reason to abstain, not proof that
// the answer is correct. Ignore user-role placeholders and terse topic mentions.
func recallAlreadyInView(msgs agentcore.MessageList, topics [][]string) bool {
	for i := len(msgs) - 1; i >= max(0, len(msgs)-20); i-- {
		var text string
		switch m := msgs[i].(type) {
		case agentcore.UserMessage:
			if m.InputID != "" {
				candidate := agentcore.ContentToText(m.Content)
				if !historyCue.MatchString(candidate) && !preferenceCue.MatchString(candidate) {
					text = candidate
				}
			}
		case agentcore.AssistantMessage:
			text = agentcore.ContentToText(m.Content)
		case agentcore.CompactionMessage:
			text = m.Summary
		}
		if decisionCue.MatchString(text) && recallTopicMatches(strings.ToLower(text), topics) {
			return true
		}
	}
	return false
}

func recallTopicMatches(text string, topics [][]string) bool {
	if len(topics) == 0 {
		return false
	}
	for _, topic := range topics {
		matched := false
		for _, term := range topic {
			if topicIn(text, term) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func (p *MemoryReminderProvider) selectiveRecall(ctx context.Context, msgs agentcore.MessageList, now time.Time) (string, bool) {
	if len(msgs) == 0 {
		return "", false
	}
	// Only a genuine input at the request boundary gets a lookup. A later tool
	// result, scheduled message or model continuation cannot reactivate it.
	input, ok := msgs[len(msgs)-1].(agentcore.UserMessage)
	if !ok || input.InputID == "" {
		return "", false
	}
	text := agentcore.ContentToText(input.Content)
	scope, topics := recallIntent(text)
	reason := ""
	switch {
	case scope == "" || len(recallUnits(text)) < p.minUnits():
		scope, reason = "", "no specific history dependency"
	case recallAlreadyInView(msgs[:len(msgs)-1], topics):
		scope, reason = "", "topic already in context"
	case len([]rune(text)) > 1000:
		scope, reason = "", "input too broad for automatic recall"
	}
	// A batch of steering inputs is one model request; count all actual input
	// submissions for cooldown, but only the latest may trigger a search.
	start := len(msgs) - 1
	for start > 0 {
		u, ok := msgs[start-1].(agentcore.UserMessage)
		if !ok || u.InputID == "" {
			break
		}
		start--
	}
	stats := RecallStats{LastAt: now}
	defer func() {
		// repeated requests are not new decisions for the status counters
		if stats.LastReason != "already considered this input" {
			recordRecall(stats)
		}
	}()
	for _, msg := range msgs[start : len(msgs)-1] {
		if _, err := p.Store.ReserveRecall(ctx, p.SessionID, msg.(agentcore.UserMessage).InputID, "", now); err != nil {
			stats.LastReason = "recall state unavailable"
			return "", false
		}
	}
	blocked, err := p.Store.ReserveRecall(ctx, p.SessionID, input.InputID, scope, now)
	if err != nil {
		stats.LastReason = "recall state unavailable"
		return "", false
	}
	if blocked != "" {
		stats.LastReason = blocked
		return "", false
	}
	if scope == "" {
		stats.LastReason = reason
		return "", false
	}
	opts := memory.SearchOptions{Limit: defaultMemoryReminderLimit, SkipCheckpoint: true, ReconcileFirst: p.reconcileDue(now)}
	if scope == memory.ScopeGlobal {
		opts.Scopes = []memory.ScopeRef{{Scope: memory.ScopeGlobal}}
		opts.Types = []memory.Type{memory.TypeUser, memory.TypeFeedback}
		stats.Global = 1
	} else {
		for _, ref := range p.Scopes {
			if ref.Scope == memory.ScopeProjects && ref.ScopeID != "" || ref.Scope == memory.ScopeSessions && ref.ScopeID == p.SessionID {
				opts.Scopes = append(opts.Scopes, ref)
			}
		}
		if len(opts.Scopes) == 0 {
			stats.LastReason = "no current project or session scope"
			return "", false
		}
	}
	stats.Queries = 1
	var terms []string
	for _, topic := range topics {
		terms = append(terms, topic...)
	}
	hits, err := p.Store.Search(strings.Join(terms, " "), opts)
	if err != nil {
		stats.LastReason = "memory search unavailable"
		return "", false
	}
	stats.LastReason = "no sufficiently specific memory"
	inputUnits := recallUnits(text)
	for _, hit := range hits {
		snippet := strings.Join(strings.Fields(strings.NewReplacer("<<", "", ">>", "").Replace(hit.Snippet)), " ")
		if !decisionCue.MatchString(snippet) || !recallTopicMatches(strings.ToLower(snippet), topics) || sharedRecallUnits(inputUnits, snippet) < p.minOverlap() {
			continue
		}
		source, err := filepath.Rel(p.Store.Root(), hit.Path)
		if err != nil {
			continue
		}
		if r := redact.Default(); r != nil {
			snippet = r.Text(redact.SeamMemory, "", snippet)
			source = r.Text(redact.SeamMemory, "", source)
		}
		line := "Relevant memory (" + filepath.ToSlash(source) + "): "
		room := 400 - len([]rune(line))
		if room < 40 {
			continue
		}
		if rs := []rune(snippet); len(rs) > room {
			snippet = string(rs[:room-1]) + "…"
		}
		version := sha256.Sum256([]byte(hit.Path + "\x00" + hit.Version))
		fresh, err := p.Store.MarkRecallDelivered(ctx, p.SessionID, hex.EncodeToString(version[:]))
		if err != nil {
			stats.LastReason = "recall state unavailable"
			return "", false
		}
		if !fresh {
			stats.LastReason = "source already recalled"
			return "", false
		}
		stats.Fires, stats.LastFired, stats.LastReason = 1, true, "injected scoped memory"
		stats.LastPaths = []string{source}
		return line + snippet, true
	}
	return "", false
}

func sharedRecallUnits(input []string, snippet string) int {
	seen := make(map[string]bool)
	for _, unit := range recallUnits(snippet) {
		seen[unit] = true
	}
	n := 0
	for _, unit := range input {
		if seen[unit] {
			n++
		}
	}
	return n
}
