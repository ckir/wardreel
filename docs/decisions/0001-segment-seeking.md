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

## Not tested

- **Safari.** No macOS machine was available. Spec section 6.7 names Safari.
- **H.265 seeking**, in any browser, for the reason above.
- **A seek bar dragged by hand.**
- **Segments with a keyframe every second**, which would double the number of
  fragments and so the requests Chrome and Edge make.
- **A slow or remote connection.** Everything ran against a server on the same
  machine.
- **B-frames from a camera, through the recorder.** The B-frame files were
  encoded and fragmented by FFmpeg, not received over RTSP and written by
  wardreel.
- **An index that also describes an audio track.** None of the files has
  audio.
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

This is a design decision for the owner and is not made here. Plan 2 must not
be written until it is settled, because the answer may change the segment
file format.
