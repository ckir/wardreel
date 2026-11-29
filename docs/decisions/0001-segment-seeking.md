# Decision 0001: browser seeking in segment files

Date: 2026-11-29
Status: Open - owner decision needed

## Question

Spec section 6.7: can current Chrome, Firefox and Safari seek inside wardreel's
segment files as written (fragmented MP4, one fragment per keyframe group, no
index box), when served over HTTP with range requests?

## Answer in short

No. Chrome and Edge can. Firefox cannot: asked to go to 31.2 seconds of a
60-second file, it landed at 0.5 seconds. Safari was not tested.

The same recording rewritten as an ordinary MP4 seeks correctly in all three
browsers tested, so the file layout is the cause, not the video. That holds
whether the ordinary MP4's index is at the start of the file or at the end.

Adding an index to the fragmented file does not help Firefox. It helps Chrome
and Edge, which otherwise make one request per fragment before the first seek.

A segment can be made into an ordinary MP4 without rewriting its video. With an
ordinary index placed near the start of the file and one media box wrapped
around the fragments already written, it seeks in all three browsers tested
just as the control does. The same index appended at the end of the file
instead is a poor substitute: Firefox had to be sent the whole file first.

## Method

The plan's first version of this experiment used a 30-second, 180 KB file and
one seek. That could not have failed: a browser holds a file that small in
full and can seek inside data it already has without any index. The method
below replaced it.

- **Files.** A 60-second recording made by `wardreel record` from the test
  camera playing a 1920x1080, 4:2:0, 10 pictures per second clip at about
  4 Mbit/s with a keyframe every 2 seconds. The file is 29 MB with 30
  fragments, which is the size and shape of a real camera's one-minute segment.
- **Control.** The same recording rewritten with
  `ffmpeg -c copy -movflags +faststart`: identical pictures, no fragments, an
  ordinary index. Only the layout differs.
- **Three further variants**, made by FFmpeg from the same recording. Two test
  whether an index alone is enough: fragmented with a random-access table
  (`mfra`) at the end, and fragmented with a segment index (`sidx`) at the
  start. The third is an ordinary MP4 like the control but with its index at
  the end of the file (`ffmpeg -c copy` without `+faststart`), to see whether
  the index has to come first.
- **Three files made without FFmpeg**, by a throwaway program working from
  the same recording, to test what a recorder written in Go could produce:
  - an ordinary MP4 written by `mediacommon`'s own writer (`pmp4`), which is
    what rewriting a closed segment would give;
  - the recording patched in place with its index at the end: the first index
    and every fragment header renamed to unused (`free`) boxes, and a
    3,290-byte ordinary index appended. No video moves;
  - the layout a recorder reaches if it reserves a slot when it opens the
    file: the first index renamed to `free`, the 3,290-byte ordinary index in
    a 64 KB slot after it, and one media box wrapped around all the original
    fragments, which stay byte for byte as written.

  FFmpeg reads 600 pictures and 60.000 seconds from each of the three, with no
  decode errors.
- **Tool.** `internal/tools/seekcheck` serves one file and a page. The page
  seeks to 31.2, 6.6, 52.2 and 16.2 seconds in that order, allows 20 seconds
  per seek, and requires each to land within 1.5 seconds of the target with a
  picture available. The times come from the file's real length, not from the
  length the browser reports. The server logs every request and how much video
  it had sent when each seek was issued.
- **Browsers.** The installed Chrome, Edge and Firefox, each started with a
  new, empty profile for every run.

The seeks were issued by the page's script. Nobody dragged a seek bar by hand.

"Sent" below is what the server wrote, which includes data a browser may have
thrown away when it abandoned a response. It is an upper bound on what the
browser used.

wardreel commit: ddc9f61

## Results: H.264

Windows 11. Chrome 158.0.8127.88, Edge 158.0.4370.45, Firefox 161.0.

