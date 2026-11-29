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

- **Finalising a closed segment as an ordinary MP4** is the layout that passed
  in every browser tested. The cost is rewriting each file once when it closes.
  A file being written would stay fragmented, which is what makes it survive a
  crash.
- **An ordinary MP4 with its index at the end** also passed in every browser
  tested. That matters because an index at the end can be appended to a file
  without moving the video already written. Whether a segment finalised in
  place that way (its fragment headers left behind as unused boxes) seeks as
  well as the FFmpeg-made file measured here was not tested.
- **Adding an index to the fragmented file** does not fix Firefox. On its own
  it is not a solution, though a segment index cuts what Chrome and Edge fetch
  before the first seek from about a quarter of the file to under a tenth.
- **Playing segments through Media Source Extensions**, the other option spec
  section 6.7 names, was not measured here.

This is a design decision for the owner and is not made here. Plan 2 must not
be written until it is settled, because the answer may change the segment
file format.
