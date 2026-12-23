package agentcore

import "testing"

func TestTokenTotalsNormalizeAndMarkMissing(t *testing.T) {
	var total TokenTotals
	total.Record(&Usage{InputTokens: 100, OutputTokens: 10, CacheReadTokens: 80, CacheWriteTokens: 20})
	total.Record(&Usage{InputTokens: 60, OutputTokens: 5, IncludedCacheTokens: 30})
	total.Record(nil)
	if total.InputTokens != 260 || total.OutputTokens != 15 || total.CacheReadTokens != 110 || total.CacheWriteTokens != 20 || total.Responses != 2 || total.MissingResponses != 1 {
		t.Fatalf("normalized totals = %+v", total)
	}
	var aggregate TokenTotals
	aggregate.AddSnapshotDelta(TokenTotals{}, total)
	aggregate.AddSnapshotDelta(total, total)
	if aggregate != total {
		t.Fatalf("repeated snapshot counted twice: %+v", aggregate)
	}
}
