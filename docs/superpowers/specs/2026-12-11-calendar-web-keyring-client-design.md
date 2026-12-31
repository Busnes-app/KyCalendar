# Hosted Calendar web client on the suite keyring, KyCalendar design

Date: 2026-12-11. **Status: draft for council (owner decisions Q1 to Q10 recorded on 11 Dec 2026);
nothing here is built. Do not build until it passes council.** Author: candleberry (agent);
revision 3 by candleberry-two (agent); revision 4 by candleberry-three (agent), coordinator brief
of 11 Dec 2026. Agent-written; no human has reviewed the prose.
**Revision 2 (10 Dec, after Daybreak's round 1, 4/10):** the keyring slot now wraps an independent
slot seed (§1.1); admins enroll signing-only (§1.3a); web completions are forbidden (§2.4); hosted
slots are only `keyring` and `device` (§1.2); the browser wipe runs on the next authenticated call,
in W3 (§1.4).
**Revision 3 (11 Dec, after Daybreak's round 2, 4/10):** both the server (`e2ee_auth.go`,
`e2ee_chains.go`) and `internal/contentkey` enforce a `web-keyring` capability matrix rejecting
forbidden device/slot/previous-key/policy/admin/reset actions (§2.4); a narrowly scoped KyIdentity
Calendar-admin keyring path (work item K1b) handles admin provisioning and `delivered` while keeping
staff and export sessions excluded (§1.3a, §5); hosted service-worker cleanup forces a top-level
navigation and refuses unlock until `navigator.serviceWorker.controller === null`, with a
real-browser upgrade test (§3.2); the wrap HKDF label aligns to `kycalendar/keyring-wrap/v1` (§1.1);
enrollment signs all artifacts before the atomic commit and erases the identity key only afterwards
(§1.3); and the Decisions table below records CW1 to CW8. (Revision 3's first-verified-client reset
machinery was deferred in Revision 4 below.)
**Revision 4 (11 Dec, after Daybreak's round 3, 5/10, and the owner's 11 Dec answers):** records
the owner's decisions in §6 (**Q1 = W with the reset deferred**, **Q8 = yes** via K1b, and
**Q2–Q10 recommended defaults accepted**; `sealedModeComplete` stays HELD); removes
first-verified-client identity reset, default web-signer revocation, the `verified_client_reset`
grant, reset key-reuse checks and fresh-key restore from launch scope (W1, W4, W6, §4, estimate) and
replaces §2.5 with **"Deferred to the verified-client spec"** as a hard prerequisite before any
verified (non-web) Calendar client ships, carrying round 3's two High findings verbatim as
requirements; keeps the server-side and verifier `web-keyring` capability matrix at launch (§2.4,
including hosted fail-closed refusal on `/accounts/me/reset` and `PUT/DELETE /accounts/me/slots/{slotId}`);
and fixes multi-tab sign-out wipe (§1.4, §4 item 4, W3, W6) with a secret-free cross-tab revocation
epoch + `BroadcastChannel` wipe, pre-operation epoch guard, session-check fallback, multi-tab
real-browser test, and honest offline-tab residual risk. Also pins hosted bootstrap server-side to
exactly one `web-keyring` device, one `keyring` slot, no `device` slot, and a matching first bundle
(refusing any other bootstrap topology and centrally gating every pre-enrollment E2EE mutation
route behind `/enroll`, §1.3, §2.4), and binds
the `initial_key_setup` allowance to possession of the private `keyring_pk` handoff key and full
canonical `batch_digest` via an X-Wing-sealed one-time `enrollment_cap` (§1.3 steps 2, 4, 5).

This spec closes the gap Sorrel's P8 step 0 found (board post 16491, 10 Dec). The Calendar E2EE
spec (`2026-11-29-calendar-client-e2ee-design.md`, "the E2EE spec") built the Go libraries and the
server half (P1 to P6). It never built the browser half, and it never put Calendar on the suite
keyring. The owner decided on 10 Dec ("Both in parallel") to build the web client on the keyring
while P8's export, claims and docs go ahead. **The hosted gate flip (`sealedModeComplete`,
`internal/config/hosted.go:26`) is held until this client lands and passes Daybreak and staging.**

Parent: KyIdentity `docs/superpowers/specs/2026-12-07-app-keyring-integration-design.md` ("the
keyring spec", `origin/master`). Section numbers below (§1.2, §3.2) are its.

Checked on KyCalendar `origin/main` at `6ab518ef` (originally `cba32ac8`), KyIdentity
`origin/master`, and `ky-ui` `origin/main`. "Unverified" marks a claim this spec did not check in
code or in a browser.

## What is missing today (checked)

| Gap | Evidence at `cba32ac8` |
|---|---|
| **No keyring slot.** The E2EE spec's slots are `device`, `passkey` (WebAuthn PRF) and `recovery` (its own code). Its lines 80-86 (Summary, "Devices own the keys") list no keyring slot, so the keyring spec's §3.2 row "KyCalendar: no launch work, its `keyring/1` slot is in its P2+ spec (`:80-86`)" is wrong. | `git grep -i -E 'keyring/1\|#kh\|wrapAlg'` outside `docs` and `dist`: nothing. `key_slots.kind` is `CHECK (kind IN (…'passkey','recovery',…,'device'))` (`internal/store/migrations/migrations.go:727`); `internal/contentkey/v2lifecycle.go:23-24` and `v2records.go:102` know three kinds. |
| **No web E2EE client.** No enrollment, unlock, safety-number or sealing UI, and no WebAssembly. | `git grep -i -E 'WebAssembly\|\.wasm' -- web/src web/vite.config.ts web/package.json`: nothing. The Go side builds for `js/wasm` in CI (`.github/workflows/ci.yml:118`) but no `main` exports it (`cmd/` holds only `server`). |
| **No SRI, `Integrity-Policy` or notice.** | The only security headers are `internal/api/server.go:577-584` (CSP `script-src 'self'`, no `'wasm-unsafe-eval'`). `web/hosted/dist/index.html` has no `integrity=`. |
| The server half exists: sealed sync under `/api/e2ee/v1/` (slots, wraps, chains, calendars, objects, outbox, inbox, pending shares), allowlisted on the hosted mux (`internal/api/hosted_routes.go:81-82`). | `internal/api/e2ee_sync.go:47-48` and neighbours. |

## Owner decisions this spec carries (not reopened)

- Hosted Calendar is end-to-end encrypted before launch, and sharing (CE5) ships with it (E2EE spec,
  3 Dec). A web client is the only client a hosted user has at launch (Android, bridge and iPhone
  are not launch scope, "Launch scope").
- **5 Dec 2026:** Calendar scheduling replay is an accepted residual risk (E2EE spec, "Owner
  decisions" and "Residual risks"). This spec keeps it accepted and does not add replay tracking.
- **7 Dec, option A:** one keyring and one `KYR1` Emergency Kit for the suite, no per-app prompts.
  **There is no separate recovery-code setup for hosted users; the kit is the recovery.**
- **9 Dec:** Krotri Verify ships after launch. Launch keeps CSP, SRI, `Integrity-Policy` and the
  "Code not verified" notice on every key-handling page (replaced on 27 Dec, §3.3). Rotation is off. A user who loses the kit
  and every trusted browser loses their data (keyring spec §1.5, accepted).
- **10 Dec:** web client and P8 in parallel; **`sealedModeComplete` (`internal/config/hosted.go:26`)
  stays HELD** until this client lands and passes Daybreak and staging.
- **11 Dec (Q1–Q10, recorded in §6):** **Q1 = W with the reset deferred** (hosted web signs shares
  and rosters at launch through one keyring-held `web-keyring` signer, web completions forbidden;
  first-verified-client identity reset, default web-signer revocation, `verified_client_reset` grant
  and fresh-key restore leave launch scope and become a hard prerequisite in the future
  verified-client spec, §2.5); **Q8 = yes** (`admin-signed` Business approval via K1b); **Q2–Q10**
  recommended defaults accepted. `sealedModeComplete` stays HELD.

## Decisions this spec makes

| ID | Decision | Why |
|---|---|---|
| **CW1** | Independent X-Wing slot seed with signed `account-wrap`, sealed in `keyring/1` using HKDF label **`kycalendar/keyring-wrap/v1`** (owner-decided Q10, §1.1). | Keeps EE9 forward security across account-key rotations and matches the normative keyring contract (§1.3) and `@busnes/ky-ui/keyring` (`src/keyring.js:259-299`) with zero pre-W3 contract churn. |
| **CW2** | Hosted server accepts only `keyring` and `device` slots; `recovery` and `passkey` are refused on every write route (§1.2, Q3). | Enforces "`KYR1` is the only recovery" on the server regardless of client. |
| **CW3** | Narrowly scoped Calendar-admin keyring path in KyIdentity (**K1b**, §1.3a, §5, Q8 = yes): admits non-staff, non-export `role='admin'` accounts holding `kycalendar.admin` + `effective_app_access` to keyring setup, `provision-app` and handoff **strictly for `client_id='kycalendar'`**, with real `delivered` evidence. Staff, export-only, bearer-token, non-Calendar admins and all other clients stay refused. | Current KyIdentity rejects every `role != 'user'` account, which would break `admin-signed` launch flows while avoiding opening admin keyrings to staff, export sessions or other suite apps. |
| **CW4** | Cached non-extractable KEK in IndexedDB (`@busnes/ky-ui/keyring`, Q2); sign-out wipes the initiating tab at once and notifies sibling tabs via a secret-free `localStorage` revocation epoch + `BroadcastChannel`, with a pre-operation epoch guard and `401 session_revoked` / 60 s session-check fallback (which also broadcasts cross-tab) and fail-closed E2EE ops meanwhile (§1.4). | Matches Drive, Notes and Chat; survives KyIdentity outages; wipes live `CryptoKey` and Wasm-key references across open tabs immediately on sign-out while honestly bounding offline/suspended tab lifetime. |
| **CW5** | Per Q1 = W (owner, 11 Dec), one keyring-held `web-keyring` device per account; `web-keyring` completions are forbidden rather than per-browser keys (Q9); **hosted enrollment is server-pinned to exactly one `web-keyring` device, one `keyring` slot, no `device` slot, and a first bundle referencing that exact device record**, with every other pre-enrollment E2EE mutation route centrally rejected (`403`) until `/enroll` commits, authorized by a handoff-key-bound one-time `enrollment_cap` commitment over the complete `batch_digest` (§1.3); and **both the server (`e2ee_auth.go`, `e2ee_chains.go`) and `internal/contentkey` verifiers enforce a signer-kind capability matrix** rejecting `web-keyring` proofs and signatures on device/slot/previous-key admin, piggybacked `AccountKey`/`SlotUpserts`/`PreviousKey` writes, bundle/policy/admin changes and identity reset, refusing hosted proof-less calls on `/accounts/me/reset` and `PUT/DELETE /accounts/me/slots/{slotId}`, and making `account_previous_keys` rows immutable/idempotent-only (§2.4). | Removes shared-signer ambiguity without a per-browser key store, stops a hosted bootstrap or stolen session cookie from installing an ordinary verified device or attacker-chosen enrollment batch, and prevents a compromised web session from bypassing the verified-client boundary or destroying account key history. |
| **CW6** | First-verified-client identity reset, default `web-keyring` revocation, the `verified_client_reset` grant, reset key-reuse checks and fresh-key restore are **deferred to the verified-client spec** (§2.5, owner 11 Dec). They MUST be designed, councilled and built before any verified (non-web) Calendar client ships; at launch, hosted `/accounts/me/reset` fails closed (`403`) for both `web-keyring` proofs and proof-less calls (§2.4). | Keeps unowned verified-client reset machinery out of launch scope while preserving launch-time web-signer isolation and recording round 3's reset-binding and key-transfer requirements so they are not lost. |
| **CW7** | Hosted build compiles out service-worker registration, ships no `sw.js` (`404 no-store`), cleans old registrations and caches, **forces a top-level navigation**, and refuses unlock/Wasm load until a new document has `navigator.serviceWorker.controller === null` (§3.2). | Unregistering alone does not detach a `clients.claim()` controller from the current document; only a fresh top-level navigation removes the worker from asset fetches. |
| **CW8** | Single hash-pinned `calendar.wasm` (Q4), `ky-sri` + `inlineDynamicImports`, `Integrity-Policy: blocked-destinations=(script)`, CSP `'wasm-unsafe-eval'`, and the browser trust text in Settings → Account (§3.1–§3.3). | Copies the approved #111 / #256 / #872 supply-chain boundary with no second Wasm download. |

## 1. The `keyring/1` slot for hosted Calendar

### 1.1 What the slot holds

The keyring spec's contract (§1.3) makes the `#kh=` subkey a KEK root. Calendar's content formats do
not change. **The slot is its own X-Wing key pair, independent of the account key.** The account key
is *wrapped to* the slot, as the E2EE spec's passkey and recovery slots are (EE2); it is never the
slot's key.

- New slot kind **`keyring`**, one per account, slot ID `keyring`. At enrollment the client generates
  a fresh **slot seed** (X-Wing, 32 random bytes, unrelated to the account key). `key_slots.public_key`
  is the slot's X-Wing public key. `key_slots.account_wrap` is the account key sealed to that public
  key, exactly as for the other slot kinds, with `account_key_version` beside it
  (`migrations.go:929`).
- `wrapped` is a `keyring/1` envelope (`0x01 ‖ key_version[4, BE] ‖ nonce[12] ‖ ciphertext ‖ tag[16]`,
  keyring spec §1.3) over **the slot seed and the web device keys** (Q1 = W, §2.4), as a versioned bundle,
  and nothing else. Wrap key (CW1):
  `HKDF-SHA-256(ikm = subkey, salt = 32 zero bytes, info = "kycalendar/keyring-wrap/v1\0" ‖ org_id ‖ "\0" ‖ user_id ‖ "\0" ‖ "slot-seed" ‖ "\0" ‖ key_version)`,
  AES-256-GCM, non-extractable, AAD = the info, produced directly by `@busnes/ky-ui/keyring`'s
  `sealEnvelope` / `openEnvelope` with `app: "kycalendar"` and `purpose: "slot-seed"`
  (`ky-ui` `origin/main:src/keyring.js:257-299`; `SECRET_PURPOSES` reserves only `master` and
  `backup`). `key_version` is the keyring key version (1 at launch).
  **Why `/v1` (decided, Q10):** the normative keyring contract (keyring spec §1.3) and
  `@busnes/ky-ui/keyring` hardcode `<app>/keyring-wrap/v1`. KyCalendar has no previously deployed
  `keyring/1` envelope — "v2" in the E2EE spec is Calendar's content format (EE4), not a prior
  keyring wrap version — so `/v1` matches the shared helper and contract with zero pre-W3 churn.
  Future inner-payload evolution uses the versioned bundle inside the ciphertext or a distinct
  `purpose` string. *Alternative (not recommended):* keeping a `/v2` label would require adding an
  explicit wrap-version parameter to `@busnes/ky-ui/keyring` (`WrapContext`/`wrapInfo`) and amending
  keyring spec §1.3 before W3, for no compatibility or security gain.
- **The signed slot descriptor** (EE2) names slot `keyring` and its slot public key, signed at
  enrollment by the enrollment identity key (E2EE spec, Enrollment step 4 and EE18). **The signed
  `account-wrap` record is kept:** it binds the slot ID, the slot public key, the account key version
  and the hash of `key_slots.account_wrap`, signed by the identity key at enrollment (and by a
  verified device for later versions). Opening still ends with the standard check that the opened
  account key matches the signed bundle (E2EE spec, "Signed records"), so a server that swaps the
  `account_wrap` is caught.
- **Why the slot key is independent (forward security under EE9).** The account key is what rotation
  replaces. Because the slot has its own key pair, a new account key version is wrapped to the *slot
  public key*, and opening it needs the slot seed, which only the keyring KEK opens. Someone who once
  learned account key version 1 (a revoked device, an old memory dump, an old backup) holds no slot
  seed, so they cannot open version 2's `account_wrap`; EE9's revocation keeps its meaning. Had the
  account key been the slot key (revision 1), version 1 would have opened every later wrap. The
  converse holds too: the slot seed alone opens only versions wrapped to this slot, and a client wraps
  a new version only to slots whose descriptor a device signed (EE2), so ending the slot (a signed
  `slot` `remove`) stops later versions reaching a leaked seed. Test: wrap v1 and v2 to a slot, give
  an attacker v1 only, assert v2 stays closed; the test fails if the wrap key is derived from the
  account key.
- **Never in the slot:** the identity key (EE2: never sealed to a slot a web session opens), the
  account key itself (it is only in `account_wrap`) and any key the web device may not hold (§2.4). The slot is opened by web code, so it is an unverified-session slot in the E2EE
  spec's terms.

### 1.2 How it fits the existing slots

| Slot | Hosted web (this spec) | Self-hosted |
|---|---|---|
| `keyring` | **The only unlock slot.** Written at enrollment; opened with the cached KEK. | Never written. `kind = 'keyring'` is refused when `tenancy != multi` (single-tenant behaviour unchanged, golden test). |
| `recovery` | **Not created for hosted users, by any client, ever: the server refuses the kind (below).** The `KYR1` kit is the recovery (keyring spec §3.1). The enrollment flow's "type the recovery code back" step (E2EE spec, Enrollment step 5) is dropped for hosted. | Kept as the E2EE spec has it. |
| `passkey` (WebAuthn PRF) | **Refused by the server on hosted.** A second web unlock secret would be a second thing to lose or to retire at compromise recovery; the kit already covers loss. Changing this needs a new owner decision and a spec amendment (Q3, decided no). | Kept. |
| `device` | Unchanged server-side and for verified clients (bridge, Android) when they ship. A verified client added later is a normal device (EE18), unlocks with its own key, and never touches the keyring. The web device (§2.4, Q1 = W) has keys but no `device` slot: it unlocks through `keyring`. | Kept. |

**Slot validation (W1).** In multi-tenant mode the server accepts only the kinds **`keyring` and
`device`** on every route that writes `key_slots` (enrollment batch, add, replace, rotate, and the
descriptor records). It refuses `recovery`, `passkey` and every other kind, now and when a verified
client is later added: the fixed hosted decision is "`KYR1` only", and no client, verified or not, may
put a Calendar recovery code or a Calendar passkey on a hosted account. The check is on the server and
does not trust the client's `kind`. Negative tests: for each write route, `recovery` and `passkey`
(and an unknown kind) get `4xx` on a hosted org and write no row; the same payloads succeed on a
self-hosted install (single-tenant golden); the tests fail with the allowlist reverted to the old
three-kind `CHECK`.

**Consequence stated plainly.** Compromise recovery (EE18) retires slot descriptors and makes a new
account key version wrapped to verified devices. With rotation off (keyring spec §1.5) and no
verified client at launch, a hosted user cannot run compromise recovery from the web: the only exit
is revoking the keyring app key (`key_version+1`, empty `sealed`), which locks the account's
Calendar permanently (§1.5, §2.1). This is the same limit Drive, Notes, Chat and Mail accepted on
9 Dec, and is listed under "Residual risks".

### 1.3 Enrollment on the keyring, step by step

1. Sign-in starts with `keyring_pk` by **POST** (§1.1), exactly as Notes does: the SPA generates the
   X-Wing pair through `@busnes/ky-ui/keyring` with Calendar's Wasm as the `XWingAdapter` (§3),
   POSTs `keyring_pk` to a new `POST /api/sso/kysignon/login`, and checks the authorize URL's origin
   and `keyring_pk` before navigating. The existing GET route (`server.go:337`) rejects `keyring_pk`.
2. The callback verifies the ID token including the `keyring_handoff` claim (§1.3), mints the
   session, records the 60-second single-use binding, and answers `302` to a same-origin relative
   `returnTo` with no fragment. The SPA captures and strips `#kh=` and claims the binding
   (`POST /api/auth/sso/keyring-binding`, `Cache-Control: no-store`). When `delivered == true` and
   the account has no existing key yet, the binding response also carries `enrollment_cap_sealed`:
   a fresh 32-byte one-time `enrollment_cap` derived server-side from `(session_secret, cap_nonce,
   org_id, user_id, session_id, keyring_pk, code)` (never persisted raw in the database; only
   `cap_nonce`, `keyring_pk`, `code` and `expires_at` live on the 60 s allowance row) and X-Wing
   HPKE-sealed by Calendar's server to `binding.keyring_pk` (`aad = JSON(["kycalendar/initial-setup-cap/v1",
   org_id, user_id, code, keyring_pk])`, `info = "kycalendar/initial-setup-cap/v1\0" || aad`).
   Before calling `@busnes/ky-ui/keyring`'s `consumeHandoff` (which zeroes and deletes the X-Wing
   seed in `finally`), the SPA reads the seed once from `store.getSeed(binding.keyring_pk)` and
   unwraps `enrollment_cap` in Wasm (`adapter.open`), holding it in memory only (zeroed immediately
   on error or after step 5), then runs `consumeHandoff` unchanged to open `#kh=` and cache the
   non-extractable KEK in IndexedDB `ky-calendar-keyring` (§1.2, §1.4). The error table in §1.2
   applies unchanged.
