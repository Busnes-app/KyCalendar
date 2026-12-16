# Krotri Calendar for Android, KyCalendar design

Date: 2026-12-15. **Status: revision 2, draft for review. Nothing here is built, and no app
repository exists yet. Do not build until the coordinator's review passes and the owner answers
§13.** Author: agent, for the Krotri launch coordinator. No human has reviewed the prose.

**Revision 2 (15 Dec), after the coordinator's hostile review (5/10).** The council model
declined to review, so the owner's fallback applied: a coordinator review, with the owner
deciding. The changes:

- **§4 reset design, rewritten:**
  - the outgoing web signer signs a `signer-handover` record that clients verify;
  - an account-wide reset freeze stops every write, and the compare-and-set covers every head the cutoffs name;
  - the seed-only `wrapped` blob and a new slot seed commit inside the atomic batch;
  - the lost-device reset is two-phase, with pause, contest and arbitration;
  - the fresh-key web restore has its own route, and the SAS comes first;
  - the section covers Org Admin standing across the reset.
- **Wipe tiers:** only a signed device revoke wipes keys.
- **Push targets** are bound to the device, not the session.
- **Locked sync** is read-only.
- **The reminder sheet** covers at most 72 hours, with disclosure.
- **Sizing** is re-estimated.
- **Owner questions** are updated.

Checked on KyCalendar `origin/main` at `35eca906`, KyIdentity `origin/master`, KyMessages-Native
`origin/main`, and the `origin/main` of KyNotes-for-Android (`fedeb10`), KyDrive-for-Android
(`57a3633`) and KyMessages-for-Android (`d1d1bcb`). "Unverified" marks a claim this spec did not
check in code or on a device.

**Parents and siblings.**

- The E2EE spec: `2026-11-29-calendar-client-e2ee-design.md` (EE1 to EE23). Its EE5, EE11 and
  EE16 already name the Android app.
- The hosted web design: `2026-12-11-calendar-web-keyring-client-design.md` (CW1 to CW8). Its
  CW6 and §2.5 make this spec's §4 a hard prerequisite for shipping.
- The Wave 3 native keyring design: KyIdentity
  `docs/superpowers/specs/2026-12-10-keyring-wave3-native-design.md` ("Wave 3"). It lists
  Calendar Android as out of scope (Wave 3 line 38). This spec adds Calendar to it.
