// Command controller serves the playout admin UI and drives the players.
package main

import (
	"fmt"
	"os"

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
	a, err := controller.New(cfg)
	if err != nil {
		return err
	}
	defer a.Close()
	return a.Run()
}