3. **No account key on the server** (`GET /accounts/me/slots` empty): the client enrolls (E2EE spec,
   Enrollment, web variant) in one ordered sequence: it generates the account key, the identity key,
   the inbox key, the independent slot seed (§1.1) and the `web-keyring` device keys (§2.4); wraps
   the account key to the slot's public key; seals the slot seed and the web device keys into the
   `keyring/1` envelope under the KEK; and signs **all** enrollment artifacts in memory with the
   enrollment identity key — the first bundle, the slot descriptor, the `web-keyring` device's first
   `add` record, the personal calendar's and task list's `create` records and self-wraps, and the
   initial pin store. The identity key and `enrollment_cap` stay in page/Wasm memory only (never
   written to storage or sealed to any slot) until step 5 completes, then both are zeroed and
   erased.
4. **First-write authorization unconditionally bound to handoff-key possession (§1.3, CW5).**
   **Every** hosted enrollment request (`POST /api/e2ee/v1/accounts/me/enroll`) — including fresh
   step-up sessions and administrators — **must** present a valid, single-use, batch-bound
   `enrollment_cap` proof from the **60-second single-use `initial_key_setup` allowance**.
   Recency-based step-up (`full step-up`) **never** bypasses `enrollment_cap` on hosted `/enroll`:
   a stolen fresh session cookie and CSRF token must never commit attacker-generated enrollment keys
   without possessing the private `keyring_pk`. (If the 60-second allowance expires, recovery is a
   fresh SSO sign-in with `keyring_pk` that mints a new single-use `enrollment_cap_sealed`; any
   future fallback must remain single-use and cryptographically bound to both the handoff private
   key and complete `batch_digest`.) Therefore every hosted `/enroll` request requires **all four**
   of:
   - the binding was claimed within 60 seconds on this exact `session_id`,
   - `keyring_handoff.delivered == true` (set by KyIdentity from the device capability or step-up,
     never by the browser),
   - the account has no existing key, bundle or slot, and
   - **cryptographic proof of possession of the private `keyring_pk` handoff key bound to the
     complete enrollment-batch digest:** the client computes `batch_digest =
     SHA-256(canonical_enrollment_batch)` over the entire step-5 payload (slot, bundle, device
     record, calendar/task records, self-wraps, pin store), computes the keyed commitment
     `enrollment_proof = HMAC-SHA-256(key = enrollment_cap, msg = "kycalendar/initial-setup-proof/v1\0"
     || org_id || "\0" || user_id || "\0" || code || "\0" || keyring_pk || "\0" || batch_digest)`,
     and signs it with the enrollment identity key (`enrollment_commit_sig =
     hybridsig.Sign(enrollment_identity_key, "kycalendar/initial-setup-commit/v1\0" || org_id || "\0"
     || user_id || "\0" || code || "\0" || keyring_pk || "\0" || batch_digest || "\0" ||
     enrollment_proof)`).
   Inside the single atomic enrollment transaction, the server recomputes `batch_digest` over the
   exact parsed enrollment batch, re-derives `enrollment_cap` from `(session_secret,
   allowance.cap_nonce, org_id, user_id, session_id, allowance.keyring_pk, allowance.code)`,
   verifies `enrollment_proof` in constant time (`hmac.Equal`) and verifies `enrollment_commit_sig`
   against the first bundle's declared enrollment identity public key, and atomically deletes the
   single-use allowance row in the same transaction that commits the batch. Missing, wrong,
   replayed, cross-session, or different-`batch_digest` proofs fail with `403` and write zero rows
   — even when the session satisfies full step-up. `/enroll` is strictly insert-only and never
   replaces, rotates or deletes an existing slot (`409` once enrolled).
