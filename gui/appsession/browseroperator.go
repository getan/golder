package appsession

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/getan/golder/internal/browserctl"
)

// BrowserOperator is the in-process, person-originated input seam of a native
// browser host. It is not available through a model-facing browser socket.
type BrowserOperator interface {
	SendOperatorInput(context.Context, BrowserOperatorInput) error
}

// BrowserChromeOperator is a private, authenticated chrome-operation seam for
// shared-host surfaces. It is never handed to the model-facing browser tool.
type BrowserChromeOperator interface {
	BrowserOperator
	ChromeAction(context.Context, string, any, browserctl.Target, time.Duration) (json.RawMessage, browserctl.Meta, error)
}

// BrowserOperatorInput contains only an exact target and a bounded UI event.
type BrowserOperatorInput struct {
	BrowserID, TabID, TargetID string
	Kind                       string
	X, Y, DeltaY               float64
	Text, Key                  string
}

type browserOperatorEntry struct {
	operator  BrowserOperator
	browserID string
}

var browserOperators = struct {
	sync.Mutex
	bySocket map[string][]*browserOperatorEntry
}{bySocket: make(map[string][]*browserOperatorEntry)}

func browserOperatorSocket(socket string) string {
	socket = strings.TrimSpace(socket)
	if socket == "" {
		return ""
	}
	if abs, err := filepath.Abs(socket); err == nil {
		socket = abs
	}
	if real, err := filepath.EvalSymlinks(socket); err == nil {
		socket = real
	}
	return filepath.Clean(socket)
}

// RegisterBrowserOperator installs a trusted host for GUI-originated input.
// Its cleanup removes only this registration, never a replacement host.
func RegisterBrowserOperator(socket string, operator BrowserOperator) func() {
	cleanup, _ := registerBrowserOperator(socket, "", operator, false)
	return cleanup
}

// registerBrowserOperator keeps borrowed registrations from replacing a live
// owner, while allowing a newly observed browser generation to supersede an old
// shared-view registration at the same stable socket.
func registerBrowserOperator(socket, browserID string, operator BrowserOperator, borrow bool) (func(), bool) {
	key := browserOperatorSocket(socket)
	if key == "" || operator == nil {
		return func() {}, false
	}
	entry := &browserOperatorEntry{operator: operator, browserID: browserID}
	browserOperators.Lock()
	if borrow {
		for _, current := range browserOperators.bySocket[key] {
			if current.browserID == "" || current.browserID == browserID {
				browserOperators.Unlock()
				return func() {}, false
			}
		}
	}
	browserOperators.bySocket[key] = append(browserOperators.bySocket[key], entry)
	browserOperators.Unlock()
	return func() {
		browserOperators.Lock()
		entries := browserOperators.bySocket[key]
		for i, candidate := range entries {
			if candidate == entry {
				entries = append(entries[:i], entries[i+1:]...)
				break
			}
		}
		if len(entries) == 0 {
			delete(browserOperators.bySocket, key)
		} else {
			browserOperators.bySocket[key] = entries
		}
		browserOperators.Unlock()
	}, true
}

func browserOperator(socket string) BrowserOperator {
	key := browserOperatorSocket(socket)
	browserOperators.Lock()
	defer browserOperators.Unlock()
	if entries := browserOperators.bySocket[key]; len(entries) > 0 {
		return entries[len(entries)-1].operator
	}
	return nil
}

func hasBrowserOperator(socket, browserID string) bool {
	key := browserOperatorSocket(socket)
	browserOperators.Lock()
	defer browserOperators.Unlock()
	for _, entry := range browserOperators.bySocket[key] {
		if entry.browserID == "" || entry.browserID == browserID {
			return true
		}
	}
	return false
}

func browserOperatorFor(socket, browserID string) BrowserOperator {
	key := browserOperatorSocket(socket)
	browserOperators.Lock()
	defer browserOperators.Unlock()
	entries := browserOperators.bySocket[key]
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].browserID == "" || entries[i].browserID == browserID {
			return entries[i].operator
		}
	}
	return nil
}
