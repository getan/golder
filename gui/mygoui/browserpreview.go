package mygoui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"image"
	_ "image/png"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/getan/golder/gui/appsession"
	"github.com/getan/golder/internal/browserctl"
)

type browserWindowUpdater interface {
	Update(func())
}

type browserWindowState struct {
	win              browserWindowUpdater
	surface          *appsession.BrowserSurface
	socket           string
	browserID        string
	bitmap           *ui.Bitmap
	address          string
	pageURL          string
	title            string
	err              string
	tabs             []appsession.BrowserTab
	pointerDown      bool
	pendingManual    func(context.Context) error
	frameTarget      browserctl.Target
	continuationView func(*ui.Context)
	frameFailures    int
	loading          bool

	frameW, frameH float32
	viewW, viewH   float32
	viewportW      int
	viewportH      int
	resizeMu       sync.Mutex
	resizeSequence atomic.Uint64
	viewSequence   atomic.Uint64
	switching      atomic.Bool
}

// openBrowserPreview attaches the native interactive surface in the main
// window's right drawer. The Bitmap route remains toolkit-native and shares no
// terminal renderer.
func (a *App) openBrowserPreview(browser appsession.BrowserPreview) {
	wasOpen := a.browserPanelOpen
	a.closeBrowserPanel()
	if !wasOpen {
		a.rightPreferred = rightPanelNone
	}
	ctx, cancel := context.WithCancel(context.Background())
	state := &browserWindowState{socket: browserSocketKey(browser.Socket), browserID: browser.Browser, address: browser.URL, pageURL: browser.URL, title: browser.Title, loading: true}
	state.continuationView = func(c *ui.Context) { a.browserContinuationView(c, browser.Browser) }
	if state.title == "" {
		state.title = browser.URL
	}
	a.browserState, a.browserCancel, a.browserPanelOpen = state, cancel, true
	a.browserCloseConfirm = false
	if a.win != nil {
		state.win = a.win
		go attachBrowserSurface(ctx, a.win, state, browser)
	}
}

func (a *App) closeBrowserPanel() {
	if a.browserCancel != nil {
		a.browserCancel()
		a.browserCancel = nil
	}
	if a.browserState != nil {
		a.browserState.pendingManual = nil
		a.browserState.viewSequence.Add(1)
		if a.browserState.surface != nil {
			a.browserState.surface.Close()
		}
	}
	a.browserState = nil
	a.browserPanelOpen = false
	a.browserCloseConfirm = false
}

func (a *App) browserPanel(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Grow(1).MinWidth(0).BorderWidth(0, 0, 0, 1).BorderColor(t.Border).Children(func() {
		ui.Row(c).Height(36).Padding(5, 10).Gap(8).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			ui.Icon(c, browserMonochromeIcon).Size(15, 15)
			if a.browserState != nil {
				ui.Text(c, oneLine(a.browserState.title, 70)).FontSize(12).Grow(1).SingleLine().Ellipsis("…")
			} else {
				ui.Text(c, "Browser").FontSize(12).Grow(1)
			}
			if subtleButton(c, "×").Tooltip("Close browser").Clicked() {
				a.browserCloseConfirm = true
			}
		})
		if a.browserCloseConfirm && a.browserState != nil {
			ui.Row(c).Height(38).Padding(5, 10).Gap(8).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
				ui.Text(c, "Close this browser? The agent's session ends with it.").
					FontSize(12).TextColor(t.TextMuted).Grow(1).SingleLine().Ellipsis("…")
				if subtleButton(c, "Cancel").Clicked() {
					a.browserCloseConfirm = false
				}
				if subtleButton(c, "Close").Clicked() {
					a.closeBrowserSession()
				}
			})
		}
		if a.browserState != nil {
			browserSurfaceView(c, a.browserState)
		}
	})
}

