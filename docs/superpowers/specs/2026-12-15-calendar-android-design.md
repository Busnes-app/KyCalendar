# Krotri Calendar for Android, KyCalendar design

Date: 2026-12-15. **Status: draft for council. Nothing here is built, and no app repository
exists yet. Do not build until this passes council and the owner answers §13.**
Author: agent, for the Krotri launch coordinator. No human has reviewed the prose.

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
| 11 Dec | CW6: the first-verified-client reset, default `web-keyring` revocation, reset authorization and fresh-key web restore must be designed, councilled and built before any verified non-web Calendar client ships. | §4 |
| 11 Dec | Push is a content-free wake followed by a fetch over the pinned channel. Play gets direct FCM from the cell, and F-Droid and GitHub get UnifiedPush (Chat ringing spec §3). | §7 |
| 13 Dec | Launch sequence: the cell first, then the Android apps. Calendar Android sat outside Wave 3. The owner now wants it started. | §12 |

## Summary

1. **A full calendar client, in a new repository `KyCalendar-for-Android`** (package
   `org.kysecurity.calendar`). It is built from the KyNotes-for-Android scaffold, the simplest of
   the four apps, and takes its keyring handoff code from KyMessages-for-Android.
2. **One crypto implementation.** The app calls the same Go packages the browser runs as
   WebAssembly (`internal/contentkey`, `internal/skeleton`, `internal/clientitip`,
   `internal/clientbooking`) through a `gomobile bind` AAR. Kotlin implements none of the
   Calendar formats. The keyring handoff stays the Wave 3 Kotlin and BouncyCastle code, which
   already passes the shared vectors (§3.1).
3. **The app is a verified client** (EE11, client kind `android`, which
   `internal/contentkey/v2records.go:96` already allows). It holds its own device keys and the
   account's identity key, wrapped under Android Keystore.
4. **The first phone on a hosted account takes over signing from the web** (§4, this spec's
   answer to CW6). The phone gets the account key and pin store through the keyring slot. It
   generates a new identity key and its own device keys, and commits one identity-reset batch
   (EE18, `ResetIdentity`, `internal/contentkey/v2lifecycle.go:1790`) that revokes the shared
   `web-keyring` signer with cutoffs. The server admits the batch only under a new
   `verified_client_reset` authorization, which binds fresh MFA, the keyring `delivered`
   evidence, proof that the new device holds its keys, and the full batch digest.
5. **An offline store that stays sealed.** It keeps the server's rows exactly as served:
   skeletons, sealed parts, chains and wraps. It indexes time ranges from the skeleton, which is
   already server-readable (EE3). It opens content in memory only, and a lock wipes that memory.
6. **Reminders are local exact alarms**, because VALARM is content and the server has no reminders
   (EE3). The app uses `USE_EXACT_ALARM`, which Play permits for calendar apps (§8).
7. **Push only wakes the app.** A fixed-size `{"w":…}` value tells the app to sync. Nothing in a
   push says what changed.
8. **Size:** about **55–65 worker-days** across KyCalendar (server, web and Go core),
   KyIdentity and the new app (§12). Calendar can't ship in the same release as the Wave 3
   apps. A realistic target is one follow-on release.

## 1. Scope

### 1.1 v1 (the first store release)

| Area | v1 behaviour | Go core used |
|---|---|---|
| **Personal calendars and tasks** | Month, week, day and agenda views. Event editor with recurrence (RRULE, EXDATE, overrides), all-day, time zones, location, notes, attendees and reminders. Task lists with due dates, completion and subtasks. Create, rename, recolour and delete calendars (signed `create`, sealed metadata, EE3, `v2meta.go`). | `skeleton.SplitV2`/`MergeV2`/`FoldV2`, `contentkey` parts, `v2meta` |
| **Shared calendars** | Receive shares and group grants. Share personal calendars directly and to groups (EE6, EE21). Remove holders and rotate (EE9). Pending shares. Safety numbers on every contact and member page, and the key-change block (Launch trust). | `v2sharing.go`, `v2grant.go`, `v2roster.go`, `v2trust.go`, `v2pins.go` |
| **Invitations** | Send, receive, reply and update (EE8). Internal delivery through the sealed inbox, and external iMIP through the outbox to KyPost (EE10). The phone completes skeleton-only messages as the sending device, which the web can't do (`internal/clientitip/complete.go:58-60`). | `internal/clientitip` |
| **Booking pages (host side)** | Booked holds appear as events. The app lists, shares, pauses and deletes booking types, and rotates their links. It creates and edits booking types through the same client calls the web uses (§5.5). Visitors still book in their own browser (EE14). | `internal/clientbooking`, `v2booking.go` |
| **Outside calendars** | Subscribe to an ICS or `webcal:` link: the client creates the calendar and the server fetches the feed (E2EE spec "Outside calendars"). The app shows the last refresh, the last check and any error, offers a manual refresh at most once a minute, and marks feed content as untrusted (EE4). | sync API, `POST /api/subscriptions` |
| **Search** | On the device only (EE16), over content opened in memory (§5.3). | — |
| **Org admin key surfaces** | Approve roster changes under `admin-signed` (EE7, EE22). Sign the org-root genesis only once the Org Admin claim contract exists (web design §1.3a). | `v2authz.go` |
| **Device management** | Add another verified device by six-digit SAS and QR (EE18, `LinkSAS`, `v2trust.go:166`). Revoke a device. Compromise recovery (`CompromiseRecovery`, `v2lifecycle.go:1498`). The opt-in fresh-key web-signing restore (§4.5). | `v2lifecycle.go` |

### 1.2 Not v1

- **The system calendar provider, a sync adapter, and `READ_CALENDAR`/`WRITE_CALENDAR`.** Owner,
  5 Dec. No other app can read Krotri events. Home-screen widgets are an in-app feature for v1.1
  and read the in-memory view only while the app is unlocked.
- **Two-way Google and Microsoft sync** (E2EE spec, out of scope for launch).
- **Importing `.ics` files** from other apps. v1.1, behind a confirm screen, because the client
  can seal imported items itself. Owner question Q6.
- **iPhone.** The Chat ringing spec's §8 "copy migration to iOS" applies later.
- **Local MCP.** The bridge owns it (EE11).
- **Self-hosted (`ky` brand) enrollment with a recovery code.** The Ky build runs against a
  self-hosted KyCalendar with `EnrollVerified` (`v2lifecycle.go:652`) and its `device` and
  `recovery` slots. It ships after the hosted build. Owner question Q5.

## 2. App shell, flavours and channels

The app copies the KyNotes-for-Android shell (`app/build.gradle.kts:94-130` at `fedeb10`) and its
`AGENTS.md` rules:

