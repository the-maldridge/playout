package controller

import (
	"context"
	"embed"
	"io/fs"
	"net/http"

	"github.com/the-maldridge/webapp"
)

// SiteModule is the name of the module that serves the controller's own
// static files, under /static/<StaticNamespace>/.
const SiteModule = "site"

// StaticNamespace is the URL namespace of the controller's own static files.
const StaticNamespace = "playout"

// The site icon: an SVG linked from every page, and an ICO at /favicon.ico
// for browsers and tools that only ask the root.
const (
	faviconSVG = "favicon.svg"
	faviconICO = "favicon.ico"
)

//go:embed static
var staticFS embed.FS

// staticFiles returns the controller's static files rooted at the static
// directory.
func staticFiles() fs.FS {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		// Unreachable: the embed directive names the directory literally.
		panic("controller: embedded static files missing: " + err.Error())
	}
	return sub
}

// siteModule contributes the controller's static files.
type siteModule struct{}

var _ webapp.Staticer = siteModule{}

func (siteModule) Static() (string, fs.FS) { return StaticNamespace, staticFiles() }

// siteModuleInfo describes the site module.
func siteModuleInfo() webapp.ModuleInfo {
	return webapp.ModuleInfo{
		Name:    SiteModule,
		Factory: func(*webapp.Scope) (any, error) { return siteModule{}, nil },
	}
}

// shareFavicon hands the theme the icon's URL on every render, so each page,
// the sign-in and error pages included, links it. The URL is stamped with
// the build, so a new icon reaches browsers that cached the old one.
func shareFavicon(a *webapp.App) {
	u := a.ModuleAsset(StaticNamespace, faviconSVG)
	a.Share("favicon", func(context.Context) (any, error) { return u, nil })
}

// faviconHandler serves the ICO at /favicon.ico.
func faviconHandler() http.HandlerFunc {
	ico, err := fs.ReadFile(staticFiles(), faviconICO)
	if err != nil {
		panic("controller: embedded " + faviconICO + " missing: " + err.Error())
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/x-icon")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(ico)
	}
}
