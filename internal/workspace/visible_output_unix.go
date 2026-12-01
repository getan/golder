//go:build !windows

package workspace

import (
	"os"
	"strings"
	"sync"

	"github.com/charmbracelet/x/term"
	"github.com/creack/pty"

	"github.com/getan/golder/internal/cli/tui"
)

// displayProxy keeps the workspace client on a real pty and turns its raw
// output into the same VT diff stream the TUI uses. The client still sees a
// terminal (the pty slave), so its TTY checks and terminal modes remain valid.
type displayProxy struct {
	output *os.File
	master *os.File
	slave  *os.File
	vt     tui.VTProxy
	flush  tui.SSHCompatOutput
	done   chan struct{}

	once sync.Once
	err  error
}

func workspaceDisplayEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GOLDER_WORKSPACE_VT"))) {
	case "1", "true", "yes", "on", "vt":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return false
	}
}

func newWorkspaceDisplay(realOut *os.File) (*displayProxy, error) {
	if !workspaceDisplayEnabled() {
		return &displayProxy{output: realOut}, nil
	}
	if realOut == nil {
		realOut = os.Stdout
	}
	cols, rows, err := term.GetSize(realOut.Fd())
	if err != nil || cols < 1 || rows < 1 {
		return &displayProxy{output: realOut}, nil
	}
	master, slave, err := pty.Open()
	if err != nil {
		return nil, err
	}
	if err := pty.Setsize(master, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)}); err != nil {
		_ = master.Close()
		_ = slave.Close()
		return nil, err
	}
	flush, err := tui.NewSSHCompatOutput(realOut, realOut, rows, "coalesce", true)
	if err != nil {
		_ = master.Close()
		_ = slave.Close()
		return nil, err
	}
	vt := tui.NewVTProxy(flush, cols, rows, func() (int, int, error) {
		return term.GetSize(realOut.Fd())
	})
	p := &displayProxy{
		output: slave,
		master: master,
		slave:  slave,
		vt:     vt,
		flush:  flush,
		done:   make(chan struct{}),
	}
	go p.copy()
	return p, nil
}

func (p *displayProxy) Output() *os.File { return p.output }

func (p *displayProxy) copy() {
	defer close(p.done)
	buf := make([]byte, 32*1024)
	for {
		n, err := p.master.Read(buf)
		if n > 0 {
			if _, werr := p.vt.Write(buf[:n]); werr != nil {
				p.err = werr
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *displayProxy) Close() error {
	p.once.Do(func() {
		if p.master == nil {
			return
		}
		_ = p.slave.Close()
		<-p.done
		_ = p.master.Close()
		if err := p.vt.Close(); err != nil && p.err == nil {
			p.err = err
		}
		if err := p.flush.Flush(); err != nil && p.err == nil {
			p.err = err
		}
	})
	return p.err
}
