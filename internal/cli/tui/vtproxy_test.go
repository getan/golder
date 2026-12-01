package tui

import (
	"bytes"
	"strings"
	"testing"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

func vtProxyText(writes [][]byte) string {
	var b strings.Builder
	for _, write := range writes {
		b.Write(write)
	}
	return b.String()
}

func TestVTProxySendsOnlyChangedCells(t *testing.T) {
	sink := &sshCompatRecorder{}
	proxy := newVTProxy(sink, 20, 4, nil)
	defer proxy.Close()

	if _, err := proxy.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if first := vtProxyText(sink.snapshot()); !strings.Contains(first, "hello") {
		t.Fatalf("initial frame missing text: %q", first)
	}

	before := len(sink.snapshot())
	if _, err := proxy.Write([]byte("\x1b[1;1Hhello")); err != nil {
		t.Fatal(err)
	}
	unchanged := vtProxyText(sink.snapshot()[before:])
	if strings.Contains(unchanged, "hello") {
		t.Fatalf("unchanged frame resent cell text: %q", unchanged)
	}

	before = len(sink.snapshot())
	if _, err := proxy.Write([]byte("\x1b[1;1Hx")); err != nil {
		t.Fatal(err)
	}
	changed := vtProxyText(sink.snapshot()[before:])
	if !strings.Contains(changed, "x") {
		t.Fatalf("changed cell was not rendered: %q", changed)
	}
}

func TestVTProxyKeepsWideCharacters(t *testing.T) {
	sink := &sshCompatRecorder{}
	proxy := newVTProxy(sink, 10, 2, nil)
	defer proxy.Close()
	if _, err := proxy.Write([]byte("界")); err != nil {
		t.Fatal(err)
	}
	if got := vtProxyText(sink.snapshot()); !strings.Contains(got, "界") {
		t.Fatalf("wide character missing from frame: %q", got)
	}
	before := len(sink.snapshot())
	if _, err := proxy.Write([]byte("\x1b[1;1H界")); err != nil {
		t.Fatal(err)
	}
	if got := vtProxyText(sink.snapshot()[before:]); strings.Contains(got, "界") {
		t.Fatalf("unchanged wide cell was resent: %q", got)
	}
}

func TestVTProxyResize(t *testing.T) {
	cols, rows := 10, 3
	sink := &sshCompatRecorder{}
	proxy := newVTProxy(sink, cols, rows, func() (int, int, error) {
		return cols, rows, nil
	})
	defer proxy.Close()
	if _, err := proxy.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	cols, rows = 20, 4
	if _, err := proxy.Write([]byte("\x1b[2Jdef")); err != nil {
		t.Fatal(err)
	}
	if got := vtProxyText(sink.snapshot()); !strings.Contains(got, "def") {
		t.Fatalf("post-resize frame missing text: %q", got)
	}
}

func TestVTProxyAltScreen(t *testing.T) {
	sink := &sshCompatRecorder{}
	proxy := newVTProxy(sink, 20, 4, nil)
	defer proxy.Close()
	if _, err := proxy.Write([]byte("\x1b[?1049hALT")); err != nil {
		t.Fatal(err)
	}
	if got := vtProxyText(sink.snapshot()); !strings.Contains(got, "\x1b[?1049h") || !strings.Contains(got, "ALT") {
		t.Fatalf("alt-screen frame = %q", got)
	}
	if _, err := proxy.Write([]byte("\x1b[?1049l")); err != nil {
		t.Fatal(err)
	}
	if got := vtProxyText(sink.snapshot()); !strings.Contains(got, "\x1b[?1049l") {
		t.Fatalf("alt-screen exit missing: %q", got)
	}
}

func TestTerminalScreenFlushMovesCursor(t *testing.T) {
	var out bytes.Buffer
	screen := uv.NewTerminalScreen(&out, uv.Environ{"TERM=xterm-256color"})
	screen.Resize(10, 2)
	screen.SetCell(0, 0, &uv.Cell{Content: "a", Width: 1})
	screen.SetCursorPosition(2, 0)
	screen.ShowCursor()
	screen.Render()
	if err := screen.Flush(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	screen.SetCursorPosition(1, 0)
	if err := screen.Flush(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), ansi.CursorPosition(2, 1)) {
		t.Fatalf("final cursor was not written into the frame: %q", out.String())
	}
}

func TestVTProxyClearsWideContinuation(t *testing.T) {
	sink := &sshCompatRecorder{}
	proxy := newVTProxy(sink, 10, 2, nil)
	defer proxy.Close()
	if _, err := proxy.Write([]byte("界")); err != nil {
		t.Fatal(err)
	}
	before := len(sink.snapshot())
	if _, err := proxy.Write([]byte("\x1b[1;1H\x1b[K")); err != nil {
		t.Fatal(err)
	}
	if got := vtProxyText(sink.snapshot()[before:]); strings.Contains(got, "界") {
		t.Fatalf("wide character survived erase: %q", got)
	}
}

func TestVTProxyBackspaceErases(t *testing.T) {
	sink := &sshCompatRecorder{}
	proxy := newVTProxy(sink, 10, 2, nil)
	defer proxy.Close()
	if _, err := proxy.Write([]byte("abc\b \b")); err != nil {
		t.Fatal(err)
	}
	got := vtProxyText(sink.snapshot())
	if !strings.Contains(got, "ab") {
		t.Fatalf("backspace did not leave ab on screen: %q", got)
	}
}
