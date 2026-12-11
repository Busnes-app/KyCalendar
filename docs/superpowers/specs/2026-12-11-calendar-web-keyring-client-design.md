# Hosted Calendar web client on the suite keyring, KyCalendar design

Date: 2026-12-11. **Status: draft for council; nothing here is built. Do not build until it passes
council and the owner signs off Q1 to Q9 ("Owner questions").** Author: candleberry (agent),
coordinator brief of 10 Dec 2026. Agent-written; no human has reviewed it.
**Revision 2 (10 Dec, after Daybreak's round 1, 4/10):** the keyring slot now wraps an independent
slot seed (§1.1); admins enroll signing-only (§1.3a); web completions are forbidden and a verified client
carries the web signer forward atomically (§2.4); hosted slots are only
`keyring` and `device` (§1.2); the browser wipe runs on the next authenticated call, in W3 (§1.4).

This spec closes the gap Sorrel's P8 step 0 found (board post 16491, 10 Dec). The Calendar E2EE
spec (`2026-11-29-calendar-client-e2ee-design.md`, "the E2EE spec") built the Go libraries and the
server half (P1 to P6). It never built the browser half, and it never put Calendar on the suite
keyring. The owner decided on 10 Dec ("Both in parallel") to build the web client on the keyring
while P8's export, claims and docs go ahead. **The hosted gate flip (`sealedModeComplete`,
`internal/config/hosted.go:26`) is held until this client lands and passes Daybreak and staging.**

Parent: KyIdentity `docs/superpowers/specs/2026-12-07-app-keyring-integration-design.md` ("the
keyring spec", `origin/master`). Section numbers below (§1.2, §3.2) are its.

Checked on KyCalendar `origin/main` at `cba32ac8`. "Unverified" marks a claim this spec did not
check in code or in a browser.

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
- **7 Dec, option A:** one keyring and one `KYR1` Emergency Kit for the suite, no per-app prompts.
  **There is no separate recovery-code setup for hosted users; the kit is the recovery.**
- **9 Dec:** Krotri Verify ships after launch. Launch keeps CSP, SRI, `Integrity-Policy` and the
  "Code not verified" notice on every key-handling page. Rotation is off. A user who loses the kit
  and every trusted browser loses their data (keyring spec §1.5, accepted).
- **10 Dec:** web client and P8 in parallel; gate flip held.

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
  keyring spec §1.3) over **the slot seed and, under Q1 option W, the web device keys** (§2.4), as a versioned bundle,
  and nothing else. Wrap key:
  `HKDF-SHA-256(ikm = subkey, salt = 32 zero bytes, info = "kycalendar/keyring-wrap/v2\0" ‖ org_id ‖ "\0" ‖ user_id ‖ "\0" ‖ "slot-seed" ‖ "\0" ‖ key_version)`,
  AES-256-GCM, non-extractable, AAD = the info. `key_version` is the keyring key version (1 at
  launch).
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
| `passkey` (WebAuthn PRF) | **Refused by the server on hosted.** A second web unlock secret would be a second thing to lose or to retire at compromise recovery; the kit already covers loss. Changing this needs a new owner decision and a spec amendment (Q3). | Kept. |
| `device` | Unchanged server-side and for verified clients (bridge, Android) when they ship. A verified client added later is a normal device (EE18), unlocks with its own key, and never touches the keyring. The web device (§2.4, Q1 option W) has keys but no `device` slot: it unlocks through `keyring`. | Kept. |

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
   `returnTo` with no fragment. The SPA captures and strips `#kh=`, claims the binding
   (`POST /api/auth/sso/keyring-binding`), opens `#kh=` and caches the non-extractable KEK in
   IndexedDB `ky-calendar-keyring` (§1.2, §1.4). The error table in §1.2 applies unchanged.
3. **No account key on the server** (`GET /accounts/me/slots` empty): the client enrolls (E2EE spec,
   Enrollment, web variant): it generates the account key, the identity key, the inbox key and the independent slot seed
   (§1.1); wraps the account key to the slot's public key; seals the slot seed (and the web device
   keys under Q1 W) into the `keyring/1` envelope under the KEK; signs the first bundle, slot descriptor and
   the personal calendar's and task list's `create` records and self-wraps with the enrollment
   identity key; **erases the identity key** (EE18; option W does not change this); and uploads.
