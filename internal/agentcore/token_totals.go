package agentcore

// TokenTotals is cumulative provider-reported usage for one delegated run or
// worker attempt. Input includes cached tokens; cache reads/writes are subsets,
// never additional tokens to add again. Responses distinguishes unknown from a
// provider explicitly reporting zero. ContextTokens is a separate estimate of
// the current context, not cumulative usage or a billable token count.
type TokenTotals struct {
	InputTokens      int `json:"inputTokens,omitempty"`
	OutputTokens     int `json:"outputTokens,omitempty"`
	CacheReadTokens  int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int `json:"cacheWriteTokens,omitempty"`
	Responses        int `json:"responses,omitempty"`
	MissingResponses int `json:"missingResponses,omitempty"`
	ContextTokens    int `json:"contextTokens,omitempty"`
	ContextWindow    int `json:"contextWindow,omitempty"`
}

// Record observes a completed assistant response, including one whose
// provider omitted usage, so a partial total is never presented as complete.
func (t *TokenTotals) Record(u *Usage) {
	if t == nil {
		return
	}
	if u == nil {
		t.MissingResponses++
		return
	}
	t.Add(u)
}

// Add folds one completed response into the totals, normalizing providers that
// report cache reads outside InputTokens and those that include them inside it.
func (t *TokenTotals) Add(u *Usage) {
	if t == nil || u == nil {
		return
	}
	t.Responses++
	t.InputTokens += max(0, u.InputTokens) + max(0, u.CacheReadTokens) + max(0, u.CacheWriteTokens)
	t.OutputTokens += max(0, u.OutputTokens)
	if u.CacheReadTokens > 0 || u.CacheWriteTokens > 0 {
		t.CacheReadTokens += max(0, u.CacheReadTokens)
	} else {
		t.CacheReadTokens += min(max(0, u.IncludedCacheTokens), max(0, u.InputTokens))
	}
	t.CacheWriteTokens += max(0, u.CacheWriteTokens)
}

// AddSnapshotDelta accumulates the increase between two snapshots of the same
// attempt. Replayed or repeated snapshots therefore cannot be double counted.
func (t *TokenTotals) AddSnapshotDelta(previous, current TokenTotals) {
	if current.Responses+current.MissingResponses == 0 || current.Responses+current.MissingResponses < previous.Responses+previous.MissingResponses {
		return
	}
	t.InputTokens += max(0, current.InputTokens-previous.InputTokens)
	t.OutputTokens += max(0, current.OutputTokens-previous.OutputTokens)
	t.CacheReadTokens += max(0, current.CacheReadTokens-previous.CacheReadTokens)
	t.CacheWriteTokens += max(0, current.CacheWriteTokens-previous.CacheWriteTokens)
	t.Responses += max(0, current.Responses-previous.Responses)
	t.MissingResponses += max(0, current.MissingResponses-previous.MissingResponses)
}
