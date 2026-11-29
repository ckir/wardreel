// Command seekcheck serves one recorded segment and a page that tests whether
// a browser can seek inside it, and logs what the browser asked for. It
// answers an open question of the design and is not part of the product.
//
//	go run ./internal/tools/seekcheck <file.mp4> <seconds>
//
// <seconds> is how long the file lasts. The page seeks to four fixed places
// in it, forwards and backwards, and records where the browser actually
// lands. The places come from <seconds>, not from the length the browser
// reports, because a browser that cannot index the file may report a length
// of a second or two, or an infinite one. Each seek is given 20 seconds, so a
// browser that can get there only by downloading everything before that
// point has the chance to, and the log shows how much it downloaded.
//
// Use a file of realistic size: tens of megabytes. A browser that already
// holds the whole file can seek inside it without any index, so a small file
// passes whatever the format. The log printed here shows, for every seek, how
// much video had been sent when the seek was issued; a result means something
// only when that is well short of the whole file.
//
// The video is served at an address that is new on every start, so a browser
// cannot answer from a file it fetched during an earlier run.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const page = `<!doctype html>
<meta charset="utf-8">
<title>seekcheck: running</title>
<video id="v" src="VIDEO_URL" muted playsinline controls width="640"></video>
<pre id="out">running...</pre>
<script>
const EXPECT = EXPECT_SECONDS;
// Fractions of the file's real length to seek to, in this order: forwards
// and backwards. They are chosen so that no two land on the same picture of
// a short clip played in a loop.
const TARGETS = [0.52, 0.11, 0.87, 0.27];
const SEEK_LIMIT = 20000; // milliseconds allowed for one seek
const v = document.getElementById('v'), out = document.getElementById('out');
const r = {userAgent: navigator.userAgent, seeks: []};

// mark tells the server what the page is about to do. The server prints it
// with the amount of video sent so far. Each mark is awaited, so the server
// has recorded it before the page acts.
function mark(text) {
  return fetch('/mark', {method: 'POST', body: text}).catch(() => {});
}
function once(name) {
  return new Promise(resolve => v.addEventListener(name, resolve, {once: true}));
}
function sleep(ms) {
  return new Promise(resolve => setTimeout(resolve, ms));
}
function seekableEnd() {
  return v.seekable.length ? v.seekable.end(v.seekable.length - 1) : 0;
}

let finished = false;
async function done(pass, why) {
  if (finished) return;
  finished = true;
  r.pass = pass; r.why = why;
  r.durationAtEnd = String(v.duration);
  out.textContent = JSON.stringify(r, null, 2);
  await mark('result: ' + JSON.stringify(r));
  document.title = 'seekcheck: ' + (pass ? 'PASS' : 'FAIL');
}
setTimeout(() => done(false, 'timed out after 100 s'), 100000);
v.addEventListener('error', () => done(false, 'media error ' + (v.error && v.error.code)));