4. **First-write authorization (§1.3).** The enrollment batch (step 5), whose slot is the insert-only first write, needs this. A
   stolen cookie must not install a key, so it needs either the existing step-up or the new
   **60-second single-use `initial_key_setup` allowance**, granted only when the binding was claimed
   in time, `keyring_handoff.delivered == true` (set by KyIdentity from the device capability, never
   by the browser) and the account has no key. The allowance is consumed in the transaction that
   inserts the slot. The enrollment batch (step 5) refuses any replace, rotate or delete of an existing slot without
   full step-up.
5. **Enrollment is one atomic commit.** The client signs everything first (bundle, slot descriptor,
   `create` records and self-wraps, pin store) and uploads the `keyring` slot and all of those
   artifacts in a single batch that the server commits in one transaction or not at all, like the
   reset batch of EE18. **The client erases the identity key only after the server confirms the
   commit.** Until then the artifacts and the identity key live only in the page's memory, so a
   closed tab or a failed upload leaves the server with no slot, no bundle and no records. The next
   sign-in sees an account with no key and enrolls again from scratch under a fresh allowance; no
   partial state exists to resume and no identity key has to be recovered. The batch route is a new
   `POST` under `/api/e2ee/v1/accounts/me/` (W1); it is insert-only and takes the §1.3 allowance. A
   second enrollment on an account that already has a slot is a `409`. (Unverified: whether the
   existing per-chain routes can be wrapped in one transaction; W1 decides, and if not, adds the
   batch route.) Test: kill the upload after each artifact; the server holds none, and a retry
   succeeds with no second account key.
6. `continued_without_key`, `downgrade_refused`, `binding_expired`, `seed_missing`, `decrypt_failed`,
   `rate_limited` and `storage_unavailable` behave as the §1.2 table says: a hosted member without a
   key sees the locked screen *Unlock with Krotri Account*, the app writes no plaintext, and no
   passphrase or recovery-code form exists. Staff and export-only sessions continue without E2EE surfaces. **Admins do not skip enrollment**
   (§1.3a).

### 1.3a Admins: signing-only keyring enrollment

