# Decision 0002: which camera audio is recorded

Date: 2026-11-29
Status: Accepted

## Question

Spec section 6.2 says audio is recorded when the camera's audio codec can be
stored in fMP4 unmodified, and otherwise dropped and reported. Section 12 asks
which codecs that is.

## Measurement

The audio codec types accepted by `mediacommon` v2.10.0's `fmp4` package are
MPEG-4 Audio (AAC), Opus, LPCM, AC-3, E-AC-3, FLAC and MPEG-1 Audio
(`internal/mp4/codec_info.go`). There is no type for G.711 (PCMA or PCMU).

## Decision

- AAC and Opus are recorded unmodified. These are the two a camera is likely
  to send that fMP4 can hold.
- G.711 is not recorded. It is common on cameras, so many will record video
  only; the camera's status must say "audio not recorded: G.711" so this is
  not a silent loss. Converting G.711 to another form would be re-encoding,
  which the spec rules out for the recording path.
- LPCM, AC-3 and MPEG-1 Audio are storable but rare on cameras. They are not
  implemented until a camera that sends them is reported.

## Consequence for the plans

Plan 1 records video only. Audio recording is added in plan 2, as additions
that do not change what plan 1 built:

- `media`: an audio unit type and audio parameters beside the video ones.
- `ingest`: a second media set up on the same RTSP connection.
- `ringbuf`: each keyframe group also carries the audio that arrived during it.
- `segment`: a second track in the initialisation block and in each fragment.