- `minSdk = 31`, `targetSdk = 36`; flavour dimensions `brand` (`krotri`, `ky`) and `channel`
  (`play`, `github`, `fdroid`). `androidComponents.beforeVariants` drops `kyPlay` and `kyGithub`,
  which leaves `krotriPlay`, `krotriGithub`, `krotriFdroid` and `kyFdroid`.
- **Krotri brand:** label `Calendar`, display name **Krotri Calendar**, Heather colours from
  `ky-ui` `src/brand-krotri.json`, and the footer "Krotri, built on Ky Technologies." Built in:
  `https://calendar.krotri.app` (staging `calendar.staging.krotri.app`). No server address entry,
  as in the 4 Dec sign-in rule.
- **Ky brand:** label `KyCalendar`, the Busnes palettes from `src/brand.json`, and server address
  entry.
- **Distribution:** Krotri builds go to Google Play (Play App Signing), GitHub releases and our
  own F-Droid repo, signed by us. F-Droid builds and signs `kyFdroid` for the main repo. The
  fdroid and github flavours contain no Google code: no Firebase and no Play Services (§7.2).
- **Hardening, copied as is:** `allowBackup="false"`, `dataExtractionRules` that exclude every
  cloud-backup and device-transfer domain, `usesCleartextTraffic="false"`, system CAs only, the
  `CertFloor` OkHttp client with redirects disabled, `checkExportedComponents*` with an explicit
  allow-list, and the store-reviewer paths (offline **Try demo**, plus the `KR-` review code
  against `calendar.demo.krotri.app`).
- **App Links only.** The one callback is `https://calendar.krotri.app/auth/android/callback`
  with `autoVerify="true"` (Wave 3 §2.3 step 6). The device-link QR carries data, not a URI the
  OS dispatches. Share and booking links are `https://` App Links on the same host. The app
  declares no custom scheme of its own.
- **Opening `webcal:` from another app** is an incoming external scheme, not one of our
  callbacks. The app always shows a confirm screen ("Subscribe to *host*?") and never subscribes
  silently. Owner question Q6.

## 3. Keys on the phone

### 3.1 The Go core through gomobile (recommended), not a Kotlin port

**Recommendation: one `gomobile bind` AAR built from this repository.** EE5 already decided this
("Android uses a `gomobile` binding"). This spec confirms it and adds the conditions below.

- **Why not port to Kotlin.** The Calendar client core is not a handful of HPKE calls, as the
  Wave 3 handoff is. It is the chain core, the signed-record verifiers, the pin store, the
  sharing and lifecycle planners, the skeleton split, merge and fold, the iTIP planner, and booking
  sealing: tens of thousands of lines, with bounds such as `maxChainRecords` that guard against a
  hostile server (`internal/contentkey/AGENTS.md`). A second implementation would double the
  council surface. It would also drift from `testdata/v2-*.json` exactly where a drift breaks
  safety, for example in a dominator or a cutoff check.
- **Why Wave 3 still uses Kotlin for the handoff, and Calendar keeps it.** The keyring handoff is
  small and frozen, and it already passes the `0a` vectors in BouncyCastle 1.87 in all four
  apps. Calendar copies KyMessages-for-Android's `core/keyring/*`, `KeyringCallbackActivity`,
  `CustomTabsBrowserResolver` and `KeyringSubkeyStore` and their tests unchanged. Go starts only
  after the subkey is open.
- **Shape of the binding.** A new pure package, `internal/clientcore`, holds the byte- and
  JSON-in, byte- and JSON-out operations the clients need. `cmd/calendarwasm` (today `generate`,
  `openHandoff`, `splitObject`, `safetyNumber` and booking, `cmd/calendarwasm/main.go:57-118`)
  becomes a thin `syscall/js` adapter over it. A new `mobile/` package becomes the thin gomobile
  adapter. Each operation is a function from `[]byte` to `([]byte, error)`, because gomobile
  types are limited and so that both adapters stay a few lines long. The web's W3 and W4
  operations move into `clientcore` as they land, so web and Android gain features together.
- **Key handles, not key bytes, across the boundary.** Private keys live in a Go-side keystore
  object, an opaque handle that Kotlin holds. Kotlin only ever sees: sealed key blobs to persist
  (§3.3), public keys, records and envelopes. `Close()` zeroes the Go-side buffers, within the
  same erasure limits Wave 3 §3.2 states.
- **Conditions measured in phase 0 (unverified today):**
  - AAR size per ABI (`arm64-v8a`, `x86_64`), under 20 MB compressed for arm64;
  - cold initialization under 300 ms on the Moto G Play 2024;
  - peak memory while verifying a 4,096-record chain;
  - a reproducible F-Droid build. The main F-Droid repo must build `kyFdroid` from source, with
    the Go toolchain pinned by `go.mod` and the NDK. Other Go-based apps are on F-Droid, but
    this build is unverified for this module.
  - If F-Droid can't build it, the fallback is owner question Q4, and never a Kotlin port.
- **CI in this repository:** `gomobile bind -target=android` builds on every PR that touches
  `internal/clientcore`, `internal/contentkey`, `internal/skeleton`, `internal/clientitip` or
  `internal/clientbooking`, like the existing "Client crypto as WebAssembly" step. The new
  `mobile/` package has a server-build guard: `TestServerBuildOpensNoSlot` still holds, because
  `cmd/server` never imports it.

### 3.2 Getting the keyring subkey (Wave 3, unchanged)

The app runs Wave 3 §2.3 exactly, under KyCalendar's existing confidential `client_id`
`kycalendar`:

1. Check the compiled-in origin pin and App Link verification (`DOMAIN_STATE_VERIFIED`,
   `isLinkHandlingAllowed`). A build whose signature is not in `assetlinks.json`, such as the
   main F-Droid `kyFdroid`, never attempts the flow on hosted Krotri. It shows a locked screen
   that points to the official builds (Wave 3 §8.1).
2. Generate an ephemeral X-Wing seed and a PKCE pair. Call `POST /api/sso/kysignon/native/start`
   (new route, §11).
3. Open an allow-listed Custom Tabs browser to `id.krotri.app`. The user signs in or unlocks with
   `KYR1`, and taps to continue.
4. `KeyringCallbackActivity` receives the App Link, strips `#kh=` and checks `state`. The app then
   calls `POST /api/sso/kysignon/native/exchange` and claims the 60 s binding. It opens the subkey
   with the canonical `H` transcript.
5. **The subkey is used, then dropped.** Calendar needs it only to open the `keyring` slot during
   first-verified-client reset (§4) or account recovery (§4.4). Once the phone has its own
   `device` slot, it never needs the subkey again. **Calendar does not cache the subkey** (a
   deliberate difference from Wave 3 §4). Its `wrapped` blob also holds the web signer's keys,
   so a cached subkey on the phone would make every phone compromise a web-signer compromise too.