| File | Browser | Result | Requests completed before it reported a length | Sent before the first seek | Seek times (ms) |
|---|---|---|---|---|---|
| Control, ordinary MP4, index at the start | Chrome | Pass | 0 | 0.8 MB (3%) | 2162, 582, 418, 275 |
| Control, ordinary MP4, index at the start | Edge | Pass | 0 | 1.1 MB (4%) | 593, 466, 167, 193 |
| Control, ordinary MP4, index at the start | Firefox | Pass | 0 | 2.9 MB (10%) | 1822, 540, 291, 797 |
| Ordinary MP4, index at the end | Chrome | Pass | 2 | 2.4 MB (8%) | 925, 723, 526, 281 |
| Ordinary MP4, index at the end | Edge | Pass | 2 | 1.5 MB (5%) | 384, 290, 172, 181 |
| Ordinary MP4, index at the end | Firefox | Pass | 2 | 5.0 MB (17%) | 1269, 1178, 577, 526 |
| Ordinary MP4 written by `pmp4` | Chrome | Pass | 0 | 0.8 MB (3%) | 2246, 844, 564, 427 |
| Ordinary MP4 written by `pmp4` | Edge | Pass | 0 | 1.8 MB (6%) | 385, 258, 192, 186 |
| Ordinary MP4 written by `pmp4` | Firefox | Pass | 0 | 7.4 MB (25%) | 1114, 828, 305, 226 |
| Finalised in place, index near the start | Chrome | Pass | 0 | 1.2 MB (4%) | 816, 934, 240, 469 |
| Finalised in place, index near the start | Edge | Pass | 0 | 0.4 MB (1%) | 1727, 348, 257, 194 |
| Finalised in place, index near the start | Firefox | Pass | 0 | 5.5 MB (19%) | 1236, 620, 277, 581 |
| Patched in place, index at the end | Chrome | Pass | 31 | 7.8 MB (27%) | 727, 752, 227, 560 |
| Patched in place, index at the end | Edge | Pass | 32 | 5.8 MB (20%) | 735, 344, 336, 389 |
| Patched in place, index at the end | Firefox | Pass, whole file first | 1 | 29.2 MB (100%) | 842, 440, 311, 378 |
| wardreel, fragmented, no index | Chrome | Pass | 31 | 8.1 MB (28%) | 574, 621, 272, 493 |
| wardreel, fragmented, no index | Edge | Pass | 31 | 7.6 MB (26%) | 381, 354, 151, 1518 |
| wardreel, fragmented, no index | Firefox | **Fail** | 0 | 6.0 MB (21%) | landed at 0.5 s |
| Fragmented + `mfra` at the end | Chrome | Pass | 32 | 9.2 MB (31%) | 799, 641, 267, 261 |
| Fragmented + `mfra` at the end | Edge | Pass | 32 | 6.5 MB (22%) | 701, 330, 393, 269 |
| Fragmented + `mfra` at the end | Firefox | **Fail** | 0 | 5.1 MB (17%) | landed at 12 s |
| Fragmented + `sidx` at the start | Chrome | Pass | 2 | 2.2 MB (7%) | 723, 592, 366, 298 |
| Fragmented + `sidx` at the start | Edge | Pass | 2 | 2.4 MB (8%) | 610, 309, 158, 302 |
| Fragmented + `sidx` at the start | Firefox | **Fail** | 0 | 5.6 MB (19%) | landed at 9.1 s |

A count of 0 means the browser's first request was still in progress when it
reported a length.

What the logs show about each browser:

- **Chrome and Edge** learn a fragmented file's layout by asking for the start
  of every fragment in turn, about one request per fragment, before they report
  the length. With a segment index they need two requests. After that, each
  seek fetches only the data around its target.
- **Firefox** makes one request from the start of a fragmented file and reads
  it in order. It reports the length of what it has read so far (0.5 seconds
  when the page first asked, 19.8 seconds by the time the run ended), and a
  seek beyond that lands at the end of what it has. Neither index changes this.
  With the ordinary MP4 it reports 60 seconds at once and seeks correctly.
- **The file patched in place with its index at the end** has 31 media boxes
  with an unused box between each pair. Chrome and Edge walk them one request
  at a time to reach the index, as they do for fragments. Firefox read the
  whole file before it reported a length, so its seeks prove only that it can
  play the layout once it has all of it.
- **The file finalised in place with its index near the start** is treated by
  all three exactly like the control: the length is known from the first
  request, and each seek fetches only the data around its target.

Firefox updated itself from 151.0.2 to 161.0 during the experiment. An earlier
round, run on 151.0.2 with an earlier version of the page, gave the same
outcome for the two files it covered: the control passed and wardreel's file
did not (Firefox reported its length as 1.6 seconds).

## Results: H.265

| File | Chrome | Edge | Firefox |
|---|---|---|---|
| Control, ordinary MP4 | media error 4 | media error 4 | media error 3 |
| wardreel, fragmented, no index | media error 4 | media error 4 | media error 3 |

None of the three browsers can play H.265 on this machine, from either layout.
That is the limitation spec section 4 already accepts, and it says nothing
about seeking. H.265 seeking is therefore **not determined**.

## Not tested

- **Safari.** No macOS machine was available. Spec section 6.7 names Safari.
- **H.265 seeking**, in any browser, for the reason above.
- **A seek bar dragged by hand.**
- **Segments with a keyframe every second**, which would double the number of
  fragments and so the requests Chrome and Edge make.
- **A slow or remote connection.** Everything ran against a server on the same
  machine.

## Decision

Seeking does not work in Firefox. Spec section 6.7 is not met by the files as
`wardreel record` writes them today. The recorder or the player must change.

What the measurements say about the options:

- **Rewriting a closed segment as an ordinary MP4** passes in every browser
  tested, including when the file is written by `mediacommon`'s own writer and
  not by FFmpeg. The cost is writing every recorded byte a second time when
  the file closes. A file being written would stay fragmented, which is what
  makes it survive a crash.
- **Finalising a closed segment in place, with the index near the start**,
  passes in every browser tested and is handled like the control. No video is
  rewritten: the index for a 60-second segment was 3,290 bytes. It needs a
  slot reserved when the file is opened (64 KB here, which adds 0.2% to a
  29 MB file and proportionally more to a small one), an index that is built
  by the recorder itself, and a careful order of small writes so that a crash
  part-way leaves a file that can still be recovered from its fragments. The
  file measured here was assembled afterwards by a throwaway program; a
  recorder doing this as it closes a file has not been built or tested.
- **Patching in place with the index at the end** passes but is not a good
  choice: Chrome and Edge make one request per box to find the index, and
  Firefox had to be sent the whole file.
- **Adding an index to the fragmented file** does not fix Firefox. On its own
  it is not a solution, though a segment index cuts what Chrome and Edge fetch
  before the first seek from about a quarter of the file to under a tenth.
- **Playing segments through Media Source Extensions**, the other option spec
  section 6.7 names, was not measured here.

This is a design decision for the owner and is not made here. Plan 2 must not
be written until it is settled, because the answer may change the segment
file format.
