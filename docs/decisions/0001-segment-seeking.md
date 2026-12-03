# Decision 0001: browser seeking in segment files

Date: 2026-11-29
Status: Accepted 2026-11-30 - finalise in place (see "Chosen")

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

If the slot for that index is reserved in front of the first index instead of
behind it, the finished file has the conventional order (`ftyp`, index, unused
box, media) and the first index is never touched. That file also seeks in all
three browsers like the control, with and without B-frames.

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
- **Two more files made without FFmpeg**, to test a variant of the last
  layout in which the slot is reserved in front of the first index:
  - the file as it would look while it is still being written: `ftyp`, a
    122,880-byte unused box (the slot), a 16-byte unused box, the first index,
    then the fragments;
  - the same file finalised: the 3,290-byte ordinary index and a filler box
    written into the slot, and the 16-byte box turned into the header of one
    media box that wraps the first index and every fragment. Finalising
    writes 3,346 bytes. Compared byte for byte, the two files differ in 1,646
    places (much of the slot stays zero), all of them in front of the first
    index. From the first index to the end the files are identical.

  FFmpeg reads 600 pictures and 60.000 seconds from both, with no decode
  errors.
- **B-frames.** wardreel's test camera stamps packets in the order it sends
  them and so cannot serve a clip that has B-frames. This material therefore
  does not come from `wardreel record`. FFmpeg encoded a 60-second, 1920x1080
  clip at 10 pictures per second with two B-frames between reference pictures
  and wrote it fragmented, one fragment per keyframe group (27.8 MB, 30
  fragments). Two files were made from that one: a control
  (`ffmpeg -c copy -movflags +faststart`), and the finalised layout just
  described, whose 6,490-byte index carries a display-offset table (`ctts`,
  version 0) and an edit list (`elst`), as FFmpeg's own index does. FFmpeg
  reads the same 600 display times from the control and from the finalised
  file.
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

wardreel commit: 055552a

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
did not (Firefox reported its length as 1.6 seconds). Nothing stopped the
browser from updating itself; whoever repeats this should fix the browser
versions first.

## Results: H.264, slot reserved in front of the first index

The same recording, browsers and tool as above.

| File | Browser | Result | Requests completed before it reported a length | Sent before the first seek | Seek times (ms) |
|---|---|---|---|---|---|
| Finalised in place, index first | Chrome | Pass | 0 | 0.9 MB (3%) | 1983, 706, 478, 284 |
| Finalised in place, index first | Edge | Pass | 0 | 1.6 MB (6%) | 378, 437, 262, 333 |
| Finalised in place, index first | Firefox | Pass | 0 | 5.9 MB (20%) | 1346, 808, 307, 331 |
| Still open, slot in front of the first index | Chrome | Pass | 31 | 11.3 MB (39%) | 613, 705, 288, 599 |
| Still open, slot in front of the first index | Edge | Pass | 31 | 7.8 MB (26%) | 719, 423, 228, 187 |
| Still open, slot in front of the first index | Firefox | **Fail** | 0 | 6.0 MB (20%) | landed at 12 s |

The finalised file's top-level boxes are `ftyp`, `moov`, `free`, `mdat`, the
same order as the control's, and all three browsers treat it like the control.
The open file behaves as wardreel's fragmented files do today: the unused
boxes in front of the first index change nothing, for better or for worse.

## Results: H.264 with B-frames

| File | Browser | Result | Requests completed before it reported a length | Sent before the first seek | Seek times (ms) |
|---|---|---|---|---|---|
| Control, ordinary MP4 | Chrome | Pass | 0 | 2.2 MB (8%) | 1824, 585, 465, 331 |
| Control, ordinary MP4 | Edge | Pass | 0 | 1.5 MB (6%) | 410, 462, 257, 266 |
| Control, ordinary MP4 | Firefox | Pass | 0 | 7.4 MB (27%) | 1347, 1048, 417, 471 |
| Finalised in place, index first | Chrome | Pass | 0 | 0.7 MB (3%) | 2031, 714, 744, 521 |
| Finalised in place, index first | Edge | Pass | 0 | 1.3 MB (5%) | 438, 405, 251, 288 |
| Finalised in place, index first | Firefox | Pass | 0 | 4.7 MB (17%) | 1852, 869, 507, 794 |
| The same with an empty keyframe table | Chrome | Called a pass; not usable | 0 | 1.1 MB (4%) | 8125, 1620, 11657, 3935 |
| The same with an empty keyframe table | Edge | Called a pass; not usable | 0 | 2.1 MB (8%) | 7959, 1468, 11025, 3794 |
| The same with an empty keyframe table | Firefox | **False pass** | 0 | 2.1 MB (8%) | 16, 16, 7, 9 |

