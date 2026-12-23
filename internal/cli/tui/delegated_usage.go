package tui

import (
	"fmt"

	"github.com/getan/golder/internal/agentcore"
)

// These are provider-reported totals, not the current context estimate. Input
// includes cached tokens; the cache breakdown must not be added again.
func delegatedTokenUsage(u agentcore.TokenTotals) string {
	if u.Responses == 0 {
		return "usage unavailable"
	}
	text := fmt.Sprintf("↑%s ↓%s", compactTokenCount(u.InputTokens), compactTokenCount(u.OutputTokens))
	if u.MissingResponses > 0 {
		text += " (partial)"
	}
	return text
}