- Chat Android push ringing: KyMessages-Native
  `docs/superpowers/specs/2026-12-11-android-call-ringing-design.md` (PR #115, approved 11 Dec).

## Owner decisions this spec carries (not reopened)

| Date | Decision | Where it lands |
|---|---|---|
| 5 Dec | "The Android app should be its own Calendar client, not a bridge." It has its own UI and its own encrypted store, and it never syncs into the system calendar provider. Outside calendars are server-fetched ICS subscriptions (E2EE spec "Outside calendars"). | §1, §5 |
| 2–5 Dec | The Krotri Android standards: minSdk 31 and targetSdk 36; `krotri`/`ky` brand × `play`/`github`/`fdroid` channel; Krotri builds on Play, GitHub and our F-Droid repo, signed by us; Ky build in the main F-Droid repo; Krotri brand with Heather colours versus Ky with the Busnes palettes; verified App Links, never custom schemes. | §2 |
| 7–11 Dec | Keys come from the suite keyring through the Wave 3 native flow (allow-listed Custom Tabs, Keystore-wrapped secrets). Krotri Auth holds no keys. | §3 |
| 11 Dec | CW6: the first-verified-client reset, default `web-keyring` revocation, reset authorization and fresh-key web restore must be designed and built before any verified non-web Calendar client ships. | §4 |
| 11 Dec | Push is a content-free wake followed by a fetch over the pinned channel. Play gets direct FCM from the cell, and F-Droid and GitHub get UnifiedPush (Chat ringing spec §3). | §7 |
| 13 Dec | Launch sequence: the cell first, then the Android apps. Calendar Android sat outside Wave 3. The owner now wants it started. | §12 |

## Summary

1. **A full calendar client, in a new repository `KyCalendar-for-Android`** (package
   `org.kysecurity.calendar`). It is built from the KyNotes-for-Android scaffold, the simplest of
   the four apps, and copies the keyring handoff from KyMessages-for-Android (§3.2 lists the
   exact parts).
2. **One crypto implementation.** The app calls the same Go packages the browser runs as
   WebAssembly (`internal/contentkey`, `internal/skeleton`, `internal/clientitip`,
   `internal/clientbooking`) through a `gomobile bind` AAR. Kotlin implements none of the
   Calendar formats.
3. **The app is a verified client** (EE11, client kind `android`, which
   `internal/contentkey/v2records.go:96` already allows). It holds its own device keys and the
   account's identity key, wrapped under Android Keystore.
4. **The first phone on a hosted account takes over signing from the web** (§4, this spec's answer
   to CW6).
   - The outgoing `web-keyring` signer signs a `signer-handover` record naming the phone's new
     identity. Every client verifies it, so the Calendar server can't forge the takeover.
   - A server-side freeze stops every write on the account until the reset commits.
   - One atomic batch rotates the keyring slot seed, revokes the web signer with cutoffs and adds
     the phone.
5. **Lost phones use a two-phase reset.** It waits 72 hours. A live device can pause it, a
   contested pause escalates to arbitration, and the wake reaches every device even if its
   sessions were revoked.
6. **An offline store that stays sealed.** It keeps the server's rows as served, indexes time
   ranges from the readable skeleton (EE3), and opens content in memory only. Sync while the
   phone is locked only reads.
7. **Reminders are local exact alarms** (`USE_EXACT_ALARM`, the calendar exemption), because
   VALARM is content (EE3). An optional 72-hour reminder sheet lets locked-phone reminders show
   titles.
8. **Push only wakes the app:** a fresh random `{"w":…}` value per wake, sent to targets bound to
   the device.
9. **Size:** about **90–115 worker-days**, or **9–12 weeks** with three lanes including council time
   (§12). Calendar can't ship with the Wave 3 apps. It could join a later Android release.

## 1. Scope

### 1.1 v1 (the first store release)

| Area | v1 behaviour | Go core used |
|---|---|---|
| **Personal calendars and tasks** | Month, week, day and agenda views. Event editor with recurrence (RRULE, EXDATE, overrides), all-day, time zones, location, notes, attendees and reminders. Task lists with due dates, completion and subtasks. Create, rename, recolour and delete calendars (signed `create`, sealed metadata, EE3, `v2meta.go`). | `skeleton.SplitV2`/`MergeV2`/`FoldV2`, `contentkey` parts, `v2meta` |
| **Shared calendars** | Receive shares and group grants. Share personal calendars directly and to groups (EE6, EE21). Remove holders and rotate (EE9). Pending shares. Safety numbers on every contact and member page, and the key-change block (Launch trust). | `v2sharing.go`, `v2grant.go`, `v2roster.go`, `v2trust.go`, `v2pins.go` |
| **Invitations** | Send, receive, reply and update (EE8). Internal delivery through the sealed inbox, and external iMIP through the outbox to KyPost (EE10). The phone completes skeleton-only messages as the sending device, which the web can't do (`internal/clientitip/complete.go:58-60`). | `internal/clientitip` |
| **Booking pages (host side)** | Booked holds appear as events. The app lists, shares, pauses and deletes booking types, and rotates their links. It creates and edits types through the same client calls the web uses (§5.5). Visitors still book in their own browser (EE14). | `internal/clientbooking`, `v2booking.go` |
| **Outside calendars** | Subscribe to an ICS or `webcal:` link: the client creates the calendar and the server fetches the feed. The app shows the last refresh, the last check and any error, offers a manual refresh at most once a minute, and marks feed content as untrusted (EE4). | sync API, `POST /api/subscriptions` |
| **Search** | On the device only (EE16), over content opened in memory (§5.3). | — |
| **Org admin key surfaces** | Approve roster changes under `admin-signed` (EE7, EE22). Carry admin standing across a reset (§4.7). Sign the org-root genesis only once the Org Admin claim contract exists (web design §1.3a). | `v2authz.go` |
| **Device management** | Add another verified device by six-digit SAS and QR (EE18, `LinkSAS`, `v2trust.go:166`). Revoke a device. Compromise recovery (`CompromiseRecovery`, `v2lifecycle.go:1498`). Approve a fresh-key web signer (§4.6). Pause or contest a pending reset (§4.5). | `v2lifecycle.go` |

### 1.2 Not v1

- **The system calendar provider, a sync adapter, and `READ_CALENDAR`/`WRITE_CALENDAR`.** Owner,
  5 Dec. No other app can read Krotri events. Home-screen widgets come in v1.1.
- **Two-way Google and Microsoft sync** (E2EE spec, out of scope for launch).
- **Importing `.ics` files from other apps** comes in v1.1. It needs its own provenance UI (Q6).
- **iPhone.** It reuses §4 and §7 later.
- **Local MCP.** The bridge owns it (EE11).
- **Self-hosted (`ky` brand) enrollment with a recovery code** (`EnrollVerified`,
  `v2lifecycle.go:652`). It comes after the hosted build (Q5).

## 2. App shell, flavours and channels

The app copies the KyNotes-for-Android shell (`app/build.gradle.kts:94-130` at `fedeb10`) and its
`AGENTS.md` rules:

- `minSdk = 31`, `targetSdk = 36`; flavour dimensions `brand` (`krotri`, `ky`) and `channel`
  (`play`, `github`, `fdroid`). `androidComponents.beforeVariants` drops `kyPlay` and
  `kyGithub`, which leaves `krotriPlay`, `krotriGithub`, `krotriFdroid` and `kyFdroid`.
- **Krotri brand:** label `Calendar`, display name **Krotri Calendar**, Heather colours from
  `ky-ui` `src/brand-krotri.json`, and the footer "Krotri, built on Ky Technologies." Built in:
  `https://calendar.krotri.app` (staging `calendar.staging.krotri.app`). No server address entry.
- **Ky brand:** label `KyCalendar`, the Busnes palettes from `src/brand.json`, and server address
  entry.
- **Distribution:**
  - Krotri builds go to Google Play (Play App Signing), GitHub releases and our own F-Droid repo,
    signed by us.
  - F-Droid builds and signs `kyFdroid` for its main repo.
  - The fdroid and github flavours contain no Google code: no Firebase and no Play Services.
- **ABIs:** release builds ship `arm64-v8a` only. Debug and CI builds add `x86_64` for the
  emulator.
- **Hardening, copied as is:**
  - `allowBackup="false"`, and `dataExtractionRules` that exclude every cloud-backup and
    device-transfer domain;
  - `usesCleartextTraffic="false"`, system CAs only, and the `CertFloor` OkHttp client with
    redirects disabled;
  - `checkExportedComponents*` with an explicit allow-list;
  - the store-reviewer paths: offline **Try demo**, and the `KR-` review code against
    `calendar.demo.krotri.app`.
- **App Links only.**
  - The one callback is `https://calendar.krotri.app/auth/android/callback` with
    `autoVerify="true"` (Wave 3 §2.3 step 6).
  - The device-link QR carries data, not a URI the OS dispatches.
  - Share and booking links are `https://` App Links on the same host.
  - The app declares no custom scheme of its own.
- **Opening `webcal:` from another app** is an incoming external scheme, not one of our
  callbacks. The app always shows a confirm screen and never subscribes silently (Q6).

## 3. Keys on the phone

### 3.1 The Go core through gomobile, not a Kotlin port

**Decision: one `gomobile bind` AAR built from this repository.** EE5 already chose a `gomobile`
binding. This spec confirms it and adds the conditions below.

- **Why not port to Kotlin.** The Calendar client core is the chain core, the signed-record
  verifiers, the pin store, the sharing and lifecycle planners, the skeleton split, merge and fold,
  the iTIP planner, and booking sealing, with bounds such as `maxChainRecords` that guard against a
  hostile server (`internal/contentkey/AGENTS.md`). A second implementation would double the
  review surface and drift from `testdata/v2-*.json` exactly where drift breaks safety.
- **Why the handoff stays in Kotlin.** The keyring handoff is small and frozen, and it already
  passes the Wave 3 `0a` vectors in BouncyCastle 1.87. Go starts only after the subkey is open.
- **Shape of the binding.**
  - A new pure package, `internal/clientcore`, holds the byte- and JSON-in, byte- and JSON-out
    operations the clients need.
  - `cmd/calendarwasm` (today `generate`, `openHandoff`, `splitObject`, `safetyNumber` and
    booking, `cmd/calendarwasm/main.go:57-118`) becomes a thin `syscall/js` adapter over it.
  - A new `mobile/` package becomes the thin gomobile adapter.
  - The web's W3 and W4 operations move into `clientcore` as they land.
- **The key boundary, stated exactly.**
  - Android Keystore can't hold X-Wing or ML-DSA keys. So Go generates each private key and
    returns its **seed bytes** to Kotlin once.
  - Kotlin wraps the seeds under the Keystore AES-256-GCM key (§3.3), writes the wrapped blob, and
    zeroes its copy.
  - At unlock, Kotlin unwraps the seeds, passes them into a Go key handle, and zeroes its copy
    again.
  - Kotlin therefore does see key bytes, briefly, at generation and at unlock. Every other
    operation uses the handle. `Close()` zeroes the Go-side buffers, within Wave 3 §3.2's honesty
    limits on heap copies.
- **Phase 0 conditions (unverified today):**
  - AAR size for `arm64-v8a` under 20 MB compressed;
  - cold initialization under 300 ms on the Moto G Play 2024;
  - peak memory while verifying a chain at `maxChainRecords`;
  - an F-Droid dry run.
- **The F-Droid requirement** is that `kyFdroid` **builds from source with no prebuilt AAR**.
  F-Droid signs the main-repo build itself, so byte-for-byte reproducibility is not required.
  The recipe:
  - pins the Go toolchain to the `go.mod` version, with `GOTOOLCHAIN=local` and no automatic
    download;
  - pins the NDK;
  - builds `kypost-pins.json` from a file committed to source at release, not fetched at build time.

  If F-Droid can't build it, Q4 applies. A Kotlin port is never the fallback.
- **CI in this repository:**
  - `gomobile bind -target=android` builds on every PR that touches `internal/clientcore`,
    `internal/contentkey`, `internal/skeleton`, `internal/clientitip` or
    `internal/clientbooking`.
  - `cmd/server` never imports `mobile/`, and `TestServerBuildOpensNoSlot` keeps holding.

### 3.2 Getting the keyring subkey (Wave 3), and what is copied

The app runs Wave 3 §2.3 under KyCalendar's existing confidential `client_id` `kycalendar`:

1. **Check before starting.** The app checks the compiled-in origin pin and App Link
   verification. A build whose signature is not in `assetlinks.json` never attempts the flow on
   hosted Krotri. That includes the main F-Droid `kyFdroid`, which shows a locked screen instead
   (Wave 3 §8.1).
2. **Start.** The app generates an ephemeral X-Wing seed and a PKCE pair and calls
   `POST /api/sso/kysignon/native/start` (new, §11 C-1).
3. **Sign in.** An allow-listed Custom Tabs browser opens `id.krotri.app` for sign-in and
   tap-to-continue.
4. **Return.** `KeyringCallbackActivity` strips `#kh=` and checks `state`. The app exchanges the
   code, claims the 60 s binding, and opens the subkey with the canonical `H` transcript.
5. **Use, then drop.** The subkey is used only for the §4 reset and §4.5 recovery. **Calendar never
   stores the subkey.** The keyring `wrapped` blob (before §4 runs) also holds the web signer's
   keys, so a cached subkey on the phone would turn every phone compromise into a web-signer
   compromise.

**Copied from KyMessages-for-Android, as is:**

- `core/keyring/BrowserAllowList.kt`, `CanonicalTranscript.kt`, `KeyringOriginPolicy.kt`,
  `KeyringProtocol.kt` and `KeyringUiState.kt`;
- `keyring/CustomTabsBrowserResolver.kt` and `AndroidAppLinkPreflight.kt`;
- `KeyringCallbackActivity.kt`;
- their JVM tests (`KeyringVectorsTest`, `KeyringProtocolAndPolicyTest`).

**Copied in part:** only the **pending-flow seed** half of `storage/KeyringSubkeyStore.kt` and
`lifecycle/SubkeyFileLayout.kt`. That is the transient Keystore-wrapped
`keyring-pending-seed` file, which survives process death while the browser is in front
(Wave 3 §3.2).

**Not copied:**

- the subkey cache record (`keyring-subkey.bin` and its alias), which that class's own header calls
  a "hardware-backed subkey cache";
- `KeyringLifecycle`'s unlock-from-cache path;
- `GatedEngineCache`.

**Test:** `NoSubkeyAtRestTest` (instrumented) asserts that after enrollment, after a §4 reset, and
after process death mid-flow, no subkey file and no subkey Keystore alias exists.

### 3.3 What the phone stores and how

| Secret | Generated | At rest | Usable when |
|---|---|---|---|
| Device X-Wing and hybrid signing seeds (EE2, EE20) | In Go on the phone (§3.1) | Kotlin wraps the seeds under a Keystore AES-256-GCM key (`org.kysecurity.calendar.device.v1`, StrongBox with TEE fallback, `setUnlockedDeviceRequired(true)`) in `noBackupFilesDir` | The device is unlocked; with the opt-in toggle (Wave 3 D1), also per-use device credential |
| Identity key (hybrid, versioned) | On the phone at reset (§4) or received over SAS (EE18) | Sealed to the device X-Wing key (`SealIdentityKeyV2`, `v2lifecycle.go:290`) | The device key |
| Account, inbox, calendar and group keys | Opened from `device`-slot wraps on demand | Never stored opened | The device key |
| Reminder sheet key (§6.2) | Random, on the phone | Keystore AES-256-GCM **without** the unlocked-device requirement, credential-encrypted storage only | After the first unlock since boot |
| Session credential | Native exchange | Wave 3's session-key pattern (not unlocked-required) | Always, for read-only sync (§5.1) |

**Wipe tiers.** This changes Wave 3 §4: only a signed device revoke wipes keys.

- **Tier 1, wipe everything** (device and identity blobs, sealed store, sheet):
  - the phone verifies a **signed device-chain `revoke` of this device** in its own device chain;
  - or the user taps **Remove this phone** on the phone itself.
- **Tier 2, keep the device** (drop the session and in-memory keys and opened content; keep the
  device and identity blobs and the sealed store):
  - every server-side session end: `session_revoked`, KyIdentity sign-out everywhere, back-channel
    logout;
  - any other `401` from the pinned origin.

  The phone is still a verified device. It can pause a pending reset (§4.5), and it resumes after
  a fresh sign-in to the **same** account. A sign-in to a different account forces Tier 1 first.
  Why: someone who holds the password and MFA can end every session. If that wiped the phone,
  they could remove the one device able to stop their reset.
- **Tier 3:** explicit `session_expired`, or a transient error. The app prompts for sign-in only.

**Other storage rules:**

- **Never silently regenerate keys.** `KeyPermanentlyInvalidatedException`, or a missing Keystore
  alias, makes this phone a lost device. It then offers §4.5 recovery, and it never re-enrolls
  quietly.
- **Recents and screenshots:** `setRecentsScreenshotEnabled(false)` on every screen that shows
  content. `FLAG_SECURE` is opt-in (Q7).

## 4. Becoming a verified client: the CW6 design

The hosted web design defers four flows to a verified-client spec and makes it a hard prerequisite
(web design §2.5, CW6). **This section is that design.** The bridge, iPhone and Krotri Verify
reuse it.

### 4.1 The starting state

A hosted account at launch (web design §1.1, §2.4) has:

- one `keyring` slot, whose `account_wrap` seals the account key, and whose `keyring/1`
  `wrapped` holds the slot seed plus the logical web device's X-Wing and signing keys;
- a device chain with one `web-keyring` device;
- an identity key that was erased after web enrollment. EE18: "the account's first verified
  client always makes a new identity key version";
- a pin store sealed to the account key (`SealPins`, `internal/contentkey/v2pins.go:522`);
- no `device`, `recovery` or `passkey` slot (CW2).

Hosted `POST /api/e2ee/v1/accounts/me/reset` refuses every caller today
(`internal/api/e2ee_auth.go:181-200`, `internal/api/e2ee_chains.go:381-390`).

### 4.2 Why the outgoing web signer must hand over

Without an old identity key, `ResetIdentity` (`v2lifecycle.go:1790`) needs no secret beyond the new
keys. A compromised Calendar server could therefore build a reset of its own: new identity, device
and account keys, wrapped to the keyring slot's public key, which is public. Server checks can't
stop that, because the server is the one being bypassed.

**The fix is a client-verified handover.** The outgoing `web-keyring` signer is the one key that
speaks for the account before the phone exists. It is inside the `wrapped` blob, which only the
keyring subkey opens. It signs one new record:

- **`signer-handover`**, label `kycalendar/e2ee/v2/signer-handover`. It binds:
  - `org_id`, account ID, the outgoing device ID;
  - the new identity public key and version, and the new bundle's hash;
  - the new device ID with its X-Wing and signing public keys and client kind;
  - the pre-reset head of every chain in the cutoff set (§4.3 step 4).

  This is a new record type. The existing `handover` value in `enumReason`
  (`v2records.go:104`) is a key-chain reason and is not reused.
- **The CW5 exception, and its limits.** `web-keyring` may sign `signer-handover`, and nothing
  else outside its existing matrix. The verifiers (`v2records.go` and the server's
  `e2ee_auth.go`/`e2ee_chains.go` matrix) accept it only when all of these hold:
  - the signer is the account's **only** active device;
  - the named new device has a verified kind (`bridge`, `android`, `ios` or
    `verify-extension`);
  - the handover sits in the same batch as the reset it names.
- **Verifiers require it, for exactly one case.** A reset whose pre-reset active devices are
  exactly one `web-keyring` device (the first-verified-client reset) is valid **only** with a
  matching `signer-handover`. Without one, verifiers reject the reset as a chain error (not a key
  change). Every other reset, including every §4.5 lost-device reset, **never** carries a
  handover: its pre-reset active set contains a verified device, so no `web-keyring` signer can be
  the only active device. Contacts keep their pinned key, and the user's own web
  shows "Calendar refused an identity change your phone didn't make."
- **What it doesn't stop:** anyone who holds the keyring subkey (`KYR1`, a trusted browser, or a
  compromised `id.krotri.app` bundle) can open the signer and sign a handover. That matches the web
  signer's existing power, since it can already sign shares (CW5). The handover removes the
  Calendar server from the attacker list; it doesn't add the keyring holder to it.

