package tui

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type sshCompatMode uint8

const (
	sshCompatOff sshCompatMode = iota
	sshCompatCoalesce
	sshCompatNoScroll
	sshCompatVT
)

func parseSSHCompatMode(raw string) (sshCompatMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "off":
		return sshCompatOff, nil
	case "coalesce":
		return sshCompatCoalesce, nil
	case "noscroll":
		return sshCompatNoScroll, nil
	case "vt":
		return sshCompatVT, nil
	default:
		return sshCompatOff, fmt.Errorf("unknown SSH compatibility mode %q (want off, coalesce, noscroll, or vt)", raw)
	}
}

// DECSTBM is the terminal scroll-region sequence. Some bastion screen
// emulators keep a partial region in an inconsistent state; noscroll rewrites
// every region to the full terminal before the frame reaches the wire.
var decstbmPattern = regexp.MustCompile(`\x1b\[[0-9]*;[0-9]*r`)

// sshCompatWriter is the SSH output compatibility boundary. It coalesces
// renderer writes into one interval-sized write, caps each syscall at maxFrame,
// and can normalize DECSTBM regions to the physical screen.
type sshCompatWriter struct {
	*os.File
	sink     io.Writer
	mode     sshCompatMode
	interval time.Duration
	maxFrame int
	rows     int

	mu    sync.Mutex
	buf   bytes.Buffer
	timer *time.Timer
	err   error
}

// SSHCompatOutput is the exported Stage 1 boundary used by the workspace.
type SSHCompatOutput interface {
	io.Writer
	Flush() error
}

// NewSSHCompatOutput parses mode and wraps sink for callers outside package
// tui. The vt mode must be composed with NewVTProxy instead.
func NewSSHCompatOutput(file *os.File, sink io.Writer, rows int, rawMode string, remote bool) (SSHCompatOutput, error) {
	mode, err := parseSSHCompatMode(rawMode)
	if err != nil {
		return nil, err
	}
	if mode == sshCompatVT {
		return nil, fmt.Errorf("vt mode must be composed with NewVTProxy")
	}
	return newSSHCompatWriter(file, sink, rows, mode, remote), nil
}

func newSSHCompatWriter(file *os.File, sink io.Writer, rows int, mode sshCompatMode, remote bool) *sshCompatWriter {
	interval := 16 * time.Millisecond
	if remote {
		interval = 33 * time.Millisecond
	}
	return &sshCompatWriter{
		File:     file,
		sink:     sink,
		mode:     mode,
		interval: interval,
		maxFrame: 8192,
		rows:     rows,
	}
}

func (w *sshCompatWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func (w *sshCompatWriter) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{w}, r)
}

func (w *sshCompatWriter) Write(p []byte) (int, error) {
	if w.mode == sshCompatOff {
		return w.sink.Write(p)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.buf.Write(p)
	if err != nil {
		return n, err
	}
	if w.timer == nil {
		w.timer = time.AfterFunc(w.interval, w.flushTimer)
	}
	return n, nil
}

func (w *sshCompatWriter) flushTimer() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timer = nil
	w.flushLocked()
}

// Flush emits pending bytes and stops the timer. Call it on every program exit
// path; it also returns an asynchronous sink error to the caller.
func (w *sshCompatWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.flushLocked()
	return w.err
}

func (w *sshCompatWriter) flushLocked() {
	if w.err != nil || w.buf.Len() == 0 {
		return
	}
	data := append([]byte(nil), w.buf.Bytes()...)
	w.buf.Reset()
	if w.mode == sshCompatNoScroll && w.rows > 0 {
		data = normalizeScrollRegions(data, w.rows)
	}
	maxFrame := w.maxFrame
	if maxFrame <= 0 {
		maxFrame = 8192
	}
	for len(data) > 0 {
		n := len(data)
		if n > maxFrame {
			n = maxFrame
		}
		written, err := w.sink.Write(data[:n])
		if err != nil {
			w.err = err
			return
		}
		if written != n {
			w.err = io.ErrShortWrite
			return
		}
		data = data[n:]
	}
}

func normalizeScrollRegions(data []byte, rows int) []byte {
	if rows <= 0 {
		return data
	}
	return decstbmPattern.ReplaceAll(data, []byte(fmt.Sprintf("\x1b[1;%dr", rows)))
}