// closeBrowserSession quits the browser behind the panel and only then drops the
// local surface. Releasing the panel first would hide which browser was asked to
// quit, and a failure would leave nothing on screen to retry against.
func (a *App) closeBrowserSession() {
	state := a.browserState
	a.browserCloseConfirm = false
	if state == nil || state.surface == nil {
		a.hideBrowserPanel()
		return
	}
	surface := state.surface
	controller := a.ctrl
	if controller == nil {
		a.banner, a.bannerErr = "Browser session is unavailable.", true
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		err := controller.CloseBrowserSurface(ctx, surface, state.socket, state.browserID)
		if a.win == nil {
			return
		}
		a.win.Update(func() {
			if a.browserState != state {
				return // the person switched to another view while close was pending
			}
			if err != nil {
				a.banner, a.bannerErr = err.Error(), true
				return
			}
			a.closeBrowserPanel()
		})
	}()
}

func attachBrowserSurface(ctx context.Context, win *mygo.Window, state *browserWindowState, preview appsession.BrowserPreview) {
	openCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	surface, err := appsession.OpenBrowserSurface(openCtx, preview)
	cancel()
	if err != nil {
		win.Update(func() { state.err = err.Error() })
		return
	}
	select {
	case <-ctx.Done():
		surface.Close()
		return
	default:
	}
	title, rawURL, _ := surface.State()
	win.Update(func() {
		if ctx.Err() != nil {
			surface.Close()
			return
		}
		state.surface = surface
		state.title, state.address, state.pageURL = title, rawURL, rawURL
	})

	firstFrameDeadline := time.Now().Add(3 * time.Second)
	firstFrameReady := false
	delay := 5 * time.Millisecond
	var lastDigest [sha256.Size]byte
	var lastBitmap *ui.Bitmap
	var lastBitmapW, lastBitmapH float32
	for {
		sequence := state.viewSequence.Load()
		frameCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		frame, frameErr := surface.Capture(frameCtx)
		stop()
		var bitmap *ui.Bitmap
		var width, height float32
		if frameErr == nil {
			digest := sha256.Sum256(frame.PNG)
			if digest == lastDigest && lastBitmap != nil {
				bitmap, width, height = lastBitmap, lastBitmapW, lastBitmapH
			} else {
				img, _, decodeErr := image.Decode(bytes.NewReader(frame.PNG))
				if decodeErr != nil {
					frameErr = decodeErr
				} else {
					bitmap = ui.NewBitmap(img)
					bounds := img.Bounds()
					width, height = float32(bounds.Dx()), float32(bounds.Dy())
					if !firstFrameReady && time.Now().Before(firstFrameDeadline) && !browserImageReady(img) {
						bitmap = nil
					} else {
						lastDigest, lastBitmap, lastBitmapW, lastBitmapH = digest, bitmap, width, height
					}
				}
			}
		}
		_, _, inputErr := surface.State()
		win.Update(func() {
			if ctx.Err() != nil || state.switching.Load() || state.viewSequence.Load() != sequence {
				return
			}
			if bitmap != nil {
				firstFrameReady = true
				state.loading = false
				if state.frameTarget != frame.Target {
					state.resizeSequence.Add(1)
					state.viewportW, state.viewportH = 0, 0
					state.pointerDown = false
				}
				state.bitmap, state.frameW, state.frameH = bitmap, width, height
				state.frameTarget = frame.Target
				state.title, state.tabs = frame.Title, frame.Tabs
				previousURL := state.pageURL
				state.pageURL = frame.URL
				if state.address == "" || state.address == previousURL {
					state.address = frame.URL
				}
			}
			if !firstFrameReady && time.Now().Before(firstFrameDeadline) {
				state.err, state.frameFailures = "", 0
			} else {
				state.applyFrameResult(frameErr, inputErr)
				state.loading = false
			}
		})
		if firstFrameReady || time.Now().After(firstFrameDeadline) {
			delay = 150 * time.Millisecond
		} else {
			delay = min(2*delay, 150*time.Millisecond)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			surface.Close()
			return
		case <-timer.C:
		}
	}
}