### 4.3 First-verified-client reset, step by step

1. **Sign in with fresh MFA.** The native start asks for `prompt=login`, `max_age=0` and the MFA
   `acr`. KyIdentity issues `auth_time`, `amr` and `acr` (`internal/oauth/authentication.go:20-33`).
   K-1 fixes the contract: `acr = urn:kysignon:acr:mfa`, `amr` holds a second factor,
   `urn:kysignon:acr:recovery` is refused, and so is password-only.
2. **Open the account state through the keyring.**
   - With the one-use subkey, open `wrapped`. Keep the slot seed and the outgoing web signing key
     in a Go handle for this flow only.
   - `OpenAccountFromSlotV2` (`v2lifecycle.go:159`) yields the account key, and through it the
     inbox key, the pin store and the wraps. Verify all of it against the signed bundle and chains.
   - Every pin this phone inherits is marked **inherited from web** until the user compares
     safety numbers again (Launch trust). The phone can't be more certain of the pre-reset state
     than the web was.
3. **Generate the new keys first:** device X-Wing and signing keys, a new identity key version, and
   a **new keyring slot seed** (§4.4). This needs C-3's `ResetIdentity` change to accept
   caller-supplied keys. Today it generates them internally (`v2lifecycle.go:1862-1868`).
4. **Challenge and freeze.**
   - The phone calls `POST /api/e2ee/v1/accounts/me/reset/challenge` with the new device public
     keys.
   - The server checks §4.4's preconditions 1–3. It records the **cutoff set**: the current head
     of every chain the account's active devices have signed into. That set covers the device,
     slot, bundle and pins chains, each calendar and group key-version chain, each grant and roster
     chain, and the org root where the account has standing.
   - It returns a one-time `reset_cap` sealed (`SealEnrollmentCapability`,
     `internal/contentkey/suite.go:32`) to the new device's X-Wing key, valid for 5 minutes and
     single-use. The cap binds `org_id`, account, session, the new device ID and keys, and the
     cutoff set's digest.
   - **From issue until commit or expiry, the server freezes the whole account.** Every E2EE
     mutation route refuses with `409 reset_in_progress`, whatever the credential and whether or
     not it carries a device proof. The freeze therefore covers **every outgoing device** (the
     `web-keyring` signer here, and every active device in §4.5). It also covers object PUT and
     DELETE, so no content is written under the old key versions while the rotation plan is built.
     It covers chain appends, wraps, pins, outbox, inbox sealing and slot writes as well.
   - The freeze takes effect in the same transaction that records the cutoff set, so no write can
     land between the snapshot and the freeze.
   - **Open during the freeze, with nothing else:**
     - this session's `POST /reset` commit;
     - the §4.5 recovery controls: pause, confirm and arbitration. They write only the
       pending-reset state, never a cutoff-set chain.

     A pause that lands during finalization invalidates the cap at commit.
   - **The freeze ends** at commit, or when the cap expires. The phone retries with a new
     challenge.
