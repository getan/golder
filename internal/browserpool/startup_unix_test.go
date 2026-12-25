//go:build darwin || linux

package browserpool

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getan/golder/internal/browserctl"
	"github.com/getan/golder/internal/proc"
	"github.com/getan/kitty-browse/browserhost"
)

func TestHubLaunchUsesFinalRoleWithoutChangingExecutable(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := proc.Command(exe, HelperFlag)
	detach(cmd)
	if cmd.Path != exe || len(cmd.Args) != 2 || cmd.Args[0] != proc.RoleBrowserHub || cmd.Args[1] != HelperFlag || !cmd.SysProcAttr.Setsid {
		t.Fatalf("unexpected launch: %s %q %+v", cmd.Path, cmd.Args, cmd.SysProcAttr)
	}
}

// Measure the first usable page image, not just socket creation. This omits
// terminal probing, image encoding and the terminal's own display latency.
func TestSharedViewStartupTiming(t *testing.T) {
	chrome := os.Getenv("GOLDER_TEST_CHROMIUM_EXECUTABLE")
	if chrome == "" || os.Getenv("GOLDER_TEST_BROWSER_STARTUP") != "1" {
		t.Skip("set GOLDER_TEST_BROWSER_STARTUP=1 and GOLDER_TEST_CHROMIUM_EXECUTABLE")
	}
	root, err := os.MkdirTemp("", "gb-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("CFFIXED_USER_HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("GOLDER_HOME", root)
	opts, err := Options(filepath.Join(root, "profile"), "fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	opts.Browser.Chrome = chrome
	opts.RuntimeDir = filepath.Join(root, "r")
	if err := Prepare(opts); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/image":
			select {
			case <-time.After(2 * time.Second):
				w.WriteHeader(http.StatusNoContent)
			case <-r.Context().Done():
			}
		case "/cold", "/warm", "/slow":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<!doctype html><title>fixture</title><body style="background:#115599">Ready`)
			if r.URL.Path == "/slow" {
				fmt.Fprint(w, `<img src="/image">`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	done := make(chan error, 1)
	go func() { done <- browserhost.ServeShared(ctx, opts) }()
	defer func() { cancel(); <-done }()
	sharedInputEventually(t, ctx, "hub", func() bool { return browserhost.SharedReady(ctx, opts.RuntimeDir) })
	for _, name := range []string{"cold", "warm", "slow"} {
		start := time.Now()
		view, err := Open(ctx, opts, "test", name, server.URL+"/"+name)
		if err != nil {
			t.Fatal(err)
		}
		opened := time.Since(start)
		t.Logf("%s: open=%s", name, opened.Round(time.Millisecond))
		c, err := browserctl.Dial(view.Socket)
		if err != nil {
			t.Fatal(err)
		}
		sharedInputEventually(t, ctx, "fixture pixels", func() bool {
			imageCtx, stop := context.WithTimeout(ctx, 2*time.Second)
			defer stop()
			data, err := c.Screenshot(imageCtx, false)
			if err != nil {
				return false
			}
			img, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				return false
			}
			r, g, b, a := img.At(100, 100).RGBA()
			return r>>8 == 0x11 && g>>8 == 0x55 && b>>8 == 0x99 && a == 0xffff
		})
		t.Logf("%s: first fixture pixels=%s", name, time.Since(start).Round(time.Millisecond))
		c.CloseIdleConnections()
		if err := view.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
