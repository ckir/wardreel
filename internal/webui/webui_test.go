package webui

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebUIEmbeddedAssetsAndRoutes(t *testing.T) {
	h := Handler()

	// 1. GET / and HEAD / serve index.html with 200, text/html, Cache-Control: no-cache, X-Content-Type-Options: nosniff.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, target := range []string{"/", "/index.html"} {
			req := httptest.NewRequest(method, target, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s status = %d, want 200", method, target, rec.Code)
			}
			ct := rec.Header().Get("Content-Type")
			if !strings.HasPrefix(ct, "text/html") {
				t.Errorf("%s %s Content-Type = %q, want text/html...", method, target, ct)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
				t.Errorf("%s %s Cache-Control = %q, want no-cache", method, target, cc)
			}
			if xcto := rec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
				t.Errorf("%s %s X-Content-Type-Options = %q, want nosniff", method, target, xcto)
			}
			if method == http.MethodHead && rec.Body.Len() != 0 {
				t.Errorf("HEAD %s returned non-empty body (%d bytes)", target, rec.Body.Len())
			}
			if method == http.MethodGet && !strings.Contains(rec.Body.String(), "<html") {
				t.Errorf("GET %s body does not look like HTML", target)
			}
		}
	}

	// 2. Static assets serve 200 with appropriate MIME types and nosniff.
	assets := []struct {
		path      string
		mimeCheck func(string) bool
		wantDesc  string
	}{
		{"/styles.css", func(ct string) bool { return strings.HasPrefix(ct, "text/css") }, "text/css"},
		{"/app.js", isJSMime, "application/javascript or text/javascript"},
		{"/live.js", isJSMime, "application/javascript or text/javascript"},
		{"/timeline.js", isJSMime, "application/javascript or text/javascript"},
		{"/zones.js", isJSMime, "application/javascript or text/javascript"},
		{"/logs.js", isJSMime, "application/javascript or text/javascript"},
	}
	for _, asset := range assets {
		req := httptest.NewRequest(http.MethodGet, asset.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", asset.path, rec.Code)
		}
		ct := rec.Header().Get("Content-Type")
		if !asset.mimeCheck(ct) {
			t.Errorf("GET %s Content-Type = %q, want %s", asset.path, ct, asset.wantDesc)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("GET %s Cache-Control = %q, want no-cache", asset.path, cc)
		}
		etag := rec.Header().Get("ETag")
		if etag == "" || !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) {
			t.Errorf("GET %s ETag = %q, want non-empty strong quoted ETag", asset.path, etag)
		}
		if xcto := rec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
			t.Errorf("GET %s X-Content-Type-Options = %q, want nosniff", asset.path, xcto)
		}
		if rec.Body.Len() == 0 {
			t.Errorf("GET %s returned empty body", asset.path)
		}

		// Conditional GET with If-None-Match returns 304 Not Modified.
		condReq := httptest.NewRequest(http.MethodGet, asset.path, nil)
		condReq.Header.Set("If-None-Match", etag)
		condRec := httptest.NewRecorder()
		h.ServeHTTP(condRec, condReq)
		if condRec.Code != http.StatusNotModified {
			t.Errorf("GET %s with If-None-Match=%s status = %d, want 304", asset.path, etag, condRec.Code)
		}
		if condRec.Body.Len() != 0 {
			t.Errorf("GET %s 304 returned non-empty body (%d bytes)", asset.path, condRec.Body.Len())
		}

		// HEAD on static asset returns 200 with empty body.
		headReq := httptest.NewRequest(http.MethodHead, asset.path, nil)
		headRec := httptest.NewRecorder()
		h.ServeHTTP(headRec, headReq)
		if headRec.Code != http.StatusOK {
			t.Errorf("HEAD %s status = %d, want 200", asset.path, headRec.Code)
		}
		if headRec.Body.Len() != 0 {
			t.Errorf("HEAD %s returned non-empty body (%d bytes)", asset.path, headRec.Body.Len())
		}
	}

	// 1b. Root / also returns a strong quoted ETag and supports If-None-Match -> 304.
	{
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		etag := rec.Header().Get("ETag")
		if etag == "" || !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) {
			t.Errorf("GET / ETag = %q, want non-empty strong quoted ETag", etag)
		} else {
			condReq := httptest.NewRequest(http.MethodGet, "/", nil)
			condReq.Header.Set("If-None-Match", etag)
			condRec := httptest.NewRecorder()
			h.ServeHTTP(condRec, condReq)
			if condRec.Code != http.StatusNotModified {
				t.Errorf("GET / with If-None-Match=%s status = %d, want 304", etag, condRec.Code)
			}
		}
	}

	// 3. Extensionless SPA routes fall back to index.html with 200 for GET and HEAD.
	spaRoutes := []string{"/live", "/cameras", "/cameras/cam1", "/zones/cam1", "/system", "/logs"}
	for _, route := range spaRoutes {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req := httptest.NewRequest(method, route, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s status = %d, want 200", method, route, rec.Code)
			}
			ct := rec.Header().Get("Content-Type")
			if !strings.HasPrefix(ct, "text/html") {
				t.Errorf("%s %s Content-Type = %q, want text/html...", method, route, ct)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
				t.Errorf("%s %s Cache-Control = %q, want no-cache", method, route, cc)
			}
			if etag := rec.Header().Get("ETag"); etag == "" || !strings.HasPrefix(etag, `"`) {
				t.Errorf("%s %s ETag = %q, want strong quoted ETag", method, route, etag)
			}
			if xcto := rec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
				t.Errorf("%s %s X-Content-Type-Options = %q, want nosniff", method, route, xcto)
			}
			if method == http.MethodHead && rec.Body.Len() != 0 {
				t.Errorf("HEAD %s returned non-empty body (%d bytes)", route, rec.Body.Len())
			}
			if method == http.MethodGet && !strings.Contains(rec.Body.String(), "<html") {
				t.Errorf("GET %s did not return index.html", route)
			}
		}
	}

	// 4. Missing asset paths with extensions return 404.
	missingAssets := []string{"/nope.js", "/missing/file.css", "/favicon.ico", "/static/app.js"}
	for _, p := range missingAssets {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", p, rec.Code)
		}
		if xcto := rec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
			t.Errorf("GET %s X-Content-Type-Options = %q, want nosniff", p, xcto)
		}
	}

	// 5. /api and /api/... never fall back to index.html; return 404.
	apiPaths := []string{
		"/api",
		"/api/",
		"/api/v1/system",
		"/api/v1/cameras/cam1",
		"/foo/../api/v1/auth/status",
		"//api/v1/auth/status",
		"/api/../index.html",
		"//api/../index.html",
	}
	for _, p := range apiPaths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", p, rec.Code)
		}
		if xcto := rec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
			t.Errorf("GET %s X-Content-Type-Options = %q, want nosniff", p, xcto)
		}
	}

	// 6. Non-GET/non-HEAD methods return 405 Method Not Allowed.
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		req := httptest.NewRequest(method, "/", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s / status = %d, want 405", method, rec.Code)
		}
		if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
			t.Errorf("%s / Allow = %q, want %q", method, allow, "GET, HEAD")
		}
		if xcto := rec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
			t.Errorf("%s / X-Content-Type-Options = %q, want nosniff", method, xcto)
		}
	}

	// 7. Scan all embedded files under static/ to assert zero external http:// or https:// links.
	var fileCount int
	err := fs.WalkDir(staticFS, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		fileCount++
		data, err := fs.ReadFile(staticFS, p)
		if err != nil {
			return err
		}
		lower := strings.ToLower(string(data))
		for _, forbidden := range []string{"http://", "https://", "//cdn."} {
			if strings.Contains(lower, forbidden) {
				t.Errorf("embedded file %s contains forbidden external reference %q", p, forbidden)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir static failed: %v", err)
	}
	if fileCount < 6 {
		t.Errorf("expected at least 6 embedded static files, found %d", fileCount)
	}
}

// TestWebUILoggingAssets pins the logging UI to the API it calls.
func TestWebUILoggingAssets(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := fs.ReadFile(staticFS, "static/"+name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	logsJS := read("logs.js")
	for _, want := range []string{"export async function mountLogsView", "/api/v1/logs?", "/api/v1/logs/file", "oldest_seq", "last_seq"} {
		if !strings.Contains(logsJS, want) {
			t.Errorf("logs.js lacks %q", want)
		}
	}
	if strings.Contains(logsJS, "innerHTML") {
		t.Error("logs.js uses innerHTML; log text must be set as text")
	}
	appJS := read("app.js")
	for _, want := range []string{"import { mountLogsView } from '/logs.js'", "navLink('/logs', 'Logs')", "log_level: logLevelSel.value", "log_file_error"} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js lacks %q", want)
		}
	}
	// A long log file path (no spaces) must wrap inside its card instead of
	// widening the page (seen on Windows with a temp-dir data path).
	if css := read("styles.css"); !strings.Contains(css, ".kv-item > .mono {\n  min-width: 0;\n  overflow-wrap: anywhere;\n}") {
		t.Error("styles.css lacks the wrapping rule for .kv-item > .mono values")
	}
}

func isJSMime(ct string) bool {
	return strings.HasPrefix(ct, "application/javascript") ||
		strings.HasPrefix(ct, "text/javascript")
}