5. **Build one batch** with the extended `ResetIdentity` (C-3). The batch holds:
   - the `signer-handover` (§4.2);
   - a new bundle naming the previous bundle's hash and cutoffs for the old identity key and the
     `web-keyring` device, at the cutoff set's heads;
   - a device-chain `revoke` of `web-keyring` with cutoffs, then an `add` of the `android` device;
   - slot records: a `remove` of the old `keyring` descriptor and an `add` of a **new** `keyring`
     descriptor with the new slot public key, plus an `add` of this phone's `device` slot. C-3
     lets `KeepSlots` and its replacement accept `keyring`; today `webUnlockSlotKind` admits only
     passkey and recovery (`v2lifecycle.go:94-96,1829`);
   - **the new `wrapped` blob as a `slot_upserts` entry**: a seed-only bundle form (the new slot
     seed only, purpose `slot-seed`, CW1 label unchanged), sealed with the subkey;
   - new account and inbox key versions, wrapped to the phone's `device` slot and the new
     `keyring` slot;
   - the rotation plan for every calendar and group the account holds (EE9(3));
   - pin records, and for an Org Admin the org-root record of §4.7.
6. **Commit.**
   - The phone uploads the batch with
     `X-Ky-Reset-Proof = hybridsig(new device key, bind("kycalendar/e2ee/v2/reset-proof", reset_cap, batch_digest))`.
   - `batch_digest` is the compact typed digest of the **whole** request, including `slot_upserts`
     and the `signer-handover`. It has the same shape as `WebEnrollment`'s
     (`internal/contentkey/AGENTS.md`).
   - The server recomputes the digest and checks the proof. It commits atomically only while
     **every head in the cutoff set** is unchanged (the compare-and-set covers the whole set, not
     only the device and slot heads that `ResetIdentity` names today, `v2lifecycle.go:1903,1911`).
   - The commit also requires the pending reset (§4.5) to have no live pause. Then it lifts the
     freeze.
7. **Afterwards.**
   - The phone zeroes the subkey, both slot seeds and the web signing key.
   - Contacts see a key change, attested by the handover.
   - The web client **checks the device chain before every signature** (C-4). Once it sees its
     signer revoked, it refuses to sign and switches to reading only, with a notice that links to
     §4.6. The account-wide freeze covers the gap until then. The web's outbox holds `409` writes,
     then re-seals them under the new key versions once it sees the reset.
   - KyIdentity sends the security email ("A phone became your Calendar's signing device")
     through a new K-1 trigger. The handover makes the reset verifiable whether or not that email
     arrives.

### 4.4 The server's checks (`verified_client_reset`)

These checks defend against an honest server's other callers. The client-side defence is §4.2.
The server checks all of the following at the challenge, and again at commit:

1. **Fresh MFA:** the session came from a native exchange that meets K-1's contract, with
   `auth_time` no more than 10 minutes old.
2. **Keyring possession:** the same flow claimed its keyring binding with `delivered = true` no
   more than 10 minutes earlier.
3. **The device state:** the account's active devices are exactly one `web-keyring` device (the
   first reset), or the §4.5 finalize conditions hold.
4. **Proof of possession bound to the digest:** `X-Ky-Reset-Proof` verifies under the new device's
   key named in the batch's `add`, over the exact `reset_cap` and the server-recomputed
   `batch_digest`. The cap opens only with the new X-Wing key.
5. **The handover, first reset only:** it verifies under the active `web-keyring` signing key and
   names this batch's identity, bundle, device and cutoff set. A §4.5 batch that carries a handover
   is refused.

**Shape checks.** The batch must:

- revoke exactly the active `web-keyring` device (or, in §4.5, every active device);
- add exactly one verified-kind device;
- replace the `keyring` slot once and add one `device` slot;
- add no `recovery` or `passkey` slot (CW2);
- carry exactly one `slot_upserts` entry, for `keyring`;
- wrap the new account version to exactly those two slots.

`web-keyring` proofs and proof-less calls stay refused on `/reset` itself.

**What the server can't check.** The server can't see inside `wrapped`, so it can't confirm the new
blob is seed-only. It doesn't need to: the device-chain `revoke` in the same atomic batch is what
ends web signing. Every verifier refuses the revoked key's signatures after its cutoffs, and the
web's per-signature chain check (C-4) refuses to sign. The seed-only form is defence in depth,
which `v2-reset.json` checks on the client side. Because the blob commits with the batch, a lost
compare-and-set or a failed commit leaves the old blob and the web signer both unchanged.

### 4.5 Lost phone: a two-phase reset with pause, contest and arbitration

- **Another verified device survives:** device add by SAS (EE18) and `RevokeDevice`
  (`v2lifecycle.go:1225`) handle it. No keyring-authorized reset is needed.
- **Every verified device is lost, but the user has `KYR1` or a trusted browser:** the reset runs
  in two phases.
  - **Phase 1, intent.**
    - The user signs in natively under §4.4 checks 1 and 2.
    - The server records a pending reset (`started_at`, `finalize_after = started_at + 72 h`, and
      the requesting device's public keys). It issues no cap yet.
    - It sends a wake to **every push target of every active verified device**. Targets are bound
      to the device, not the session (§7.1), so revoking sessions doesn't silence them.
    - KyIdentity sends the security email.
  - **Pause.**
    - Any active verified device may sign a `reset-pause` record with its device key. The pause
      route accepts a **device proof alone**, with no live session: a new proof variant bound to
      the pending reset's ID instead of a session, rate-limited, and accepted only on this route.
    - A pause stops the clock. It does not cancel the reset.
    - **Who may pause:** only devices that were already active when the pending reset started
      (`started_at`). A device added later, for example over SAS from a stolen phone, can't pause.
    - **Confirming a pause** needs fresh MFA from the pausing device's own native sign-in
      (§4.4 check 1).
    - **One 24-hour budget per pending reset,** shared by every device. Unconfirmed pause time
      counts against it, and once 24 hours are used, further unconfirmed pauses are refused. A
      confirmed pause doesn't draw on the budget: it moves the reset into the contest below.
    - A thief who knows the screen lock but not the MFA, holding any number of devices, can
      therefore delay a reset by at most 24 hours in total.
  - **Contest and arbitration.** A confirmed pause makes the reset **contested**. It then finalizes
    only if the requester completes **arbitration**:
    - a KyIdentity step that proves password, MFA and fresh `KYR1` entry in one flow (K-1 adds a
      `urn:kysignon:amr:kyr1` marker for that flow);
    - then a **second delay of 7 days**, during which the paused device is warned again.
    - If the pausing device also completes arbitration in that window, both sides hold everything
      and the server can't tell them apart. **Signing freezes for the account:** both sides keep
      reading, no reset finalizes, and the owner's support policy decides (Q2).
  - **Phase 2, finalize.** After `finalize_after`, plus any second delay, with no live pause:
    - the requester starts a fresh native flow (§4.4 checks 1 and 2 within 10 minutes);
    - it gets a `reset_cap` and builds the batch against the **current** cutoff set, with the
      freeze and full compare-and-set of §4.3;
    - the batch follows `ResetIdentity`'s no-surviving-device path (recovery deltas, every old
      device revoked with cutoffs, new account keys).
- **No handover in this path.**
  - A §4.5 reset is always **unattested**, even if a restored web signer (§4.6) is active. That
    signer is one of several active devices, so §4.2's sole-signer rule doesn't apply, and the
    reset revokes it with the rest.
  - Verifiers accept an unattested reset only as a key change that every contact must re-confirm
    (Launch trust), and the user's own surviving web shows the same warning. That is the honest
    limit when no signer can speak for the account alone.
- **Keyring lost as well:** the account is locked permanently, as for every suite app (owner, 9 Dec;
  web design §1.5).

### 4.6 Opt-in fresh-key web-signing restore

1. In web Settings, the user starts "Let this browser sign". The browser generates fresh web
   device keys **in memory only**.
2. **SAS first.** The browser and the phone run the EE18 SAS (`LinkSAS`). The server stores
   nothing yet.