func browserImageReady(img image.Image) bool {
	b := img.Bounds()
	if b.Empty() {
		return false
	}
	points := [][2]int{{b.Min.X + b.Dx()/2, b.Min.Y + b.Dy()/2}, {b.Min.X + b.Dx()/4, b.Min.Y + b.Dy()/4}, {b.Max.X - 1, b.Max.Y - 1}}
	for _, p := range points {
		r, g, bl, a := img.At(p[0], p[1]).RGBA()
		if a > 0 && (r|g|bl) > 0 {
			return true
		}
	}
	return false
}

// A capture failure invalidates the displayed input target, even if the old
// pixels still exist. Brief 500s during navigation are common; keep retrying
// without a red error flash, but surface a persistent failure to the operator.
func (state *browserWindowState) applyFrameResult(frameErr, inputErr error) {
	if frameErr != nil {
		state.bitmap, state.frameW, state.frameH = nil, 0, 0
		state.frameFailures++
		if strings.Contains(frameErr.Error(), "screenshot server returned 500") && state.frameFailures < 3 {
			state.err = ""
			return
		}
		state.err = "Browser preview unavailable: " + frameErr.Error()
		return
	}
	state.frameFailures = 0
	state.err = ""
	if inputErr != nil {
		state.err = inputErr.Error()
	}
}

func browserSurfaceView(c *ui.Context, state *browserWindowState) {
	theme := c.Theme()
	ui.Column(c).Fill().Background(theme.Background).Children(func() {
		if state.continuationView != nil {
			state.continuationView(c)
		}
		ui.Row(c).Height(48).Padding(7, 10).Gap(7).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(theme.Border).Children(func() {
			browserChromeButton(c, "←", "Back", state.surface != nil, func() {
				runBrowserAction(state, func(ctx context.Context) error { return state.surface.Back(ctx) })
			})
			browserChromeButton(c, "→", "Forward", state.surface != nil, func() {
				runBrowserAction(state, func(ctx context.Context) error { return state.surface.Forward(ctx) })
			})
			browserChromeButton(c, "↻", "Reload", state.surface != nil, func() {
				runBrowserAction(state, func(ctx context.Context) error { return state.surface.Reload(ctx) })
			})
			address := ui.TextInput(c, &state.address).Grow(1).Placeholder("Enter a URL")
			address.OnSubmit(func() {
				if state.surface != nil && strings.TrimSpace(state.address) != "" {
					runBrowserAction(state, func(ctx context.Context) error {
						return state.surface.Navigate(ctx, state.address)
					})
				}
			})
			if subtleButton(c, "Open externally").Clicked() && state.address != "" {
				_ = mygo.Shell.OpenExternal(state.address)
			}
			tabs := ui.MenuButton(c, "Tabs", func(menu *ui.Menu) {
				for _, tab := range state.tabs {
					tab := tab
					label := strings.TrimSpace(tab.Title)
					if label == "" {
						label = tab.URL
					}
					if menu.Item(oneLine(label, 70)).Checked(tab.Active).Chosen() {
						runBrowserSelection(state, func(ctx context.Context) error { return state.surface.ActivateTab(ctx, tab.ID) })
					}
				}
			})
			hoverBorder(c, tabs)
			browserChromeButton(c, "+", "New tab", state.surface != nil, func() {
				runBrowserSelection(state, func(ctx context.Context) error { return state.surface.NewTab(ctx, "about:blank") })
			})
			activeID := activeBrowserTab(state.tabs)
			browserChromeButton(c, "×", "Close tab", state.surface != nil && activeID != "", func() {
				runBrowserSelection(state, func(ctx context.Context) error { return state.surface.CloseTab(ctx, activeID) })
			})
		})

		viewport := ui.Box(c).Grow(1).MinHeight(0).Background(theme.Surface).Focusable().InputMethod(true).
			TextCaret(ui.Rect{X: 8, Y: 8, W: 1, H: 18})
		viewport.HandleInput(func(event ui.InputEvent) bool {
			return handleBrowserInput(state, event)
		})
		viewport.Children(func() {
			switch {
			case state.bitmap != nil:
				ui.Image(c, state.bitmap).Fill().Fit(ui.Contain)
			case state.err != "":
				ui.Column(c).Fill().Center().Children(func() {
					ui.Text(c, state.err).FontSize(12).TextColor(theme.Danger).MaxWidth(600).TextAlign(ui.Center)
				})
			default:
				ui.Column(c).Fill().Center().Gap(8).Children(func() {
					ui.Spinner(c)
					label := "Connecting to Chromium…"
					if state.loading {
						label = "Opening browser…"
					}
					ui.Text(c, label).FontSize(12).TextColor(theme.TextMuted)
				})
			}
		})
		bounds := viewport.Bounds()
		if bounds.W > 0 && bounds.H > 0 {
			state.viewW, state.viewH = bounds.W, bounds.H
			wantW, wantH := int(math.Round(float64(bounds.W))), int(math.Round(float64(bounds.H)))
			if state.surface != nil && state.frameTarget.TabID != "" && !state.switching.Load() && wantW > 0 && wantH > 0 &&
				(absInt(wantW-state.viewportW) > 4 || absInt(wantH-state.viewportH) > 4) {
				state.viewportW, state.viewportH = wantW, wantH
				surface, target := state.surface, state.frameTarget
				sequence := state.resizeSequence.Add(1)
				go func() {
					state.resizeMu.Lock()
					defer state.resizeMu.Unlock()
					if state.resizeSequence.Load() != sequence {
						return
					}
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_ = surface.ResizeTarget(ctx, target, wantW, wantH)
				}()
			}
		}

		ui.Row(c).Height(30).Padding(0, 10).AlignItems(ui.Center).
			BorderWidth(1, 0, 0, 0).BorderColor(theme.Border).Children(func() {
			label := "Interactive Chromium · mouse, keyboard, scroll and IME enabled"
			if state.surface == nil || !state.surface.NativePointerAvailable() {
				label = "Interactive Chromium · native pointer unavailable"
			}
			ui.Text(c, label).FontSize(10).TextColor(theme.TextMuted)
			ui.Spacer(c)
			if state.err != "" {
				ui.Text(c, state.err).FontSize(10).TextColor(theme.Danger).SingleLine().Ellipsis("…").MaxWidth(420)
			}
		})
	})
}

