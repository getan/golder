//go:build !windows

package workspace

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestWorkspaceDisplayProxyRendersThroughPTY(t *testing.T) {
	t.Setenv("GOLDER_WORKSPACE_VT", "1")
	outerMaster, outerSlave, err := pty.Open()
	if err != nil {
		if errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("pty allocation is blocked by the test sandbox")
		}
		t.Fatal(err)
	}
	if err := pty.Setsize(outerMaster, &pty.Winsize{Rows: 24, Cols: 80}); err != nil {
		if errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("pty size ioctl is blocked by the test sandbox")
		}
		t.Fatal(err)
	}
	defer outerMaster.Close()
	defer outerSlave.Close()

	display, err := newWorkspaceDisplay(outerSlave)
	if err != nil {
		if errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "operation not permitted") {
			t.Skip("pty allocation is blocked by the test sandbox")
		}
		t.Fatal(err)
	}
	defer func() {
		if err := display.Close(); err != nil {
			t.Error(err)
		}
	}()
	if display.Output() == outerSlave {
		t.Fatal("enabled workspace display did not allocate its private pty")
	}
	if _, err := display.Output().Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}

	// Observe the rendered frame while the slave is still open. Closing it
	// immediately after Write can discard unread bytes on macOS before the
	// proxy's reader gets scheduled; this test exercises forwarding, not hangup.
	result := make(chan string, 1)
	go func() {
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, readErr := outerMaster.Read(buf)
			if n > 0 {
				b.Write(buf[:n])
				if strings.Contains(b.String(), "hello") {
					result <- b.String()
					return
				}
			}
			if readErr != nil {
				result <- b.String()
				return
			}
		}
	}()
	select {
	case got := <-result:
		if !strings.Contains(got, "hello") {
			t.Fatalf("workspace display output = %q, want hello", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("workspace display did not emit the rendered frame")
	}
}

func TestWorkspaceDisplayDisabledKeepsRealOutput(t *testing.T) {
	t.Setenv("GOLDER_WORKSPACE_VT", "off")
	display, err := newWorkspaceDisplay(os.Stdout)
	if err != nil {
		t.Fatal(err)
	}
	if display.Output() != os.Stdout {
		t.Fatal("disabled workspace display replaced the real output")
	}
	if err := display.Close(); err != nil {
		t.Fatal(err)
	}
}
