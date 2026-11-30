# Test audit ledger

One row per audit of the tests of a finished plan, newest at the bottom. A
row is a record, not a proof. Inside a cell, write `\|` for a vertical bar.

| Date | Commit range | Rounds | Verdict | Evidence |
|---|---|---|---|---|
| 2026-11-30 | `5a44467..eeddeb4` | 1 | GAPS FOUND: 12 claimed, 12 confirmed by running each mutation; 7 closed, 5 deferred to plan 2 by the owner | Fold commit `eeddeb4` (10 tests added; each fails under its mutation). Deferred gaps are listed in the plan under "Later plans", plan 2. Brief and reply: `.clavity/seams/wardreel-p1-test-audit-r1.md`, `.clavity/scratch/p1-test-audit/r1.md` (local, not committed). |

## Notes on the row of 2026-11-30

- The code review that preceded this audit ended clean and was confirmed by
  the owner (see `agy-capstone-ledger.md`). No shipped code changed in this
  audit, only tests, so that review still covers the code.
- Deferred, each needing the test camera (`rtsptest`) or the recorder to be
  extended first: a stream with no H.264 or H.265 video; a decode-time error
  in mid-stream with its count of discarded pictures; a keyframe before the
  parameter sets are complete; a session over UDP; a write that fails inside
  `record.Run`.
- Discarded as below the floor: the tools `testcam` and `seekcheck` (marked
  as not part of the product); `segment.Writer` without a close callback and
  a second subscriber on the buffer (`cmd/wardreel/main.go` always sets the
  callback and `record.Run` subscribes once).
- Not pinned on purpose, because the behaviour is due to change in plan 2:
  `record.Run` returning nil when the last group cannot be written at
  shutdown, and a camera clock jump shorter than a minute inside a group.
- One reviewer looked once. This raises the floor; it does not show that no
  gap remains.