func browserChromeButton(c *ui.Context, label, tooltip string, enabled bool, click func()) {
	if subtleButton(c, label, !enabled).Tooltip(tooltip).Clicked() {
		click()
	}
}

func runBrowserAction(state *browserWindowState, action func(context.Context) error) {
	if state.surface == nil || state.win == nil {
		return
	}
	win := state.win
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := action(ctx)
		win.Update(func() {
			if err != nil {
				state.err = err.Error()
			}
		})
	}()
}

// Never leave the old tab's pixels or coordinates interactive after selection
// changes, and discard frames and resize work issued before that change.
func runBrowserSelection(state *browserWindowState, action func(context.Context) error) {
	if state.switching.Load() {
		state.pendingManual = action
		return
	}
	startBrowserSelection(state, action)
}

func startBrowserSelection(state *browserWindowState, action func(context.Context) error) {
	if state.surface == nil || state.win == nil || state.switching.Swap(true) {
		return
	}
	sequence := state.viewSequence.Add(1)
	state.resizeSequence.Add(1)
	state.bitmap, state.frameW, state.frameH = nil, 0, 0
	state.pointerDown = false
	win, surface := state.win, state.surface
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := action(ctx)
		var tabs []appsession.BrowserTab
		if err == nil {
			tabs, err = surface.Tabs(ctx)
		}
		win.Update(func() {
			if state.viewSequence.Load() != sequence {
				return
			}
			state.switching.Store(false)
			state.viewportW, state.viewportH = 0, 0
			if tabs != nil {
				state.tabs = tabs
			}
			if err != nil {
				state.err = err.Error()
			}
			if next := state.pendingManual; next != nil {
				state.pendingManual = nil
				startBrowserSelection(state, next)
			}
		})
	}()
}

