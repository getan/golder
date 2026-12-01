package tui

import (
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type sshCompatRecorder struct {
	mu     sync.Mutex
	writes [][]byte
	notify chan struct{}
	err    error
}

func (r *sshCompatRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.writes = append(r.writes, append([]byte(nil), p...))
	err := r.err
	r.mu.Unlock()
	if r.notify != nil {
		select {
		case r.notify <- struct{}{}:
		default:
		}
	}
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (r *sshCompatRecorder) snapshot() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]byte, len(r.writes))
	for i := range r.writes {
		out[i] = append([]byte(nil), r.writes[i]...)
	}
	return out
}

func TestSSHCompatCoalescesWrites(t *testing.T) {
	sink := &sshCompatRecorder{}
	w := newSSHCompatWriter(os.Stdout, sink, 40, sshCompatCoalesce, true)
	w.interval = time.Hour
	if _, err := w.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("b")); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	writes := sink.snapshot()
	if len(writes) != 1 || string(writes[0]) != "ab" {
		t.Fatalf("writes = %q, want one coalesced write", writes)
	}
}

func TestSSHCompatFlushesOnTimer(t *testing.T) {
	sink := &sshCompatRecorder{notify: make(chan struct{}, 1)}
	w := newSSHCompatWriter(os.Stdout, sink, 40, sshCompatCoalesce, true)
	w.interval = 5 * time.Millisecond
	if _, err := w.Write([]byte("timer")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sink.notify:
	case <-time.After(time.Second):
		t.Fatal("coalesced output did not flush on its timer")
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	writes := sink.snapshot()
	if len(writes) != 1 || string(writes[0]) != "timer" {
		t.Fatalf("writes = %q, want timer flush", writes)
	}
}

func TestSSHCompatSplitsLargeWrites(t *testing.T) {
	sink := &sshCompatRecorder{}
	w := newSSHCompatWriter(os.Stdout, sink, 40, sshCompatCoalesce, true)
	w.interval = time.Hour
	w.maxFrame = 4
	if _, err := w.Write([]byte("abcdefghij")); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	writes := sink.snapshot()
	if len(writes) != 3 || string(writes[0]) != "abcd" || string(writes[1]) != "efgh" || string(writes[2]) != "ij" {
		t.Fatalf("writes = %q, want 4/4/2 split", writes)
	}
}

func TestSSHCompatNormalizesScrollRegions(t *testing.T) {
	sink := &sshCompatRecorder{}
	w := newSSHCompatWriter(os.Stdout, sink, 40, sshCompatNoScroll, true)
	w.interval = time.Hour
	if _, err := w.Write([]byte("\x1b[2;43rhello\x1b[1;40r")); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	writes := sink.snapshot()
	if len(writes) != 1 || string(writes[0]) != "\x1b[1;40rhello\x1b[1;40r" {
		t.Fatalf("write = %q, want normalized full-screen regions", writes)
	}
}

func TestSSHCompatCoalesceLeavesScrollRegions(t *testing.T) {
	sink := &sshCompatRecorder{}
	w := newSSHCompatWriter(os.Stdout, sink, 40, sshCompatCoalesce, true)
	w.interval = time.Hour
	const frame = "\x1b[2;43rhello"
	if _, err := w.Write([]byte(frame)); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	writes := sink.snapshot()
	if len(writes) != 1 || string(writes[0]) != frame {
		t.Fatalf("write = %q, want unchanged frame", writes)
	}
}

func TestSSHCompatFlushReturnsSinkError(t *testing.T) {
	sink := &sshCompatRecorder{err: errors.New("broken pipe")}
	w := newSSHCompatWriter(os.Stdout, sink, 40, sshCompatCoalesce, true)
	w.interval = time.Hour
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err == nil || !strings.Contains(err.Error(), "broken pipe") {
		t.Fatalf("Flush error = %v, want broken pipe", err)
	}
}

func TestParseSSHCompatMode(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want sshCompatMode
	}{
		{"", sshCompatOff},
		{"off", sshCompatOff},
		{"coalesce", sshCompatCoalesce},
		{" NOSCROLL ", sshCompatNoScroll},
		{"vt", sshCompatVT},
	} {
		got, err := parseSSHCompatMode(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("parseSSHCompatMode(%q) = %v, %v; want %v", tc.raw, got, err, tc.want)
		}
	}
	if _, err := parseSSHCompatMode("bogus"); err == nil {
		t.Fatal("invalid mode was accepted")
	}
}