3. On a match, the phone signs a `web-keyring` device `add` and a new bundle, and uploads them with
   its device proof.
4. The browser then writes the new `wrapped` bundle (slot seed plus the new device keys) to a new
   route, **`PUT /api/e2ee/v1/accounts/me/keyring-wrapped`** (C-7). The server accepts it only
   when all of these hold:
   - the cookie session has KyIdentity step-up (K-1's MFA contract) no more than 10 minutes old;
   - the device chain's head holds an approved `web-keyring` `add`, and no `wrapped` has been
     written for that `add` yet;
   - **the browser proves it holds the approved key:**
     `X-Ky-Wrapped-Proof = hybridsig(approved add's signing key, bind("kycalendar/e2ee/v2/keyring-wrapped", org_id, account, add record hash, SHA-256(wrapped), expected wrapped version))`.
     The server verifies it under the signing public key named in that `add`. Another session
     with fresh MFA, knowing only the public keys, can't produce it;
   - the write is a compare-and-set on the expected `wrapped` version. In the same transaction,
     the server marks the `add`'s single write as consumed, so a failed check consumes nothing.
5. **If the browser never completes step 4** (it is closed or abandoned), the phone shows "Web
   signer not finished" after 10 minutes and offers to revoke that `add`. No unapproved key is ever
   in the chain, because the `add` comes only after the SAS.
6. `checkDevice`'s `add` (`internal/contentkey/v2chains.go:468-474`) today refuses only a reused
   device ID. C-3 makes it also refuse an `add` that reuses **any** earlier device's X-Wing or
   signing public key. So the revoked launch signer's keys can never return.

### 4.7 Org Admin standing across the reset

- **When a record is needed.** An Org Admin's standing in the org root (EE22) names an identity key.
  The reset replaces that key, so an account named in the org root needs one more record in the
  batch: an org-root **`admin-rekey`** record that names the old and new identity keys.
- **First reset.** The new identity signs the `admin-rekey`, and the `signer-handover` attests it.
  Verifiers accept it only with that handover, or with a signature from another admin with
  current standing.
- **Lost-device reset (§4.5).** There is never a handover (§4.5), so the `admin-rekey` needs
  another admin's signature. A **sole** Org
  Admin who resets after losing every device keeps member access, but loses `admin-signed`
  approvals until a new genesis follows EE22's re-root rules (Q11).
- **Unverified:** whether today's verifiers key admin standing to the identity key or to a device.
  C-3 confirms it in code before build and adjusts the record.

### 4.8 How this answers council round 3 (web design §2.5)

| Requirement | Answer |
|---|---|
| **[High] 1.** No MFA-assurance contract, no new-device proof of possession, not bound to the full reset digest. | §4.4 checks 1, 2 and 4. K-1 fixes `acr`/`amr`, refusing recovery and password-only. A cap is sealed to the new X-Wing key, and a hybrid signature covers it and the full `batch_digest`, including `slot_upserts` and the handover. |
| **[High] 2.** How a first verified client gets the account key and pin state; the new client generates the identity key and authorizes the reset. | §4.3 steps 2–3 do it through the keyring slot, with pins marked inherited. The client-verified `signer-handover` (§4.2) makes the transfer unforgeable by the Calendar server. |
| **[Medium] 3.** Work items and revert-proven gate tests, with shipping gated on them. | §11 C-1 to C-7 and K-1, the §9.3 revert table, and the §12.2 release gate. |

## 5. Offline store and sync

### 5.1 Sync (EE13)

- **Transport:** the existing `/api/e2ee/v1/` routes (`internal/api/e2ee_sync.go:30-66`) with
  `Authorization: Bearer <session>`.
  - `internal/auth/session.go:283-286` accepts bearer sessions.
  - `mixedSigningCredentials` refuses a bearer token sent together with a cookie
    (`e2ee_auth.go:130-142`).
- **Proofs need an unlocked device.** The device signing key needs the device unlocked (§3.3).
  So:
  - **While the phone is locked, sync only reads.** It calls only the GET routes registered with
    `requireE2EE(false, …)` (`e2ee_sync.go:30-63`), with the bearer session and **no device
    proof**. It stores what it gets as unverified until the next unlock verifies it.
  - **Writes need the device unlocked.** The phone sends **every** write with a device proof:
    object PUT and DELETE, chain appends, wraps, pins, outbox replay and pause records. Each
    carries `X-Ky-Device-Proof`. The server's current rule (object routes accept proof-less
    calls, `requireE2EE(false, …)`) is unchanged for other clients. The §4.3 freeze refuses every
    mutation either way
    (`DeviceProofMessage`, `e2ee_auth.go:78-86`).
  - The proof's session binding uses the server's derivation (`webProofBinding`,
    `e2ee_auth.go:88-96`), keyed by the bearer session's token hash. The exchange response returns
    it.
- **The loop:**
  - Pull change feeds (sync tokens, `limit` paging), wraps, chains, pending shares, the inbox and
    pins.
  - At unlock, verify everything before marking it trusted. Anything that fails goes to quarantine
    (§5.2).
  - Write with conditional PUT and DELETE (`If-Match`, `parts_version`) from a local outbox,
    replayed in order.
  - **On a `412`:** fetch the server copy and re-merge with `MergeV2`. If both sides changed the
    same property, keep both copies with a conflict banner.
  - A `409 reset_in_progress` (§4.3) holds the outbox until the reset resolves.
- **When it runs:**
  - in the foreground, on open and every 60 s;
  - as an expedited WorkManager job on each wake;
  - every 6 hours, network-constrained.

### 5.2 The store

- **Room on SQLite, in credential-encrypted storage.**
  - `objects` holds calendar, name, ETag, `parts_version`, and the skeleton and sealed part bytes as
    served.
  - `chains`, `wraps`, `inbox`, `pins`, `outbox` and `sync_state` mirror the server.
  - Each row carries a `verified` flag.
- **The range index comes from the skeleton.** `DTSTART`, `DTEND`/`DURATION`, `RRULE`, `RDATE`,
  `EXDATE`, `RECURRENCE-ID`, `STATUS` and `TRANSP` are readable (EE3, `readableV2`). Views expand
  recurrences and lay out events without opening anything. The index holds nothing the server
  can't see.
- **Opened content lives in memory only:** an LRU keyed by `(calendar, name, ETag)`. It is wiped
  on lock, on sign-out, and after 5 minutes in the background. Q3 covers this choice.
- **Quarantine:** rows that fail a signature, chain or AAD check sit in a `quarantine` table. They
  are never shown and never sent back to the server.

### 5.3 Search

- Search runs over content opened in memory (EE16).
- At unlock the app opens ±13 months in the background, and other periods on demand.
- Phase 0 measures opening 5,000 objects. The index is wiped with the LRU.

### 5.4 Sharing, invitations and keys

- **Pending shares:** run the EE9(2) due check, then the sharing planners. Wrap only under the
  latest signed grant or roster, and only to keys in the target's pinned bundle.
- **The key-change block** is a full-screen sheet with both safety numbers. While it is open, the
  app doesn't share to the blocked party, sign rosters that name them, or seal invitations to
  them. Display keeps working.
- **Invitations:**
  - `clientitip` plans the messages and seals envelopes to inbox keys.
  - External iMIP is sealed to the KyPost key from `kypost-pins.json`. That file is embedded in the
    AAR from source at release, never taken from a server (EE10).

### 5.5 Booking types (host side)

- The app uses the hosted booking routes (`internal/api/hosted_routes.go:52-63`) and the same
  `clientbooking` and `v2booking` code as the web's booking sealing (#340).
- The visitor flow stays in the visitor's browser (EE14).

## 6. Notifications and reminders

### 6.1 Reminders are local exact alarms

- VALARM is content (EE3), and the server has no reminder engine.
- **Permission (API 31+):**
  - `USE_EXACT_ALARM` (API 33+), which Play reserves for alarm-clock and **calendar** apps;
  - `SCHEDULE_EXACT_ALARM` with `android:maxSdkVersion="32"` for API 31–32;
  - a check of `canScheduleExactAlarms()` on every pass, and a listener for
    `ACTION_SCHEDULE_EXACT_ALARM_PERMISSION_STATE_CHANGED`. Without exact alarms, the app falls
    back to `setWindow` (10 minutes) and shows "Reminders may be late".
