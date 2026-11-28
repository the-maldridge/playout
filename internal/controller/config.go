// Package controller assembles the playout controller: a webapp application
// whose modules administer displays, media, playlists, and what each display
// is showing.
package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// EnvPrefix namespaces every environment variable the controller and the
// framework read, so the listen address is PLAYOUT_ADDR and the database path
// is PLAYOUT_DB.
const EnvPrefix = "PLAYOUT"

// SiteTitle is what the admin pages call the application.
const SiteTitle = "Signage controller"

// Config holds the controller's own settings. The framework's settings
// (address, database, session key, debug) are read by webapp itself under the
// same prefix and are not repeated here.
type Config struct {
	// DataDir holds the SQLite database (unless PLAYOUT_DB says otherwise)
	// and the asset store.
	DataDir string

	// FFmpeg and FFprobe are the binaries used for video ingest. Empty
	// means look them up on PATH when needed.
	FFmpeg  string
	FFprobe string

	// BootstrapIdentity and BootstrapPassword name an administrator that
	// is created on boot if it does not exist. Both or neither.
	BootstrapIdentity string
	BootstrapPassword string
}

// Environment variable suffixes, read under EnvPrefix.
const (
	envDataDir           = "DATA_DIR"
	envFFmpeg            = "FFMPEG"
	envFFprobe           = "FFPROBE"
	envBootstrapIdentity = "BOOTSTRAP_IDENTITY"
	envBootstrapPassword = "BOOTSTRAP_PASSWORD"
)

// DefaultDataDir is used when PLAYOUT_DATA_DIR is unset.
const DefaultDataDir = "./data"

// ConfigFromEnv reads the controller's settings from the environment and
// validates them.
func ConfigFromEnv() (Config, error) {
	get := func(suffix string) string {
		return strings.TrimSpace(os.Getenv(EnvPrefix + "_" + suffix))
	}
	c := Config{
		DataDir:           get(envDataDir),
		FFmpeg:            get(envFFmpeg),
		FFprobe:           get(envFFprobe),
		BootstrapIdentity: get(envBootstrapIdentity),
		// A password is not trimmed: leading spaces are a legal choice.
		BootstrapPassword: os.Getenv(EnvPrefix + "_" + envBootstrapPassword),
	}
	if c.DataDir == "" {
		c.DataDir = DefaultDataDir
	}
	return c, c.Validate()
}

// Validate reports a configuration that cannot work.
func (c Config) Validate() error {
	switch {
	case c.DataDir == "":
		return fmt.Errorf("%s_%s must not be empty", EnvPrefix, envDataDir)
	case c.BootstrapIdentity == "" && c.BootstrapPassword != "":
		return fmt.Errorf("%s_%s is set without %s_%s",
			EnvPrefix, envBootstrapPassword, EnvPrefix, envBootstrapIdentity)
	case c.BootstrapIdentity != "" && c.BootstrapPassword == "":
		return fmt.Errorf("%s_%s is set without %s_%s",
			EnvPrefix, envBootstrapIdentity, EnvPrefix, envBootstrapPassword)
	}
	return nil
}

// DBPath is the SQLite file used when the environment does not choose a
// database itself.
func (c Config) DBPath() string { return filepath.Join(c.DataDir, "playout.db") }

// AssetDir is where ingested media is stored.
func (c Config) AssetDir() string { return filepath.Join(c.DataDir, "assets") }

// dbConfigured reports whether the environment already selects a database,
// in which case the DATA_DIR default stays out of the way.
func dbConfigured() bool {
	for _, k := range []string{"DB", "DB_DSN", "DB_DRIVER"} {
		if strings.TrimSpace(os.Getenv(EnvPrefix+"_"+k)) != "" {
			return true
		}
	}
	return false
}