### 3.3 What the phone stores and how

| Secret | Generated | At rest | Unlocks with |
|---|---|---|---|
| Device X-Wing and hybrid signing keys (EE2, EE20) | In Go on the phone | Go-sealed blob, wrapped by a Keystore AES-256-GCM key (`org.kysecurity.calendar.device.v1`, StrongBox with TEE fallback, `setUnlockedDeviceRequired(true)`) in `noBackupFilesDir` | Device unlocked; with the opt-in toggle (Wave 3 D1), also per-use device credential |
| Identity key (hybrid, versioned) | On the phone at reset (§4) or received over SAS (EE18) | Sealed to the device X-Wing key (`SealIdentityKeyV2`, `v2lifecycle.go:290`); that blob sits beside the device blob | The device key |
| Account key, inbox key, calendar and group keys | Opened from `device`-slot wraps on demand | Never stored opened; only the server's wraps are kept | The device key |
| Local cache key (§5.2) | Random, on the phone | Keystore AES-256-GCM, `setUnlockedDeviceRequired(true)` | Device unlocked |
| Reminder sheet key (§6.2) | Random, on the phone | Keystore AES-256-GCM **without** the unlocked-device requirement, credential-encrypted storage only | After the first unlock since boot |
| Session credential | Native exchange | Wave 3's session-key pattern (not unlocked-required, so sealed sync runs while the screen is locked) | — |

- **Wipe tiers:** Wave 3 §4's three tiers, with "subkey" read as "device and identity blobs":
  - Tier 1 is confirmed revocation, sign-out, or a device `revoke` the app sees in its own device
    chain. It wipes everything.
  - Tier 2 is any other `401` from the pinned origin. It wipes the session and the in-memory
    keys, and keeps the sealed store and the device blobs until re-authentication says "same
    account" (resume) or "revoked or different" (Tier 1).
  - Tier 3 is explicit `session_expired` or a transient error. It prompts for sign-in only.
- **Never silently regenerate keys.** `KeyPermanentlyInvalidatedException`, or a missing Keystore
  alias, means "this phone lost its device key". The phone is then a lost device: it shows the
  §4.4 recovery screen, and it never re-enrolls quietly under the same device ID.
- **Recents and screenshots:** `setRecentsScreenshotEnabled(false)` on all screens with
  content. `FLAG_SECURE` is opt-in in Settings, because it blocks accessibility screen readers
  on some OEMs and blocks user screenshots (Q7).

## 4. Becoming a verified client: the CW6 design

The hosted web design defers four flows to "the verified-client spec" and makes them a hard
prerequisite (web design §2.5, CW6). **This section is that design for the Android client.**
The bridge, iPhone and Krotri Verify reuse it. It also answers the three requirements council
round 3 raised (web design §2.5, items 1–3), in §4.6.

### 4.1 The starting state

A hosted account at launch has the following (web design §1.1, §2.4):

- one `keyring` slot, whose `account_wrap` seals the account key and whose `keyring/1` `wrapped`
  holds the slot seed plus the logical web device's X-Wing and signing keys;