### A fault the tool did not catch

The last three rows are a mistake that is recorded because of what it showed.

The first B-frame file the throwaway program produced had an empty keyframe
table. The program took each picture's keyframe flag from `mediacommon`'s
fragment reader. That reader takes the flag from the picture's own entry or,
when there is none, from the fragment's default (`fmp4/parts.go`, lines 161
to 167 at v2.10.0). FFmpeg marks a fragment's keyframe a third way, with a
flag for the first picture of the run, which the reader does not look at, so
every picture came back as not a keyframe. Fragments written by wardreel
carry the flag on every picture and are read correctly: 30 keyframes of 30.

`seekcheck` called that file a pass in all three browsers. It was not one:

- Chrome and Edge decoded from the start of the file on every seek, at about
  a quarter of a second per second of video: 8.1 seconds to reach 31.2
  seconds, 11.7 seconds to reach 52.2 seconds.
- Firefox reported each seek done within 16 ms, with a picture ready, when
  8% of the file had been sent. It cannot have had the picture it claimed.

A pass from this tool therefore means that the browser reported the seek done
at the right time. It does not prove that the right picture was shown, and it
allows a seek to take up to 20 seconds.

Every pass in this record was checked again against the server's byte counts
for that reason. The shortest seek in any of them took 151 ms, and when the
first seek was reported done the server had sent between 10% and 100% of the
file (67% or more to Firefox, which in these runs fetched from shortly before
the target to the end of the file). None of them looks like the faulty file.
The program now reads keyframes from the pictures themselves and refuses to
write an empty table. The corrected file is the one in the table.

The keyframe table of every hand-built file in this record was then read from
the file itself: 30 entries in each, and FFmpeg's own seek to 31.2 seconds
lands on the keyframe at 30 seconds in each. FFmpeg's packet listing is no
use for this check. It reported 30 keyframes for the faulty file too, because
it finds them by reading the pictures.

Two things follow for wardreel:

- The recorder must build its keyframe table from its own record of what it
  wrote. Repair after a crash has only the fragments on disc to go on, so it
  needs a test that a repaired file has the same keyframe table as one closed
  normally.
- `seekcheck` must check the picture that is actually presented, and how long
  a seek takes, before it is used to accept files written by the recorder.

## Results: H.265

| File | Chrome | Edge | Firefox |
|---|---|---|---|
| Control, ordinary MP4 | media error 4 | media error 4 | media error 3 |
| wardreel, fragmented, no index | media error 4 | media error 4 | media error 3 |

None of the three browsers can play H.265 on this machine, from either layout.
That is the limitation spec section 4 already accepts, and it says nothing
about seeking. H.265 seeking is therefore **not determined**.

## Results: files the recorder finalised (plan 2a)

Measured on 2026-12-02 on Windows 11 after Tasks 1 to 9 of plan 2a (commit
`e1ad534`). Browsers: Chrome 158.0.8127.91, Edge 158.0.4370.45, Firefox 161.0.
Each run used `seekcheck` capped at 2 MB/s with a 5,000 ms seek ceiling and
picture-number verification on all 4 seeks (frames 312, 66, 522, 162 at 10 fps),
each browser started in a fresh throwaway profile.

The recorder recorded two 200-second runs from `testcam` at 1920x1080, 10 fps,
4 Mbit/s, keyframe every second, 60-second segments: `cam200.mp4` (no B-frames)
producing `rec1`–`rec3` (600 frames each) plus a 196-frame final segment, and
`cam200b.mp4` (2 B-frames) producing `recb1` (609 frames, 60.9 s) and
`recb2`–`recb3` (600 frames each) plus a 188-frame final segment. Every segment
closed cleanly (`state=closed`, `start=0.000000`).

First picture numbers (decode order, edit list ignored): `coded60-control`,
`coded60-elst2`, `coded60-emptystss`: `0`; `rec1`: `10`; `rec2`: `610`;
`rec3`: `1210`; `recb1`: `10`; `recb2`: `620`; `recb3`: `1220`.

