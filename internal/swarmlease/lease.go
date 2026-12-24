// Package swarmlease provides a process-lifetime proof for Swarm ownership.
// A watcher keeps an open descriptor to the exact file it verified; neither a
// PID nor a replaced pathname can be mistaken for the original owner.
package swarmlease

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/getan/golder/internal/privatepath"
)

// Lease is held by a TUI process across conversation switches. The operating
// system releases its lock on both normal exit and an uncatchable crash.
type Lease struct {
	file    *os.File
	path    string
	mu      sync.Mutex
	writers []*os.File
	closed  bool
	once    sync.Once
}

func New(dir string) (*Lease, error) {
	if dir == "" {
		return nil, errors.New("swarm owner lease directory is unavailable")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := privatepath.EnsureDir(dir); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "owner-*.lease")
	if err != nil {
		return nil, err
	}
	if held, err := tryLock(f); err != nil || !held {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, fmt.Errorf("swarm owner lease: cannot lock new identity: %v", err)
	}
	return &Lease{file: f, path: f.Name()}, nil
}

func (l *Lease) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// BootstrapPipe creates a separate proof for a new daemon. The lease filename
// identifies the generation; only the owner holds the write end until exit.
func (l *Lease) BootstrapPipe() (*os.File, error) {
	if l == nil {
		return nil, errors.New("swarm owner lease is unavailable")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, errors.New("swarm owner lease is closed")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintln(writer, filepath.Base(l.path)); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, err
	}
	l.writers = append(l.writers, writer)
	return reader, nil
}

// Close releases the proof. The pathname is not removed: a daemon which has
// been launched but has not yet opened the proof must still be able to see it.
func (l *Lease) Close() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.closed = true
		_ = unlock(l.file)
		_ = l.file.Close()
		for _, writer := range l.writers {
			_ = writer.Close()
		}
		l.writers = nil
	})
}

// Watch is a verified, open reference to one generation of an owner lease.
type Watch struct {
	file *os.File
	held bool
}

// Open checks a private regular file and binds the watcher to its inode. For
// normal registration requireAlive must be true; the only false case is a
// workspace daemon's own initial command, supplied at its process launch.
func Open(path, dir string, requireAlive bool) (*Watch, error) {
	if path == "" || filepath.Dir(filepath.Clean(path)) != filepath.Clean(dir) {
		return nil, errors.New("swarm owner lease: path outside the owner directory")
	}
	if err := privatepath.CheckFile(path, 0o600); err != nil {
		return nil, err
	}
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.New("swarm owner lease: identity is unavailable")
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		_ = f.Close()
		return nil, errors.New("swarm owner lease: identity changed while opening")
	}
	acquired, err := tryLock(f)
	if err != nil || (acquired && requireAlive) {
		if acquired {
			_ = unlock(f)
		}
		_ = f.Close()
		return nil, errors.New("swarm owner lease: live owner could not be verified")
	}
	return &Watch{file: f, held: acquired}, nil
}

// OwnerExited confirms that the exact held lock became available. It retains
// the acquired lock until Close, excluding another owner of this generation.
// An error is inconclusive and must not be treated as an exit.
func (w *Watch) OwnerExited() (bool, error) {
	if w == nil || w.file == nil {
		return false, errors.New("swarm owner lease: watcher is closed")
	}
	if w.held {
		return true, nil
	}
	held, err := tryLock(w.file)
	if err != nil {
		return false, err
	}
	w.held = held
	return held, nil
}

func (w *Watch) Close() {
	if w == nil || w.file == nil {
		return
	}
	if w.held {
		_ = unlock(w.file)
	}
	_ = w.file.Close()
	w.file = nil
}
