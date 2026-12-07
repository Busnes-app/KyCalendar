# Content keys

## Purpose
Content encryption at rest's keys and sealed byte formats, version 1
(`docs/CONTENT-ENCRYPTION-FORMAT.md`; design `docs/superpowers/specs/2026-11-22-content-encryption-design.md`),
and client-side E2EE's format version 2 as its P1 lands (design
`docs/superpowers/specs/2026-11-29-calendar-client-e2ee-design.md`).

## Ownership
Owns account and calendar keys, holder seed wraps, unlock slots and their KEKs, recovery codes,
worker keys, part sealing and the part list encoding. It has no store, HTTP or iCalendar code:
the skeleton split and merge are `internal/skeleton`, the tables are migration 38, and nothing
calls either until build step CE2.

## Local Contracts
- **Version 2 (`v2*.go`)** is signed records and chain checks, pure functions over served
  records with no store or network: `v2bind.go` (encoding), `v2records.go` (EE20 record types,
  action-field table, signatures), `v2graph.go` (Chain core parents, forks, dominator, ending
  graph), `v2chains.go` (bundle and device chains), `v2authz.go` (authorization engine, org
  root), `v2roster.go`, `v2grant.go`, `v2keychain.go` (key-version chains), `v2wraps.go` (signed
  wraps, account wraps, previous keys), `v2parts.go` (org-bound parts, `KCP2` part list encoding
  `EncodePartsV2`/`DecodePartsV2`, envelopes, comments; `DecodeChainID` in `v2bind.go`),
  `v2trust.go` (P2 launch trust: safety numbers, the device-link SAS, build-pinned KyPost keys),
  `v2slots.go` (P2 slot descriptor chains and the slots a new account key version may reach),
  `v2pins.go` (P2 pin store: sealed deltas and checkpoints, the join, trust decisions),
  `v2lifecycle.go` (P2 device lifecycle planners: verified/web enrollment, SAS-gated device add,
  device revocation, compromise recovery and pending state, atomic identity reset / device-less
  recovery, pin-chain standing, EE9(2) due-ness, and traffic alerts).
  - Every route that can end is written by its `route` function and nowhere else: an ending
    keyed on a hand-built string silently never matches. Routes and composite keys are
    `rtuple` encodings read back with `fields`; never join with a separator or match by prefix.
  - Sign and verify only through `ky-primitives/hybridsig`; never add a single-algorithm path.
  - Field lists, labels (`kycalendar/e2ee/v2/<type>`) and the hash prefix follow the E2EE spec's
    "Signed records" exactly; a change is a spec change first.
  - `testdata/v2-records.json` and `testdata/v2-actions.json` (the canonical record of every
    action-table row and chain reason) must keep decoding and verifying,
    `testdata/v2-parts.json` opening, `testdata/v2-trust.json` deriving and `testdata/v2-pins.json`
    decoding; regenerate them only with
    `go test ./internal/contentkey -run 'TestV2Vectors|TestV2PartVectors|TestV2ActionVectors|TestV2TrustVectors|TestV2PinVectors' -update-v2`
    for a new format.
  - Every v2 AAD binds `org_id`; a part's trust comes from its key reference, never its label.
  - `kypostPins` is filled only by a release; no server response may reach it (EE10).
  - Pins never trust a writer's claimed state: fold a record's own changes onto the reader's
    computed join, and count a `set` only with proof the reader checked itself (`PinChains`).
  - Every safety rule has a test that fails with the rule reverted (the PR records the run).
  - Chain checks take served, attacker-chosen records, so their work stays polynomial and
    capped: at most `maxChainRecords` records and `maxChainRounds` fixpoint rounds (else every
    record is `ErrTooLong`), each signature checked once per check (`graph.verify`), and no
    per-pair rescans in the ending graph or dominator. `TestV2EndingGraphIsBounded` and
    `TestV2BundleMergeFanout` guard this; keep new graph steps index-based.
- **Browsers run this package and `internal/skeleton` as WebAssembly (EE5).** Both must build for
  `GOOS=js GOARCH=wasm` and pass their tests there (CI's "Client crypto as WebAssembly" step);
  keep OS-specific, cgo and server-only imports out.
- Use `ky-primitives/xwing` for X-Wing keys and HPKE. `suite.go` only adapts its leading
  version byte to the fixed content v1 framing; keep all KEM and HPKE operations in the library.
- **Format version 1 is fixed.** The suite is X-Wing (`MLKEM768X25519`), HKDF-SHA256 and
  AES-256-GCM, named by no field. Every `info` string and AAD prefix carries `v1`.
  - A change to any byte format, info string or AAD is a new version: new strings and a new list
    magic, never an edit of version 1.
  - `docs/CONTENT-ENCRYPTION-FORMAT.md` changes in the same commit as the code.
- **`testdata/vectors.json` must keep opening.** Regenerate it with `go test -run
  TestVectorsStillOpen -update` only for a new format version, and say so in the PR. Clients
  outside the server (option 1) rely on these bytes.
- **Every wrap binds what it is for.**
  - A part binds its calendar, object UID, kind, `keep-alarms` flag, sequence number, calendar
    key version, label and worker key ID.
  - A seed wrap binds its calendar, calendar key version and holder.
  - A slot is a key pair. Its private seed binds its kind, user and slot ID, and the account key
    sealed to it binds those and the account key version.
  - A worker key binds its calendar, calendar key version and ID.
  - A previous account key binds its user and version.

  A new readable field joins the AAD.
- **Tenant binding:** v1 binds database-global user/calendar IDs, not `org_id`. Callers must
  resolve those IDs within the authorized org before using this package. Adding explicit org
  AAD requires a new format version; see the format document's tenant binding notes.
- **Keys are versioned (E3, E11).** A rotation adds account and calendar key versions and keeps
  the old ones. A part names and binds its calendar key version, and opens only with it.
- **Parts bind their sequence number (`parts_version`), never their position.** Removing a
  superseded part must leave the rest openable.
- **KEK rules:**
  - Chosen secrets (`passphrase`, `password`) go only through `PassphraseKEK`, whose bounds
    refuse cheap or memory-exhausting stored parameters.
  - High-entropy secrets go through `SecretKEK` and need at least 128 bits.
- `WorkerKey.Open` lets the run that sealed a part verify it before plaintext is replaced (the sweep). It is the same AES-GCM open and adds no format.
- **Failures:** every open failure is `ErrOpen`, with nothing about which binding failed.

## Verification
`go test ./internal/contentkey` (stored v1 and v2 vectors, shared-helper framing, same-key
cross-ID binding tests, and the v2 record, bundle, device, org-root, roster, grant, key-chain,
wrap, launch-trust, slot-chain, pin-store and device-lifecycle tests), and the repository's
`make ci`.
