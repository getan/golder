package tui

import (
	"errors"
	"io"
	"os"
	"testing"
)

func TestDisconnectInputRecordsEOFAndPreservesFileIdentity(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	in := newDisconnectInput(r)
	if in.Fd() != r.Fd() || in.Name() != r.Name() {
		t.Fatal("disconnect input must preserve the underlying file identity")
	}
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 8)
	if n, err := in.Read(buf); err != nil || n != 1 || buf[0] != 'x' {
		t.Fatalf("first read = %q, %v", buf[:n], err)
	}
	if _, err := in.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("second read error = %v, want io.EOF", err)
	}
	if !in.sawEOF() {
		t.Fatal("EOF was not recorded")
	}
}

func TestDisconnectInputIgnoresNonEOFReadError(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "closed-input")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	in := newDisconnectInput(file)
	if _, err := in.Read(make([]byte, 1)); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("closed file read error = %v, want a non-EOF error", err)
	}
	if in.sawEOF() {
		t.Fatal("a non-EOF read error was recorded as a disconnect")
	}
}

func TestDisconnectInputCtrlDIsNotEOF(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "ctrl-d")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write([]byte{0x04}); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	in := newDisconnectInput(file)
	buf := make([]byte, 1)
	if n, err := in.Read(buf); err != nil || n != 1 || buf[0] != 0x04 {
		t.Fatalf("Ctrl-D read = %v, %v; want one byte", buf[:n], err)
	}
	if in.sawEOF() {
		t.Fatal("Ctrl-D was recorded as EOF")
	}
}

func TestTimingInputSharesEOFWithDisconnectInput(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	in := newDisconnectInput(r)
	input := timingInput{File: in.File, trace: nil, eof: &in.eof}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("trace input read error = %v, want io.EOF", err)
	}
	if !in.sawEOF() {
		t.Fatal("trace input did not record EOF on the shared disconnect input")
	}
}

func TestInputCloseError(t *testing.T) {
	in := newDisconnectInput(os.Stdin)
	if err := inputCloseError(nil, in); err != nil {
		t.Fatalf("clean run returned %v", err)
	}
	in.eof.Store(true)
	if err := inputCloseError(nil, in); !errors.Is(err, ErrInputClosed) {
		t.Fatalf("EOF run returned %v, want ErrInputClosed", err)
	}
	programErr := errors.New("program stopped")
	if err := inputCloseError(programErr, in); !errors.Is(err, programErr) {
		t.Fatalf("program error was masked: %v", err)
	}
}

func TestShouldWrapTUIInputOnlyForNonTraceTTY(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if shouldWrapTUIInput(nil, r) {
		t.Fatal("redirected stdin must be left to Bubble Tea's /dev/tty fallback")
	}
	if shouldWrapTUIInput(&timingTrace{}, r) {
		t.Fatal("the trace path owns its input wrapper")
	}
}
