// Command seekcheck serves one recorded segment and a page that reports
// whether the browser can seek inside it. It answers an open question of the
// design and is not part of the product. The file must be at least 20 seconds
// long; the experiment uses a 30-second one.
//
//	go run ./internal/tools/seekcheck <file.mp4>
package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
)

const page = `<!doctype html>
<meta charset="utf-8">
<title>seekcheck: running</title>
<video id="v" src="/segment.mp4" muted playsinline controls width="640"></video>
<pre id="out">running...</pre>
<script>
const v = document.getElementById('v'), out = document.getElementById('out');
const MIN_REACH = 20; // seconds; the file under test is 30 seconds long
const r = {userAgent: navigator.userAgent};
function done(pass, why) {
  r.pass = pass; r.why = why;
  out.textContent = JSON.stringify(r, null, 2);
  document.title = 'seekcheck: ' + (pass ? 'PASS' : 'FAIL');
}
const timer = setTimeout(() => done(false, 'timed out after 15 s'), 15000);
v.addEventListener('error', () => { clearTimeout(timer); done(false, 'media error ' + (v.error && v.error.code)); });
v.addEventListener('loadedmetadata', () => {
  r.duration = v.duration;
  r.seekableEnd = v.seekable.length ? v.seekable.end(v.seekable.length - 1) : 0;
  // How much of the file the browser believes it can reach. A browser that
  // sees only the first fragment reports about one second here, and a seek
  // to the middle of that would prove nothing.
  r.reach = Math.max(Number.isFinite(v.duration) ? v.duration : 0, r.seekableEnd);
  if (r.reach < MIN_REACH) {
    clearTimeout(timer);
    done(false, 'the browser can reach only ' + r.reach.toFixed(1) + ' s of a file that should be at least ' + MIN_REACH + ' s');
    return;
  }
  r.target = r.reach / 2;
  v.currentTime = r.target;
});
v.addEventListener('seeked', () => {
  clearTimeout(timer);
  r.currentTime = v.currentTime;
  const ok = Math.abs(v.currentTime - r.target) < 1.5;
  done(ok, ok ? 'seeked to the middle of the file' : 'seek landed in the wrong place');
});
</script>
`

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: seekcheck <file.mp4>")
		os.Exit(2)
	}
	file, err := filepath.Abs(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if _, err = os.Stat(file); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	})
	mux.HandleFunc("/segment.mp4", func(w http.ResponseWriter, req *http.Request) {
		http.ServeFile(w, req, file) // ServeFile handles range requests
	})
	const addr = "127.0.0.1:8711"
	fmt.Println("open http://" + addr + "/ in each browser; the page title ends in PASS or FAIL")
	if err = http.ListenAndServe(addr, mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