An admin holds no calendars (EE22), but the web client must sign the org genesis, grants and roster
approvals for them (§2.1 item 8, Q8), and a signature needs a device in the admin's chain. So admins
**enroll like any account but with no calendar content** (EE22 already says an admin "enrolls like any
account, with a device and bundle but no personal calendar or task list"):

- **What key.** The same keyring enrollment as §1.3: account key, identity key (erased after commit),
  inbox key, independent slot seed, `keyring` slot and, under option W, the one `web-keyring` device
  (§2.4) added in the first bundle. The enrollment batch has **no calendar `create`, no task list and
  no self-wraps**. The server refuses a calendar or task-list create from an admin account (EE22), so
  an admin's batch that contains one is a `4xx`.
- **How authorized.** By the same first-write rule as a member (§1.3 step 4): the 60-second
  `initial_key_setup` allowance, which needs the claimed binding and `delivered == true`. Nothing is
  waived for admins. **The signing power is only what option W gives the web device** (§2.4); an admin
  who needs more (adding an admin by a `policy` record from a verified device, EE22) waits for a
  verified client. Org genesis is signed by the admin's `web-keyring` device, which amends EE22's
  "the first admin's verified client signs it" for hosted Calendar (council item).
- **How it relates to `delivered`.** `delivered` is the proof the browser really received the keyring
  handoff (KyIdentity sets it from the device capability). Admin and member are alike: **with
  `delivered == false` an admin has no key, so the admin console opens its non-key pages (users,
  billing, settings) but every signing surface (genesis, grants, roster approvals, domain list) is
  locked behind *Unlock with Krotri Account*, and the client signs nothing.** KyIdentity must issue
  `keyring_handoff` to admin sessions for `kycalendar` (K1 confirms it does).
- **Tests (W1, W3).** (1) An admin enrolls signing-only: slot, bundle, device `add`, no calendar
  records, and the identity key is gone afterwards. (2) An admin batch with a calendar `create` is
  refused. (3) An admin session with a forged client-sent `delivered: true`, or after *Continue
  without encryption key*, gets the step-up error and signs nothing; the test fails with the
  `delivered` check reverted. (4) A signed genesis and a signed `admin-signed` approval from the
  admin's web device verify in Go (`internal/contentkey` chain verifier). (5) Staff and export-only
  sessions still get no enrollment and no E2EE surfaces.

### 1.4 Unlock: cached KEK, not a fresh sign-in (recommended)

Two options, as the brief asked.

| | Cached KEK (Drive, Notes, Chat; recommended) | Fresh sign-in each session |
|---|---|---|
| UX | A reload opens the calendar with no KyIdentity call. | Every reload and tab restarts SSO with `keyring_pk`. |
| Exposure | A non-extractable `CryptoKey` stays in IndexedDB until sign-out, back-channel logout or a scope change (§1.4, §1.5). Modified web code can use it while a session is open (accepted, keyring spec §5.1). | No key at rest, but every page load asks KyIdentity, and a KyIdentity outage locks all Calendar users. |
| Fit | Identical to the other four apps; one helper (`@busnes/ky-ui/keyring`). | A fifth behaviour; fails §1.5 "KyIdentity unreachable" for everyone. |

**Recommended: the cached KEK.** On reload the client loads the KEK, `GET`s the `keyring` slot, opens
the account key into WebAssembly memory only (no raw bytes in web storage), and zeroes the buffer on
sign-out. **Sign-out wipes locally and at once.** The server cannot reach into an open browser: back-channel
logout (`handleBackchannelLogout`, `server.go:340`) can only revoke the session on the server and
mark it so the next request fails. So **the client wipes when it learns**:

- Every authenticated call that returns `401` (a new `session_revoked` code on revocation) and the
  periodic **session check** (`GET /api/auth/session`, at most every 60 seconds while the page is
  visible, on `visibilitychange` and on focus) trigger the wipe: cached KEK, Wasm key store (device
  keys, account key, calendar keys) and any IndexedDB search index (client search is not launch
  scope).
- **Until then the client blocks E2EE operations:** each sealing, signing, share, upload and key
  operation first requires a session check no older than 60 seconds; when the check cannot reach the
  server it fails closed (the operation is refused, nothing is sent). Reading what is already
  decrypted on screen is not blocked. The server also refuses every E2EE route for a revoked session.
- **Residual (disclosed):** an offline tab keeps its keys in memory until it reconnects or closes;
  the window is bounded by the browser's own lifetime, not by the server.
- **Owner of the work:** the client wipe, the session check and the operation block are **W3**.
  W1 only revokes the server session on back-channel logout and returns `401 session_revoked`. A cached KEK with no server slot shows the retry
path (§1.2 `Retry`), never a silent re-enroll.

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
4. **Sharing (P4):** direct shares and group grants as far as Q1 allows, receiving shares,
   pending shares, the key-change block and the signed rosters the UI can sign, with safety numbers
   on every contact and member page.
5. **Scheduling and invites (P5, P6):** the client planner of EE8 (`internal/clientitip`), the
   inbox and envelopes, replies, external iMIP through the outbox to KyPost (EE10) with the pinned
   KyPost key carried in the bundle (the web pin is only as trustworthy as the served bundle, E2EE
   spec Launch trust), and the booking page sealing in the visitor's browser (`internal/clientbooking`,
   EE14; claim: protection from data theft only).
6. **Safety numbers and the key-change block (Launch trust):** show, compare optionally, block sharing,
   roster signing and inbox sealing on a pinned-key change, display keeps working.
7. **The notice, SRI, `Integrity-Policy`, CSP and the Wasm hash pin** (§3).
8. **Org admin surfaces that touch keys:** the org root genesis and the `admin-signed` approval
   dialog (EE7, EE22) for Business admins (an admin holds no calendars but signs roster endings), through
   the signing-only enrollment of §1.3a. Q8 asks whether Business admin approval is launch scope;
   default yes.

### 2.2 Not launch scope

