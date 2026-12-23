package judge

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/getan/golder/internal/agentcore"
)

func TestPathsFromDenialPreservesSpacesInChromiumCrashpadPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory")
	}
	crashpad := filepath.Join(home, "Library", "Application Support", "Chromium", "Crashpad")
	line := "[1223/233555.226505:ERROR:third_party/crashpad/crashpad/client/crash_report_database_mac.mm:90] stat " +
		crashpad + ": Operation not permitted (1)"
	if got := PathsFromDenial(line, t.TempDir()); got != crashpad {
		t.Fatalf("PathsFromDenial = %q, want %q", got, crashpad)
	}
}

func TestChromiumDenialOffersCrashpadPathGrant(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory")
	}
	crashpad := filepath.Join(home, "Library", "Application Support", "Chromium", "Crashpad")
	output := "sandbox_extension_issue_file_to_process failed for /Applications/Chromium.app: 1 (Operation not permitted)\n" +
		"stat " + crashpad + ": Operation not permitted (1)\n"
	call := agentcore.AgentToolCall{
		ID: "chromium-retry", Name: "bash",
		Arguments: escalationArgsJSON(t, "KITTY_BROWSE_TEST_HUB=1 go test ./browserhost", "run the integration test"),
	}
	needs := repeatedEscalationNeeds(t.Context(), ConsentOpts{Cwd: t.TempDir()}, call, EscalationState{FailureOutput: output})
	if len(needs) != 1 || needs[0].Path != crashpad || (needs[0].Cap != CapReadOutside && needs[0].Cap != CapWriteOutside) {
		t.Fatalf("needs = %+v, want narrow Crashpad path grant", needs)
	}
}
