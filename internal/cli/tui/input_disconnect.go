package tui

import (
	"errors"
	"io"
	"os"
	"sync/atomic"
)

// ErrInputClosed reports that terminal input reached EOF while the TUI was
// running. Bubble Tea treats a closed stdin as a normal program stop; without
// this sentinel a dropped SSH/bastion session would exit 0 with no explanation.
var ErrInputClosed = errors.New("terminal input closed: the session was disconnected (stdin EOF)")

// disconnectInput embeds *os.File because Bubble Tea's raw-mode setup and
// terminal-state handling need Fd/Name, not just Read. Only a real io.EOF is
// recorded; a closed file descriptor (os.ErrClosed) is a different failure and
// must not be reported as a disconnect.
type disconnectInput struct {
	*os.File
	eof atomic.Bool
}

func newDisconnectInput(file *os.File) *disconnectInput {
	return &disconnectInput{File: file}
}

func (r *disconnectInput) Read(p []byte) (int, error) {
	n, err := r.File.Read(p)
	if n == 0 && errors.Is(err, io.EOF) {
		r.eof.Store(true)
	}
	return n, err
}

func (r *disconnectInput) sawEOF() bool {
	return r != nil && r.eof.Load()
}

// inputCloseError converts Bubble Tea's normal nil return into ErrInputClosed
// when the wrapped stdin saw EOF. A non-nil program error is preserved; it is
// the more specific failure and must not be masked by the disconnect message.
func inputCloseError(err error, in *disconnectInput) error {
	if err == nil && in != nil && in.sawEOF() {
		return ErrInputClosed
	}
	return err
}
