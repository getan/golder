package runtime

import (
	"strings"
	"testing"
)

func TestPaneEditingIsAReviewedAlternativeToLocalPatches(t *testing.T) {
	for _, want := range []string{
		"Prefer apply_patch for ordinary local workspace edits",
		"local or already connected through SSH/mosh",
		"user-owned pane",
		"host_control:true",
		"session claim",
		"does not itself authorize",
		"do not require the person to run it",
		"tuios run with script",
		"remote host and account",
		"dropped SSH connection",
		"authorized_keys",
		"public key",
		"normal security review",
		"never automatically replay",
	} {
		if !strings.Contains(patchGuide, want) {
			t.Errorf("patch guide missing %q:\n%s", want, patchGuide)
		}
	}
	for _, obsolete := range []string{
		"apply_patch is the only write path",
		"Never create or edit files through shell redirection",
	} {
		if strings.Contains(patchGuide, obsolete) {
			t.Errorf("patch guide still contains blanket restriction %q", obsolete)
		}
	}
	for _, want := range []string{"local workspace", "terminal pane", "SSH/mosh", "bounded output"} {
		if !strings.Contains(codeSearchGuide, want) {
			t.Errorf("read guidance missing pane distinction %q", want)
		}
	}
	for _, want := range []string{"For sandboxed bash", "user-owned", "local or SSH pane", "separate control and review"} {
		if !strings.Contains(sandboxGuide, want) {
			t.Errorf("sandbox guidance missing pane distinction %q", want)
		}
	}
}
