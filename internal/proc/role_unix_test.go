//go:build unix

package proc

import (
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestRenameArgsReplacesArgv0AndKeepsTheRest(t *testing.T) {
	got := renameArgs(RoleBrowse, []string{"/usr/local/bin/golder", "browse", "-profile-dir", "/p"})
	want := []string{RoleBrowse, "browse", "-profile-dir", "/p"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("renameArgs = %#v, want %#v", got, want)
	}
}

func TestRenameIsIdempotentWhenAlreadyNamed(t *testing.T) {
	old := os.Args
	os.Args = []string{RoleManager, "manager"}
	defer func() { os.Args = old }()
	// If this tried to exec, the test process would be replaced and never
	// return; a completed call is the assertion.
	Rename(RoleManager)
}

func TestRenameCanBeDisabled(t *testing.T) {
	oldArgs := os.Args
	os.Args = []string{"/usr/local/bin/golder", "manager"}
	t.Setenv("GOLDER_NO_PROCESS_RENAME", "1")
	defer func() { os.Args = oldArgs }()
	Rename(RoleManager)
}

// TestRenameExecsWithRole runs the test binary as a child, lets the child
// re-exec itself through Rename, and asserts the new image sees argv[0] as the
// role. This exercises the real exec path without replacing the test process
// and without depending on ps or Activity Monitor.
func TestRenameExecsWithRole(t *testing.T) {
	if os.Getenv("GOLDER_RENAME_EXEC_HELPER") == "1" {
		t.Skip("the parent test drives this binary")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRenameExecHelper$")
	cmd.Env = append(os.Environ(), "GOLDER_RENAME_EXEC_HELPER=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("renamed helper failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "PASS") {
		t.Fatalf("helper did not report PASS:\n%s", out)
	}
}

func TestRenameExecHelper(t *testing.T) {
	if os.Getenv("GOLDER_RENAME_EXEC_HELPER") != "1" {
		t.Skip("only the child test binary runs this")
	}
	Rename(RoleSubagent)
	if len(os.Args) == 0 || os.Args[0] != RoleSubagent {
		t.Fatalf("argv[0] = %q after re-exec, want %q", os.Args[0], RoleSubagent)
	}
}
