package appsession

import (
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
)

func TestSeedCompactionKeepsSummaryAsDetails(t *testing.T) {
	c := &Controller{index: map[string]int{}}
	c.seed([]agentcore.Message{agentcore.CompactionMessage{TokensBefore: 1234, Summary: "A long saved summary"}})
	items := c.Snapshot().Items
	if len(items) != 1 || items[0].Kind != ItemCompaction || !strings.Contains(items[0].Text, "1234") || strings.Contains(items[0].Text, "summary") || items[0].Details != "A long saved summary" {
		t.Fatalf("compaction item = %+v", items)
	}
}