func handleBrowserInput(state *browserWindowState, event ui.InputEvent) bool {
	if state.surface == nil || state.switching.Load() || state.bitmap == nil {
		return false
	}
	x, y, inside := browserViewportPoint(state, event.X, event.Y)
	switch event.Kind {
	case ui.InputPointerDown:
		if !inside {
			return false
		}
		accepted := state.surface.InputTarget(state.frameTarget, appsession.BrowserInput{Kind: appsession.BrowserPointerDown, X: x, Y: y, Button: event.Button, Clicks: event.Clicks})
		if accepted && event.Button == 0 {
			state.pointerDown = true
		}
		return accepted
	case ui.InputPointerMove:
		if !inside {
			return false
		}
		return state.surface.InputTarget(state.frameTarget, appsession.BrowserInput{Kind: appsession.BrowserPointerMove, X: x, Y: y, Button: event.Button, Clicks: event.Clicks})
	case ui.InputPointerUp:
		if !inside && state.pointerDown {
			x, y, inside = browserViewportPointClamped(state, event.X, event.Y)
		}
		state.pointerDown = false
		if !inside {
			return false
		}
		return state.surface.InputTarget(state.frameTarget, appsession.BrowserInput{Kind: appsession.BrowserPointerUp, X: x, Y: y, Button: event.Button, Clicks: event.Clicks})
	case ui.InputScroll:
		if !inside {
			return false
		}
		return state.surface.InputTarget(state.frameTarget, appsession.BrowserInput{Kind: appsession.BrowserScroll, X: x, Y: y, DX: float64(event.DX), DY: float64(event.DY)})
	case ui.InputText:
		return state.surface.InputTarget(state.frameTarget, appsession.BrowserInput{Kind: appsession.BrowserText, Text: event.Text})
	case ui.InputKeyDown:
		if key := browserKey(event.Key); key != "" {
			return state.surface.InputTarget(state.frameTarget, appsession.BrowserInput{Kind: appsession.BrowserKey, Key: key})
		}
	}
	return false
}

func browserViewportPoint(state *browserWindowState, x, y float32) (float64, float64, bool) {
	return browserViewportCoordinates(state, x, y, false)
}

func browserViewportPointClamped(state *browserWindowState, x, y float32) (float64, float64, bool) {
	return browserViewportCoordinates(state, x, y, true)
}

func browserViewportCoordinates(state *browserWindowState, x, y float32, clamp bool) (float64, float64, bool) {
	if state.frameW <= 0 || state.frameH <= 0 || state.viewW <= 0 || state.viewH <= 0 {
		return 0, 0, false
	}
	scale := min(state.viewW/state.frameW, state.viewH/state.frameH)
	displayW, displayH := state.frameW*scale, state.frameH*scale
	offsetX, offsetY := (state.viewW-displayW)/2, (state.viewH-displayH)/2
	if clamp {
		x = max(offsetX, min(x, offsetX+displayW))
		y = max(offsetY, min(y, offsetY+displayH))
	} else if x < offsetX || y < offsetY || x > offsetX+displayW || y > offsetY+displayH {
		return 0, 0, false
	}
	return float64((x - offsetX) / scale), float64((y - offsetY) / scale), true
}

func browserKey(key ui.Key) string {
	switch key {
	case ui.KeyBackspace:
		return "Backspace"
	case ui.KeyEnter:
		return "Enter"
	case ui.KeyLeft:
		return "ArrowLeft"
	case ui.KeyRight:
		return "ArrowRight"
	case ui.KeyUp:
		return "ArrowUp"
	case ui.KeyDown:
		return "ArrowDown"
	case ui.KeyTab:
		return "Tab"
	case ui.KeyEscape:
		return "Escape"
	case ui.KeyDelete:
		return "Delete"
	case ui.KeyHome:
		return "Home"
	case ui.KeyEnd:
		return "End"
	case ui.KeyPageUp:
		return "PageUp"
	case ui.KeyPageDown:
		return "PageDown"
	default:
		return ""
	}
}

func absInt(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func activeBrowserTab(tabs []appsession.BrowserTab) string {
	for _, tab := range tabs {
		if tab.Active {
			return tab.ID
		}
	}
	return ""
}
