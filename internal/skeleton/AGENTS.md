# Skeleton

## Purpose
Splits a calendar object into the readable skeleton the server stores in `calendar_objects.data`,
and merges the skeleton with the opened sealed parts for a reader. This is content encryption
spec E1, E2, E4 and E5, with the rules in `docs/CONTENT-ENCRYPTION-FORMAT.md` under "Skeleton
and content".

## Ownership
Owns the readable allowlist, the skeleton split, the merge, and the patch operations and labels.
It does no cryptography: `internal/contentkey` seals and opens the plaintexts.

## Local Contracts
- **Format v2 (`v2*.go`, E2EE spec EE3, EE4(5), (6), EE8) lives beside v1 and never changes it.**
  - `readableV2` is EE3's readable set. Any change updates the spec and the format document in
    the same commit, and `ValidateV2` refuses everything else.
  - `v2bound.go` (`BoundV2`, `OverridesV2`, EE16, council F11) computes the server-side merged-size
    bound over a validated skeleton, server-recorded base override set, and stored part lengths so
    folded overrides count once inside their base.
  - The base container's bytes are pinned by vectors in `v2_test.go`, and whole splits (object,
    skeleton, base container, merge) by `testdata/v2-split.json` (`TestV2SplitVectors`;
    regenerate only with `-update-v2` for a new format). A change to them is a new format.
  - A merge never takes an address, a parameter or an alarm from where EE4(6) and EE3 say it
    doesn't come from. It flags rather than merges silently.
  - Trust entries move only by copying them from the part an item came from, or through a
    holder's edit or `Accept`.
- **The allowlist is what the operator can read.**
  - Adding a property makes it readable on every install.
  - Removing one breaks any worker that reads it. KyCalendar's own `X-KY-*` and
    `X-KYCALENDAR-*` markers are on the list because workers read them.
  - Any change updates spec E1 and the format document in the same commit.
- **The skeleton is the truth for readable properties and for the set of components and
  alarms.** The newest base gives content, and the newest unmarked base gives alarm text.
- **Overrides:**
  - an override the newest base doesn't carry takes its master's content;
  - one the base does carry takes only its own;
  - patches for an override apply after either.
- **Patches:**
  - `set` and `remove` touch only content properties, and `EncodePatch` and `DecodePatch`
    refuse a readable one;
  - a label never carries a value;
  - a patch older than the newest base doesn't apply.
- **Patch components:** a patch names `VEVENT` or `VTODO` only, the components `apply` reaches.
- **Patch names:** a property is an iCalendar name token and never `BEGIN` or `END` (`structural`):
  a boundary line would move readable properties into another component. `check` and `apply`
  both refuse it.
- **Nested components:** every nested child takes its content from the same-named child at the
  same position: alarms from the alarm source, anything else from the newest base.
- **The writer:** objects are written by the package's own writer, not go-ical's encoder, which
  refuses nesting KyCalendar stores. The writer quotes parameters, folds at 75 octets on character
  boundaries, and its output must read back with go-ical.
- **Sizes (`sizes.go`, CE3):** derived, never tallied. `Measure` is a base's `Shape` (its length,
  its own skeleton's digest, and per component its content bytes, `LOCATION` and room-link shares,
  and nested children), `Edits` a patch's effect, and `Derive` the merged size and alarm bytes
  from a skeleton and its parts' records, by `Merge`'s rules. A change to `Merge` changes
  `Derive` in the same commit (`TestDeriveIsTheMergedSize`). A base without a record is bounded
  by its sealed length per component (`Total.Exact` false); a patch without one is
  `ErrUnrecorded`. `Adds` bounds what a worker op adds (exact for `LOCATION`, never low for a
  room link). `WorkerOp` is the set a worker may patch: `set LOCATION` on `VEVENT`/`VTODO`, and
  `conference`.
- **Fast path:** a lone base whose own skeleton equals the stored one is served byte for byte,
  which keeps the "served as the raw bytes received" contract.

## Verification
`go test ./internal/skeleton`. It covers:
- the corpus of real client fixtures (split leaves no content, fast path is byte-exact, the slow
  path keeps every property);
- the merge and patch rules.

The repository's `make ci` runs it too.
