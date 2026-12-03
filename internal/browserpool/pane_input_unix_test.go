//go:build darwin || linux

package browserpool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/getan/golder/internal/browserctl"
	"github.com/getan/kitty-browse/browsepane"
	"github.com/getan/kitty-browse/browserhost"
)

func TestSharedPaneManualInputPTY(t *testing.T) {
	chrome := os.Getenv("GOLDER_TEST_CHROMIUM_EXECUTABLE")
	if os.Getenv("GOLDER_TEST_BROWSER_INPUT") != "1" || chrome == "" {
		t.Skip("set GOLDER_TEST_BROWSER_INPUT=1 and GOLDER_TEST_CHROMIUM_EXECUTABLE")
	}
	t.Setenv("TERM", "xterm-kitty")
	t.Setenv("KITTY_WINDOW_ID", "1")
	t.Setenv("TERM_GRAPHICS", "kitty")
	root, err := os.MkdirTemp("", "gb-input-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Shared pane input</title>
<input id="first" style="position:fixed;left:20px;top:24px;width:220px;height:50px">
<input id="second" style="position:fixed;left:20px;top:115px;width:220px;height:50px">
<output id="result"></output>
<script>document.addEventListener('input', e => {
 document.querySelector('#result').textContent = e.target.id + ':' + e.target.value;
});</script>`)
	}))
	defer fixture.Close()
	master, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("PTY unavailable: %v", err)
	}
	defer master.Close()
	defer tty.Close()
	if err := pty.Setsize(master, &pty.Winsize{Rows: 32, Cols: 100, X: 1000, Y: 640}); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 35*time.Second)
	opts := browserhost.SharedOptions{
		StateDir: filepath.Join(root, "state"), RuntimeDir: filepath.Join(root, "run"),
		Browser: browserhost.Options{ProfileDir: filepath.Join(root, "profile"), Chrome: chrome, RequireSandbox: true},
	}
	hubDone := make(chan error, 1)
	go func() { hubDone <- browserhost.ServeShared(ctx, opts) }()
	defer func() { stop(); <-hubDone }()
	sharedInputEventually(t, ctx, "hub readiness", func() bool { return browserhost.SharedReady(ctx, opts.RuntimeDir) })
	view, err := browserhost.OpenShared(ctx, opts, browserhost.ViewID("fixture", "pane"), fixture.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := browserctl.Dial(view.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	output := make(chan string, 1)
	go func() {
		buf := make([]byte, 8192)
		var suffix []byte
		for {
			n, err := master.Read(buf)
			if n > 0 {
				data := append(suffix, buf[:n]...)
				for _, text := range []string{"Automation idle · manual page input available", "Automation paused: user_requested"} {
					if bytes.Contains(data, []byte(text)) {
						select {
						case output <- text:
						default:
						}
					}
				}
				suffix = append(suffix[:0], data[max(0, len(data)-80):]...)
			}
			if err != nil {
				return
			}
		}
	}()
	paneCtx, stopPane := context.WithCancel(ctx)
	paneDone := make(chan error, 1)
	go func() {
		paneDone <- browsepane.RunSharedPane(paneCtx, browsepane.Options{Stdin: tty, Stdout: tty}, view)
	}()
	defer func() {
		stopPane()
		select {
		case <-paneDone:
		case <-time.After(8 * time.Second):
			t.Error("shared pane did not exit")
		}
	}()
	waitFooter := func(want string) {
		t.Helper()
		limit := time.NewTimer(6 * time.Second)
		defer limit.Stop()
		for {
			select {
			case text := <-output:
				if strings.HasPrefix(text, want) {
					return
				}
			case <-limit.C:
				t.Fatalf("pane did not display %q", want)
			}
		}
	}
	assertPage := func(want string) {
		t.Helper()
		sharedInputEventually(t, ctx, want, func() bool {
			raw, _, err := client.Action(ctx, "get", map[string]string{"kind": "text", "selector": "#result"}, browserctl.Target{}, time.Second)
			var got string
			return err == nil && json.Unmarshal(raw, &got) == nil && got == want
		})
	}
	send := func(input string) {
		t.Helper()
		if _, err := io.WriteString(master, input); err != nil {
			t.Fatal(err)
		}
	}
	waitFooter("Automation idle")
	// Hit a real page field from address edit; no automation writes the page.
	send("\x0c\x1b[<0;8;5M\x1b[<0;8;5ma中文\x7f")
	assertPage("first:a中")
	_, _, err = client.Action(ctx, "interaction.pause", map[string]string{"reason": "user_requested"}, browserctl.Target{BrowserID: view.BrowserID}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	waitFooter("Automation paused")
	// While paused, both a page click and Tab can give a field keyboard focus.
	send("\x1b[<0;8;5M\x1b[<0;8;5m\tb中文")
	assertPage("second:b中文")
	state, _, err := client.Action(ctx, "interaction.status", nil, browserctl.Target{BrowserID: view.BrowserID}, time.Second)
	if err != nil || !bytes.Contains(state, []byte(`"paused":true`)) {
		t.Fatalf("manual input changed the pause: %s, %v", state, err)
	}
}

func sharedInputEventually(t *testing.T, ctx context.Context, what string, f func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for !f() {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", what)
		case <-tick.C:
		}
	}
}