- **API and Doze:**
  - `setExactAndAllowWhileIdle`. Doze rate-limits it, so **reminders due at the same minute share
    one alarm**, and the receiver posts all of them.
  - Not `setAlarmClock`, and no full-screen intent (Play limits `USE_FULL_SCREEN_INTENT` to calling
    and alarm-clock apps on API 34+).
- **The planner:**
  - keeps the next **48 hours** scheduled, plus a re-plan alarm at 24 hours;
  - re-plans on `BOOT_COMPLETED`, `TIME_SET`, `TIMEZONE_CHANGED`, `MY_PACKAGE_REPLACED`, every
    unlock, and every sync that changes an object with alarms.
- **Locked sync can cancel, but not add.** Without opening anything, a locked sync sees a deletion
  or a new ETag by object name. It **cancels** that object's pending alarms and sheet entries at
  once. It schedules replacements at the next unlock.
- **After reboot:** reminders that fell due before the first unlock show as "missed" at that first
  unlock.
- **Notification permission:** `POST_NOTIFICATIONS` is asked in context, the first time the user
  sets a reminder or accepts an invitation.

### 6.2 What a locked phone shows

- **The reminder sheet.** While the device is unlocked, each planner pass writes the display text
  for the next **72 hours** of reminders: the 48-hour planner window plus 24 hours of margin. The
  text is title, time and location. The file is sealed under the reminder sheet key, which is
  usable after first unlock without the screen being unlocked. The alarm receiver reads only this
  file.
- **Notifications:** `VISIBILITY_PRIVATE`, with a public version ("Calendar reminder · 10:00").
- **The toggle:** "Show event details in reminders while locked", on by default (Q1). When it is
  off, no sheet exists and reminders show the public version until unlock.
- **Disclosure,** shown beside the toggle and listed in §14:
  - once a reminder fires, its title leaves the app's custody;
  - Android notification history keeps it;
  - notification-listener apps the user installed can read it;
  - paired watches can show it.

  This applies whether or not the phone is locked. The toggle governs only the sheet and
  locked-screen text.

### 6.3 Other notifications

| Channel | Importance | Fires on | Locked-phone text |
|---|---|---|---|
| Reminders | High | Local alarm | Per §6.2 |
| Invitations and replies | Default | A wake, then a sync, then the inbox opened at unlock | "New calendar invitation" |
| Security | High | A pending reset on this account (§4.5), a key-change block, a revoke | "Calendar security alert. Open to review." |
| Sharing | Low | A new share | Generic text |
| Feed errors | Min | A subscription in backoff for more than 24 h | Generic text |

## 7. Push

### 7.1 The contract (Chat ringing spec, generalized)

- **Payload:** exactly `{"w":"<43-char base64url>"}`. `w` is **32 fresh random bytes for every
  wake**, never reused and never derived from the target, so it can't act as a tracker. The
  payload is fixed-size, with no type, IDs or content.
- **Meaning: "sync now".** There is no claim route. A wake starts one expedited sync, and the sync
  shows what changed. A replay costs one sync. The app coalesces wakes to at most one sync per
  30 s.
- **Registration** (`internal/push`, C-6):
  - `PUT` and `DELETE /api/e2ee/v1/push`, with a **device proof**, body
    `{transport: "fcm"|"unifiedpush", token, p256dh?, auth?}`.
  - Targets are **bound to the device ID, not the session.** Session expiry, sign-out and
    back-channel logout leave them in place. A signed `revoke` of the device, or an explicit
    `DELETE`, removes them.
  - Ordinary wakes still go only to devices with a live session. **Security wakes** (§4.5 pending
    resets) go to every target of every active verified device.
  - At most 10 targets per user. UnifiedPush endpoints are checked against private ranges at
    registration and at dial time. Tokens are sealed at rest under `KY_ENCRYPTION_KEY`.
- **Triggers:**
  - a new inbox row;
  - a change on a held calendar that another device or the server made;
  - a new wrap or pending share;
  - a device-chain change;
  - a pending reset, a pause or a contest.
- **Limits:**
  - each target gets at most one wake per 60 s, except security wakes, which skip the debounce;
  - per-user hourly and per-org ceilings, as in Chat §4.5;
  - `NORMAL` priority, except security wakes, which go at `HIGH`.

### 7.2 Transport per build

