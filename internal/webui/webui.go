// Package webui embeds and serves the static single-page web UI without
// external asset or build dependencies.
package webui

import (
	"bytes"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed static/*
var staticFS embed.FS

// Handler returns an http.Handler serving the embedded static web UI with
// extensionless SPA fallback, strict GET/HEAD enforcement, nosniff headers,
// and 404 isolation for /api paths.
func Handler() http.Handler {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic("webui: static sub-fs: " + err.Error())
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		clean := path.Clean("/" + r.URL.Path)
		if isAPIPath(r.URL.Path) || isAPIPath(clean) {
			http.NotFound(w, r)
			return
		}

		if clean == "/" || clean == "/index.html" {
			serveStaticFile(w, r, sub, "index.html", "no-cache")
			return
		}

		rel := strings.TrimPrefix(clean, "/")
		if f, err := sub.Open(rel); err == nil {
			info, statErr := f.Stat()
			_ = f.Close()
			if statErr == nil && !info.IsDir() {
				serveStaticFile(w, r, sub, rel, "")
				return
			}
		}

		if path.Ext(clean) != "" {
			http.NotFound(w, r)
			return
		}

		serveStaticFile(w, r, sub, "index.html", "no-cache")
	})
}

func isAPIPath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/")
}

func serveStaticFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, name, cacheControl string) {
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	if ct := contentTypeFor(name); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}

	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

func contentTypeFor(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	default:
		return mime.TypeByExtension(path.Ext(name))
	}
}