| P7 item or other | Why it can wait |
|---|---|
| **Client search** (EE16, IndexedDB index) | Free/busy, booking availability and room conflicts read skeletons on the server and keep working. Title search is a convenience, and a search index adds a second key store to wipe. |
| **Local MCP** and bots (EE11) | The bridge hosts it; hosted has no server-side MCP that reads content. |
| **The native bridge** (EE12) and CalDAV | Desktop calendar apps stay unsupported on hosted at launch. The hosted mux has no CalDAV (EE1). |
| **Android app, iPhone app** (EE11, Q7) | Web on phones is the launch answer (owner, 29 Nov). |
| **Verified-client features** (device add by SAS, `revoke`, compromise recovery, identity-key rotation) | Need a verified client or Krotri Verify (after launch). |
| **Passkey PRF and recovery-code UI** | Dropped for hosted (§1.2); the self-hosted web client is Q5. |
| **Two-way outside-calendar sync** | Out of scope for launch (E2EE spec, 5 Dec). Feeds (EE15) stay server-side. |

### 2.3 The sharing question: web cannot sign (Q1, read this first)

The E2EE spec says an unverified web session "never holds the identity key or a device signing key"
and "can't sign roster, grant, device-list, `create`, `share` or `rotate` records" (EE11, EE18).
Krotri Verify, the thing that makes the web a verified client, ships **after** launch (9 Dec). The
bridge and the Android app are not launch scope. So **at launch no hosted client can sign a grant,
a roster entry or a `share`**, which means:

- Q1 default **A** (keep EE18 as written): launch Calendar is a personal, sealed calendar with
  inbound scheduling. A user can enroll, read and write, receive invitations as unsigned messages
  marked "sent from an unverified web session" (EE8 permits them), and book through booking pages.
  **No outbound sharing, no group calendars, no `admin-signed` approvals.** This contradicts the
  3 Dec decision that CE5 is built before launch and the brief's request for sharing in the web
  client.
