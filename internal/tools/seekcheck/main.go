// Command seekcheck serves one recorded segment and a page that tests whether
// a browser can seek inside it, and logs what the browser asked for. It
// answers an open question of the design and is not part of the product.
//
//	go run ./internal/tools/seekcheck <file.mp4> <seconds> <pictures per second> [first number]
//
// The file must be made from a test clip whose pictures carry their own
// numbers (testclip.MakeCoded). The page seeks to four fixed places in it,
// forwards and backwards, reads back the number of the picture the browser
// shows, and passes a seek only if it is the right picture and the seek took
// no longer than a ceiling. The places come from <seconds>, not from the
// length the browser reports, because a browser that cannot index the file
// may report a length of a second or two, or an infinite one.
//
// A recording starts wherever the test camera's loop was, so the page reads
// the number on the file's first picture and expects each later picture to
// carry that number plus its place. Give [first number] whenever it is known
// from elsewhere (for a recorder's file: the number on the first picture in
// decode order, read by FFmpeg with the edit list ignored); without it a
// file shown a fixed number of pictures late would pass.
//
// A browser that lands on the wrong picture, or one that takes seconds to
// get there because it decodes from the start, used to pass this check: the
// position the browser reports is not evidence of what it shows.
//
// Chrome and Edge do not load video in a window they consider hidden or
// covered. Start them with --disable-backgrounding-occluded-windows,
// --disable-renderer-backgrounding and --disable-background-media-suspend,
// or keep the window in front.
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
	"time"
)

// defaultRate is how fast video is sent: 2 MB/s, about four times the bit
// rate of the 1080p test clips. A browser on the same machine otherwise
// fetches the whole file in seconds and seeks inside what it already holds,
// which shows nothing about the file's index. Capped, it can reach a seek
// point quickly only by asking for that part of the file.
const defaultRate = 2 << 20

const page = `<!doctype html>
<meta charset="utf-8">
<title>seekcheck: running</title>
<video id="v" src="VIDEO_URL" muted playsinline controls width="640"></video>
<pre id="out">running...</pre>
<script>
const EXPECT = EXPECT_SECONDS;
const FPS = FRAME_RATE;
const FIRST = FIRST_NUMBER;   // number the first picture must carry; -1 when not given
// Fractions of the file's real length to seek to, in this order: forwards
// and backwards.
const TARGETS = [0.52, 0.11, 0.87, 0.27];
const SEEK_LIMIT = 20000;   // milliseconds a seek is waited for
// A seek that takes longer than this fails even if it lands. Measured on
// 60-second 1080p files (decision 0001): seeks in files with a keyframe
// table took at most 2,246 ms; with an empty table, which makes the browser
// decode from the start, Chrome and Edge took 7,959 ms or more.
const SEEK_CEILING = 5000;
const v = document.getElementById('v'), out = document.getElementById('out');
const r = {userAgent: navigator.userAgent, seeks: []};

// Every picture of a test clip carries its own number in a strip across the
// top ninth of the picture: 16 cells of equal width, cell 0 always white,
// cell 15 always black, cells 1 to 14 the bits of the number, lowest first.
// The page reads the picture the browser is showing back from a canvas.
const CELL = 8, canvas = document.createElement('canvas');
canvas.width = 16 * CELL; canvas.height = CELL;
const g = canvas.getContext('2d', {willReadFrequently: true});
function shownPicture() {
  g.drawImage(v, 0, 0, v.videoWidth, Math.floor(v.videoHeight / 9), 0, 0, canvas.width, canvas.height);
  const d = g.getImageData(0, 0, canvas.width, canvas.height).data;
  const cell = i => {   // mean brightness of the middle of cell i
    let sum = 0, n = 0;
    for (let y = 2; y < CELL - 2; y++) for (let x = i * CELL + 2; x < (i + 1) * CELL - 2; x++) {
      const p = (y * canvas.width + x) * 4; sum += (d[p] + d[p + 1] + d[p + 2]) / 3; n++;
    }
    return sum / n;
  };
  if (!(cell(0) > 128 && cell(15) < 128)) return -1;   // no strip: not a test clip, or no picture
  let n = 0;
  for (let i = 1; i <= 14; i++) if (cell(i) > 128) n += 1 << (i - 1);
  return n;
}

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
  const last = Math.round(EXPECT * FPS) - 1;
  // A recording starts wherever the test camera's loop happened to be, so
  // the number on its first picture is read first and every later picture
  // is expected to carry that number plus its place in the file. A file
  // that contains the loop's restart fails, which is the right outcome:
  // its numbers no longer say which picture is which.
  v.currentTime = 0.5 / FPS;
  if (!(await Promise.race([once('seeked').then(() => true), sleep(SEEK_LIMIT).then(() => false)]))) {
    return done(false, 'the seek to the first picture did not finish');
  }
  const base = shownPicture();
  r.base = base;
  if (base < 0) return done(false, 'no picture number could be read on the first picture');
  // Reading the base from the file alone would excuse a file whose every
  // picture is shown a fixed number of places late (a wrong edit list). When
  // the number the first picture must carry is known from elsewhere, it is
  // checked.
  if (FIRST >= 0 && base !== FIRST) {
    return done(false, 'the first picture carries number ' + base + ', expected ' + FIRST);
  }
  await mark('first picture carries number ' + base);
  for (let i = 0; i < TARGETS.length; i++) {
    if (finished) return;
    // Aim at the middle of a picture, so that rounding cannot make the
    // neighbouring picture the right answer.
    const frame = Math.min(last, Math.max(0, Math.round(EXPECT * TARGETS[i] * FPS)));
    const want = (frame + 0.5) / FPS;
    await mark('seek ' + (i + 1) + ': to ' + want.toFixed(2) + ' s, picture ' + frame);
    const began = performance.now();
    v.currentTime = want;
    const finishedSeek = await Promise.race([once('seeked').then(() => true), sleep(SEEK_LIMIT).then(() => false)]);
    if (finished) return;
    const ms = Math.round(performance.now() - began);
    const shown = finishedSeek ? shownPicture() : -1;
    const s = {frame: frame, want: +want.toFixed(2), expected: base + frame, shown: shown, ms: ms, finished: finishedSeek, readyState: v.readyState};
    s.ok = finishedSeek && shown === base + frame && ms <= SEEK_CEILING;
    r.seeks.push(s);
    await mark('seeked ' + (i + 1) + ': ' + (finishedSeek ? 'showing picture ' + shown : 'NOT FINISHED after ' + SEEK_LIMIT / 1000 + ' s') +
               ', after ' + ms + ' ms');
    if (!s.ok) {
      let why = 'did not finish in ' + SEEK_LIMIT / 1000 + ' s';
      if (finishedSeek && shown < 0) why = 'no picture number could be read';
      else if (finishedSeek && shown !== base + frame) why = 'showed number ' + shown;
      else if (finishedSeek) why = 'took ' + ms + ' ms, over the ' + SEEK_CEILING + ' ms ceiling';
      return done(false, 'seek ' + (i + 1) + ': asked for picture ' + frame + ' (number ' + (base + frame) + '), ' + why);
    }
  }
  done(true, 'all ' + TARGETS.length + ' seeks showed the right picture within ' + SEEK_CEILING + ' ms');
}
run();
</script>
`

