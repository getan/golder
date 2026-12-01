package tui

import (
	"io"
	"os"
	"sync"

	uv "github.com/charmbracelet/ultraviolet"
	vt "tuios.dev/vt"
)

// vtProxy is the Stage 2 compatibility layer. The raw TUI stream is parsed by
// a real VT emulator; the terminal only receives a cell diff, never the raw
// redraw stream. This mirrors the intermediate screen a multiplexer provides.
type vtProxy struct {
	mu     sync.Mutex
	emu    vt.Terminal
	screen *uv.TerminalScreen
	cols   int
	rows   int
	sizeFn func() (int, int, error)

	lastKeyboard int
	cursorKnown  bool
	cursorHidden bool
	err          error
}

// VTProxy is the exported Stage 2 boundary used by the TUI and workspace.
type VTProxy interface {
	io.Writer
	Flush() error
	Close() error
}

// NewVTProxy wraps sink with a VT parser and cell-level diff renderer.
func NewVTProxy(sink io.Writer, cols, rows int, sizeFn func() (int, int, error)) VTProxy {
	return newVTProxy(sink, cols, rows, sizeFn)
}

func newVTProxy(sink io.Writer, cols, rows int, sizeFn func() (int, int, error)) *vtProxy {
	if cols < 1 {
		cols = 80
	}
	if rows < 1 {
		rows = 24
	}
	screen := uv.NewTerminalScreen(sink, uv.Environ(os.Environ()))
	screen.Resize(cols, rows)
	// Each diff is one atomic update for the outer terminal.
	screen.SetSynchronizedUpdates(true)
	return &vtProxy{
		emu:    vt.New(cols, rows),
		screen: screen,
		cols:   cols,
		rows:   rows,
		sizeFn: sizeFn,
	}
}

func (p *vtProxy) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return 0, p.err
	}
	p.resizeLocked()
	if _, err := p.emu.Write(b); err != nil {
		p.err = err
		return 0, err
	}
	if err := p.syncLocked(); err != nil {
		p.err = err
		return 0, err
	}
	return len(b), nil
}

func (p *vtProxy) Flush() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	return p.screen.Flush()
}

func (p *vtProxy) Close() error {
	err := p.Flush()
	if closeErr := p.emu.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (p *vtProxy) resizeLocked() {
	if p.sizeFn == nil {
		return
	}
	cols, rows, err := p.sizeFn()
	if err != nil || cols < 1 || rows < 1 || cols == p.cols && rows == p.rows {
		return
	}
	p.cols, p.rows = cols, rows
	p.emu.Resize(cols, rows)
	p.screen.Resize(cols, rows)
}

func (p *vtProxy) syncLocked() error {
	alt := p.emu.IsAltScreen()
	if alt != p.screen.AltScreen() {
		if alt {
			p.screen.EnterAltScreen()
		} else {
			p.screen.ExitAltScreen()
		}
	}

	mouse := uv.MouseModeNone
	if p.emu.HasAllMotionMode() {
		mouse = uv.MouseModeMotion
	} else if p.emu.HasMouseMode() {
		mouse = uv.MouseModeDrag
	}
	if p.screen.MouseMode() != mouse {
		p.screen.SetMouseMode(mouse)
	}
	if mouse != uv.MouseModeNone && p.screen.MouseEncoding() != uv.MouseEncodingSGR {
		p.screen.SetMouseEncoding(uv.MouseEncodingSGR)
	}

	paste := p.emu.BracketedPasteEnabled()
	if p.screen.BracketedPaste() != paste {
		if paste {
			p.screen.EnableBracketedPaste()
		} else {
			p.screen.DisableBracketedPaste()
		}
	}

	if flags := p.emu.KittyKeyboardFlags(); flags != p.lastKeyboard {
		p.lastKeyboard = flags
		var enh *uv.KeyboardEnhancements
		if flags != 0 {
			enh = &uv.KeyboardEnhancements{
				DisambiguateEscapeCodes:    flags&1 != 0,
				ReportEventTypes:           flags&2 != 0,
				ReportAlternateKeys:        flags&4 != 0,
				ReportAllKeysAsEscapeCodes: flags&8 != 0,
				ReportAssociatedText:       flags&16 != 0,
			}
		}
		p.screen.SetKeyboardEnhancements(enh)
	}

	if title := p.emu.Titles().Title; title != p.screen.WindowTitle() {
		p.screen.SetWindowTitle(title)
	}

	for y := 0; y < p.rows; y++ {
		for x := 0; x < p.cols; {
			cell := p.emu.CellAt(x, y)
			if cell == nil || cell.IsZero() {
				p.screen.SetCell(x, y, uv.EmptyCell.Clone())
				x++
				continue
			}
			cc := cell.Clone()
			width := cc.Width
			if width < 1 {
				cc.Width = 1
				width = 1
			}
			p.screen.SetCell(x, y, cc)
			x += width
		}
	}

	pos := p.emu.CursorPosition()
	p.screen.SetCursorPosition(pos.X, pos.Y)
	hidden := p.emu.IsCursorHidden()
	if !p.cursorKnown || hidden != p.cursorHidden {
		if hidden {
			p.screen.HideCursor()
		} else {
			p.screen.ShowCursor()
		}
		p.cursorKnown = true
		p.cursorHidden = hidden
	}
	p.screen.Render()
	return p.screen.Flush()
}