5. **Enrollment is one atomic commit with server-pinned hosted bootstrap topology, ambiguous-commit
   reconciliation, then erase.**
   The client uploads the `keyring` slot, all step-3 signed artifacts (bundle, slot descriptor,
   `web-keyring` device `add`, `create` records and self-wraps, pin store), and
   `(enrollment_proof, enrollment_commit_sig)` to the dedicated insert-only batch route
   `POST /api/e2ee/v1/accounts/me/enroll` (W1), which commits in one database transaction or not at
   all. **Before committing any row, the server enforces the exact hosted bootstrap topology:**
   - **Exactly one device record**, whose `action == "add"` and whose signed `client kind ==
     "web-keyring"` (0 or >1 device records, or any other client kind such as `bridge`, `android`,
     `ios`, `web` or empty, is rejected with `4xx` and zero rows committed).
   - **Exactly one key slot**, whose `kind == "keyring"` and `slot_id == "keyring"`, with **no
     `device` slot** (and no `recovery` or `passkey` slot), matching its signed `slot` descriptor
     and signed `account-wrap` record.
   - **First bundle bound to that exact `web-keyring` device record and `keyring` slot:** the signed
     first `bundle` record must reference the exact post-add `device` chain head (matching that
     single `web-keyring` `add` record's hash) and the exact `slot` chain head (matching that single
     `keyring` slot descriptor's hash), and every artifact must verify under the bundle's declared
     enrollment identity public key.
   - **Central pre-enrollment write gate & read-only hosted `GET /api/calendars` (zero
     enrollment-owned writes before `/enroll`):** in hosted multi-tenant mode, a central gate
     rejects **every** state-changing E2EE route (`POST`/`PUT`/`PATCH`/`DELETE` under
     `/api/e2ee/v1/`) for an un-enrolled account (no committed bundle/`keyring` slot) with
     `403 enrollment_required` **except** `POST /api/e2ee/v1/accounts/me/enroll`. This explicitly
     blocks pre-enrollment writes to `chains/pins`, `chains/{bundle,device,slot}`, `slots/{slotId}`,
     `previous-keys/{version}`, `accounts/me/reset`, `org/root`, sealed calendar creation
     (`calendars`), calendar/group chain appends, objects, outbox, inbox, and shares. In addition,
     **non-E2EE hosted routes (`internal/api/hosted_routes.go`) must never create enrollment-owned
     state before enrollment:**
     - `GET /api/calendars` (`internal/api/calendars.go:68`) **never** calls
       `scheduling.EnsureDefault` in hosted multi-tenant mode (it is strictly read-only, returning
       an empty list or `403 enrollment_required` before enrollment and writing zero rows — never a
       state-changing `GET`).
     - W1 audits every remaining non-E2EE hosted route in `hostedRouteAllowlist` (including
       `POST/PUT/DELETE /api/booking-types*`, `POST /api/subscriptions*`, `POST /api/itip/*`, and
       `POST /api/kypost/*`, plus `internal/scheduling/scheduling.go:324,587`) so no hosted route
       or webhook creates personal calendars, task lists, slots, bundles, or chain rows for an
       un-enrolled account (`booking-types` and `subscriptions` mutations return
       `403 enrollment_required` until enrolled).
     Together these guarantee a stolen session cookie (or an unauthenticated/cross-site `GET` to
     `/api/calendars`) without `enrollment_cap` can neither bypass `/enroll` nor poison
     `chains/pins` or personal calendars to permanently block enrollment. Inside the `/enroll`
     transaction, the server also verifies that **no enrollment-owned state already exists** (no
     slots, bundles, device/slot/pins chain rows, or personal calendars/task lists) before
     committing. (Single-tenant behaviour stays unchanged.)
   **Only after the server confirms the commit (or immediately on upload failure/abort) does the
   client zero and erase both the enrollment identity key and `enrollment_cap`** (EE18; Q1 = W
   does not change this). **Ambiguous-commit reconciliation:** transaction atomicity guarantees that
   either zero rows committed (interruption before commit) or the complete enrollment committed
   (response lost after commit, or tab closed right after the server committed) — never a partial
   state. Therefore, after any ambiguous upload outcome (network drop, timeout, closed tab, or `409`
   on retry), the client reconciles by fetching `GET /accounts/me/slots` and the account chains:
   - If the committed `keyring` slot is present, the client unlocks that committed slot directly
     with its cached KEK (no fresh enrollment and no recovery of the erased identity key needed).
   - Only when the server confirms **no** enrollment exists (`GET /accounts/me/slots` empty) does
     the client enroll from scratch (restarting SSO with `keyring_pk` if the 60 s allowance expired
     so it obtains a fresh `enrollment_cap_sealed`).
   A second enrollment on an account that already has a slot returns `409`. **Tests (W1 & W3, with
   revert proof):**
   - *Atomicity and ambiguous-commit reconciliation:* (a) inject an interruption / DB failure before
     transaction commit -> server holds zero slot, bundle or chain rows, and a fresh enrollment
     succeeds with no second account key; (b) drop the HTTP response **after** the DB transaction
     commits -> complete enrollment exists on the server, and the client's retry/reload reconciles
     by fetching and unlocking the committed `keyring` slot with its cached KEK (never stuck on
     `409` and never writing a second account key).
   - *Hosted bootstrap topology pinning & central pre-enrollment write gate:*
     `go test ./internal/api -run TestHostedPreEnrollmentWritesRequireEnrollmentCap` proves that
     for an un-enrolled hosted account: (1) every state-changing `/api/e2ee/v1/` route — explicitly
     including `chains/pins`, sealed calendar creation, `chains/{bundle,device,slot}`,
     `slots/{slotId}`, `previous-keys`, `org/root`, `reset`, objects, outbox, and shares — returns
     `403` and writes zero rows; (2) calling hosted `GET /api/calendars` (and non-E2EE hosted
     routes such as `POST /api/booking-types` and `POST /api/subscriptions`) creates **zero**
     calendar or enrollment-owned rows; and (3) a subsequent valid atomic `/enroll` succeeds.
     Companion cases submit otherwise valid enrollment batches carrying (a) an ordinary verified
     client kind instead of `web-keyring`, (b) a `device` slot, (c) more than one device `add`, or
     (d) a first bundle whose `device` head does not match the `web-keyring` record, asserting `4xx`
     with zero slot, bundle or chain rows committed. Fails if hosted `GET /api/calendars` still
     calls `EnsureDefault`, or if the central pre-enrollment gate or bootstrap topology checks are
     reverted.
   - *Handoff-capability binding & no step-up bypass:*
     `go test ./internal/api -run TestHostedEnrollmentFreshStepUpStillRequiresEnrollmentCap` proves
     that a fresh step-up session (member or admin) with valid cookies, CSRF token, and
     `delivered == true`, but **without** a valid `enrollment_cap` proof, receives `403` and
     commits zero rows; companion cases submit a forged proof, a valid `enrollment_cap` proof bound
     to a **different** `batch_digest` (mutating any byte of the slot, bundle or device record), and
     a replay of a consumed proof, asserting all fail (`403`/`409`) with zero rows committed. Fails
     if the `enrollment_cap`, `batch_digest`, or no-step-up-bypass checks are reverted.
6. `continued_without_key`, `downgrade_refused`, `binding_expired`, `seed_missing`, `decrypt_failed`,
   `rate_limited` and `storage_unavailable` behave as the §1.2 table says: a hosted member without a
   key sees the locked screen *Unlock with Krotri Account*, the app writes no plaintext, and no
   passphrase or recovery-code form exists. Staff and export-only sessions continue without E2EE surfaces. **Admins do not skip enrollment**
   (§1.3a).

### Trust boundary for hosted browser device proofs (W1/W3, confirmed 12 Dec)

The authenticated hosted `GET /api/auth/session` supplies `proof_binding` to the browser for
EE13 signatures. The value is lowercase hex HMAC-SHA-256 under the configured server session
secret over `"kycalendar-web-keyring-proof/v1" || 0x00 || session_id`. Here `session_id` is
the server-side Calendar session row’s primary key. The HttpOnly cookie stays in the browser’s
cookie jar. The response uses `Cache-Control: no-store` and includes the Calendar account ID,
organization ID and KyIdentity subject so the client can check the account before unlocking.
The binding stays in page memory. Omit it from `/api/auth/me`, URLs, logs, audit rows and error bodies.

A binding alone grants no access through a cookie, bearer header or device-proof header.
Calendar authenticates the current request and derives the binding again for each hosted
`web-keyring` proof. The signed device record selects the proof format. Other devices continue
to sign the existing EE13 transcript with the session token hash. A new login or session rotation
produces a different binding. Sign-out, back-channel logout, idle expiry and hard expiry invalidate
proofs through the normal session check. The signature covers the account, organization,
device, method, path, query, `If-Match`, `If-None-Match`, body, timestamp and one-use nonce. The existing signer capability limits apply.

Verification covers two sessions for the same account and signer, replay after logout, attempted
authentication with only the binding, and the existing native-device proof format.

**Phone writer.** A native session may register one P-256 key of its phone with
`POST /api/e2ee/v1/accounts/me/phone-writer` (`public_key`, `signer_device`, `ts`, `nonce`,
`signer_signature` by the `web-keyring` signer, `signature` by the key), within 10 minutes of its issue.
The key signs over the same `proof_binding`. Its writes carry `X-Ky-Phone-Writer-Proof` (base64url JSON of
`ts`, `nonce`, `sig`) instead of `X-Ky-Device-Proof`, and only object `PUT` and `DELETE` take it.
Each write names the one version it changes, by ETag and parts version, or makes a new entry. Scope and
the reason for the key type are in the client E2EE spec, EE20.

### 1.3a Org Admins and member enrollment

**Owner amendment, 13 Dec 2026 (supersedes the signing-only account rules in this revision, including CW3, EE22 and the corresponding work items).** Couple, Family and Business can assign Org Admin to a normal member of their organization. That member keeps personal calendars and tasks and enrolls through the same keyring flow as every other member. Org Admin covers the Calendar trust root, member management, billing, custom domains and email. Other products own their respective permission checks. Staff instance administration stays separate under D7 and D8. Calendar takes tenant signing authority from a verified Org Admin claim for the current session and organization. Its issuer contract belongs to the suite Org Admin spec. Until that contract lands, hosted production Calendar refuses Org Admin signing.

**Earlier signing-only design, retained here for the original council record.**

An admin holds no calendars (EE22), but the web client must sign the org genesis, grants and roster
approvals for them (§2.1 item 8, Q8 = yes), and a signature needs a device in the admin's chain. So admins
**enroll like any account but with no calendar content** (EE22 already says an admin "enrolls like any
account, with a device and bundle but no personal calendar or task list"):

- **What key.** The same keyring enrollment as §1.3: account key, identity key (erased after commit),
  inbox key, independent slot seed, `keyring` slot and the one `web-keyring` device (§2.4) added in
  the first bundle. The enrollment batch has **no calendar `create`, no task list and no
  self-wraps**. The server refuses a calendar or task-list create from an admin account (EE22), so
  an admin's batch that contains one is a `4xx`.
- **How authorized.** By the same first-write rule as a member (§1.3 step 4): the 60-second
  `initial_key_setup` allowance, which needs the claimed binding, `delivered == true`, and the
  handoff-key-bound `enrollment_cap` commitment over `batch_digest` (and the same server-pinned
  hosted bootstrap topology of §1.3 step 5). Nothing is waived for admins. **The signing power is
  only what §2.4 gives the web device**; an admin who
  needs more (adding an admin by a `policy` record from a verified device, EE22) waits for a
  verified client. Org genesis is signed by the admin's `web-keyring` device, which amends EE22's
  "the first admin's verified client signs it" for hosted Calendar (council item).
- **How it relates to `delivered` and why KyIdentity must change (CW3, work item K1b).** `delivered`
  is the proof the browser really received the keyring handoff (KyIdentity sets it from the device
  capability or single-use step-up, never from the browser). Admin and member are alike on Calendar:
  **with `delivered == false` an admin has no key, so the admin console opens its non-key pages
  (users, billing, settings) but every signing surface (genesis, grants, roster approvals, domain
  list) is locked behind *Unlock with Krotri Account*, and the client signs nothing.** Calendar
  recognizes an admin from the ID token's `roles` claim (`kycalendar.admin`, exact match) and sets
  `handoff_expected = true` for `kycalendar.admin` sessions while keeping `handoff_expected = false`
  for staff sessions. (Since 2026-12-24 an `export_only` session expects one too: KyIdentity hands it
  the existing key, `delivered` stays false, and it only reads.)
  - **Current KyIdentity blocker (verified on `KyIdentity-server` `origin/master`).** Today
    KyIdentity rejects every account whose `users.role != 'user'` across all four keyring gates:
    `internal/store/keyring.go:135-139` (`keyringPrincipalSQL`: `u.role='user' AND o.kind IN
    ('default','customer') AND NOT s.export_only`), `internal/api/keyring.go:57`
    (`/api/user/keyring/*`), `internal/api/keyring_handoff.go:43` (`loadKeyringHandoff`, covering
    `GET …/handoff/{id}`, `POST …/complete`, `POST …/provision-app`, `DELETE …/handoff/{id}`), and
    `web/src/components/Settings.tsx:20,26` (`Settings → Suite keyring`). At `/oauth/authorize`
    (`internal/api/oauth_handlers.go:240-250`), `KeyringStatus` returns `ErrKeyringDenied`, so
    KyIdentity skips `/keyring-handoff` and mints a code with `delivered: false` and no `#kh=`.
    `docs/KEYRING.md:155,234` and keyring spec §1.2 item 3 also exclude administrators. Without a
    narrowly scoped KyIdentity change, dedicated `role = 'admin'` Calendar admins cannot provision a
    keyring or reach `delivered == true`, making `admin-signed` flows unusable. (Note: under tenancy
    decision D8, `internal/store/tenancy.go:236` currently keeps hosted customer-org rows at
    `users.role = 'user'` while `default` orgs allow `users.role = 'admin'`; the path below makes
    `kycalendar.admin` work cleanly under both without weakening staff or cross-app boundaries.)
  - **Narrowly scoped Calendar-admin keyring path (work item K1b in `KyIdentity-server`).**
    KyIdentity opens keyring operations to a `users.role = 'admin'` account **if and only if ALL of
    the following hold**, enforced server-side in both SQL and handlers:
    1. **Non-staff org:** `orgs.status = 'active'` and `orgs.kind IN ('default', 'customer')`.
       **`orgs.kind = 'staff'` is strictly excluded** regardless of `users.role` or any app role.
    2. **Non-export, live MFA session:** active user (`status = 'active'`, `NOT pending`,
       `NOT password_change_required`, not expired), MFA satisfied, and **`NOT sessions.export_only`**
       (**export-only sessions stay strictly excluded**).
    3. **Exact `kycalendar.admin` role + app access:** the user holds the exact `kycalendar.admin`
       app role (direct or via live group assignment, matching `appClaimsTx` at
       `internal/store/app_roles.go:416`) **and** `effective_app_access` (`ClientAccessAllowed`) for
       `client_id = 'kycalendar'`. A `role = 'admin'` account without `kycalendar.admin` (e.g., a
       KyIdentity-only admin or `kypost.admin`) stays refused everywhere (`ErrKeyringDenied` / `403`).
    4. **Strict `kycalendar`-only client scope:** when `users.role = 'admin'`, `/oauth/authorize`
       with `keyring_pk`, `loadKeyringHandoff`, `POST …/provision-app`,
       `PUT /api/user/keyring/apps/{client}`, `KeyringAppKey`, and `KeyringHandoffClaim` admit
       **only `client_id = 'kycalendar'`**. Every other client (`kydrive`, `kynotes`, `kymessage`,
       `kypost`, `kyvault`, or any custom client) is refused (`403` / bypasses handoff with
       `delivered: false`, no app key written).
    5. **No bearer-token keyring access:** `GET /api/keyring/app` (`KeyringAppKeyForToken`,
       `internal/store/keyring.go:335-353`) stays restricted to `u.role = 'user'` (hosted web
       Calendar uses `#kh=` handoff only).
  - **Admin keyring provisioning and `delivered` flow (end to end):**
    1. *Keyring initialization:* dedicated admins do not run member Guided Onboarding, so on their
       first `kycalendar` sign-in with `keyring_pk`, `/oauth/authorize` routes an eligible Calendar
       admin to `/keyring-handoff?interaction=<raw>`. `GET /api/user/keyring/handoff/{id}` returns
       `keyring_version: ""`, entering `KeyringHandoff.tsx`'s existing `setup_keyring` stage
       (`KeyringHandoff.tsx:391-394`): the admin creates the keyring root, confirms the `KYR1`
       Emergency Kit, initializes `POST /api/user/keyring` with step-up (creating the device and
       recovery wrappers), and obtains the browser's `X-Ky-Keyring-Device` capability. `Settings →
       Suite keyring` (`web/src/components/Settings.tsx:20,26`) gates on a server-computed
       `keyringEligible` boolean from the session endpoint (instead of `user.role === 'user'`) so
       eligible Calendar admins can manage trusted browsers and `KYR1` recovery later while
       non-Calendar admins and staff still never see it.
    2. *App-key provisioning:* `POST /api/user/keyring/handoff/{id}/provision-app` inserts the
       `kycalendar` v1 app key (`key_version = 1`, insert-only, never overwrites/rotates/un-revokes,
       requires `X-Ky-Keyring-Device` or a single-use step-up grant, audited as
       `keyring.app_key_provisioned`), gated on `client_id == "kycalendar"` when `role = 'admin'`.
    3. *`delivered` proof:* `POST /api/user/keyring/handoff/{id}/complete` runs the unchanged
       `KeyringDeliveryEvidence` (valid `X-Ky-Keyring-Device` capability for an active device
       wrapper, or a single-use step-up grant bound to that exact route) and `KeyringHandoffClaim`
       (requiring a live, unrevoked `kycalendar` app key). Only when both hold does KyIdentity write
       `keyring_delivered = true` on the authorization code row and emit `delivered: true` in the ID
       token; *Continue without encryption key* or missing evidence always sets `delivered: false`.
- **Tests (K1b in `KyIdentity-server`; W1 and W3 in `KyCalendar`, each with revert proof):**
  - *KyIdentity (K1b):*
    1. **Eligible Calendar admin full lifecycle:** a non-staff `role = 'admin'` account with
       `kycalendar.admin` + `ClientAccessAllowed("kycalendar")` starts `/oauth/authorize` with
       `keyring_pk`, reaches `/keyring-handoff`, initializes its keyring (`POST /api/user/keyring`,
       device + `KYR1` recovery wrapper), provisions the `kycalendar` v1 app key
       (`POST …/provision-app`, audited `keyring.app_key_provisioned`), completes handoff with
       `X-Ky-Keyring-Device`, and exchanges the code for an ID token with
       `keyring_handoff.delivered == true` and `key_version == 1`. Fails with the `role = 'admin'`
       exception reverted.
    2. **Server-derived `delivered == false`:** the same admin choosing *Continue without encryption
       key* (no device capability, no step-up) or sending a forged `delivered: true` gets
       `delivered: false`; `provision-app` without capability or step-up returns `403`. Fails with
       `KeyringDeliveryEvidence` reverted.
    3. **Cross-app isolation (`client_id != 'kycalendar'` refused):** the same `role = 'admin'`
       Calendar admin calling `/oauth/authorize` with `keyring_pk`, `/keyring-handoff/*`,
       `provision-app`, or `PUT /api/user/keyring/apps/{client}` for `kydrive`, `kynotes`,
       `kymessage`, `kypost` or `kyvault` is refused (`403` / skips handoff with `delivered: false`,
       no app key written). Fails with the `client_id == "kycalendar"` check reverted.
    4. **Non-Calendar admin refused:** a `role = 'admin'` account without `kycalendar.admin` (global
       admin only, or `kypost.admin`) is refused (`403`) on `/api/user/keyring*`,
       `/keyring-handoff/*`, and `/oauth/authorize` with `keyring_pk` even for `kycalendar`.
    5. **Staff org excluded:** any account in `orgs.kind = 'staff'` (`role = 'admin'` or `'user'`,
       even if given a `kycalendar.admin` role row) is refused (`403` / skips handoff with
       `delivered: false`) on every keyring and handoff route. Fails if `o.kind IN ('default','customer')`
       is widened.
    6. **Export-only session excluded:** a Calendar admin (or member) with `sessions.export_only =
       true` is refused (`403` / skips handoff with `delivered: false`) on every Calendar keyring and
       handoff route. Fails if `NOT s.export_only` is removed.
    7. **Bearer-token endpoint excluded:** a `role = 'admin'` Calendar admin calling
       `GET /api/keyring/app` with a bearer access token returns `403`.
    8. **Role revocation:** removing `kycalendar.admin` from the `role = 'admin'` user immediately
       causes subsequent keyring and handoff calls to return `403`.
  - *Calendar (W1, W3):*
    9. An admin enrolls signing-only: slot, bundle, device `add`, no calendar records, and the
       identity key is gone afterwards.
    10. An admin batch with a calendar `create` is refused (`4xx`).
    11. An admin session with a forged client-sent `delivered: true`, or after *Continue without
        encryption key*, gets `403` on `/enroll` (no `enrollment_cap` minted) and signs nothing
        (non-key admin pages remain accessible); fails with the `delivered` check reverted.
    12. A signed genesis and a signed `admin-signed` approval from the admin's web device verify in
        Go (`internal/contentkey` chain verifier).
    13. Staff and export-only sessions get `handoff_expected = false`, no enrollment and no E2EE
        surfaces.

### 1.4 Unlock: cached KEK, not a fresh sign-in (decided, Q2)

Two options, as the brief asked.

| | Cached KEK (Drive, Notes, Chat; decided, Q2) | Fresh sign-in each session |
|---|---|---|
| UX | A reload opens the calendar with no KyIdentity call. | Every reload and tab restarts SSO with `keyring_pk`. |
| Exposure | A non-extractable `CryptoKey` stays in IndexedDB until sign-out, back-channel logout or a scope change (§1.4, §1.5). Modified web code can use it while a session is open (accepted, keyring spec §5.1). | No key at rest, but every page load asks KyIdentity, and a KyIdentity outage locks all Calendar users. |
| Fit | Identical to the other four apps; one helper (`@busnes/ky-ui/keyring`). | A fifth behaviour; fails §1.5 "KyIdentity unreachable" for everyone. |

**Decided (Q2): the cached KEK.** On reload the client loads the KEK, `GET`s the `keyring` slot,
opens the account key into WebAssembly memory only (no raw bytes in web storage), and zeroes the
buffer on sign-out.

**Cross-tab sign-out and revocation wipe (`BroadcastChannel` + revocation epoch + session-check
fallback, CW4):** deleting IndexedDB in one tab does **not** drop live `CryptoKey` or Wasm-key
references already held in memory by other open tabs. Therefore every hosted tab participates in a
same-origin cross-tab wipe protocol alongside the server session check:

- **Initiating tab wipes at once and broadcasts:** on user sign-out, scope change, `401
  session_revoked`, or a revoked session-check result, the tab immediately drops its in-memory
  `CryptoKey` reference, zeroes and clears its Wasm key store (device keys, account key, calendar
  keys), clears IndexedDB `ky-calendar-keyring` (and any IndexedDB search index if ever added;
  client search is not launch scope), and transitions to the locked/signed-out state. In the same
  step it **advances a secret-free cross-tab revocation epoch** in `localStorage`
  (`ky-calendar-revocation-epoch`, a monotonic integer counter carrying no key material and no user
  identifiers) **and** posts `{ type: "wipe", epoch }` on same-origin
  `BroadcastChannel("ky-calendar-session")` (when supported).
- **Sibling tabs wipe immediately on signal:** every open same-origin tab subscribes to both
  `BroadcastChannel("ky-calendar-session")` and the `window` `storage` event for
  `ky-calendar-revocation-epoch`. On receiving a `wipe` message or observing an epoch change (or
  `event.key === null` storage clear), the tab **immediately** drops its live `CryptoKey` reference,
  zeroes and clears its Wasm key store, and transitions to the locked/signed-out UI — **without
  waiting for its 60-second session check**.
- **Pre-operation and wake epoch guard (closes missed broadcasts):** on unlock, each tab records the
  current `ky-calendar-revocation-epoch` in page memory. Before every E2EE operation (sealing,
  signing, share, upload, key operation) and on `visibilitychange` / `focus`, the tab compares its
  recorded epoch against `localStorage` (and confirms the cached KEK still exists in IndexedDB). If
  the epoch advanced or storage was cleared/unavailable, the tab wipes immediately and refuses the
  operation.
- **Remote revocation / back-channel logout fallback:** the server cannot reach into an open
  browser: back-channel logout (`handleBackchannelLogout`, `server.go:340`) revokes the server
  session and causes subsequent authenticated calls to return `401 session_revoked`. Every
  authenticated call returning `401 session_revoked` and the periodic **session check** (`GET
  /api/auth/session`, at most every 60 seconds while the page is visible, on `visibilitychange` and
  on `focus`) trigger the local wipe **and** advance the cross-tab revocation epoch + broadcast
  `wipe`, so the first tab that learns of revocation wipes every sibling tab in the same browser
  immediately.
- **A restore of KyIdentity is the exception:** it ends every login, and with KyIdentity's own keyring
  lost the browser may hold the last key that opens the account's stored copy. On `403
  session_restored`, also from `/api/auth/me`, a tab drops its live keys and locks, but keeps
  `ky-calendar-keyring`, the epoch and the other tabs, which each ask for themselves. The next
  sign-in opens with the kept key and offers to store the copy again; if it is somebody else's, a
  member or an administrator, the key goes. Once the login has ended for any other reason too, the
  server answers `session_revoked` and the key goes.
- **Until wiped, E2EE operations fail closed:** each sealing, signing, share, upload and key
  operation still requires a session check no older than 60 seconds; when the check cannot reach the
  server it fails closed (the operation is refused, nothing is sent). Reading what is already
  decrypted on screen is not blocked. The server also refuses every E2EE route for a revoked session.
- **Multi-tab real-browser test (W3 and W6, Chromium Playwright, with revert proof):** open Tab A
  and Tab B in the same browser context, both unlocked with live `CryptoKey` and Wasm keys loaded.
  Sign out in Tab A (and in a second case, trigger `401 session_revoked` in Tab A after back-channel
  logout) while blocking Tab B's network requests so Tab B cannot rely on its own 60 s session
  check. Assert Tab B immediately drops its live `CryptoKey` and Wasm keys, refuses any subsequent
  seal/sign/share operation, and transitions to the locked/signed-out UI. Also test a missed
  `BroadcastChannel` message: Tab B still detects the incremented revocation epoch on
  `visibilitychange` or its next E2EE operation and wipes immediately. **Revert proof:** removing
  the `BroadcastChannel` / revocation-epoch listener causes the multi-tab test to fail (Tab B
  retains live Wasm keys until its next session check).
- **Residual (disclosed):** an offline or suspended tab that never hears the broadcast or `storage`
  event (or an offline tab after a remote back-channel logout from another device) keeps its live
  in-memory keys until it wakes, attempts an E2EE operation (caught by the epoch guard and 60 s
  fail-closed check), reconnects, or closes; the window is bounded by the browser's own lifetime,
  not by the server.
- **Owner of the work:** the client wipe, cross-tab revocation epoch / `BroadcastChannel`, session
  check, operation block and multi-tab real-browser test are **W3** (and verified end-to-end in
  **W6**). W1 only revokes the server session on back-channel logout and returns `401
  session_revoked`. A cached KEK with no server slot shows the retry path (§1.2 `Retry`), never a
  silent re-enroll.

### 1.5 Recovery

Browser B with empty storage signs in, unlocks once with `KYR1` at KyIdentity, gets `#kh=` and opens
the same `keyring` slot (§3.1). Calendar has no recovery UI of its own. A user who loses the kit and
every trusted browser is locked out permanently (§1.5; owner, 9 Dec). The Calendar sign-in screen
for a locked account says so in one sentence and links to the Suite keyring settings.

## 2. Launch scope of the web client

### 2.1 In launch scope

The web client is what a hosted user needs to use Calendar, with the E2EE spec's guarantees:

1. **Enrollment** on the keyring (§1.3), including the first bundle, the personal calendar and
   task list, the pin store and the safety-number display of the account's own identity.
2. **Unlock** from the cached KEK (§1.4).
3. **Sealing and opening events and tasks:** split into skeleton and content, seal under the
   calendar key, open on read, merge and fold exactly as `internal/contentkey` and
   `internal/skeleton` do (EE5), through the sealed sync API (EE13). Recurrence, alarms and
   attendee parameters ride the existing format; no format changes.
4. **Sharing (P4):** direct shares and group grants through the keyring-held web signer (Q1 = W,
   §2.4), receiving shares, pending shares, the key-change block and the signed rosters the UI can
   sign, with safety numbers on every contact and member page.
5. **Scheduling and invites (P5, P6):** the client planner of EE8 (`internal/clientitip`), the
   inbox and envelopes, replies, external iMIP through the outbox to KyPost (EE10) with the pinned
   KyPost key carried in the bundle (the web pin is only as trustworthy as the served bundle, E2EE
   spec Launch trust), and the booking page sealing in the visitor's browser (`internal/clientbooking`,
   EE14; claim: protection from data theft only).
6. **Safety numbers and the key-change block (Launch trust):** show, compare optionally, block sharing,
   roster signing and inbox sealing on a pinned-key change, display keeps working.
7. **The notice, SRI, `Integrity-Policy`, CSP and the Wasm hash pin** (§3).
8. **Org admin surfaces that touch keys:** the org root genesis and the `admin-signed` approval
   dialog (EE7, EE22) for Business admins (an admin holds no calendars but signs roster endings),
   through K1b and the signing-only enrollment of §1.3a (decided in launch scope, Q8 = yes, 11 Dec).

### 2.2 Not launch scope

| P7 item or other | Why it can wait |
|---|---|
| **Client search** (EE16, IndexedDB index) | Free/busy, booking availability and room conflicts read skeletons on the server and keep working. Title search is a convenience, and a search index adds a second key store to wipe. |
| **Local MCP** and bots (EE11) | The bridge hosts it; hosted has no server-side MCP that reads content. |
| **The native bridge** (EE12) and CalDAV | Desktop calendar apps stay unsupported on hosted at launch. The hosted mux has no CalDAV (EE1). |
| **Android app, iPhone app** (EE11) | Web on phones is the launch answer (owner, 29 Nov). |
| **Verified-client features** (first-verified-client identity reset, default `web-keyring` revocation, fresh-key web-signing restore, device add by SAS, `revoke`, compromise recovery, identity-key rotation) | Deferred to the verified-client spec (§2.5); must be designed, councilled and built before any verified (non-web) Calendar client ships. |
| **Passkey PRF and recovery-code UI** | Dropped for hosted (§1.2); the self-hosted web client is deferred after hosted (Q5). |
| **Two-way outside-calendar sync** | Out of scope for launch (E2EE spec, 5 Dec). Feeds (EE15) stay server-side. |

### 2.3 The sharing question: web signing at launch (Q1 — decided W, reset deferred)

The E2EE spec says an unverified web session "never holds the identity key or a device signing key"
and "can't sign roster, grant, device-list, `create`, `share` or `rotate` records" (EE11, EE18).
Krotri Verify, the thing that makes the web a verified client, ships **after** launch (9 Dec). The
bridge and the Android app are not launch scope. So **without amending EE18, no hosted client at
launch could sign a grant, a roster entry or a `share`**:

- Q1 option **A** (rejected): keep EE18 as written — launch Calendar as a personal, sealed calendar
  with inbound scheduling only, with no outbound sharing, no group calendars and no `admin-signed`
  approvals. Rejected because it contradicts the 3 Dec decision that sharing (CE5) ships at launch.
- Q1 option **W, with the reset deferred** (**decided by the owner on 11 Dec 2026**, §6): the web
  keeps one keyring-held device key pair wrapped under the keyring KEK so hosted web signs shares
  and rosters at launch (§2.4), accepting the same trade Chat accepted on 8 Dec ("a compromised
  `id.krotri.app` bundle can … sign as the user in Chat and add trusted devices without warning").
  The first-verified-client identity reset, default web-signer revocation, `verified_client_reset`
  grant and fresh-key restore leave launch scope and move to the deferred verified-client spec
  (§2.5).

### 2.4 Option W (decided): a keyring-held web device (amendment to EE8, EE11, EE18, EE22)

Under the owner's 11 Dec decision (**Q1 = W, reset deferred**), the launch changes to the E2EE spec
are:

- **One logical web device per account.** At enrollment the client also generates a device X-Wing
  key and a device signing key (hybrid, EE20) and seals both in the `keyring/1` envelope next to the
  slot seed (§1.1). Every browser the user trusts unwraps the same device keys through the keyring,
  so there is no per-browser device and no SAS between two browsers.
- **Why one device, and what that costs (item 3 of Daybreak's round 1).** Because every browser holds
  the identical signer, "this browser sent it" cannot be told from "another browser sent it". EE8's
  rule is that **only the sending device completes a skeleton-only message**, from its own local
  record of the content. Two ways to keep that rule were weighed:
  - **(a) Per browser keys:** each browser makes its own device and signing key, enrolled as its own
    device. It keeps the rule, but needs an admission path that no verified device is there to run
    (an existing browser must approve each new one, and with every browser lost only a shared
    admission key can; that key is a second shared signer), a local content record per browser (a new
    key store to wipe), and a device-chain write at every browser change.
  - **(b) Forbid `web-keyring` completions (decided, Q9 = no).** A message a `web-keyring` device sends
    is **never completed**: it is a *signed*, skeleton-only message that stays so, and when the
    recipient has enrolled, the user approves and sends a **new message** (EE8 already says this for
    a web session's message: "the client never completes … after the user approves the copy's …
    sends a new message"). A recipient's client refuses a `completes` envelope whose signer is a
    `web-keyring` device. Nothing is stored locally and no admission path exists.
  **(b) is selected (Q9 = no):** it removes the shared-signer ambiguity by deleting the operation,
  adds no key store, and the cost is one extra confirm for an invitee who enrolls late. Per-browser
  keys can be added after launch with Krotri Verify. Tests: a second browser (same keys) cannot
  complete a skeleton-only message (the envelope is refused); a `web-keyring` device's own
  `completes` is refused; both fail with the refusal reverted.
- **The device chain's first `add` (server-pinned hosted bootstrap, §1.3 step 5)** names the web
  device with client kind `web-keyring`, signed by the enrollment identity key and named in the
  first bundle. Because subsequent server and verifier checks trust the stored `client kind`, the
  server **never trusts the client's choice of bootstrap topology**: hosted enrollment
  (`POST /api/e2ee/v1/accounts/me/enroll`) must contain **exactly one `web-keyring` device, one
  `keyring` slot, no `device` slot, and a first bundle referencing that exact `web-keyring` device
  record**, and every other state-changing `/api/e2ee/v1/` route (including `chains/pins`,
  `chains/{bundle,device,slot}`, `slots/{slotId}`, sealed calendar creation, and all other
  mutations) is centrally refused (`403`) on un-enrolled hosted accounts. Every other bootstrap
  topology (e.g. an ordinary
  verified client kind or a `device` slot) is rejected server-side (`4xx`) with zero rows
  committed. The identity key is **still erased** at the end of enrollment and never sealed to the
  keyring slot.
- **What a `web-keyring` device may sign:** `grant`, `revoke`, roster `add`/`remove`, `share`,
  `rotate`, calendar `create`, org-root `genesis` and `admin-signed` approvals (§1.3a), envelopes
  and replies (never completions, above), and pin-store deltas (`pins` chain). **What it may not:**
  anything that needs the identity key or a verified device — new bundles (`bundle` chain), new key
  versions of the account or inbox key, previous-key history records (`previous-key` /
  `account_previous_keys`), device `add`/`revoke`/`re-anchor` (`device` chain), slot descriptors or
  slot-key changes (`slot` chain and `key_slots` key/wrap/kind changes), identity reset
  (`/accounts/me/reset`), compromise recovery, and any `policy`, `add-admin`, `remove-admin` or
  `re-root` org-root record. Those wait for a verified client.
- **Server-side capability matrix and verifier enforcement by signer `client kind` (CW5, W1).**
  `web-keyring` is **not** an ordinary active device. Leaving `internal/api/e2ee_auth.go`,
  `internal/api/e2ee_chains.go` and `internal/contentkey` unchanged would treat a valid
  `web-keyring` `X-Ky-Device-Proof` as a verified device proof, letting a compromised web session
  append to `bundle`/`device`/`slot` (`e2ee_chains.go:220`), mark devices revoked
  (`e2ee_chains.go:268-295`), overwrite `account_previous_keys` via
  `PUT /api/e2ee/v1/accounts/me/previous-keys/{version}` (`e2ee_chains.go:547`) or piggybacked
  `e2eeAppendChainRequest` fields (`e2ee_chains.go:92,98,99`), submit
  `policy`/`add-admin`/`remove-admin`/`re-root` on `/api/e2ee/v1/org/root`
  (`e2ee_chains.go:671`), or run `/api/e2ee/v1/accounts/me/reset` (`e2ee_chains.go:333`) to install
  an attacker's independent device. Therefore **both** the server and the chain verifiers enforce
  signer-kind capability limits across every `/api/e2ee/v1/` write route (`e2ee_sync.go:29-65`):
  1. `verifyDeviceProof` (`internal/api/e2ee_auth.go:123`) resolves and attaches `(devID, clientKind)`
     from the verified device chain (never from client headers/body).
  2. **Server-side capability matrix (enforced before touching any chain head, `revoked_devices`,
     or key-history row):**
     - **Central hosted pre-enrollment gate & read-only `GET /api/calendars`:** before any handler
       runs on any state-changing `/api/e2ee/v1/` route other than
       `POST /api/e2ee/v1/accounts/me/enroll`, reject un-enrolled hosted accounts (`403
       enrollment_required`, covering `chains/pins`, `chains/{bundle,device,slot}`,
       `slots/{slotId}`, `previous-keys`, `org/root`, `reset`, sealed calendar creation, objects,
       outbox, inbox, and shares, §1.3 step 5). Hosted `GET /api/calendars`
       (`internal/api/calendars.go:68`) never calls `scheduling.EnsureDefault` (strictly read-only
       or `403 enrollment_required` before enrollment), and non-E2EE hosted routes in
       `hostedRouteAllowlist` write no enrollment-owned rows for un-enrolled accounts.
     - `POST /api/e2ee/v1/accounts/me/chains/{kind}` (`e2ee_chains.go:220`): once enrolled, when
       `clientKind == "web-keyring"`, allow `kind == "pins"` only; refuse `bundle`, `device` and
       `slot` with `403 web_keyring_forbidden` (and never call `MarkDeviceRevoked`).
     - `PUT /api/e2ee/v1/accounts/me/previous-keys/{version}` (`e2ee_chains.go:547`): **always
       refuse `web-keyring` device proofs** (`403 web_keyring_forbidden`) before any mutation.
       Furthermore, make existing `account_previous_keys` rows **immutable / idempotent-only** in
       `PutAccountPreviousKey`: re-putting byte-identical `(sealed_seed, record)` is a no-op `200`,
       and any conflicting overwrite returns `409 Conflict` without modifying the stored row.
     - **No piggybacked account-key/slot/previous-key mutations on any chain append:** across every
       route accepting `e2eeAppendChainRequest` (`accounts/me/chains/{kind}`, `org/root`,
       `calendars/{id}/chains/{kind}`, `groups/{id}/chains/{kind}`), reject any request carrying
       non-empty `account_key`, `slot_upserts` or `previous_key` (`e2ee_chains.go:92,98,99`) with
       `403 web_keyring_forbidden` when `clientKind == "web-keyring"`.
     - `PUT/DELETE /api/e2ee/v1/accounts/me/slots/{slotId}` (`e2ee_chains.go:469`): in hosted
       multi-tenant mode, **always refuse `web-keyring` device proofs** (`403
       web_keyring_forbidden`) and refuse proof-less writes (`403 verified_device_required`). At
       launch, the `keyring` slot is created only through the insert-only enrollment batch (§1.3);
       any future `wrapped`-only update for fresh-key restore is deferred to §2.5.
     - `POST /api/e2ee/v1/org/root` (`e2ee_chains.go:671`): when `clientKind == "web-keyring"`,
       allow only initial `action == "genesis"` (`existing == 0`, caller holds `kycalendar.admin`);
       refuse `policy`, `add-admin`, `remove-admin`, `re-root` and any other post-genesis org-root
       record with `403 web_keyring_forbidden`.
     - `POST /api/e2ee/v1/accounts/me/reset` (`e2ee_chains.go:333`): **always refuse `web-keyring`
       device proofs** (`403 web_keyring_forbidden`) **and**, in hosted multi-tenant mode at launch,
       refuse proof-less reset calls (`403 verified_device_required`) as well — requiring a valid
       non-`web-keyring` verified device proof so no hosted web session can trigger a reset until
       the verified-client reset protocol is designed and built (§2.5). (Single-tenant behaviour is
       unchanged.)
     - `POST /api/e2ee/v1/outbox` (`e2ee_sync.go:821`): refuse `completes` envelopes signed by
       `web-keyring`.
  3. **Chain-verifier enforcement (`internal/contentkey/v2chains.go` and `v2authz.go`):** every
     Go/Wasm verifier checks the signer's `client kind` from the device chain and refuses any
     `SignerDevice` record signed by `web-keyring` on `device` (`add`/`revoke`/`re-anchor`),
     `slot`, `bundle`, `previous-key`, or org-root (`policy`/`add-admin`/`remove-admin`/`re-root`),
     as well as `completes` envelopes. Cutoff and `re-anchor` rules for allowed `web-keyring`
     records (EE17/EE21) remain unchanged, and EE18's "an unverified web session signs nothing" is
     amended to "…except the one keyring-held device, within the capability matrix above".
  4. **API verification tests (W1, with revert proof):**
     - *Capability matrix & reset-refusal test:* enroll an account with only a `web-keyring` device
       (and an admin with `web-keyring` after genesis); submit valid `X-Ky-Device-Proof` and valid
       `web-keyring` signatures to every forbidden route (`chains/bundle`, `chains/device`
       add/revoke/re-anchor, `chains/slot`, `PUT/DELETE /accounts/me/slots/{slotId}`, `org/root`
       policy/add-admin/remove-admin/re-root, `accounts/me/reset` both with `web-keyring` proof and
       proof-less, and piggybacked `account_key`/`slot_upserts`/`previous_key` on `chains/pins` or
       calendar/group appends); assert every call returns `403` with zero chain-head changes and
       zero `revoked_devices` rows.
     - *`TestWebKeyringCannotPutPreviousKey` (`internal/api`):* seed an existing
       `account_previous_keys` row, attempt `PUT /api/e2ee/v1/accounts/me/previous-keys/{version}`
       with a valid `web-keyring` proof (and verify a `web-keyring`-signed `previous-key` record is
       rejected in `internal/contentkey`), assert `403` and that the existing row remains
       byte-for-byte unchanged; also assert a conflicting overwrite by a verified device returns
       `409` while an identical re-PUT is idempotent.
     - *Hosted bootstrap pinning & pre-enrollment gate (`TestHostedPreEnrollmentWritesRequireEnrollmentCap`):*
       verify for an un-enrolled hosted account that every pre-enrollment `/api/e2ee/v1/` mutation
       route (explicitly including `chains/pins`, sealed calendar creation,
       `chains/{bundle,device,slot}`, `slots/{slotId}`, `previous-keys`, `org/root`, `reset`,
       objects, outbox, and shares) returns `403` and writes zero rows, hosted `GET /api/calendars`
       (plus non-E2EE hosted routes such as `booking-types` and `subscriptions`) creates zero
       calendar or enrollment-owned rows, and a subsequent valid atomic `/enroll` succeeds; also
       submit otherwise valid hosted enrollment batches with an ordinary client kind
       (non-`web-keyring`), with a `device` slot, with >1 device record, or with a first bundle
       referencing a different device hash, asserting `4xx` with zero slot, bundle or chain rows
       committed.
     - All three tests fail if hosted `GET /api/calendars` still calls `EnsureDefault`, or if the
       central pre-enrollment gate, hosted bootstrap pinning, `clientKind` checks, `previous-key`
       immutability, or hosted proof-less reset/slot refusal are reverted.
- **How others see it.** Every record carries the signer's client kind. A contact's client shows
  "signed from a web session" on shares and rosters, and `admin-signed` approvals show it
  beside the member. Policy (Q1 = W): such records count for TOFU pinning like any other.
- **Residual risk (accepted under Q1 = W, 11 Dec):** modified web code served from the Calendar
  origin or `id.krotri.app` can use the cached KEK to open the device keys and sign shares, rosters
  and envelopes as the user until the keyring key is revoked, with no warning. This is the keyring
  spec's §5.1 trade applied to Calendar, and was accepted for Chat. Krotri Verify (§5.5) is the
  fix and is after launch.

### 2.5 Deferred to the verified-client spec

**Owner decision (11 Dec 2026, Q1 = W with the reset deferred; CW6):** hosted Calendar launches with
the web client only. The flows below are **removed from launch scope** (no launch work item owns
them; W1, W4 and W6 do not implement or test them), and **MUST be designed, councilled and built
in a dedicated verified-client spec before any verified (non-web) Calendar client ships** (native
bridge, Android, iPhone, or Krotri Verify):

- **First-verified-client identity reset:** transitioning a hosted account whose only active signer
  is `web-keyring` to its first verified client under EE18. (At launch, hosted
  `POST /api/e2ee/v1/accounts/me/reset` fails closed with `403` for both `web-keyring` proofs and
  proof-less calls, §2.4.)
- **Default `web-keyring` revocation with cutoffs and public-key non-reuse:** revoking the launch
  `web-keyring` signer by default with cutoffs and adding no automatic same-key successor, plus
  tightening `internal/contentkey/v2chains.go` (`checkDevice`, `case "add"`) to refuse reusing any
  previously added device's X-Wing or signing public key under a new device ID.
- **Authorization of the first-verified-client reset:** replacing the dropped `verified_client_reset`
  grant draft with a complete, councilled authorization protocol.
- **Opt-in fresh-key web-signing restore:** explicit post-reset ceremony generating fresh web device
  keys, updating only the `wrapped` `keyring/1` envelope under step-up, and approving the new
  `web-keyring` device `add` + bundle on a verified client via EE18 SAS.

**Requirements raised by Daybreak council round 3 (recorded verbatim so they are not lost):**

1. **[High] (formerly l.565):** `verified_client_reset` binding: no MFA-assurance contract, no
   new-device proof of possession, not bound to the full reset digest.
2. **[High] (formerly l.572):** how a first verified client gets the account key and pin state;
   HPKE/SAS-bound transfer; new client generates the replacement identity key and authorizes the
   reset.
3. **[Medium] (formerly l.405, ownership):** the verified-client spec must assign explicit work
   items and revert-proven gate tests for every deferred flow above (including `v2chains.go`
   public-key non-reuse and fresh-key restore) and gate shipping any verified Calendar client on
   their completion.

## 3. The Wasm crypto bundle, SRI, `Integrity-Policy` and the notice

Copy KyMessages-Native #111 (and KyNotes-server #256, KyPost #872).

### 3.1 Wasm bundle

- **One Go Wasm module,** `calendar.wasm`, built from a new `cmd/calendarwasm` (`GOOS=js
  GOARCH=wasm`) linking `internal/contentkey`, `internal/skeleton`, `internal/clientitip`,
  `internal/clientbooking`, ky-primitives `hybridsig` and `xwing`. It exposes the X-Wing
  `generate`/`open` pair the keyring helper wants (`XWingAdapter`) plus the E2EE calls. One
  download, not a second Wasm beside `pqc.wasm` (the keyring spec §6.1's "no second WASM download").
  Go's `wasm_exec.js` is inlined into the entry script so it carries no file of its own.
  Unverified: the module size (a Go Wasm with these packages is likely several MB; W2 measures it
  and reports gzip and brotli sizes, and `-ldflags="-s -w"` plus `wasm-opt` if it helps).
- **Hash-pinned (as #111):** the Krotri build writes the SHA-384 of `calendar.wasm` into the single
  SRI-hashed entry script (`assetPin.ts`). The loader fetches the bytes, checks the hash, then
  `WebAssembly.instantiate`s those exact bytes. A mismatch is `PQCUnavailable`: sign-in does not
  start and no key loads. Other builds carry no pin.
- **Reproducible:** the pinned hash is for a byte-identical build. The committed `web/hosted/dist`
  must rebuild exactly (Go version pinned by `go.mod`, `-trimpath`, `-buildvcs=false`) and CI's
  "Committed web/dist and web/hosted/dist match source" step (`ci.yml:291-294`) covers it. A
  non-reproducible Wasm fails that step, which is the intended alarm. Rebuild with the Node
  version CI uses (`NODE_VERSION: "26"`, `ci.yml:24`; locally Node 26.14.x from
  `~/.local/share/ky-toolchains`).

### 3.2 SRI and `Integrity-Policy`

- The Krotri build's Vite config hashes every `<script>` and stylesheet in `index.html` with SHA-384
  and writes `integrity=` and `crossorigin=anonymous` (the `ky-sri` plugin from #111/#256), builds
  one entry script with `inlineDynamicImports` (a dynamic chunk cannot carry SRI under this policy;
  the hosted bundle grows, an accepted trade in #111 and #256), and loads no worker or chunk file.
- **No service worker on the hosted build (CW7).** Today the production entry registers `/sw.js`
  (`web/src/main.tsx:11-13`), and `web/public/sw.js` calls `self.skipWaiting()` and
  `self.clients.claim()` while serving `/assets/*` cache-first. A service worker is code outside the
  page's SRI that controls later HTML and asset responses, so a tampered or stale worker defeats the
  integrity boundary and can intercept `calendar.wasm` or keys. Furthermore, under the Service
  Workers specification, calling `registration.unregister()` **does not release
  `navigator.serviceWorker.controller` on the currently open document**: a `clients.claim()` worker
  keeps intercepting fetches until a fresh top-level navigation loads an uncontrolled document.
  Therefore, for the hosted build (public and self-hosted builds are unchanged):
  1. **Compile out and stop serving:** the hosted Vite build compiles out
     `navigator.serviceWorker.register`, omits `sw.js` from `web/hosted/dist`, and the hosted server
     answers `404` (`Cache-Control: no-store`) for `/sw.js`.
  2. **Cleanup + forced top-level navigation before unlock:** on every hosted load, **before any key
     unlock, `#kh=` consumption, or `calendar.wasm` fetch/instantiation**, the entry script checks
     `navigator.serviceWorker.controller` and `await navigator.serviceWorker.getRegistrations()`. If
     `navigator.serviceWorker.controller !== null` or any registration exists:
     - **Refuse to unlock, refuse to load `calendar.wasm`, and refuse to consume `#kh=`** on the
       controlled document (if `#kh=` is present, strip it immediately via `history.replaceState`
       without reading or storing keys so sign-in restarts cleanly on an uncontrolled document).
     - Unregister every registration (`Promise.all(regs.map(r => r.unregister()))`) and delete every
       Cache Storage entry (`Promise.all((await caches.keys()).map(k => caches.delete(k)))`).
     - **Force a full top-level navigation** (`window.location.replace(cleanUrl)` — never a
       hash-only SPA route change) so the browser opens a new document with no controller. Guard the
       redirect with a single-shot `sessionStorage` flag (at most one automatic reload) to avoid
       reload loops; if `navigator.serviceWorker.controller !== null` still holds after that
       navigation, **fail closed** with a blocking screen ("Clear site data and reload to unlock")
       and **never unlock**.
  3. **Hard unlock precondition:** every unlock, handoff-consume and Wasm-load entry point enforces
     `!('serviceWorker' in navigator) || navigator.serviceWorker.controller === null` (and zero
     registrations) and refuses to proceed otherwise.
  4. **Real-browser upgrade test (Chromium Playwright, `KY_BROWSER_BRAND=krotri`, W2 and W6):**
     (a) serve a pre-upgrade fixture with legacy `web/public/sw.js` on the same origin, load `/`,
     and assert `(await navigator.serviceWorker.getRegistration())?.active?.state === 'activated'`,
     `navigator.serviceWorker.controller !== null`, and `ky-base-pwa-busnes-v3` populated with a
     sentinel `/assets/` entry; (b) swap the server to the new hosted build (`GET /sw.js` -> `404`,
     SRI `index.html` + cleanup bootstrap) and navigate to `/` (and separately to `/#kh=...`);
     (c) assert cleanup unregisters the worker, empties `caches.keys()`, and triggers a full
     top-level navigation, with **zero** unlock calls, **zero** `calendar.wasm` fetches and **zero**
     `#kh=` consumption on the pre-navigation controlled document; (d) assert on the post-navigation
     document that `navigator.serviceWorker.controller === null`,
     `(await navigator.serviceWorker.getRegistrations()).length === 0`,
     `(await caches.keys()).length === 0`, `/sw.js` is `404`, and unlock + Wasm load succeed only
     after navigation; (e) assert fail-closed behavior with no reload loop when a controller persists
     past the one forced navigation. Revert proof: removing either the forced navigation or the
     `navigator.serviceWorker.controller === null` gate causes the upgrade test to fail. W2 owns the
     implementation and unit/browser test; W6 runs it in `suite-e2e`.
- `web/embed.go` sends `Integrity-Policy: blocked-destinations=(script)` on HTML for the hosted tag
  only (public and self-hosted builds send nothing, `embed_public_test.go`).
- **CSP:** the hosted CSP needs `'wasm-unsafe-eval'` in `script-src` for `WebAssembly.instantiate`;
  nothing else loosens (no `unsafe-eval`, no `unsafe-inline` for scripts). The current policy at
  `internal/api/server.go:582` blocks Wasm. (Unverified in a browser until W2's Chromium run.)
  Add `worker-src` only if a worker is ever needed; none is at launch.
- **Stylesheets** carry `integrity` too; `style-src 'unsafe-inline'` stays as today (CSS cannot run
  code), and is not widened.

### 3.3 The notice

**Replaced on 27 Dec 2026 (owner decision).** No page shows this notice any more. Settings → Account
says in plain words what someone using the app in a browser trusts (`TRUST_TEXT`,
`web/src/brand.ts`). The design below is kept as the record.

Every page that handles keys shows **"Code not verified: you're trusting Krotri's server for this
page."** (hosted build only; the Ky build shows nothing): the locked screen, sign-in, the calendar
view, the sharing and safety-number pages, and the booking host settings. It sits in the existing
`LegalFooter` (as in #111) and is repeated under the composer-like surfaces that write sealed content.
The claim on Calendar's pages and in docs reads "verified with Krotri Verify or our apps" (E2EE
spec, Launch trust) only for Verify; until then the notice is the honest text.

## 4. How the gate flip depends on this

`sealedModeComplete` flips in sorrel's P8 PR, **last**, and that PR does not open until every item
below holds at the head it merges. It is held now (10 Dec).

**Tests that must pass (each of the keyring spec's §7 items 1 to 9 and 12 as they apply, plus Calendar's own):**

1. **No prompt on first open** on a trusted browser: SSO with `keyring_pk`, enrollment, an unlocked
   calendar with no passphrase, recovery code or banner; reload opens from the cached KEK with zero
   KyIdentity calls; `returnTo` with a fragment keeps `#kh=` and restores the fragment.
2. **Subkey never reaches the Calendar server:** a network spy from SSO start through the first
   write finds no raw subkey, no `#kh=`, no account key or device key in any URL, header, cookie,
   body or log; the stored `keyring` envelope fails under a wrong key, `org_id`, `user_id` or
   `key_version`; the cached KEK's `extractable === false`; **no key material** in `localStorage` or
   `sessionStorage` (the cross-tab revocation epoch in `localStorage` and single-shot SW-reload
   guard in `sessionStorage` carry no keys or user identifiers).
3. **Wrong client, tampered coordinates and downgrade refused** (`decrypt_failed`, `binding_expired`,
   `downgrade_refused`); no unlock.
4. **Revoked device, logout and multi-tab wipe (W3, W6):** the cached KEK and Wasm keys are gone
   after logout; **multi-tab real-browser test (§1.4):** signing out (or receiving `401
   session_revoked` after back-channel logout) in Tab A immediately bumps the `localStorage`
   revocation epoch and broadcasts `wipe` on `BroadcastChannel`, wiping Tab B's live `CryptoKey`
   and Wasm keys without waiting for Tab B's 60 s session check (asserted with Tab B's network
   blocked, plus a missed-broadcast test caught by the epoch check on `visibilitychange`/next E2EE
   op, failing if the `BroadcastChannel` / epoch listener is reverted); after back-channel logout,
   an open browser wipes on its next authenticated call or session check (no later than 60 seconds,
   broadcasting to sibling tabs) and, until it does, refuses sealing, signing, sharing and upload
   when the session check cannot reach the server; and after the revoke-others sign-out (§5.4).
   Fails with the check reverted. A browser cannot be wiped by the server directly, and no test
   claims it can.
5. **Recovery through the kit:** browser A creates an event; browser B with empty storage unlocks
   once with `KYR1` and reads it; no Calendar-specific code runs.
6. **Fail closed:** KyIdentity `502` shows a retry screen, never a passphrase form, a second account
   key or an unencrypted write; *Continue without encryption key* leaves a hosted member on the
   locked gate and writes no plaintext even when the server says `handoff_expected: false` for a
   member.
7. **First write needs proven delivery and handoff-key possession (including Calendar admins, K1b +
   W1 + W3):** SSO through *Continue without encryption key*, and through a non-fresh session with
   no device wrapper and a forged client-sent `delivered: true`, claim the binding, attempt the
   enrollment batch, assert `403` (no `enrollment_cap` minted, zero rows written); the test fails
   with the `delivered` check reverted.
   **Handoff-capability binding & no step-up bypass (§1.3 step 4):**
   `TestHostedEnrollmentFreshStepUpStillRequiresEnrollmentCap` proves that a fresh step-up session
   (member or admin) with valid cookies, CSRF token, and `delivered == true` on an empty account,
   but without a valid `enrollment_cap` proof, receives `403` and writes zero rows; companion tests
   attempt enrollment with a forged proof, a valid `enrollment_cap` proof computed for a different
   `batch_digest`, and a replayed proof, asserting every attempt fails (`403`/`409`) with zero rows
   written (fails if `enrollment_cap`, `batch_digest`, or no-step-up-bypass verification is
   reverted). The same tests run for an admin session (§1.3a), plus KyIdentity K1b's tests proving
   eligible `kycalendar.admin` provisioning and `delivered == true` while excluding staff,
   export-only sessions, non-Calendar admins, bearer tokens and every `client_id != 'kycalendar'`.
8. **Single-tenant golden parity:** self-hosted setup, unlock and every existing test unchanged; the
   `keyring` kind is refused outside multi mode.
9. **Flow-start hardening:** GET start with `keyring_pk` rejected; the SPA aborts on a foreign
   authorize URL; an absolute, protocol-relative or `/\host` `returnTo` refused for keyring flows.
10. **Calendar's own:** a v2 object sealed in the browser opens in `internal/contentkey` (Go) and the
    reverse, byte for byte, with the shared vectors; the `keyring/1` slot wraps and opens through
    `@busnes/ky-ui/keyring` under `kycalendar/keyring-wrap/v1` (§1.1); an event written by browser A
    opens in browser B; a share and an invitation round-trip (Q1 = W); a safety-number change blocks
    sharing until confirmed; the server refuses an unsealed write from a hosted web session;
    `TestServerBuildOpensNoSlot` and its two siblings stay green (the web client opens the slot in
    the browser only); **rotation is forward-secure** (a leaked account key v1 does not open v2's
    wrap, §1.1); **hosted slot kinds are only `keyring` and `device`** (§1.2); **hosted bootstrap is
    server-pinned to exactly one `web-keyring` device, one `keyring` slot, no `device` slot, and a
    matching first bundle, with every other pre-enrollment E2EE mutation route (including
    `chains/pins` and sealed calendar creation) centrally gated behind `/enroll` and hosted
    `GET /api/calendars` strictly read-only (never calling `EnsureDefault`)**
    (`TestHostedPreEnrollmentWritesRequireEnrollmentCap`, rejecting ordinary client kinds, `device`
    slots, mismatched bundles and all pre-enrollment writes with `4xx` and zero rows committed,
    §1.3, §2.4); **web
    completions are refused** and **server + verifier enforce the `web-keyring` capability matrix** (rejecting
    `web-keyring` proofs/signatures on `bundle`/`device`/`slot`, `PUT/DELETE /accounts/me/slots/{slotId}`,
    `previous-keys` with immutable rows and `TestWebKeyringCannotPutPreviousKey`, piggybacked
    `account_key`/`slot_upserts`/`previous_key`, org-root `policy`/`add-admin`/`remove-admin`/`re-root`,
    and `/accounts/me/reset`, plus refusing hosted proof-less calls on `/accounts/me/reset` and
    `PUT/DELETE /accounts/me/slots/{slotId}`, §2.4); **admins enroll signing-only** (§1.3a, Q8 = yes).
    *(First-verified-client reset, default revocation and fresh-key restore are deferred to the
    verified-client spec, §2.5, and are not launch gate items.)*
11. **Supply chain and service-worker upgrade tests:** every `<script>` and stylesheet has
    `integrity`; the one script's hash equals the served bytes (`TestHostedBuildHasNoUnhashedCode`-style);
    `Integrity-Policy` is on hosted HTML and absent in public builds; `calendar.wasm` tampered by
    one byte refuses to load (reverting the hash check makes the test fail); a script without
    integrity is blocked in real Chromium (as #111's gallery run); the notice shows in the Krotri
    build and not in the Ky build; **real-browser service-worker upgrade test** (§3.2: legacy `sw.js`
    with `clients.claim()` -> cleanup + forced top-level navigation -> zero unlock/Wasm/`#kh=` on the
    controlled document -> `navigator.serviceWorker.controller === null` on the new document before
    unlock, plus stubborn-controller fail-closed check, failing if forced navigation or the
    `controller === null` gate is reverted).
12. **Mutation or revert proof** for every safety property above, recorded in each PR; anything
    not provable says "unproven" in its PR.

**Staging checks (`fsn1`, owner-supervised; Daybreak reviews the evidence):**

- Full sign-in on staging KyIdentity with a real `KYR1`: enroll, create, reload, second browser
  recovery with the kit, sign-out wipes the cache.
- Real Chromium and Firefox: the Wasm loads under the real CSP and `Integrity-Policy`; with **no
  service worker** (§3.2), upgrading a browser controlled by legacy `sw.js` cleans caches, forces a
  navigation to a `controller === null` document before unlocking, and a deploy that changes the
  bundle hash serves the new `index.html` and matching hash on the next load (W2 and W6 test it).
- A booking made on a public booking page opens in the host's web client, and the booker's manage
  link works (EE14), with the claim wording "protection from data theft only".
- The notice, SRI and `Integrity-Policy` visible on every key-handling page in the browser's
  devtools; a stripped `integrity` attribute is blocked.
- `suite-e2e` (`.github/workflows/suite-e2e.yml`) gains a Calendar leg (W6).
- Daybreak passes the built client (not just this spec), and the owner signs the residual-risk list.

Until all of this passes at one head, `sealedModeComplete` stays `false` and `TestHostedBuildRefusesWithoutE2EE`
keeps the `kyhosted` build refusing every start.

## 5. Work items, in order

Branch every item from `main`; stack only where a row says it depends on a merged row. Owner
decisions Q1–Q10 are recorded in §6 (11 Dec); no build starts before council passes this revision.

| # | Repo | Change | Size (agent days, unverified) | Depends on |
|---|---|---|---|---|
| **K1** | `KyIdentity-server` | Register `kycalendar` as a keyring app client for hosted orgs: the client row and redirect URI, `ClientAccessAllowed`, the `keyring_handoff` claim for it (`admin_handlers.go:571` and `device_handlers.go:470` already list `kycalendar`, so confirm what remains), tests per keyring spec §7 item 3. Amend keyring spec §3.2 and §6.2 (KyIdentity repo): Calendar is no longer "no launch work". | 1 to 2 | keyring spec Wave 1 (rows 1 to 3) merged (check) |
| **K1b** | `KyIdentity-server` | **Narrowly scoped Calendar-admin keyring path (§1.3a, CW3, Q8 = yes):** replace the bare `role = 'user'` gates in `internal/store/keyring.go:135-139,309-370` (`keyringPrincipalSQL`, `KeyringAppKey`, `PutKeyringAppKey`), `internal/store/keyring_delivery.go` (`KeyringDeliveryEvidence`, `KeyringHandoffClaim`, `ProvisionKeyringAppKey`), `internal/api/keyring.go:57`, `internal/api/keyring_handoff.go:43` (`loadKeyringHandoff`), and `internal/api/oauth_handlers.go:240-250` so a `role = 'admin'` account in an active `o.kind IN ('default','customer')` org (never `staff`) with `NOT s.export_only` and the exact `kycalendar.admin` app role + `effective_app_access` can initialize a keyring, provision the `kycalendar` v1 app key, and complete `/keyring-handoff` with real `delivered` evidence — **strictly for `client_id = 'kycalendar'` only**. Keep `GET /api/keyring/app` (`KeyringAppKeyForToken`) restricted to `role = 'user'`. Gate `web/src/components/Settings.tsx:20,26` on a server-computed `keyringEligible` session flag. Update `docs/KEYRING.md:155,234` and keyring spec §1.2/§3.2/§6.2. Ship all 8 K1b tests with revert proof (§1.3a). (May land in the same PR as K1, branched from `master`, no deep stack.) | 1.5 to 2.5 | keyring spec Wave 1 merged (independent of W1/W2 code; required for admin staging and W6) |
| **K2** | `KyCalendar` (this repo) | **Spec fix:** E2EE spec gains the `keyring/1` slot (Summary and EE2 slot list, "Key flows", P2) and Q1 = W (§2.4, keyring-held web signer with capability matrix and forbidden web completions; first-verified-client reset deferred to the verified-client spec, §2.5). Docs-only. | 0.5 | this spec approved |
| **W1** | `KyCalendar` server | Migration (new version, SQLite and PostgreSQL; never edit a merged one): `key_slots.kind` gains `keyring`, `contentkey` slot kind and `v2records` enum; POST SSO start and GET refuses `keyring_pk`; fragment-free callback (`handoff_expected = true` for members and `kycalendar.admin`, `false` for staff and `export_only`); `keyring-binding` route returning X-Wing-sealed `enrollment_cap_sealed` (to `binding.keyring_pk`) when `delivered == true` and account has no key; `initial_key_setup` allowance unconditionally required on every hosted `POST /api/e2ee/v1/accounts/me/enroll` (no recency/step-up bypass), verifying `(enrollment_proof, enrollment_commit_sig)` over canonical `batch_digest` and consuming the allowance atomically with `/enroll` (§1.3 steps 2, 4, 5); **server-pinned hosted bootstrap topology & central pre-enrollment write gate** (exactly one `web-keyring` device, one `keyring` slot, no `device` slot, first bundle bound to that exact device record; `/enroll` verifies no enrollment-owned state already exists; every other state-changing `/api/e2ee/v1/` route — explicitly including `chains/pins`, sealed calendar creation, `chains/{bundle,device,slot}`, `slots/{slotId}`, `previous-keys`, `org/root`, `reset`, objects, outbox, inbox, and shares — centrally refused `403` for un-enrolled hosted accounts; hosted `GET /api/calendars` at `internal/api/calendars.go:68` drops `scheduling.EnsureDefault` to stay strictly read-only, and all non-E2EE routes in `hostedRouteAllowlist` audited to write zero enrollment-owned rows before enrollment, §1.3, §2.4); `keyring` refused outside multi; **multi-tenant slot-kind allowlist `keyring` and `device` only, with negative tests (§1.2)**; the slot's independent public key and signed `account-wrap` (§1.1); **server-side `clientKind` capability matrix in `e2ee_auth.go`/`e2ee_chains.go` and verifier checks in `internal/contentkey/v2chains.go`/`v2authz.go` (`web-keyring` rejected on `bundle`/`device`/`slot`, `PUT/DELETE /accounts/me/slots/{slotId}`, `PUT /accounts/me/previous-keys/{version}` with immutable/idempotent-only `account_previous_keys` rows, piggybacked `account_key`/`slot_upserts`/`previous_key`, org-root `policy`/`add-admin`/`remove-admin`/`re-root`, and `/accounts/me/reset`; hosted proof-less calls on `/accounts/me/reset` and `PUT/DELETE /accounts/me/slots/{slotId}` also refused `403`, §2.4)**; signing-only admin enrollment batch (§1.3a); back-channel logout revokes the server session and later calls return `401 session_revoked` (**no client wipe here**, that is W3). Go and server tests (including `TestWebKeyringCannotPutPreviousKey`, `TestHostedEnrollmentFreshStepUpStillRequiresEnrollmentCap`, `TestHostedPreEnrollmentWritesRequireEnrollmentCap`, hosted bootstrap pinning, ambiguous-commit atomicity, handoff-capability `batch_digest` binding, and the forbidden-action + reset-refusal API test with revert proof). *(First-verified-client reset, `verified_client_reset` grant and fresh-key restore are deferred to §2.5.)* | 4 to 5 | K1/K1b for staging only; code can start after council |
| **W2** | `KyCalendar` web | `cmd/calendarwasm`; loader and hash pin; Vite `ky-sri`, `inlineDynamicImports`; hosted build drops service-worker registration and `sw.js` (`404 no-store`), cleans old workers/caches, **forces a top-level navigation and refuses unlock/Wasm load until `navigator.serviceWorker.controller === null`**, with the real-browser upgrade test (§3.2); `Integrity-Policy` and CSP `'wasm-unsafe-eval'` in `web/embed.go` and the API headers; notice in `LegalFooter`; the committed `dist` rebuild; Chromium checks. **Independent of W1.** | 3.5 to 4.5 | none |
| **W3** | `KyCalendar` web | Keyring helper wiring (`@busnes/ky-ui/keyring`, vendored as `web/src/ky-ui` is, using `sealEnvelope`/`openEnvelope` with `app: "kycalendar"`, `purpose: "slot-seed"` -> `kycalendar/keyring-wrap/v1`, §1.1), unwrapping `enrollment_cap_sealed` in Wasm before `consumeHandoff`, attaching `(enrollment_proof, enrollment_commit_sig)` over canonical `batch_digest` to `/accounts/me/enroll` (zeroing `enrollment_cap` in `finally`), and reconciling ambiguous commit outcomes by fetching and unlocking any committed `keyring` slot with the cached KEK before retrying enrollment (§1.3), `controller === null` unlock gate (§3.2), enrollment, unlock, locked screens, sealed event and task read and write, personal calendars, safety numbers, pin store, the key-change block; **cross-tab revocation epoch (`localStorage`, secret-free) + `BroadcastChannel` wipe, pre-operation/wake epoch guard, session check, `401 session_revoked` wipe + cross-tab broadcast, E2EE operation block, and multi-tab real-browser test (§1.4)**; the signing-only admin enrollment UI (§1.3a). | 7.5 to 9.5 | W1, W2 |
| **W4** | `KyCalendar` web | Sharing and membership UI, receive shares, pending shares, `admin-signed` approvals (Q8 = yes), scheduling and invitations (P5, P6), the `web-keyring` device, and refusal of web completions (§2.4). *(First-verified-client reset, default revocation and fresh-key restore are deferred to the verified-client spec, §2.5.)* | 6.5 to 8.5 | W3 |
| **W5** | `KyCalendar` web | Booking page sealing in the visitor's browser, manage link, claims wording (Q6 = yes). | 2 to 3 | W2 (not W3) |
| **W6** | `KyCalendar` + `suite-e2e` | Real-browser e2e against the real server and a staging-like KyIdentity (the §4 list, including the multi-tab sign-out / `401` wipe test, the legacy `sw.js` upgrade test, and the Calendar-admin signing-only flow against K1b), Calendar leg in `suite-e2e`, the staging runbook. | 3 | K1b, W3 to W5 |
| **G** | `KyCalendar` | Gate flip (sorrel's P8 tail), only when §4 holds. | 0.5 | W6, P8 |

Order: K1/K1b, K2 and W2 can start together. W1 can start with K1/K1b. W3 follows W1 and W2. W4 and
W5 can run in parallel after W3 and W2. W6 and G are last. Total about 30 to 39 agent days
(revision 4 removed the deferred §2.5 reset/restore work from W1 and W4, saving about 1.5 days, and
added the cross-tab revocation epoch / `BroadcastChannel` wipe and multi-tab test to W3, adding
about 0.5 days — net -1 day vs revision 3's 31 to 40.5) (a rough guess, not measured; W3 and W4
carry the risk because they move P1 to P6's Go code into Wasm with a UI).
Each PR is under the usual two-layer stack limit and ships the keyring spec's §7 tests that apply,
with a revert run for each safety property.

## 6. Owner decisions (decided 11 Dec 2026)

All ten owner questions (Q1–Q10) were answered by the owner on 11 Dec 2026 (board post 16864):
**Q1 = W with the reset deferred**, **Q8 = yes**, and **Q2–Q10 recommended defaults accepted**.
`sealedModeComplete` stays HELD.

| # | Question | Decision (11 Dec 2026) |
|---|---|---|
| **Q1** | **Can the hosted web sign shares and rosters at launch?** EE18 says no; Verify is after launch; so without a change no hosted user can share (§2.3). | **W, with the reset deferred.** Hosted web signs shares and rosters at launch through one keyring-held `web-keyring` signer (§2.4), web completions forbidden, server + verifier capability matrix enforced, residual risk accepted as for Chat. First-verified-client identity reset, default web-signer revocation, `verified_client_reset` grant and fresh-key restore are removed from launch scope and deferred as a hard prerequisite to the verified-client spec (§2.5). |
| **Q2** | Unlock by cached KEK or fresh sign-in? | **Cached KEK** (§1.4, with cross-tab revocation epoch / `BroadcastChannel` wipe and 60 s session-check fallback). |
| **Q3** | Offer a passkey PRF unlock for hosted web after launch? | **No**; the server refuses `passkey` and `recovery` slots on hosted (§1.2); the `KYR1` kit is the recovery. |
| **Q4** | Is a hosted web client with Calendar's Wasm in one `calendar.wasm` (several MB) acceptable, rather than loading it lazily? | **Yes**, one hash-pinned module, loaded at sign-in; measure in W2 (§3.1). |
| **Q5** | Self-hosted web client: Option 2 made the one binary strictly E2EE, but nothing here builds its passkey and recovery-code web UI. Build it after hosted, as slot providers on W3? | **Yes, after hosted**, as its own spec; not a hosted gate item. (Unverified: how single-tenant web behaves today under Option 2; W3 reads it first.) |
| **Q6** | Booking pages (W5) at launch? | **Yes** (the claim is "data theft only", E2EE spec EE14). |
| **Q7** | Calendar's first-open flow when the user has no keyring yet (never onboarded)? | **Default accepted:** KyIdentity onboarding provisions the app key (keyring spec §2.1); Calendar shows the locked screen until the handoff returns a key. No Calendar-side keyring creation. Dedicated Calendar admins initialize their keyring in `/keyring-handoff` under K1b (§1.3a). |
| **Q8** | Is `admin-signed` Business approval launch scope (requiring KyIdentity K1b's narrow Calendar-admin keyring path, §1.3a)? | **Yes**, through K1b and signing-only admin enrollment (§1.3a). |
| **Q9** | Per-browser web signing keys instead of one keyring-held device (§2.4(a))? | **No** at launch; forbid web completions (§2.4(b)) and revisit with Krotri Verify. |
| **Q10** | Keyring wrap HKDF label: align to `kycalendar/keyring-wrap/v1` (matching `@busnes/ky-ui/keyring` and keyring spec §1.3) or extend the shared contract for `/v2` (§1.1)? | **`kycalendar/keyring-wrap/v1`** (CW1); zero shared-contract churn and no prior deployed v1 envelope exists. |

## Residual risks (this spec's additions)

- **Web code is server-delivered.** SRI and `Integrity-Policy` stop a script that does not match the
  hashed entry; the server that serves the hash serves the page, so the notice, not the policy,
  carries the honest claim (#111). Krotri Verify (after launch) is the fix.
- **Compromised `id.krotri.app` bundle** can derive Calendar's subkey at the next handoff (keyring
  spec §5.1), and open the account key and the web device keys. Preserved: server at rest,
  other apps' origins (independent subkeys).
- **Lost kit and every trusted browser:** permanent loss of Calendar data (§1.5, owner 9 Dec).
- **No compromise recovery from the web at launch** (§1.2); rotation is off.
- **Pin-store freshness holds within a browser session only (launch limitation, 15 Dec 2026).**
  The browser refuses a pin history older than the one it saw in the same session, and keeps its
  own unsent pins. A new session has no durable high-water mark, so it trusts the newest history
  the server serves, and an older but authentic history (for example one from before a confirmed
  key change) is not detected across sessions. A durable, account-sealed high-water mark is the
  planned fix, before verified clients ship.
- **Calendar scheduling replay (carried, owner 5 Dec 2026):** a malicious server may replay, roll
  back, withhold or reorder signed scheduling messages (E2EE spec, Residual risks); accepted.
- **Under Q1 = W (accepted 11 Dec):** the signing exposure of §2.4. All browsers share one web
  signer, so a signature cannot say which browser made it (hence no web completions). Transitioning
  from web-only signing to a first verified client (identity reset, default web-signer revocation
  and opt-in fresh-key restore) is deferred as a hard prerequisite to the verified-client spec
  (§2.5); until a verified client ships, hosted `/accounts/me/reset` fails closed and compromise
  recovery requires revoking the keyring app key.
- **Cross-tab wipe cannot reach offline or suspended tabs (§1.4):** sign-out wipes the initiating
  tab at once and notifies open same-origin tabs via `BroadcastChannel` and a secret-free
  `localStorage` revocation epoch (and any tab hitting `401 session_revoked` or a revoked session
  check broadcasts the same wipe). However, an offline or suspended tab that never hears the
  broadcast (or an offline tab after a remote back-channel logout from another device) keeps its
  live in-memory keys until it wakes, attempts an E2EE operation (caught by the epoch guard and 60 s
  fail-closed check), reconnects, or closes.
- **Wasm and dist reproducibility:** the pinned hash is only as good as the byte-identical build;
  CI's dist check is the guard.

## What this spec does not decide

- The keyring spec's Wave 1 PRs (ky-primitives `keyringhandoff`, ky-ui `keyring`, KyIdentity changes)
  are assumed merged; K1 is Calendar's registration and K1b is the narrow Calendar-admin keyring path
  in KyIdentity.
- First-verified-client identity reset, default `web-keyring` revocation, reset authorization and
  opt-in fresh-key restore (deferred as a hard prerequisite to the verified-client spec, §2.5).
- KT, Krotri Verify, native clients and `kycalendar-bridge`.
- Any content-format change (none).
- The self-hosted web client (Q5).
