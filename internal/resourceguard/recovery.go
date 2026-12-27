package resourceguard

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/getan/golder/internal/filelock"
	"github.com/getan/golder/internal/privatepath"
)

const journalMarkerPrefix = "golder-resource-guardian-v1\n"

// RecoveryWarning is shown before a person approves clearing the exact marker.
// The journal intentionally does not persist PIDs or command lines, so a
// recovery action cannot establish that the old processes have stopped.
const RecoveryWarning = "Unknown work may still be running; its identities were not recorded. Check it before approval. This clears only the marker, not processes or Swarm leases."

type RecoveryStatus struct {
	Required bool   `json:"recovery_required"`
	MarkerID string `json:"marker_identity,omitempty"`
	Since    string `json:"marker_since,omitempty"`
	Warning  string `json:"warning,omitempty"`
}

// InspectRecovery reports only the local journal, never guesses process
// identities, and refuses to inspect a marker while a guardian owns the lock.
func InspectRecovery(root string) (RecoveryStatus, error) {
	var status RecoveryStatus
	if root == "" || !filepath.IsAbs(root) {
		return status, errors.New("resourceguard: recovery is unsupported on this platform")
	}
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return status, nil
	} else if err != nil {
		return status, err
	}
	if err := privatepath.CheckOwnedDir(root); err != nil {
		return status, err
	}
	unlock, err := filelock.TryAcquire(filepath.Join(root, "guardian"))
	if err != nil {
		return status, fmt.Errorf("resourceguard: guardian is running or its lock is unavailable; cannot inspect or recover: %w", err)
	}
	defer unlock()
	return inspectRecoveryLocked(root)
}

func inspectRecoveryLocked(root string) (RecoveryStatus, error) {
	path := filepath.Join(root, "active")
	data, err := privatepath.ReadFile(path, privatepath.FileMode, 4097)
	if errors.Is(err, os.ErrNotExist) {
		return RecoveryStatus{}, nil
	}
	if err != nil {
		return RecoveryStatus{}, fmt.Errorf("resourceguard: cannot inspect cleanup marker: %w", err)
	}
	if len(data) > 4096 || !strings.HasPrefix(string(data), journalMarkerPrefix) {
		return RecoveryStatus{}, errors.New("resourceguard: cleanup marker is invalid; refusing recovery")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return RecoveryStatus{}, errors.New("resourceguard: cleanup marker changed during inspection")
	}
	// Include filesystem identity and modification time as well as the nonce in
	// new markers. Legacy markers lack a nonce but are pinned to their inode.
	identity, err := recoveryFileIdentity(info)
	if err != nil {
		return RecoveryStatus{}, err
	}
	sum := sha256.Sum256(append([]byte(identity), data...))
	return RecoveryStatus{Required: true, MarkerID: hex.EncodeToString(sum[:]), Since: info.ModTime().UTC().Format("2006-01-02T15:04:05.999999999Z07:00"), Warning: RecoveryWarning}, nil
}

// ClearRecoveryMarker removes only the inspected marker under the guardian's
// singleton lock. The caller must separately obtain an exact human approval;
// this operation never signals a process or changes any Swarm lease.
func ClearRecoveryMarker(root, expected string) error {
	if root == "" || !filepath.IsAbs(root) || expected == "" {
		return errors.New("resourceguard: exact recovery marker identity required")
	}
	if err := privatepath.CheckOwnedDir(root); err != nil {
		return err
	}
	unlock, err := filelock.TryAcquire(filepath.Join(root, "guardian"))
	if err != nil {
		return fmt.Errorf("resourceguard: guardian is running or its lock is unavailable; recovery refused: %w", err)
	}
	defer unlock()
	status, err := inspectRecoveryLocked(root)
	if err != nil {
		return err
	}
	if !status.Required || status.MarkerID != expected {
		return errors.New("resourceguard: cleanup marker changed since confirmation; recovery refused")
	}
	if err := os.Remove(filepath.Join(root, "active")); err != nil {
		return fmt.Errorf("resourceguard: remove cleanup marker: %w", err)
	}
	if err := syncJournalDir(root); err != nil {
		return fmt.Errorf("resourceguard: marker removal durability is unknown; inspect before doing anything else: %w", err)
	}
	return nil
}