- Q1 option **W** (recommended; needs a spec amendment and council): the web keeps its own device keys,
  wrapped under the keyring KEK, the same trade Chat accepted on 8 Dec ("a compromised
  `id.krotri.app` bundle can … sign as the user in Chat and add trusted devices without warning").
  See §2.4.

I recommend **W** because A fails two owner decisions at launch and W's cost is exactly the risk
the owner already accepted for Chat. The recommendation is the agent's; the owner decides. If the
owner picks A, §2.1 item 4 shrinks to receiving, and W-specific text in §2.4 and the work items
(W4's web-device work) drops out.

### 2.4 Option W: a keyring-held web device (amendment to EE8, EE11, EE18, EE22)

If the owner picks W, the changes to the E2EE spec are:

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
  - **(b) Forbid `web-keyring` completions (recommended).** A message a `web-keyring` device sends
    is **never completed**: it is a *signed*, skeleton-only message that stays so, and when the
    recipient has enrolled, the user approves and sends a **new message** (EE8 already says this for
    a web session's message: "the client never completes … after the user approves the copy's …
    sends a new message"). A recipient's client refuses a `completes` envelope whose signer is a
    `web-keyring` device. Nothing is stored locally and no admission path exists.
  I recommend **(b)**: it removes the shared-signer ambiguity by deleting the operation, adds no key
  store, and the cost is one extra confirm for an invitee who enrolls late. Per-browser keys can be
  added after launch with Krotri Verify. Tests: a second browser (same keys) cannot complete a
  skeleton-only message (the envelope is refused); a `web-keyring` device's own `completes` is
  refused; both fail with the refusal reverted.
- **The device chain's first `add`** names the web device with client kind `web-keyring`, signed by
  the enrollment identity key and named in the first bundle (the existing web-enrollment path, which
  already has the identity key sign the first bundle and `create` records). The identity key is
  **still erased** at the end of enrollment and never sealed to the keyring slot.
- **What a `web-keyring` device may sign:** `grant`, `revoke`, roster `add`/`remove`, `share`,
  `rotate`, calendar `create`, org-root genesis and `admin-signed` approvals (§1.3a), envelopes and
  replies (never completions, above), and pin-store deltas. **What it may not:** anything that needs
  the identity key (new bundles, new key versions of the account or inbox key, device `add` or
  `revoke`, slot descriptor records, compromise recovery) and any `policy`, `add-admin` or
  `remove-admin` org-root record. Those wait for a verified client.
- **How others see it.** Every record carries the signer's client kind. A contact's client shows
  "signed from a web session" on shares and rosters, and `admin-signed` approvals show it
  beside the member. Policy (Q1): such records count for TOFU pinning like any other.
- **Residual risk (new, owner to accept in writing):** modified web code served from the Calendar
  origin or `id.krotri.app` can use the cached KEK to open the device keys and sign shares, rosters
  and envelopes as the user until the keyring key is revoked, with no warning. This is the keyring
  spec's §5.1 trade applied to Calendar, and was accepted for Chat. Krotri Verify (§5.5) is the
  fix and is after launch.
- **Chain core is untouched:** the records and verification rules are the same; only the set of
  devices allowed to hold a signing key grows by one kind. Council must check that "a signature
  from a `web-keyring` device is a device signature for EE17/EE21 purposes" does not open a new
  hole in the Chain core's cutoff or `re-anchor` rules, and that EE18's "an unverified web session
  signs nothing" is replaced by "…except the one keyring-held device".

### 2.5 The first verified client replaces the web signer atomically

EE18 says the account's first verified client makes a new identity key version and revokes every
earlier device with cutoffs. Applied as written, that would revoke the sole `web-keyring` device and
leave no web signer, with no replacement key, device-chain `add` or envelope update defined, so web
sharing and roster signing would stop for good. **This spec defines the replacement.** The reset
batch (EE18: one compare-and-set) gains one step for the `web-keyring` device:

1. **Default: carry forward.** In the same batch the new identity key signs a `revoke` of the web
   device's old ID with **cutoffs** (so what it signed before keeps verifying and nothing it signs
   under the old ID afterwards adds anything) and an `add` of a **successor web device**: a new
   device ID with the **same X-Wing and signing public keys**, client kind `web-keyring`. The
   private keys do not move, and the verified client never needs the keyring KEK, which it does not
   have. The bundle in the batch names the post-reset device head, which contains the successor.
2. **The browsers keep working with no action.** On the next unlock a browser reads the device chain,
   sees its device ID revoked and the successor added, and signs under the successor's ID. The
   keyring envelope is not rewritten.
3. **Opt out: end web signing.** The user may choose at the verified client *End signing from web
   sessions*. The batch then revokes the web device with cutoffs and adds no successor. Web sessions
   go back to EE18's "signs nothing" (read and write content, no shares, rosters or envelopes
   signed), and sharing and approvals use the verified client. Re-enabling a web signer is out of
   scope (after launch).
4. **Atomicity.** If the batch commits, the successor is in the chain before any browser can see the
   revoke. If it does not, nothing changed and the web device is valid.
5. **Tests (W1, W3, W4).** A web-signed `share` made before the reset verifies; a web-signed `share`
   made under the old ID after the cutoffs adds nothing; the browser signs a `share` under the
   successor ID after the reset and it verifies in Go; kill the upload after each record and the
   chain either has the whole replacement or none of it; the opt-out batch leaves a web session
   unable to sign; each fails with the successor `add` removed from the batch.
6. **Council items.** (a) That re-adding the same keys under a new device ID does not weaken the
   Chain core's cutoff rule (the old key's later signatures are valid again under the new ID, which
   is the intent). (b) EE18's reset text is amended to "revokes every earlier device with cutoffs,
   **except that a `web-keyring` device is replaced by its successor unless the user opts out**".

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
- **No service worker on the hosted build.** Today the production entry registers `/sw.js`
  (`web/src/main.tsx:11-13`), and a service worker is code outside the page's SRI that controls later
  HTML and asset responses, so a tampered one would defeat the integrity boundary and could reach
  keys in the page. The hosted build therefore **compiles the registration out and ships no `sw.js`**
  (public and self-hosted builds are unchanged). On every hosted load, **before any key unlock**, the
  entry script unregisters any existing registration and deletes its caches (which also cleans
  browsers that registered one earlier), and refuses to unlock until that finishes. Test (Chromium,
  `KY_BROWSER_BRAND=krotri`): no service worker registration controls the hosted page before unlock,
  and `/sw.js` is not served; the test fails with the registration restored. W2 owns it.
- `web/embed.go` sends `Integrity-Policy: blocked-destinations=(script)` on HTML for the hosted tag
  only (public and self-hosted builds send nothing, `embed_public_test.go`).