| File | First | Browser | Result | Longest seek (ms) | `why` |
|---|---|---|---|---|---|
| `coded60-control` (control) | 0 | Chrome | Pass | 534 | all 4 seeks showed the right picture within 5000 ms |
| `coded60-control` (control) | 0 | Edge | Pass | 364 | all 4 seeks showed the right picture within 5000 ms |
| `coded60-control` (control) | 0 | Firefox | Pass | 575 | all 4 seeks showed the right picture within 5000 ms |
| `coded60-elst2` (neg. control) | 0 | Chrome | Fail | — | the first picture carries number 2, expected 0 |
| `coded60-elst2` (neg. control) | 0 | Edge | Fail | — | the first picture carries number 2, expected 0 |
| `coded60-elst2` (neg. control) | 0 | Firefox | Fail | — | the first picture carries number 2, expected 0 |
| `coded60-emptystss` (neg. control) | 0 | Chrome | Fail | 7004 | seek 1: asked for picture 312 (number 312), took 7004 ms, over the 5000 ms ceiling |
| `coded60-emptystss` (neg. control) | 0 | Edge | Fail | 8236 | seek 1: asked for picture 312 (number 312), took 8236 ms, over the 5000 ms ceiling |
| `coded60-emptystss` (neg. control) | 0 | Firefox | Fail | — | no picture number could be read on the first picture |
| `rec1` (no B-frames) | 10 | Chrome | Pass | 346 | all 4 seeks showed the right picture within 5000 ms |
| `rec1` (no B-frames) | 10 | Edge | Pass | 305 | all 4 seeks showed the right picture within 5000 ms |
| `rec1` (no B-frames) | 10 | Firefox | Pass | 617 | all 4 seeks showed the right picture within 5000 ms |
| `rec2` (no B-frames) | 610 | Chrome | Pass | 393 | all 4 seeks showed the right picture within 5000 ms |
| `rec2` (no B-frames) | 610 | Edge | Pass | 319 | all 4 seeks showed the right picture within 5000 ms |
| `rec2` (no B-frames) | 610 | Firefox | Pass | 730 | all 4 seeks showed the right picture within 5000 ms |
| `rec3` (no B-frames) | 1210 | Chrome | Pass | 322 | all 4 seeks showed the right picture within 5000 ms |
| `rec3` (no B-frames) | 1210 | Edge | Pass | 349 | all 4 seeks showed the right picture within 5000 ms |
| `rec3` (no B-frames) | 1210 | Firefox | Pass | 776 | all 4 seeks showed the right picture within 5000 ms |
| `recb1` (B-frames, first segment) | 10 | Chrome | Pass | 427 | all 4 seeks showed the right picture within 5000 ms |
| `recb1` (B-frames, first segment) | 10 | Edge | Pass | 363 | all 4 seeks showed the right picture within 5000 ms |
| `recb1` (B-frames, first segment) | 10 | Firefox | Pass | 847 | all 4 seeks showed the right picture within 5000 ms |
| `recb2` (B-frames) | 620 | Chrome | Pass | 334 | all 4 seeks showed the right picture within 5000 ms |
| `recb2` (B-frames) | 620 | Edge | Pass | 397 | all 4 seeks showed the right picture within 5000 ms |
| `recb2` (B-frames) | 620 | Firefox | Pass | 737 | all 4 seeks showed the right picture within 5000 ms |
| `recb3` (B-frames) | 1220 | Chrome | Pass | 394 | all 4 seeks showed the right picture within 5000 ms |
| `recb3` (B-frames) | 1220 | Edge | Pass | 336 | all 4 seeks showed the right picture within 5000 ms |
| `recb3` (B-frames) | 1220 | Firefox | Pass | 779 | all 4 seeks showed the right picture within 5000 ms |

Both negative controls (`coded60-elst2` and `coded60-emptystss`) failed in all
three browsers as required, and all six recorder-finalised segments (`rec1`–`rec3`
and `recb1`–`recb3`) passed in Chrome, Edge and Firefox (longest seek 847 ms).

On `recb1` (the first segment of the B-frame camera session), all three browsers
passed the 4 seeks in this run; `ffprobe` still shows the squeezed decode-time
lead from `gortsplib` at the start of the session (`pts=0, dts=-90`, then sample
durations `90, 8955, 8985, 8970` at the first reorder, 609 frames / 60.9 s),
which caused a one-picture mis-seek at a group boundary in Chrome and Edge in
earlier prototype runs when the first picture started with `dts == pts`. Giving
the first pictures of a B-frame session a normal decode-time lead remains
carried to plan 2b.

