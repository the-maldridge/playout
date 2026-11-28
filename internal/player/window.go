package player

import (
	"github.com/crgimenes/glaze"
)

// WindowOptions configures the player window.
type WindowOptions struct {
	Title         string
	Width, Height int  // the window's size; a kiosk compositor makes it full screen
	Debug         bool // the WebKit inspector
	// Headless keeps the window off screen (glaze Hidden plus
	// DisableThrottling): for the self-test and automated checks. Linux
	// still needs a display session.
	Headless bool

	// OnNavigation and OnClose run on the UI thread.
	OnNavigation func(glaze.NavigationEvent)
	OnClose      func()
}

// Window is the glaze WebView the shell runs in.
//
// glaze ties the web view to the OS thread that created it: NewWindow and
// Run must be called from the same goroutine, which cmd/player keeps on the
// main thread. Everything else here may be called from any goroutine and is
// posted to that thread with Dispatch, because Eval and Navigate call
// straight into WebKitGTK.
type Window struct {
	wv glaze.WebView
}

// NewWindow creates the window. Call it from the goroutine that will call
// Run.
func NewWindow(o WindowOptions) (*Window, error) {
	wv, err := glaze.NewWithOptions(glaze.Options{
		Debug: o.Debug,
		// The page has no channel into the process: Go-to-page is Eval,
		// page-to-Go is fetch() to the loopback server.
		NoBridge: true,
		// Show the native (black) background until the shell can paint,
		// not an empty white page.
		HideUntilLoaded:   !o.Headless,
		Hidden:            o.Headless,
		DisableThrottling: o.Headless,
		// Nothing a page does should persist between runs.
		Ephemeral:    true,
		OnNavigation: o.OnNavigation,
		OnClose:      o.OnClose,
		// Pages the shell frames are not ours: deny them the clipboard,
		// devices, downloads, and new windows (glaze's defaults), and
		// answer their alert/confirm/prompt silently rather than with a
		// dialog on the display.
		OnScriptDialog: func(glaze.ScriptDialog) (bool, string) { return false, "" },
	})
	if err != nil {
		return nil, err
	}
	title := o.Title
	if title == "" {
		title = "playout"
	}
	wv.SetTitle(title)
	if o.Width > 0 && o.Height > 0 {
		wv.SetSize(o.Width, o.Height, glaze.HintNone)
	}
	return &Window{wv: wv}, nil
}

// Run runs the UI loop until Terminate. Call it from the goroutine that
// called NewWindow.
func (w *Window) Run() { w.wv.Run() }

// Terminate ends Run. Safe from any goroutine.
func (w *Window) Terminate() { w.wv.Terminate() }

// Destroy releases the window after Run returns.
func (w *Window) Destroy() { w.wv.Destroy() }

// Navigate loads url in the window.
func (w *Window) Navigate(url string) { w.wv.Dispatch(func() { w.wv.Navigate(url) }) }

// Eval runs JavaScript in the page. Its result is ignored.
func (w *Window) Eval(js string) { w.wv.Dispatch(func() { w.wv.Eval(js) }) }
