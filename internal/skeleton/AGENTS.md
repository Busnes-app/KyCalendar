# Skeleton

## Purpose
Splits a calendar object into its format v2 readable skeleton (`calendar_objects.data`) and sealed
base container (`KYB2`), validates skeletons against EE3's allowlist (`ValidateV2`), merges
skeletons with opened sealed parts (`MergeV2`, `FoldV2`), and computes the EE16 server-side
merged-size bound (`BoundV2`, `OverridesV2`). Design:
`docs/superpowers/specs/2026-11-29-calendar-client-e2ee-design.md` (EE3, EE4(5), (6), EE8, EE16);
format: `docs/CONTENT-ENCRYPTION-FORMAT.md`. Legacy format v1 (`skeleton.go`, `merge.go`,
`sizes.go`) was removed in Option 2 Cleanup-1 (7 Dec 2026).

## Ownership
Owns the format v2 readable allowlist (`readableV2`), `ValidateV2`, `SplitV2`, the `KYB2` base
container (`EncodeBase`/`DecodeBase`), parameter sidecars, trust maps, `MergeV2`/`FoldV2`,
v2 patch encoding (`EncodePatchV2`/`DecodePatchV2`/`Label`), the client time check (`SameTimesV2`: a skeleton's time properties and zones against a base), scheduling state/auth
(`v2sched.go`, `v2auth.go`), what the organizer's copy remembers about each guest (`v2guests.go`:
versions sent, the answer that counts and the last one that doesn't), `BoundV2`/`OverridesV2` (`v2bound.go`), and the iCalendar writer.
It does no cryptography: `internal/contentkey` seals and opens the plaintexts. Both packages build
and pass tests as WebAssembly (`GOOS=js GOARCH=wasm`, EE5).

## Local Contracts
- `readableV2` is EE3's readable set. Any change updates the spec and the format document in the
  same commit, and `ValidateV2` refuses everything else.
- `v2bound.go` (`ParseAndValidateV2`, `BoundV2`, `BoundV2Parsed`, `OverridesV2`, EE16, council F11) parses and validates a skeleton once and computes the server-side merged-size bound over the validated skeleton, server-recorded base override set, and stored part lengths so folded overrides count once inside their base.
- The base container's bytes are pinned by vectors in `v2_test.go`, and whole splits (object,
  skeleton, base container, merge) by `testdata/v2-split.json` (`TestV2SplitVectors`; regenerate
  only with `-update-v2` for a new format). A change to them is a new format.
- A merge never takes an address, a parameter or an alarm from where EE4(6) and EE3 say it
  doesn't come from. It flags rather than merges silently.
- `Guests` is the base header's fourth field, there only when an event has guests: every other base keeps
  its bytes. An older client refuses such a base (`TestGuestsInABase`). A guest who isn't a colleague has
  two more fields, how they are told (`Told…`) and the version that invited them (`Unmoved`); a colleague has
  them only when `Invited` isn't 0, and 0 means "not known" there: `AnsweredOn` then also compares with the last change of the series. An answer's or a message's `Key` and a message's
  `Marked` are written only where they say something, so every other state keeps its bytes (`TestGuestsEncoding`,
  `TestV2MarkedEncoding`), and so is a date's `Answered` in the scheduling state (`DateAnswer`, `TestV2AnsweredEncoding`:
  how a guest's copy knows its own answer to that date). An older client refuses a state with them. An instance named by a RECURRENCE-ID holds when that date moved and
  who answered it, never a version sent: those are the series' (`AnsweredOn`, `DateMoved`, `DateGone`).
- Trust entries move only by copying them from the part an item came from, or through a holder's
  edit or `Accept`.
- **Patches (`EncodePatchV2`/`DecodePatchV2`):**
  - `set` and `remove` touch only content properties (outside `readableV2`) on `VEVENT` or
    `VTODO`, and never structural `BEGIN`/`END` lines;
  - a label never carries a value;
  - a patch older than the newest base doesn't apply.
- **The writer:** objects are written by the package's own writer, not go-ical's encoder, which
  refuses nesting KyCalendar stores. The writer quotes parameters, folds at 75 octets on character
  boundaries, refuses line-breaking parameters, and its output must read back with go-ical.
- Server builds never link or call `DecodeBase`, `MergeV2`, or `FoldV2`
  (`TestServerBuildOpensNoSlot`, `TestHostedBuildOpensNoSlot`, `TestServerPackagesCallNoSlotOpener`).

## Verification
`go test ./internal/skeleton` and `GOOS=js GOARCH=wasm go test -exec="$(go env GOROOT)/lib/wasm/go_js_wasm_exec" ./internal/skeleton`, plus the repository's `make ci`.
