package workspace

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/getan/golder/internal/cli/workspacecmd"
)

func TestOwnerVersionReadsPrivateRecordVersion(t *testing.T) {
	root := t.TempDir()
	socketDir := t.TempDir()
	opts := workspacecmd.Options{
		Cwd: root, Session: "work", Socket: filepath.Join(socketDir, "d.sock"),
		Paths: workspacecmd.Paths{SessionDir: filepath.Join(root, "sessions", "work")},
	}
	control, file := ownerPaths(opts)
	record := ownerRecord{
		Socket: opts.Socket, Control: control, Session: opts.Session, Project: opts.Cwd,
		Instance: strings.Repeat("a", 32), Token: strings.Repeat("b", 64), Version: "1.6.28",
	}
	if err := writeOwner(file, record); err != nil {
		t.Fatal(err)
	}
	got, err := OwnerVersion(opts)
	if err != nil || got != "1.6.28" {
		t.Fatalf("OwnerVersion = %q, err=%v, want 1.6.28", got, err)
	}
	record.Version = ""
	if err := writeOwner(file, record); err != nil {
		t.Fatal(err)
	}
	if _, err := OwnerVersion(opts); err == nil || !strings.Contains(err.Error(), "has no daemon version") {
		t.Fatalf("missing version error = %v", err)
	}
}
