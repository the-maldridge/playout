// Command controller serves the playout admin UI and drives the players.
package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/the-maldridge/playout/internal/controller"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "controller:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := controller.ConfigFromEnv()
	if err != nil {
		return err
	}
	// Multipart uploads are spooled to os.TempDir before the upload
	// handler sees them (the CSRF check parses the form). /tmp is often a
	// small tmpfs, which would put a video upload in RAM, so unless the
	// operator chose a TMPDIR, use one on the data disk.
	if os.Getenv("TMPDIR") == "" {
		dir := filepath.Join(cfg.WorkDir(), "spool")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("upload spool directory: %w", err)
		}
		os.Setenv("TMPDIR", dir)
		slog.Info("TMPDIR set for upload spooling", "dir", dir)
	}
	a, err := controller.New(cfg)
	if err != nil {
		return err
	}
	defer a.Close()
	return controller.Run(a)
}