- **CSP:** the hosted CSP needs `'wasm-unsafe-eval'` in `script-src` for `WebAssembly.instantiate`;
  nothing else loosens (no `unsafe-eval`, no `unsafe-inline` for scripts). The current policy at
  `internal/api/server.go:582` blocks Wasm. (Unverified in a browser until W2's Chromium run.)
  Add `worker-src` only if a worker is ever needed; none is at launch.
- **Stylesheets** carry `integrity` too; `style-src 'unsafe-inline'` stays as today (CSS cannot run
  code), and is not widened.

### 3.3 The notice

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
   `key_version`; the cached KEK's `extractable === false`; nothing in `localStorage` or
   `sessionStorage`.
3. **Wrong client, tampered coordinates and downgrade refused** (`decrypt_failed`, `binding_expired`,
   `downgrade_refused`); no unlock.
4. **Revoked device and logout:** the cached KEK and Wasm keys are gone after logout; after
   back-channel logout, **an open browser wipes on its next authenticated call or session check
   (no later than 60 seconds)** and, until it does, refuses sealing, signing, sharing and upload
   when the session check cannot reach the server; and after the revoke-others sign-out (§5.4).
   Fails with the check reverted. A browser cannot be wiped by the server directly, and no test
   claims it can.
5. **Recovery through the kit:** browser A creates an event; browser B with empty storage unlocks
   once with `KYR1` and reads it; no Calendar-specific code runs.
6. **Fail closed:** KyIdentity `502` shows a retry screen, never a passphrase form, a second account
   key or an unencrypted write; *Continue without encryption key* leaves a hosted member on the
   locked gate and writes no plaintext even when the server says `handoff_expected: false` for a
   member.
7. **First write needs proven delivery:** SSO through *Continue without encryption key*, and through
   a non-fresh session with no device wrapper and a forged client-sent `delivered: true`, claim the
   binding, attempt the enrollment batch, assert the step-up error; the test fails with the
   `delivered` check reverted; the same test runs for an admin session (§1.3a).
8. **Single-tenant golden parity:** self-hosted setup, unlock and every existing test unchanged; the
   `keyring` kind is refused outside multi mode.
9. **Flow-start hardening:** GET start with `keyring_pk` rejected; the SPA aborts on a foreign
   authorize URL; an absolute, protocol-relative or `/\host` `returnTo` refused for keyring flows.
10. **Calendar's own:** a v2 object sealed in the browser opens in `internal/contentkey` (Go) and the
    reverse, byte for byte, with the shared vectors; an event written by browser A opens in browser
    B; a share and an invitation round-trip (per Q1); a safety-number change blocks sharing until
    confirmed; the server refuses an unsealed write from a hosted web session; `TestServerBuildOpensNoSlot`
    and its two siblings stay green (the web client opens the slot in the browser only); **rotation is
    forward-secure** (a leaked account key v1 does not open v2's wrap, §1.1); **hosted slot kinds are
    only `keyring` and `device`** (§1.2); **web completions are refused** and **the first verified
    client replaces the web signer atomically** (§2.4, §2.5); **admins enroll signing-only** (§1.3a).
11. **Supply chain tests:** every `<script>` and stylesheet has `integrity`; the one script's hash
    equals the served bytes (`TestHostedBuildHasNoUnhashedCode`-style); `Integrity-Policy` is on
    hosted HTML and absent in public builds; `calendar.wasm` tampered by one byte refuses to load
    (reverting the hash check makes the test fail); a script without integrity is blocked in real
    Chromium (as #111's gallery run); the notice shows in the Krotri build and not in the Ky build.
12. **Mutation or revert proof** for every safety property above, recorded in each PR; anything
    not provable says "unproven" in its PR.

**Staging checks (`fsn1`, owner-supervised; Daybreak reviews the evidence):**

- Full sign-in on staging KyIdentity with a real `KYR1`: enroll, create, reload, second browser
  recovery with the kit, sign-out wipes the cache.
- Real Chromium and Firefox: the Wasm loads under the real CSP and `Integrity-Policy`; with **no service worker** (§3.2), a deploy that changes the bundle hash serves the new
  `index.html` and matching hash on the next load (W2 tests it).
- A booking made on a public booking page opens in the host's web client, and the booker's manage
  link works (EE14), with the claim wording "protection from data theft only".
- The notice, SRI and `Integrity-Policy` visible on every key-handling page in the browser's
  devtools; a stripped `integrity` attribute is blocked.
- `suite-e2e` (`.github/workflows/suite-e2e.yml`) gains a Calendar leg (W6).
- Daybreak passes the built client (not just this spec), and the owner signs the residual-risk list.

Until all of this passes at one head, `sealedModeComplete` stays `false` and `TestHostedBuildRefusesWithoutE2EE`
keeps the `kyhosted` build refusing every start.

## 5. Work items, in order

Branch every item from `main`; stack only where a row says it depends on a merged row. No build
starts before council and the owner sign-off.

| # | Repo | Change | Size (agent days, unverified) | Depends on |
|---|---|---|---|---|
| **K1** | `KyIdentity-server` | Register `kycalendar` as a keyring app client for hosted orgs: the client row and redirect URI, `ClientAccessAllowed`, the `keyring_handoff` claim for it (`admin_handlers.go:567` and `device_handlers.go:470` already list `kycalendar`, so confirm what remains), tests per keyring spec §7 item 3. Amend keyring spec §3.2 and §6.2 (KyIdentity repo): Calendar is no longer "no launch work". | 1 to 2 | keyring spec Wave 1 (rows 1 to 3) merged (check) |
| **K2** | `KyCalendar` (this repo) | **Spec fix:** E2EE spec gains the `keyring/1` slot (Summary and EE2 slot list, "Key flows", P2) and Option W or A (Q1) as an amendment. Docs-only. | 0.5 | this spec approved |
| **W1** | `KyCalendar` server | Migration (new version, SQLite and PostgreSQL; never edit a merged one): `key_slots.kind` gains `keyring`, `contentkey` slot kind and `v2records` enum; POST SSO start and GET refuses `keyring_pk`; fragment-free callback; `keyring-binding` route; `initial_key_setup` allowance and the atomic, insert-only enrollment batch (slot, bundle, records, pins); `keyring` refused outside multi; **multi-tenant slot-kind allowlist `keyring` and `device` only, with negative tests (§1.2)**; the slot's independent public key and signed `account-wrap` (§1.1); signing-only admin enrollment batch (§1.3a); back-channel logout revokes the server session and later calls return `401 session_revoked` (**no client wipe here**, that is W3). Go and server tests. | 4 to 5 | K1 for staging only; code can start after sign-off |
| **W2** | `KyCalendar` web | `cmd/calendarwasm`; loader and hash pin; Vite `ky-sri`, `inlineDynamicImports`; hosted build drops service-worker registration and `sw.js` and clears old ones before unlock (§3.2); `Integrity-Policy` and CSP `'wasm-unsafe-eval'` in `web/embed.go` and the API headers; notice in `LegalFooter`; the committed `dist` rebuild; Chromium checks. **Independent of W1.** | 3 to 4 | none |
| **W3** | `KyCalendar` web | Keyring helper wiring (`@busnes/ky-ui/keyring`, vendored as `web/src/ky-ui` is), enrollment, unlock, locked screens, sealed event and task read and write, personal calendars, safety numbers, pin store, the key-change block; **the session check, the 401 wipe of the KEK, Wasm keys and IndexedDB, and the E2EE operation block (§1.4)**; the signing-only admin enrollment UI (§1.3a). | 7 to 9 | W1, W2 |
| **W4** | `KyCalendar` web | Sharing and membership UI, receive shares, pending shares, `admin-signed` approvals, scheduling and invitations (P5, P6), per Q1. If Q1 is W, include the `web-keyring` device, the refusal of web completions and the successor-device replacement tests (§2.4, §2.5; the verified-client side of §2.5 is specified here and built with the first verified client). | 7 to 9 | W3 |
| **W5** | `KyCalendar` web | Booking page sealing in the visitor's browser, manage link, claims wording. | 2 to 3 | W2 (not W3) |
| **W6** | `KyCalendar` + `suite-e2e` | Real-browser e2e against the real server and a staging-like KyIdentity (the §4 list), Calendar leg in `suite-e2e`, the staging runbook. | 3 | W3 to W5 |
| **G** | `KyCalendar` | Gate flip (sorrel's P8 tail), only when §4 holds. | 0.5 | W6, P8 |

Order: K1, K2 and W2 can start together. W1 can start with K1. W3 follows W1 and W2. W4 and W5 can run
in parallel after W3 and W2. W6 and G are last. Total about 28 to 37 agent days (revision 2 added the slot-seed and slot-allowlist work, admin enrollment, the wipe client and the replacement tests, about 3 to 4 days over revision 1's 25 to 33) (a rough guess,
not measured; W3 and W4 carry the risk because they move P1 to P6's Go code into Wasm with a UI).
Each PR is under the usual two-layer stack limit and ships the keyring spec's §7 tests that apply,
with a revert run for each safety property.

## 6. Owner questions, with recommended defaults

| # | Question | Recommended default |
|---|---|---|
| **Q1** | **Can the hosted web sign shares and rosters at launch?** EE18 says no; Verify is after launch; so without a change no hosted user can share (§2.3). A: keep EE18, launch with personal calendars and inbound scheduling only. W: one keyring-held web device that signs (§2.4), with web completions forbidden and an atomic successor at the first verified client (§2.5), residual risk accepted in writing as for Chat. | **W**, amendment and council first. If the owner prefers A, say so and drop W4's sharing. |
| **Q2** | Unlock by cached KEK or fresh sign-in? | **Cached KEK** (§1.4). |
| **Q3** | Offer a passkey PRF unlock for hosted web after launch? | **No**; the server refuses `passkey` and `recovery` slots on hosted (§1.2); the kit is the recovery. |
| **Q4** | Is a hosted web client with Calendar's Wasm in one `calendar.wasm` (several MB) acceptable, rather than loading it lazily? | **Yes**, one hash-pinned module, loaded at sign-in; measure in W2. |
| **Q5** | Self-hosted web client: Option 2 made the one binary strictly E2EE, but nothing here builds its passkey and recovery-code web UI. Build it after hosted, as slot providers on W3? | **Yes, after hosted**, as its own spec; not a hosted gate item. (Unverified: how single-tenant web behaves today under Option 2; W3 reads it first.) |
| **Q6** | Booking pages (W5) at launch? | **Yes** (the claim is "data theft only", E2EE spec EE14). |
| **Q7** | Calendar's first-open flow when the user has no keyring yet (never onboarded)? | KyIdentity onboarding provisions the app key (keyring spec §2.1); Calendar shows the locked screen until the handoff returns a key. No Calendar-side keyring creation. |
| **Q8** | Is `admin-signed` Business approval launch scope? | **Yes** if Q1 is W, through signing-only admin enrollment (§1.3a); **no** if A (admins cannot sign). |
| **Q9** | Per-browser web signing keys instead of one keyring-held device (§2.4(a))? | **No** at launch; forbid web completions (§2.4(b)) and revisit with Krotri Verify. |

## Residual risks (this spec's additions)

- **Web code is server-delivered.** SRI and `Integrity-Policy` stop a script that does not match the
  hashed entry; the server that serves the hash serves the page, so the notice, not the policy,
  carries the honest claim (#111). Krotri Verify (after launch) is the fix.
- **Compromised `id.krotri.app` bundle** can derive Calendar's subkey at the next handoff (keyring
  spec §5.1), and open the account key (and, under W, the web device keys). Preserved: server at rest,
  other apps' origins (independent subkeys).
- **Lost kit and every trusted browser:** permanent loss of Calendar data (§1.5, owner 9 Dec).
- **No compromise recovery from the web at launch** (§1.2); rotation is off.
- **Under W:** the new signing exposure of §2.4. All browsers share one web signer, so a signature cannot say which browser made it (hence no web completions). The first verified client must replace it (§2.5) or the opt-out ends web signing.
- **Wipe is on the next call, not instant (§1.4):** an offline open tab keeps its keys until it reconnects or closes.
- **Wasm and dist reproducibility:** the pinned hash is only as good as the byte-identical build;
  CI's dist check is the guard.

## What this spec does not decide

- The keyring spec's Wave 1 PRs (ky-primitives `keyringhandoff`, ky-ui `keyring`, KyIdentity changes)
  are assumed merged; K1 is only Calendar's registration.
- KT, Krotri Verify, native clients and `kycalendar-bridge`.
- Any content-format change (none).
- The self-hosted web client (Q5).
