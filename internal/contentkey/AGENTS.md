# Content keys

## Purpose
Client-side end-to-end encryption format version 2 (`KCP2`) keys, signed records, chains, launch
trust, pin store, device lifecycle planners, and sealed part/envelope formats
(`docs/CONTENT-ENCRYPTION-FORMAT.md`; design
`docs/superpowers/specs/2026-11-29-calendar-client-e2ee-design.md`). Legacy format v1 (`KCP1`)
server-side at-rest encryption was removed in Option 2 Cleanup-1 (7 Dec 2026).

## Ownership
Owns shared X-Wing/AES/HKDF primitives (`suite.go`), `KeyPair`, `CalendarKey`, `WorkerKey`, and all
format v2 client-side E2EE crypto (`v2*.go`). It has no store, HTTP or iCalendar code: the
skeleton split, validation, merge and size bound are `internal/skeleton`, and the server links no
slot-opening, wrap-opening or decryption helper (`TestServerBuildOpensNoSlot`,
`TestHostedBuildOpensNoSlot`, `TestServerPackagesCallNoSlotOpener`).

## Local Contracts
- **Format version 2 (`v2*.go`)** is signed records, chains, wraps, lifecycle planners, and `KCP2`
  parts, pure functions with no store or network: `v2bind.go` (encoding), `v2records.go` (EE20
  record types, action-field table, signatures), `v2graph.go` (Chain core parents, forks,
  dominator, ending graph), `v2chains.go` (bundle and device chains; `DroppedDevices`, the devices a write leaves inactive), `v2authz.go` (authorization
  engine, org root), `v2roster.go`, `v2grant.go`, `v2keychain.go` (key-version chains),
  `v2wraps.go` (signed wraps, account wraps, previous keys), `v2parts.go` (org-bound parts, `KCP2`
  part list encoding `EncodePartsV2`/`DecodePartsV2`/`IsPartsV2`, envelopes, comments;
  `DecodeChainID` in `v2bind.go`), `v2trust.go` (P2 launch trust: safety numbers, the device-link
  SAS, build-pinned KyPost keys), `v2meta.go` (P6: sealed calendar metadata, one calendar-level part, and the server's shape
  check `CalendarMetaVersion`), `v2booking.go` (P6, EE14: the booking hold, booker copy and
  booker mail payload, and the server's shape check `BookingParts`), `v2kypost.go` (P5: the release pin file `kypost-pins.json` (`KyPostPinFile`, written by `cmd/kycalendar-kypost-keys`),
  `ParseKyPostPins`/`ReleaseKyPostPins`, `SealKyPostMail` for external iMIP, `OpenKyPostInbound` for mail KyPost sealed at its edge), `v2arrival.go` (KyPost's arrival keys from the same pin file and `VerifyArrival`, the one place that says whether an arriving part's `proof` counts; no caller learns why it doesn't), `v2slots.go` (P2 slot descriptor chains and the slots a new
  account key version may reach), `v2pins.go` (P2 pin store: sealed deltas and checkpoints, the
  join, trust decisions), `v2pins_plan.go` (`PlanPinChoice`: the owner's confirmation of one pinned identity after a key change, a `contact-choice` over the current candidate root with `choice` evidence; `PlanPinContacts`: first-use contact pins the
  web-keyring signer may sign; a changed identity key becomes a second candidate and so a
  key-change block, never a replacement; `PlanPinReplay`: an unsaved record of the account's own, overtaken in the chain, signed anew at its end, never against a decision made there meanwhile; `PlanPinVerified`: that the owner compared the safety number of the
  identity the pins seal to, with a number it computes itself), `v2lifecycle.go` (P2 device lifecycle planners: verified/web enrollment,
  SAS-gated device add, device revocation, compromise recovery and pending state, atomic identity
  reset / device-less recovery, pin-chain standing, EE9(2) due-ness, traffic alerts, `SecretKEK`,
  and recovery code encoding), `v2sharing.go` (P4 sharing & group key planners: org-root policy
  and `admin-signed` personal-group-grant pause, roster add/remove with safety-number comparison
  enforcement and EE21 cutoffs, grant/revoke/bootstrap-batch/move-group planners, reachability
  and lacked-versions for split custody and unreachable former wraps, group and calendar
  key-version create/share/rotate/handover/resolve planners, client-only wrap unwrappers, and
  verified `"Shared with"` derivation).
  - Every route that can end is written by its `route` function and nowhere else: an ending
    keyed on a hand-built string silently never matches. Routes and composite keys are
    `rtuple` encodings read back with `fields`; never join with a separator or match by prefix.
  - Sign and verify only through `ky-primitives/hybridsig`; never add a single-algorithm path. The one
    exception is the phone writer's P-256 key (`phonewriter.go`, EE20): it signs requests, never a record,
    and nothing else may verify with it.
  - Use `ky-primitives/xwing` for X-Wing keys and HPKE; keep all KEM and HPKE operations in the
    library.
  - Field lists, labels (`kycalendar/e2ee/v2/<type>`) and the hash prefix follow the E2EE spec's
    "Signed records" exactly; a change is a spec change first, and `docs/CONTENT-ENCRYPTION-FORMAT.md`
    changes in the same commit as the code.
  - `testdata/v2-records.json` and `testdata/v2-actions.json` (the canonical record of every
    action-table row and chain reason) must keep decoding and verifying,
    `testdata/v2-parts.json` opening, `testdata/v2-trust.json` deriving and `testdata/v2-pins.json`
    decoding; regenerate them only with
    `go test ./internal/contentkey -run 'TestV2Vectors|TestV2PartVectors|TestV2ActionVectors|TestV2TrustVectors|TestV2PinVectors' -update-v2`
    for a new format.
  - Every v2 AAD binds `org_id`; a part's trust comes from its key reference, never its label.
  - `DecodePartsV2` and `IsPartsV2` refuse `KCP1` and any unknown magic.
  - The signed client kind `web-keyring` permits device proofs under the hosted session binding. Record verification refuses its signatures on device changes, slot changes, previous keys, post-genesis org-root actions and scheduling completions. Bundle records require an identity signature.
  - Signed slot descriptors accept `device`, `passkey`, `recovery`, and the hosted `keyring` kind (`SecretKEK` accepts only `passkey` and
    `recovery` with at least 128 bits of entropy). No passphrase, password, session, app-password,
    MCP or transition slot exists.
  - `kypostPins` is filled only from the embedded release file `kypost-pins.json`; no server
    response may reach it (EE10). The repository's file pins no cell: never commit a production
    KyPost key; tests use keys they generate.
  - Pins never trust a writer's claimed state: fold a record's own changes onto the reader's
    computed join, and count a `set` only with proof the reader checked itself (`PinChains`).
  - Every open failure is `ErrOpen`, with nothing about which binding failed.
  - Every safety rule has a test that fails with the rule reverted (the PR records the run).
  - Chain checks take served, attacker-chosen records, so their work stays polynomial and
    capped: at most `maxChainRecords` records and `maxChainRounds` fixpoint rounds (else every
    record is `ErrTooLong`), each signature checked once per check (`graph.verify`), and no
    per-pair rescans in the ending graph or dominator. `TestV2EndingGraphIsBounded` and
    `TestV2BundleMergeFanout` guard this; keep new graph steps index-based.
