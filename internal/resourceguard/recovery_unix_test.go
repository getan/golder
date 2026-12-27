//go:build darwin || linux

package resourceguard

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func uncleanJournal(t *testing.T, root string) {
	t.Helper()
	j, err := OpenJournal(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Begin(); err != nil {
		t.Fatal(err)
	}
	j.Close()
}

func TestRecoveryRequiresExactMarkerAndGuardianLock(t *testing.T) {
	root := filepath.Join(t.TempDir(), "guardian")
	uncleanJournal(t, root)
	status, err := InspectRecovery(root)
	if err != nil || !status.Required || status.MarkerID == "" || status.Since == "" || status.Warning != RecoveryWarning {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	if err := ClearRecoveryMarker(root, "wrong"); err == nil {
		t.Fatal("wrong marker identity was accepted")
	}
	if _, err := OpenJournal(root); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("wrong identity cleared marker: %v", err)
	}
	if err := ClearRecoveryMarker(root, status.MarkerID); err != nil {
		t.Fatal(err)
	}
	j, err := OpenJournal(root)
	if err != nil {
		t.Fatalf("confirmed recovery did not allow a new guardian: %v", err)
	}
	defer j.Close()
	if _, err := InspectRecovery(root); err == nil {
		t.Fatal("inspection ignored an active guardian lock")
	}
	if err := ClearRecoveryMarker(root, status.MarkerID); err == nil {
		t.Fatal("recovery ignored an active guardian lock")
	}
}

func TestRecoveryDoesNotClearReplacementOrUnknownFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "guardian")
	uncleanJournal(t, root)
	status, err := InspectRecovery(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "active")); err != nil {
		t.Fatal(err)
	}
	uncleanJournal(t, root)
	if err := ClearRecoveryMarker(root, status.MarkerID); err == nil {
		t.Fatal("replacement marker accepted after earlier confirmation")
	}
	if err := os.Remove(filepath.Join(root, "active")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "active"), []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectRecovery(root); err == nil {
		t.Fatal("unrelated file accepted as a marker")
	}
	if data, err := os.ReadFile(filepath.Join(root, "active")); err != nil || string(data) != "unrelated" {
		t.Fatalf("unrelated file changed: %q %v", data, err)
	}
}

func TestRecoveryAcceptsLegacyMarkerButRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "active")
	if err := os.WriteFile(marker, []byte(journalMarkerPrefix), 0o600); err != nil {
		t.Fatal(err)
	}
	if status, err := InspectRecovery(root); err != nil || !status.Required {
		t.Fatalf("legacy marker=%+v err=%v", status, err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "unrelated")
	if err := os.WriteFile(target, []byte(journalMarkerPrefix), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, marker); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectRecovery(root); err == nil {
		t.Fatal("symlink marker was accepted")
	}
}

func TestGuardianProbeAndRecoveryRejectSymlinkedStateDirectory(t *testing.T) {
	parent, target := t.TempDir(), t.TempDir()
	alias := filepath.Join(parent, "guard")
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectRecovery(alias); err == nil {
		t.Fatal("recovery inspection accepted a symlinked state directory")
	}
	if err := ClearRecoveryMarker(alias, "forged"); err == nil {
		t.Fatal("recovery accepted a symlinked state directory")
	}
	if _, _, err := (&GuardianClient{root: alias}).ProbeExisting(t.Context()); err == nil {
		t.Fatal("guardian probe accepted a symlinked state directory")
	}
}