| Build | Server | Transport |
|---|---|---|
| `krotriPlay` | Hosted cell | Direct FCM from the cell (the KyPost #842 pattern). Relays are refused. |
| `krotriGithub`, `krotriFdroid`, `kyFdroid` | Any | UnifiedPush (RFC 8291) with a KyCalendar VAPID key. No Google code. |
| Any | No transport | The 6-hourly job and in-app sync only. Reminders are unaffected. A pending reset still reaches the user through the security email. |

**What leaks to FCM or the distributor:** that this device receives Calendar wakes, and when and
how often. From the debounce timing, roughly when shared calendars change. Security wakes go at a
higher priority, which shows that something urgent happened, but not what. This is the same class
of metadata the owner accepted for Chat (Q8).

## 8. Play policy and store declarations

| Item | Declaration |
|---|---|
| `USE_EXACT_ALARM` | The Play exact-alarm declaration: core function **calendar**. Fallback: `SCHEDULE_EXACT_ALARM` on every API level with an in-app grant flow. |
| `POST_NOTIFICATIONS` | Runtime, requested in context. |
| `RECEIVE_BOOT_COMPLETED` | Reschedules reminders. |
| `INTERNET`, `ACCESS_NETWORK_STATE` | Sync. |
| `CAMERA` (optional, `required="false"`) | Device-link QR only. The six-digit SAS works without it. |
| `<queries>` for `CustomTabsService` and browser `VIEW` | Browser allow-list (Wave 3 §2.2). No `QUERY_ALL_PACKAGES`. |
| Not requested | `READ_CALENDAR`, `WRITE_CALENDAR`, `READ_CONTACTS`, location, `USE_FULL_SCREEN_INTENT`, foreground service types. |
| Data safety | See below. |
| Account deletion | An in-app link and a web link to KyIdentity account deletion. |
| Target API | 36. |
| App Links | `calendar.krotri.app/.well-known/assetlinks.json`: Play App Signing plus our GitHub and F-Droid-repo certificates. Staging certificates only on `calendar.staging.krotri.app` (Wave 3 D5). |
| Store reviewer | Offline **Try demo**, plus the `KR-` review code. |

**Data safety:**

- **End-to-end encrypted (the service can't read them):** event and task titles, descriptions,
  locations, notes, reminders, and attendee display names.
- **Processed by the service:** event and task times and recurrence, and attendee and organizer
  email addresses with their scheduling status, because scheduling and free/busy need them (EE3).
- **Not collected:** no analytics and no ads. Nothing is shared with third parties beyond the push
  transports in §7.
- Data is encrypted in transit, and users can request deletion.

## 9. Tests

### 9.1 Go (KyCalendar)

- `internal/clientcore` unit tests, also run as WebAssembly in CI.
- A `gomobile bind` job, and host tests for the `mobile/` adapter.
- Server tests for every new route (§11), and the §9.3 revert proofs.

### 9.2 Android (KyCalendar-for-Android)

- **JVM unit tests** (no AAR), run in CI on all four variants:
  - sync state machine, outbox ordering, `409` hold;
  - locked-sync write refusal;
  - reminder planner windows, same-minute batching and the exact-alarm fallback;
  - the cancel-on-locked-sync rule, and the 72-hour sheet bound;
  - notification text per lock state;
  - push coalescer;
  - the copied keyring tests;
  - wipe tiers: a session end never wipes the device blobs;
  - brand and footer.
- **Golden vectors shared with the web,** run through the AAR (instrumented):
  - `testdata/v2-records.json`, `v2-actions.json`, `v2-parts.json`, `v2-trust.json`,
    `v2-pins.json` and `v2-split.json`, vendored with a drift check;
  - new: `v2-android-interop.json` (web-sealed objects opened on the phone, and the reverse);
  - new: `v2-reset.json` (handover, batch, digest, proof, and a forged reset with no handover that
    must fail);
  - new: `v2-sas.json`.
- **Instrumented tests on the CI emulator** (KVM API 35, as in KyMessages' `keyring-device-tests`):
  - the vectors;
  - the Keystore wrap and wipe;
  - `NoSubkeyAtRestTest`;
  - `KeyringCallbackActivity` state mismatch;
  - exact alarms with permission both granted and denied;
  - `BOOT_COMPLETED`;
  - accessibility checks (§10).
- **Release proofs on the Usagi phone** (Moto G Play 2024, API 34; instrumented runs stay off
  Major):
  - (a) a live staging first reset from a web-enrolled account, after which the web reads, refuses
    to sign, and sees the handover;
  - (b) locked-phone reminders under forced Doze (`dumpsys deviceidle force-idle`);
  - (c) reboot, and a missed reminder at first unlock;
  - (d) an FCM wake on `krotriPlay` and a UnifiedPush wake (ntfy) on `krotriFdroid`;
  - (e) a security wake after every session of the phone was revoked;
  - (f) the Custom Tabs allow-list;
  - (g) TalkBack.
- **End-to-end two-client staging tests:**
  - web edit, phone edit, both synced;
  - an invitation from the phone, answered on the web;
  - a share from the phone, opened on the web;
  - a key-change block on both clients;
  - a §4.6 restore;
  - a §4.5 pending reset, paused and confirmed.

### 9.3 Revert-proven gates

Each test must fail with its rule reverted, and the PR records the run.

| Rule | Test |
|---|---|
| Stale MFA, non-MFA, recovery-`acr` or password-only session refused | `TestHostedResetRequiresFreshMFA` |
| No `delivered` binding refused | `TestHostedResetRequiresKeyringDelivered` |
| First reset refused while a verified device is active | `TestHostedResetRefusedWithVerifiedDevice` |
| Proof over a different digest, cap, or key refused; `slot_upserts` and the handover inside the digest | `TestHostedResetProofBindsDigest` |
| Batch shape (recovery or passkey slot, two devices, missing `keyring` replacement, second upsert) | `TestHostedResetBatchShape` |
| A reset with no handover is refused by verifiers (Go and the AAR) | `TestV2FirstResetRequiresSignerHandover` |
| `signer-handover` refused unless the sole active signer, naming a verified kind, in the same batch | `TestV2SignerHandoverMatrix` |
| Every mutation on the account refused while a challenge is live (proofed or not, any device, including an outgoing Android device's chain append and object PUT), the reset then commits; pause, confirm and arbitration stay open | `TestHostedResetFreezesAccount` |
| A handover on a §4.5 batch is refused; a first reset without one is refused | `TestV2HandoverOnlyForSoleWebSigner` |
| Commit refused when any cutoff-set head moved | `TestHostedResetCASCoversCutoffSet` |
| Keyring slot seed rotated, so the old seed can't open the new account version | `TestV2ResetRotatesKeyringSeed` |
| Public-key non-reuse in `checkDevice` `add` | `TestV2DeviceAddRefusesKeyReuse` |
| Pending reset: no finalize before 72 h; finalize needs fresh MFA and `delivered` | `TestHostedPendingResetTwoPhase` |
| Pause stops the clock; unconfirmed pauses share one 24 h budget across all devices (sequential pauses from two linked devices can't exceed it); devices added after `started_at` can't pause | `TestHostedResetPauseBudget` |
| Contested reset needs arbitration and a 7-day delay; a double arbitration freezes signing | `TestHostedResetContestArbitration` |
| Pause route accepts a device proof with no session, and only there | `TestHostedResetPauseWithoutSession` |
| Push targets survive session revocation; security wakes reach them | `TestPushTargetsBoundToDevice` |
| Session revocation keeps device blobs (Android) | `WipeTierTest.sessionRevokedKeepsDevice` |
| `keyring-wrapped` write refused without step-up, without an approved `add`, on a stale version, or without the approved key's signature over the ciphertext digest (another fresh-MFA session with the public keys only can't write) | `TestHostedKeyringWrappedRestore` |
| Web refuses to sign once its signer is revoked | web `signer-revoked.spec` (real browser) |
| Org-root `admin-rekey` refused without a handover or another admin's signature | `TestV2AdminRekeyRequiresAttestation` |
| Existing launch refusals on `/reset` | kept |

### 9.4 Phase 0 measurements

Measured on the Usagi phone and recorded in this spec:

- AAR size;
- cold initialization time;
- chain-verification time and memory at `maxChainRecords`;
- opening 5,000 objects;
- an F-Droid from-source build dry run.

## 10. Accessibility

- **The agenda list is the primary accessible view.** Every event is one focusable row with a full
  spoken label: "Team sync, Tuesday 16 December, 10:00 to 10:30, Krotri calendar, 2 reminders".
- **The time grids** expose each event as a semantics node with the same label and custom actions
  (move, open). Dragging is never the only way to move an event.
- **Colour is never the only signal.** Each calendar's name is in the event's spoken label and in
  the legend. Calendar colours meet 3:1 against the surface in both palettes, and text meets 4.5:1.
- **Sizing:** font scaling to 200% (Compose tests at 1.0, 1.5 and 2.0), and touch targets of at
  least 48 dp.
- **Motion:** reduced motion follows `ANIMATOR_DURATION_SCALE`.
- **Locale:** the system locale, the 24-hour setting and the first day of the week.
- **Security surfaces:** the key-change sheet, the SAS screen and the pending-reset alert read
  numbers digit-grouped, and offer QR as an alternative, never as the only path.
- **Verification:** Espresso `AccessibilityChecks.enable()`, Compose semantics tests, and a TalkBack
  pass on the Usagi phone.

## 11. Work items

| # | Repo | Item | Days |
|---|---|---|---|
| **C-0** | KyCalendar | Phase 0: `internal/clientcore` extraction, `mobile/` adapter, CI `gomobile bind` job, the §9.4 measurements | 5 |
| **C-1** | KyCalendar | Native OIDC `start`/`exchange` and `keyring-binding` for bearer sessions (the Wave 3 Chat-row pattern: prefix quotas, a 14-day idle and 30-day hard cap, 100-day tombstones, distinct `session_revoked`/`session_expired`); `assetlinks.json` | 3 |
| **C-2** | KyCalendar | The reset challenge, the cutoff set, the account-wide freeze, `reset_cap`, `X-Ky-Reset-Proof`, shape checks, the compare-and-set over the whole cutoff set, and opening hosted `/reset` to this path only | 5 |
| **C-3** | KyCalendar | `contentkey`: `ResetIdentity` takes caller-supplied keys; `keyring` allowed as a replaced slot; slot-seed rotation; the seed-only `wrapped` form in `slot_upserts`; the `signer-handover` record and its CW5 exception; the verifier rule requiring it; `admin-rekey`; public-key non-reuse; the `reset-proof` label and `batch_digest`; vectors | 6 |
| **C-4** | KyCalendar web | The per-signature device-chain check, read-only mode and notice, the restore UI (SAS first) | 4 |
| **C-5** | KyCalendar | The two-phase pending reset; `reset-pause` record and verifier; the session-less pause proof; the confirm, contest, arbitration and freeze states; security wakes | 6 |
| **C-6** | KyCalendar | `internal/push`: device-bound targets, the FCM direct sender, the UnifiedPush sender, triggers, limits and security wakes | 4 |
| **C-7** | KyCalendar | `PUT /api/e2ee/v1/accounts/me/keyring-wrapped` (§4.6) | 2 |
| **K-1** | KyIdentity | The fixed `acr`/`amr` contract (MFA required; recovery and password-only refused); the `amr:kyr1` arbitration flow; a Calendar security-email trigger; register `calendar{,.staging}.krotri.app/auth/android/callback` (staging first) | 3 |
| **A-1** | KyCalendar-for-Android | Scaffold from KyNotes: flavours, brand, signing, CI, exported-component checks, demo and review paths, footer | 3 |
| **A-2** | ″ | The §3.2 copied parts; pending-seed store; lock screen; wipe tiers | 2 |
| **A-3** | ″ | AAR integration; Keystore seed blobs; first-reset UI with handover; pending-reset, pause and contest UI; SAS device add and revoke; restore approval | 6 |
| **A-4** | ″ | Room store, verified flags, read-only locked sync, outbox, conflicts, quarantine | 9 |
| **A-5** | ″ | Calendar UI: month, week, day and agenda views; the event editor with recurrence and time zones; tasks | 18 |
| **A-6** | ″ | Sharing, groups, safety numbers, key-change block, admin approvals | 5 |
| **A-7** | ″ | Invitations: inbox, planner, replies, external iMIP | 5 |
| **A-8** | ″ | Booking types (host), subscriptions, search | 4 |
| **A-9** | ″ | Reminders: planner, exact alarms, batching, 72-hour sheet, cancel-on-locked-sync, boot and time-zone handling; channels | 4 |
| **A-10** | ″ | Push: FCM and UnifiedPush, device-bound registration, coalescer, Settings | 3 |
| **A-11** | ″ | Accessibility pass, screenshot galleries (both brands), store listings, Play declarations | 4 |
| **A-12** | ″ | Device proofs and two-client staging tests | 5 |

**Total:** 38 server, web and KyIdentity days plus 68 Android days, which is **about 106
worker-days**. Allow a range of **90–115**. The biggest risks are the event editor (A-5), sync (A-4)
and the reset state machine (C-5).

## 12. Sequencing and what it takes to ship

### 12.1 Order

1. This spec: the coordinator's review, then the owner's answers to §13.
2. **Lanes:**
   - **Server:** C-0 first (it gates the AAR); then C-3 and K-1; then C-2, C-7 and C-5; then C-4
     and C-6.
   - **Android:** A-1 and A-2 start at once; A-4 and A-5 after C-0; A-3 after C-2 and C-3.
3. **Councils:** C-2/C-3 together, C-5, C-7, C-1, C-6 and K-1 are security PRs. Each gets its own
   council under the owner's 10 Dec rule, at up to 3 rounds each.

### 12.2 Release gate

The app ships only when all of these hold:

- C-1 to C-7 and K-1 are merged with their §9.3 revert proofs;
- C-4 is live on the cell;
- §9.2 device proofs (a)–(g) pass;
- `assetlinks.json` is verified live on staging, then on production.

### 12.3 Shipping alongside the Wave 3 apps

- **Not in the same release.** Wave 3 is about 14–17 worker-days and well under way. Calendar
  Android is about 106 worker-days, behind at least six councils.
- **Time:** with three lanes (server and web, Android core, Android UI) it takes **9–12 weeks**
  after this spec is approved, including council rounds. It could join a **later** Android release.
- **Cutting scope:** dropping the sharing UI and booking management saves about 8 days, but not
  critical-path time. That path is CW6 (C-2, C-3, C-5, K-1) plus the sync core (Q9).

## 13. Owner questions (with recommendations)

| # | Question | Recommendation |
|---|---|---|
| **Q1** | Show event titles in reminders while locked, using a reminder sheet limited to the next **72 hours** (§6.2), with the notification-history, listener and watch disclosure? | **Yes, on by default, with the toggle and disclosure.** Reminders that say only "Calendar reminder" fail the core job. The sheet is capped at the planner window plus margin. |
| **Q2** | Approve the lost-device reset of §4.5: 72 hours; a pause by any device active when the reset started, sharing one 24-hour unconfirmed budget; MFA to confirm; a contest resolved by `KYR1` arbitration and a 7-day second delay; and **a signing freeze when both sides pass arbitration**? Who unfreezes a double-arbitration account: support, or nobody? | **Approve.** For the double-arbitration case: **nobody, at launch.** Both sides keep reading, signing stays frozen, and the user starts over with a new account if needed. A support path would make Krotri staff an attack route. |
| **Q3** | Keep opened content in memory only (§5.2)? | **Yes for v1.** Phase 0 decides whether to revisit. |
| **Q4** | If F-Droid can't build the Go AAR from source, should `kyFdroid` leave the main repo until it can? | **Yes.** Our own F-Droid repo carries `krotriFdroid` meanwhile. No prebuilt AAR, and no Kotlin port. |
| **Q5** | Ship the self-hosted `ky` build after the hosted build? | **After.** |
| **Q6** | `webcal:` with a confirm screen in v1, and `.ics` import in v1.1? | **Yes.** |
| **Q7** | `FLAG_SECURE` opt-in, with recents thumbnails always blocked? | **Yes.** |
| **Q8** | Accept the §7.2 push metadata, including the higher priority of security wakes? | **Yes.** `w` is random per wake. |
| **Q9** | Full §1.1 scope? | **Full scope.** The cut saves about 8 days, none of them on the critical path. |
| **Q10** | The first phone revokes the web signer by default (web reads only), with the §4.6 SAS-first restore. Approve, with the freeze, the per-signature chain check and the handover? | **Approve.** It is CW6's default. The freeze (§4.3 step 4) and the web's per-signature check close the race, and the handover makes the switch verifiable. |
| **Q11** | A **sole** Org Admin who loses every device and resets loses `admin-signed` approvals until a re-root (§4.7). Accept, or require every Business org to name two Org Admins? | **Accept for launch, and nudge Business orgs to add a second Org Admin** in admin settings. Requiring two blocks small orgs. |

## 14. Threat model

| Adversary | What they get | Mitigation and residual |
|---|---|---|
| **Thief, phone locked, before first unlock since boot** | Nothing. Credential-encrypted storage is sealed. | — |
| **Thief, phone locked, after first unlock** | Reminder-sheet titles for the next 72 hours (if Q1 is on); the sealed store (opaque). | Device and identity keys need the device unlocked. The opt-in per-use auth toggle adds a prompt. |
| **Thief who knows the screen lock but not the MFA** | Everything the account can read and sign, until the device is revoked. | The user revokes it from another verified device. With none left, the user runs §4.5: the thief can pause it for at most 24 hours in total, across every device they hold or link, and can't confirm a pause without MFA. |
| **Thief with the phone, its lock and the MFA** (for example, Krotri Auth on the same phone) | The above, and the thief can confirm a pause. | The user's `KYR1` arbitration wins after 7 days unless the thief also holds `KYR1`. If they do, signing freezes (Q2). |
| **Attacker with password and MFA who ends every session** | Nothing from the phone. Session ends are Tier 2, so the phone keeps its device keys (§3.3). | Security wakes reach device-bound targets (§7.1), and the phone can pause. |
| **Attacker with password, MFA and `KYR1`, before any phone exists** | Everything the web signer has, including signing a `signer-handover` to their own phone. | The same trust as the web signer (CW5). Contacts see an attested key change, and the user's web sees the revocation and the security email. |
| **Other apps on the phone** | The exported `KeyringCallbackActivity` and the UnifiedPush receiver. | `state` checked in constant time. Wakes carry no data and change nothing. No content provider, no system calendar provider, immutable `PendingIntent`s. Notification-listener apps the user granted see fired reminders (§6.2). |
| **Root or malware in the app's process** | Keys in use, and opened content. | Out of scope, as for every native client. |
| **Compromised KyCalendar server** | The skeleton, sizes and timing (EE11). It can withhold or reorder sync and substitute keys at first contact. | Signed chains and pins. The phone verifies before it trusts anything. |
| **Compromised KyCalendar server forging a first-verified-client reset** | Without the keyring subkey it can't open `wrapped`, so it can't produce the `signer-handover`. | Verifiers reject a first reset without the handover (§4.2), and contacts keep their pins. **Residual:** a server can stage an **unattested** lost-device reset (§4.5); contacts see it as an unconfirmed key change, and must re-compare safety numbers. |
| **Compromised `id.krotri.app` bundle** | The keyring subkey, as for every suite app. | After the first phone, signing no longer depends on the web, and every later identity change is visible to contacts. |
| **FCM or UnifiedPush distributor** | Wake timing, frequency and priority for this device. | Random fixed-size wakes, debounced (§7). Q8. |
| **Hostile feed or external invitation** | Untrusted parts in the user's view. | `feed`/`mail` provenance shown as untrusted (EE4, EE23). Merge never takes addresses or alarms from where EE4(6) forbids. |
| **Main F-Droid `kyFdroid`** | — | Not in `assetlinks.json`, so it never runs the keyring flow on hosted Krotri. |
| **Backup or device transfer** | Nothing. | `allowBackup="false"`, with full extraction exclusions. |

**Residual risks this spec adds:**

1. The first verified client inherits pin state from the web era. Pins are marked inherited until
   re-compared.
2. The reminder sheet, and notification history, listeners and watches (§6.2).
3. Events that sync while the phone stays locked get their reminders only at the next unlock (§6.1).
   Cancellations take effect at once.
4. Heap copies of keys can't be guaranteed erased (Wave 3 §3.2). Kotlin briefly holds seed bytes
   at generation and unlock (§3.1).
5. Unattested lost-device resets (§4.5), and a signing freeze after double arbitration (Q2).
6. Rotating the slot seed at reset ends access for anyone holding only the **old** seed or an
   **old** account key version. It does not affect anyone holding the keyring subkey or a
   browser's cached KEK. They open the new `wrapped` by design, which is how the web keeps
   reading.

## What this spec does not decide

- iPhone, the bridge and Krotri Verify. Each reuses §4 and §7.
- Widgets (v1.1).
