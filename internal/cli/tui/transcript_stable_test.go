package tui

import "testing"

// A turn footer is a plain completion line that never changes after it is
// appended. Treating it as unstable stops commitStable at the first footer and
// pins every later block in the live tail, which makes each reflow re-render the
// rest of a long session (see the 20261203-003820-783320 regression).
func TestStableBlockTreatsMetaFooterAsStable(t *testing.T) {
	blk := transcriptBlock{role: roleMeta, text: "Worked for 2m 19s · 10:07"}
	if !stableBlock(blk, false) {
		t.Fatal("roleMeta footer must be stable so it cannot pin later history in the live tail")
	}
}