H.265 seeking and Safari remain untested.

## Results: Plan 2b fixes — B-frame session start, AAC audio, and real-camera calibration

Measured on 2026-12-03 on Windows 11 after commits `bf4759b` (dropping the
squeezed session-start B-frame lead) and `7d7bb80` (AAC audio track muxing).
Browsers: Chrome 158.0.8127.91, Edge 158.0.4370.45, Firefox 161.0. Each run
used `seekcheck` capped at 2 MB/s with a 5,000 ms seek ceiling and
picture-number verification on all 4 seeks.

`ffprobe` on the regenerated 1080p, 10 fps, ~4 Mbps segments:

- `recb1` (2 B-frames, 610 frames, `30,777,636 B`, `state=closed`,
  `start=0.000000`, `first=10`): first packets `pts,dts,duration` are
  `0,-8998,8999`, `9000,1,8999`, `18000,9000,9000` — the 90-tick squeezed
  decode-time lead is gone, and top-level boxes are `ftyp=32 B`,
  `moov=4,429 B` (3.60% of `122,880 B` slot), `free=118,451 B`.
- `recb2` (2 B-frames, `first=620`, 600 frames, `30,142,194 B`,
  `moov=4,333 B`, 3.53% of `122,880 B` slot).
- `recaac1` (no B-frames + 48 kHz stereo AAC, `first=0`, 600 frames,
  `30,499,473 B`, `ftyp=32 B`, `moov=15,708 B`, 12.78% of `122,880 B` slot).

All 9 runs passed on attempt 1:

| File | First | Browser | Result | Longest seek (ms) | Bytes sent | `why` |
|---|---|---|---|---|---|---|
| `recb1` (B-frames, first segment) | 10 | Chrome | Pass | 478 | `5,406,720 / 30,777,636 B` | all 4 seeks showed the right picture within 5000 ms |
| `recb1` (B-frames, first segment) | 10 | Edge | Pass | 383 | `4,755,220 / 30,777,636 B` | all 4 seeks showed the right picture within 5000 ms |
| `recb1` (B-frames, first segment) | 10 | Firefox | Pass | 764 | `16,646,144 / 30,777,636 B` | all 4 seeks showed the right picture within 5000 ms |
| `recb2` (B-frames) | 620 | Chrome | Pass | 368 | `6,258,688 / 30,142,194 B` | all 4 seeks showed the right picture within 5000 ms |
| `recb2` (B-frames) | 620 | Edge | Pass | 507 | `7,340,032 / 30,142,194 B` | all 4 seeks showed the right picture within 5000 ms |
| `recb2` (B-frames) | 620 | Firefox | Pass | 1412 | `17,989,632 / 30,142,194 B` | all 4 seeks showed the right picture within 5000 ms |
| `recaac1` (H.264 + AAC) | 0 | Chrome | Pass | 403 | `6,488,064 / 30,499,473 B` | all 4 seeks showed the right picture within 5000 ms |
| `recaac1` (H.264 + AAC) | 0 | Edge | Pass | 548 | `7,176,192 / 30,499,473 B` | all 4 seeks showed the right picture within 5000 ms |
| `recaac1` (H.264 + AAC) | 0 | Firefox | Pass | 930 | `17,785,489 / 30,499,473 B` | all 4 seeks showed the right picture within 5000 ms |

### Real-camera calibration

A 135 s TCP capture of a real 720p H.264 IP camera at ~3.34 fps (~165 kbps,
30-frame / ~9.0 s GOPs, 0 B-frames; G.711 audio skipped and reported as
`"audio not recorded: G.711"`) was recorded with 60 s target segments:

- Two full segments (`1m2.901s`, `1,280,741 B`, 210 samples; `1m2.894s`,
  `1,316,960 B`, 210 samples) and a `3.284 s` final segment all closed cleanly
  (`state=closed`, finalised in place). Each full segment's `moov` measured
  `3,200 B` (`2.60%` of the `122,880 B` `DefaultSlot`), projecting `30,527 B`
  for a 10-minute segment at `50.9 B/s`.
