package resourceguard

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestGuardianJournalRetainsMarkerUntilAllCleanupConfirmed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "guardian")
	j, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := j.Begin(); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.End(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "active")); err != nil {
		t.Fatalf("marker removed before all cleanup: %v", err)
	}
	if err := j.End(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "active")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("confirmed marker remained: %v", err)
	}
	j.Close()
	reopened, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
}

func TestGuardianJournalFailsClosedAfterUnconfirmedShutdown(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "guardian")
	j, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenJournal(dir); err == nil {
		t.Fatal("a second guardian acquired the same state")
	}
	if err := j.Begin(); err != nil {
		t.Fatal(err)
	}
	j.Close() // simulates a guardian disappearing before confirmed cleanup
	if _, err := OpenJournal(dir); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("unclean guardian restart = %v", err)
	}
}