- The server may seal a one-use enrollment capability to the browser’s public handoff key with `SealEnrollmentCapability`. The sealed packet includes the X-Wing version byte.
- **Browsers run this package and `internal/skeleton` as WebAssembly (EE5).** Both must build for
  `GOOS=js GOARCH=wasm` and pass their tests there (CI's "Client crypto as WebAssembly" step);
  keep OS-specific, cgo and server-only imports out.

Hosted enrollment accepts one identity-signed web device and keyring slot. The first bundle binds both heads. Initial self-wraps and pins bind their sealed bytes. Both sides digest the typed `WebEnrollment` as compact JSON in declared field order, using padded base64 for byte fields and null for absent collections. A web signer can never receive an identity-key wrap.

- `DeviceRequest.Message` and `DeviceProofLabel` define the EE13 transcript shared by the server verifier and the browser signer: account, organization, device, session binding, method, decoded path, raw query, `If-Match`, `If-None-Match`, the SHA-256 of the body, time and nonce (`TestDeviceProofCoversTheRequest`; its bytes are fixed by `TestDeviceProofBytesAreFixed`). A change of its fields needs a new label.
- `PhoneWriterRegistration` and `PhoneWrite` define what a phone writer signs, for the server and the mobile core alike. The registration is signed by the web-keyring signer (hybrid) and by the new key; a write covers the whole request (method, path, query, both preconditions, body hash). `phonewriter_test.go` holds each field to the signature.

## Verification
`go test ./internal/contentkey` and `GOOS=js GOARCH=wasm go test -exec="$(go env GOROOT)/lib/wasm/go_js_wasm_exec" ./internal/contentkey`
(v2 vectors, `KCP1` refusal, and all v2 record, bundle, device, org-root, roster, grant, key-chain,
wrap, launch-trust, slot-chain, pin-store and device-lifecycle tests), and the repository's `make ci`.

Verified grant and roster results identify when a new link relied on Org Admin standing. This lets Calendar check the verified tenant permission at admission without changing verification of historical records. Every hosted enrollment batch includes signed personal calendar and task-list creates.
