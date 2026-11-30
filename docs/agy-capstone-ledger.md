# Capstone review ledger

One row per final review of a finished plan. A row is written after the owner
confirms the review as green and before the plan is declared complete.

| Date | Plan | Commit range | Rounds | Verdict | Evidence |
|---|---|---|---|---|---|
| 2026-11-30 | Plan 1 (media proof) | `5a44467..6116cb74eca0a2d98dcec63616356f53b5f51b23` | 4 (11, 9, 9 and 0 findings) | ALIGNED; green confirmed by the owner | Fold commits `7bfd31d`, `6a34a68`, `6116cb7`. Round briefs and replies: `.clavity/seams/wardreel-p1-capstone-r1..r4.md`, `.clavity/scratch/p1-capstone/r1..r4.md` (local, not committed). CI green on `6116cb7`. |

## Notes on the row of 2026-11-30

- Every finding was measured before it was fixed or rejected. Each added test
  was run against the code with its fix removed and failed.
- Deferred to plan 2 by the owner (listed in the plan under "Later plans"):
  - `record.Run` returns nil when the last group cannot be written as the
    recorder stops, or when a close fails in a session that is followed by an
    empty one.
  - A jump of the camera's clock shorter than a minute inside a keyframe group
    is written as one long picture.
- Discarded as unreachable in the shipped program: a group that follows one
  whose next keyframe was unknown can start a new file. `record` flushes only
  just before the rotate that closes the file, so only direct use of
  `WriteGOP` reaches it.
- Not covered by round 4: the test files (left to the test audit that
  follows). `ingest`, `ringbuf`, the test helpers and the two tools were read
  in full in round 1 only; round 4 read `ingest` and `ringbuf` again for
  leaks.
