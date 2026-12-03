// Package webui embeds and serves the static single-page web UI without
// external asset or build dependencies.
package webui

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed static/*
var staticFS embed.FS

type staticAsset struct {
	data        []byte
	etag        string
	contentType string
}

// Handler returns an http.Handler serving the embedded static web UI with
// extensionless SPA fallback, strict GET/HEAD enforcement, nosniff headers,
// strong ETag / no-cache headers, and 404 isolation for /api paths.
func Handler() http.Handler {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic("webui: static sub-fs: " + err.Error())
	}

	assets := make(map[string]staticAsset)
	if err := fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		data, readErr := fs.ReadFile(sub, p)
		if readErr != nil {
			return readErr
		}
		sum := sha256.Sum256(data)
		assets[p] = staticAsset{
			data:        data,
			etag:        fmt.Sprintf("%q", hex.EncodeToString(sum[:])),
			contentType: contentTypeFor(p),
		}
		return nil
	}); err != nil {
		panic("webui: load static assets: " + err.Error())
	}

	indexAsset, ok := assets["index.html"]
	if !ok {
		panic("webui: missing static/index.html")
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
			serveStaticAsset(w, r, "index.html", indexAsset)
			return
		}

		rel := strings.TrimPrefix(clean, "/")
		if asset, exists := assets[rel]; exists {
			serveStaticAsset(w, r, rel, asset)
			return
		}

		if path.Ext(clean) != "" {
			http.NotFound(w, r)
			return
		}

		serveStaticAsset(w, r, "index.html", indexAsset)
	})
}

func isAPIPath(p string) bool {
	trimmed := strings.TrimLeft(p, "/")
	return trimmed == "api" || strings.HasPrefix(trimmed, "api/")
}

func serveStaticAsset(w http.ResponseWriter, r *http.Request, name string, asset staticAsset) {
	if asset.contentType != "" {
		w.Header().Set("Content-Type", asset.contentType)
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", asset.etag)

	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(asset.data))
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