// server serves one file and records what the browser does with it.
type server struct {
	file   string
	size   int64
	expect float64 // the file's length in seconds
	fps    float64 // pictures per second
	first  int     // number the first picture must carry, or -1
	token  string  // makes the video's address unique to this start
	out    io.Writer
	mu     sync.Mutex   // serialises lines written to out
	sent   atomic.Int64 // video bytes written to browsers so far

	// rate caps how fast each response sends video, in bytes per second;
	// 0 means no cap. See defaultRate.
	rate int64
}

func newServer(file string, expect, fps float64, first int, out io.Writer) (*server, error) {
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
	return &server{file: file, size: st.Size(), expect: expect, fps: fps, first: first, token: hex.EncodeToString(b[:]), out: out}, nil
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
	rate   int64 // bytes per second; 0 for no cap
	began  time.Time
}

func (c *countingWriter) WriteHeader(status int) {
	c.status = status
	c.ResponseWriter.WriteHeader(status)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if c.rate <= 0 {
		n, err := c.ResponseWriter.Write(p)
		c.n += int64(n)
		c.total.Add(int64(n))
		return n, err
	}
	// Send in pieces of a twentieth of a second each, waiting whenever the
	// response is ahead of the rate.
	written := 0
	for len(p) > 0 {
		piece := min(int64(len(p)), max(c.rate/20, 1))
		n, err := c.ResponseWriter.Write(p[:piece])
		c.n += int64(n)
		c.total.Add(int64(n))
		written += n
		if err != nil {
			return written, err
		}
		p = p[piece:]
		if ahead := time.Duration(c.n)*time.Second/time.Duration(c.rate) - time.Since(c.began); ahead > 0 {
			time.Sleep(ahead)
		}
	}
	return written, nil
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
			"FRAME_RATE", strconv.FormatFloat(s.fps, 'f', -1, 64),
			"FIRST_NUMBER", strconv.Itoa(s.first),
		).Replace(page)
		_, _ = io.WriteString(w, html)
	})
	mux.HandleFunc(s.videoPath(), func(w http.ResponseWriter, req *http.Request) {
		cw := &countingWriter{ResponseWriter: w, total: &s.sent, status: http.StatusOK, rate: s.rate, began: time.Now()}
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
	const usage = "usage: seekcheck <file.mp4> <seconds> <pictures per second> [number on the first picture]"
	if len(os.Args) != 4 && len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	expect, err := strconv.ParseFloat(os.Args[2], 64)
	if err != nil || expect <= 0 {
		fmt.Fprintln(os.Stderr, usage+"   (seconds is how long the file lasts)")
		os.Exit(2)
	}
	fps, err := strconv.ParseFloat(os.Args[3], 64)
	if err != nil || fps <= 0 {
		fmt.Fprintln(os.Stderr, usage+"   (the frame rate of the test clip)")
		os.Exit(2)
	}
	first := -1
	if len(os.Args) == 5 {
		if first, err = strconv.Atoi(os.Args[4]); err != nil || first < 0 {
			fmt.Fprintln(os.Stderr, usage+"   (the number the file's first picture carries)")
			os.Exit(2)
		}
	}
	file, err := filepath.Abs(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	s, err := newServer(file, expect, fps, first, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	s.rate = defaultRate
	const addr = "127.0.0.1:8711"
	fmt.Printf("serving %s (%d bytes)\n", file, s.size)
	fmt.Println("open http://" + addr + "/ in each browser; the page title ends in PASS or FAIL, and the result is printed here")
	if err = http.ListenAndServe(addr, s.handler()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
