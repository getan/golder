package resourceguard

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/getan/golder/internal/filelock"
	"github.com/getan/golder/internal/privatepath"
)

// ErrRecoveryRequired means an earlier guardian ended with work whose cleanup
// was not confirmed. A replacement must not silently discard that uncertainty.
var ErrRecoveryRequired = errors.New("resourceguard: previous guardian cleanup is unconfirmed; inspect resource_guard status before requesting human-approved recovery")

// Journal holds the per-user guardian's singleton lock and durable active-work
// marker. It stores no commands, credentials, paths from a model, or PIDs.
type Journal struct {
	mu     sync.Mutex
	dir    string
	marker string
	active int
	closed bool
	unlock func()
}

func OpenJournal(dir string) (*Journal, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return nil, errors.New("resourceguard: absolute guardian state directory required")
	}
	if err := privatepath.EnsureDir(dir); err != nil {
		return nil, err
	}
	unlock, err := filelock.TryAcquire(filepath.Join(dir, "guardian"))
	if err != nil {
		return nil, fmt.Errorf("resourceguard: guardian lock unavailable: %w", err)
	}
	marker := filepath.Join(dir, "active")
	if _, err := os.Lstat(marker); err == nil {
		unlock()
		return nil, ErrRecoveryRequired
	} else if !errors.Is(err, os.ErrNotExist) {
		unlock()
		return nil, fmt.Errorf("resourceguard: guardian state unavailable: %w", err)
	}
	return &Journal{dir: dir, marker: marker, unlock: unlock}, nil
}

// Begin persists uncertainty before the launcher can release its command.
func (j *Journal) Begin() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return errors.New("resourceguard: guardian journal closed")
	}
	if j.active == 0 {
		file, err := os.OpenFile(j.marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privatepath.FileMode)
		if err != nil {
			return fmt.Errorf("resourceguard: cannot establish cleanup marker: %w", err)
		}
		_, writeErr := file.WriteString(journalMarkerPrefix + rand.Text() + "\n")
		if writeErr == nil {
			writeErr = file.Sync()
		}
		if closeErr := file.Close(); writeErr == nil {
			writeErr = closeErr
		}
		if writeErr == nil {
			writeErr = syncJournalDir(j.dir)
		}
		if writeErr != nil {
			// Retain any marker on an uncertain write. Recovery fails closed.
			return fmt.Errorf("resourceguard: cannot persist cleanup marker: %w", writeErr)
		}
	}
	j.active++
	return nil
}

// End removes the marker only when every begun reservation is confirmed clean.
func (j *Journal) End() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || j.active == 0 {
		return errors.New("resourceguard: invalid cleanup confirmation")
	}
	if j.active == 1 {
		if err := os.Remove(j.marker); err != nil {
			return fmt.Errorf("resourceguard: cannot clear cleanup marker: %w", err)
		}
		if err := syncJournalDir(j.dir); err != nil {
			// The deletion's durability is unknown; do not admit another job.
			j.closed = true
			return fmt.Errorf("resourceguard: cleanup marker durability unknown: %w", err)
		}
	}
	j.active--
	return nil
}

func (j *Journal) Close() {
	j.mu.Lock()
	if j.unlock != nil {
		j.unlock()
		j.unlock = nil
	}
	j.closed = true
	j.mu.Unlock()
}

func syncJournalDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
