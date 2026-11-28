// Command player shows what the controller tells it to in a full-screen
// WebView. It must build with CGO_ENABLED=0; see AGENTS.md.
//
// Phase 7 runs it standalone: -state-file shows a state from a file, and
// -watch-state-file follows changes to it. -selftest runs the shell's
// position.js self-test in the WebView and exits 0 on PASS.
//
// On Linux, run it under a kiosk compositor to fill the screen:
//
//	cage -- player -state-file state.json
package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/crgimenes/glaze"

	"github.com/the-maldridge/playout/internal/player"
	"github.com/the-maldridge/playout/internal/proto"
)

var version = "dev"

// glaze ties the web view to the thread that creates it, and some
// platforms require that to be the process's main thread: keep main's
// goroutine on it.
func init() { runtime.LockOSThread() }

func main() {
	code, err := run()
	if err != nil {
		fmt.Fprintln(os.Stderr, "player:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func defaultCache() string {
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "playout-player")
	}
	return filepath.Join(os.TempDir(), "playout-player")
}

func run() (int, error) {
	var (
		stateFile = flag.String("state-file", "", "show the state in this JSON file (debugging, no controller)")
		watch     = flag.Bool("watch-state-file", false, "re-apply -state-file whenever it changes")
		cache     = flag.String("cache", defaultCache(), "cache directory; assets are read from <cache>/assets/<sha256>.<ext>")
		debug     = flag.Bool("debug", false, "debug logging and the WebKit inspector")
		width     = flag.Int("width", 1280, "window width (a kiosk compositor makes the window full screen)")
		height    = flag.Int("height", 720, "window height")
		selftest  = flag.Bool("selftest", false, "run the shell's position.js self-test, print the result, and exit")
		headless  = flag.Bool("headless", false, "keep the window off screen (still needs a display session)")
		showVer   = flag.Bool("version", false, "print the version and exit")
	)
	flag.Parse()
	if *showVer {
		fmt.Println("player", version)
		return 0, nil
	}
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	var initial *proto.State
	if !*selftest {
		if *stateFile == "" {
			return 2, errors.New("-state-file is required until the controller connection arrives (Phase 8)")
		}
		st, err := player.ReadStateFile(*stateFile)
		if err != nil {
			return 1, err
		}
		initial = &st
	}

	assets := filepath.Join(*cache, "assets")
	local, err := player.NewLocal(assets, log)
	if err != nil {
		return 1, err
	}
	defer local.Close()

	var win *player.Window
	p := player.New(pageFunc(func(js string) { win.Eval(js) }), log)
	local.OnHello = p.Hello
	local.OnEvent = p.Event

	exit := 0
	win, err = player.NewWindow(player.WindowOptions{
		Title: "playout player", Width: *width, Height: *height, Debug: *debug, Headless: *headless,
		OnNavigation: func(e glaze.NavigationEvent) {
			if e.Kind == glaze.NavigationFailed {
				log.Warn("navigation failed", "url", e.URL, "error", e.Err)
			}
		},
		OnClose: func() { win.Terminate() },
	})
	if err != nil {
		return 1, fmt.Errorf("window: %w", err)
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	stop := make(chan struct{})
	go func() {
		select {
		case s := <-sigs:
			log.Info("stopping", "signal", s.String())
			win.Terminate()
		case <-stop:
		}
	}()

	if *selftest {
		done := make(chan struct{})
		p.OnEvent = func(e player.Event) {
			if e.Type != "selftest" {
				return
			}
			select {
			case <-done:
				return
			default:
				close(done)
			}
			if e.Pass {
				fmt.Printf("selftest PASS: %d vectors\n", e.Total)
			} else {
				fmt.Printf("selftest FAIL: %d vectors, failed: %v\n", e.Total, e.Failed)
				exit = 1
			}
			win.Terminate()
		}
		go func() {
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				fmt.Println("selftest FAIL: no result within 30s")
				exit = 1
				win.Terminate()
			}
		}()
		win.Navigate(local.SelftestURL())
	} else {
		p.SetState(*initial)
		if *watch {
			go player.WatchStateFile(*stateFile, 250*time.Millisecond, stop, p.SetState, log)
		}
		log.Info("player started", "version", version, "shell", local.Base()+"shell/ (token redacted)", "state", *stateFile)
		win.Navigate(local.ShellURL())
	}

	// Serve once every hook is set. Navigate is only queued until Run, so
	// nothing can load the shell before this.
	go func() {
		if err := local.Serve(); err != nil {
			log.Error("loopback server stopped", "error", err)
			win.Terminate()
		}
	}()
	win.Run()
	close(stop)
	win.Destroy()
	return exit, nil
}

// pageFunc adapts a function to player.Page.
type pageFunc func(string)

func (f pageFunc) Eval(js string) { f(js) }
