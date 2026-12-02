package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// log is a buffer the server may write to while the test reads it.
type log struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// waitFor polls the log for a line containing want. A handler writes its line
// after the response has been sent, so the client can be ahead of the log.
func (l *log) waitFor(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(l.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("log never showed %q; log is:\n%s", want, l.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// content is a file of 1000 bytes whose value at each position is known.
func content() []byte {
	b := make([]byte, 1000)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func start(t *testing.T) (*server, *httptest.Server, *log) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "segment.mp4")
	if err := os.WriteFile(file, content(), 0o644); err != nil {
		t.Fatal(err)
	}
	out := &log{}
	s, err := newServer(file, 60, 10, -1, out)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.handler())
	t.Cleanup(ts.Close)
	return s, ts, out
}

func get(t *testing.T, url, rangeHeader string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}

func TestPageNamesTheVideoAndItsLength(t *testing.T) {
	s, ts, _ := start(t)
	status, body := get(t, ts.URL+"/", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if !strings.Contains(string(body), `src="`+s.videoPath()+`"`) {
		t.Fatalf("the page does not point at %s", s.videoPath())
	}
	if !strings.Contains(string(body), "const EXPECT = 60;") {
		t.Fatal("the page does not carry the file's length")
	}
	// The page works out which picture each seek must show from the frame
	// rate, and fails a seek that takes longer than the ceiling.
	if !strings.Contains(string(body), "const FPS = 10;") {
		t.Fatal("the page does not carry the frame rate")
	}
	if !strings.Contains(string(body), "const SEEK_CEILING = 5000;") {
		t.Fatal("the page does not carry the seek time ceiling")
	}
	if !strings.Contains(string(body), "const FIRST = -1;") {
		t.Fatal("with no first number given, the page does not say so")
	}
	if status, _ = get(t, ts.URL+"/something-else", ""); status != http.StatusNotFound {
		t.Fatalf("an unknown address returned %d, want 404", status)
	}
}

func TestVideoHonoursRangeRequestsAndLogsThem(t *testing.T) {
	s, ts, out := start(t)
	status, body := get(t, ts.URL+s.videoPath(), "bytes=10-19")
	if status != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", status)
	}
	if !bytes.Equal(body, content()[10:20]) {
		t.Fatalf("body = %v, want bytes 10 to 19 of the file", body)
	}
	out.waitFor(t, "VIDEO GET range=bytes=10-19 status=206 sent=10 total_sent=10 of 1000")
}

// Every start serves the video at an address of its own, so a browser cannot
// answer from a file it fetched during an earlier run.
func TestEachStartServesTheVideoAtItsOwnAddress(t *testing.T) {
	first, _, _ := start(t)
	second, ts, _ := start(t)
	if first.videoPath() == second.videoPath() {
		t.Fatalf("two servers share the address %s", first.videoPath())
	}
	if status, _ := get(t, ts.URL+first.videoPath(), ""); status != http.StatusNotFound {
		t.Fatalf("an earlier run's address returned %d, want 404", status)
	}
}

// A mark from the page is printed with how much video had been sent when it
// arrived. That is what shows whether a seek was answered from data the
// browser already held.
func TestMarksArePrintedWithTheBytesSentSoFar(t *testing.T) {
	s, ts, out := start(t)
	if status, body := get(t, ts.URL+s.videoPath(), ""); status != http.StatusOK || len(body) != 1000 {
		t.Fatalf("whole file: status %d, %d bytes", status, len(body))
	}
	out.waitFor(t, "VIDEO GET range=none status=200 sent=1000 total_sent=1000 of 1000")

	resp, err := http.Post(ts.URL+"/mark", "text/plain", strings.NewReader("seek 1: to 31.2 s\n"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	out.waitFor(t, "PAGE seek 1: to 31.2 s | video bytes sent so far: 1000 of 1000")
}

func TestMarkAcceptsOnlyPost(t *testing.T) {
	_, ts, _ := start(t)
	if status, _ := get(t, ts.URL+"/mark", ""); status != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mark returned %d, want 405", status)
	}
}

func TestMissingFileIsAnError(t *testing.T) {
	if _, err := newServer(filepath.Join(t.TempDir(), "absent.mp4"), 60, 10, -1, io.Discard); err == nil {
		t.Fatal("no error for a file that does not exist")
	}
}

// When the number on the first picture is known from elsewhere, the page
// checks it, so that a file shown a fixed number of pictures late fails.
func TestPageCarriesTheFirstNumberWhenGiven(t *testing.T) {
	file := filepath.Join(t.TempDir(), "segment.mp4")
	if err := os.WriteFile(file, content(), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := newServer(file, 60, 10, 412, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	_, body := get(t, ts.URL+"/", "")
	if !strings.Contains(string(body), "const FIRST = 412;") {
		t.Fatal("the page does not carry the first picture's number")
	}
}

// Video is sent no faster than the cap, so a browser cannot hold the whole
// file before its first seek and has to use the index to jump.
func TestVideoIsSentNoFasterThanTheRate(t *testing.T) {
	s, ts, _ := start(t)
	s.rate = 2000 // bytes per second: the 1000-byte file takes half a second
	began := time.Now()
	status, body := get(t, ts.URL+s.videoPath(), "")
	took := time.Since(began)
	if status != http.StatusOK || len(body) != 1000 {
		t.Fatalf("status %d, %d bytes", status, len(body))
	}
	if took < 450*time.Millisecond {
		t.Fatalf("1000 bytes at 2000 per second arrived in %v", took)
	}
}