- a device chain with one `web-keyring` device;
- an identity key that was erased after web enrollment (EE18: "the account's first verified
  client always makes a new identity key version");
- a pin store sealed to the account key (`SealPins`, `internal/contentkey/v2pins.go:522`);
- no `device`, `recovery` or `passkey` slot (CW2).

Hosted `POST /api/e2ee/v1/accounts/me/reset` refuses every caller at launch
(`internal/api/e2ee_auth.go:181-200`, `internal/api/e2ee_chains.go:381-390`).

### 4.2 First-verified-client reset, step by step

1. **Sign in with fresh MFA.** The native start (§3.2) asks KyIdentity for `prompt=login`,
   `max_age=0` and the MFA `acr`. KyIdentity already issues `auth_time`, `amr` and `acr`
   (`internal/oauth/authentication.go:31-33`). The exchange records them on the new session.
2. **Open the account state through the keyring.**
   - With the one-use subkey, open the `keyring/1` `wrapped` bundle. Take **only the slot seed**:
     the phone zeroes the web device keys at once and never uses them.
   - Then `OpenAccountFromSlotV2` (`v2lifecycle.go:159`) yields the account key, and through it
     the inbox key, the pin store, and every wrap the account holds.
   - Verify all of it against the account's signed bundle and chains, exactly as an unlock does.
   - **Trust stated plainly:** this transfer trusts the keyring, which is the same root the web
     trusts today. The phone can't be more certain of the pre-reset state than the web was. So
     it marks every pin it inherits **inherited from web**, and asks the user to compare safety
     numbers again for verified contacts (Launch trust).
3. **Generate new keys on the phone:** device X-Wing and signing keys, and a new identity key
   version.
4. **Ask the server for a reset challenge.** The phone calls
   `POST /api/e2ee/v1/accounts/me/reset/challenge` with the new device's public keys. The server
   checks the four preconditions of §4.3 and returns a one-time `reset_cap`. The capability is
   sealed with `SealEnrollmentCapability`, the same X-Wing sealed-packet helper hosted enrollment
   uses, to the new device's X-Wing public key. It is valid for 5 minutes and single-use, and it
   binds `org_id`, account, session, the new device ID and public keys, and the pre-reset device
   and slot chain heads.
5. **Build one batch with `ResetIdentity`** (`v2lifecycle.go:1790`). The batch contains:
   - a new bundle naming the previous bundle's hash and cutoffs for the old identity key and the
     `web-keyring` device;
   - a device-chain `revoke` of `web-keyring` with cutoffs, then an `add` of the `android` device;
   - slot records: a `remove` and re-`add` of the `keyring` descriptor under the new identity,
     and an `add` of this phone's `device` slot;
   - new account and inbox key versions, wrapped to the phone's `device` slot and to the
     `keyring` slot, so the web keeps reading. The new version keeps EE9 forward security,
     because the old account key was exposed to the web;
   - the rotation plan for every calendar and group the account holds (EE9(3));
   - pin records.
6. **Replace the keyring `wrapped` bundle with a seed-only bundle** (a new versioned bundle form
   inside the same `keyring/1` envelope, purpose `slot-seed`, CW1 label unchanged). From then on
   the web unlocks and reads, but holds no signer: it becomes an unverified web session as EE18
   describes. This is the **default `web-keyring` revocation** of CW6.
7. **Commit.** The phone uploads the batch with
   `X-Ky-Reset-Proof = hybridsig(new device key, bind("kycalendar/e2ee/v2/reset-proof", reset_cap, batch_digest))`.
   `batch_digest` is the compact typed digest of the whole batch, in the same shape as
   `WebEnrollment`'s (`internal/contentkey/AGENTS.md`, hosted enrollment). The server commits
   the batch atomically, and only while the heads that `reset_cap` names are still current.
8. **Afterwards.** The phone zeroes the subkey and the slot seed. Other devices and contacts see a
   key change. KyIdentity sends the account's security email: "A phone became your Calendar's
   signing device." All web sessions switch to reading only at their next sync, with a one-line
   notice that links to §4.5.

### 4.3 The `verified_client_reset` authorization (server)

The server accepts a hosted reset batch only when **all** of the following hold. It checks them
in one transaction at `/reset/challenge` and again at commit:

1. **Fresh MFA:** the session came from a native exchange whose ID token had
   `acr = urn:kysignon:acr:mfa` and `auth_time` no more than 10 minutes before the challenge.
   `amr` must hold a second factor, and a password-only `amr` is refused. This needs a KyIdentity
   contract that fixes those claim values (§11, K-1).
2. **Keyring possession:** the same native flow's keyring binding was claimed with
   `delivered = true` no more than 10 minutes earlier. That proves this flow held the Calendar
   subkey, which only a trusted `id.krotri.app` browser or `KYR1` yields.
3. **No active verified device:** the account's device chain has no active device whose kind is
   not `web-keyring`. Section 4.4 covers the other case.
4. **Proof of possession bound to the digest:** `X-Ky-Reset-Proof` verifies under the new device's
   signing key named in the batch's `add`, over the exact `reset_cap` and the server's own
   recomputed `batch_digest`. The `reset_cap` decrypts only with the new device's X-Wing key, so
   proving knowledge of the cap's bytes proves possession of both keys.

The server also checks the batch's shape. The batch must:

- revoke exactly the active `web-keyring` device;
- add exactly one device of a verified kind;
- keep exactly one `keyring` slot and add exactly one `device` slot;
- add no `recovery` or `passkey` slot (CW2);
- wrap the new account version to exactly those two slots.

`web-keyring` proofs and proof-less calls stay refused on `/reset`, as at launch.

### 4.4 Lost phone, and resets once a verified device exists

- **The user still has another verified device:** device add by SAS (EE18) and `RevokeDevice`
  (`v2lifecycle.go:1225`) handle it. No keyring-authorized reset is needed.
- **Every verified device is lost, but the user has `KYR1` or a trusted browser:**
  - The same flow runs, with precondition 3 replaced by a **pending reset**. The server records
    the challenge and notifies every active verified device by push and in the app. It also
    tells the user by security email. The reset commits only after **72 hours**, unless a
    verified device signs `reset-veto` first.
  - The phone shows the wait and lets the user cancel.
  - The batch then follows `ResetIdentity`'s no-surviving-device path, with recovery deltas,
    every old device revoked and new account keys.
  - Owner question Q2 covers the delay.
- **Keyring lost as well:** the account is locked permanently, as for every suite app (owner,
  9 Dec; web design §1.5).

### 4.5 Opt-in fresh-key web-signing restore

Some users want the web to sign again (shares and rosters from a laptop). The restore:

1. In web Settings, the user starts "Let this browser sign".
2. The browser generates **fresh** web device keys. With KyIdentity step-up, it writes a new
   `keyring/1` `wrapped` bundle (slot seed plus the new device keys).
3. The browser and the phone run the EE18 SAS. The phone signs a `web-keyring` device `add` and
   a new bundle.
4. `checkDevice`'s `add` (`internal/contentkey/v2chains.go:468-474`, which today refuses only a reused device ID) gains a rule: an `add` that
   reuses **any** previously added device's X-Wing or signing public key, under any device ID,
   is refused. So the revoked launch signer's keys can never come back.

The web's capability matrix (CW5) is unchanged for the restored signer.

### 4.6 How this answers council round 3 (web design §2.5)

| Requirement | Answer |
|---|---|
| **[High] 1.** `verified_client_reset` binding: no MFA-assurance contract, no new-device proof of possession, not bound to the full reset digest. | §4.3 items 1, 2 and 4 cover it: a fixed `acr`/`amr`/`auth_time` contract (K-1), `delivered` evidence, a cap sealed to the new X-Wing key, and a hybrid signature over the cap and the server-recomputed `batch_digest`. |
| **[High] 2.** How a first verified client gets the account key and pin state; HPKE/SAS-bound transfer; the new client generates the replacement identity key and authorizes the reset. | Section 4.2 steps 2 and 3. With no verified peer, there is no SAS. The transfer goes through the keyring slot, whose `#kh=` HPKE handoff is bound to the App Link and to this flow's ephemeral key (Wave 3 §2.1), and pins are marked inherited. The new client generates the identity key and signs the batch. A later device uses EE18 SAS. |
| **[Medium] 3.** Work items with revert-proven gate tests, and gating shipment on them. | Section 11's items C-1 to C-6, each with the revert test named in §9.3. The release gate is §12.2. |

## 5. Offline store and sync

### 5.1 Sync (EE13)

- **Transport:** the existing `/api/e2ee/v1/` routes (`internal/api/e2ee_sync.go:30-66`) with
  `Authorization: Bearer <session>`. `internal/auth/session.go:283-286` already accepts bearer
  sessions, and `mixedSigningCredentials` refuses a bearer token alongside a cookie
  (`internal/api/e2ee_auth.go:130-142`). Every request carries `X-Ky-Device-Proof`
  (`DeviceProofMessage`, `e2ee_auth.go:78-86`), bound to the session's token hash.
- **Native session binding.** Today the server derives the web proof binding from the session
  (`webProofBinding`, `e2ee_auth.go:88-96`). Native sessions use the same derivation, keyed by
  the bearer session's token hash. The phone learns it once from the exchange response, and it
  is never derived from the raw token on the phone.
- **The loop:**
  - Pull per-calendar change feeds with sync tokens and `limit` paging, then wraps, chains,
    pending shares, the inbox and the pin store. Verify everything before storing any of it as
    trusted. Anything that fails verification is kept apart and never shown (§5.2).
  - Write with conditional PUT and DELETE (`If-Match`, `parts_version` CAS). Keep a local outbox
    of pending edits, replayed in order.
  - **On a `412`:** fetch the server copy and re-merge with `MergeV2`. If the same property
    changed on both sides, keep both copies and show a conflict banner, as KyNotes' conflict
    copy does.
- **When it runs:**
  - in the foreground on app open and every 60 s while visible;
  - as a WorkManager job on every push wake (expedited) and periodically every 6 hours
    (network-constrained).
  - Sealed sync needs no keys, so it runs while the screen is locked. Opening content happens
    only while the device is unlocked (§6.3).

### 5.2 The store

- **Room on SQLite, inside credential-encrypted app storage.** Tables mirror the server's shapes:
  - `objects`: calendar, name, ETag, `parts_version`, the skeleton bytes and the sealed part
    bytes, exactly as served;
  - `chains`, `wraps`, `inbox`, `pins`, `outbox` and `sync_state`.
- **The range index comes from the skeleton.** `DTSTART`, `DTEND`/`DURATION`, `RRULE`, `RDATE`,
  `EXDATE`, `RECURRENCE-ID`, `STATUS` and `TRANSP` are in the readable set (EE3,
  `internal/skeleton` `readableV2`). The month and week views can therefore expand recurrences
  and lay out boxes without opening anything. The index holds nothing the server can't see.
- **Opened content lives in memory only.** Titles, locations, notes, attendee names and alarms
  are opened by the Go core while the device is unlocked. They are held in an LRU keyed by
  `(calendar, name, ETag)` and wiped on lock, on sign-out and when the app is backgrounded for
  5 minutes. The disk never holds an opened part. **Owner question Q3** offers an encrypted
  opened-content cache, for speed on large calendars.
- **Quarantine:** rows that fail a signature, chain or AAD check sit in a `quarantine` table, so
  sync stays idempotent. They are never shown and never sent back to the server.

### 5.3 Search

Search runs over content opened in memory (EE16). At unlock the app opens the visible window
(±13 months) in the background, and opens other periods lazily. A personal calendar holds
thousands of objects, and decrypting a few thousand small parts takes seconds, so the app needs no
persistent index (to be confirmed in phase 0, §9.4). The search index is wiped with the LRU.

### 5.4 Sharing, invitations and keys

- **Pending shares:** a sync pass that finds pending shares runs the EE9(2) due check, then the
  sharing planners. It wraps only under the latest signed grant or roster and only to keys in the
  target's pinned bundle (Sharing step 3).
- **The key-change block** is a full-screen sheet with both safety numbers. It is the only path
  to accepting a changed key. While a contact or member is blocked, the app doesn't share to
  them, sign rosters naming them or seal invitations to them. Display keeps working.
- **Invitations:** `clientitip` plans the outgoing messages, seals envelopes to recipients' inbox
  keys, and seals external iMIP to the build-pinned KyPost key. That key comes from
  `kypost-pins.json` embedded **in the AAR at release**, never from a server (EE10). The inbox is
  opened with the inbox key, and replies and updates fold into the organizer's copy.

### 5.5 Booking types (host side)

The app reuses the hosted booking routes (`internal/api/hosted_routes.go:52-63`) and the
`clientbooking` and `v2booking` code the web's booking sealing uses (#340). Creating a type seals
its public fields and keys in the Go core. The visitor flow stays in the visitor's browser
(EE14). The share sheet shares the type's `https://` link.

## 6. Notifications and reminders

### 6.1 Reminders are local exact alarms

- VALARM is content (EE3), and the server has no reminder engine. The phone schedules every
  reminder itself.
- **Permission (API 31+):**
  - `USE_EXACT_ALARM` (API 33+), which is auto-granted, and which Play policy reserves for apps
    whose core function is an alarm clock or **a calendar**;
  - `SCHEDULE_EXACT_ALARM` with `android:maxSdkVersion="32"` for API 31–32. There it is granted
    at install, but the user may revoke it.
  - The app checks `AlarmManager.canScheduleExactAlarms()` on every schedule pass and listens for
    `ACTION_SCHEDULE_EXACT_ALARM_PERMISSION_STATE_CHANGED`. When it can't schedule exactly, it
    falls back to `setWindow` with a 10-minute window and shows a Settings card ("Reminders may be
    late").
- **API:** `setExactAndAllowWhileIdle` for each reminder (not `setAlarmClock`, which is for
  alarm-clock apps and shows the status-bar alarm icon). No full-screen intent: Play restricts
  `USE_FULL_SCREEN_INTENT` to calling and alarm-clock apps on API 34+.
- **The planner** keeps at most the next 48 hours scheduled with AlarmManager, plus one "re-plan"
  alarm at the 24-hour mark. That keeps the live alarm count small (Android caps pending alarms
  per app) and lets changes take effect without rescheduling everything.
- **Rescheduling triggers:**
  - `BOOT_COMPLETED`, which runs after the first unlock because the app is not direct-boot aware;
  - `TIME_SET`, `TIMEZONE_CHANGED` and `MY_PACKAGE_REPLACED`;
  - every sync that changes an object with alarms, and every unlock.
- **After reboot:** reminders that fell due before the first unlock are shown as "missed" at
  first unlock, never silently dropped.
- **Notification permission:** `POST_NOTIFICATIONS` is requested in context the first time the
  user sets a reminder or accepts an invitation, never on first launch.

### 6.2 What a locked phone shows

Opening a title needs the device unlocked (§3.3). Reminders usually fire while the phone is
locked. Therefore:

- **The reminder sheet.** Each planner pass, while the device is unlocked, writes the display text
  for the next 7 days of reminders (title, start time, location) to a file. The file is sealed
  under the reminder sheet key: Keystore, credential-encrypted storage, usable after first unlock
  but not tied to the screen being unlocked. The alarm receiver reads only this file.
- Notifications use `VISIBILITY_PRIVATE` with a public version ("Calendar reminder · 10:00"), so
  the user's lock-screen setting decides whether the title shows.
- A Settings toggle, **"Show event details in reminders while locked"**, is on by default (Q1).
  When it is off, no sheet is written and reminders show the public version until unlocked.
- **The trade, stated plainly:** with the sheet on, up to 7 days of upcoming titles are readable
  to someone who unlocks the phone's credential storage once after boot, without the screen
  being unlocked at that moment. The device and identity keys stay unreadable.

### 6.3 Other notifications

| Channel | Importance | Fires on | Locked-phone text |
|---|---|---|---|
| Reminders | High | Local alarm | Per §6.2 |
| Invitations and replies | Default | A wake, then a sync, then the inbox opened (when unlocked) | "New calendar invitation". Details appear after unlock, when the app opens the envelope. |
| Sharing and keys | Low | A new share received, a key-change block, a pending reset (§4.4) | Generic text |
| Feed errors | Min | A subscription in backoff for more than 24 h | Generic text |

## 7. Push

### 7.1 The contract (Chat ringing spec, generalized)

- **Payload:** exactly `{"w":"<43-char base64url>"}`, the Chat ringing spec's §4.4 shape, a fixed
  size with no type, IDs or content.
- **Meaning: "sync now".** Calendar needs no ring state and no claim route. A wake starts one
  expedited sync over the pinned channel, and the sync itself tells the app what changed. A
  replayed or forged wake costs one sync. The app coalesces wakes to at most one sync per 30 s.
- **Server, a new `internal/push` package:**
  - `PUT /api/e2ee/v1/push` and `DELETE /api/e2ee/v1/push` with a bearer session and a device
    proof, body `{transport: "fcm"|"unifiedpush", token, p256dh?, auth?}`;
  - targets bound to the session, at most 10 per user;
  - UnifiedPush endpoints checked against private ranges at registration and at dial time;
  - tokens sealed at rest under `KY_ENCRYPTION_KEY`.
- **Wake triggers:** a new inbox row; a change on a calendar the user holds, where the change
  came from another device or from the server (a feed refresh, a booking hold, a room patch); a
  new wrap or pending share; a device-chain change (a revoke must reach the phone fast); a pending
  reset (§4.4).
- **Limits:** debounce per target (at most one wake per 60 s, and the latest trigger wins), plus
  per-user hourly and per-org ceilings sized like Chat's §4.5. Wakes go at `NORMAL` priority,
  because nothing in Calendar is ring-urgent and Android demotes apps that send silent
  high-priority pushes.

### 7.2 Transport per build

| Build | Server | Transport |
|---|---|---|
| `krotriPlay` | Hosted cell | Direct FCM from the cell, through the shared Firebase project (the KyPost #842 pattern). The hosted build refuses relays. |
| `krotriPlay` | Self-hosted | Not possible: Krotri builds pin hosted origins |
| `krotriGithub`, `krotriFdroid`, `kyFdroid` | Any | UnifiedPush (RFC 8291) with a KyCalendar VAPID key. No Google code. |
| Any | No transport | The 6-hourly job and in-app sync only. Settings says "Updates arrive when you open Calendar". Reminders are unaffected, because they are local. |

**Metadata leaked to FCM or the distributor:** that this device gets Calendar wakes, and when and
how often. Because of the debounce, wake timing reveals roughly when someone edits a shared
calendar or sends an invitation, and nothing about who or what. That is the same class of
metadata the owner accepted for Chat (ringing spec Decision 1). Q8 asks the owner to accept it for
Calendar.

## 8. Play policy and store declarations

| Item | Declaration |
|---|---|
| `USE_EXACT_ALARM` | The Play Console exact-alarm declaration: core function **calendar**. Fallback if refused: `SCHEDULE_EXACT_ALARM` on every API level, with the in-app grant flow (§6.1). |
| `POST_NOTIFICATIONS` | Runtime, requested in context. |
| `RECEIVE_BOOT_COMPLETED` | Reschedules reminders. |
| `INTERNET`, `ACCESS_NETWORK_STATE` | Sync. |
| `CAMERA` (optional, `required="false"`) | Only for scanning the device-link QR (EE18). The six-digit SAS works without it. |
| `<queries>` for `CustomTabsService` and browser `VIEW` intents | Browser allow-list resolution (Wave 3 §2.2). No `QUERY_ALL_PACKAGES`. |
| Not requested | `READ_CALENDAR`, `WRITE_CALENDAR`, `READ_CONTACTS`, location, `USE_FULL_SCREEN_INTENT`, foreground service types. |
| Data safety | Calendar content, attendee addresses and names are end-to-end encrypted. The readable skeleton (times, recurrence, attendee addresses and scheduling status, EE3) is processed by the service. No analytics, no ads, no data shared with third parties. Data is encrypted in transit. Users can request deletion. |
| Account deletion | An in-app link and a web link to KyIdentity account deletion, as the other Krotri apps have. |
| Target API | 36, which meets the current Play target requirement. |
| App Links | `calendar.krotri.app/.well-known/assetlinks.json`: Play App Signing plus our GitHub and F-Droid-repo certificates. Staging certificates only on `calendar.staging.krotri.app` (Wave 3 D5). |
| Store reviewer | Offline **Try demo**, plus the `KR-` review code (store-reviewer rules of 4 Dec). |

## 9. Tests

### 9.1 Go (KyCalendar)

- `internal/clientcore` unit tests, also run as WebAssembly in CI, as `contentkey` and
  `skeleton` are.
- A `gomobile bind` build job, plus `mobile/` adapter tests run on the host.
- Server tests for every new route (§11), including the §4.3 rules and the revert proofs in
  §9.3.

### 9.2 Android (KyCalendar-for-Android)

- **JVM unit tests** (no AAR): the sync state machine, outbox ordering, reminder planner windows
  and exact-alarm fallback, notification text per lock state, the push coalescer, the keyring
  handoff (the copied Wave 3 `KeyringVectorsTest` and `KeyringProtocolAndPolicyTest`), wipe
  tiers, and the brand and footer config. These run in CI on all four variants, as in the
  KyNotes `AGENTS.md` verification list.
- **Golden vectors shared with the web, run through the AAR** (instrumented, because the AAR's
  `.so` files don't load on the host JVM). The tests consume `testdata/v2-records.json`,
  `v2-actions.json`, `v2-parts.json`, `v2-trust.json`, `v2-pins.json` and `v2-split.json`,
  vendored into the app with a drift check like KyNotes' `safety-vectors` job. Three new
  vector files are added:
  - `v2-android-interop.json`: objects the web sealed and the phone opens, and the reverse;
  - `v2-reset.json`: a first-verified-client batch, its digest and its proof;
  - `v2-sas.json`: the EE18 SAS for each field substitution, which P2 already has for Go.
- **Instrumented tests on the CI emulator** (KVM API 35, as in KyMessages' `keyring-device-tests`):
  - the vectors above;
  - the Keystore wrap and wipe of the device blob;
  - `KeyringCallbackActivity` state-mismatch handling;
  - exact-alarm scheduling with `canScheduleExactAlarms` both true and false;
  - `BOOT_COMPLETED` rescheduling;
  - the sign-in footer, and accessibility checks (§10).
- **Release proof on the Usagi phone** (Moto G Play 2024, API 34). Instrumented runs stay off
  Major. The proofs, each recorded in the PR:
  - (a) a live staging first-verified-client reset from a web-enrolled account, after which the
    web still reads and refuses to sign;
  - (b) reminders firing while the phone is locked, with Doze forced (`adb shell dumpsys
    deviceidle force-idle`);
  - (c) a reminder after a reboot, and a missed reminder at first unlock;
  - (d) an FCM wake on `krotriPlay` and a UnifiedPush wake (ntfy) on `krotriFdroid`, each
    leading to a sync;
  - (e) the Custom Tabs allow-list on every browser Wave 3 has device-tested;
  - (f) TalkBack across the main flows.
- **End-to-end two-client staging tests:**
  - an event the web creates and the phone opens, edits and syncs back;
  - an invitation sent from the phone and replied to on the web;
  - a share from the phone that the web opens;
  - a key change that blocks on both clients.

### 9.3 Revert-proven gates (CW6 requirement 3)

Each test must fail with its rule reverted, and the PR records the run:

| Rule | Test |
|---|---|
| §4.3(1) stale or non-MFA session refused | `TestHostedResetRequiresFreshMFA` |
| §4.3(2) no `delivered` binding refused | `TestHostedResetRequiresKeyringDelivered` |
| §4.3(3) refused when a verified device is active (without the §4.4 delay) | `TestHostedResetRefusedWithVerifiedDevice` |
| §4.3(4) proof over a different digest, a different cap, or the wrong device key refused | `TestHostedResetProofBindsDigest` |
| Batch shape: a recovery or passkey slot, two devices, or a missing `keyring` re-add | `TestHostedResetBatchShape` |
| Public-key non-reuse in `checkDevice` `add` | `TestV2DeviceAddRefusesKeyReuse` |
| Seed-only keyring bundle: the web refuses to sign and reads | web `keyring-seed-only.spec` (real browser) |
| §4.4 pending reset, then veto | `TestHostedPendingResetVeto` |
| Web proofs and proof-less resets still refused | the existing launch tests, kept |

### 9.4 Phase 0 measurements (before the app build starts)

Measured on the Usagi phone and recorded in this spec:

- AAR size;
- cold initialization time;
- chain-verification time and memory at `maxChainRecords`;
- opening 5,000 objects (for §5.3);
- an F-Droid reproducible-build dry run.

## 10. Accessibility

- **The agenda list is the primary accessible view.** Every event is one focusable row with a
  full spoken label: "Team sync, Tuesday 16 December, 10:00 to 10:30, Krotri calendar, 2
  reminders".
- **The time grids** (week and day) expose each event as a semantics node with the same label,
  and expose custom actions (move, open). Dragging is never the only way to move an event; the
  editor's time fields do the same.
- **Colour is never the only signal.** Each calendar shows its name in the event's spoken label
  and in the legend. Calendar colours meet 3:1 against the surface in both the Heather and
  Busnes palettes, and text meets 4.5:1.
- **Sizing:** font scaling up to 200% without clipping (Compose tests at 1.0, 1.5 and 2.0), and
  touch targets of at least 48 dp.
- **Motion:** reduced motion respects `ANIMATOR_DURATION_SCALE`.
- **Locale:** dates and times follow the system locale, the 24-hour setting and the first day of
  the week.
- **Security surfaces:** the key-change sheet and the SAS screen read the numbers digit-grouped,
  and offer the QR as an alternative, never as the only path.
- **Verification:** Espresso `AccessibilityChecks.enable()` on the instrumented suites, Compose
  semantics tests, and a TalkBack pass on the Usagi phone (§9.2 f).

## 11. Work items

| # | Repo | Item | Days |
|---|---|---|---|
| **C-0** | KyCalendar | Phase 0: `internal/clientcore` extraction, `mobile/` gomobile adapter, a CI `gomobile bind` job, and the §9.4 measurements | 3 |
| **C-1** | KyCalendar | Native OIDC `start`/`exchange` and `keyring-binding` for bearer sessions (Wave 3 §5's Chat row pattern: `sso_native_flows`, prefix quotas, the 14-day idle and 30-day hard cap, 100-day revocation tombstones, distinct `session_revoked`/`session_expired`); `assetlinks.json` serving | 2.5 |
| **C-2** | KyCalendar | §4.3 `verified_client_reset`: the challenge route, `reset_cap`, `X-Ky-Reset-Proof`, batch-shape checks, the commit compare-and-set, and opening the hosted `/reset` to this path only | 3 |
| **C-3** | KyCalendar | `contentkey`: public-key non-reuse in `checkDevice`; the seed-only `keyring/1` bundle form; the `reset-proof` label and `batch_digest`; vectors | 2 |
| **C-4** | KyCalendar web | The web switches to reading only when it sees the seed-only bundle, with a notice; the §4.5 fresh-key restore UI with step-up and SAS | 3 |
| **C-5** | KyCalendar | §4.4 pending reset with the 72-hour delay, veto record and notifications | 2 |
| **C-6** | KyCalendar | `internal/push`: registration routes, the FCM direct sender (the KyPost #842 pattern), the UnifiedPush sender with VAPID, triggers, debounce and limits | 3 |
| **K-1** | KyIdentity | A fixed `acr`/`amr` contract for "MFA within `max_age`" on `prompt=login` flows; register `calendar{,.staging}.krotri.app/auth/android/callback` on `kycalendar` (staging first, Wave 3 D5) | 1 |
| **A-1** | KyCalendar-for-Android | Scaffold from KyNotes: flavours, brand, signing, CI, exported-component checks, demo and review paths, footer | 2 |
| **A-2** | ″ | Copy the Wave 3 keyring handoff from KyMessages; the lock screen; wipe tiers | 1.5 |
| **A-3** | ″ | AAR integration, the Keystore device and identity blobs, first-verified-client reset UI (§4.2), pending-reset UI, and SAS device add and revoke | 4 |
| **A-4** | ″ | Room store, sync engine, outbox, conflict handling, quarantine | 5 |
| **A-5** | ″ | Calendar UI: month, week, day, agenda; the event editor with recurrence and time zones; tasks | 10 |
| **A-6** | ″ | Sharing, groups, safety numbers, key-change block, admin approvals | 3.5 |
| **A-7** | ″ | Invitations: inbox, planner, replies, external iMIP | 3 |
| **A-8** | ″ | Booking types (host), subscriptions, search | 2.5 |
| **A-9** | ″ | Reminders: planner, exact alarms, reminder sheet, boot and time-zone handling; notification channels | 2.5 |
| **A-10** | ″ | Push: FCM on `play`, UnifiedPush on the other flavours, coalescer, Settings | 2 |
| **A-11** | ″ | Accessibility pass, screenshot galleries (both brands), store listings, Play declarations | 2.5 |
| **A-12** | ″ | Device proofs (§9.2) and two-client staging tests | 3 |

**Total: about 61 worker-days**, of which 19.5 are KyCalendar, web and KyIdentity work and 41.5
are the Android app. Allow ±15%: the event editor (A-5) and sync conflicts (A-4) carry the most
risk.

## 12. Sequencing and what it takes to ship with the other Android apps

### 12.1 Order

1. **This spec:** council (at most 3 rounds), then the owner's answers to §13.
2. **In parallel, once approved:** C-0 (it gates the AAR); then C-1, C-3 and K-1; then C-2, C-5
   and C-4; then C-6. On Android: A-1 and A-2 start at once; A-3 after C-0 and C-3; A-4 after
   C-0; A-5 alongside A-4.
3. Every hosted security item (C-1 to C-6, K-1) gets its own council under the owner's 10 Dec
   council rule.

### 12.2 Release gate

The app ships only when all of the following hold:

- C-1 to C-6 and K-1 are merged with their §9.3 revert proofs;
- the web read-only and restore flows (C-4) are live on the cell;
- §9.2's device proofs (a) to (f) pass on the Usagi phone;
- `assetlinks.json` is verified live on staging, then on production (Wave 3 D5).

### 12.3 Shipping alongside the Wave 3 apps

- **It can't ship in the same release.** Wave 3's Chat, Notes, Mail and Drive work is about
  14–17 worker-days (Wave 3 §10.1) and well under way. Calendar Android is about 61 worker-days,
  with a CW6 council in front of it.
- **With three parallel lanes it takes 4–5 weeks** after the spec is approved: one lane for the
  server and web (C-items), one for the Android core (A-2 to A-4, A-6, A-7, A-9, A-10) and one
  for the Android UI (A-5, A-8, A-11). It could join the Android apps' **next** store release
  after launch.
- **Shrinking v1 to a personal calendar with reminders** would not shorten the critical path.
  That path is CW6 (C-2, C-3, C-4, K-1) plus the sync core, which every scope needs. Cutting
  sharing UI (A-6) and booking (part of A-8) saves about 5 days. Q9 asks the owner.

## 13. Owner questions (with recommendations)

| # | Question | Recommendation |
|---|---|---|
| **Q1** | Should reminders show event titles on a locked phone, using the 7-day reminder sheet (§6.2)? | **Yes, on by default, with a toggle.** A calendar whose reminders all say "Calendar reminder" fails its main job. The sheet exposes only 7 days of upcoming titles, and only after the first unlock since boot. |
| **Q2** | Lost every verified device but still have `KYR1` or a trusted browser: should the reset wait 72 hours with a veto, or commit at once (§4.4)? | **72 hours with a veto.** The first-device reset (§4.2) is immediate, because no verified device exists to protect. Later, a stolen `KYR1` must not silently displace a real phone. |
| **Q3** | Should opened content be cached on disk (encrypted under the local cache key) for speed, or stay in memory only (§5.2)? | **Memory only for v1.** Revisit if phase 0 shows that opening a large calendar is slow. |
| **Q4** | If F-Droid can't build the Go AAR reproducibly, may the main-repo `kyFdroid` ship a prebuilt, checksummed AAR from our CI, or is `kyFdroid` dropped until it can (§3.1)? | **Drop `kyFdroid` from the main repo until it builds from source.** Our own F-Droid repo carries `krotriFdroid` meanwhile. Never port to Kotlin. |
| **Q5** | Should the self-hosted `ky` build (recovery-code enrollment) ship in v1, or after the hosted build? | **After**, matching the web's deferral of the self-hosted client (web design Q5). |
| **Q6** | Should v1 accept `webcal:` links opened from other apps (with a confirm screen), and should `.ics` file import come in v1 or v1.1? | **`webcal:` with confirmation in v1; `.ics` import in v1.1.** |
| **Q7** | Should `FLAG_SECURE` (blocking screenshots) be on by default? | **Off by default, opt-in.** Recents thumbnails are blocked always. |
| **Q8** | Accept the push metadata in §7.2 (that wakes happen and when, with no content) for Calendar, as for Chat? | **Yes.** |
| **Q9** | Ship v1 with the full §1.1 scope, or cut sharing UI and booking management to save about 5 days? | **Full scope.** The cut doesn't shorten the CW6 critical path, and shared calendars are why Calendar matters in Business plans. |
| **Q10** | Should the first phone automatically revoke the web signer (web reads only until the user opts into §4.5), as CW6 implies? | **Yes, the default revocation.** That is CW6's stated default. The restore is one SAS away. |

## 14. Threat model

| Adversary | What they get | Mitigation and residual |
|---|---|---|
| **Thief, phone locked, before first unlock since boot** | Nothing: credential-encrypted storage is sealed. | — |
| **Thief, phone locked, after first unlock** | Reminder-sheet titles for 7 days (if Q1 is on); the sealed store (opaque). | Device and identity keys need the device unlocked (`setUnlockedDeviceRequired`). The opt-in per-use auth toggle adds a credential prompt. |
| **Thief who knows the screen lock** | Everything the account can read and sign. | The user revokes the phone from another verified device (`RevokeDevice`, with cutoffs), or through the §4.4 delayed reset. Session revocation (Tier 1) wipes the phone on its next contact. |
| **Other apps on the phone** | The exported `KeyringCallbackActivity` and the UnifiedPush receiver. | `state` checked in constant time before anything is touched. Wakes carry no data. No content provider, no system calendar provider, immutable `PendingIntent`s. |
| **Root or malware in the app's process** | Keys in use and opened content. | Out of scope, as for every native client. |
| **Compromised KyCalendar server** | What EE11 says for verified clients: the skeleton, sizes and timing. It can withhold or reorder sync and substitute keys at first contact. | Signed chains and pins (Launch trust). The phone verifies everything before storing it as trusted. |
| **A server that tries to force a reset** | — | §4.3: the server can't produce the new device's proof or the user's fresh MFA and `delivered` evidence. A replayed cap fails on its heads and single use. |
| **Holder of the user's `KYR1` and password (and MFA)** | Before any phone exists: everything the web signer has. After a phone exists: reading, and a §4.4 pending reset that the phone sees and can veto. | Q2's delay. |
| **Compromised `id.krotri.app` bundle** | The keyring subkey, as for every suite app (web design residual risks). | After the first phone, signing no longer depends on the web, and contacts see any later key change. |
| **FCM or UnifiedPush distributor** | Wake timing and frequency for this device. | Fixed-size, content-free wakes and a debounce (§7). Q8. |
| **Hostile calendar feed or external invitation** | Untrusted parts in the user's view. | Parts carry `feed` or `mail` provenance (EE4, EE23) and are shown as untrusted. Merge never takes an address or alarm from where EE4(6) forbids. |
| **The main F-Droid `kyFdroid` build** | — | Not in `assetlinks.json`, so it never runs the keyring flow on hosted Krotri; it shows a locked screen (Wave 3 §8.1). |
| **Backup or device transfer** | Nothing | `allowBackup="false"` and full extraction exclusions. |

**Residual risks this spec adds:**

1. The first verified client inherits pin state from the web era, so it is only as trustworthy as
   the keyring was (§4.2 step 2). Pins are marked inherited until re-compared.
2. The reminder sheet (Q1).
3. Reminders for events that sync while the phone stays locked for a long time are scheduled only
   at the next unlock (§6.1). A reminder that falls due during that time fires late, at the
   unlock.
4. JVM and Go heap copies of opened keys can't be guaranteed erased (Wave 3 §3.2).

## What this spec does not decide

- iPhone. It reuses §4 and the push contract later.
- The bridge's verified-client enrollment. It reuses §4 when the bridge ships.
- Krotri Verify's enrollment. It reuses §4.
- Widgets (v1.1).
