// Command fakeplayer is a headless player for tests: it speaks the display
// protocol and logs every message as JSON lines on stdout. It must build
// with CGO_ENABLED=0.
//
//	fakeplayer -controller http://localhost:8080 -id lobby-1 -token ...
//
// The token may come from PLAYOUT_DISPLAY_TOKEN instead of the flag, which
// keeps it out of the process list.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/the-maldridge/playout/internal/fakeplayer"
	"github.com/the-maldridge/playout/internal/proto"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fakeplayer:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := fakeplayer.Config{Log: os.Stdout, PlayerVersion: "fakeplayer/" + version}
	flag.StringVar(&cfg.Controller, "controller", "http://localhost:8080", "controller base URL")
	flag.StringVar(&cfg.DisplayID, "id", "", "display ID")
	flag.StringVar(&cfg.Token, "token", os.Getenv("PLAYOUT_DISPLAY_TOKEN"), "display token (default $PLAYOUT_DISPLAY_TOKEN)")
	flag.DurationVar(&cfg.ReadyDelay, "ready-delay", 0, "wait this long before answering prepare")
	flag.BoolVar(&cfg.Silent, "silent", false, "never answer prepare")
	flag.DurationVar(&cfg.StatusInterval, "status-interval", 5*time.Second, "status report interval")
	reconnect := flag.Bool("reconnect", false, "reconnect with backoff after the connection ends")
	flag.Parse()

	p, err := fakeplayer.New(cfg)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	backoff := time.Second
	for {
		start := time.Now()
		err := p.Run(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if !*reconnect {
			return err
		}
		var de *fakeplayer.DialError
		if errors.As(err, &de) && de.StatusCode != 0 {
			// A refused token will not start working by retrying fast.
			backoff = 30 * time.Second
		} else if fakeplayer.CloseCode(err) == proto.CloseRevoked {
			backoff = 30 * time.Second
		} else if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}