async function run() {
  if (v.readyState < 1) await once('loadedmetadata');
  // What the browser believes about the file before any seek. Kept as text
  // because the length may be reported as Infinity.
  r.duration = String(v.duration);
  r.seekableEnd = String(seekableEnd());
  await mark('metadata: duration ' + v.duration + ' s, seekable to ' + seekableEnd() + ' s');
  for (let i = 0; i < TARGETS.length; i++) {
    if (finished) return;
    const want = EXPECT * TARGETS[i];
    await mark('seek ' + (i + 1) + ': to ' + want.toFixed(1) + ' s');
    const began = performance.now();
    v.currentTime = want;
    const finishedSeek = await Promise.race([once('seeked').then(() => true), sleep(SEEK_LIMIT).then(() => false)]);
    if (finished) return;
    const s = {want: +want.toFixed(1), got: +v.currentTime.toFixed(1), readyState: v.readyState,
               ms: Math.round(performance.now() - began), finished: finishedSeek};
    // readyState 2 or more means the picture at the new position is available.
    s.ok = finishedSeek && Math.abs(v.currentTime - want) < 1.5 && v.readyState >= 2;
    r.seeks.push(s);
    await mark('seeked ' + (i + 1) + ': ' + (finishedSeek ? 'at ' : 'NOT FINISHED after ' + SEEK_LIMIT / 1000 + ' s, at ') +
               s.got + ' s, readyState ' + s.readyState + ', after ' + s.ms + ' ms');
    if (!s.ok) {
      return done(false, 'seek ' + (i + 1) + ': asked for ' + s.want + ' s, ' +
                  (finishedSeek ? 'landed at ' + s.got + ' s' : 'did not finish in ' + SEEK_LIMIT / 1000 + ' s') +
                  ', readyState ' + s.readyState);
    }
  }
  done(true, 'all ' + TARGETS.length + ' seeks landed and showed a picture');
}
run();
</script>
`

// server serves one file and records what the browser does with it.
type server struct {
	file   string
	size   int64
	expect float64 // the file's length in seconds
	token  string  // makes the video's address unique to this start
	out    io.Writer
	mu     sync.Mutex   // serialises lines written to out
	sent   atomic.Int64 // video bytes written to browsers so far
}

func newServer(file string, expect float64, out io.Writer) (*server, error) {
	st, err := os.Stat(file)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s is a folder", file)
	}
	var b [8]byte
	if _, err = rand.Read(b[:]); err != nil {
		return nil, err
	}
	return &server{file: file, size: st.Size(), expect: expect, token: hex.EncodeToString(b[:]), out: out}, nil
}

// videoPath is the address the video is served at for this start only.
func (s *server) videoPath() string { return "/video-" + s.token + ".mp4" }

func (s *server) logf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintf(s.out, format+"\n", args...)
}

// countingWriter counts the bytes of one response as they are written, and
// adds them to the server's running total as it goes, so a mark that arrives
// during a long response sees what has been sent up to that moment.
type countingWriter struct {
	http.ResponseWriter
	total  *atomic.Int64
	n      int64
	status int
}

func (c *countingWriter) WriteHeader(status int) {
	c.status = status
	c.ResponseWriter.WriteHeader(status)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	c.total.Add(int64(n))
	return n, err
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/" {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		html := strings.NewReplacer(
			"VIDEO_URL", s.videoPath(),
			"EXPECT_SECONDS", strconv.FormatFloat(s.expect, 'f', -1, 64),
		).Replace(page)
		_, _ = io.WriteString(w, html)
	})
	mux.HandleFunc(s.videoPath(), func(w http.ResponseWriter, req *http.Request) {
		cw := &countingWriter{ResponseWriter: w, total: &s.sent, status: http.StatusOK}
		http.ServeFile(cw, req, s.file) // ServeFile handles range requests
		asked := req.Header.Get("Range")
		if asked == "" {
			asked = "none"
		}
		s.logf("VIDEO %s range=%s status=%d sent=%d total_sent=%d of %d",
			req.Method, asked, cw.status, cw.n, s.sent.Load(), s.size)
	})
	mux.HandleFunc("/mark", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(req.Body, 8192))
		s.logf("PAGE %s | video bytes sent so far: %d of %d", strings.TrimSpace(string(body)), s.sent.Load(), s.size)
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: seekcheck <file.mp4> <seconds>")
		os.Exit(2)
	}
	expect, err := strconv.ParseFloat(os.Args[2], 64)
	if err != nil || expect <= 0 {
		fmt.Fprintln(os.Stderr, "usage: seekcheck <file.mp4> <seconds>   (seconds is how long the file lasts)")
		os.Exit(2)
	}
	file, err := filepath.Abs(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	s, err := newServer(file, expect, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	const addr = "127.0.0.1:8711"
	fmt.Printf("serving %s (%d bytes)\n", file, s.size)
	fmt.Println("open http://" + addr + "/ in each browser; the page title ends in PASS or FAIL, and the result is printed here")
	if err = http.ListenAndServe(addr, s.handler()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