- Intra-GOP `(ΔDTS - ΔArrival)` over `n=416` steps spanned `[-356.9 ms,
  +239.0 ms]` (abs p50 `28.5 ms`, p95 `133.4 ms`, p99 `217.6 ms`, p99.9
  `354.1 ms`, max `356.9 ms`; max intra-GOP cumulative drift `491.3 ms`;
  segment GOP-start drift `[-116.2 ms, +278.5 ms]`), establishing
  `MaxStepDrift = 2 s` in `internal/segment/writer.go`.

## Not tested

- **Safari.** No macOS machine was available. Spec section 6.7 names Safari.
- **H.265 seeking**, in any browser, for the reason above.
- **A seek bar dragged by hand.**
- **Segments with a keyframe every second**, which would double the number of
  fragments and so the requests Chrome and Edge make.
- **A slow or remote connection.** Everything ran against a server on the same
  machine.
- **B-frames from a real hardware camera.** `recb1`–`recb3` were received
  over RTSP from `testcam` and written by `wardreel`, leaving only B-frames
  from a real hardware camera untested.
- **Audio tracks other than AAC.** A two-track H.264 + AAC index (`recaac1`)
  now passes Chrome, Edge, and Firefox; Opus (and Safari or H.265) remain
  untested in `seekcheck`.
- **A file larger than 4 GiB**, which needs the wider form of the offset
  table.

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

  Reserving the slot in front of the first index is a variant of the same
  idea. The finished file then has its boxes in the conventional order, the
  first index is never modified, and the last write that turns the file into
  an ordinary MP4 is about 40 bytes at the very start of the file. It measured
  the same as the control, with and without B-frames. The slot was 122,880
  bytes here (0.4% of a 29 MB file).
- **Patching in place with the index at the end** passes but is not a good
  choice: Chrome and Edge make one request per box to find the index, and
  Firefox had to be sent the whole file.
- **Adding an index to the fragmented file** does not fix Firefox. On its own
  it is not a solution, though a segment index cuts what Chrome and Edge fetch
  before the first seek from about a quarter of the file to under a tenth.
- **Playing segments through Media Source Extensions**, the other option spec
  section 6.7 names, was not measured here.

### Chosen (2026-11-30)

The owner chose finalising in place, with the slot reserved in front of the
first index. The wording below was agreed with a second reviewer over two
rounds. Spec section 6 has not been amended yet; until it is, this section is
the reference, and plan 2 is written only after that amendment is approved.

Spec section 6.8 was written from this section on 2026-11-30, reviewed, and is
now the reference. It differs from the text below in two ways the owner
accepted that day. The rewrite of point 5 does not use `pmp4`, which cannot
write a file of 4 GiB or more: it produces the same layout as a file finalised
in place. And a file never becomes `damaged` for failing to finalise, only for
what it contains. The spec also tightens the recovery rules of point 6. The
owner was asked again about the search for the `mdat` header when the slot's
header is torn, and kept it.

Let `F` be the size of `ftyp`, `S` the size of the slot box and `M` the size
of the final `moov`.

1. **While a segment is open** the file is
   `ftyp | free (S, the slot) | free (16 bytes) | moov with mvex | (moof mdat)*`,
   one fragment per keyframe group. The slot's payload is written as real zero
   bytes when the file is created. `S` is the larger of 64 KiB and 2 KiB for
   each second of the longest segment allowed, rounded up to 4 KiB, plus 0 to
   12 bytes so that `F + S` is a multiple of 16. This is a starting value that
   has not been measured against real cameras, and it can be changed in
   configuration.
2. **The final index** is built when the segment closes, from the recorder's
   own record of what it wrote. One chunk per track per fragment. `stco`, or
   `co64` if any offset is above 0xFFFFFFFF. `stss` from the recorder's own
   keyframe flags, never empty for a video track. `ctts` version 0 with
   offsets that are not negative (shifted if any were), and an `elst` whenever
   the first picture displayed is not at media time 0.
3. **Finalising is three writes, each followed by a sync.** It requires
   `M == S` or `M <= S - 8`.
   (a) At `F + 8`: `moov[8:M]`, then, if `M < S`, the 8-byte header
   `[S - M, 'free']`. The slot's own header is untouched, so the file is still
   the open layout.
   (b) At `F + S`: `[1, 'mdat', uint64(EOF - (F + S))]` over the 16-byte box.
   (c) At 0, as one write of `F + 8` bytes: an `ftyp` of the same length that
   lists only ordinary MP4 brands, then `[M, 'moov']`.
4. **A file finalised in place** is
   `ftyp | moov (M) | free (S - M, absent when M == S) | mdat (64-bit size)`.
   Its `mdat` holds, byte for byte as written, the first `moov` and every
   `moof` and `mdat`. Every segment whose database state is `closed` is an
   ordinary MP4, with a `moov` that has no `mvex` near the start and no `moof`
   at the top level: either this layout or the rewrite of point 5.
5. **When the index does not fit**, the segment is rewritten as an ordinary
   MP4 through `pmp4`: a temporary file in the same folder, written and
   synced; the original closed before the rename; the folder synced where the
   system allows it; the temporary file deleted on any error. **When
   finalising or rewriting cannot complete** (no space, I/O error) the file is
   kept as it is, in the open layout or as it stands after write (b), and
   recorded as `unfinalised`, a state of its own and not `damaged`. It is not
   served while it is being finalised or renamed. Finalising is tried again at
   start-up, on `reindex`, and after retention has freed space. A file that
   proves to be corrupt, or that keeps failing for a reason other than space,
   becomes `damaged`.
6. **Recovery and `reindex`** first delete temporary files left by point 5,
   then classify each file:
   - an `ftyp` with ordinary brands, a `moov` with no `mvex`, no unused box
     inside it, a keyframe table that is not empty and offsets that fall
     inside the `mdat`, an optional `free`, and an `mdat` reaching the end of
     the file: finished, `closed`;
   - nothing, or a cut-off beginning of the open layout with no complete first
     `moov` and no `mdat`: left by a crash while the file was being created,
     and deleted;
   - `ftyp, free, free (16), moov with mvex, ...`: the open layout. Anything
     after the last complete fragment is cut off. With no complete fragment
     the file is deleted. Otherwise the index is rebuilt and the file
     finalised;
   - `ftyp, free, mdat (size field 1) reaching the end of the file`:
     finalising was interrupted between (b) and (c). The first `moov` is at
     `F + S + 16`. It must have an `mvex`, and complete fragments must follow
     it up to exactly the end of the file; then the index is rebuilt and the
     file finalised. The same applies when write (b) or (c) was itself torn
     and those contents can still be found: at `F + S + 16`, or, if the slot's
     header is unreadable, after the 16 bytes `[1, 'mdat', EOF - offset]`
     found by looking at offsets that are multiples of 16. If the contents are
     not as expected the file is `damaged` and is not modified;
   - anything else: `damaged`. Kept, never deleted by recovery.

   Rebuilding an index reads the keyframe flags from the fragments with the
   recorder's own reader, checks them against the pictures themselves, and
   never relies on `mediacommon`'s fragment reader alone (see "A fault the
   tool did not catch"). Bytes found in the slot are never trusted.
7. **Not claimed.** Everything under "Not tested", and also: the recorder
   itself doing any of this (every file measured was assembled afterwards by a
   throwaway program); what is left after a crash at each write; shifting of
   negative display offsets (the B-frame file had offsets of 1024 to 4096, all
   positive, so that path never ran; wardreel's own ingest derives decode
   times that are never later than display times); the rewrite of point 5 with
   B-frames; the open layout with B-frames in a browser; whether the picture
   shown after a seek is the right one (see above); Firefox range seeking
   beyond the first two seeks (in these runs its third and fourth seeks
   transferred nothing new); whether a small write is all-or-nothing, and what
   a full disc does to an overwrite, on network or copy-on-write file systems.

Three things were measured on 2026-11-30 while this was agreed:

- `pmp4` writes `ftyp, moov, mdat` with no unused box, so the first rule of
  point 6 must not require one.
- On Windows with Go 1.27.4, renaming onto a file that a reader holds open
  fails with "Access is denied", and succeeds once the reader has closed it.
  Point 5's "not served while it is being renamed" is therefore needed there,
  not only prudent.
- The throwaway program's list of brands for write (c) includes `iso5` and
  `iso6`, which belong to fragmented files. They were never written, because
  the `ftyp` here has room for four brands and those are sixth and seventh in
  the list. The recorder must list ordinary brands only.

Proposed and not adopted, kept for plan 2 to consider: a slot size that
follows each camera's largest index so far; running retention before a
rewrite when space is short; keeping the final index beside the file and
splicing it in when serving, for a disc too full to rewrite.
