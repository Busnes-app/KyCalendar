# Client-side end-to-end encryption and shared calendar keys, KyCalendar design

Date: 2026-11-29, revised 2026-12-06 after council rounds 1 to 22. **Status: approved by the
owner, 29 Nov 2026; simplified after the owner accepted scheduling replay (5 Dec 2026).**
**Council closed: round 22 clean (Opus 9, Neon 9); P1 started 6 Dec** (Review status).
Docs only; nothing here is built.

**Hosted amendment, 11 December 2026 (Q1 = W).** The owner approved one keyring-held web signer per
account. The hosted rules below govern EE2, EE8, EE11, EE18 and EE22 wherever the earlier
verified-client design describes a browser with no signing key. Implementation and staging
qualification are tracked separately. [Hosted Calendar web client design](2026-12-11-calendar-web-keyring-client-design.md)

This spec designs true client-side end-to-end encryption (E2EE) for KyCalendar: devices hold the
keys and the server never decrypts. It also designs shared and group calendar keying (CE5). It
builds on the at-rest design (`2026-11-22-content-encryption-design.md`, "the at-rest spec"),
whose formats, skeleton split and part lists it keeps, and replaces the parts of it that need the
server to unwrap keys. That spec's section "Leaving the door open for option 1" is where this one
starts.

Line references from the first version are to KyCalendar `origin/main` at `344dc8a`. References
added in the 3 Dec revision are to `origin/main` at `eaa47ee`, and to ky-primitives `origin/master`
at `88f23f43` for `hybridsig` (last changed at `ead9d5da`). References added after council round 2 are to `origin/main` at `a9df448`.
"Unverified" marks a claim this spec did not check in code or on a device.

## Owner decisions (fixed, not reopened here)

- **Hosted KyCalendar is end-to-end encrypted before launch.** Keys are held by clients, and a
  client-side CalDAV bridge keeps native calendar apps working. The product is not relabelled as
  encryption at rest. True client-side E2EE is a launch requirement (owner, 3 Dec 2026).
- **Shared and group calendar keying (CE5) is built before launch.** Sealing never ships with
  sharing missing.
- **Attendee display names are sealed.** Where a title surfaces in another app (a KyMessages
  room), it is generic by default, and the real title is sent only when the user chooses to.
- **Launch trust, 3 Dec 2026 (binding; replaces "key transparency before launch"):**
  - **Witnessed key transparency is a post-launch follow-on.** Launch uses trust on first use
    (TOFU) with a pin store, fingerprints and safety numbers (section "Launch trust (no KT)").
  - **"Trust first sight; verify optional"** (the Signal and WhatsApp model). Keys are pinned on
    first use. Any later change to a pinned identity key blocks sharing, roster signing and inbox
    sealing to that account until the user confirms the new safety number; display keeps
    working. Safety numbers are shown, and comparing them is optional. Business admins verify a
    new member once, when they approve them under `admin-signed`.
  - **The owner accepts this residual risk in writing:** a server that is malicious at first
    contact can substitute keys until a safety number is compared, and split views stay
    undetectable until the KT log ships.
  - **Booking pages claim protection from data theft only.** Visitor data is encrypted against
    a stolen database or backup. The page and the claims don't promise protection from an active
    malicious Krotri server. The feature stays.
- Suite decisions this spec depends on:
  - **Web decryption.** A web app may decrypt with a "not verified" notice (since 27 Dec 2026: the
    browser trust text in Settings → Account), and the claim reads "verified with Krotri Verify or
    our apps". Krotri Verify phases 1 and 2 (verified web code, the extension key store and device
    link) ship at launch.
  - **Bots and MCP** are member-owned and paired as devices.
  - **Backups** are physical PITR to encrypted object storage, with per-org logical export.
  - **Accounts** are keyed on (issuer, subject), and one email is one account.
  - **Cells.** The app serves a list of cells (`KY_CELLS`) and refuses every org outside them on
    every way in.
- **From the at-rest spec, still binding:**
  - recovery is a recovery code, with no escrow;
  - times, recurrence and attendee addresses stay readable, so availability, booking pages, rooms
    and invitations keep working;
  - formats are versioned and documented with test vectors.
- **Still standing from 29 Nov:** the iOS app isn't a launch blocker (web on iPhone); outside
  invitations are plain iMIP with a sender notice.
- **5 Dec 2026:** the Android app is its own calendar client, with its own UI and encrypted local
  store, and never syncs into the Android system calendar provider (EE11). Outside calendars
  update on their own schedule and are covered in one section ("Outside calendars"); two-way
  sync with a Google or Microsoft account is out of scope for launch.
- **5 Dec 2026, scheduling replay is an accepted risk** (Residual risks): a malicious server may
  replay, roll back, withhold or reorder signed scheduling messages. Clients order them by RFC
  5546's (`SEQUENCE`, `DTSTAMP`) rule on each event copy and sync no scheduling ledger (EE8).
- **7 Dec 2026, Option 2 — single strictly-E2EE binary everywhere (no `KCP1` at-rest mode, no v1→v2 migration):**
  the entire `KyCalendar` binary (both hosted and self-hosted) moves to strictly client-side E2EE
  format v2 (`KCP2`), with `v0.6.x` frozen as the legacy CalDAV line. Unreleased `KCP1`
  server-side at-rest encryption (`CE1`–`CE3`, whose web UI was never built and which zero installs
  ever enabled) is deleted completely in Cleanup-1, structurally eliminating all server-side
  slot-opening and key-unwrapping code paths across every server build (`TestServerBuildOpensNoSlot`,
  `TestHostedBuildOpensNoSlot`, `TestServerPackagesCallNoSlotOpener`). P8's "Migration from
  server-sealed data" v1→v2 server-sealed migration is dropped.

## Summary

The server keeps doing everything that needs only times. It stops doing everything that needs
content.

- **Clients hold the keys.** On hosted Calendar, trusted browsers for one account open the same
  `keyring/1` slot and use one logical `web-keyring` signer. Each verified client has its own
  device keys. Only verified devices may retain the account identity key. Self-hosted accounts
  keep the device, passkey PRF and recovery slots described in EE2.
- **Keys are trusted on first sight and pinned.** A client trusts another account's keys only
  inside a key bundle signed by that account's identity key, pins the identity key on first use,
  and blocks sharing and sealing to that account if the pinned key ever changes, until the user
  confirms the new safety number (Launch trust).
- **Clients split and seal.** A client splits each object into the readable skeleton and the
  content (at-rest spec E1, E2, tightened in EE3), seals the content under the calendar key, and
  uploads both. The server checks sizes and the skeleton's allowlist and stores them. It serves
  the skeleton to free/busy, booking availability, rooms and scheduling delivery, exactly as
  today.
- **Native apps talk to a local bridge.** On a desktop, `kycalendar-bridge` serves CalDAV on
  loopback to Apple Calendar, Thunderbird, Outlook (through a CalDAV plug-in) and others, and
  syncs sealed objects with the server. Android has its own Krotri calendar app, which keeps
  everything in its own encrypted store and never syncs into the system calendar provider. iPhone
  gets its own app, which is not a launch blocker (Q7).
- **Producers that are not the user seal to public keys.** These are inbound invitations, booking
  pages, rooms, feeds and KyMessages room links. They seal to a calendar's or an account's public
  key, so they can write content but never read it. When the producer is a browser (the booking
  page), the content is sealed in that browser.
- **Sharing is client-to-client, and membership is signed.** Grants and group rosters are
  signed, hash-chained records (EE21). A holder's client wraps the calendar key only to a member
  that the latest signed grant and roster cover, only to keys in that member's signed bundle, and
  signs the wrap. Each calendar key version carries a signed, hash-chained record of who holds it
  (EE17). A removal ends access and future shares but deletes no wrap, and every holder's client rotates the calendar key when the
  signed records no longer cover a holder.

| Who | Can read content today (at-rest, when built) | After this spec |
|---|---|---|
| Stolen database, WAL, replica, backup or capsule | the at-rest spec's exceptions (transition window, queued messages, holds) | nothing; the readable set (EE3) and sizes only |
| Krotri operator or staff (KyCalendar) | as a stolen database, plus a running server's requests | as a stolen database, subject to the first-contact limit (Launch trust) |
| Krotri operator (KyPost) | external invitations and inbound mail | unchanged: KyPost sends external invitations and receives inbound mail (EE10) |
| Compromised running server | everything in requests it handles | content that is server-originated (inbound mail, feeds) as it arrives; what modified web code can take from an unverified web session (EE11); booking visitor data (EE14); keys it substitutes at a first contact nobody verified (Launch trust) |
| Native calendar apps | work directly against the server | desktop apps work through the bridge; Android users use the Krotri app |

## Decisions this spec makes

| # | Decision | Why |
|---|---|---|
| EE1 | **Hosted mode is E2EE only, from the first write.** A hosted org's accounts enroll a first device at their first sign-in, and nothing can be written before that. The server refuses every object, outbox row and booking hold that is not in the sealed format. Hosted mode has no legacy rows, no sweep and no transition. **Hosted mode mounts no plaintext route:** CalDAV (`/dav/`, `/.well-known/caldav`, `internal/api/server.go:484-485`), `GET /api/export` (`server.go:412`), the `/api/events` and `/api/tasks` families with their create routes under `/api/calendars/{id}/` (`server.go:416-444`) and CSV import (`POST /api/calendars/{id}/import`, `server.go:480`) are not registered, and **the hosted mux is an allowlist**: a route test fails on any registered route not on it. Also off the list (at `a9df448`): `POST /api/calendars` and `PATCH /api/calendars/{id}` (`server.go:413-414`, which take a plaintext name and description that EE3 seals; sealed calendar metadata goes through the sync API), `/api/app-passwords` (`server.go:354-357`), the server-side `/api/encryption/*` routes (`server.go:360-364`) and `/mcp` (`server.go:368`). `POST /api/subscriptions`, `PATCH /api/subscriptions/{id}` and `POST /api/calendars/{id}/refresh` (`server.go:477-479` at `dce10cd`) stay on the list in their hosted shape, which takes only a calendar ID and a URL (section "Outside calendars"). `POST /api/itip/inbound` and `POST /api/itip/respond` (`server.go:474-475`) stay on the list in their hosted shapes only: sealed inbound iTIP (EE23) and a skeleton-only answer (EE8); a body with plaintext iCalendar content is refused. **The only writes with no sealed part** are the skeleton-only shapes EE8 and EE23 define (a server-side `PARTSTAT` answer, an out-of-office event and a skeleton-only envelope), and none holds anything outside the readable set (EE3). A single-tenant install keeps the at-rest mode as a choice and names it "encryption at rest" (Q8). | No hosted install has run yet, so hosted starts with no plaintext to migrate. A plaintext state that is normal, or a fallback to it, would make the claim false for whoever falls into it. A legacy route left mounted would accept or serve plaintext beside the sealed API (council F12). A list of removed routes missed some; an allowlist fails closed when someone adds one (council round 2 M7, N11). |
| EE2 | **Key hierarchy.** device key → account key → (group key) → calendar key → content, with signing keys beside it. **Device keys:** each verified client (EE11) has an X-Wing key pair for wraps and a **device signing key** (hybrid ML-DSA-65 + Ed25519, EE20), both generated on it and kept in the OS key store where one exists (Keychain, Android Keystore, Secret Service, Windows DPAPI) or, for the web, in the Krotri Verify extension's key store, never in page script. **Account key:** X-Wing, versioned, as today, sealed to the enrolled slots. Hosted Calendar accepts `keyring` and `device` only and bootstraps with exactly one `keyring` slot. Self-hosted Calendar uses `device`, `passkey` and `recovery`. The hosted slot has its own X-Wing key pair (Key flows). **Every slot has a signed slot descriptor** (EE20: account ID, slot ID, kind, the slot's public key from `key_slots.public_key`, `migrations.go:754`), and a client wraps a new account key version only to a slot whose descriptor a device in the account's device chain signed (or the identity key at enrollment or at a reset, EE18). A slot an unverified web session adds (a new passkey) has no valid descriptor, and receives later versions only after a verified device shows it to the user and signs its descriptor. **Account identity key:** a hybrid signing key, versioned, that signs the account's key bundles (EE19) and its device chain additions. Its private half is sealed only to the X-Wing keys of verified devices, **never to a passkey, recovery or hosted keyring slot**, because browser code can open those slots (EE11); a web session therefore never holds it, except the one that enrolls a web-only account, which destroys it (EE18). A self-hosted account that loses every verified device keeps its content through the recovery code, and its next verified client makes a new identity key version, which contacts see as a key change (Launch trust). **Scheduling inbox key:** X-Wing, per account, versioned; senders seal invitations to it (EE8). **Group key:** X-Wing, versioned, per group (EE6). **Calendar key:** a 32-byte seed per version, giving the X-Wing pair and the AES key exactly as format v1 does. **Booking key:** per booking, as in the at-rest spec. The account, identity and inbox public keys and the device list are published only inside the account's signed bundle (EE19). | It is the at-rest hierarchy with the server-opened slots removed and signatures added. A key the server serves can't be trusted by a client unless the client can check who made it: HPKE base mode does not authenticate the sender. Without signatures, a server could wrap a seed it knows to a holder, and the holder would then seal new content under a key the server holds. Per-device signing keys mean a lost device revokes only its own key (EE9), and the hosted web signer has the limited authority specified in Key flows. |
| EE3 | **Readable metadata (the hosted metadata contract).** The skeleton keeps the at-rest spec's E1 allowlist (`internal/skeleton/skeleton.go:33-40`), with four changes. First, `ATTENDEE` and `ORGANIZER` keep their addresses and the parameters scheduling needs (`PARTSTAT`, `ROLE`, `RSVP`, `CUTYPE`, `SCHEDULE-AGENT`, `SCHEDULE-STATUS`); their `CN`, `DIR`, `SENT-BY`, `X-*` and every other parameter become content in a parameter sidecar (EE4(6)). Second, `VALARM` becomes content entirely, because no server code reads alarms (there is no server-side reminder). v2's merge rule changes with it: a component's alarms are the `VALARM` children of the alarm-source base's matching component (the newest base not marked `keep-alarms`, as v1), taken whole, never from the skeleton. `keep-alarms` stays a part flag that a client's merge and fold obey; the server writes skeletons only and never merges. `alarm_bytes` is not derived for v2 rows (EE16). Third, `X-KY-REPEAT-FROM`, `X-KY-HABIT` and `X-KY-REF` become content: in hosted mode their only server readers (task completion in `internal/tasks`, `/api/tasks/{cal}/{uid}/habit` and `/api/tasks/flag`) are gone (EE1, EE15). Fourth, **calendar names and descriptions are sealed** under the calendar key as a calendar-level part; only a group calendar the server itself creates for a suite group keeps the group's name, which KyIdentity already holds. **The server validates every skeleton** against this allowlist and refuses one that carries anything else. **The readable set** is then exactly (`internal/skeleton/skeleton.go:21-39` with the changes above): on `VCALENDAR`, `VERSION`, `PRODID`, `CALSCALE` and `METHOD`; on `VEVENT` and `VTODO`, `UID`, `DTSTART`, `DTEND`, `DUE`, `DURATION`, `RRULE`, `RDATE`, `EXDATE`, `RECURRENCE-ID`, `SEQUENCE`, `DTSTAMP`, `CREATED`, `LAST-MODIFIED`, `STATUS`, `TRANSP`, `CLASS`, `PRIORITY`, `COMPLETED`, `PERCENT-COMPLETE`, `ORGANIZER` and `ATTENDEE` (address and the scheduling parameters above), and the markers `X-KY-ESTIMATE`, `X-KY-SOURCE`, `X-KYCALENDAR-ORGANIZER-SEQUENCE`, `X-KYCALENDAR-OUT-OF-OFFICE`, `X-KYCALENDAR-BOOKING-TYPE` and `X-KY-ROOM` (EE15); on `VTIMEZONE`, `TZID`, `LAST-MODIFIED` and its rules' `DTSTART`, `TZOFFSETFROM`, `TZOFFSETTO`, `RRULE` and `RDATE`. The summary, the threat model, the residual risks and the published claims register name this whole set. Clients make every new UID random; UIDs of objects a native app creates through the bridge are the app's own choice (usually random), and the contract says so. The bridge maps each native href to a random server object name. | Display names are sealed. Addresses stay readable because the server routes invitations, resource answers and replies by them, and the mail system sees them anyway. Sealing alarms removes trigger times from the readable set at no cost. Readable UIDs and names must carry nothing about the content. A server check of the allowlist stops a buggy or old client from leaking content into the readable skeleton (council M3, M4, L4). A disclosure claim shorter than the stored set would mislead operators (council round 2 Daybreak N7). |
| EE4 | **Format version 2.** It keeps v1's suite (X-Wing, HKDF-SHA256, AES-256-GCM), its part list, its patch operations and its merge rules. It changes seven things. (1) Every AAD binds `org_id` as well as the global IDs, which v1 leaves to callers. (2) Holder, group and device wraps, `key_slots.account_wrap` (`internal/store/migrations/migrations.go:755`), `account_previous_keys` rows (`migrations.go:748`), and calendar and group key version records are signed records (EE20) that name the signer's device key and the target's bundle hash (EE19). (3) A part's key reference can be a calendar AES key version, a worker key, or an account's scheduling inbox key version (EE8). (4) A part carries a provenance label (`client`, `mail`, `booking`, `feed`, `room`, `meeting`), bound in its AAD. **Trust comes from the key reference and the sealed trust map, never the label:** a part under a worker key or an inbox key could have been written by anyone with the public key, the server included, and is shown as such whatever its label says. An envelope part also carries its sender's signature (EE8). **Every part under a calendar or group key version retained by Chain core item 4 rule 2 is untrusted, whatever its provenance label or internal trust map says.** It never folds as `holder` without a holder's explicit acceptance; re-sealing alone preserves that untrusted status. A part under a calendar key version that arrives after the client has seen a `rotate` record superseding that version (by the change feed's sequence) is also untrusted, whatever key wrote it. (5) **Trust survives folds.** In hosted mode only clients fold. A v2 base sealed under the calendar AES key carries, inside its plaintext, a trust map: for each component, content property, sealed parameter set and whole `VALARM` child, either `holder` or the source it came from (`mail`, `booking`, `feed`, `room`, `meeting`, or `signed:<account>` for a verified envelope). A fold copies each entry from the part it took the item from, so content the server could have written stays marked untrusted after re-sealing, on every device. An entry becomes `holder` only when a holder edits that item or explicitly accepts it. The map is inside the AES seal, which only holders can write, so the server can't upgrade it. **The base plaintext container** is `"KYB2" ‖ header_len(u32) ‖ header ‖ iCalendar`, where the header is a `bind(...)` list (EE20) of the trust map, the parameter sidecars and the scheduling state (EE8), capped only by the object's own size limit (no state is dropped to fit; a fold or edit that would exceed it is refused and alerts, and the inbox part stays), and the iCalendar is raw RFC 5545 text with no sealed parameter left on `ATTENDEE` or `ORGANIZER`. (6) **Parameter sidecars:** each sealed parameter set is keyed by (component UID and `RECURRENCE-ID`, property name, the address normalized as for account lookup, duplicate index among equal addresses in document order), and that key is part of the sidecar's entry in the container. A merge attaches parameters by canonical address: scheduling parameters always come from the skeleton, everything else from the base. The base keeps no copy of scheduling parameters, so a skeleton-only `PARTSTAT` change (a reply, EE8) merges without touching the sidecars. A sidecar whose address has no matching skeleton property is flagged as tampering, not merged silently. **The set of `ORGANIZER` and `ATTENDEE` addresses comes from the base:** an address in the skeleton that the base lacks, and that no authorised signed envelope (EE8) or write of the client's own explains, is flagged and left out of the merged object, and the client planner sends it nothing unless the user explicitly approves it (an envelope never explains a change of `ORGANIZER`, and a `REPLY` never adds an `ATTENDEE`); and a skeleton scheduling-parameter change that no signed reply or envelope, and no write of the client's own, explains is flagged as the Threat model says. (7) Skeletons and the alarm merge follow EE3. v2 lives beside v1 in `internal/contentkey` and `internal/skeleton`, with its own test vectors. A server never writes v1 in hosted mode. v2 needs a new migration: `calendar_key_holders` gains group holders and wrapper, device and signature columns; `pending_key_shares` (`migrations.go:712`) gains group-member and calendar-group rows, one per missing version; and the key-version chains (EE17), grant and roster chains (EE21), org root (EE22), bundles and device chains (EE19) and the pin store (Launch trust) get tables. | Org binding closes the gap the format document states (`docs/CONTENT-ENCRYPTION-FORMAT.md`, "Tenant and organization binding"). A label the server could set is a display hint at best. Signing the account wrap and previous-key rows closes the path where a server swaps the account key a device unwraps (council EE4(2)). A defined container and address-keyed sidecars make the split of attendee lines between skeleton and content testable (council F9, F10, Daybreak 6). Never edit v1 or a merged migration: v1's vectors are stored and released. |
| EE5 | **One implementation of the formats.** The bridge, the Android core and the browser all use the Go code in `internal/contentkey` and `internal/skeleton`, through three builds. The bridge is the same module (`cmd/kycalendar-bridge`). The browser uses a WebAssembly build of the same packages. Android uses a `gomobile` binding (unverified for size and startup). Signatures use ky-primitives `hybridsig`, which already has a WebAssembly export (`cmd/pqwasm`). A second implementation exists only if a platform can't run Go, and it must pass the same vectors. | The split, merge and sizes are subtle: the at-rest spec's merge rules took several PRs. Two implementations would drift, and a client that merges differently writes the wrong content back. WebCrypto has no ML-KEM or ML-DSA, so the browser needs code either way. |
| EE6 | **Group keys (CE5).** A grant to a group wraps the calendar seed to the **group key**, and a direct share wraps it to the holder's account key. Every member's account key holds a wrap of the group key. **Adding a member** wraps to the new member every version of the group chain it lacks (Sharing step 3). Any member's client with a verified device key does it (a group chain's `share` needs only group membership, EE17), only under the group's latest signed roster entry `add` for that member (EE21), and only to the account key of the latest successor of the bundle that entry names (EE19). The wrap is signed and audited (`calendar_key_shared` / `group_key_shared`). **Removing a member** appends a signed `remove` to the roster, marks the group `rotate_required` and stops serving them the group at once, as an access decision. Their group key wraps stay as former custody, never served to them and never deleted by the removal (Chain core item 4): a removed member could have kept the key bytes anyway. Every roster ending carries the scoped authority and key-version cutoffs EE21 defines, preserving honest history before them. Every member's client that sees the `remove` rotates the group key itself if the group's chain head still lists the member, whatever the server's flag says (EE21); it then rotates every calendar key granted to the group (EE9). **Removing a grant** (a group loses a calendar) is a signed `revoke` in the calendar's grant chain and rotates that calendar the same way, so the group's members read nothing written afterwards. **Group calendars outlive their group** (at-rest E13): when the last grant goes, the calendar seed's wrap to that group stays as a *former* wrap, usable only to complete the next grant's shares, until another current holder has the seed. **Moving a calendar to another group** grants the new group before revoking the old one, so a current `manager` signs the grant and a current holder shares the key; the client orders the two steps that way. **The handover** is for a calendar that already has no current holder (its group was deleted). Its next `grant` is signed by an admin under `admin-signed`, and under `confirm` by a member of the former group whose role under the revoked grant was `manager` or `editor` (suite groups only ever hold `editor`, `internal/store/suite_groups.go:116-117` at `a9df448`; by the roster head the calendar chain's head names for that group, EE21), whose authority at the grant's position survives every applicable roster-ending cutoff (EE21). This former-group handover authority is created by the grant `revoke`, not ended by it; it ends only at a roster-ending cutoff or when a new current holder takes over (Chain core item 4). A member of the former group by that named roster, on a verified client, then appends a `handover` record whose position must lie in the kept part of every applicable roster-ending cutoff on the calendar chain. A later departure does not invalidate a handover or grant within its kept part; a removed member cannot sign a new one merely by citing frozen membership. It is allowed only when the latest signed grants revoked the former group and then granted the calendar to someone new, and when the chain head has no current holder. It wraps every version the wrapper holds that they lack (Sharing step 3) to exactly the targets of the latest signed grants, and creates no version. **A version passed through a `handover` is due until a new version replaces it, even after later `share` records** (EE9(2)): the new grantee's first `editor` or `manager` client rotates it before its first write, whatever `rotate_required` says, which cuts off the former group. A former wrap never receives a newer version, and a former holder never creates a version. **A group's public key is attested by its own chain** (EE17), whose records list the members holding each version and name the roster head they rely on. A calendar's `editor` or `manager` that wraps to a granted group verifies that chain and checks each record's signer against the group's roster chain up to the named head; the server serves a granted group's roster chain to the calendar's editors and managers for this. | With a group key, a join costs one wrap per version the group chain holds, not one per calendar and version. A suite group with 40 calendars stays cheap. The server's membership list decides who may fetch ciphertext. Signed records decide who gets keys. Neither is enough alone (council M1, F8). A group record's signer can only be checked against the group's roster, so the holder who wraps to a group reads it (council round 2 M1, N2). Ordering a move as grant-then-revoke needs no new authority, and only a deleted group's calendar needs a named signer for its next grant (Daybreak N2). |
| EE7 | **Who may be given a key: share policy, per org, shown to members.** The server's membership list decides who may fetch ciphertext. It never decides alone who gets a key. **`admin-signed` (default for business plans):** each org has an **org trust root** (EE22), the identity keys of its admins. When KyIdentity reports a membership change, an admin's KyCalendar client shows it ("Ana joined Sales") with the new member's safety number, and the admin approves it. **This approval is where the admin verifies a new member once** (owner, 3 Dec). A member counts as verified only after a per-member comparison: the admin scans the member's safety-number QR code or types the code the member's device shows. The signed roster entry names the member's bundle hash and records whether that comparison happened (`compared`). Members without a comparison can still be approved in a batch with one click; their entries say `compared = no`, and every client shows those members as not verified (trusted on first sight) until someone compares. Every other member trusts the bundle an admin-signed entry names instead of the one the server serves. Grants are signed by an admin too. **`confirm`:** a holder with the `manager` role on the calendar signs grants (an `editor` holder, on a calendar with no `manager` grant, such as a suite group's), and a current member of that same group (by its own signed roster) signs its roster entries, never a holder who reaches the group's calendars only through another group or a direct share. **Hosted launch has no `server-roster` policy** (owner question Q13): a policy where clients trust the server's list would have no signer for its grant and roster records. **Personal shares** (a calendar the user owns personally) are signed by the calendar's owner under every policy (EE21). **The policy is a signed value:** the org root's `genesis` names it, only a signed `policy` record from an admin changes it (EE22), and each member's pin store pins it. A policy change carries cutoffs (Chain core item 4), so records before it verify under the old policy and records after it under the new. A client treats an org with no org root as `confirm`, and refuses any policy value other than `admin-signed` and `confirm`; a policy the server reports that differs from the pinned one is ignored and shown as an alert. Every signed action is in a hash chain (EE21), and every completed share is in the key-version chain (EE17), which every holder's client checks, so "Shared with" comes from signed records, not from the server's say-so. Signing any of these records needs a verified device key (EE18), except the enrollment records EE18 lets the identity key sign. | Signatures alone prove only that *some* account signed. They don't prove it was allowed to. Without an authority outside the server, an operator could add an account it controls to a roster or a grant and have clients wrap keys to it. An admin approval costs one click per hire and keeps the week-one path working. A policy only the server reported would let it weaken an `admin-signed` org (council round 2 H1), and a policy change with no cutoff leaves the records signed around it with no defined authority (council round 3 Opus N1). A `server-roster` policy would need a server signing key committed in the policy record, a new mechanism launch doesn't need (Daybreak H2, Q13). |
| EE8 | **Scheduling (iTIP) moves to clients, with readable envelopes.** **The planner:** the client reuses only the pure rules of `internal/itip.Outgoing` (`internal/itip/itip.go:194`), which compute which messages an edit produces. It does not reuse the server's delivery code. The client planner takes its recipients from the merged object, never from an address only the skeleton carries (EE4(6)), resolves each one through the pinned directory, signed rosters and the org's signed domain list (EE23), seals envelopes and KyPost mail, picks a random message ID for each message, and fails closed: a recipient it can't resolve or seal to gets no content (EE23). **For each internal recipient** it sends an *envelope*: the readable skeleton of the message (method, UID, `SEQUENCE`, `DTSTAMP`, times, organizer, attendee addresses and `PARTSTAT`) and its content sealed to the recipient's scheduling inbox key from the recipient's signed bundle. **The envelope is signed** by the sender's device key (EE20). Its **HPKE AAD** is `bind(org_id, sender account, sender bundle hash, recipient account, recipient inbox key version, recipient inbox key fingerprint, method, UID, RECURRENCE-ID, SEQUENCE, DTSTAMP, provenance, skeleton hash, message ID, completes)`, where `RECURRENCE-ID` is empty for a whole series and `completes` is empty or names a skeleton-only message (EE23). Its **signature input** is those fields followed by the SHA-256 of the HPKE ciphertext, which exists only after sealing (empty for a skeleton-only envelope). The **skeleton hash** is the SHA-256 of the envelope's readable skeleton bytes as sent. Neither names a recipient calendar or a server sequence, which the sender can't know. The recipient's client verifies the signature and the bound fields before folding, and shows unsigned or wrongly signed content as untrusted: its trust source is then `mail`, or the `booking`, `feed`, `room` or `meeting` label it claims, and never the holder's or a signer's, whatever its `provenance` field says (anyone with the public inbox key can seal one). **Only the authorised signer moves an event:** an organizer's message (`REQUEST`, `ADD`, `CANCEL`) counts only if its signer is the account the skeleton names as `ORGANIZER`; a `REPLY` only if its signer is the attendee it answers for; and a completion only if a currently valid verified device of the `ORGANIZER` the completed message's skeleton names signed it (any of that account's devices), binding the same message ID (in `completes`), UID, `RECURRENCE-ID`, method, pair and skeleton hash. A `REPLY` is never completed: a web session's reply stays unsigned until the user answers again from a verified client. **A copy is bound to its organizer:** a message applies to an existing copy only if its `ORGANIZER` equals the `ORGANIZER` of the copy's **base** (one per object, as `itip.Organizer`, `internal/itip/itip.go:105-111`), as addresses normalized for account lookup (EE4(6)); otherwise it is refused (as `uid_taken` today, `Scheduler.find`, `internal/davbackend/scheduling.go:360`) and shown as an alert. An envelope whose skeleton or content VEVENTs name more than one `ORGANIZER` is refused, as `itip.Validate` does (`internal/itip/itip.go:534-539`); both checks use that one `ORGANIZER`. A `REPLY` applies only if the attendee it answers for is an `ATTENDEE` already in that `RECURRENCE-ID`'s component in the copy's base, or in the master's when the base has no override for it. **Ordering is RFC 5546's, kept on the event copy; nothing else is synced for it.** Each copy's sealed base header (EE4(5)) holds its **scheduling state**, the sorted list of `bind(RECURRENCE-ID, signed, unsigned, sent, replies, awaiting)`, one per `RECURRENCE-ID` (empty for the whole series). `signed` and `unsigned` are each `bind(SEQUENCE, DTSTAMP, message ID, method, skeleton hash)`, or zero bytes for none: the last signed message applied and, apart from it, the last unsigned one. An unsigned one can have two more fields, the arrival key on whose word it was filed and what a CANCEL marked (`docs/CONTENT-ENCRYPTION-FORMAT.md`). `sent` is the pair `bind(SEQUENCE, DTSTAMP)` of the last message this account sent (the organizer's update, or an attendee's own reply), or zero bytes for none, like `replies`. On the organizer's copy, `replies` is the sorted list of `bind(attendee address normalized as for account lookup, signed pair, unsigned pair)`, each pair `bind(SEQUENCE, DTSTAMP)` or zero bytes, since a reply has no message ID or skeleton hash and is never completed, so one attendee's reply never orders another's, and `awaiting` the sorted list of `bind(recipient account, message ID, skeleton hash)` of skeleton-only messages awaiting completion (EE23); elsewhere both are `bind("0")`. A client applies a validly signed message from the authorised signer only if its pair is higher than the copy's signed pair, and otherwise ignores it. A sender's `DTSTAMP` is the later of now and one second past the pair its copy last sent, so a device with a slow clock still moves the event. The one exception is a **completion**: an envelope whose `completes` names the signed skeleton-only message the copy holds at the same pair, method and skeleton hash, which adds the content. **Only the verified device that sent a skeleton-only message completes it**, from its own local record of the content, after checking that the copy's content, skeleton and pair still match. In every other case (another device, a web session's message, changed content or skeleton, or a moved pair) the client never completes: after the user approves the copy's current content and skeleton in a verified client, it sends a new message to recipients the merged object still lists. `awaiting` only says what is pending and authorises nothing, since an unverified web session and the calendar's co-holders can write the copy. The organizer completes only the latest skeleton-only message for each UID and `RECURRENCE-ID`; an earlier one is superseded, not completed. **An unsigned message** (from an unverified web session, from mail, or forged by the server) is shown as untrusted and never changes what a signed message set. Where the copy has a signed pair, it is shown beside the signed state (an unsigned `REPLY` from the KyPost RSVP card as "answered from mail", whose skeleton `PARTSTAT` isn't flagged as tampering). Where the copy has none (an external organizer's invitation, which always arrives unsigned, EE23), it applies by the same rule against the unsigned pair, so an external organizer's `CANCEL` cancels it. **Replay is an accepted risk** (owner, 5 Dec; Residual risks): a server can replay an older signed message to a copy it deleted or rolled back, and withhold or reorder messages; it can't forge one. At delivery the server writes the envelope's skeleton into the target calendar (a calendar the recipient's account owns: its default calendar, or the owned calendar that holds the existing copy; never a calendar it doesn't own), as delivery does today, and stores the signed, sealed content as a part whose key reference is the inbox key (EE4). The server writes skeletons only; it merges nothing. **As built (P5b, 9 Dec 2026):** the server keeps each delivered envelope, with its signed record, skeleton and ciphertext, in the recipient's scheduling inbox rather than in a calendar, because a calendar object has no place for the record the client verifies; free/busy reads the inbox, and the client's fold (`fold_inbox_id`) files it into a calendar the rules below allow (`docs/KYPOST-SEALED-SCHEDULING.md` §2). **The inbox private key** is sealed to the account key, so every device of the account opens it. The recipient's next client open re-seals the part under the calendar key, as a fold (at-rest E4), **only in a calendar the recipient's account owns** (record #1 of its verified key chain is the account's own `create`, signed as owner, not as a group grant's holder) **and** that is its default calendar pinned in its pin store (Launch trust), has a verified head listing the recipient as sole holder, or is the calendar its pin store records for that (`ORGANIZER`, UID) (`event-calendar`, Signed records), which only a verified client sets, when its user moves the event there or chooses it in answer to the alert below. Any other inbox-key part isn't folded or uploaded under that key, and is shown as an alert. A shared default calendar (an executive's, which an assistant holds) is folded into: the owner chose its holders. So free/busy, rooms and `PARTSTAT` stay correct with no device online. An organizer's update to an existing copy is a `keep-alarms` base, as in CE3, which the recipient's client merges with the copy's sealed alarms (EE3). **Rooms and resources** receive skeletons only, as today, because they have no device and no one reads their content. **Replies:** an attendee's client signs its `PARTSTAT` with `bind(org_id, attendee account, attendee bundle hash, organizer account, organizer inbox key version, UID, RECURRENCE-ID, SEQUENCE, DTSTAMP, PARTSTAT, comment hash)`. An optional `COMMENT` is sealed to the organizer's inbox key (HPKE info `kycalendar/e2ee/v2/comment`, AAD `bind(org_id, attendee account, organizer account, UID, RECURRENCE-ID, SEQUENCE, DTSTAMP)`); `comment hash` is the SHA-256 of that ciphertext, empty with no comment. It is stored as a **per-organizer sidecar** on the organizer's copy: the organizer's client folds it into the organizer's own account-sealed store, never into a part or base of a calendar other holders read. **Server-side scheduling paths in hosted mode:** the KyPost RSVP card answer (`handleITIPRespond`, `internal/api/itip_handlers.go:241`) sends a skeleton-only `PARTSTAT`, unsigned and shown as "answered from mail", with no comment; out-of-office auto-tentative (`autoTentative`, `internal/davbackend/out_of_office.go:98`) sends a skeleton-only `TENTATIVE` with no server-written comment; and `ApplyOutOfOffice` (`out_of_office.go:26`) writes a skeleton-only event (times, `TRANSP:OPAQUE`, the out-of-office marker) with no summary or message text, which clients label. **For external recipients**, see EE10; for unenrolled ones, EE23. | The server keeps doing what needs only times (free/busy for an invitation nobody has opened yet, room conflicts, `PARTSTAT` from replies), and never sees content. A sender doesn't know which of the recipient's calendars receives the invitation, so it seals to the account's inbox key, and the AAD binds only what the sender knows. The server's planner resolves recipients from server tables and would write plaintext, so only its pure rules carry over (council Daybreak 4, F6). The existing outbox, delivery and dedupe machinery stays, carrying only skeletons and ciphertext. HPKE needs its AAD before it makes the ciphertext, so the ciphertext hash is signed, not bound (council round 2 N1). Only the organizer may move an invitation, or an insider or the server could cancel someone else's meeting (M4); replies are ordered per attendee (N9). The owner accepted replay, rollback and withholding (5 Dec), so RFC 5546's rule on each copy replaces the synced, signed ledger that rounds 2 to 18 built against them. An unsigned message must never block a signed one through ordering, or the server suppresses real invitations with a high `SEQUENCE` (Daybreak H3); a completion is valid from any of the organizer account's devices (Daybreak H4), but only the sending device signs one, because web sessions and co-holders can write the copy (round 19 Neon H-1), only while the copy's content, skeleton and pair are unchanged (round 20 H-1), and any other device would sign a pending skeleton it never saw (round 21 H-1); a copy is bound to its organizer, or another signer takes over an event by reusing its UID (round 19 Opus N1, Neon H-2). Sole-holder folding refused invitations to anyone whose own default calendar is shared, which today's delivery to the existing copy (`deliverToAttendee`, `internal/davbackend/scheduling.go:503` at `a9df448`) relies on (round 5 Opus M2); ownership alone let the server pick a shared one (round 6 Gemini H1), and a co-holder's stub with the same UID let a co-holder pick one (round 7 Gemini M2). |
| EE9 | **Rotation and revocation are forward-only and run on clients.** Five events lead to a rotation. (1) **Revoking a device** (or its loss) appends a signed `revoke` to the account's device chain (EE19), signed by another verified device, deletes the device's wraps on the server, and retires the device's `device` slot (a signed `slot` `remove`), as EE18 does. **The `revoke` carries cutoffs** (Chain core item 4), so the revoked key's history keeps verifying and nothing it signs after them adds anything. The server stops accepting the revoked device's session as soon as a validly signed `revoke` is submitted, before it commits, so the device can't keep the compare-and-set failing by writing to the chains it names. If the server never commits the `revoke`, the revoking client still stops wrapping to the revoked device, keeps retrying and alerts the user. **A wrap takes its validity from the chain record that binds its hash** (EE17), so a wrap that a new or offline device first receives after the wrapper's revocation still opens. Live envelopes and replies signed by the revoked key that a client first receives after it learns of the revocation are refused. The same rule cuts off a removed admin (EE22) and the keys an identity reset replaces (EE18). An `account_previous_keys` row or `account-wrap` that a later-revoked device signed stays valid while the key it opens matches the key its record names (for a `previous-key` row, its older public key) and that version's account public key wherever the account's verified bundle chain names it, so a new device still opens old versions. Because the device could open the account and inbox keys, another device makes a new account key version (the old one sealed to the new, as a signed `account_previous_keys` row), wraps it to the remaining devices and to the slots with valid signed descriptors only (EE2), and makes a new inbox key version in a new bundle. It then rotates at once, as compromise recovery does (EE18), every group the account is a member of and every calendar where it is `manager` or `editor`, and marks `rotate_required` on the rest, which other holders' clients rotate whether or not the flag is set. The identity key is not changed by a device revocation: losing a device revokes only that device's key. The revoking client offers an identity rotation when the lost device was not wiped, because a device that could open the identity key could sign bundles (Residual risks); contacts see an identity rotation as a key change (Launch trust). A device can't be revoked from itself or from an unverified web session alone (EE18). (2) **Removing a member, or a grant,** marks the calendar (or the group, EE6) `rotate_required` and appends a signed `remove` or `revoke` (EE21). **Rotation never depends on the server's flag.** A `manager` or `editor` holder's client on a calendar chain, or any member's on a group chain, finds the chain **due for rotation** if any trigger below holds for the record that created the head's key version, or for any record since it, evaluated against the latest verified authority and bundles. Due-ness belongs to the version, not just its latest carrier. For each such record, the triggers are: its signer is no longer authorised to make that record under the latest signed grants and rosters (EE17, EE21), even if that signer is pending or absent from the head's holder set; the latest signed grants and rosters no longer cover a holder in that record; any holder's latest bundle (by the bundle-successor rule, EE19) carries an account key other than the one that record wraps to; a holder that still has a wrap (not pending) in that record is under a key-change block, because its account changed identity (a reset or a recovery with no device left, whose old devices may still hold the key); a granted group's chain has a newer group key version than the one that record wraps to (a group `share` adds no version, so adding a member doesn't rotate every calendar); a granted group's own chain is due for rotation by these same triggers applied to its members (a roster removal, a member's newer account key, or a member's identity change), which the calendar's editors see because they read the group's chain, its roster chain and its members' bundles (EE6); the head's version came through a `handover`; or the version was made by a record valid only under an ended authority (Chain core item 4's tuple rule), outside its kept part, or relies on a void addition, such as a group `rotate` listing a member only a void roster `add` gave (Chain core item 4). Holder and group comparisons count only those with a wrap in the record being checked (not `pending`), so a pending one doesn't cause a rotation at every write. The signer-authority, `handover` and cutoff/void-addition checks always run, independently of that exemption; a calendar signer whose authority comes through a group is checked against that group's latest signed roster as well as the latest grants. That client rotates before its next write, whatever `rotate_required` says, and **no client writes new content under a version its own check finds due** (a reader waits for a holder who can rotate). So a device revocation, a compromise recovery (EE18) and a handover (EE6) all rotate even if the server never sets the flag. **A `rotate` lists every covered holder.** A holder this client can't seal to (under a key-change block, or not yet reconfirmed after a recovery with no device left, Launch trust) is listed as **pending**, with no wrap, so a block never stops the record and no new seed goes to a key that may be retired. A granted group whose own chain is due for rotation is pending the same way, so no new calendar seed goes to a group key a removed member still holds. **No `share` is made while the chain is due.** Acceptance is judged at the share's own position: a later ending or a reader first seeing it while due does not refuse an earlier honest share. A well-formed share the server nevertheless serves while due stays an accepted link, subject to Chain core item 4; it cannot clear due-ness or authorise a write. Pending shares wait for rotation. A subsequent share of history wraps every retained version the target lacks (Sharing step 3), including Rule 2 versions, but never makes one the rotation's new version or trusts its parts. On a chain that is not due, a pending holder gets the version by a later `share` from any holder whose own check isn't blocked, or from this client once the user confirms (for a group, once its new group key version exists). Once a blocked holder is pending, the same identity change doesn't make the chain due again. The same triggers apply to a group chain's members, so a member's identity change rotates the group key, and the group's new version then makes its calendars due. The next holder online with the `manager` or `editor` role makes a new calendar key version, wraps it to the holders the signed records cover and signs its chain record (EE17). Until then the server refuses client writes under the old version (`409 rotate_required`; the client rotates and retries). Two holders rotating at once race on the chain's next sequence number (Chain core item 2); the loser re-reads and uses the winner's version. (3) **Resetting encryption** (every secret lost) works as at-rest Web flows "Reset encryption": the account gets a new identity key version and new keys, contacts see a key change (Launch trust), and getting shared calendars back needs a holder's approval (or, under `admin-signed`, an admin's new roster entry). (4) **Scheduled rotation:** none; there is no exposure that time adds. (5) **A server-originated write** seals to the newest version in the signed chain. Producers that can check the chain (clients, booking pages, KyPost's edge) refuse a version older than their high-water mark. In the window between a removal and the rotation, it is the old version (Residual risks). Old content is not re-sealed by default: a removed member or a revoked device could already read it. A holder can choose "re-seal history" for a calendar, which re-seals every object under the current version in batches. | Rotation needs a seed, and only clients hold seeds. Making the server refuse old-version writes turns a lazy rotation into a prompt one: the first holder who writes rotates. Rotating on the signed records rather than on the server's flag stops a server that "forgets" to set the flag from keeping a removed member a holder (council F3). A scoped cutoff keeps old signatures valid, so a revocation never breaks history (council H4, F7). Rotation triggered only by the server's flag, or blocked by one holder's key change, would let a server keep a removed member or a copied key reading new content (council round 2 H2, H3, N7, N13). A chain the revocation didn't name needs a rule too, or a stolen device signs on it forever (M5, N3); building on a record a client refuses would make it valid (round 3 Opus N2, Gemini H2); a rule that depended on when each client learned of the cutoff made a later joiner refuse honest history (round 4 Opus H1, Gemini H1), and one that depended on what was built on let a split view keep a stolen device's addition (round 8 Opus N1). A revocation that only marks the flag leaves new content readable by the lost device until someone writes (Gemini H5). |
| EE10 | **External invitations are sent by KyPost from ciphertext the KyCalendar server can't open.** The organizer's client builds the iMIP message (the plaintext external recipients get, as with any calendar). It seals the message to **KyPost's sending key** for the cell. That key is **pinned in client builds and in the Krotri Verify-pinned web bundle** (Launch trust), and is delivered only in releases, never by the KyCalendar server at run time. Each sending key is a `kypost-key` record signed by a **KyPost release-signing key** (hybrid, EE20) that is held offline and itself pinned in builds and the Krotri Verify bundle; a sending key never signs another. Every sending key has a `not-after`, which clients enforce. A release carries the current and the next key, with overlapping validity, so a client one release behind still sends. It queues the message in the outbox. KyCalendar hands the ciphertext to KyPost, which opens it only to send it. **The outbox never holds readable content.** Internal rows hold envelopes (EE8), external rows hold ciphertext for KyPost. Every payload is deleted at delivery. A pending payload is deleted at 24 hours whether or not delivery is paused, for example for a suspended org. The dedupe key is a random message ID the client chooses, never derived from content. The sender sees, before sending, "Details go to example.com by ordinary email." An address in the org's signed domain list is never sent as external mail (EE23). | Mail to people outside Krotri is plaintext by nature, and KyPost sees it as it sends, so an external invitation is not end-to-end encrypted, and the claim says so. What this removes is every copy at rest in KyCalendar: the database, WAL, standby and backups. A sending key the KyCalendar server served would let it read every external invitation, so the key comes with the client (council M7, KT-4). Dedupe keys carry no content. |
| EE11 | **Clients and where they decrypt.** A **verified client** is one whose code the server can't change: the bridge, the Android app, the iPhone app when it ships, and the web app running under Krotri Verify with its extension key store (the device key lives in the extension, not in page script). Only verified clients hold a device signing key or the identity key. **Desktop:** `kycalendar-bridge` (EE12). **Android:** the Krotri calendar app is a full calendar client with its own UI. It keeps sealed objects and keys in its own encrypted app store (keys in Android Keystore) and decrypts only in its own process. It registers no sync adapter and writes nothing to the system `CalendarProvider`, so no other app reads its events. **iPhone and iPad:** Q7. **Web:** the existing web app decrypts in the browser through the WebAssembly build (EE5), unlocking with a passkey PRF or the recovery code. Without Krotri Verify it is an **unverified web session**: Settings → Account says what its user trusts, and it reads and writes content under existing key versions, and signs nothing (EE18). **MCP and bots:** the bridge offers a local MCP server under its own device key, paired like any device. Hosted mode has no server-side MCP that reads content. | A desktop calendar app needs plaintext on the device, so the bridge puts it there and nowhere else; the Android app shows events itself, so no shared provider holds them. Server-served web code is the weak point of every web E2EE product. The suite has already decided how to state it, and keeping signing keys out of it bounds what modified code can do. |
| EE12 | **The bridge is a single-user KyCalendar on loopback.** It runs the same `davbackend`, `store` (SQLite) and the pure `itip` rules the server runs, as one local user, with the client planner of EE8 in place of server delivery. `store`'s unlocked path today opens server-side slots (app password, session), which hosted mode removes, so the bridge needs a new seam: a key provider that hands `store` the calendar keys the device already holds, instead of a credential to open. With it, CalDAV, `text-match`, `calendar-query`, multiget, sync-collection and task search run locally on the server's own code (unverified: how much of `store` assumes a server configuration; P7 measures it). Its sync engine mirrors sealed rows with the hosted server, through the sync API (EE13). It writes through: a native app's PUT returns only after the hosted server accepted the sealed write, and a conflict there becomes a `412` to the app. **A native app PUTs whole objects, so the bridge diffs each PUT against the object's current base** and keeps every unchanged property's trust entry; only properties the app changed become `holder` (EE4(5)). When the server can't be reached, the bridge serves reads from its mirror and refuses writes (`503`, Q6). **Local safety:** it listens on `127.0.0.1` only. It refuses a `Host` other than `localhost`/`127.0.0.1` (DNS rebinding) and any request with a browser `Origin`. It gives each native app its own random local password, shown once. Its mirror stores the sealed form, with keys under the device key, and plaintext exists only in memory and in the native apps' own stores. | Reusing the server code means the bridge's CalDAV behaviour is the server's, which the interop fixtures already test. It's the cheapest route to "native apps still work". Write-through avoids a second conflict model in v1. Without the diff, every native edit would mark injected content as the holder's own (council F10). Loopback servers are reachable from web pages and other local users, and the checks above are the usual defence. |
| EE13 | **A sealed sync API, beside CalDAV.** It lives under `/api/e2ee/v1/`, authenticated with the device's KyIdentity session and a device-bound proof (DPoP-style) over the whole request: method, path, query, preconditions and body. A hosted server changes nothing here without it, nor an outside calendar (`/api/subscriptions`, its refresh) or a booking page (`/api/booking-types`); only the enrollment, which makes the device, and a phone writer's registration, which carries its own proof, come without one. It offers: a change feed per calendar (the existing `calendar_changes` sequence and RFC 6578 sync tokens), with `limit` paging; object GET and conditional PUT and DELETE of skeleton plus parts (`If-Match` on the ETag, `parts_version` CAS); key material (wraps addressed to this device or account, chain records, bundles, device chains, grant and roster chains, the org root, the pin store, pending shares, the scheduling inbox); and the outbox submit (EE8, EE10). Every route checks the org's cell (`KY_CELLS`) and the caller's org, like every other route. An org's admins are served every roster chain in the org and the grant chain of every calendar no one owns personally, the chains an admin may sign, so a cutoff they sign can name them (Chain core item 4). For those non-personal calendars and their groups, admins also receive the public key-version records their cutoffs name, never wraps, private keys or decrypted content; a device's chain append and its `pins` head update commit as one compare-and-set, and a `pins` append is its own update; a member's personal sharing graph is not served to them. A calendar's `manager` or `editor` is served a group's roster chain before granting to it (EE21); a roster signer is served its group key-version chain, and the grant and key-version chains of calendars where that group currently holds manager/editor authority or still holds live EE6 handover authority (EE21). Page sizes are capped, and an XML body is never parsed. Hosted mode does not mount CalDAV or any other plaintext route (EE1). A hosted native session may write objects of its person's own, never shared calendars with a **phone writer's** proof in place of the device's (EE20). | A device needs rows as stored, which CalDAV can't express. Hosted mode serves no plaintext, so a CalDAV endpoint would serve skeletons that native apps would write back over content (at-rest E10). Paging and caps from day one keep this API free of the request-ceiling work CalDAV still needs. |
| EE14 | **Booking pages seal in the visitor's browser, and claim protection from data theft only.** The booking page fetches the host calendar's public key (with its signed chain head) and the booking type's public fields. In the visitor's browser it seals: the visitor's name and note as the hold (to the host calendar's key); the event content (to the host calendar's key); the booker copy (to a booking key it makes); and the booker's mail payload, `bind(UID, name, note, manage link)` and nothing else (to KyPost's sending key, EE10, under HPKE info `kycalendar/e2ee/v2/booking-mail` and AAD `bind(org_id, UID)`). **The manage link carries two separate secrets, and the server never sees the one that decrypts.** The browser generates both. The *access token* authorizes manage requests, and the server stores only its SHA-256. The *copy key* unwraps the booking key, and it travels only in the link's URL fragment, which browsers never send to the server. The browser puts the whole link in that payload, so KyCalendar never handles the link. On the manage page, the browser reads the copy key from the fragment, opens the booker copy locally, and sends the server only the access token and ciphertext. **The hold-to-confirm staging contract:** a hold (`handleBookingHold`, `internal/api/booking.go:559`) stores a random hold ID, the event's UID (chosen in the browser and bound in the parts' AAD and the mail payload's AAD), the booking type ID, the host calendar ID, the **calendar key version the browser sealed to**, the times, the visitor's email, the sealed hold and event parts and the sealed mail payload, and expires as today. Confirmation moves the sealed parts into the event object unchanged, under that version; if the calendar rotated in between, the parts stay under the hold's version (holders keep old versions, EE9), carry `booking` provenance, and are re-sealed at the next holder fold. Nothing is re-sealed by the server. **KyPost renders the booker's mail itself** from a fixed booking template: From the host, to the booking's email only, with the booking type's public name and the booking's UID, times and `METHOD` (`REQUEST` or `CANCEL`), which KyCalendar sends beside the ciphertext in its signed KyPost call. From the unsealed payload it takes only the name and note, within `booking.CleanName`'s and `booking.CleanNote`'s limits, and the manage link. The UID must be the booking's, and the manage link must start with the manage URL prefix KyCalendar passes, carry an access token whose SHA-256 is the booking's stored hash (which KyCalendar also passes), and have a fragment of the fixed secret format. It refuses any other payload, so a visitor's browser can't make KyPost send DKIM-signed mail with content of its choosing. **A KyMessages guest link** (today added server-side, `AddGuestLine`, `internal/calendar/conference.go:94`, held by `errGuestPending`, `internal/davbackend/external.go:31`) travels as a `guest_link` field in the KyPost call, which KyPost checks against the cell's room-URL format and adds to the message after unsealing. The server stores only ciphertext, plus the visitor's email, which the confirmation link is mailed to, and which it clears at confirmation as today. A reschedule or cancel on the manage page seals the same payload from the booker copy, and KyPost renders it the same way. Mail the server writes itself (the confirmation link, the host's notice) carries only the public booking type name and the times. **The claim is protection from data theft only** (owner, 3 Dec): a stolen database or backup holds no visitor name or note, but the page is served by the server, so an active malicious server could serve a page that sends them in the clear. | The visitor is the only party who knows the name and the note. Sealing them in their browser means a stolen database never holds them, even for a hold. A sealed iMIP, even one KyPost checks field by field, is a way to send any mail under the host's domain (council F4; the PR security review at `b7bc1719`), so KyPost takes only the name, note and link and writes the rest. The page is served by the server, so the claim stops at data theft. |
| EE15 | **Server-originated content that stays.** These producers still write content or skeletons on the server. **Feeds** are fetched and sealed by the server, which sees the feed URL and content (Q3, section "Outside calendars"). **Rooms** write a `LOCATION` patch with the room's public name. **KyMessages room links** are a `conference` patch: the room URL is a readable marker, `X-KY-ROOM`, so the sync compares it without reading content. The room title is generic (`Meeting`) unless the organizer chose to send the real title, which their client then sends to KyMessages itself. A hosted server refuses new room links until a client opens such an entry. **KyPost task flags** become a KyPost client action: the KyPost client seals the task to the inbox list's calendar key and sends it through KyPost's signed integration call. **Scheduling from mail and out-of-office** (EE8) write skeleton-only `PARTSTAT`, `TENTATIVE` and out-of-office events, with no text. **Inbound iTIP for an account that has not enrolled** is deferred by KyPost (EE23), never stored here in plaintext. Each carries its provenance (EE4), and the metadata contract lists them all. | Each of these is either public (a room's name), owned by another app that already has the value (KyMessages has the URL), fetched from a third party, or carries times only. Listing them is the honest claim. Inbound mail is sealed at KyPost's edge to the owner's key, so KyPost's server has no plaintext flag to forward. |
| EE16 | **Search, free/busy and quotas.** **Search** runs on clients only. The bridge searches its local store, the Android app its own encrypted store, and the web keeps an index in IndexedDB under a non-extractable WebCrypto key for that session. **Free/busy, presence, booking availability and room conflicts** read skeletons on the server, unchanged. **Quotas** in hosted mode count stored bytes: skeleton plus sealed parts. **`MaxObjectSize`** (`internal/calendar/object.go:16`, 1 MiB) is enforced twice. Clients refuse to write or merge an object whose merged plaintext would pass it. The server, which can't merge, bounds what a merge can produce from what it stores: a merged object is at most the base's sealed length plus the later parts' sealed lengths times (1 + the overrides added since the base was written), the same shape as the at-rest bound for unrecorded parts, and the server refuses a write past `MaxObjectSize` by that bound. Overrides already folded into the base count once, inside its length. A plaintext size declared by a client is never used for accounting. **Envelopes** (EE8) count against the sender's quota and the existing per-sender invitation caps, as internal invitations do today (`AGENTS.md`, internal delivered invitations). The delivered copy keeps the sender as its sponsor through every fold, re-seal and sync: a fold is not a response. The charge moves to the recipient only when the recipient's own authenticated write changes their own `PARTSTAT`, in the same transaction that checks the recipient's quota. A response refused for quota leaves the sender charged. | Search over sealed content on the server would need searchable encryption, which leaks what this spec is trying to hide. Times are readable by decision, so availability needs nothing new. The server can't measure plaintext, so its limit is a bound it can compute, and counting folded overrides once keeps a long-lived recurring event writable (council F11). A sender can't fill a recipient's quota by inviting them. |
| EE17 | **Every calendar and group key version has a signed, hash-chained record.** The record (EE20) lists its chain sequence, the version number, the public key, the holder set (accounts with their bundle hashes, and groups with their group chain head hashes; on a group chain the holders are the members), the SHA-256 of every wrap it makes, the head hash of the chain it relies on (EE21: the grant chain for a calendar, with the roster head empty, because each group holder's chain head carries its roster head; the roster chain for a group, with the grant head empty), the previous record's hash (every fork head, for `resolve`), and the reason (`create`, `share`, `rotate`, `reset`, `handover`, `resolve`). It is signed by a verified device key of a member the latest signed grant or roster authorises: **record #1** by the creator, who must be the calendar's personal owner or, for a calendar with no personal owner, a holder the named grant covers (a group member, or a converting `manager` or `editor`, Migration step 5) (at a web enrollment, the personal calendar's and task list's record #1 is signed by the enrollment identity key, EE18); on a calendar chain, `share` and `rotate` records **only by a holder with the `manager` or `editor` role**, so a reader never extends a calendar chain, and a share or rotation waits until such a holder is online; on a group chain, by any member of the group by its own signed roster. A `handover` record (EE6) is signed by a former group's member, and only under EE6's conditions. The holder set of every `rotate` must equal what the grant or roster head the record names covers, and the signer must be authorised at that head. **Named heads only move forward:** the head a key-version record names equals or descends from the one each parent names (every parent of a `resolve`; where a parent names a head this client refuses, from every nearest accepted ancestor of that head, Chain core item 4), or the record is refused (a parent that names none, as an unshared personal calendar's `create`, allows any). A named head that does but is older than one the client has seen only makes the chain due again (EE9(2)). Clients verify the whole chain from the first record, keep a high-water mark per calendar and group, and refuse a version, a holder or a public key the chain doesn't reach. **Appends and forks follow the Chain core** (items 2 and 3). A client that sees a fork halts writes to that calendar or group and resumes only at a **`resolve` record**, whose parents are every fork head, after any `re-anchor` it relies on (Chain core item 3). It makes a new version, with a version number and chain sequence one above the highest on any branch, for exactly the holders the signed grants and rosters cover (pending ones as in a `rotate`), so a key a bad branch gave out opens nothing new. Whoever may `rotate` the chain signs it, under every policy (on a group chain a member, never an admin, who would then hold a key to the group's calendars, EE22). Each chain head, and each set of fork heads of any chain, has a **chain-head safety number** that holders can compare. The server stores the chains and can't extend them. | This turns "who has the key" from a server table into something the server can't forge, and can't roll back for a client that has seen a later head. With no log, the server can still show different devices different heads (a split view); fork detection catches it whenever one client sees both branches, and comparing chain-head safety numbers catches it otherwise (council Daybreak 2, F8). One `previous hash` can't end a fork, so `resolve` names every head (council round 2 M2, N6). Binding wrap hashes lets a wrap outlive its wrapper's revocation (N3). A named head that could move back let a removed member sign at a head from before the removal (round 4 Opus M2). A key-version record waits for a forked chain's `re-anchor`, so it names one head (round 6). |
| EE18 | **Device changes and signatures need a verified client.** A device is added only from an already enrolled verified client: both show a short authentication string (SAS) that commits to both devices' keys, so a relay can't swap any. **The SAS transcript (normative, `bind` as EE20):** each device first sends `SHA-256(bind("kycalendar/e2ee/v2/link-commit", role, device ID, X-Wing public key, signing public key, client kind, nonce))`, with role `existing` or `new` and a fresh 32-byte nonce, and reveals those fields only after it holds the other's commitment, which it then checks. The SAS is `SHA-256(bind("kycalendar/e2ee/v2/link-sas", org_id, account ID, then the existing device's and then the new device's role, device ID, X-Wing public key, signing public key, client kind and nonce))`, shown as its first 4 bytes as a big-endian integer mod 1000000, in six decimal digits; the QR code is `0x01` followed by the whole digest. P2 has a vector for every field, in which substituting it changes the SAS. The adding device seals the account key, the identity key (if the new device is verified) and the pin store (Launch trust), optionally its computed checkpoint state (Signed records), to the new device, appends a signed `add` to the device chain and signs a new bundle. **An unverified web session never holds the identity key or a device signing key.** It can't add or revoke devices (unless the account has no other device, in which case enrollment and recovery run there, with the limit below), sign roster, grant, device-list, `create`, `share` or `rotate` records, or sign envelopes and replies; its messages arrive marked "sent from an unverified web session". **When an account enrolls from an unverified web session** (no verified client exists yet), the identity key is generated there, signs the first bundle (whose device chain head is empty, because the session has no device key), the account's first slot descriptors, and the personal calendar's and task list's `create` records and self-wraps, and is erased from the session without being sealed anywhere. **The account's first verified client always makes a new identity key version** (a key change contacts confirm), so a web-enrollment identity key is never trusted past that point. **An identity reset keeps history verifiable.** When a client replaces the identity key without holding the old one (after a web enrollment, after a recovery with no verified device left, or at a reset, EE9(3)), its new bundle names the previous bundle's hash, and it continues the device chain: the new identity key signs a `revoke` of every earlier device, with cutoffs (Chain core item 4), and then the new device's `add`. The new bundle carries cutoffs for the earlier identity key on every chain it signed in (the device and slot chains, and after a web enrollment the personal calendar's and task list's key chains and the pin store), and that key signs nothing after them. **The reset commits as one compare-and-set:** the new bundle, the device `revoke`s and `add` and the `slot` `remove`s and `add`s are uploaded together; the bundle's cutoffs name the pre-reset device and slot heads (a chain with no record yet, such as the device chain after a web enrollment, is not named), the server commits the batch only while those heads are current, and the bundle names the post-reset device and slot heads, which lie after the cutoffs and verify under the new identity key. Records by the earlier identity key or devices verify against the bundle and device-chain history the new pinned bundle reaches, up to those cutoffs, so a later joiner doesn't refuse record #1. **After a recovery with no verified device left**, a lost device still holds the account key, so the recovering client also retires every revoked device's `device` slot (signed `slot` `remove`), makes a new account key version as EE9(1) does (wrapped to itself and the slots it keeps), names the new account key version, a new inbox key version and the slot chain head in its new bundle, and then rotates at once as EE9(1) does. **The recovery code never opens the identity key** (EE2), so a recovery in an unverified web session, even while the account has verified devices, yields the account key and nothing that can sign. **A key unlocked in an unverified web session is exposed until the account rotates it:** modified web code could copy the web-enrollment identity key during enrollment, and the account key and the opened slot's private key (passkey or recovery) whenever a web session unlocks. A routine rotation (EE9) still wraps to the account's signed slots, so it doesn't end that exposure. **Compromise recovery** does: from a verified client, the user retires every passkey and recovery slot descriptor (signed `slot` `remove`), the client makes a new account key version wrapped only to verified devices and a new inbox key version in a new bundle, rotates at once every group the account is a member of and every calendar where it is `manager` or `editor`, marks `rotate_required` on the rest, which other holders' clients rotate whether or not the flag is set (EE9(2)), issues a new recovery code and slot, and the user registers passkeys again as new slots. Recovery shows as pending until every one of those groups and calendars has a new version that reaches the replacement account key (directly, or for a calendar granted to a group, through the group's new version), by the bundle-successor rule (EE19); clients and checking producers then refuse the superseded versions (EE9(5), EE17). The client offers it whenever the user suspects a web session, and after any recovery-code use in an unverified web session that a verified client learns of. Every device of the account shows "a new device was added" with its fingerprint **when it next syncs the device chain**; the server can withhold the entry from a device until the KT log ships (Launch trust). | The web code is served by the server (EE11). A signing key in it would let modified code sign rosters, shares and devices for as long as it lasts, not just read what that session sees (council H1, F5). The old claim that a web key is a one-session exposure was wrong: a copied key works until it is rotated. With no log, "every device sees it" is true only for what the server shows each device. A reset that started a fresh device chain would orphan every record the old devices signed (council round 2 N5). A recovery that kept the account key would let a stolen device open every version wrapped to the new bundle (round 3 Gemini H3), and a bundle with no cutoffs can't say which records the replaced identity key signed (Gemini H1). Committed apart, a reset's bundle and its device and slot records couldn't both meet the compare-and-set and verify (round 4 Gemini H1). |
| EE19 | **Signed key bundles, and device chains.** Each account has a hash-chained series of **key bundles**. A bundle (EE20) names: `org_id`, account ID, email, bundle version and the previous bundle's hash, the identity key version and public key, the account key version and public key, the inbox key version and public key, the head hash of the account's **device chain**, and the head hash of its **slot descriptor chain** (EE2), so no device accepts a bundle without the slot `remove`s before it. Each bundle is signed by the identity key version it names. A bundle that changes the identity key version carries a second signature by the previous identity key whenever the signing client holds it (an identity rotation from a verified device), and none after a reset (EE18), which contacts confirm as a key change (EE20's signature list). The device chain is a hash chain of `add` and `revoke` records, each naming the device ID, its X-Wing public key, its signing public key and its client kind (`bridge`, `android`, `ios`, `verify-extension`), and signed by a verified device key already in the chain (the first, and those at a reset, by the identity key, EE18). An account enrolled from an unverified web session has an empty device chain until its first verified client. Bundles, device chains and slot chains follow the Chain core. **A client wraps or seals only to account and inbox keys in a bundle signed by the identity key it has pinned for that account** (or, under `admin-signed`, the bundle an admin's roster entry names), **and always to the latest bundle that extends that one under the same identity key (the bundle-successor rule), never to the keys of a superseded bundle**. A roster entry or pin names a bundle as an anchor, not as the keys to use, so a rotation after a device revocation or compromise recovery wraps to the replacement account key without a new roster entry, and checks a device signature only against a key the pinned account's device chain lists. Roster entries, chain records, wraps and envelopes name the bundle hash they used, so the receiving side checks inside normal traffic that the keys used are its own current ones. **When the KT follow-on ships, it logs these bundles, device chains and the org root as they are**; the format doesn't change. | Before this, nothing tied an account's current account and inbox keys to its identity key: a server could serve a valid identity key beside its own encryption key (council C1, F1, Daybreak 1). A hash-chained bundle lets a client accept a signed change (a new inbox key version) without a prompt, and refuse a rollback. Without the slot chain head, a server could hide a compromise recovery's slot removals from another device, which would wrap the next account key to the retired slots (council round 2 N6). |
| EE20 | **Signature format (normative, before P1).** Suite: ky-primitives `hybridsig` (`hybridsig/hybridsig.go`, `docs/HYBRIDSIG.md`): ML-DSA-65 (FIPS 204, hedged, empty context) and Ed25519 both sign `SHA-256(label ‖ 0x00 ‖ msg)`, and **a signature verifies only if both halves do**; an unknown algorithm tag is refused, with no negotiation and no single-half fallback. Labels are `kycalendar/e2ee/v2/<type>`, one per record type (section "Signed records"). `msg` is `bind(...)` exactly as `docs/CONTENT-ENCRYPTION-FORMAT.md` "Bindings" defines it (each field a 4-byte big-endian length then its bytes), over the type's fields in the listed order. Integers are decimal ASCII with no leading zeros, as v1 writes versions; hashes are 32 raw bytes; public keys are their published encodings; an absent optional field is zero bytes; a list is `bind(count, each element)` with elements sorted bytewise, and a tuple in a list is `bind(...)` of its elements; chains are named as Chain core item 1 says. **A record** is its type, its **body** (`bind(org_id, …the type's fields)`, or `bind(cell, …)` for `kypost-key`) and an ordered **signature list**. Each entry is a signer reference and a signature over `msg = bind(signer reference, body)`. The signer reference is one field whose bytes are `bind(kind, ID, version)`, nested and never flattened: (`identity`, account ID, identity key version), (`device`, account ID, device ID) or (`kypost-release`, release key ID, empty). A record has one signature, except a `bundle` that changes the identity key, which lists the new identity key first and the previous one second where EE19 requires it, and the unsigned forms Chain core item 5 names, whose list is empty (`bind("0")`); any other record with no signature is refused. A record's hash is `SHA-256(bind("kycalendar/e2ee/v2/hash", type, body, bind(count, each (signer reference, signature) in list order)))`, so it covers the whole list. ML-DSA is hedged, so signing the same body twice gives different bytes: **a client that retries an upload resends the identical record**, never a re-signed one, which would be a different record (and, on a chain, a fork). A record with an extra or missing field, or under another type's label, is refused. The identity private key lives where EE2 says; device signing keys never leave their device or the Krotri Verify extension store. **One exception (29 Dec 2026): the phone writer.** The Android app makes an ECDSA P-256 key in the phone's keystore at sign-in, because that keystore can't hold a hybrid key and a hybrid key kept outside it could be copied. The account's `web-keyring` signer vouches for the key with a hybrid signature, within 10 minutes of the sign-in (`kycalendar/e2ee/v2/phone-writer`), and the key then signs single requests (`kycalendar/e2ee/v2/phone-write`), covering method, path, query, preconditions, body hash, account, organization, session, time and a one-use nonce. It is no device: it is in no chain, signs no record, opens nothing, protects no content, and the server takes it for `PUT` and `DELETE` of objects in the account's own personal calendars that nobody else ever had a key or grant for, without guests, bookings or meetings. It ends with its session, at most 30 days after the sign-in, and with its signer's revocation. Somebody who breaks P-256 within that time and also has the session's token could change or delete such entries; they could not read any or seal content of their own, so at most an earlier version of an entry comes back. The server can't tell whether the key really is in hardware and makes no claim about it. | Without a normative encoding two implementations could sign the same record differently, and a missing domain separator would let one record type be replayed as another (council Daybreak 3). Reusing v1's `bind` keeps one encoding in the codebase, and `hybridsig` is the suite's shared signer with WebAssembly vectors. A single signature couldn't carry a bundle's two signers, and an account-shaped signer reference couldn't name KyPost's release key (council round 2 Daybreak N1, Opus L1, Gemini N14.1). |
| EE21 | **Signed grants and signed roster chains.** Grants and roster changes are signed, hash-chained records, not server rows. A **grant chain** per calendar holds `grant` and `revoke` records (`org_id`, calendar ID, target kind and ID, role, the group's roster head for a group target, `grant_seq`, previous hashes). A **roster chain** per group holds `add` and `remove` records (`org_id`, group ID, member account ID, member bundle hash, `roster_seq`, previous hashes). Who signs: **a grant on a calendar the user owns personally, by its owner under every policy**, and under `admin-signed` only to an account, never to a group (admins, who sign roster endings, are not served personal sharing graphs, EE13; a client refuses such a grant); otherwise an admin of the org root (EE22) under `admin-signed`; under `confirm`, a `manager` holder of the calendar for grants and revokes (an `editor` holder on a calendar with no `manager` grant, such as a suite group's), and for a group's roster only a current member of that same group by its own signed roster (EE7); **no candidate authorises itself:** the first grant of a calendar that has no holder yet (one the server made for a suite group) is signed by an existing pinned authority of that calendar, shown the server's list as a confirmation: its owner, a `manager` or `editor` holder of it, or an admin under the pinned org root (EE22). **An emptied roster is closed:** once G's roster is empty (its last member removed, or an emptying `re-anchor`), every `add` is refused unless an admin under the pinned org root signs it, under every policy, until an admin's `add` makes the roster non-empty; it closes again whenever it empties. A team that wants its group back makes a new group, whose record #1 carries no history and no grants. **A group's bootstrap is checked relative to each calendar C granted to it:** G counts on C (a holder wraps C to G, and G's members act with G's role on C: grant, revoke, handover, share and rotate) only if the roster head that C's grant to G names (`group roster head hash`, never empty: a group is granted only once it has a roster) lies in G's roster chain. For a personal C, an admin's `add` that reopens G after that head leaves G pending for C until C's owner grants it again. A grantor that bootstraps G signs G's first `add`, then C's grant to G naming it, in one batch; a grant to a group with a roster names its current head only after the grantor's client shows the members and who signed record #1, and waits while the roster is forked. Another calendar's authority, or a former authority of C, never counts. Anything else leaves G pending for C, with no wrap and no authority on C, and shown (Q15). A hosted build refuses a non-personal calendar's first grant signed by a converting holder (Migration step 5). Under `confirm`, group-level checks (EE6) accept any roster record #1 that isn't self-signed; a refusal relative to C makes G pending for C, never a fork. Under `confirm`, the next grant of a calendar with no current holder is signed by a member of its last revoked group whose role under that grant was `manager` or `editor` (EE6). **Every grant or roster ending names its key history:** a grant `revoke`, every role lowering, a changed grant tuple, and a grant `re-anchor` dropping such authority carry cutoffs naming the calendar key-version heads. A roster `remove`, changed member entry or `re-anchor` dropping a member names the group key-version heads and the key-version heads of every calendar where the group currently holds `manager` or `editor`, or still holds live EE6 handover authority; under `confirm` it also names those calendars' grant heads. These are `yes` at the heads the signer reads before the transition; a chain no longer served is named `no` at its pins, with an alert (Chain core item 4). The roster transition's cutoffs apply only to authority through this group, never independent ownership, a direct grant or another group. Historical grants, handovers and key records in the kept part still verify; outside it, even a record naming an old head cannot add authority, and its key version follows Rule 2. Missing chains keep none of the ended authority's additions, never destroy history, and are alerted. A member whose authority came only from a discarded branch addition has no kept part (Chain core item 3). Grant and roster chains follow the Chain core: a removed admin's records are cut off (EE22), and a fork pauses until a person re-anchors it. A client distributes a group key only under a roster record valid under the signing rules above. Clients keep a high-water mark per group and per calendar and refuse to go back. **A client never wraps to a member whose latest signed roster action is `remove`,** and treats a replayed older `add` as stale. **A client rotates on its own** when the signed grants and rosters no longer cover a holder in the chain head (EE9). A grant or roster row the server holds without a matching signed record produces no wrap. Pending shares gain a `(calendar, group)` shape beside `(group, member)` and `(calendar, account)` (EE4). | Signing a roster `add` without signing `remove` let a server replay an old `add` or never record a removal, and unsigned grants let it grant a group it controls (council F2, F3, H2). Hash chains with high-water marks make both detectable. EE7 and EE21 disagreed on who signs a personal share (council round 2 M3). A group with no roster yet, and a calendar with no `manager`, had no signer under `confirm` (round 3 Opus N6, Gemini M2), and letting the first listed member sign its own entry let a server-listed puppet bootstrap a group and receive calendar keys (round 4 Daybreak N1). Counting the authority of any calendar granted to the group let a puppet bootstrap it by granting its own calendar (round 5 Opus N2, Gemini H2), and counting C's former authorities let a revoked manager do it (round 6 Gemini H2), as did a puppet refilling an emptied group (round 7 Gemini H3); checking a refill only relative to C still gave the puppets G's history and G's authority on C (round 15 Opus N2, Neon H1), and checking only wraps relative to C let a puppet's record #1 in a group granted with no roster carry G's role on C (round 16 Neon F2). |
| EE22 | **The org trust root's lifecycle.** The org root is a hash chain of admin records (EE20). **Its genesis is pinned at the first admin's enrollment:** the first admin's verified client signs it, naming the org's share policy (EE7) and, when members already share under `confirm`, cutoffs on their grant and roster chains (Chain core item 4). A member that joins after the genesis pins it and the policy on first sight. **A member whose pin store records "no root" for the org** (one who enrolled before it) treats a genesis that appears later as a `re-root`: its client uses it only after the member approves it, with the admin's safety number shown. While a genesis or `re-root` awaits its member's approval, that client signs no grant or roster record, as in the lost-admins state below. Every client shows the admins' names and safety numbers on the org page. **Adding admin authority**, or **changing the policy** (a `policy` record), needs a record signed by an existing admin's device key; a `policy` record carries cutoffs (EE7). **An org-root record that moves the org from `confirm` to `admin-signed`** (a `policy`, `genesis` or `re-root`) **is refused while any personal calendar is granted to a group** (whose roster endings admins could not name, EE13, EE21): the server refuses to commit it, and an admin's client signs it only after the server reports none (a count, never the graph). A member's client that sees one committed while it verifies such a grant live pauses only the grant and roster signing that depends on the org root, never a personal owner's `revoke` of its own calendar's grant, and alerts; the pause clears once no such grant is live. Owners turn such grants into direct shares first. An org with no root is `confirm`. The org root follows the Chain core. **Removing admin authority** needs a signed `remove-admin` record, signed by another admin or by the removed admin (its own signature is checked before its cutoffs apply, Chain core item 4). It carries cutoffs (Chain core item 4), after which the removed admin's records are refused on the org root and can only narrow elsewhere (Chain core item 4). An admin that drops off the server's list with no signed record is shown to members as an alert only, and keeps its authority in the root. **When a signed record removes the last admin,** the org falls back to `confirm` on every client at that record's cutoffs, with an org-wide notice. **When every admin's devices are lost** (no signed removal is possible), the org stays `admin-signed` with new shares paused and a notice shown. Either state lasts until a **`re-root`**: the next record of the same org-root chain (so the history before it still verifies), signed by the new admin. It replaces the whole admin set with that admin, names the share policy, and carries cutoffs that end every earlier admin's authority. Each member's client uses it only when that member approves it (with the new admin's safety number shown). A `re-root` whose parents are every head of a forked org-root chain also re-anchors it (Chain core item 3). The server alone can never move an org out of `admin-signed`. **An admin who holds no calendars** (administrators resolve to no role on any calendar, `internal/access/role.go:43-46` at `a9df448`) enrolls like any account, with a device and bundle but no personal calendar or task list (Enrollment step 4), and signs only org root, grant and roster records; it never receives a calendar or group key. **The org's verified email domains** (from KyIdentity) are a signed record in the org root, signed by an admin's client after it **shows the list to the admin, who confirms it**. Clients use that list (EE23), and every member's client alerts when a `domains` record removes a domain. | The root decides who may grant keys, so its own changes need the same care. An unsigned addition would hand the server admin authority, and an unsigned removal of the last admin would let the server switch an org to `confirm`, where any holder signs rosters and new members are trusted on first sight. Pausing, rather than falling back, keeps the policy the org chose when every admin device is lost (council H5, F2.3). An unsigned policy would let the server pick `server-roster` (council round 2 H1); a removal with no cutoff would either strand a removed admin's history or let them keep signing (N4); a list the admin never saw lets a server drop a domain (M6). A genesis, `policy` or `re-root` with no cutoffs leaves the records signed around it with no defined authority, and a genesis pinned silently by long-standing members lets a server weaken their org (round 3 Opus N1, N3, Gemini H4). A client that kept signing under `confirm` while its member had not yet approved a genesis would undo what approving members did (round 4 Opus M6). |
| EE23 | **Classifying recipients without the log, and unenrolled recipients.** The client classifies an address as **internal** if its domain is in the org's verified domain list signed under the pinned org root (EE22), if the address is in a signed roster (the bundle the roster entry admitted names that address; a member's later bundle naming another address doesn't carry the membership to it), or if **the bundle the client has pinned for the address (or pins now, Launch trust) names this org's `org_id`**, for an address on a shared platform domain or while the org has no `domains` record. The last rule covers the org's accounts on a shared platform domain (`@krotrimail.com`, which is never classified by domain) and Couple and Family members, who have no domain or roster (Q14). It doesn't apply to an outside domain once the org has a `domains` record, so a server-made bundle for `x@gmail.com` can't pull an external invitation away from KyPost. **Before the org has a `domains` record**, an address on the sender's own domain, when that isn't a shared platform domain, takes the unenrolled path below: skeleton-only, never external mail. **A client never sends an org-domain address as external mail**, whatever the server says. **An address that more than one verified bundle claims** gets nothing (refused) when the domain list, or any of those bundles by the rules above, or a pin the client holds for any of those accounts, would make it internal: the client can't tell which is meant, and a server-made extra bundle must never turn a colleague into external mail. **A pinned colleague stays one:** when a bundle the client pinned for an account (the pin store's own evidence, not the served directory) names the address and makes it internal, the address goes only to that account, still internal; if the directory leaves that bundle out, serves another account's for the address, or serves one that no longer makes it internal, the address gets nothing. An internal recipient with no pinned or authenticated inbox key yet (they have not enrolled) gets a **skeleton-only envelope** (times, so free/busy works): an envelope with no ciphertext and an empty recipient inbox key version and fingerprint, signed as EE8 says, which the server holds in that account's scheduling inbox (the account has no calendar yet), where free/busy reads it. The account's first client files it into the personal calendar at enrollment, as the copy's signed or unsigned scheduling state, by its signature (EE8). The content waits in the organizer's own copy of the event, whose scheduling state lists the skeleton-only message (EE8), and the organizer sees "recipient hasn't set up encryption". Once the recipient's bundle appears, the sending device sends a completion envelope whose `completes` names the skeleton-only message, so it applies even after the recipient has already synced the skeleton; any other case sends a new message after the user approves the copy's current content and skeleton in a verified client (EE8). It never falls back to external mail. **Inbound iTIP from mail** reaches `POST /api/itip/inbound` (EE1) sealed at KyPost's edge: the readable skeleton KyPost cuts, and the whole mailed object sealed to the recipient's inbox key (KyPost's `docs/calendar-sealed-send-v2.md` section 4), which the client splits itself, showing its own split when the stored skeleton differs. It is unsigned, so clients show it as untrusted (EE4) and it changes a copy only as an unsigned message may (EE8). Free/busy counts no mail until the client files it, as plaintext mail stays pending. **KyPost defers inbound iTIP for an account that has not enrolled,** with bounded retention and retry, delivers it when the account enrolls, and tells the **recipient** visibly when retention ends (owner, 9 Dec 2026: the new hire must see meetings booked before day one). **KyCalendar never accepts plaintext** for such an account. Other Krotri orgs' users are external to this org and get plain iMIP through KyPost (EE10), which KyPost then delivers sealed to their own KyCalendar. | The old rule ("a verified account in the log") needed the log, which ships later. A server that claims an internal address is external could otherwise get the invitation in plaintext through KyPost (council H3, Daybreak 1 and 5, KT-3). An org's accounts on the platform domain share no org domain, so the bundle's `org_id` is what makes them internal (council round 2 Daybreak N4, Opus M6). A skeleton-only envelope needs somewhere to live before enrollment (Gemini N10). |

## Launch trust (no KT)

Launch has no key-transparency log (owner, 3 Dec). This section is what replaces it.

- **Signed bundles** (EE19). Every account key and inbox key a client uses comes from a bundle
  signed by an identity key the client has pinned, and every device signature is checked against
  the pinned account's device chain.
- **Trust first sight; verify optional.** A client pins an account's identity key the first time
  it uses it, from that account's bundle (or, under `admin-signed`, from the bundle an admin's
  roster entry names; that entry marks the member verified only if the admin compared their
  safety number, EE7). Safety numbers are shown on every contact and member page; comparing
  them is optional and marks the contact "verified".
- **Safety numbers (normative, `bind` and lists as EE20).** An account's **identity safety
  number** is `SHA-256(bind("kycalendar/e2ee/v2/safety/identity", org_id, account ID, identity
  key version, identity public key))`. A **chain-head safety number** (EE17) is
  `SHA-256(bind("kycalendar/e2ee/v2/safety/chain", chain ID, sorted list of head hashes))`, one
  head or every fork head. Both are shown the same way: the digest's first 30 bytes as six
  5-byte big-endian integers, each taken mod 100000 and written as five decimal digits, in six
  groups; the QR code is the byte `0x01` (this encoding's version) followed by the whole
  32-byte digest. A new derivation takes a new label and version byte. P2 has vectors for both.
- **One pin store per account.** Pins (identity keys and bundle high-water marks of contacts, the
  org root's head and the org's share policy (EE7), or "no root" while the org has none (EE22), the default calendar ID and the calendar of each event its user moved (EE8, changed only by a verified client), the verified incomparable-head antichain of every chain the account has seen, exact-key/version verification marks
  and blocked changes) are computed from one delta chain per account (Signed records), each
  delta sealed under the account key (HPKE info
  `kycalendar/e2ee/v2/pins`, AAD `bind(org_id, account ID, account key version, pin sequence)`) and
  signed by the writing device (EE20), with its own sequence and high-water mark. The stored
  row carries the account key version beside the ciphertext, so a
  client knows which account key opens it before it checks the AAD. A new device receives it
  inside the SAS exchange (EE18), from a device whose copy is current, so it doesn't trust on
  first use again. **A recovery with no verified device left has no trusted checkpoint:** the
  server could serve an older, authentic copy. The client restores those pins for display, for
  the key-change block and for a cutoff's `no` heads, where a stale head only voids more (Chain
  core item 4), but **blocks sharing, roster signing and inbox sealing to every
  contact until the user confirms that contact's current safety number**, whether or not the
  restored copy holds it. A restored pin may name a key the contact has since replaced, and a
  contact the server drops from the copy would otherwise be trusted on first sight again.
  Display and incoming content keep working meanwhile. It restores `event-calendar` and
  `default-calendar` as unset, and clears any restored entries in its post-recovery `pins`
  delta, so a calendar shared since can't become a fold target (EE8). A
  recovery while a verified device survives takes the pin store from that device instead.
- **The key-change block.** The pinned key is the identity key. A bundle signed by the pinned
  identity key that extends the pinned bundle chain is accepted silently (a new inbox key
  version, a new device). **Any other change** (a new identity key version, a bundle that
  doesn't extend the pinned chain, or a fork) **blocks sharing, roster signing and inbox sealing
  to that account, and accepting authority signatures from it** (its admin, grant, roster and
  key-chain records) until the user confirms the new safety number. Display keeps working, and
  content signed under the old pin stays marked as it was. A roster entry's bundle anchor
  doesn't follow an identity change: the member needs a new roster entry or a confirmation.
- **Checks inside normal traffic** (replacing self-monitoring of the log):
  - each device reads its own account's bundle and device chain heads at every sync and alerts
    on any entry no device of the account made (each device knows its account's entries through
    the pin store);
  - every wrap, roster entry, chain record and envelope names the bundle hash it used, and the
    recipient's client alerts when it names a bundle or inbox key that isn't the recipient's own
    current one ("someone sealed to a key that isn't yours");
  - clients refuse any chain going back past its high-water mark and handle a fork as the
    Chain core says;
  - holders can compare chain-head safety numbers (EE17).
- **The org trust root** is pinned at the first admin's enrollment and shown to members (EE22).
- **The pinned KyPost sending keys** (EE10) come with the client build and the Krotri
  Verify-pinned web bundle, one per cell, only in releases, each signed by KyPost's offline
  release-signing key and refused after its `not-after`. **Until Krotri Verify ships** (owner, 9
  Dec 2026), the web client carries KyPost's sending-key pin and release-signing public key in
  the bundle the server serves, so **the web pin is only as trustworthy as the served bundle**;
  native builds pin in the build. The pin set is one release file (`kypost-pins.json`) that a
  Verify-pinned bundle later carries unchanged.
- **The owner's accepted residual risks** (3 Dec, in writing):
  - a server that is malicious at an account's first contact can substitute that account's keys
    until someone compares a safety number (an admin's per-member comparison at approval counts;
    a batch approval without one authorises the member but doesn't verify them);
  - a server can show different devices different views (a split view) of bundles, device
    chains, rosters and key-version chains; it is undetectable until two of those devices compare
    or the KT log ships, and is detected when one client sees two branches (a fork).
- **What the KT follow-on adds, without changing any format here:** a witnessed log of the
  bundles, device chains and org roots as signed above; inclusion and consistency proofs
  checked by clients; self-monitoring of an account's own entries in the log; and an end to the
  split-view residual risk.

## Chain core (normative)

Every hash chain in this spec follows these five rules. A chain type's own section says only who
signs its records and what they mean.

1. **Chain identity.** A chain is named by `chain ID = bind(kind, scope ID)`. The kinds are
   `calendar` and `group` (key-version chains, EE17), `grant` (per calendar) and `roster` (per
   group, EE21), `org-root` (per `org_id`, EE22), and `bundle`, `device`, `slot` and
   `pins` (per account). A calendar's key chain and its grant chain therefore never share an ID.
   Every chain record has a sequence and a sorted list of previous hashes: one parent, except a
   merge record (item 3), and an empty list for record #1, whose sequence is 1. An
   authorization chain's record also has a sorted **state** list, which only a `re-anchor`
   fills (item 3). A head hash is a record's hash (EE20). Each tuple in a list field (a cutoff, a `chain` holder or wrap) is
   `bind(...)` of its elements, and the list is sorted on those bytes. **Every empty list field**
   (record #1's previous hashes, and an empty cutoff, domain, holder, wrap or head list) is
   `bind("0")`, EE20's list encoding with count zero; an empty single value is zero bytes; a flag
   is ASCII `yes` or `no`, including a cutoff's `current` (item 4). Section "Signed records" says which fields each action fills.
2. **Append.** A record's parent is the last record of the chain the client accepts, and its
   sequence is one above the highest sequence the client has seen in the chain, accepted or
   refused. The server commits a record only if its sequence is one above the current head's (a
   compare-and-set), so of two concurrent appends one commits; the server's current head is the
   record with the highest sequence it has committed. **A client never appends to a record it
   refuses** (one that fails verification, whose signer was never authorised for it, or that
   item 4 refuses); it appends to the last record it accepts. An ended authority's record that
   item 4's table limits rather than refuses is accepted, and may be built on. A refused record
   contributes nothing, and a record already built on one is judged on its own; a high-water
   mark counts only accepted records, so a head that omits a refused one isn't a rollback. A successor that skips only records a client
   refuses is, for that client, the valid branch, not a fork. A client whose candidate lost the
   compare-and-set discards it, never uploads it again, re-syncs, and signs a new record on the
   winner if its action still applies. A retry of an upload that may have committed resends the
   identical bytes (EE20). A discarded candidate that the server later serves is a fork. A
   **gap** is a previous hash the client is never served; a jump in sequence is not one, because
   a successor's sequence also counts refused records the client may never see.
3. **Forks.** Two accepted records with the same parent, or a successor that skips a record the
   client accepts, are a **fork**. Every append is a compare-and-set (item 2), so only an
   attacking server makes one. A client that sees one halts what depends on that chain and
   alerts the user and its other members. A record that ends a fork names every head its writer
   has seen; one it doesn't name is a new fork.
   - **Authorization chains** (`grant`, `roster`, `org-root`, `device`, `slot`) **never merge
     automatically.** Check each branch record under this chain's signing rules at its parent
     along its own branch from D (defined below), excluding void additions and records refused
     independently of the competing same-chain endings being classified. Authority validly
     added on that branch may sign a removal; the addition itself never enters
     the re-anchor state. Before same-chain endings run, build their directed **ending graph**:
     an edge E → F means E ends the signer of competing ending F, or of an ancestor F depends
     on along its branch. Collapse strongly connected components and process the resulting
     acyclic graph in topological order (independent components commute). Before evaluating each component, discard nodes, and nodes depending on ancestors, already refused by an effective predecessor component; recompute any remaining cycle. Each remaining non-trivial component stays a fork: its competing endings do not refuse one another, and their qualified removals apply together. A singleton applies its effective ending before successor components are evaluated. Incoming and outgoing edges belong to the condensed graph, not an unspecified traversal of its original nodes. Thus a cycle with a
     one-way tail has one outcome, not a traversal-order winner. Descendants signed by an ended
     authority after its own ending record remain refused (item 4).
     While one is forked, its client makes nothing that relies on it (no wrap,
     share, rotation, addition or record on it); applies every qualified branch removal (which
     deletes no wrap, item 4) and no branch's addition (a `re-root`'s new admin included); takes the stricter policy any branch names (`admin-signed`); and
     pauses new shares where a removal would leave the org no admin, as EE22's lost-admins state
     does. **A fork never drops a domain:** while forked, and in a `re-anchor`'s or `re-root`'s
     list, the domain list is every domain listed at D or in a qualifying branch `domains`
     record (the checks below; fail closed, EE23). **A
     `re-root` or `genesis` is never a branch record:** one this client's member hasn't approved
     (EE22) forks nothing, and none removes an admin, changes the policy or has cutoffs that
     apply there; a member-approved `re-root` naming every head ends the fork (EE22). A
     **removal** is a `revoke`, `remove` or `remove-admin`, a slot `remove`, and a changed
     entry, which removes the old tuple: a
     roster `add` with a new bundle hash or `compared`, a slot `add` that replaces a descriptor,
     an `add-admin` with a new bundle hash, or a `grant` naming a new roster head (even if it
     also lowers the role). A `grant` that changes only the role folds on the lattice `revoke` <
     `reader` < `editor` < `manager`: a kept grant takes the least role it has at D or on any
     branch, with D's roster head.

     The chain resumes only at a **`re-anchor`**: a record of its type whose parents are every
     fork head and whose `state` lists the result (devices, slots, grants, members or admins; on
     `org-root`, also its domain list and policy). **D**, the heads' **nearest common
     dominator**, is the deepest record on every path from record #1 to every named head (the
     empty state before record #1 if none); the **fork subgraph** is every ancestor of a named
     head that isn't at or before D. The state is D's minus every removal in the subgraph, with
     the stricter policy and no addition from it; additions are made again afterwards. A
     verifier recomputes it and refuses a `re-anchor` whose state differs. A subgraph record
     contributes its removals, and its cutoffs take effect (item 4), only if its encoding and
     signature check, its signer is authorised under this chain's signing rules (EE21, EE22,
     or the account's device/slot rules) at its computed branch parent, with a key its account's
     device chain adds (or its identity key), and item 4 doesn't refuse it. A valid branch
     addition can authorise that record without surviving into the re-anchor state; a void
     addition cannot. A discarded `policy` branch's cutoffs never take effect:
     only cutoffs of a policy equal to the resulting stricter policy apply. The domain union
     above is the only state exception: a qualifying `domains` record can add domains to that
     union, never remove any. Otherwise the record contributes nothing. These checks precede
     folding branch removals; they don't depend on which branch is visited first. A verifier
     syncs each such signer's device chain first (item 4), so every client outside a split view
     judges it alike.

     The signer is an authority the chain's rules allow at D whom no effective, qualified
     subgraph removal ends, or,
     on `device` and `slot`, the identity key the latest accepted bundle names; a person approves
     it after comparing the heads' chain-head safety number (Launch trust) with another holder,
     member or device of the account. With no such signer the chain stays paused, like the
     lost-admins state (EE22), which on `org-root` ends at a member-approved `re-root` naming
     every head (with a `re-anchor`'s domain list). After re-anchoring, authority only a discarded
     subgraph addition gave has no kept part in other chains (item 4); that does not undo the
     qualified branch removals used to compute this re-anchor. Every `re-anchor` dropping or replacing authority carries the cutoffs item 4 requires for that ending, unless effective branch cutoffs already end that same authority. A branch-only addition that is discarded still has no kept part. A `device` or `slot` `re-anchor`
     commits in one compare-and-set with a successor `bundle` naming its heads; its signer runs
     EE9(1) for every device it removes (EE18's recovery, if none is left), a dropped device
     counts as an unwiped one (EE18 offers the identity rotation), and a dropped slot gets no
     later account key version. An empty state returns the chain to its bootstrap rule: no
     device is EE18's recovery with no verified device left, no member a closed group (EE21: only an
     admin's `add` under the pinned org root reopens it), no grant a calendar with no holder (EE6), no
     admin the lost-admins state.
   - **Key-version chains** (`calendar`, `group`): the merge record is EE17's `resolve`, a new
     version for exactly the holders the grant or roster state covers, made after the
     `re-anchor` of any authorization chain the version relies on.
   - **`bundle`:** a fork is a key change for every contact (Launch trust). The account's next
     bundle names every head, and contacts confirm it. A fork whose heads all carry the pinned
     identity key version (a candidate that lost its compare-and-set, replayed) is resolved
     silently by that next bundle; the account's own devices still alert on any head none of
     them made.
   - **Convergent state** (`pins`): a fork does not halt. Readers compute
     each parent's state, merge it, then apply only the record's own deltas (Signed records).
     **Pins form an explicit join-semilattice:**
     - Contact identity candidates are sets of exact `(account ID, identity key version,
       identity public key)` tuples, each holding the **antichain of bundle heads** seen under
       it. Join takes the union of candidates and, per candidate, of bundle heads; a head is
       dropped only with a verified ancestry proof, as for high-water marks, so a linear
       successor bundle replaces its ancestor silently. **Choices are observed-remove sets:**
       each `set` of a `contact-choice` adds a tag, the hash of its `choice` evidence, and a
       `clear` names the tags it removes, each seen in its parent state. Added and removed tags each join by
       union, and a tag is live while added and not removed, so a clear beats the set it names
       on every branch, and a later choice (a new observation, so a new tag) is never beaten
       by an older clear. For the current candidate-set root, no candidate with a live tag is
       unconfirmed, one is the active choice, and two or more are a conflict. The **active candidate** is the only candidate, or the singleton choice. Two
       or more candidates with no singleton choice, or a conflict, are a mandatory key-change
       block naming every candidate, never an unset pin, and leave **no active sealing key**.
       A verified client's explicit choice after seeing every candidate sets an entry over the
       current root in a causal successor; an authorised explicit `clear` removes the tags it
       names; candidates remain as evidence. A choice over an older root (before a
       newly learned candidate) is not counted. **A same-identity fork block** is active
       while the active candidate holds two or more bundle heads: it has no sealing key, a
       safety-number confirmation doesn't clear it, and it clears by itself when a verified
       successor bundle naming every head collapses them (`bundle` above). Neither sequence
       nor a verification mark chooses a winner.
     - A chain high-water mark is the **antichain of verified incomparable accepted heads**.
       Join is union, removing a head only with a verified ancestry proof that it is an
       ancestor of another retained head; sequence numbers never prove ancestry. This also
       covers bundle and org-root heads. Missing proof preserves both heads and the fork.
     - Verification marks are sets bound to the exact account, identity public key and key
       version compared. They join by union and never verify another candidate or version.
       Blocks join by union and beat competing clears. The pinned policy takes the stricter
       value. **The org root pin is a candidate set** of (root chain ID, genesis hash), with
       no-root as the empty pair, joined by union; differing candidates block authority until a
       singleton set of member-approved `org-root-choice` entries over the current root,
       joined like contact choices.
     - Single choices (default calendar, event calendar) agree across all parents or become
       unset until a verified client chooses again; this rule never applies to identity pins
       or high-water heads.
     A candidate-set root is `SHA-256(bind("kycalendar/e2ee/v2/candidates", account ID, sorted candidate tuples))`; each contact tuple is `bind(identity key version, identity public key)`, keyed on the identity only, so a routine bundle extension never changes the root or re-blocks a confirmed contact; for the org root the account ID is the org ID and each tuple `bind(root chain ID, genesis hash)`. The block, the choices and any checkpoint carry this root; the `contact` entries carry the bundle heads. Evidence references join by sorted union, and a checkpoint's `authority heads` are the sorted union of `bind(chain ID, head hash)`. Each join is a union (for choices, of added and removed tags), a maximum or a fixed tie-break, so every join is associative, commutative and idempotent. A writer names every seen head;
     an empty delta suffices to merge. Restart, checkpoints and SAS transfer preserve the
     complete candidates, blocks, marks and antichains, not a sequence-selected projection.
4. **Cutoffs.** Every authority ending carries a sorted list of
   `(chain ID, head hash, current)` cutoffs: device revocation, identity replacement, grant
   revocation or lowered/changed grant authority, roster removal or changed membership,
   org-root/admin/policy endings, and a `re-anchor` dropping any such authority. The list is
   the ended authority's boundary, and nothing else:
   - **Authority boundaries:** name every chain the ended authority can sign in. **An ending
     ends one tuple:** the grant tuple (target, role, roster head), the roster member tuple
     (member, bundle hash, `compared`), the admin tuple (admin, bundle hash), a device key or an
     identity key version. A record also authorised by a tuple added after the ending (a
     re-approval, a new `add-admin`, a new grant) or by EE6's former-group handover authority
     is judged under that authority, not as post-cutoff. EE6 handover authority ends only at
     a roster-ending cutoff or when a new current holder takes over, never at the grant
     `revoke` that creates it. A grant ending names the calendar key-version chain; a roster
     ending names the group key-version chain and the calendars where the group **currently**
     holds manager/editor authority or still holds live EE6 handover authority, plus the
     scoped grant chains EE21 specifies. Device/identity endings name the account's own
     chains and its writable calendar, group, grant, roster and org-root chains. Org-root
     transitions name that root, every roster and every non-personal calendar's grant chain.
     Each readable affected head is `yes`; the server commits only while every `yes` head is
     current (one compare-and-set). On failure the client re-syncs and re-signs. A chain no
     longer served is `no` at every pinned head, with an alert. Forks are named once per head;
     a chain with no record is not named. Cutoffs end only the named route of authority,
     never an independent ownership, direct grant or other-group route.
   A device append and its pin update commit together. An identity-changing bundle commits
   with EE18's device and slot records. The ending's own signature is checked before the
   transition, so a removed admin may sign its own removal. Refused or ineffective endings
   apply none of their cutoffs.
   - **Its own chain** means the chain containing the ending record: `device` for a device
     `revoke`, `bundle` for an identity-changing bundle, `org-root` for its transitions,
     `grant` for a `revoke`, changed grant tuple or role lowering that ends that tuple's manager/editor signing authority (never EE6's former-group handover authority, which a last `revoke` creates),
     and `roster` for a member removal, whether or not it carries cross-chain cutoffs.
     This rule follows the ending transition itself, not the presence of a cutoff list.
     The ended authority keeps what lies at or before that
     record's parent (at or before every parent for a multi-parent ending). Its records that
     descend from the ending record are always refused. Other branches signed by it are
     refused, not forks, except the mutually ending branches item 3 identifies before applying
     their cutoffs. Those remain a fork until a `re-anchor`; no evaluation order chooses one.
   - **In every other chain** the ended authority's **kept part** is what lies at or before
     every head a cutoff of that authority names there, so no second cutoff, even its own,
     widens the first. **A route an earlier effective cutoff already ended stays bounded by
     it:** a later ending of another tuple on the same route need not name that chain, and
     its silence there voids nothing (G's grant on C lowered at gr4, naming C's heads, then
     Bob removed from G: Bob's G-route history on C keeps what gr4's cutoff kept). Otherwise
     a chain no cutoff names keeps nothing. On an authorization chain, its record
     outside the kept part whose parent is **strictly before** a head its cutoffs name there is
     refused, not a fork. A linear successor of a named head follows the table, not this
     old-parent refusal (Residual risks). A record valid only
     under the ended authority (its signer, the old policy or the old identity key) outside the
     kept part follows one principle, whoever built on it, so a split view can't make it stick:
     **after its cutoff, an ended authority can only narrow, never widen, and never destroy.**

     **Rule 1: it can only narrow.**

     | Chain | What the record contributes |
     |---|---|
     | `grant`, `roster` | Only its removals (a changed entry's old tuple included, item 3), which keep custody (below). Its additions, raised roles and new tuples are void and are made again (Residual risks). |
     | `bundle`, `org-root`, `device`, `slot` | Nothing: it is refused. A bundle could replace account/inbox keys or devices; a removal elsewhere can widen trust or lose content: removing the last admin moves the org to `confirm` (EE22), a dropped domain sends colleagues plaintext iMIP (EE23), and a removed recovery slot gets no later account key version. |
     | `pins` | Only independently verifiable, monotonic narrowing deltas against the reader's computed parent state (merged parents for a merge). A high-water mark needs its actual head served and verified by that reader, with matching sequence and ancestry. Key-change blocks accumulate. A clear, rollback, new pin, verification mark, default calendar or event calendar is ignored. Only a new delta from a client authorised at that delta's position can reassert a trust-raising choice; descendants inherit the computed state, never a carrier's claimed snapshot (Signed records). |
     | `calendar`, `group` | Rule 2 below. |

     **Removals keep custody.** No grant or roster removal, changed entry or `re-anchor`
     deletes a wrap, whoever signs it and whenever. It ends future authority only: the removed
     holder gets no new share, rotation or version, the server stops serving it that calendar
     or group (ciphertext and wraps), and holders rotate as EE9(2) says. Its existing wraps
     stay on the server as **former custody**, valid by the chain records that bind them:
     never served to the removed holder (except a last grant's former wrap for EE6's
     handover), never given a newer version, and served again only if a later authorised
     record makes it a holder again. A former wrap is deleted only with
     its holder's account erasure or the calendar's deletion (Org lifecycle). A removed
     holder could always have kept the key bytes, so deleting its wrap would protect nothing
     and could only destroy the last path to a version. **A removal therefore applies or is
     refused by its authority alone** (item 3 and the table above), never by the state of a
     key-version chain, so every reader, early or late, computes the same roster and grants,
     and no removal strands a version.

     On every chain but `calendar` and `group`, a record that relies on a void addition (signed
     by a member, admin or device only one gave) is refused and alerted. A record valid only
     under an ended authority never applies new cutoffs: its `roster` removals narrow access
     (keeping custody, above), but its carried cutoffs, like those of a refused `org-root`,
     `device` or `bundle` record, do not take effect. The removed member's group-derived grant
     authority is judged at this roster removal's position: it is absent from the resulting
     roster for future signing, without retroactively voiding grants in the earlier kept part.
     This does not manufacture a historical grant cutoff from the ended signer's void list.
     Grant and roster cutoffs of a still-authorised ending preserve their scoped history as above; an ended signer cannot manufacture a new historical boundary.

     **Rule 2: it destroys nothing.** On `calendar` and `group` a version or wrap it made, or one
     that relies on a void addition (a signer or holder only one gave, even where EE17 would
     refuse it), stays readable to whoever can unwrap it. The chain is **due for rotation**
     (EE9(2)): no client writes new content under it or names it as a rotation's new version. A share or handover of history still wraps it to the covered holders, after the chain's writable version is clean; its parts remain untrusted. Every
     part under it is untrusted despite its internal trust map, and a fold never promotes it
     to `holder` without explicit holder acceptance (EE4). The version confers no authority.
     Rule 2 relaxes only the signer-authority and holder-coverage checks:
     encoding, signature, parent hashes, the wrap-hash binding and the existence of the head it
     names still apply. Where that named head is refused, EE17's forward rule runs from its
     **nearest accepted ancestors**: walk backwards on every parent path, stopping at the first
     accepted record on each; the successor must equal or descend from every resulting head.
     This includes every parent path of a refused multi-parent `re-anchor`, not an arbitrary one.

     A client syncs a signer's device chain before accepting its record; a server can delay a
     `revoke`, but once it lands a chain record is judged again under this item. Live envelopes
     and replies follow EE9(1): one is refused only if first received after the revocation.
5. **Unsigned forms.** A record may have an empty signature list (`bind("0")`, EE20) only in these
   forms: an `account-wrap` that an unverified web session writes for a passkey or recovery slot;
   an `envelope` from mail or from an unverified web session (EE8, EE23); a skeleton-only `reply`
   from the KyPost RSVP card or out-of-office (EE8), and a `reply` from an unverified web
   session. Each is encoded exactly like its
   signed form, and its hash covers the empty list. It authorises nothing. An unsigned
   `account-wrap` opens only an account key that matches the signed bundle. An unsigned envelope
   or reply never changes what a signed message set (EE8). Any other record with no signature is refused.

## Signed records

Every record below is signed under EE20, except the unsigned forms of Chain core item 5, with
label `kycalendar/e2ee/v2/<type>`, body `bind(org_id, …fields in this order)` and `msg` =
`bind(signer reference, body)`. A `kypost-key` or
`kypost-arrival-key` body starts with the cell in place of `org_id`.
The `envelope` and `reply` field lists already begin with `org_id`, which is not repeated. Every
chain record follows the Chain core: `previous hashes` is its sorted parent list, and its
sequence follows item 2.

**Sealed state (`pins`, normative).** The outer signed record and its HPKE info/AAD
keep their field order. Its plaintext is one of:

- `bind("delta", changes, evidence table)`, where `changes` is the EE20 sorted list of
  `bind(entry key, operation, value, evidence references)`, at most one change per key;
- `bind("checkpoint", covered heads, authority heads, state entries, evidence table, state root)`
  under the checkpoint rules below. This is an authenticated device computation, never a
  server-supplied replacement snapshot.

`operation` is ASCII `set` or `clear`. A clear's value is zero bytes, except a choice clear's (the sorted list of tags it removes); evidence references are
an EE20 list of raw SHA-256 hashes. Evidence is deduplicated by hash: the evidence table is a
sorted list of `bind(hash, kind, bytes)`, with `hash = SHA-256(bind(kind, bytes))`. `kind` is
`head` (`bind(chain ID, bind(type, body, signature list))`: the head record only; its ancestry
is verified from the reader's synced chain store, and a missing ancestor leaves the evidence
unproven, never trusted) or `choice` (`bind(entry key, exact displayed value, observed state
root)`, the observed root being the state root, as a checkpoint computes it, of the computed
parent state the containing delta folds onto, so a choice made again after a clear has a new tag). All tuple/list encodings
use EE20 `bind`; fields are never flattened or JSON-encoded. Integers, flags and hashes follow
EE20. Canonical empty lists are
`bind("0")`, absent scalar fields are zero bytes, never a null, omitted field or empty list.
Reject unknown namespaces/kinds/operations, wrong arity, duplicate entry keys (even identical),
duplicate evidence hashes or list elements, unsorted lists, missing references and trailing
bytes. Enforce limits before allocating or verifying signatures.

**Entry namespaces.** The key column gives the exact nested `bind` field order, including the
literal namespace as its first field. Each row has a canonical positive and rejection vector
in P1.

| Entry key (`bind` in this order) | Value encoding for `set` | Evidence |
|---|---|---|
| `event-calendar`, organizer account (for an external organizer, `mailto:` and its address normalized as for account lookup), UID | calendar ID bytes | verified client's explicit owned-calendar choice for that event (EE8); a verified client clears it when the copy leaves that calendar or is deleted |
| `contact`, account ID, identity key version, identity public key | sorted list of bundle head hashes | each served signed bundle under that exact identity; `set` unions candidates and heads, never replaces another |
| `contact-choice`, account ID, candidate-set root, identity key version, identity public key | zero bytes | explicit confirmation of every candidate under that root; resolves identity conflicts only; an observed-remove set: the state value is `bind(added tags, removed tags)`, a tag being the `choice` evidence hash (item 3) |
| `hwm`, chain ID, head hash | `bind(sequence)` | served, verified head and ancestry; merge uses an antichain, never the sequence |
| `verified`, account ID, identity key version, identity public key | `bind(compared safety-number digest)` | exact-key/version user comparison; no mark applies to another key |
| `block`, account ID, candidate-set root | sorted list of candidate tuples `bind(identity key version, identity public key)` | key-change evidence; conflicting candidates also synthesize this block during join. A same-identity bundle fork block is computed from the active candidate's bundle heads, never stored (item 3) |
| `org-policy`, org ID | ASCII `admin-signed` or `confirm` | verified org-root record; stricter policy wins a fork |
| `org-root-pin`, org ID, root chain ID, genesis hash | zero bytes; both key fields empty for no-root | verified root or member approval; `set` accumulates candidates |
| `org-root-choice`, org ID, candidate-set root, root chain ID, genesis hash | zero bytes | member approval of every observed root candidate; an observed-remove set as `contact-choice` |
| `default-calendar`, account ID | calendar ID bytes | verified client's explicit owned-calendar choice |

A delta is its containing record's own change. Fold it onto the reader's **computed parent
state**, or joined computed parents, never a writer's claimed state. Omission preserves an
entry; an ignored change stays absent in descendants unless an authorised writer emits a new
choice. Only authorised, causally later explicit choices/clears can lower trust barriers;
contact candidates and verified incomparable heads are not cleared by a conflicting choice.
An ancestor head may be removed only with the verified ancestry proof.

**Position, not receipt time.** "Currently authorised" means authorised **at the containing
delta's chain position**, under its verified device/identity history and every applicable
cutoff, never at the reader's wall clock.

**Bounded epochs and checkpoints.** An epoch ends before 4096 records or 16 MiB of decrypted
deltas/evidence, whichever comes first. A verified, authorised device computes joined state
at **every current parent head**, deduplicates live evidence, and appends a signed checkpoint
as the next record of that same chain (its previous hashes equal `covered heads`). It binds
all authority heads needed to judge its writer and state. `state entries` is the sorted list
of `bind(entry key, value, evidence references)` with the namespace encodings above. Its root is
`SHA-256(bind("kycalendar/e2ee/v2/state", chain ID, covered heads, authority heads, state entries,
evidence table))`. The entire payload remains account-sealed and its ciphertext hash signed.
The state must equal the computed parent join, including every conflict and antichain; a
checkpoint makes no user choice.
A device with parent state recomputes and compares the root before accepting it. A choice's
removed tags stay as hashes; the `choice` evidence bytes behind them drop.

A new/restarting device may start from a checkpoint attested by an account device whose
checkpoint record is in its kept part, after syncing that signer's bundle/device history and
cutoffs. **Post-cutoff or void-authority checkpoints are refused outright**, not accepted as
narrowing deltas. For a merged frontier, all covered heads and their evidence are required;
no checkpoint silently resolves a fork. The SAS exchange may carry the computed state and
root as well as heads, authenticated inside the device-sealed transfer and checked against
the transferred record hashes; it does not require replay from record #1. A server rollback
behind an already pinned or SAS-transferred frontier is refused. Recovery without a surviving
verified device still follows Launch trust's reconfirmation rule, not this shortcut.

Cap a delta at 1 MiB and 1024 changed entries, a checkpoint at 64 MiB and 65536 state entries,
each evidence item at 1 MiB, and every transport chunk at 1 MiB (hash-bound before assembly).
A writer checkpoints before the epoch limit. If live state/evidence exceeds the checkpoint cap, pause new pin writes with an
explicit storage-limit error: do not drop a pin or fork head to fit. Retain current
checkpoint, its live deduplicated evidence, authority/cutoff proofs and the bounded suffix;
pre-checkpoint delta payloads may then be pruned. Keep the signed chain/ancestry proofs needed
to establish cutoffs and frontiers. If a later stale cutoff makes a checkpoint untrusted,
replay from an earlier still-trusted checkpoint/archive; with no such proof, stop trust-raising
actions and request a surviving device's authenticated state. Never reinterpret missing
history as empty state. Thus work per ordinary restart is bounded by a checkpoint and an
epoch, not account age; immutable authority proofs and unresolved forks may still grow.

| Type | Fields after the signer reference and `org_id` | Signed by |
|---|---|---|
| `bundle` | account ID, email (as normalized for account lookup), bundle version, previous hashes, identity key version, identity public key, account key version, account public key, inbox key version, inbox public key, device chain head hash (the first `web-keyring` record at hosted enrollment; empty after a self-hosted web enrollment with no device), slot chain head hash, cutoffs (when the identity key version changes, EE18; empty otherwise) | the identity key it names, then the previous identity key on an identity change where EE19 requires it (EE20's signature list) |
| `device` | account ID, device sequence, previous hashes, action (`add`/`revoke`/`re-anchor`), device ID, X-Wing public key, signing public key, client kind, cutoffs (for `revoke` and dropped device authority at `re-anchor`), state (`re-anchor`: sorted (device ID, X-Wing public key, signing public key, client kind)) | a verified device key in the chain (the first, and those at a reset, by the identity key, EE18); a `re-anchor` as Chain core item 3 says. An `add` for a device ID already in the chain is refused |
| `org-root` | root sequence, previous hashes, action (`genesis`/`add-admin`/`remove-admin`/`re-root`/`domains`/`policy`/`re-anchor`), admin account ID, admin bundle hash, sorted domain list (each lower case with no trailing dot; clients compare addresses and platform domains in that form, and read an older mixed-case list in it too), share policy (`admin-signed`/`confirm`; on `genesis`, `re-root`, `policy`, `re-anchor`), cutoffs (`genesis`, `remove-admin`, `re-root`, `policy`, a replacement `add-admin`, and a `re-anchor` that removes an admin no effective subgraph cutoff ends), state (`re-anchor`: sorted (admin account ID, admin bundle hash)) | the first admin (genesis), an existing admin (`add-admin`, `domains`, `policy`), another admin or the removed admin (`remove-admin`), the new admin (`re-root`, accepted per member), an admin at the nearest common dominator whom no fork record removes (`re-anchor`, Chain core item 3) |
| `grant` | calendar ID, grant sequence, previous hashes, action (`grant`/`revoke`/`re-anchor`), target kind, target ID, role, group roster head hash (EE21), cutoffs (for ended authority, EE21), state (`re-anchor`: sorted (target kind, target ID, role, group roster head hash)) | EE21 (a personal calendar's owner, under every policy); a `re-anchor` as Chain core item 3 says |
| `roster` | group ID, roster sequence, previous hashes, action (`add`/`remove`/`re-anchor`), member account ID, member bundle hash, `compared` (`yes`/`no`), cutoffs (for every member ending, EE21), state (`re-anchor`: sorted (member account ID, member bundle hash, `compared`)) | EE21; a `re-anchor` as Chain core item 3 says |
| `chain` | scope (`calendar`/`group`), scope ID, chain sequence, version, sorted previous hashes (empty for record #1; one; every fork head for `resolve`), reason, public key, sorted holder list (kind, ID, bundle or group chain head hash, empty for a pending holder, `pending` flag), sorted wrap list (version, target kind, target ID, SHA-256 of the wrap ciphertext), grant head hash (empty on group chains, and on a calendar with no grant record yet, such as an unshared personal calendar), roster head hash (empty on calendar chains); never a head of a forked chain (Chain core item 3) | EE17 |
| `wrap` | scope, scope ID, version, target kind, target ID, target key version, target bundle hash (the group chain head hash for a group target), SHA-256 of the wrap ciphertext | the wrapper's device key (the identity key for self-wraps at a web enrollment, EE18); valid while the `chain` record that binds its hash is (EE9(1)) |
| `slot` | account ID, slot ID, kind (hosted: `keyring` or `device`; self-hosted: `passkey`, `recovery` or `device`), slot public key, descriptor sequence, previous hashes, action (`add`/`remove`/`re-anchor`), state (`re-anchor`: sorted (slot ID, kind, slot public key)) | a device key of the account (the identity key at enrollment and at a reset, EE18); a `re-anchor` as Chain core item 3 says. An `add` for a slot ID already in the chain replaces its descriptor, as when the first verified client after a web enrollment re-signs the slots the user keeps |
| `account-wrap` | account ID, slot ID, slot public key, account key version, SHA-256 of `key_slots.account_wrap` | a device key of the account (the identity key at enrollment). A passkey or recovery slot that an unverified web session writes is unsigned, so every client that opens any slot also checks the opened account key against the account public key in the account's signed bundle (EE19) and refuses a mismatch. A signed one stays valid after its signer's later revocation while the key it opens matches that version in the account's verified bundle chain |
| `previous-key` | account ID, older version, older public key, newer version, SHA-256 of the `account_previous_keys` ciphertext | a device key of the account, always: only verified clients make account key versions (EE18), so an unsigned row is refused. The older key it opens must match its older public key and, where the account's verified bundle chain names that version, that bundle's key; it stays valid after its signer's later revocation while both hold (EE9(1)). A migrated account's legacy key is named only here (Migration step 2) |
| `envelope` | the fields of EE8's envelope AAD, then the SHA-256 of the HPKE ciphertext (empty for a skeleton-only envelope) | the sender's device key, or none (Chain core item 5); it changes signed scheduling state only if the signer is the authorised sender (EE8) |
| `reply` | the fields of EE8's reply signature | the attendee's device key, or none for the RSVP card, out-of-office and an unverified web session (Chain core item 5) |
| `pins` | account ID, pin sequence, previous hashes, SHA-256 of the sealed pin-store payload (delta or checkpoint) | a device key of the account (the identity key for the first store at enrollment); an unverified web session's new pins apply only in that session until a verified client signs them |
| `kypost-key` | key version, public key, not-before, not-after (after the cell, which takes `org_id`'s place and isn't repeated) | KyPost's offline release-signing key (signer kind `kypost-release`), pinned in builds (never a sending key) |
| `kypost-arrival-key` | the fields of `kypost-key`, in the same order; the key signs what KyPost's receiving process seals (`docs/CONTENT-ENCRYPTION-FORMAT.md`, "An arrival's signature"), and nothing else | as for `kypost-key` |

A client refuses a record whose signature fails, or whose signer was never authorised for its
type at that point in the relevant chain. An ended authority's record after its cutoff is
refused only where Chain core item 4 says so (its own chain except mutually ending branches,
`bundle`, `org-root`, `device`, `slot`, a parent strictly before a named head, reliance on a void
addition, or a post-cutoff or void-authority `pins`
checkpoint); elsewhere it stays an accepted link that
contributes only what item 4's table allows.

**Action fields.** Every field of a chain record's type is always present. The account, calendar,
group or scope ID, the sequence and the previous hashes are always filled. `state` is filled
exactly on a `re-anchor` (Chain core item 3). The table says which
of the remaining fields each action fills; the others are empty (zero bytes, or `bind("0")` for a
list, Chain core item 1), and a record that fills a field the table leaves empty is refused. P1
has a canonical vector for every row.

| Record | Action | Filled | Empty |
|---|---|---|---|
| `device` | `add` | device ID, X-Wing public key, signing public key, client kind | cutoffs |
| `device` | `revoke` | device ID, cutoffs | X-Wing public key, signing public key, client kind |
| `device` | `re-anchor` | state; cutoffs for dropped device authority not already ended by effective branch cutoffs | device ID, both public keys, client kind; cutoffs otherwise |
| `slot` | `add` | slot ID, kind, slot public key | none |
| `slot` | `remove` | slot ID | kind, slot public key |
| `slot` | `re-anchor` | state | slot ID, kind, slot public key |
| `grant` | `grant` | target kind, target ID, role; group roster head hash for a group target, never empty (EE21); cutoffs for a lowered role or changed grant tuple (EE21) | group roster head hash for an account target; cutoffs otherwise |
| `grant` | `revoke` | target kind, target ID, cutoffs | role, group roster head hash |
| `grant` | `re-anchor` | state; cutoffs for dropped authority not already ended by effective branch cutoffs | target kind, target ID, role, group roster head hash; cutoffs otherwise |
| `roster` | `add` | member account ID, member bundle hash, `compared`; cutoffs when replacing a member entry (EE21) | cutoffs otherwise |
| `roster` | `remove` | member account ID; cutoffs for the member ending (EE21) | member bundle hash, `compared` |
| `roster` | `re-anchor` | state; cutoffs for removed membership not already ended by effective branch cutoffs (EE21) | member account ID, member bundle hash, `compared`; cutoffs otherwise |
| `org-root` | `genesis` | admin account ID, admin bundle hash, share policy, cutoffs (empty when no member has shared) | domain list |
| `org-root` | `add-admin` | admin account ID, admin bundle hash; cutoffs when replacing an existing admin tuple with a new bundle hash | domain list, share policy; cutoffs for a new admin |
| `org-root` | `remove-admin` | admin account ID, cutoffs | admin bundle hash, domain list, share policy |
| `org-root` | `re-root` | admin account ID and bundle hash (the new admin), share policy, cutoffs; the domain list when it names more than one parent (Chain core item 3) | domain list otherwise |
| `org-root` | `domains` | domain list | admin account ID, admin bundle hash, share policy, cutoffs |
| `org-root` | `policy` | share policy, cutoffs | admin account ID, admin bundle hash, domain list |
| `org-root` | `re-anchor` | state, domain list, share policy; cutoffs when it removes an admin no subgraph cutoff ends (Chain core item 3) | admin account ID, admin bundle hash; cutoffs otherwise |
| `chain` | every reason | every field; `version` and `public key` are the new version for `create`, `rotate`, `reset` and `resolve`, and the newest existing version for `share` and `handover` | the head of the other scope (EE17); the grant head while the calendar has no grant record |

## Key flows

### Hosted enrollment, unlock and signing

The browser generates a 32-byte X-Wing slot seed independently of the account key. It seals the
slot seed and the logical web device’s X-Wing and hybrid signing keys with the Calendar subkey,
using the suite helper’s `kycalendar/keyring-wrap/v1` label and `slot-seed` purpose. The server
stores this `keyring/1` envelope in slot ID `keyring`. A separate `account_wrap` seals the
current account key to the slot public key. The enrollment identity signs the descriptor and
`account-wrap` record. Unlock verifies both and checks the opened key against the signed bundle.
An account-key rotation wraps the new version to the authorized slot public key.

The hosted enrollment transaction accepts one `web-keyring` device, one `keyring` slot and a
first bundle naming that exact device record. The handoff capability authorizes the entire
batch. The client erases the enrollment identity key and capability after the attempt. After an
ambiguous outcome it reads the committed slot and chains before trying again. A trusted browser
unlocks with its cached wrapping key. Suite recovery uses the `KYR1` Emergency Kit.

| Hosted signer operation | Authority after enrollment |
|---|---|
| Calendar creation, rotation, shares, grants, revocation, roster membership, pins, invitations and replies | The web device can sign within the account’s permissions. |
| Initial org-root genesis and admin-signed approvals | A signing-only administrator with the Calendar admin role can sign these. |
| Scheduling completion | The server and recipient refuse a web-signed `completes` envelope. Once the recipient enrolls, the sender may approve and send a new message. |
| Account or inbox key versions, bundles, previous-key history, device or slot administration, identity reset, compromise recovery, and post-genesis org-root changes | Require verified-client authority. The API and chain verifiers enforce the signer kind recorded in the device chain, including mutations carried alongside an allowed record. |

Hosted first-verified-client reset, revocation of the shared web signer and fresh-key restore
belong to the future verified-client spec. The hosted launch refuses web-signed and proof-less
reset. The enrollment protocol and verifier rules are specified in §§1.1–1.4 and 2.4–2.5 of the
[hosted web design](2026-12-11-calendar-web-keyring-client-design.md).

### First sign-in (self-hosted enrollment)

1. The user signs in with KyIdentity. KyCalendar sees an account with no account key.
2. The client generates, on the device: the device keys (X-Wing and signing, on a verified
   client), the account key, the identity key and the inbox key. It also generates a recovery
   code (128 bits, at-rest E9).
3. The client seals the account key to the device key and to the recovery slot, and, on a
   verified client, the identity key to the device key only. In the browser, it also seals the
   account key to a passkey PRF slot. The passkey is the web unlock. **Hosted mode has no
   passphrase fallback:** a browser without PRF unlocks with the recovery code, or through a
   device link from a verified device (Krotri Verify phase 2), so every web unlock secret is a
   slot that compromise recovery retires (EE18). (PRF coverage across browsers and
   authenticators is unverified; P2 measures it.) The identity key is never sealed to the
   passkey slot or the recovery slot.
4. The client signs the first device chain entry (a verified client only; an unverified web
   session has no device key, EE18) and the first bundle (EE19). Unless the account is an org
   admin, which holds no calendars (EE22), it makes the personal calendar's first key version
   and the default task list's, wraps them to the account key and signs their `create` records
   and wraps (with the identity key, in an unverified web session).
5. The client uploads the bundle, device chain, wraps and records, and a signed pin store
   holding only the org root (or "no root", when the org has none yet, EE22) and the personal calendar as the default calendar (EE8). The user types the recovery code back. An unverified web session
   erases the identity key now, unsealed (EE18).
6. The first admin of an org also signs the org root's genesis (EE22) from a verified client.
7. Only then does the server accept writes for the account (EE1).

### Adding a device

- **From another verified device (EE18):** both devices show a short authentication string
  over EE18's transcript, which binds both devices' X-Wing and signing keys, and a QR code where
  there is a camera. The user confirms the
  strings match on both screens. The enrolled device then seals the account key (and so the inbox
  key), the identity key and the pin store (optionally its authenticated computed
  state, Signed records) to the new device, appends a signed device-chain
  `add` and a new bundle. The account's other devices show the addition when they next sync.
  Without the comparison, a relay could insert its own device key.
- **With only the recovery code:** the new client opens the recovery slot itself (the account
  key, and so the inbox key and the pin store, but never the identity key), and the user must
  register a new passkey or device and may replace the code (at-rest Web flows). A verified client
  recovering an account with no verified device left makes a new identity key version,
  continues the device chain (EE18's reset rule), retires the revoked devices' slots, makes new
  account and inbox key versions and names both in a new bundle (EE18), then rotates at
  once as EE9(1) does; contacts see a key change (Launch trust). An unverified web
  session that recovers can read and write content and signs nothing.

### Sharing and membership (CE5)

1. **A grant or a membership change** queues pending shares: per (group, member) and per
   (calendar, group) for groups, and per (calendar, account) for direct shares. Migration 38's
   `pending_key_shares` has only the last shape, so v2's migration adds the others (EE4).
2. **The signed record comes first.** Under `admin-signed`, an admin's client approves the change
   and signs the roster or grant record (EE21), after comparing the member's safety number (EE7).
   Under `confirm`, the approving holder signs instead.
3. **A verified client that comes online and may extend the chain** (EE17: a `manager` or
   `editor` holder for a calendar, any member for a group) fetches its pending shares. For each one it
   verifies the grant and roster chains up to the record that covers the target, takes the target's keys from the latest successor of the bundle that record names (or of the pinned bundle
   for a personal share, EE19),
   applies EE9(2)'s version-based due check (a due chain rotates first; its pending shares wait)
   and the key-change block (a blocked target's share waits; a blocked existing holder
   never stops a rotation), wraps every version it holds that the target lacks. **A target lacks a version** unless it holds a wrap of it to a key it can still reach: for an account, an account key version that signed `previous-key` rows link to its current bundle's; for a group, a group key version for which some current member holds a reachable wrap (a re-added holder's restored former wraps count only then). It appends a signed `share` record to the
   key-version chain (EE17), and uploads both.
4. **The server accepts a wrap only if** the wrapper holds the key it wraps, the target has the
   grant now, the chain record extends the current head, and the signature checks against a
   device key in the wrapper's device chain. Then it deletes the pending rows of the versions wrapped and audits the share. Pending shares are kept per version, so a version no online wrapper holds stays pending until a holder of it shares it.
   The server's checks are for access; the clients' checks of the signed records are what make
   the share trustworthy.
5. **A member who has not enrolled** gets no wrap. Their share stays pending until they enroll.
6. **Removal** is described in EE6, EE9 and EE21. **Deleting a group or its last member** warns
   the admin when the calendar would lose its last holder, as at-rest E13 does.

### Org lifecycle

- **A departing member's personal calendars** are readable only by their holders. Erasure deletes
  their wraps. Shared calendars pass to another holder, who already has their own wrap.
- **Org admins get no key to members' content.** There is no org recovery key at launch (Q5).
- **`export-org`** exports skeletons, sealed parts, wraps and signed records: an archive that each
  member opens on their own device with `kycalendar open-export` (at-rest Readers, now run on the
  client). The server can't produce a readable export, and the export says so instead of looking
  complete.
- **Per-member export** (GDPR) runs on the member's client.

## Outside calendars

Every way an outside calendar reaches Krotri, in one place (owner, 5 Dec).

- **Subscriptions** (ICS or `webcal://` links: Google, Outlook, iCloud, holidays, sports,
  school) are fetched by the server (EE15, Q3), as `internal/feed` does today:
  - **Refresh:** every 15 minutes plus up to 2 minutes of jitter per subscription, with a
    conditional GET (`ETag`, `Last-Modified`) where the source supports it; a `304` changes
    nothing. The user may also refresh by hand, at most once a minute.
  - **Backoff on errors:** after one failure in a row the next check is 15 minutes later, after
    two 1 hour, and after three or more 6 hours; a success returns to the normal interval.
  - **Sealing:** each fetched version is split and sealed in memory to the newest calendar key
    version in the subscribed calendar's signed chain (EE9(5)), with provenance `feed` (EE4),
    and replaces the previous sealed copy as one write. No plaintext of a fetched version is
    stored, logged or kept after its sealed copy is written, so the stored copy at rest is
    sealed and devices decrypt it. Parts are untrusted, as every `feed` part is (EE4).
  - **Errors:** a failed fetch or parse keeps the last good sealed copy unchanged. The user sees
    the last successful refresh time, the last check time and the error (the existing
    `subscriptionView`: `refreshed_at`, `checked_at`, `error`).
  - **Disclosure:** the server reads every feed, so it sees the link and the feed's contents
    at each fetch. A private link that carries a secret token (a Google "secret address", an
    Outlook published link) is visible to the server. At rest the link is sealed under a key
    derived from the server master key `KY_ENCRYPTION_KEY` (`feed.Seal`,
    `internal/feed/feed.go:127` at `dce10cd`), so that key opens every subscription link. A
    stolen database alone holds, per subscription, the sealed link, `url_host`, `etag`,
    `last_modified`, the refresh and check times, the failure count and the last `error`
    (`calendar_subscriptions`, migration 15). The link is never returned, logged or audited
    (the host only). The subscribe screen says so.
  - **Creation in hosted mode:** the client creates the subscribed calendar itself through the
    sync API, like any calendar: an owner-signed record #1 `create` (EE17) and a sealed name
    and description (EE3). It then calls the hosted `POST /api/subscriptions` with only that
    calendar ID and the URL. The server refuses a body carrying a name, description or other
    calendar field, and a calendar the caller doesn't own personally. These subscription
    routes are on the hosted allowlist in that shape (EE1).
  - **Read-only covers content only:** no client writes objects into a subscribed calendar;
    only the feed refresh does. Its owner keeps the owner's authority: they share it (EE21)
    and rotate it (EE9) like any calendar they own, and the next refresh seals to the new
    version.
- **Invitations from outside people:** inbound iMIP through KyPost, sealed at KyPost's edge and
  shown as untrusted (EE10, EE23).
- **Invitations to outside people:** plain iMIP through KyPost with the sender notice (EE10, Q2).
- **Two-way sync with a Google or Microsoft account** is **out of scope for launch**.

## Migration from server-sealed data

> **Superseded by Owner Decision Option 2 (7 Dec 2026):** Unreleased `KCP1` server-side at-rest
> encryption was never enabled on any install and was deleted completely in Cleanup-1. Both hosted
> and self-hosted `KyCalendar` move to strictly E2EE format v2 (`KCP2`), with `v0.6.x` frozen as
> the legacy CalDAV line. This v1→v2 server-sealed migration is **dropped** and will not be built
> in P8; the historical section below is retained only as a design record.

Hosted needs no migration (EE1): no hosted install has stored data, and hosted starts E2EE. This
section covers single-tenant installs that turned on the at-rest mode and later choose E2EE.

1. **The user's client opens the existing account key itself,** from the recovery slot or the
   passphrase slot (formats in `docs/CONTENT-ENCRYPTION-FORMAT.md`). The server doesn't unwrap
   anything.
2. **The verified client makes new device, identity and inbox keys, a fresh recovery code
   and a fresh recovery-slot key pair, all entirely on that client.** The user saves and types
   back the new code before the batch commits. No legacy unlock slot is retained: at-rest
   setup made its private key on the server (`internal/store/content.go:949,972–993` on
   `origin/main`), so an operator could have kept it. Signing that old descriptor would not
   end its access. Passkeys are registered again with fresh client-generated slot key pairs;
   neither an old recovery code nor any server-generated slot gets a wrap of the new account
   key. The client signs the account's first bundle B (EE19), which names a new account key
   version; **no bundle ever names the existing, server-known account key**, so no contact can
   be served one that does and wrap or seal to it. In that batch it signs only fresh slot
   descriptors and wraps B's key to its new verified device, the new recovery slot and any new
   signed passkey slots (EE2). Recovery secrets and private slot keys never reach the server in
   plaintext. The legacy key is named only by step 4's `previous-key` row (Signed records).
3. **For each calendar only this account holds, it makes a new calendar key version, signs
   its v2 `create` record and self-wrap to B's account key, and re-seals every object** under
   it as one v2 base. The personal calendar's owner signs that record (EE8, EE17); the default
   task list follows the same rule. It works in batches, with a `parts_version` CAS on each
   object, and resumes where it stopped. Sole ownership is confirmed from the full initial
   holder review below, not inferred silently from unsigned server tables.
4. **The server then deletes** the account's app-password, MCP, session, server-side passphrase,
   password and transition slots, and every legacy recovery, passkey or device slot whose
   private key the server generated or opened (none received B's key in step 2), and the wraps of
   the versions that a server-opened slot could
   reach, **except the account's wraps of shared calendars that step 5 skips**. The old account
   key stays as a signed `account_previous_keys` row sealed to the new version (EE4(2)), whose
   `previous-key` record, signed by the migrating verified device, names the legacy key's
   version and public key, so the migrated holder's client opens those wraps itself and checks
   the key it opens against that signed public key.
5. **A shared calendar is skipped until every holder has enrolled E2EE.** No holder's migration
   converts it before then; it stays in at-rest mode for everyone, and the admin page shows it.
   The migrated holder's client reads and writes it in the v1 format, with the calendar key it
   opens through the old account key, while the holders who haven't migrated keep using it
   through the server as before.
   **Before any initial grant, roster, holder-set `create` or v2 wrap is signed**, the verified
   converting client shows the full proposed initial holder set, grants with roles and every
   group's roster, with each account's safety number and verification status. This applies to
   step 3 too. The personal owner, or the converting holder and the admin where `admin-signed`
   requires one, explicitly approves the exact displayed state; an unsigned legacy row is only
   a proposal. An unapproved entry gets no signed addition and no v2 wrap. A changed proposal
   needs new approval, and a removed puppet doesn't remain in the conversion's wait-for-all
   holder set. Safety-number comparison stays optional except where EE7 requires it.
   Once every approved holder has enrolled and the calendar's first grant records (and its
   groups' roster records) are signed under the org's policy (EE21: a personal calendar's grant records
   by its owner under every policy; otherwise, under `confirm`, by a converting manager, or an
   editor on a calendar with no manager, a rule only a single-tenant build accepts, never a
   hosted one; and each group's first roster `add` by an admin under the pinned root, or by this
   calendar's grantor in one batch with its grant to the group, never by the member it adds,
   EE21), the calendar's owner converts it, or, for a calendar with no personal owner, a
   `manager` or `editor` holder, never a reader. A suite group's calendar, whose members only ever hold `editor`, is converted by one
   of them. A converting `manager` or `editor` signing a non-personal calendar's first grant is
   the single-tenant bootstrap exception, bounded by the explicit state approval above. The
   server's former access does **not** justify trusting its grant table: signing an inserted
   puppet would give the server lasting access to future E2EE content, not just legacy data.
   A hosted build has no migration and refuses such a grant (EE21).
   Its client writes the `create` record whose holder set those records cover (EE17; the
   owner's own, for a personal calendar, EE8), re-seals every object as step 3 does, and
   deletes the v1 wraps step 4 spared.

**Limits, stated plainly:**
- The server could read this content while it ran in at-rest mode. Re-sealing protects copies made
  after the migration, not ones made before it.
- Backups taken before the migration still open with the old keys and the deployment key. Expire
  them (the suite's backup decision already expires transition-window backups).
- A shared calendar skipped at step 5 stays readable by the server until its last holder
  migrates.
- Native apps on that account move to the bridge at step 4, because their app passwords stop
  working.

## Threat model

- **Stolen database, WAL, replica, physical backup, capsule or `export-org` archive.** It gets
  the readable set (EE3), sizes, wraps, signed records and ciphertext. To read content, the thief
  must break a device key, a passkey PRF output or the recovery code. Hosted mode has no
  passphrase slot; a single-tenant install in at-rest mode keeps at-rest E8's browser-stretched
  passphrase, its weak point. The deployment key (`KY_ENCRYPTION_KEY`) opens no content in
  hosted mode; it does open subscription links, which the server needs to fetch feeds
  (Outside calendars). Booking visitor names and notes are among what it can't read (EE14).
- **Krotri operator or staff:** the same as a stolen database, for KyCalendar, under
  `admin-signed` or `confirm` (EE7), except at a first contact (below). Staff tooling that shows content isn't possible, and support works from metadata.
  KyPost is a separate boundary: it sends external invitations and receives inbound mail in
  plaintext as any mail system does (EE10).
- **Compromised running server.** It sees metadata and server-originated content as it arrives
  (EE15). It sees external invitations only if it also compromises KyPost's sending edge, whose
  key it can't substitute (EE10). It can:
  - **substitute keys at first contact.** Until a safety number is compared (or an admin approves
    the member under `admin-signed`), a client pins whatever identity key the server first
    serves for an account. This is the owner's accepted first-contact limit (Launch trust). After
    the first pin, a different identity key is blocked until the user confirms it;
  - **show different devices different views** of bundles, device chains, rosters and chains (a
    split view). This is the owner's accepted split-view limit until the KT log ships. A fork
    that one client sees halts that calendar (EE17);
  - **serve modified web code** to an unverified web session, which can take the account key and
    content that session unlocks, the private key of the slot it opened, and the identity key if
    the account enrolled there (EE18). What it copies stays usable until the account runs
    compromise recovery (EE18), which retires the slots and replaces the account key. It can't sign with a device key,
    because unverified sessions hold none, and the bridge, the native apps and Krotri
    Verify-pinned sessions aren't exposed to this. Such a session also takes its KyPost sending
    key from the web bundle the server serves, so its external invitations can go to a key the
    server chose (EE10 pins it only in builds and the Krotri Verify bundle);
  - **serve a modified booking page** that sends a visitor's name and note in the clear; booking
    pages claim protection from data theft only (EE14);
  - **forge a roster or grant row**, which gets it nothing (EE21);
  - **commit a record by a revoked device or removed admin** after its cutoff, which can only
    narrow on any client, whoever built on it: grants and rosters keep only removals, which
    delete no wrap; bundle, org root, device and slot records are refused; pin high-water marks
    need served and verified heads, and key-change blocks merge. Readers fold deltas onto
    their own parent state, so omission cannot clear a block or launder a void choice.
    A key version it makes stays readable, but every part under it is untrusted and the
    version stays due until replaced (Chain core item 4);
  - **serve a revoker a truncated or stale chain**, so the cutoff names an older head: the ended
    authority's honest additions after that head are void and must be made again. This costs
    availability, not confidentiality, and no content, because a key version is never
    destroyed (Chain core item 4; the same class as the owner-accepted re-anchor pause);
  - **fork an authorization chain**, which pauses it and what relies on it until a person
    re-anchors it: availability, not confidentiality. Qualified removals apply and delete no
    wrap (Chain core items 3–4; owner-accepted, 3 Dec);
  - **inject unsigned scheduling messages**, which are shown as untrusted and never change
    what a signed message set (EE8);
  - **replay, roll back, withhold, delay or reorder scheduling messages** (owner-accepted, 5
    Dec): put a cancelled or deleted appointment back on a calendar, or an event back to an
    older signed version (Residual risks). It can't forge one: only the signature of the
    organizer the copy's base names moves an invitation, and only the attendee's moves their
    reply (EE8);
  - **inject content** sealed to a public key. Clients show it as not written by a holder (EE4),
    and an invitation without a valid sender signature as untrusted (EE8). Clients parse every
    opened base under the same limits the server applies to uploads, so malformed content from
    anyone, a holder included, is refused, not merged;
  - **change readable properties** in a skeleton. A client flags times that differ from its own
    base and a `PARTSTAT` that no signed reply explains. An organizer or attendee address that
    the base lacks is flagged and gets no scheduling content without the user's explicit
    approval (EE4(6)), so an added attendee can't pull content from a later edit. The other scheduling parameters
    (`ROLE`, `RSVP`, `CUTYPE`, `SCHEDULE-AGENT`, `SCHEDULE-STATUS`) aren't in the base (EE4(6)),
    so a change to them is flagged only by a device that saw the earlier skeleton (Residual
    risks);
  - **roll back or withhold objects.** Clients keep a per-calendar high-water mark of the sync
    sequence and refuse to go back, so a rollback is detected only within what a device has seen;
  - **keep advertising an old key version**, which clients and checking producers refuse once
    they have seen a newer one (EE17).
  It can't, for an account a client has already pinned, swap that account's keys without the
  key-change block (EE19, Launch trust); hand a holder a seed it knows (signed wraps, EE2); add a
  holder no authorised member signed for, including a listed member that signs its own first
  roster entry, or a puppet or a former manager that bootstraps or refills a group (EE17,
  EE21); grant itself admin authority, remove
  an org's admins or weaken its share policy (EE7, EE22); or keep a calendar from rotating by
  withholding `rotate_required` (EE9(2)).
- **A malicious member** reads what they could read while a member. After removal, they read
  nothing written under a later version (EE9). A reader can't extend a key-version chain (EE17).
- **A lost or stolen device:** revoking it revokes that device's signing key from the revocation
  point, rotates the account and inbox keys and every calendar and group the account holds
  (EE9). It keeps what it already had. Once a client has learned of the revocation and the
  first clean rotation of a chain has completed, nothing newly written there opens with its
  keys; until then a version it made after its cutoff stays readable (Chain core item 4). Until revocation, the device's own OS protections apply.
- **A compromised identity key** (taken from a device that wasn't wiped, or from a web session
  the account enrolled in) can sign bundles as the user. The account's own devices see a bundle
  or device entry they didn't make at their next sync, unless the server hides it (split view);
  rotating the identity key ends it, and contacts see that rotation as a key change.

## Residual risks

- **First contact (owner-accepted, 3 Dec):** a server malicious at first contact can substitute
  keys until a safety number is compared.
- **Split views (owner-accepted, 3 Dec):** undetectable until two devices compare or the KT log
  ships; detected when one client sees both branches.
- **Scheduling replay (owner-accepted, 5 Dec 2026).** In the owner's words: "Replay Accepted as
  a risk. It is a calendar appointment. It is annoying but not a loss of data if a server can
  put a meeting back on someone's calendar. Having a deleted appointment added back to a
  person's calendar is not a high." So a malicious server can:
  - replay old signed invitations or replies;
  - bring back a cancelled or deleted appointment;
  - roll an event back to an older signed version;
  - withhold, delay, reorder or suppress scheduling messages.

  It still can't read content or keys, make a message appear signed by an account that didn't
  sign it, or move an invitation without the organizer's signature or a reply without the
  attendee's (EE8). A finding in this class is accepted, not fixed.
- **Readable metadata:** the whole readable set listed in EE3: times, recurrence, status,
  transparency, class, priority, task completion and percent, the estimate, source, organizer
  sequence, out-of-office, booking type and room markers, and organizer and attendee addresses
  with their scheduling parameters; plus sizes, object counts, UIDs native apps choose and suite
  group calendar names. This is the price of keeping availability and scheduling on the server.
- **Scheduling parameters other than `PARTSTAT`** (`ROLE`, `RSVP`, `CUTYPE`, `SCHEDULE-*`) can be
  changed by the server, and only a device that saw the earlier skeleton notices.
- **An unsigned answer from the KyPost RSVP card** after a signed reply shows as "answered from
  mail" and doesn't change the signed reply (EE8).
- **A malicious server can pause a group or calendar** (owner-accepted, 3 Dec) by forking an
  authorization chain, until a person re-anchors it, or for good with no unremoved authority
  (Chain core item 3). This is availability, not confidentiality.
- **A group, or a holderless calendar, with no pinned authority to sign its first record**
  stays unbootstrapped and shown as pending (EE21, Q15).
- **An honest record an ended authority made after a stale cutoff head counts only as far as
  it narrows** and must otherwise be made again (Chain core item 4): a member, grant or raised
  role is void; any `bundle`, `org-root`, `device` or `slot` record, addition or removal alike,
  is refused; on the pin store only evidenced narrowing changes merge. So is an
  honest record of that authority whose parent lies **strictly before** a head its cutoffs
  name on an authorization chain: it is refused rather than forking the chain. A linear
  successor of the named head follows the table. A malicious server chooses how stale by
  serving the revoker a truncated chain, withholding one (then none of the authority's
  additions there count), or serving an old pin store after a recovery with no device left;
  a removed admin can do the same to its own records. Its removals on grants and rosters
  apply but delete no wrap: a holder it removed, even the last decryptor of a version, loses
  access until an authorised record adds it again, and then gets its former wraps back
  (Chain core item 4). This costs availability,
  not confidentiality (the coordinator's 4 Dec decisions under the owner's 3 Dec "simplify"
  ruling, owner informed). A key version made after a cutoff stays readable and is due.
- **An emptied group or calendar waits for an admin** (owner-accepted availability cost, 5
  Dec): an emptied roster takes no `add` but an admin's under the pinned org root (EE21), so
  under `confirm` without one the team makes a new group. A non-personal calendar emptied by
  a revoked device's removals has no signer for a re-add but an admin, so an org without an
  admin must adopt an org root (EE22) first. A forked roster whose branch removals end every
  member has no `re-anchor` signer under `confirm`, and an admin's `add` doesn't reopen a
  forked roster, so the team replaces it with a new group. Nothing is deleted: former wraps
  return with an authorised re-add (Chain core item 4).
- **Fork age is not completely bounded** (round 10 Gemini M2): on `grant` and `roster`, where
  no cutoff names the chain, or a competing record's parent is at or after a named head,
  an ended authority can still force another re-anchor using removal-only records. Mutually ending same-chain branches also require a re-anchor. This
  is the existing malicious-server availability limit, not a promise of bounded recovery or
  permission for a void addition to take effect.
- **A holder under a key-change block** is pending in a rotation (EE9(2)) and reads nothing new
  until a holder who can seal to it shares the version, or the user confirms the change.
- **External invitations are ordinary email** once they leave KyPost (EE10).
- **Feeds are fetched and seen by the server** (EE15, Q3, Outside calendars), including a private
  link's secret token, which a stolen database opens together with `KY_ENCRYPTION_KEY`.
- **Booking pages protect from data theft only** (owner, 3 Dec, EE14).
- **Between a removal and the next holder's rotation,** server-originated writes are sealed to
  the old version (EE9). The removed party needs the ciphertext to use this, and their server
  access is already gone. The window ends at the first `manager` or `editor` holder's client
  that sees the signed removal. A producer that can't check the chain (the feed worker, rooms)
  trusts the server for the current version.
- **A key unlocked in an unverified web session is exposed until the account runs compromise
  recovery** (EE18), which retires the passkey and recovery slots and issues a new recovery code.
  A web-enrolled account's identity key is exposed to that one enrollment session until the
  account's first verified client replaces it.
- **An identity key on a lost, unwiped device** can sign bundles until the account rotates it
  (EE9).
- **Old seeds cannot authenticate creation time.** A former holder who retained a calendar
  seed can forge an AES base claiming to predate the clean rotation. Rule 2 and observed
  change-feed ordering mark known post-cutoff/superseded-version parts untrusted, but no
  holder signature or trusted timestamp proves the age of an otherwise unseen old-seed base.
  This integrity/backdating residual is not confidentiality of new clean-version content.
- **Lost secrets lose content.** There is no escrow (Q5).
- **Web sessions trust the served code** until Krotri Verify pins it, including the KyPost
  sending key in the served web bundle.
- **Plaintext on devices:** desktop calendar apps behind the bridge hold plaintext in their own
  stores, as any calendar app's do.

## What this costs

- **Hosted CalDAV, app passwords and server-side MCP go away.** Every desktop user installs the
  bridge, and every phone user installs an app or uses the web.
- **Android users use the Krotri app's own calendar,** not the stock or third-party calendar apps:
  it never syncs into the system calendar provider (owner, 5 Dec).
- **No two-way sync with Google or Microsoft accounts at launch;** outside calendars arrive as
  read-only subscriptions and invitations (Outside calendars).
- **No passphrase unlock in hosted mode:** a browser without passkey PRF unlocks with the
  recovery code or a device link from a verified device (Enrollment).
- **Losing every verified device is a key change for contacts** (EE2): the recovery code keeps
  the content, but the identity key is new, and contacts confirm it (or an admin re-approves).
  The recovering user also confirms each contact's safety number again before sharing with or
  inviting them (Launch trust).
- **No `server-roster` at launch** (EE7, Q13): every org's grants and rosters are signed by an
  admin or, under `confirm`, by a holder or member.
- **Unverified web sessions sign nothing** (EE18). An account whose only client is an unverified
  web session (an iPhone user before the iOS app, without Krotri Verify) reads and writes its
  calendars, but can't create or share a calendar, approve a member, rotate a calendar or sign
  its invitations until it adds a verified client. Others can still share with it.
- **New builds:**
  - the bridge, as a Go daemon with a tray or menu-bar shell (packaging can follow
    `kydrive-desktop`'s Go core with a Qt/QML shell);
  - an Android calendar app with its own UI and encrypted store;
  - the iPhone answer (Q7);
  - the WebAssembly build;
  - format v2 and the signed records;
  - the sync API;
  - client-side scheduling submission;
  - KyPost's sealed sending key and submission;
  - the KyMessages title choice;
  - the pin store, safety numbers and the key-change block.
- **Cross-repo dependencies:**
  - **KyPost:** a sending key per cell, pinned in client builds and rotated by release, and a
    submit endpoint that renders booking mail from a fixed template and a sealed UID, name, note
    and manage link checked against the booking, and applies a checked `guest_link`
    (EE10, EE14); deferral of inbound iTIP for unenrolled accounts (EE23); the task-flag path
    from its client (EE15).
  - **KyIdentity:** device-bound sessions for the sync API, roster change events for admin
    approval (EE7), the org's verified email domains (designed in KyIdentity-server
    `docs/superpowers/specs/2026-12-02-hosted-custom-domains-design.md`, unverified as built),
    and the cell check.
  - **ky-primitives:** `hybridsig` (exists); the key-transparency log after launch.
  - **Krotri Verify:** the extension key store holding web device keys (phase 2).
  - **KyMessages:** an explicit title field (EE15).
- **Locking:** this spec adds no lock. Server writes are compare-and-set on `parts_version`, the
  ETag and each chain's next sequence. The rotation check reads `rotate_required` under the
  per-calendar lock, in whatever order the per-org locking work (KC-1) sets.

## Phased build plan

Each phase ships behind the hosted gate: multi-tenant startup stays refused until P8 is done, and
the tenancy spec's gate list gains it. Every phase has the tests listed, and **every safety test,
including each one added in the 3 Dec revision, is shown to fail with its fix reverted** (the PR
records the revert run).

1. **P1, format v2 and signed records** (`internal/contentkey`, `internal/skeleton`):
   - what it builds: org-bound AAD; the signature format and every signed record type (EE20,
     Signed records); bundles and device chains (EE19); signed wraps, account wraps and previous
     keys; key-version, grant, roster and org-root chain verification (EE17, EE21, EE22) as pure
     functions; inbox key references; provenance; EE3's skeleton, allowlist and alarm merge; the
     base container, trust map and parameter sidecars (EE4); the envelope AAD and reply signature
     (EE8); v2's migration; and vectors.
   - Tests:
     - every v1 vector still opens;
     - a v2 part moved across orgs, calendars or objects fails to open;
     - signature vectors for every record type: flipping any field, either signature half, the
       label or the signer reference is refused, and an unknown algorithm tag is refused;
     - **record format vectors** (council round 2 item 1): a `bundle` that changes the identity
       key with both signatures verifies, and dropping or reordering one changes its hash or is
       refused; the signer reference is nested; a `kypost-key` with a `kypost-release` signer and
       a cell body verifies, and one with an account signer is refused; a group-target `wrap`
       names the group chain head; a re-signed retry of a chain record is a different record,
       and the client's retry resends the original bytes;
     - **a wrap or seal to an account or inbox key outside the target's signed bundle is
       refused**, as is one to a bundle signed by an identity key other than the pinned one;
     - an unsigned or wrongly signed `account_previous_keys` row, or one whose opened key
       differs from its signed older public key, is refused, as is an unsigned
       or wrongly signed `key_slots.account_wrap` on a device slot or on any slot whose
       descriptor is signed; an unsigned passkey or recovery `account_wrap` from an unverified
       web session opens only an account key that matches the signed bundle;
     - a wrap with a bad or missing signature, or one signed by a key that is not in the
       wrapper's device chain, is refused; **a wrap whose hash a verified chain record binds
       opens on a new device that first receives it after the wrapper's revocation**;
     - **web enrollment and resets:** record #1 and the self-wraps of a web-enrolled personal
       calendar, signed by the enrollment identity key, verify; after the first verified client's
       identity reset, a later joiner still verifies that record #1, and a device `add` by the
       old identity key after the reset is refused;
     - a chain with a gap (a parent never served; a jump in sequence is not a gap), a holder no authorised member signed for, a record #1 signed by an
       unauthorised member, or a version older than the high-water mark is refused; **a fork
       (two records on one head) halts writes**;
     - **fork resolution:** a `resolve` whose parents are every fork head resumes writes with a
       new version wrapped only to the covered holders; an `editor` resolves a suite group's
       calendar; one missing a head, a calendar `resolve` by a reader, and a group `resolve` by
       a non-member are refused;
     - **group attestation:** a group chain record whose signer isn't in the group's roster up
       to the named head is refused by a calendar editor wrapping to the group; a `chain`
       record with a non-empty roster head on a calendar chain, or grant head on a group chain,
       is refused;
     - **a server-made roster fork pauses wraps** (round 6): with a roster forked into
       `remove(Mallory)` and `add(Dave)`, a holder's client makes no wrap, `share`, `rotate` or
       roster record until a `re-anchor`, treats Mallory as removed and Dave as not added, and
       alerts; the same holds for a grant chain;
     - **a `share` or `rotate` record signed by a reader is refused, and a `rotate` whose holder
       set differs from the latest signed grants and rosters is refused**;
     - **the revocation cutoff:** a revoked device's record in its own device chain after the
       `revoke` is refused, its records at or before the cutoff verify, and an envelope first
       received after the client learned of the revocation is refused; **a chain the revoker
       lost access to is named `no` at its pin store's head**; **an append whose pin-store
       update doesn't commit doesn't commit** (round 6 Opus M4);
     - **void additions after a cutoff** (round 8): with Alice's `revoke` of D1 naming roster G
       at r4, D1's `r5 = add(Puppet)`, parent r4, is an accepted link with a void addition and
       leaves Puppet out of G's state for a joiner and an early
       holder when nothing is built on r5, when Bob's `r6 = add(Dave)` is built on it (Dave is
       added), and in a split view where the server withheld the `revoke` from Bob until after
       r6 (Opus N1 vector A); a roster record Puppet signs is refused, and Bob's group `rotate` made
       in that split view, listing Puppet, stays readable and makes the group due; D1's `remove(Carol)` after
       the cutoff still removes Carol and deletes none of her wraps, and its
       `grant` raising a role leaves the role as it was;
       the same holds for a removed admin's roster `add` and for a member-signed `add` after a
       `policy` change to `admin-signed`;
     - **multiple cutoffs never widen** (round 8): with A2's `remove-admin(A1)` naming roster G
       at #5, A1's self-signed sibling `remove-admin(A1)` naming G at #99 leaves A1's
       `#99 = add(Puppet)` void, before and after the `org-root` `re-anchor` (Opus N1 vector B,
       Gemini H2); a candidate that lost its compare-and-set and is served beside its re-signed
       cutoff keeps only what lies at or before both heads; a chain no cutoff of the authority
       names keeps none of its additions;
     - **re-anchor-dropped authorities** (round 8, Gemini H3): after a `device` `re-anchor`
       drops D1's `add(D3)`, or an `org-root` `re-anchor` drops `add-admin(Puppet)`, a roster or
       grant `add` by D3 or Puppet is void, and a version D3 makes on a calendar chain stays
       readable and makes the chain due; an `org-root` `re-anchor` that removes an admin
       re-approved with a new bundle on one branch carries cutoffs for it, and one without them
       is refused;
     - **a version past a stale cutoff stays readable and is due** (round 8, Opus N2, Daybreak
       H1, Gemini H1): with D1's `rotate` to K5 on C, content under v5 and no later chain record,
       a revoker whose copy of C is behind and names K4 `yes`, and a lost candidate naming K4
       served beside the re-signed cutoff naming K5, each leave K5 and its content readable for
       a joiner and an early holder; every client finds C due and writes nothing new under v5,
       another holder's `rotate` appends after K5, not beside it, and lists only covered holders
       (Gemini M2);
     - **a device-less recovery against a truncated chain** (round 8): the recovering client,
       served C cut back to K4, names K4 `yes`, and names a chain the server withholds `no` at
       the restored pin store's older head; D1's K5 and its content stay readable for every
       holder and joiner, C is due, and D1's roster `add` after the named head is void;
     - **an ended authority only narrows** (round 9, Opus H1, Gemini H2): with admin A1's
       device D1 revoked by a `revoke` naming `org-root` at #7, D1's linear #8–#10
       `remove-admin` of every admin, including the last, are refused, and the org stays
       `admin-signed` with no `confirm` notice; D1's `domains` record dropping `acme.com` is
       refused, and a colleague at `acme.com` stays internal (EE23); D1's `slot remove` of the
       recovery slot is refused, and the next account key version is still wrapped to it;
     - **pin deltas** (rounds 9–11): with pins named at P4, D1's P5 may add
       a key-change block or a served, verified high-water head, but its verification mark and
       default-calendar and event-calendar deltas are ignored. D2's empty P6 inherits the computed state, not P5's
       proposed values; D2's deliberate, currently authorised P6 `set` counts, even for the
       same value. No ordinary delta contains a snapshot or origin hash; a checkpoint follows
       Signed records' separate authenticated-state rules;
     - **rollback and omission deltas** (round 11 Opus N2/N5, Gemini H3): P2 pins X=K1, P4
       changes X=K2 and blocks its unconfirmed key change, and ended D1's P5 attempts to set
       X=K1 again, reusing P2's old value. It is P5's own delta, so the reader ignores that
       widening change against computed P4; an extra origin-hash field is refused outright;
       an empty P5 leaves K2 and the block untouched, as does D2's empty P6. D1's explicit
       clears of a pin or block are ignored, including after
       a merge. A currently authorised client's explicit confirmation and new delta can
       reassert a choice; omitting it cannot;
     - **unserved high-water mark** (round 10 Opus N1, Gemini H3): a post-cutoff P5 names a
       chain or bundle head never served, at sequence 2^62; it is ignored, not used to refuse
       the real head or choose an append sequence. A served head with an inflated sequence
       or unrelated ancestry is ignored too; a correctly served and verified head counts;
     - **removals keep custody** (round 14 Neon H1, Opus N2; replaces the round 10 and 11
       last-decryptor and aggregate-guard vectors): with G the only holder of C, ended D1's
       post-cutoff sibling removals of Alice and Bob, G's last decryptors, both apply in
       every traversal order and for a later joiner: G's roster is empty, the server serves
       Alice and Bob neither G nor C, and every wrap of every G and C version is still stored
       and bound by its chain record. An admin's new `add(Alice)` makes Alice a member again;
       the server serves her former wraps, and every G and C version opens for her. Repeat for
       grants, a calendar wrapped to several group versions, and a `re-anchor` dropping both:
       no record and no client deletes a wrap, and the roster each client computes doesn't
       depend on any key-version head. A last grant's former wrap stays usable for EE6's
       handover;
     - **own-chain endings are order-free** (round 10 Gemini H1): with r2 authorising D1 and
       D2, r3 signed by D2 (parent r2), r4 signed by D2 (parent r3) revoking D1, and r3b signed
       by D1 (parent r2) revoking D2, both traversal orders detect one fork, never r4 alone or
       r3b alone. The identity-key `re-anchor` names r4 and r3b and removes both devices.
       With A1, A2 and A3 authorised at one parent, three sibling records, signed respectively
       by A1, A2 and A3, revoking respectively A2, A3 and A1, form a fork in all six traversal
       orders; its identity-key `re-anchor` removes all three and EE18 recovery runs. A record
       by any ended signer descending from its ending record is always refused;
     - **branch authority and policy** (rounds 10–11): an admin-signed roster/grant branch
       uses EE21's org-root authority, not local roster/grant membership. A record authorised
       by a valid branch addition contributes its removal, never the addition itself; one
       relying on a void addition contributes nothing. Beside a `policy(confirm)` branch with
       stale cutoffs, a retained `admin-signed` branch
       leaves the former policy's cutoffs ineffective; a qualifying `domains` branch still
       contributes added domains to the fail-closed union, never deletions;
     - **branch-added revoker** (round 11 Gemini H1, audited): r0 has admins A1 and A2;
       r1 adds A3, r2 signed by A3 removes A1. The server releases A2's lost-CAS sibling r1b
       on r0. D=r0; r2 qualifies at its branch parent r1, so the re-anchor keeps A1 removed
       and r2's cutoffs effective, adds no A3, and is signed by unremoved A2 at D. Replay in
       every traversal order. Variant: on a `confirm` calendar Bob's grant authority ends at
       gr1's revoke (or lowering to reader), and Bob releases a non-mutual stale sibling on
       gr0. It is refused by the own-chain rule, not a fork restoring Bob;
     - **condensed ending graph** (round 12 Gemini M1): E1 by A1 ends A2, E2 by A2 ends A3,
       and E3 by A3 ends A1; E4 is signed by A1 after its own ending E3 and tries to end A4.
       The E1/E2/E3 component stays a fork, E4 is refused before its effect is considered,
       and **A4 stays authorised**. Repeat with an incoming singleton that refuses an
       ancestor needed by a component: remove dependent nodes, then classify the remainder.
       Every traversal permutation yields the same removals, refusals and re-anchor state;
     - **multi-parent refused head** (round 10 Opus L3): a key-version head naming a refused
       two-parent `re-anchor` requires its successor's named head to descend from the first
       accepted ancestor on each parent path; choosing only one path is refused;
     - **old-parent records** (round 9 Opus M1): with D1 revoked at device #7 (parent #6),
       D1's device record on #3 and its roster record whose parent lies before the roster head
       its cutoff names are refused, not forks: nothing pauses, no `re-anchor` or EE18
       recovery is needed, and an honest concurrent record of D1's on #3 must be made again;
       D1's `revoke` of the revoker on #6 is still a fork (mutual revokes);
     - **unapproved `re-root`** (round 9 Gemini H1): with Mallory's `#2b = re-root(Mallory,
       empty cutoffs)` beside Admin1's #2a, on a client whose member hasn't approved #2b,
       `org-root` isn't forked, Admin1 and Admin2 stay admins and their roster and grant records
       still count; a `re-anchor` over a real fork never counts a `re-root` or `genesis`; and a
       member-approved `re-root` naming every fork head still ends the fork (EE22);
     - **domains through a fork** (round 9 Opus H1, Gemini H2): with `#2a = domains` dropping
       `acme.com` beside an admin's #2b, `acme.com` stays listed while forked, the `re-anchor`
       that omits it is refused, and one that keeps it verifies;
     - **rule 2 against the forward rule** (round 9 Gemini H3): with D1's cutoff naming r3,
       Bob's r4, D1's `r5 = add(Puppet)` (an accepted link whose addition is void), and Puppet's
       refused r6, Puppet's group `rotate` g5 naming r6 stays readable and makes the group due;
       Bob's `g6` (parent g5, roster head r5) verifies and rotates;
       a g5 with a bad signature, a wrong parent hash, a wrap hash its record doesn't bind, or a
       roster head never served is refused;
     - **cutoff scope and encoding:** a device `revoke` names no contact's chain; a forked chain
       is named once per head; an empty list is `bind("0")`; a `current` other than `yes` or
       `no` is refused; a self-signed `remove-admin` verifies, and the removed admin's next
       `org-root` record is refused; **two device `revoke`s on one head that revoke each other
       are a fork, not cutoffs of each other, and in another chain named `yes`, the ended
       signer's roster `add` whose parent is an ancestor of the named head (a sibling branch) is
       refused, not a fork, built on or not, while its records at or before the head still
       verify** (round 6 Opus M1, Gemini M2; refused since round 9 Opus M1);
     - **the Chain core** (council round 3):
       - a calendar's key chain and grant chain have different chain IDs, and a cutoff naming
         one doesn't match the other;
       - a successor that skips only refused records is accepted, and one that skips an
         accepted record is a fork;
       - a cutoff record whose named head is no longer current is refused by the server, and the
         re-signed one commits;
       - two forked `pins` heads merge with no halt, keeping every block; heads with different default calendar IDs merge to none
         (round 7 Opus L3);
       - **re-anchors** (round 6): one missing a head is a new fork; one missing a branch's
         removal, or keeping a branch's addition, is refused; one by a party removed on any branch is refused (under
         `confirm`, with Y's `remove(P)` beside P's `add(P2)`, P's is refused and Y's states the
         ancestor's members without P or P2, Opus N1); **mutual device revokes** pause until the
         identity key's `re-anchor` removes both devices, one keeping either is refused
         (Daybreak H1), and the account then recovers as EE18 says; an empty state returns the
         chain to its bootstrap rule (Gemini M1); a later cutoff that voids a branch record's
         additions doesn't change the state at a `re-anchor` for a joiner or an early holder; a forked
         org-root chain takes the stricter policy, pauses shares when a branch removes the last
         admin, and resumes at an unremoved admin's `re-anchor` or, with none, a
         member-approved `re-root` naming every head;
       - **re-anchors** (round 7): **D is the nearest common dominator:** two `re-anchor`s on
         one fork of #2a (`remove(B)`) and #2b (`remove(C)`) are themselves re-anchored at #1
         without B or C; for overlapping partial `re-anchor`s R1 (#2a, #2b) and R2 (#2a, #2c),
         with Mallory's `add(Puppet)` at #2a, Carol's `add(Frank)` at #2b and Bob's
         `remove(Mallory)` at #2c, the `re-anchor` of R1 and R2 states #1's members without
         Mallory, Puppet or Frank, and one signed by Mallory or Puppet is refused (Gemini H2);
         **a changed entry is a removal:** an admin's re-approval of M with a new bundle on one
         branch leaves M out of the state, never back on the old bundle (Opus N2); **roles
         fold:** a `manager` lowered to `reader` on one branch, beside an unrelated grant on the
         other, re-anchors as `reader` with D's roster head (a canonical vector, Daybreak M3,
         Gemini M3), and a branch `grant` that lowers a group's role and names a new roster head
         removes the grant (round 8 Opus M1, Gemini M3); **side effects:** a `device` `re-anchor` over D1's `revoke` beside D1's
         `add(D3)` commits with a successor bundle naming its head, rotates the account key as
         EE9(1) does with D1 and D3 removed, and offers the identity rotation (Daybreak M1);
         **branch inputs:** a branch record with a bad signature, or one its signer couldn't
         make under this chain's rules at its computed branch parent, contributes nothing.
         A qualified `remove-admin` keeps its cutoffs; an externally post-cutoff `org-root`
         record is refused with all its effects (round 11 Gemini M2 replaces the stale vector);
       - **re-anchor inputs** (round 8, revised in round 9): a branch record by an ended
         authority after its cutoff contributes its removals on `grant` and `roster` and nothing
         on `org-root`, `device` or `slot`; a branch `re-root` or `genesis` contributes nothing,
         approved or not, so every client computes the same state (Opus M2, Gemini H1); and with
         D1, which signed branch record #2a on `org-root`, revoked by a `revoke` naming #1, a
         joiner that hadn't synced that `revoke` syncs D1's device chain before judging #2a, so
         it and an early holder both refuse #2a and compute the same state (Gemini M1);
       - **reset atomicity:** an identity-changing `bundle` and its device and slot records
         commit as one compare-and-set; its cutoffs name the pre-reset heads, and the
         post-reset device and slot records verify under the new identity key;
       - a `bundle` fork under the pinned identity key version is resolved silently by the next
         bundle, and one under another identity key is a key change;
       - an unsigned `account-wrap`, `envelope` or `reply` record has an empty
         signature list and a stable hash, and any other record type with an empty list is
         refused;
     - **removed pending signer** (round 12 Gemini H1, round 10 H2a): c2 names gr2 and lists
       Alice with a wrap and Bob pending; gr3 revokes Bob and names calendar c2 `yes`. Bob's
       c3 (parent c2) names gr2 and rotates to a seed Bob knows. c3 is outside the kept part
       on the calendar chain and follows Rule 2, not ordinary EE17 trust: every base under
       it is untrusted despite a forged holder map. Alice rotates to a clean seed before
       writing without `rotate_required`. Repeat after a roster removal, reader downgrade,
       changed tuple and re-anchor, and with Bob absent from the holder set;
     - **due versions and untrusted parts** (round 11 Opus N1, Daybreak H1, Gemini H2): after
       due c3, Alice must rotate before making a pending `share` c4. If the server
       serves c4 anyway, c3's version stays due and no client writes under it; repeat on a
       group chain and after a handover followed by a share. Removed pending Bob's forged
       base under c3 claims every trust-map item is `holder`; it is nevertheless untrusted,
       and stays so after folding on Alice's clean version and reading on a second device.
       Only Alice's explicit holder acceptance promotes those items;
     - **ordinary team turnover** (round 12 Opus N1): Bob rotates C to v3 while in G;
       months of content use v3. Bob's roster removal names G and C's key-version heads
       `yes` plus C's grant head. The pre-cutoff records and parts retain their trust. After
       a clean rotation, Dave joins and a history share wraps v3 as well as the newest
       version; Dave still reads v3 when its earlier holders leave. Repeat for grant revoke,
       role lowering, changed roster entry and re-anchor. With a stale/missing cutoff, v3
       follows Rule 2: history still wraps/opens it, parts stay untrusted, and no rotation
       names v3 as its new version;
     - **no removal resurrects or strands** (round 14 Neon H1, Opus N2; replaces the round 12
       custody-anchor and round 13 protected-version vectors). Each lifecycle is replayed by
       an early reader, a later joiner and a new device, in every order they learn the
       records, and all compute the same roster, grants and holders:
       - **Neon 1:** remove-admin(A1) commits at r1. Ended A1's linear r2 = remove(Alice)
         applies. Carol then rotates G to gv2 and C to cv2 (naming grant head gr1); neither
         lists Alice. No reader re-admits Alice when it learns gv2 or cv2, and no later
         rotation or share wraps a G or C version to her; her gv1 and cv1 wraps stay as
         former custody;
       - **Neon 2:** a roster `re-anchor` over a fork verifies whatever key versions of C, G or
         an unrelated G2 are made after it (a pending holder's share, a G2 rotation): it
         carries no key-version heads, so nothing makes it stale;
       - **Neon 3:** a grant `revoke(Alice)` gr2 applies. C later moves from G2 to G3 (grant
         before revoke) and G2's roster empties. gr2 stays applied, G3's first editor rotates C
         without Alice, and Alice's wraps stay as former custody, never served to her;
       - **Opus N2(a):** after r2, Bob rotates G to gv3 and shares it to a new member Dave.
         Dave, joining later, computes Alice removed exactly as the early readers did, so
         Dave's and Bob's clients agree on G's holders and neither finds the other's version
         due or rotates against it.
       In all four, every version made before or after the removal still opens for some
       holder or a former-custody wrap, and none opens for the removed holder through any
       wrap made after the removal;
     - **tuple-scoped endings** (round 13 Opus M1, Gemini M2): an admin re-approves member
       Bob with a new bundle (a changed entry ending his old tuple, cutoffs naming G's
       heads). Bob's later rotation of G under the new tuple is not post-cutoff, Rule 2 or
       due, and G stays writable. A former group's member signs the next `grant` and a
       `confirm` `handover` after the last grant `revoke`'s cutoff; both verify, because the
       `revoke` creates that handover authority. A later roster-ending cutoff or a new current
       holder ends it, and a handover signed after either is refused;
     - **roster cutoff scope** (round 13 Gemini M3.1/M3.3, round 14 Opus N3): a roster
       removal names only calendars where G currently holds manager/editor or live handover
       authority, not a calendar whose grant G lost long ago and whose handover authority has
       ended. Bob, in G, rotates C to v5 through G's `manager` grant; gr4 then lowers G to
       `reader`, naming C's heads; later Bob's roster removal doesn't name C. Bob's v5 and
       its parts stay in the kept part gr4's cutoff bounds: they keep their trust, v5 is not
       Rule 2, and a joiner and an early holder agree;
     - **same-identity bundle fork** (round 13 Daybreak H2, Gemini M1.2, round 14 Neon M1):
       two bundle heads B5a and B5b under Carol's pinned identity join as one candidate
       holding both heads; the `contact` entry and checkpoint carry both, and sealing stays
       blocked after a safety-number confirmation. Carol's verified successor bundle naming
       B5a and B5b collapses them and clears the block by itself, with no new choice.
       Differing identity keys still clear by an explicit confirmation of every candidate.
       A confirmed contact whose bundle extends linearly (B6 on B5, a new inbox key) keeps
       the same candidate-set root and its choice, and is never re-blocked;
     - **pin and namespace joins** (round 13 Gemini M1, Opus L1, round 14 Neon M1/L2): two
       parents with root and no-root `org-root-pin` candidates join to both and block
       authority until a singleton `org-root-choice` set over that exact root; two different
       choices over it join to a two-entry set, a conflict that keeps the block active, and
       one over an older root isn't counted, in every merge order and grouping
       (associativity). An authorised `clear` of one entry leaves a singleton that applies.
       Contact choices behave the same. **Clear to empty** (round 15 Opus N4): branch A
       clears the only `contact-choice` by its tag and branch B never sees the clear; their
       join keeps the tag removed, so the contact stays blocked in every order and grouping,
       until a new choice adds a new tag. Evidence references and authority heads
       join by sorted union;
     - **evidence size** (round 13 Gemini M4, Opus L2): `head` evidence for a chain of 5,000
       records holds the head record only and verifies from the synced chain store; a
       missing ancestor leaves it unproven;
     - **positional shares** (round 12 Opus N2, Gemini M2): a share valid at c4 remains an
       accepted link for a joiner after a later removal makes its version due. A share the
       server serves while due is also an accepted link under item 4, but clears no due-ness
       and licenses no write; a conforming client makes no such share;
     - **conflicting pins** (round 12 Daybreak H1, Opus N5, Gemini M3): A pins substituted
       X=K1 and B pins verified X=K2 on incomparable pin branches. Their join retains both
       exact candidates and the K2-only verification mark, blocks X, and has no sealing
       key. Reverse order, duplicate merge, restart, checkpoint and SAS transfer give the
       same block; only a new explicit confirmation observing both candidates can choose;
     - **unequal fork high-water marks** (same findings): verified H7 and unrelated H99
       survive join as two heads, both traversal orders, restart, checkpoint and transfer.
       A proved descendant H100 removes only its ancestor H99, never H7. Missing ancestry
       keeps both; neither a larger sequence nor a verification mark removes a fork head;
     - **normative namespace vectors** (round 12 Daybreak M2): one canonical set/clear and
       wrong-arity, duplicate-key, non-canonical-empty and mismatched-evidence rejection per
       row: event-calendar (owned calendar), contact (K2 bundle),
       contact-choice (observed candidate root), hwm (H7 ancestry), verified (K2/version),
       block (K1/K2), org-policy (signed root), org-root-pin (root/no-root candidates),
       org-root-choice (approved root), default-calendar (owned choice). Flip each bind field/order and evidence reference; it is refused;
     - **bounded long histories** (round 12 Daybreak M1, Opus N7): replay 36500 changes with
       repeated evidence and several forks, then compare full replay with each
       checkpoint plus bounded suffix, restart and SAS-transferred state/root. They match
       every pin, antichain and block with deduplicated evidence.
       Exact record/byte limits force a checkpoint before overflow; one byte/record over
       is refused without partial state. Reject a changed root, missing covered head,
       omitted live evidence, inflated count, and a post-cutoff/void-device checkpoint.
       A stale cutoff excluding a pruned checkpoint fails closed without proof; an earlier
       trusted archive or surviving device restores state, never an empty server snapshot;
     - **group-derived grant cutoffs** (round 10 Gemini H2b): under `confirm`, G has manager
       authority over C and Bob is in G. An honest grant gr2 signed through Bob's membership
       verifies. A roster `remove(Bob)` names gr2 as its grant cutoff, and Bob's gr3 adding
       Puppet after gr2 adds nothing, even if it claims the old authority. An honest grant in
       the kept part remains valid; a grant chain no cutoff names keeps no addition through
       Bob's ended G authority. Repeat for G's editor authority with no manager, a changed
       roster entry and a roster `re-anchor` dropping Bob; Bob's independent direct grant or
       membership of another authorised group still works. A post-cutoff roster removal's
       carried cutoffs never take effect (item 4); evaluate the removed member's authority
       at that removal's position, without voiding the earlier kept grant. A member's own
       later roster additions are refused whether that removal has a cutoff list or not
       (round 11 Opus N6/N7);
     - **policy cutoffs:** a member-signed roster record before a genesis's cutoffs verifies under
       `confirm`, and one after them adds nothing under `admin-signed`; the same holds across a
       `policy` record and a `re-root`, and a `re-root` extends the same org-root chain;
     - **identity cutoffs:** a bundle that changes the identity key names its cutoffs, and a
       bundle by the old identity key after them is refused, and so is a device `add` it signs
       after them;
     - **encoding:** a `chain` holder marked pending has an empty head hash and flag `yes`; a
       skeleton-only envelope has an empty inbox key version and fingerprint; a `resolve` or
       `re-anchor` has a sequence one above the highest sequence its writer has seen in the
       chain (item 2, round 8 Opus L2); a slot `add` for a slot ID
       already in the chain replaces its descriptor (round 6 Opus L4); record #1's previous hashes and every other
       empty list are `bind("0")`;
     - **action fields:** a canonical vector for every row of Signed records' action-field
       table, each `re-anchor` and `resolve` included, and a record that fills a field the table leaves empty
       is refused; a replacement `add-admin` with a new bundle hash carries cutoffs for the
       old tuple and verifies, while a fresh `add-admin` has empty cutoffs. A device
       `re-anchor` dropping authority names its required cutoffs. Missing replacement/dropped-
       authority cutoffs, or non-empty cutoffs on a fresh admin addition, are refused;
     - HPKE info and AAD vectors for sealed `pins` deltas, including a canonical
       `set`, explicit `clear`, empty merge delta and each entry's evidence;
     - **the forward rule:** a key-version record naming a grant or roster head older than its
       parent's is refused; with the parent naming roster head h3 and a replayed h2b on h1
       forking the roster beside h4, no `rotate` is made until a `re-anchor` R names both, and
       one naming R is accepted, one naming h2b or h2 refused; a `resolve` whose parents name
       g3 and g5 is refused if it names g3 (round 7 Daybreak M2); an unshared personal
       calendar's `create` names no grant head, and its first `share` after a grant names it; a `rotate` naming its parent's head while the client has seen a newer one is
       accepted when its holder set matches, and the client then finds the chain due;
     - **a part under a superseded key version that arrives after the `rotate` record is
       untrusted** (M2);
     - a part under a worker or inbox key is reported as untrusted whatever its label;
     - a worker's room-link patch, folded on one device, is still marked untrusted when a second
       device reads the folded base, and becomes trusted only after a holder accepts or edits it;
     - **parameter sidecar vectors**: reordered attendees, duplicate attendees and a sidecar for
       a wrong address merge as EE4(6) says or are flagged; **`CN` survives a skeleton-only
       `PARTSTAT` update**; **a server-returned skeleton with an extra attendee and no sidecar
       is flagged, and the attendee isn't in the merged object**; the trust map covers parameters and whole `VALARM` children;
     - base container vectors; a fold or edit that would
       exceed the object size limit is refused and alerts, and the inbox part stays (round 20 L-3);
     - **envelope AAD**: changing any bound field (including `RECURRENCE-ID`) fails to open; the
       skeleton hash has a vector over the skeleton bytes as sent (round 21 L-1); the
       AAD has no ciphertext hash, and changing the ciphertext fails the signature; a
       reply whose signed `PARTSTAT` differs from the skeleton is flagged; `COMMENT` vectors
       for its HPKE info, AAD and `comment hash`;
     - **scheduling authorization:** a `CANCEL` signed by an account other than the `ORGANIZER`,
       and an unsigned `CANCEL`, don't cancel an event a signed organizer message set, and a
       signed non-organizer `REQUEST` doesn't move it; two attendees' replies apply in either
       order; **Mallory's signed `REQUEST` naming Mallory as `ORGANIZER`, with Alice's UID and a
       higher `SEQUENCE`, is refused as `uid_taken` and alerts, and neither changes Bob's copy nor
       blocks Alice's next update; a signed `REPLY` from an account that isn't an `ATTENDEE` in
       the copy's base is refused, and adds no attendee** (round 19 H-1); the organizer's signed
       `REQUEST` adding a new instance override applies, and an attendee's signed `REPLY` for an
       instance with no override applies when the master lists them (round 21 M-1); a message
       whose override names another `ORGANIZER` than its master is refused (round 22 L-1);
     - **RFC 5546 ordering on the copy:** a signed message whose (`SEQUENCE`, `DTSTAMP`) isn't
       higher than the copy's signed pair is ignored and a higher one applies, and an attendee's
       older signed reply after a newer one is ignored; the scheduling state survives a fold
       and reaches a second device with the copy; a device whose clock is an hour slow still
       sends a pair above the one its copy last sent, organizer and attendee alike; the
       scheduling state has `bind` vectors, and the state of a weekly 30-person meeting with 20
       overrides fits its header;
     - **unsigned messages:** an unsigned `REQUEST` with a very high `SEQUENCE` doesn't stop the
       organizer's later signed `REQUEST` at a lower pair, and one at or below the signed pair is
       old; an external organizer's unsigned
       `CANCEL` cancels an event no signed message set; an unsigned RSVP answer after a signed
       reply is shown as "answered from mail" and leaves the signed reply unchanged; an
       unverified web session's unsigned `reply` is shown as untrusted and changes only the
       unsigned state;
     - **completion by account:** a completion signed by the organizer's second device is
       accepted, one by a revoked device or another account is refused, a completion naming an
       unsigned skeleton-only message or a `REPLY` is refused, and **an unsigned skeleton-only
       S' that web code sent and listed in `awaiting` never becomes signed** (round 21 H-1); as a
       regression test of round 4 Opus M3, a completion signed by the sender an unsigned
       skeleton-only `CANCEL` claims, when its skeleton names another `ORGANIZER`, is refused and
       doesn't cancel the meeting;
     - a skeleton holds no `CN`, `VALARM`, `X-KY-REPEAT-FROM`, `X-KY-HABIT` or `X-KY-REF`, and a
       merge keeps every alarm of the alarm source, including across a `keep-alarms` base.
2. **P2, keys, enrollment and launch trust:**
   - Hosted amendment: the web-client work items W1–W3 implement the `keyring/1` slot,
     atomic enrollment and unlock described in Key flows. W4 applies its signer permissions to
     sharing and scheduling. Their acceptance tests cover independent slot and account keys,
     forbidden signer operations and web completions. The passkey/recovery slots and
     no-web-signer expectations below apply to the original self-hosted path.
   - what it builds: device, account, identity and inbox keys; device signing keys; the passkey
     PRF and recovery slots, opened on the client; the WebAssembly build; enrollment and device
     add with the committed short authentication string (EE18); bundles, device chains and the
     org root's genesis; the pin store, safety numbers and the key-change block (Launch trust);
     the KyPost key pins; device revocation with its rotation (EE9).
   - Tests:
     - the hosted build has no code path that opens a slot (a check script, like
       `scripts/check-test-build-tag.sh`, fails the build if one is linked);
     - a device added without a matching string, or from an unverified web session while another
       device exists, is refused;
     - **SAS transcript vectors** (round 8 Daybreak M2): substituting any field of either
       device (role, device ID, X-Wing key, signing key, client kind or nonce), the account ID
       or `org_id` changes the SAS, and a reveal that doesn't match its commitment is refused;
     - **safety-number vectors** (round 8 Daybreak M1): the identity and chain-head digests and
       their six-group and QR encodings, for one head and for sorted fork heads;
     - **the identity key is never sealed to the passkey slot or the recovery slot, and an
       unverified web session holds no device signing key: after enrollment, a roster, grant,
       device, `create`, `share` or `rotate` record from it is refused** by the server and by
       clients;
     - **a recovery-code unlock in an unverified web session, while the account has a verified
       device, leaves no identity private key in the session's memory or storage, and nothing
       it produces verifies as a `bundle` signature**;
     - the account's first verified client after a web enrollment makes a new identity key
       version;
     - **an account key opened from any slot whose public key differs from the signed bundle's
       is refused**;
     - **compromise recovery:** a retired recovery slot, and a retired passkey slot, open no
       account key version that the compromise-recovery flow created, and the old recovery code
       opens nothing new; **after it completes, the pre-recovery account, inbox, group and
       calendar keys open no newly written event and no newly received envelope**, and recovery
       stays pending while any of those rotations is outstanding; **when another group member
       rotates while the roster entry still names the pre-recovery bundle, the replacement group
       key is wrapped to the replacement account key, and the pre-recovery account key unwraps
       neither it nor later events**;
     - **an account-key rotation refuses a slot whose public key differs from its signed slot
       descriptor, even when the slot's existing `account-wrap` signature is still valid, and
       wraps nothing to a web-added slot until a verified device signs its descriptor**;
     - **scoped revocation** (replaces "old identity key's signatures are refused"): after a
       device revocation, once the client has learned of it and the first clean rotation of each
       chain has completed, nothing newly written opens with the revoked device's keys; its
       records after the revocation point only narrow (Chain core item 4), and its earlier
       records still verify (round 9 Daybreak M1);
     - **the key-change block:** after a pinned account's identity key changes, sharing, roster
       signing and inbox sealing to it are refused until the user confirms the new safety number,
       and its existing events still display;
     - **the pin store:** a device added by SAS, and one restored with the recovery code, refuse
       a contact key the server swapped after the first pin, without a new first use; **after a
       recovery with no local state and no surviving device, from an authentic pin store older
       than a contact's verification, a substituted key for that contact stays blocked** for
       sharing and sealing until the user confirms a safety number; **from a prefix of the pin delta chain that
       predates a contact's confirmed key replacement, sealing to that contact's retired key
       stays blocked until the user confirms its current safety number**, and **a rotation by
       the recovering client lists that contact as pending: it gets no new wrap, and its
       retired key opens nothing written afterwards**; such a recovery restores `event-calendar`
       and `default-calendar` as unset, so a calendar shared since gets no new fold (round 19 M-4),
       and its `pins` delta clears them, so a later device replaying `pins` agrees (round 20 M-2);
     - **checks in normal traffic** (replaces "alerts on every device"): a bundle or device entry
       that no device of the account made raises an alert on a device that syncs it, and a wrap
       or envelope naming a bundle or inbox key that isn't the recipient's own raises an alert;
     - **the org root:** an `add-admin` without an existing admin's signature is refused; **when
       the server's admin list drops every admin with no signed record, clients stay
       `admin-signed`, refuse roster records signed by a non-admin holder and show no re-root
       prompt**; a signed `remove-admin` of the last admin makes clients behave as `confirm` and
       show the notice; a re-root is used only after the member approves;
     - **the share policy:** with the pinned policy `admin-signed`, a server that reports
       `confirm` or `server-roster` gets no wrap to an account it added to a roster; a policy
       value other than `admin-signed` or `confirm` is refused; an org with no root behaves as
       `confirm`;
     - **rotation without the flag:** with `rotate_required` never set, a device revocation and
       a compromise recovery still end with new versions of every calendar and group the
       account holds, and a manager writes nothing new under a version its check finds due;
     - **no passphrase slot:** the hosted build creates none, and after compromise recovery no
       web unlock slot of the old set opens a new account key version;
     - **the slot chain head:** a server that serves a post-recovery bundle with a truncated slot
       chain is refused, and a second device that rotates the account key afterwards wraps
       nothing to the retired slots;
     - **reset continuity:** after a recovery with no surviving device, a new joiner verifies a
       shared calendar's chain, including records the old devices signed before the cutoffs;
     - **device-less recovery rotates the account key:** afterwards the bundle names a new
       account key version and a slot chain without the lost devices' slots, and the lost
       device's keys open no calendar or group version, event or envelope written afterwards,
       including a version a co-holder shares after confirming the new safety number;
     - **revocation rotates at once:** after a device revocation, with `rotate_required` never set
       and no other holder online, every group of the account and every calendar where it is
       `manager` or `editor` has a new version the revoked device can't open;
     - **revocation retires the slot:** after a device revocation, the new bundle's slot chain
       has no slot for the revoked device, and the next account key version isn't wrapped to it;
       when the server never commits the `revoke`, the revoking client wraps nothing new to the
       revoked device and alerts; the server refuses the revoked device's session from the
       `revoke`'s submission, before it commits; a client that receives a record signed by a
       device revoked in a device chain it hadn't synced syncs that chain first and counts none
       of the record's additions;
     - **an `account_previous_keys` row signed by a later-revoked device** still opens the older
       version on a device added afterwards, and one whose opened key doesn't match the bundle
       chain is refused;
     - **late genesis:** a member whose pin store records "no root" doesn't use a genesis that
       appears later until it approves it, signs no grant or roster record meanwhile, and one
       that joins afterwards pins it;
     - **the key-change block on authority:** after an admin's identity key changes, a roster
       record it signs is refused until the member confirms its safety number;
     - **the KyPost key pin:** a `kypost-key` record signed by a previous sending key rather than
       the release-signing key is refused; one signed by the release-signing key but past its
       `not-after` is refused; and the client never accepts a sending key from the KyCalendar
       server.
3. **P3, sync API and sealed writes:**
   - what it builds: `/api/e2ee/v1/` (EE13); refusal of non-sealed writes in hosted mode (EE1);
     server validation of skeletons (EE3); quotas on stored bytes and the size bound (EE16); no
     CalDAV or legacy plaintext route mounted in hosted mode (EE1).
   - Tests: a plaintext PUT is refused. **A skeleton carrying `SUMMARY`, `CN`, a `VALARM` or a
     marker EE3 seals is refused** (M3). **The hosted mux has only allowlisted routes** (F12, round 2 M7), so it has no `/dav/`,
     `/.well-known/caldav`, `/api/events`, `/api/tasks`, `/api/calendars/{id}/events`,
     `/api/calendars/{id}/tasks`, `/api/calendars/{id}/import`, `/api/export`, `POST
     /api/calendars`, `PATCH /api/calendars/{id}`, `/api/app-passwords`, `/api/encryption/*` or
     `/mcp` route, and a route added without an allowlist entry fails the test. `POST
     /api/itip/inbound` and `POST /api/itip/respond` refuse a plaintext iCalendar body. A recurring object whose overrides were folded into its base
     stays writable under the bound (F11). A database, WAL and backup made after a session that
     wrote events with a marker title hold no copy of the marker (the suite's grep test). A
     cross-org and cross-cell matrix with valid bodies is refused on every route.
     **An org admin can fetch the public key-version records its cutoffs name, but receives
     no wrap, private key, decryptable content or personal sharing graph** (round 11 Gemini
     L1, narrowed in round 14).
4. **P4, sharing (CE5):**
   - what it builds: group keys, pending shares (including `(calendar, group)`), the signed grant
     and roster chains, share policy, removal and `rotate_required`, and the "Shared with" list
     with audit (EE6, EE7, EE9, EE21, EE22).
   - Tests:
     - the at-rest CE5 tests (at-rest Phased build plan 5), re-run with client-made wraps;
     - a new member reads every version the chain holds after a holder comes online, and not before;
     - **split custody** (round 15 Neon M3): Alice is re-added with restored former wraps of
       v1–v2 that no current holder has, and Bob holds v3. Bob's share to Carol wraps v3, the
       v1–v2 rows stay pending, and Alice's client completes them; a partial share never
       clears another version's row;
     - a removed member's next fetch is refused, and nothing written after the next rotation opens
       with their keys;
     - a write under the old version after a removal gets `409 rotate_required`;
     - under `admin-signed`, nothing is shared until an admin signs the roster entry, and a roster
       entry the server adds on its own produces no wrap;
     - **under `admin-signed`, a member batch-approved without a safety-number comparison is
       shown as not verified by every client, and only a per-member comparison sets
       `compared = yes`**;
     - under `confirm`, nothing is shared until a holder approves;
     - **under `confirm`, with two groups granted one calendar, a reader in only the first group
       can't sign a roster record for the second group, and the second group's members
       distribute no group key under one**;
     - **a grant row inserted by SQL, with no signed grant, produces no wrap**;
     - **a replayed old `add` after a `remove` produces no wrap**;
     - **a holder's client rotates when the signed records no longer cover a holder, with
       `rotate_required` never set**;
     - **a reader holder's client never extends the chain**, and a group's public key verifies
       only with its signers checked against the group's roster chain;
     - **under `admin-signed`, a grant on a personal calendar signed by its owner is accepted**,
       and one signed by an admin is refused; **an owner's grant of a personal calendar to a
       group is refused under `admin-signed`** (round 13 Gemini M3.1), while a direct share
       to an account is accepted; **a `policy`, `genesis` or `re-root` moving a `confirm` org to
       `admin-signed` is refused by the server while a personal calendar is granted to a
       group, the admin's client shows the count, and a member's client that sees one
       committed anyway with that grant live pauses org-root-dependent grant and roster
       signing and alerts; the owner's own `revoke` of that grant is still accepted, and the
       pause clears once no such grant is live** (round 14 Opus N5, round 15 Neon M2);
     - **a key-change block doesn't stall rotation:** with one covered holder blocked, a
       manager's `rotate` lists that holder as pending with no wrap, every other client accepts
       it, an unblocked holder's later `share` reaches the holder, and the removed member reads nothing written afterwards, with a server that
       never returns `409`;
     - **with only a reader holder online, a pending calendar share stays pending and is
       completed when an editor or manager comes online**; a pending group-member share is
       completed by any group member;
     - removing a grant rotates the calendar, and the group's members read nothing written
       afterwards;
     - **when a direct reader's account resets its identity, with `rotate_required` never set,
       an editor's next write rotates the calendar first, lists the reader as pending, and the
       reader's pre-reset keys open nothing written afterwards; a second write doesn't rotate
       again**; the same holds for a group member, through the group key;
     - **with two groups granted one calendar, a member of the first group revoking a device
       (a newer account key) or resetting its identity, before that group rotates and with
       `rotate_required` never set, the second group's editor rotates the calendar first and
       lists the first group as pending**; while it stays pending, a second write doesn't rotate
       again, and after its new group version exists, the editor shares to it rather than
       rotating;
     - **under `confirm`, a manager grants a calendar to a group with no roster chain, signing
       its first roster `add` and then the grant naming it, in one batch; a server-listed puppet can't sign its own first `add`, or a
       holderless calendar's first grant, and receives no group or calendar wrap; with no
       pinned authority the bootstrap stays pending and is shown**; **a puppet that owns a
       personal calendar, grants it to the group and signs the group's first `add` for a second
       puppet doesn't make the manager's client wrap the manager's calendar to the group: that
       share stays pending, and the second puppet reads nothing; a second calendar granted to a
       group its first calendar's manager bootstrapped, by a grant naming the group's roster
       head, is shared** (round 5); **a grant names a group's roster head only after the
       grantor's client shows the members and who signed record #1, so a former `manager` or
       `editor`'s record #1 that no grant of the calendar names gets no wrap of it: the share
       stays pending**, though group-level checks accept that record #1 (round 6, round 7
       Opus L1); **after the group's roster empties, the group is closed: puppet P1's `add` of
       P2, P2's re-add of former member Alice, and any other `add` an admin under the pinned
       org root didn't sign are refused, so Alice is served no former wrap, the puppets read
       nothing, and their grants and rotations on C, where G holds `manager`, are refused; an
       admin's `add` reopens it, after which members sign `add`s as usual until it empties
       again, and a new group starts at record #1 with no history or grants** (round 7 Gemini
       H3, round 15 Opus N2, Neon H1, round 16 Opus N5); **under `confirm`, Alice grants her
       personal calendar C to G; G empties, and an admin's `add(X)` reopens it: G is pending
       for C, so X's rotation of G gets no wrap of C's new version or history from Alice's
       client until Alice grants C to G again, naming the new head** (round 17 Opus M-3);
     - **a grant to a group with no roster is refused** (round 16 Neon F2): grant gr1 of C to
       an empty G naming an empty roster head is refused, under `confirm` and under
       `admin-signed`, so the grantor signs G's first `add` and gr1 naming it in one batch.
       Given a served chain where gr1 names head h but G's roster is a puppet's record #1,
       r1 = add(P2), that doesn't reach h (including an org that later moves from
       `admin-signed` to `confirm`), G is pending for C: P2's gr2 = grant(account P2,
       `manager`) on C is refused, and no holder wraps C to P2. An admin-signed record #1
       that doesn't reach h is refused the same way (round 17 Opus L-3);
     - **unreachable former wraps** (round 16 Opus N4): after an EE9(3) reset, Alice is
       re-added; her former wraps to her old account key don't reach her new bundle, so she
       lacks v1 and v2 and the next `share` wraps them; a reopened group's old group versions
       that no current member holds count as lacking the same way;
     - **under `confirm`, an `editor` revokes a deleted suite group's grant on a calendar with no
       `manager`**, and an `editor` on a calendar that has a `manager` can't;
     - **with two groups granted one calendar, a signed removal in the first group, that
       group's remaining members offline and `rotate_required` never set, the second group's
       editor rotates the calendar, lists the first group as pending with no wrap, and writes
       nothing new under the old version; the removed member's keys open nothing written
       afterwards**;
     - **moving a calendar from one group to another grants before it revokes, with no
       handover; a calendar whose group was deleted takes its next grant, under `confirm`, from
       a former member whose role under the revoked grant was `manager` or `editor`, including a deleted suite group's `editor` members, and from no reader, is handed over by a former
       member and rotated by the new group's first editor with `rotate_required` never set; the
       former group reads nothing written after that rotation, and a `handover` outside EE6's
       conditions is refused**; **a removed former member cannot sign a new handover or its
       grant merely by citing frozen membership: it must lie within the applicable roster
       ending's grant/calendar cutoffs. An honest handover and grant before those cutoffs
       still verify after their signers leave**, including for a joiner or a new device
       first receiving them afterwards (round 12 Gemini H3);
     - two holders rotating at once end with one chain and one new version, **and the losing client discards its candidate and keeps writing, with no fork halt**;
     - **a server serving two successors of one head to one client halts writes to that
       calendar**;
     - after a reset, shared calendars stay locked until a holder or admin approves;
     - a pending row and a key row inserted directly by SQL for an account with no grant produce no
       wrap.
5. **P5, scheduling:**
   - what it builds: the client planner on `itip.Outgoing`'s pure rules, envelopes to inbox keys
     (EE8), recipient classification and unenrolled recipients (EE23), reply signatures and the
     per-organizer comment sidecar, skeleton-only server answers, the outbox with no readable
     content, and KyPost sealed sending with pinned keys (EE10). The keys in tests are test
     keys; the contract is KyPost's `docs/calendar-sealed-send-v2.md`, KyCalendar's side
     `docs/KYPOST-SEALED-SCHEDULING.md` (owner, 9 Dec 2026).
   - Tests:
     - an invitation's free/busy shows on the recipient's side before any recipient device is
       online;
     - an envelope without the sender's valid signature is shown as untrusted, and an older
       envelope is ignored by a copy that holds a higher signed pair;
     - **an address in the org's signed domain list, or in a signed roster, is never sent as
       external mail, whatever the server reports** (replaces "verified account in the org");
     - **after the server adds an attendee to a skeleton, editing the event's description sends
       that attendee no invitation until the user explicitly approves them**;
     - **an `@krotrimail.com` address whose pinned bundle names this org is internal**, and
       before any `domains` record, an address on the sender's own non-shared domain gets the
       skeleton-only path; a `domains` record that drops a domain alerts every member;
     - a skeleton-only envelope for an unenrolled account is held in its scheduling inbox,
       counts for free/busy, and is filed in the copy's signed or unsigned scheduling state, by its signature, at enrollment; a
       completion of a superseded skeleton-only message is refused;
     - sealed inbound iTIP from KyPost is shown as untrusted and doesn't cancel an event a
       signed organizer message set, and an external organizer's `CANCEL` by mail cancels its
       own invitation;
     - **a skeleton-only invitation sent from the organizer's laptop is re-sent from their phone
       as a new message** after the recipient enrolls, once the user approves the copy's current
       content and skeleton there;
     - **an outside-domain address (`x@gmail.com`) whose bundle names this org is external once
       the org has a `domains` record**, and a platform-domain one stays internal;
     - **an internal recipient who hasn't enrolled gets a skeleton-only envelope, the content
       waits, and no external mail is sent**; it is delivered after they enroll, as a completion
       that applies even when the recipient synced the skeleton first, and one with another
       skeleton hash is refused; any other case goes as a new message (EE8) once the user
       approves the copy's current content and skeleton in a verified client;
     - **a reply's `COMMENT` never appears in a part or base of a shared calendar**;
     - **in hosted mode, an RSVP card answer, an out-of-office auto-tentative and an
       out-of-office event store no text** beyond the skeleton;
     - the outbox, at every state, holds no marker title;
     - a pending payload is gone at 24 hours for a suspended org;
     - dedupe keys are random;
     - folding an unanswered invitation leaves the sender charged and the recipient's usage
       unchanged, including when the recipient's quota is full; the charge moves only with the
       recipient's own answer;
     - an organizer update keeps the attendee's alarms after the client merges;
     - **an inbox envelope the server places in a calendar the recipient doesn't own, or in an
       owned, shared calendar that isn't the pinned default and holds no copy, is neither folded
       nor uploaded under its key**, and alerts (round 6 Gemini H1); one in a pinned default
       calendar an assistant holds, or a migrated one, is folded, and an organizer's update
       reaches the calendar its pin store's `event-calendar` entry records for its (`ORGANIZER`, UID); **a stub
       with the same UID and `ORGANIZER` that a co-holder writes into a shared owned calendar
       doesn't make that calendar a fold target** (round 7 Gemini M2);
     - **a skeleton-only message an unverified web session sent is never completed**; after the
       user approves the copy's current content and skeleton in a verified client, a new message
       goes, and changed content needs a fresh approval (round 6 Daybreak M1; round 21 H-1); one a
       verified device sent is completed only by that device, from its local record and while
       the copy's content, skeleton and pair match; **pending content that web code or a co-holder writes into the organizer's copy is never
       signed by another device without the user's approval** (round 19 H-2); **content or a
       skeleton that a web session or co-holder writes after the skeleton-only message is never
       sent to its recipient signed, as a completion or a new message, without the user's
       approval** (round 20 H-1).
   - Cross-repo, in KyPost's own tests: inbound iTIP for an unenrolled account is deferred,
     delivered sealed when the account enrolls, and fails visibly to the recipient when retention
     ends (owner, 9 Dec 2026).
6. **P6, producers:**
   - what it builds: booking pages sealed in the browser with the staging contract (EE14); room,
     meeting and feed provenance (EE15); generic KyMessages titles, with the real title sent only
     from the client when the organizer chooses it; sealed calendar names (EE3).
   - Tests: a hold, a confirmed booking and a reschedule leave no visitor name or note readable in
     the database. Across booking, mailing and a manage-link reschedule, no request to KyCalendar
     contains the copy key or the plaintext manage link. **A hold confirmed after a rotation keeps
     its parts under the hold's version and opens for holders**, and the event's UID is the one
     the hold row stored. **KyPost sends booking mail only from its template: a sealed
     payload with an extra field, another booking's UID, a name or note over its limit, a manage
     link outside the booking's manage URL prefix or whose access token doesn't hash to the
     booking's, or a `guest_link` outside the cell's room-URL format is refused, and every sent message is byte-identical to the template
     rendering for that booking**, including reschedule and cancel (in KyPost's tests, driven
     by KyCalendar's call). The guest link arrives in the mail through `guest_link`. A KyMessages room created
     without the choice carries the generic title. **A client-created calendar's name and
     description aren't readable in the database.** **Outside calendars** (owner, 5 Dec): a
     feed refresh replaces the sealed copy as one write, and neither the database, the WAL,
     logs nor the replaced row holds the previous or new version's plaintext (marker-title
     grep); a `304` changes nothing. A failing feed keeps the last good sealed copy unchanged
     and shows its last refresh time, last check time and error; failures back off 15
     minutes, 1 hour, then 6 hours, and a success returns to every 15 minutes plus jitter.
     **Hosted subscribe** (round 14 Opus N4): the client creates the calendar with an
     owner-signed `create` and a sealed name, then subscribes with only its ID and URL; the
     database holds no readable name, and a body carrying a name or description, or naming
     a calendar the caller doesn't own, is refused. A client object write into it is refused;
     the owner shares it with Bob, removes Bob and rotates, and the next refresh seals to the
     new version, which Bob's keys don't open.
7. **P7, clients:**
   - what it builds: the bridge (EE12) and its loopback checks; the Android calendar app with its
     own UI and encrypted store; the iPhone answer (Q7); client search (EE16); local MCP (EE11).
   - Tests:
     - the CE1 client corpus (Apple, Google, Outlook, Thunderbird and DAVx5 exports, at-rest
       Phased build plan 1) round-trips byte for byte through the bridge over CalDAV;
     - **a native PUT that changes one property keeps every other property's trust entry**;
     - the server's object names are random, not the native hrefs;
     - a request with a foreign `Host` or a browser `Origin` is refused;
     - a write with the server unreachable is refused, and reads keep working;
     - **the Android app writes nothing to the system calendar provider:** it requests no
       calendar permission and registers no sync adapter, and after a sync another app with
       calendar permission reads none of its events; its local store holds only sealed
       objects and Keystore-wrapped keys;
     - the real-device interop gate (Apple Calendar, Thunderbird, Outlook with a CalDAV plug-in)
       is run by an operator with real devices.
8. **P8, export, claims and gate flip (v1→v2 migration dropped under Option 2, 7 Dec 2026):**
   - what it builds: `export-org` and `open-export` for sealed archives; the published metadata
     contract and claims register entries, with the launch trust claims and owner-accepted limits;
     updates to `docs/ASSURANCE-CASE.md`, `docs/STRONG-CRYPTO.md`, `docs/CLIENTS.md` and
     `AGENTS.md`; and removing the hosted startup gate by setting `sealedModeComplete` (added by
     PR #277) in `internal/config/hosted.go` (and the matching line in
     `scripts/check-test-build-tag.sh`) to `true` (until then the `kyhosted` build refuses every
     start, owner decision D2, KyCalendar PR #277). Single-tenant v1→v2 server-sealed migration
     is dropped per Option 2 (7 Dec 2026; `KCP1` removed in Cleanup-1).
   - Tests (Option 2): the claims register lists the whole readable set (EE3), an `export-org`
     archive opens on a client with the recovery code, and server builds link zero slot-opening or
     key-unwrapping helpers (`TestServerBuildOpensNoSlot`, `TestHostedBuildOpensNoSlot`,
     `TestServerPackagesCallNoSlotOpener` — already enabled in Cleanup-1). The historical v1→v2
     migration tests below no longer apply.
   - *(Historical pre-Option-2 migration test list, dropped):* a migrated account has no server-opened slot left, and every object of a converted calendar
     opens only under the new versions. An interrupted migration resumes. **An SQL-inserted
     puppet grant or group member appears in the full initial-state review with safety numbers;
     without explicit owner/converting-holder and required admin approval it gets no signed
     addition or v2 wrap, even if already enrolled. A changed proposal requires new approval.**
     **The migrated personal calendar and task list have owner-signed `create` records and
     self-wraps to B that pass EE8's ownership check** (round 11 Daybreak H3, Opus N9). **A client restarted
     after step 4 opens a skipped shared calendar only through the `previous-key` row, whose
     signed older public key names the account key at its stored `key_version`; a row whose
     opened key differs from it is refused** (round 8 Daybreak H2). **No migrated account's
     bundle names the server-known legacy key: a contact served the account's bundle chain,
     with any record withheld, finds no bundle whose account key the server knew, so it never
     wraps or seals to that key** (round 12 Opus N6; PR security review of `d6269bda`).
     **After step 2's batch commits and after step 4,
     the newly issued recovery code alone opens B's new account key through the fresh,
     client-generated recovery slot; B's new device wrap opens the same key. The old code,
     old recovery-slot private key and every other legacy server-generated slot open neither
     B nor any post-conversion content. The new code restores B and that content after a
     restart; a retained legacy descriptor or a B wrap to an old slot is refused** (round 10
     Opus L5, corrected by the round 11 PR security review). **A shared calendar is not converted
     while any holder hasn't enrolled, and a holder who migrated first still reads and writes it
     until it converts; it is converted by its owner, a manager or an editor (a suite group's
     calendar by one of its `editor` members), never a reader, only after its first grant
     records are signed (a personal calendar's by its owner, who also signs its record #1, and
     a directly shared calendar with no personal owner by a converting manager), and the v1
     wraps are gone afterwards.
     A hosted build refuses a non-personal calendar's first grant signed by a converting
     holder.** The claims
     register lists the whole readable set (EE3). An `export-org` archive opens on a client with the
     recovery code.

## Council round 1 findings and where they are fixed

All 14 Critical and High findings are fixed in this revision. Phase tests are in the plan above.

| # | Finding | Fixed in |
|---|---|---|
| 1 | Signed key bundles (Critical) | EE2, EE4(2), EE19, Signed records; P1 |
| 2 | Normative signature format (High) | EE20, Signed records; P1 |
| 3 | Signed grants and roster chain with removals (Critical/High) | EE6, EE7, EE9(2), EE17, EE21; P1, P4 |
| 4 | Per-device signing keys; no web signing authority (High) | EE2, EE11, EE18, Threat model; P2 |
| 5 | Identity-key versions and revocation cutoff (High) | EE9(1), EE19, EE20; P1, P2 |
| 6 | Internal vs external without the log; unenrolled recipients (High) | EE10, EE15, EE23; P5 |
| 7 | Org trust root lifecycle (High) | EE22; P2 |
| 8 | Chain forks and split views (High) | EE17, EE18, Launch trust, Residual risks; P1, P4 |
| 9 | Planner reuse and envelope AAD (High) | EE8, EE12, EE15; P1, P5 |
| 10 | Attendee and organizer parameters (High/Medium) | EE3, EE4(5)(6); P1 |
| 11 | Booking pages (High) | EE14, Threat model, Residual risks; P6 |
| 12 | KyPost sending key and other pins (Medium/High) | EE10, Launch trust; P2, P5 |
| 13 | Readers rotating multi-group calendars (High) | EE6, EE17; P1, P4 |
| 14 | Launch trust section (all three) | Launch trust, Owner decisions, Threat model, Residual risks; P2 |

Medium and Low findings fixed here: **M1** (EE6), **M2** (EE4(4); P1), **M3** (EE3; P3), **M4**
(EE3, EE12; P6, P7), **F10** (EE4(5), EE12; P1, P7), **F11** (EE16; P3), **F12** (EE1; P3),
**migration** (Migration step 5; P8), **L4** (EE3; P1).

Left as known, with the reason:
- **M5** (allow revocation, never addition, from a recovery-unlocked web session). Not taken:
  it relaxes EE18's rule, and a revocation from code the server serves needs its own design
  against a server revoking every device of an account. The stricter rule stays until that
  design exists; an account with no other device still enrolls and recovers there.

## Council round 2 findings and where they are fixed

Round 2 (3 Dec 2026) reviewed `b156e929`. Every Critical and High finding is fixed below, with
the smallest change that closes its failure scenario. Phase tests are in the plan above.

| # | Finding (reviewers) | Fixed in |
|---|---|---|
| 1 | Record format: signature list, `kypost-release` signer, nested signer reference, group `wrap` target, identical retries (all three) | EE19, EE20, Signed records; P1 |
| 2 | Envelope AAD can't include its own ciphertext hash; duplicated `org_id` (Gemini N1) | EE8, Signed records; P1 |
| 3 | Share policy not signed (Opus H1) | EE7, EE22, Launch trust, Signed records `org-root`; P2 |
| 4 | Rotation depends on `rotate_required` (Opus H2, Gemini N7, N13.2) | EE6, EE9(2), EE18; P2, P4 |
| 5 | A key-change block stalls rotation (Opus H3) | EE9(2), Sharing step 3, Residual risks; P4 |
| 6 | Last-grant handover has no signer for the next grant (Daybreak N2) | EE6, EE21; P4 |
| 7 | Passphrase fallback outside slots and compromise recovery (Daybreak N3) | EE2, Enrollment step 3, Signed records `slot`, Threat model, What this costs; P2 |
| 8 | Same-org platform-domain recipients classed external (Daybreak N4, Opus M6) | EE22, EE23; P5 |
| 9 | Device-less recovery rolls back the scheduling ledger (Daybreak N5) | Accepted (owner, 5 Dec): rule deleted |
| 10 | `bundle` lacks the slot chain head (Gemini N6) | EE19, Signed records `bundle`; P2 |
| 11 | Forks can't be resolved (all three) | EE17, Signed records `chain`; P1 |
| 12 | Revocation cutoffs: unnamed chains, historical wraps (Gemini N3, Opus M5) | EE9(1), EE17, Signed records `chain`, `wrap`; P1 |
| 13 | `remove-admin` has no cutoff (Gemini N4) | EE21, EE22, Signed records `org-root`; P1 |
| 14 | Web enrollment and identity resets against the signing rules (Gemini N5, Opus L2) | EE17, EE18, EE19, Enrollment step 4, Adding a device, Signed records; P1, P2 |
| 15 | Group attestation contradiction; `chain_seq`; empty head fields (Gemini N2, Opus M1) | EE6, EE17, Signed records `chain`; P1, P4 |

Medium findings fixed: **envelope sender authorization** (Opus M4: EE8; P1), **REPLY ledger and
`COMMENT` AAD** (Gemini N9: EE8; P1), **skeleton-only envelopes and EE1** (Gemini N10: EE1, EE8,
EE13, EE23; P5), **hosted route allowlist and sealed inbound iTIP** (Opus M7, Gemini N11: EE1,
EE23; P3, P5), **migration step 5** (Opus M8, Gemini N12: Migration step 5; P8), **direct shares**
(Opus M3: EE7, EE21; P4), **unsigned web slots and the P1 test** (Gemini N8: Signed records
`previous-key`, `pins`, `ledger`; P1), **metadata claims** (Daybreak N7: EE3, Summary, Threat
model, Residual risks; P8).

Low findings fixed: Opus L3 (EE8: only the latest skeleton-only message is completed; P5), L4
(EE8, Residual risks), L5 (Threat model, Residual risks); Gemini N14.2 (Threat model, Residual
risks), N14.3 (EE14; P6), N14.4 (EE22, Enrollment step 4), N14.5 (EE18). Opus L1 and Gemini
N14.1 are item 1; Opus L2 is item 14.

Where this revision took a smaller fix than a reviewer proposed:
- **Item 8:** the pinned bundle's `org_id` makes an address internal; no separate org-signed
  account directory (Daybreak N4), because every bundle already carries a signed `org_id`.
- **Item 13:** `remove-admin` names cutoffs and reuses EE9(1)'s rule for other chains; `grant`
  and `roster` records gain no org-root head field (Gemini N4), which the cutoff rule makes
  unnecessary.
- **Item 15:** holders read a granted group's roster chain (Gemini N2 option a); no admin-signed
  group attestation.
- **Item 4:** a granted group triggers a calendar rotation only at a new group key version, not
  at every new group chain head, because a group `share` (a new member) adds no version and
  shouldn't rotate every calendar the group holds.
- **Item 11:** a group `resolve` is signed by a member under every policy, not an admin under
  `admin-signed`, because the record makes a new group key, and an admin must never hold one
  (EE22).
- **Daybreak N7:** the readable set is listed in full; no marker is sealed in this revision.
  `X-KY-ESTIMATE` and `X-KY-SOURCE` have no hosted server reader once `/api/tasks` is gone
  (`internal/tasks/task.go:22,25`), so sealing them is a candidate for a later change.

## Council round 3 findings and where they are fixed

Round 3 (3 Dec 2026) reviewed `4698f939`. Most of its High findings were one defect showing up in
different chain types (forks, cutoffs, appending to a refused record, cutoff races, ambiguous
chain IDs). They are fixed once, in the Chain core, which every chain type now references instead
of restating rules. Phase tests are in the plan above.

| # | Finding (reviewers) | Fixed in |
|---|---|---|
| 1 | Forks handled only on key-version chains (Opus N4, Daybreak H6) | Chain core items 2, 3; EE17, EE21, EE22, Signed records; P1 |
| 2 | An honest client builds on a refused record, validating a revoked signer (Opus N2, Gemini H2) | Chain core items 2, 4; EE9(1), EE22; P1 |
| 3 | Named cutoffs race with legitimate records (Opus N5) | Chain core item 4; EE9(1); P1 |
| 4 | Policy change, late genesis and re-root have no cutoffs (Opus N1, Gemini H4) | Chain core item 4; EE7, EE22, Signed records `org-root`; P1, P2 |
| 5 | `bundle` has no cutoff for a replaced identity key (Gemini H1, Opus L4) | Chain core item 4; EE18, Signed records `bundle`; P1 |
| 6 | Chain IDs and tuple encoding ambiguous (Gemini M3, Opus L2) | Chain core item 1; EE20, Signed records; P1 |
| 7 | Unsigned records have no canonical format (Daybreak H1) | Chain core item 5; EE20, Signed records; P1 |
| 8 | Device-less recovery keeps the account key and the lost devices' slots (Gemini H3) | EE18, Adding a device; P2 |
| 9 | Device-less recovery drops authentic invitations (Daybreak H5) | Accepted (owner, 5 Dec): rule deleted |
| 10 | Revocation only marks groups; the granted-group trigger is roster-only (Gemini H5) | EE9(1), EE9(2); P2, P4 |
| 11 | `server-roster` has no signer (Daybreak H2) | EE7, Summary, Threat model, What this costs; owner question Q13; P2 |
| 12 | Unsigned ledger state blocks signed traffic (Daybreak H3, Opus N7) | EE8, Threat model, Residual risks; P1, P5 |
| 13 | Completion bound to one device (Daybreak H4, Gemini L3) | EE8; P1, P5 |

Medium findings fixed: **late genesis pinned silently** (Opus N3: EE22, Enrollment step 5,
Launch trust; P2), **group roster bootstrap under `confirm`** (Opus N6: EE21, Migration step 5;
P4), **a suite group's calendar has no manager** (Gemini M2: EE7, EE21; P4), **`previous-key`
and `account-wrap` by a later-revoked device** (Gemini M4: EE9(1), Signed records; P2), **pending
holders re-trigger rotation** (Gemini M1: EE9(2); P4).

Low findings fixed: Opus L1 (EE17: `resolve` lists pending holders), L2 (Chain core item 1;
Signed records `kypost-key`; EE23 empty inbox fields; P1), L3 (EE8: the first verified client
rotates the inbox), L4 (item 5), L5 (Launch trust: the key-change block covers incoming authority
signatures and anchors; P2), L6 (EE17: a `rotate` is checked against the heads it names; P1), L7
(EE23: the bundle `org_id` rule applies only on shared platform domains or with no `domains`
record; P5); Gemini L1 (Chain core item 1, Signed records `chain`; P1), L2 (EE8: empty-version
envelopes and older replies go to the recovery queue; replies bind the organizer's inbox key
version).

Where this revision took a smaller fix than a reviewer proposed, or disagrees:
- **Item 11:** `server-roster` is left out of hosted launch instead of gaining a server signing
  key, because the narrower rule adds no mechanism (Q13).
- **Item 2:** no grandfathering by pin-store high-water mark (Gemini H2(b)). This round's
  reason, that a record the client accepted before learning of the cutoff stays valid, is
  superseded: it made a later joiner refuse honest history (round 4 H1), and Chain core item 4
  now decides by the chain alone.
- **Item 4, Gemini H4 part 1 is wrong:** a `re-root` was never a new chain. Every `org-root`
  record already had "root sequence, previous hash" (Signed records at `4698f939`). The phrase
  "a new genesis" invited the misreading, so EE22 now says it is the next record of the same
  chain. Part 2 (no cutoffs) held and is fixed.
- **Item 12:** an RSVP card answer after a signed reply is shown beside it, not merged into the
  signed state (Opus N7 offered either).

## Council round 4 findings and where they are fixed

Round 4 (3 Dec 2026) reviewed `efb58693`. All four High findings sit in the Chain core or in a
round 3 fix, and each takes the smallest rule that closes it. Phase tests are in the plan above.

| # | Finding (reviewers) | Fixed in |
|---|---|---|
| H1 | A chain a cutoff doesn't name: "accepted before learning" made later joiners refuse honest history (Opus H1, Gemini H1.2) | Chain core item 4 (valid if and only if a still-authorised signer built on it; an unbuilt tail is refused; skipping it is not a fork), EE9(1), Threat model, Residual risks; P1 |
| H1 | The compare-and-set names chains the client can no longer read, so a revoke deadlocks (Gemini H1.1) | Chain core item 4 (only chains it can currently read; a lost one is dropped with an alert), EE13 (admins are served every grant and roster chain, Opus L4); P1 |
| H1 | An identity reset's bundle cutoffs clash with the compare-and-set (Gemini H1.3) | Chain core item 4, EE18 (one compare-and-set against the pre-reset heads; the bundle names the post-reset heads); P1 |
| H2 | Unsigned `ledger` records reach signed state through the merge (Opus H2) | Accepted (owner, 5 Dec): rule deleted |
| H3 | `chain` names a single grant and roster head during a fork (Gemini H2) | Signed records `chain` (sorted head lists), EE17 (fail-closed union across named heads); P1 |
| H4 | The `confirm` bootstrap lets a server-listed member authorise itself (Daybreak N1) | EE21 (no candidate authorises itself; an existing pinned authority signs, or the bootstrap stays pending), Migration step 5, Threat model, Residual risks, Q15; P4 |
| M | Authorization forks with no signer on every branch (Daybreak N2, Opus M5, Gemini M1) | Chain core item 3 (recovery signers; stricter policy while forked; a last-admin removal pauses shares; `genesis` and `re-root` are additions), EE22, Signed records `org-root` (`resolve` signer); P1 |
| M | A merge with refused parents (Opus M1) | Chain core items 3 and 4; P1 |
| M | Named grant and roster heads could move back (Opus M2) | EE17; P1 (the round 3 test that accepted an older named head now refuses one older than the parent's) |
| M | A completion's signer isn't checked against the method's account (Opus M3) | EE8; P1 |
| M | Unverified web `reply` isn't an allowed unsigned form (Opus M4, Gemini M2) | Chain core item 5, Signed records `reply`; P1 |
| M | A pending genesis or re-root splits members across policies (Opus M6) | EE22; P2 |
| M | Action-specific fields are ambiguous; empty lists (Daybreak N3, Gemini L1) | Chain core item 1, Signed records (action-field table); P1 |
| M | Migration lets an editor sign a personal calendar's grants (Daybreak N4) | Migration step 5; P8 |
| M | EE9(1) revocation keeps the revoked device's slot (Gemini M3) | EE9(1); P2 |
| PR | A client could fold an inbox-key part into a shared calendar the server chose (PR security review of this revision) | EE8; P5 |

Low findings fixed: Opus L1 (Signed records `chain`: record #1 has an empty parent list), L2
(Chain core item 3: a `bundle` fork under the pinned identity key version is resolved silently),
L3 (EE9(1): a revoke the server never commits still stops wraps and alerts; P2), L4 (EE13);
Gemini L2 (EE8 and Launch trust: HPKE info and AAD for the sealed ledger and pin store; P1);
Daybreak N5 (the introduction cites ky-primitives `origin/master` at `88f23f43`, where
`hybridsig` last changed at `ead9d5da`).

Where this revision took a smaller fix than a reviewer proposed:
- **H4:** a holderless suite group calendar in an org with no org root has no pinned authority,
  so its bootstrap waits for an admin. This is fail-closed and asked as Q15, not given a new
  flow.
- **Gemini M1:** a `confirm` grant fork with no common holder uses the existing calendar
  authority (EE21's bootstrap signers) rather than a new former-holder rule.

## Council round 5 findings and where they are fixed

Round 5 (3 Dec 2026) reviewed `cbb86cbf`. Its three High findings are narrow rules in the Chain
core and EE21, and each takes the smallest rule that closes it. Phase tests are in the plan above.

| # | Finding (reviewers) | Fixed in |
|---|---|---|
| H1 | A merge carries no state, so a later cutoff that makes a parent refused changes the state at the merge: removed members come back and later rotations fail EE17 (Daybreak N1, Gemini H1) | Chain core items 1, 3 and 4 (a merge signs its accepted parents; its state comes from them; an accepted parent is built on; a merge accepting a parent refused for a lasting reason is refused), Signed records and action fields (`accepted parents` on every merge); P1 |
| H2 | A puppet bootstraps a group's roster through a calendar it owns and grants to the group (Gemini H2, Opus N2) | EE21 (checked relative to the calendar being wrapped; a grant names the group's roster head), Chain core item 3 (the roster recovery signer), Migration step 5, Signed records `grant`, Threat model, Q15; P4 |
| H3 | Dropping unreadable chains from a cutoff refuses an honest key-version tail, losing its version's content (Opus N1) | Chain core item 4 (a pin-store chain is named at the pin store's head with `current` = `no`, outside the compare-and-set), Launch trust (pins keep head hashes), Residual risks; P1 |
| M | The forward rule refuses the rotation a replayed fork calls for (Gemini M1, Opus M1) | EE17 (an antichain covering every parent head), Signed records `chain` (empty grant list on an unshared calendar); P1 |
| M | A self-signed `remove-admin` falls after its own cutoff (Daybreak N2) | Chain core item 4 (a record's own signature is checked before the transition), EE22; P1 |
| M | Sole-holder folding breaks invitations to a shared default calendar (Opus M2) | EE8 (fold into any calendar the account owns; delivery to an owned calendar); P5 |
| M | A web session's pending completions have no defined store (Opus M3) | EE23, EE8 (since 5 Dec the content is the organizer's own copy; an unverified session's message is never completed; a new message goes after the user confirms the copy's current content (round 21 H-1)); P5 |
| M | Migration lets a converting holder sign a non-personal calendar's first grant (Gemini M2) | Migration step 5 (single-tenant builds only; a hosted build refuses it); P8 |

Low findings fixed: Opus L1 (Chain core item 4: a forked chain is named once per head), L2
(Chain core item 2: a sequence jump is not a gap; P1), L3 (Chain core item 4: only chains the
ended authority can sign; EE13 serves admins only the chains an admin may sign), L4 (EE9(1): the
server stops the revoked device's session at submit; P2), L5 (Chain core item 4: sync the
signer's device chain before building on its record; P2); Gemini L1 (Chain core item 4 and EE18:
a chain with no record yet is not named), L2 (EE8 and Launch trust: the stored ledger and pin
rows carry the account key version); Daybreak N3 (the round 3 note on item 2 is marked
superseded).

Where this revision chose between fixes, or disagrees:
- **H1:** a merge signed its **accepted parents**, not its committed state. Round 6 showed a
  merge could leave a valid parent out, and the owner removed automatic merging on
  authorization chains; the `re-anchor` states its result (section "Council round 6 findings
  and where they are fixed").
- **H2:** the grant's `group roster head hash` is Gemini H2's option (c). Without it, a second
  calendar granted to a group that another calendar's manager bootstrapped would stay pending
  for ever, because no authority of the second calendar signed the group's first record.
- **Gemini L1, first part, already held:** Chain core item 1 at `cbb86cbf` says "**Every empty
  list field** (record #1's previous hashes, and an empty cutoff, domain, holder, wrap or head
  list) is `bind("0")`". The web-enrollment reset part held and is fixed.
- **Opus M2's citation:** `deliverToAttendee` is at `internal/davbackend/scheduling.go:503` at
  `a9df448`, not `scheduling.go:502`; the behaviour it describes holds.

## Council round 6 findings and where they are fixed

Round 6 (3 Dec 2026) reviewed `778e6e77`. All four High findings came from round 5's own fixes,
and, as in rounds 4 and 5, nearly all sat in automatic fork merging and cutoffs. The owner chose
to simplify (Owner decisions, 3 Dec): every append is a compare-and-set, so an honest server
never forks a chain, and automatic merging only kept things running while the server attacked.

**Removed, and why:** the `resolve` action on authorization chains and the merge rule of a
merging `re-root`, which every round since 4 found a way around; `accepted parents` (round 5
H1), because leaving a valid parent out of it was this round's Opus N1 and Daybreak H1; the
recovery-signer list (round 4) with its calendar-relative roster signer (round 5 H2); the
`chain` head lists (round 4 H3) and EE17's antichain rule (round 5), since a key-version record
now waits for the `re-anchor` and names one head; EE21's "at or before C's grant to G"; and the
merge edge in Chain core item 4. A person-approved `re-anchor` whose explicit state every verifier
recomputes replaces them (Chain core item 3). Rounds 4 and 5's sections on these are superseded.

| # | Finding (reviewers) | Fixed in |
|---|---|---|
| H | A server-controlled member undoes its removal with a `resolve` accepting only its branch (Opus N1); a revoked device holding the identity key keeps itself the same way (Daybreak H1) | Chain core item 3 (`re-anchor`: every removal applies, and nobody removed on a branch signs), Signed records; P1 |
| H | A rolled-back pin store at a device-less recovery loses an honest key version (Daybreak H2) | Chain core item 4 (`no` only from a trusted pin store; otherwise `pending` until a holder's checkpoint), Launch trust, Residual risks; P1 |
| H | The fold lets the server choose a shared owned calendar (Gemini H1) | EE8 (pinned default, sole holder, or the copy's calendar), Launch trust, Enrollment step 5; P5 |
| H | A revoked former manager of C bootstraps G (Gemini H2, Opus M2) | EE21 (an admin, or the roster head C's grant names, signed in one batch), Migration step 5, Q15; P4 |
| M | Mutual revokes (Opus M1); a sibling off an ancestor of a `yes` head (Gemini M2) | Chain core item 4 (in its own chain a cutoff ends only its descendants); P1 |
| M | Group-level roster checks (Opus M3) | EE21; P4 |
| M | The pin store may lack a device's own append (Opus M4) | Chain core item 4; P1 |
| M | Migration's `create` against EE17 and EE8 (Opus M5) | EE17, EE8, Migration step 5; P5, P8 |
| M | Completion approval hides the sealed content (Daybreak M1) | EE23 (now a new message, round 21 H-1); P5 |
| M | Post-reset `slot` signer (Gemini M3) | EE2, Signed records `slot` (the identity key, as on `device`) |
| M | No signer after an emptying merge (Gemini M1) | Chain core item 3 (back to the bootstrap rule); P1 |

Low findings fixed: Opus L1 and Gemini L2 (gone with `accepted parents`; a merging `re-root`
states the domain list), Opus L2 (EE21: a grant to a forked roster waits), L3 (every group-target
grant names a roster head), L4 (Signed records `slot`: an `add` for an existing slot ID replaces
it; P1); Gemini L1 (EE17: one forward head), L3 (EE13; Launch trust pins every fork head).

Choices: Gemini H2 takes Opus M2's smaller rule, as the owner chose. A `re-anchor` takes no
branch's addition, so every verifier can recompute it; a `grant` that lowers a role counts as a
removal.

## Council round 7 findings and where they are fixed

Round 7 (3 Dec 2026) reviewed `9886c42d`. All three reviewers found that the simplification
holds: a `re-anchor` can't add authority or drop a removal, nothing on an authorization chain
merges automatically, and joiners agree apart from the items below. Every fix keeps it, and none
merges automatically.

| # | Finding (reviewers) | Fixed in |
|---|---|---|
| H | A stale `yes` head refuses a key version honest holders built on: a revoker that is behind, a device-less recovery, or a lost candidate served as a fork sibling (Opus N1) | Chain core item 4 (every record after any named head is judged by the built-on rule; `yes` is only the compare-and-set; a head any cutoff names keeps what is at or before it), Residual risks; P1 |
| H | A rolled-back recovery pin store that omits a chain falls under the unnamed-chain refusal (Gemini H1) | Chain core item 4 (after a device-less reset, every chain not named `yes` follows the pending rule); P1 |
| H | "The common ancestor" is undefined for concurrent or overlapping re-anchors (Gemini H2) | Chain core item 3 (the nearest common dominator D and the fork subgraph), Signed records `org-root`; P1 |
| H | A puppet refills an emptied group (Gemini H3, Opus N3) | EE21 (every `add` after an empty roster needs a first `add`'s authority; the group-level rule is under `confirm`), Chain core item 3; P4 |
| M | A changed entry restores the old tuple (Opus N2) | Chain core item 3 (a changed entry is a removal); P1 |
| M | Role lowering has no fold (Daybreak M3, Gemini M3) | Chain core item 3 (the role lattice, D's roster head); P1 |
| M | Re-anchor side effects (Daybreak M1) | Chain core item 3 (successor `bundle`, EE9(1), dropped devices and slots); P1 |
| M | Cutoffs inside a re-anchor's branches (Gemini M4) | Chain core item 3 (branch records' cutoffs take effect); P1 |
| M | The forward rule for a multi-parent `resolve` (Daybreak M2, Gemini L1) | EE17 (each parent's head); P1 |
| M | The copy-match fold rule (Gemini M2) | EE8 (the calendar the pin store's `event-calendar` entry records for that (`ORGANIZER`, UID); the signed ledger until 5 Dec); P5 |
| M | The pending rule (Opus N4, Gemini M1) | Chain core item 4 (built-on history is valid; an unbuilt tail is usable only by an early holder, skippable otherwise; a no-op `checkpoint`), Signed records; P1 |
| L | Re-anchor inputs (Daybreak L1) | Chain core item 3 (encoding, signature and authority at the record's place); P1 |

Low findings fixed: Opus L1 (EE21 and P4: a grant names a roster head only after its client shows
who signed record #1), L2 (EE21 now says a hosted build refuses a converting holder's first
grant), L3 (Chain core item 3: a single value is kept only where every head agrees); Gemini L2
(a grant to a group with no roster record names an empty head), L3 (EE13 states the
batched `pins` compare-and-set).

Choices: a grant naming a new roster head counts as a removal (Opus N2), so a kept grant always
has D's roster head (Gemini M3). A key-version `resolve` counts as building on its parents (Opus
N4); a `re-anchor` still doesn't, because its branch records keep their own effect. Gemini M4
takes the rule with no wire change: a branch record's cutoffs take effect, and `re-anchor`s carry
none.

## Council round 8 findings and where they are fixed

Round 8 (4 Dec 2026) reviewed `34c3d3cb`. All three reviewers found that the re-anchor
simplification holds, and it is kept. Every High but one sat in Chain core item 4, where each
round's cutoff patch had opened the next hole: the built-on rule, the `yes`/`no`/`pending` heads,
the device-less special case and the cutoff union. Under the owner's 3 Dec "simplify" ruling the
coordinator chose (4 Dec, owner informed) to replace those per-case rules with two rules for
every ended authority, including one a `re-anchor` drops or removes: **it adds nothing** on an
authorization chain after its kept part, whoever built on it, and **it destroys nothing** on a
key-version chain, where its version stays readable and is due for rotation at once.

**Removed, and why:** the built-on rule on authorization chains, which let a split view keep a
stolen device's addition for good (Opus N1); the `pending` cutoff value, the pending rule and
the device-less special case, which a truncated chain got around (Opus N2, Gemini H1); the
`checkpoint` action, which only the pending rule needed; and the cutoff union, which a removed
admin's own cutoff could widen (Gemini H2). Rounds 6 and 7's sections on these are superseded.
The cost is stated in Residual risks: an honest addition after a stale cutoff head is void and
is made again.

| # | Finding (reviewers) | Fixed in |
|---|---|---|
| H | The built-on rule keeps a stolen device's or removed admin's addition for every client (Opus N1) | Chain core item 4 (rule 1: it adds nothing, built on or not), Threat model; P1 |
| H | A truncated chain at a device-less recovery, or a stale head, destroys an honest unbuilt key version (Opus N2, Daybreak H1, Gemini H1) | Chain core item 4 (rule 2: a version stays readable and is due), EE9(2), Residual risks; P1 |
| H | A removed admin widens the cutoff with its own `remove-admin` (Gemini H2) | Chain core item 4 (the kept part lies at or before every named head); P1 |
| H | Authority a `re-anchor` drops or removes has no cutoff (Gemini H3) | Chain core items 3 and 4 (a dropped authority keeps nothing; an `org-root` `re-anchor` carries cutoffs for a changed admin), Signed records; P1 |
| H | Migration's old account key fails `previous-key` verification (Daybreak H2) | Migration steps 2 and 4 (since the final PR security review, the `previous-key` record's signed older public key; B1 is deleted); P8 |
| M | Safety numbers have no derivation (Daybreak M1) | Launch trust; P2 |
| M | The device-link SAS transcript (Daybreak M2) | EE18, Adding a device; P2 |
| M | The role lattice against changed entries (Opus M1, Gemini M3) | Chain core item 3; P1 |
| M | Re-anchor inputs (Opus M2, Gemini M1) | Chain core item 3 (a branch `re-root` or `genesis` removes the admins it replaces; authority without cross-chain cutoffs); P1 |
| M | A pending tail another holder's rotation skipped (Gemini M2) | Gone with the pending rule: the version stays readable and the next `rotate` appends after it; P1 |

Low findings fixed: Opus L2 (item 2 defines the server's current head; P1 uses item 2's
sequence), L4 and Gemini L3 (with no device left, EE18's recovery runs instead of EE9(1)), L5
(item 4 says what syncing the device chain does against a withholding server); Gemini L1 (the
Residual risk is rewritten), L2 (EE21: the grantor's client also shows who signed every `add`
after an empty roster). Opus L1 and L3 no longer apply: a client skips only records it refuses
(Chain core item 2), whose sequences still count but which no high-water mark counts (round 9
Opus L1, Gemini L2), and there is no `checkpoint`.

Choices: a chain no cutoff of the ended authority names keeps none of its additions, so a
server that withholds a chain costs availability, never widens the cutoff. Restored pins may
name `no` heads again, because a stale head now only voids more. On `ledger` and `pins`, a
record outside the kept part is refused (replaced in round 9 by item 4's table). A record that relies on a void addition is refused on
an authorization chain, but on a key-version chain its version stays readable, as rule 2 says,
and is due.

## Council round 9 findings and where they are fixed

Round 9 (4 Dec 2026) reviewed `8226239f`. All three reviewers found that round 8's Highs are
fixed and that the two-rule cutoff and the re-anchor simplification hold. Four distinct Highs
remained, all at the edges of Chain core items 3 and 4. Daybreak H1 and Opus H1 pulled in
opposite directions on `ledger` and `pins`, so the coordinator reconciled them with one
principle (4 Dec, under the owner's 3 Dec "simplify" ruling): **after its cutoff, an ended
authority can only narrow, never widen, and never destroy.** Item 4's rule 1 is now a per-chain
table built from it, not more special cases.

**Audit.** Every finding was checked against the spec text at `8226239f` before changing
anything, and each held:
- Opus H1: rule 1 (l.321-322) applied a revoked device's `remove-admin`, `domains` drop and
  `slot remove`, and EE22 then moved an org with no admin to `confirm`.
- Daybreak H1: l.325 refused every post-cutoff `ledger` and `pins` record, tombstones and
  blocks included.
- Gemini H1 held in part:
  - The removal held as written: l.245-247 counted an unapproved branch `re-root` as removing
    every admin it replaces, and P1 l.857-858 tested it.
  - Whether its cutoffs took effect was contradictory. l.262-263 required a signer authorised
    at its parent, which a `re-root`'s new admin never is.
  - Removing every admin alone is High: it pauses the org until a member-approved `re-root`.
- Gemini H2 held for `domains` through the fork path (l.245-246). Its proposed "lost-admins
  instead of `confirm`" is moot: a post-cutoff `remove-admin` is now refused. A branch removal
  of every admin already pauses the org in `admin-signed` (item 3).
- Gemini H3: g5 names refused r6, so EE17 refused every successor.
- Gemini M1: item 2 and Signed records called every post-cutoff record refused, against item
  4's accepted links.

One deviation from the fix brief: in an authority's own chain, the brief refuses its record
whose parent is "at or before" its ending record's parent. Read literally, that refuses both of
two mutual revokes and leaves a stolen device authorised. So a record that ends the ender stays
a fork, as round 6 decided.

| # | Finding (reviewers) | Fixed in |
|---|---|---|
| H | An ended authority's removals widen trust or lose content: the last admin removed, a domain dropped, the recovery slot removed (Opus H1, Gemini H2) | Chain core item 4 (table: `org-root`, `device` and `slot` refuse the record), Signed records, Threat model, Residual risks, EE22; P1 |
| H | Refusing post-cutoff `ledger` and `pins` records loses tombstones and blocks (Daybreak H1) | Chain core item 4 (table: only monotonic, narrowing changes merge; a widening one stays dropped when carried forward); P1 stale-ledger and stale-pin vectors |
| H | An unapproved branch `re-root` or `genesis` removes every admin (Gemini H1) | Chain core item 3 (never a branch record; a subgraph signer is an admin at its parent; a member-approved `re-root` naming every head still ends a fork); P1 |
| H | A domain dropped through a fork or `re-anchor` makes colleagues external (Opus H1, Gemini H2) | Chain core item 3 (the list is every domain at D or on any branch); P1 |
| H | Rule 2 against EE17's forward rule deadlocks rotation (Gemini H3) | Chain core item 4 (rule 2 relaxes only signer authority and holder coverage), EE17 (the forward rule runs from a refused head's nearest accepted ancestor); P1 |
| M | Unbounded fork age (Opus M1) | Chain core item 4 (an ended authority's record outside its kept part whose parent is at or before a named head, or in its own chain any record not at or before the ending record's parent, is refused, not a fork), Residual risks; P1 |
| M | The promise that nothing newly written opens with revoked keys (Daybreak M1) | Threat model, P2 (after the client learns of the cutoff and the first clean rotation completes) |
| M | Item 2 and Signed records against item 4 on which records are refused (Gemini M1) | Chain core item 2, Signed records |

Low findings fixed:
- Opus L1 and Gemini L2: item 2's high-water mark counts only accepted records, and the round
  8 section is corrected.
- Opus L2: migration names the key "at its stored `key_version`".
- Opus L3: "every version the chain holds" (EE6, Sharing step 3, P4).
- Opus L4: item 4 says an ended authority's record's own cutoffs never take effect.
- Gemini L1: a device `add` of an existing device ID is refused, and EE9(2) gives the group
  example.

## Council round 10 findings and where they are fixed

Round 10 (4 Dec 2026) reviewed `f53dd93f`: Claude Opus 5.5 **7/10**, Daybreak Blue **6/10**,
Gemini 4 Neon **7/10**. All three found the re-anchor model sound and the round 9 Highs closed
except Daybreak H1, only partly fixed. The principle stays: **after its cutoff an ended
authority can only narrow, never widen, and never destroy.** No implementation is authorised.

**Audit before edits, against `f53dd93f`.** Each reported defect holds, with these readings:

- **Opus N1 / Gemini H3:** item 4's ledger/pins row (l.340) accepted the ended device's
  claimed tombstone, raised pair, accepted IDs and arbitrary high-water mark. EE8's last
  writer-side check did not require a synced ledger's reader to see the authorising message.
  The whole-blob signature proves only what the ended device said. Daybreak M1's second
  problem holds too: no field-level origin distinguishes D2 copying D1's void default from
  D2 deliberately choosing the same default.
- **Daybreak H1:** item 4 (l.338) kept every roster removal, and EE6 (l.113) immediately deleted
  the removed members' group wraps. An ended signer could empty G, the only holder of C,
  and destroy access to every existing version despite rule 2 retaining the key records.
- **Gemini H1, audited in full:** with D2 signing r3 and r4 and D1 signing r3b, at l.321–323,
  accept r4 first and its D1 cutoff refuses r3b, since it is not r4's direct sibling. Accept
  r3b first and its D2 cutoff refuses both r3 (not a mutual ending) and r4 (not a direct
  sibling). Both r3→r4 alone and r3b alone satisfy the rule, so the outcomes differ. In a
  three-way sibling cycle A1 removes A2, A2 removes A3, A3 removes A1, no accepted subset
  satisfies every cutoff: one branch requires the next to be absent and its predecessor
  present. The direct two-sibling exception gives no three-way outcome. Authority is
  therefore checked at D and competing endings are classified as a fork before their
  same-chain cutoffs run, without an order-selected winner.
- **Gemini H2(a), audited separately:** EE17's opening “latest signed” wording could be read
  to reject Bob's c3, but its explicit named-head test permits authority at gr2 and its
  forward rule permits c3 to keep c2's gr2. The later sentence explicitly accepts an older
  named head subject to EE9(2). With Bob pending, EE9(2)'s “every trigger” exemption supplies
  no trigger after gr3 removes Bob. A validly pinned signer can generate a seed they know
  even with no wrap in c2. The same gap reaches group removal and a downgrade to reader.
  The always-on signer check removes that ambiguity; it does not forbid honest older heads.
- **Gemini H2(b), audited separately:** EE21 makes membership in G signing authority on C's
  grant chain under `confirm`, but l.306–309 names no roster removal as an ending record,
  and the grant wire record has no signer's roster head. Checking only the latest membership
  either invalidates Bob's honest historical gr2 as well, or keeps a later forgery gr3 under
  the old membership. EE17's forward rule is for key-version records, not grant records,
  and EE9(2) can rotate a key but cannot decide grant history. Scoped roster-removal cutoffs
  preserve gr2 while voiding gr3's addition, using the existing kept-part rule.
- **Mediums and Lows:** the “at or before” refusal contradicted the r4→r5 P1 vector;
  parent-state wording excluded admin signers and admitted branch-only authority; fork age
  was still unbounded on unnamed chains; a discarded `policy(confirm)` branch still applied
  cutoffs; the listed encoding, wording, migration and header omissions were present.

| Finding | Fix or explicit disposition | Planned proof |
|---|---|---|
| **Opus N1 / Gemini H3:** unbacked narrowing state | EE8 and item 4 require the reading client to verify the authorising message's signed fields and signature; chain/bundle marks require served, verified heads | P1 forged tombstone/pair/IDs and unserved/inflated high-water marks |
| **Daybreak M1 / Gemini H3:** carry-forward ambiguity | Signed records gives each atomic entry an origin hash; an empty origin denotes its containing record without a hash cycle; copying preserves the origin, an authorised fresh choice reasserts | P1 blind P6/L6 carry-forward versus deliberate reassertion |
| **Daybreak H1:** roster removal destroys last decryptors | Item 4's grant/roster last-wrap guard runs before deletion; EE6 agrees; former grant custody still works | P1 empty/partially uncovered decryptor sets versus safe removal and handover |
| **Gemini H1:** order-dependent own-chain revocation | Items 3–4 identify direct, ancestor and cyclic competing endings as a fork before applying same-chain cutoffs; descendants of an ending remain refused | P1 r3b versus r3→r4, both orders; three-way cycle, all six orders |
| **Gemini H2(a):** removed pending signer makes an undetected version | EE9(2)'s signer-authority trigger always runs, including group-derived authority; only holder comparisons exempt pending holders | P1 pending/absent signer, group removal and reader downgrade |
| **Gemini H2(b):** membership-derived grant authority has no boundary | EE21, EE6, EE13, item 4 and the roster wire/action tables add scoped removal cutoffs, including changed entries and re-anchor removals | P1 honest gr2/void gr3, unnamed chain, editor fallback, independent authority |
| **Opus N2:** fork-age equality | Item 4 uses **strictly before**; a linear successor of the named head reaches the table | P1 r5 explicitly has parent r4 and is an accepted link with a void addition |
| **Opus N3 / Gemini M1:** “authorised at its parent” | Item 3 uses the chain's signing rules at **D**, never branch-only additions | P1 admin grant/roster authority and branch-added signer |
| **Gemini M2:** remaining unbounded fork age | **Residual risk**, not claimed fixed: unnamed chains and at/after-head removal branches can still require repeated re-anchors | Existing malicious-server availability boundary; no bounded-recovery claim |
| **Gemini M3:** discarded policy cutoffs | Item 3 applies policy cutoffs only for the resulting stricter policy | P1 discarded confirm branch with stale cutoffs |
| **Opus L1 / Gemini L4:** own chain and bundle | Item 4 defines own chain and lists `bundle` as refused outside the kept part | Existing identity-cutoff vectors |
| **Opus L2 / Gemini L2:** “kept” group version | EE6 says every version the group chain holds, including its rationale | P4 all-version sharing |
| **Opus L3:** multi-parent nearest accepted ancestor | EE17 and item 4 use the first accepted ancestor on every backward parent path | P1 refused multi-parent head |
| **All header Lows** | Header now records rounds 1–10 and sends this revision to round 11 | Review status agrees |
| **Opus L5:** B2 recovery wrap | Migration step 2 signs the retained recovery descriptor and wraps B2 to it and the device in the batch | P8 restart/recovery-code open |
| **Gemini L3:** Bob's L6 | P1 names D2's L6 on D1's account ledger | Stale-ledger vector |
| **Gemini L5:** domains exception | Item 3 explicitly preserves additions only to the fail-closed union of qualifying domains | P1 domain union under D-authority checks |

The remaining fork-age limitation is documented rather than hidden behind a stronger claim.
Root/docs AGENTS.md are unchanged: documentation ownership and verification workflow did not
change. E2EE runtime safety remains **unproven**; these are planned vectors, not executed tests.

## Council round 11 findings and where they are fixed

Round 11 (4 Dec 2026) reviewed `fc4e55dc`: Claude Opus 5.5 **6/10**, Daybreak Blue **5/10**,
Gemini 4 Neon **6/10**. The round 10 order-dependence, roster/grant-cutoff and evidence fixes
hold, but due-ness, state carry-forward and last-wrap coverage were only partial closures.
The owner's smaller-model ruling applies: delta records replace snapshots and origin hashes;
one version rule and one aggregate guard replace head-only and per-removal checks.

**Audit before edits, against `fc4e55dc`.** No round 11 finding is rejected, with these precise
readings (line numbers refer to that head):

- **Opus N1 / Gemini H2:** EE9(2) at l.116 tests only the head signer and reason. A `share`
  keeps the version, so Alice's c4 hides Bob's due c3 or a handover without replacing its seed.
- **Daybreak H1:** Rule 2 at l.370–374 retains Bob's known-seed version and says it confers
  no authority, but EE4 at l.111 trusts the AES seal's inner `holder` map. There is no
  holder signature on a base. Bob can therefore forge a base claiming holder provenance;
  refusing new writes alone does not fix display or folds.
- **Opus N2/N5 / Gemini H3:** Signed records at l.405–418 allow any verified ancestor with
  the same value as an origin, not just the computed parent entry. P5 can cite old P2's K1
  after P4's K2/block, and omission has no defined preservation rule. The reader can mistake
  rollback for carry-forward; full-state re-seals also repeat every large evidence signature.
- **Daybreak H2 / Opus N3 / Gemini H4:** l.359 guards an undefined removal set against
  “every existing key version”. Two sibling removals each leave a decryptor but their fork
  union removes both. “Existing” has no fixed chain position, and a group's retained latest
  version alone need not open an older calendar wrap.
- **Gemini H1, both variants audited:** l.243–244 and l.277–280 explicitly require authority
  at D and exclude branch-added authority. With A3 added at r1 then removing A1 at r2, a stale
  A2 sibling on r0 makes D=r0; r2 contributes no removal or cutoffs, and re-anchor restores
  A1. EE22's ordinary existing-admin rule does not override the fork-specific prohibition.
  Separately, l.338–340 lists no `grant` own chain, so Bob's gr0 sibling can reach fork
  processing after gr1 removes his signing role. Both claims hold; branch-parent authority
  and the grant own-chain rule fix them without carrying branch additions into re-anchor.
- **Daybreak H3:** l.590–593 explicitly trusts unsigned legacy grants because the server
  already read legacy data. That does not justify signing a puppet into future E2EE access.
- **Additional PR Security P1 (reviewed at `0965ddc1`):** the retained recovery slot in
  Migration step 2 was generated on the server. Confirmed against current `origin/main`
  `internal/api/content.go:127–140` (code generation), `internal/store/content.go:949,972–993`
  (slot creation during setup) and `internal/contentkey/slots.go:85–91` (slot key generation).
  A retained private slot key still opens B2's new wrap. Migration now issues a fresh code
  and slot entirely on the verified client, keeps no legacy server-generated unlock slot,
  and tests that old material opens neither B2 nor post-conversion content. This corrects
  round 10's retained-slot choice without changing the at-rest implementation.
- **Mediums/Lows:** EE6 l.113 checks a handover-grant signer only at the frozen named roster;
  item 3 doesn't state mixed-cycle ordering; the l.1011–1012 P1 vector preserves cutoffs of
  a record item 4 refuses; a post-cutoff roster removal's member-authority position and the
  no-cutoff own-chain case are unstated; computed ledger ordering and entry-key authority
  bindings need explicit reader wording; migration step 3 lacks `create` and self-wrap;
  EE13 doesn't serve admins the public records required by the guard. Each holds.

| Round 11 finding | Fix or audit verdict | Planned proof |
|---|---|---|
| Opus N1, Gemini H2, Daybreak H1 | EE9(2) checks the version's creator and every record since; no share while due; EE4 and rule 2 override all inner holder trust for retained versions | P1 due c3→share c4 on calendar/group and after handover; forged holder base across folds |
| Opus N2/N5, Gemini H3 | Signed records replaces whole-state snapshots and origins with changed-entry deltas; readers fold their own parent state, omission preserves it, clears are explicit; retention includes tombstone expiry | P1 old-P2 rollback, omission, ignored clear, empty successor/merge and deliberate reassertion |
| Daybreak H2, Opus N3, Gemini H4 | Item 4 defines one guard at the record position, all post-cutoff fork removals together after authorised removals, cutoff-bound versions/wraps, group decrypting paths; failure refuses the whole set before deletion | P1 sibling removals, older group versions, later joiner/rotation and safe custody |
| Gemini H1 (Critical claim) | **Holds in both variants.** Item 3 checks branch-parent authority excluding refused/void additions; additions still don't enter re-anchor and its signer still qualifies at D. Item 4 adds grant own-chain endings | P1 A3's r2 remains effective beside stale r1b; Bob's stale grant sibling is refused |
| Daybreak H3 | Migration requires explicit approval of the full initial holders, grants and rosters with safety numbers before signing; removes the false rationale | P8 SQL-inserted puppet gets no v2 wrap without approval |
| Opus N4 | EE6 handover-grant signer must also be in the former group's latest roster; handover signer follows the same constraint | P4 removed former manager/editor cannot cite only frozen membership |
| Gemini M1 | Item 3's directed ending graph uses strongly connected components and a topological order for the remainder | P1 cycle-plus-tail permutations |
| Gemini M2 | Replaced the stale P1 branch-cutoff claim with qualified removal versus externally post-cutoff refusal | P1 branch inputs |
| Opus N6/N7 | Item 4 judges removed-member authority at the removal position and applies own-chain endings with or without cross-chain cutoffs | P1 earlier grant, later authority and roster own-chain cases |
| Opus N8, Gemini L1 (ledger) | Accepted (owner, 5 Dec): rule deleted | none |
| Opus N9 | Migration step 3 signs personal-calendar/task-list `create` and self-wrap to B2 | P8 ownership and self-wrap checks |
| Gemini L1 (admin guard inputs) | EE13 serves public key-version records and wrap hashes, no content keys | P3 admin metadata access without content access |
| PR Security P1: retained legacy recovery slot | Migration step 2 replaces every server-generated unlock slot with fresh client-generated keys and a new recovery code; step 4 removes the legacy slots | P8 old code/private slot keys cannot open B2 or future content; fresh code restores both |
| Header | Rounds 1–11 revised; round 12 reviews this revision | Review status agrees |

Round 10's snapshot-origin mechanism and D-only branch-authority wording are superseded, not
additional active rules. The malicious-server repeated-re-anchor availability limit remains.
Root/docs AGENTS.md are intentionally unchanged: documentation ownership and checks did not
change. All E2EE safety properties remain **unproven** until implementation and failing
mutation/revert runs. No code or P1 build is authorised by this revision.

## Council round 12 findings and where they are fixed

Round 12 (4 Dec 2026) reviewed `3b56f03d`: Claude Opus 5.5 **6/10**, Daybreak Blue **6/10**,
Gemini 4 Neon **6/10**. All three confirm the round 11 High classes closed (Gemini partly)
and the delta design closes rollback and omission. The remaining findings reduce to three
classes: missing key-version boundaries, historical ledger evidence judged as live traffic,
and an incomplete pin join. Each is fixed once in its owning rule, not by per-scenario patches.

**Audit before edits, against `3b56f03d`.** Every finding holds, with these qualifications:

- **Opus N1 / Gemini H1:** item 4 at l.331–349 omits grant endings from cross-chain cutoffs;
  its roster endings name only grant chains. EE21 and the wire table agree. Thus Bob's honest
  rotations have no kept key-version prefix after departure, while his pending-signer c3 can
  pass ordinary EE17's old named-head test without entering Rule 2. EE9's due check protects
  new writes, not the forged base's display trust. The P1 claim at l.1149–1152 is unsupported.
- **Gemini H2, audited in full:** l.336–341 restricts org-root transitions to root, roster
  and grant chains; an admin device likewise has no content-key signing role. EE13 exposes
  public custody records but no cutoff binds their heads. The l.382–394 guard cannot fix its
  protected key-version prefixes and must fail closed even for safe removal sets. “Always”
  describes this missing-evidence path, not every possible member-device cutoff: a member
  device can already name its writable key-version chains. Custody-only `no` anchors bind
  the missing evidence without inventing admin content authority or a content-chain CAS.
- **Gemini H3, audited in full:** EE6 l.113 checks both the frozen named roster and the
  latest roster for a handover and its grant. If its honest signer leaves later, a new device
  fails that latest-roster test and cannot verify the only handover wrap. Checking the latest
  roster is therefore not a historical revocation boundary. Scoped roster-ending cutoffs on
  the grant and calendar key chains distinguish the earlier handover from a new forgery.
- **Opus N4 / Gemini H4:** Signed records l.454–458 requires the reader to verify EE8 evidence
  without an explicit historical exception; EE9(1) l.116 refuses a sender's message first
  received after revocation. A new device can drop a CANCEL recorded by an honest kept writer.
- **Daybreak H1 / Opus N5 / Gemini M3:** l.324–328 specifies a “higher” high-water mark and
  agreement-or-unset single values, but no conflicting contact-pin join. This contradicts
  retaining every incomparable fork head. Verification marks also lack exact key/version
  binding in that merge rule. The unsafe winner is not fixed by signing both inputs.
- **Opus N2 / Gemini M2:** EE9's “made or accepted while due” lacks a positional acceptance
  rule. **Opus N3 / Gemini L1:** a failed removal set stays paused “until a handover”, although
  the guard refused that set and a normal re-anchor is the recovery mechanism.
- **Daybreak M1/M2, Opus N7/N8/N9:** retention replays every record from #1 forever, entry
  encodings/duplicate rejection are not normative, “currently authorised” lacks a chain
  position, and tombstone expiry names no authenticated occurrence/time evidence.
- **Opus N6:** migration B1 deliberately names the server-known legacy key, but EE19's generic
  targeting rule never marks that bundle non-targetable. **Gemini M1:** SCC condensation is
  mentioned, but dropping nodes refused by predecessor components and the P1 tail outcome
  need an explicit rule. **Opus N10/N11:** the vector wording drifts and old-seed backdating
  is an unstated integrity residual. Header and P2's “snapshot” are stale terminology.

| Round 12 finding | Fix or audit verdict | Planned proof |
|---|---|---|
| Opus N1, Gemini H1/H2/H3, Daybreak H1 residue | EE21 and item 4 cover all grant/roster endings with affected key-version heads; grant gains cutoffs; org/root/admin-device/bundle/policy custody-only `no` anchors bind guard evidence without ending key writers. EE6 uses kept parts, not latest membership. Rule 2 never writes/reuses a version as new, but history shares still wrap it | P1 Bob/v3/Dave turnover, removed pending signer's forged base, admin-cutoff guard; P4 honest handover survives departure |
| Opus N4/N8, Gemini H4 | Accepted (owner, 5 Dec): rule deleted | none |
| Daybreak H1, Opus N5, Gemini M3 | Item 3's pin join retains every identity candidate and blocks sealing on conflict; HWMs are verified-head antichains joined by union/proven ancestry, never sequence; comparison marks bind exact key/version | P1 conflicting verified pins and unequal-sequence forks through merge, restart, checkpoint and SAS |
| Opus N2, Gemini M2 | EE9 forbids making a share while due; acceptance is positional and a served share clears no due-ness | P1 earlier honest share and served-while-due accepted link |
| Opus N3, Gemini L1 | Guard names protected prefixes; a failed set contributes nothing and a normal re-anchor proceeds | P1 failed aggregate and missing evidence retain custody, no handover prerequisite |
| Daybreak M1, Opus N7 | Signed records adds bounded epochs and device-signed checkpoints, authenticated roots/frontiers, deduplicated live evidence, byte/record caps, and optional computed-state SAS transfer; no post-cutoff checkpoint | P1 long history/full replay equivalence, forks/cutoffs, caps, root/evidence faults and transfer |
| Daybreak M2 | Normative `bind` payload, evidence and namespace table; canonical empties and duplicate/unknown-key rejection | P1 canonical and rejection vector per namespace |
| Opus N6 | Migration B1 is verification-only, never a wrap/seal/live approval target (superseded: B1 is deleted, section "PR security review of the final revision") | P8 no bundle names the legacy key, B/new-code and legacy-history opens |
| Gemini M1 | Condensed ending graph processes predecessor refusals before a component; refused dependencies drop before cycle classification | P1 E4 refused, A4 stays, every permutation |
| Opus N9 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus N10, Gemini L1 | Replaced stale paused/handover, tail and P2 snapshot vector wording | P1/P2/P4 vectors agree with normative rules |
| Opus N11 | Residual risks explicitly names old-seed base backdating without holder signatures/trusted time | No false integrity claim; runtime proof unproven |
| PR Guide: replacement-admin encoding | Replacement `add-admin` carries the old tuple's cutoffs in both wire/action tables; a fresh addition keeps them empty. Device re-anchor encoding likewise permits required dropped-authority cutoffs | P1 replacement/fresh-admin canonical and rejection vectors; dropped-device re-anchor |
| Header | Rounds 1–12 revised; council round 13 reviews this revision | Review status agrees |

Round 11's latest-roster handover test, refusal of accepted shares while due, unbounded
retain-every-delta rule and informal pin merge are superseded, not additional active rules.
The state checkpoint is not the removed round 8 authority-chain `checkpoint` action. A stale
cutoff excluding a pruned checkpoint may require a surviving device/archive; it never resets
trust to empty. State caps pause rather than discard safety evidence. Root/docs AGENTS.md are
intentionally unchanged: documentation ownership and verification workflow did not change.
All runtime safety and mutation/revert proof remain **unproven**; this docs revision authorises
no code, launch, merge or deployment. The coordinator runs council round 13 first.

## Council round 13 findings and where they are fixed

Round 13 (5 Dec 2026) reviewed `b86726d6`: Claude Opus 5.5 **7/10** (no High), Daybreak Blue
**5/10**, Gemini 4 Neon **7/10**. All three confirm round 12's three classes closed or nearly
so. One High class remained: the last-wrap guard protected only versions in the named
prefixes. Each finding is fixed once in its owning rule, under the owner's "simplify" ruling.

**Audit before edits, against `b86726d6`.** Every finding holds:

- **Gemini H1 / Daybreak H1 (High), Opus L3:** item 4's guard said protected versions come
  from the named prefixes, "never later versions or wraps", and custody anchors were `no`
  heads outside the compare-and-set. Path A (ended A1's r2 on parent r1, the named head, so
  Rule 1 and the guard apply) deletes the only path to Alice's post-cutoff v2; Path B (a
  stale anchor) does the same to versions that predate it. Opus L3 is Path B's stale half.
- **Opus M1 / Gemini M2:** item 4 never said which authority an ending ends. A re-approval
  names G heads `yes`, so later rotations through the new tuple read as post-cutoff; the
  own-chain rule refused EE6's `confirm` handover signed after the last grant `revoke`.
- **Daybreak H2 / Gemini M1.2 (rated Medium):** `contact` keyed one identity to one bundle
  anchor; two bundles under one identity collided, and `contact-choice` could clear the block
  without naming a bundle head.
- **Gemini M1, Opus L1:** `org-root-pin` held one value; the `tombstone`, evidence-reference
  and `authority heads` joins and the `tombstone hash` were undefined; the `contact-choice`
  join and when a block is active were unstated.
- **Opus M3:** "at that delta's position" didn't say which device chain proves sender
  membership, so readers with different revocations computed different tombstones.
- **Opus M4 / Gemini M3.2:** custody anchors on non-admin identity-changing bundles named
  heads that EE13 serves only to admins.
- **Gemini M3.1/M3.3:** roster endings named every calendar the group ever held; personal
  calendars granted to groups conflicted with EE13 withholding personal graphs from admins.
- **Opus M2:** accepted IDs and whole-event entries never retired, so a heavy organiser hit
  the caps; an unverified-only account had no checkpoint at the epoch limit.
- **Gemini M4, Opus L2:** `head` evidence held full ancestry past the 1 MiB item cap; a 1 MiB
  pending completion couldn't fit a 1 MiB delta.
- **Gemini L1:** the Signed records refused list omitted post-cutoff and void-authority
  checkpoints.

| Round 13 finding | Fix | Planned proof |
|---|---|---|
| Gemini H1, Daybreak H1, Opus L3 | Item 4: protected versions are every accepted non-Rule-2 version up to the current key-version head, except versions relying on the removal; coverage counts only verified wraps from accepted non-Rule-2 records; refuse and delete nothing on any loss. Custody anchors are a floor, not a ceiling, and not an authority boundary. Grant/roster `re-anchor` records carry `guard heads` | P1 Path A, Path B, an allowed removal, late-learned version, stale `re-anchor` |
| Opus M1, Gemini M2 | Item 4: an ending ends one tuple; later tuples and EE6 handover authority are judged under their own authority; handover authority ends only at a roster ending or a new holder. EE6 and EE9(2) agree | P1 re-approved member rotates cleanly; `confirm` handover after the revoke's cutoff |
| Daybreak H2, Gemini M1.2 | Item 3 and namespace table: bundle heads are a set per identity candidate, in the block root and checkpoint; a confirmation resolves identity conflicts only | P1 same-identity bundle fork stays blocked until a successor names every head |
| Gemini M1, Opus L1 | `org-root-pin` candidate set and `org-root-choice`; tombstone, evidence and authority-head joins; tombstone hash; choice join and active-block rule | P1 namespace and join vectors in every merge order |
| Opus M3 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus M4, Gemini M3.2 | Custody anchors only on admin-authority endings | P1 admin-cutoff custody vector, non-admin bundle carries none |
| Gemini M3.1, M3.3 | Roster endings name calendars G currently holds or holds live handover authority for (item 4, EE13, EE21); under `admin-signed` a personal calendar is never granted to a group | P1 roster cutoff scope; P4 refused personal-to-group grant |
| Opus M2 | Accepted (owner, 5 Dec): rule deleted | none |
| Gemini M4, Opus L2 | `head` evidence is the head record only, ancestry from the synced store; pending content is a separate sealed object referenced by hash | P1 long chain and 1 MiB pending completion |
| Gemini L1 | Refused list names post-cutoff and void-authority checkpoints | existing P1 checkpoint refusal |
| Owner, 5 Dec | Android is its own calendar client with no system-provider sync (Summary, EE11, EE16, Residual risks, What this costs, P7); new "Outside calendars" section (refresh, backoff, sealing, errors, disclosure, cross-references, no two-way sync) | P6 feed replacement and failing-feed vectors; P7 no provider writes |
| Header | Rounds 1–13 revised; council round 14 reviews this revision | Review status agrees |

Round 12's prefix-bounded protected set and custody-as-selector wording are superseded, not
additional active rules. Root/docs AGENTS.md are intentionally unchanged: documentation
ownership and verification workflow did not change. All runtime safety and mutation/revert
proof remain **unproven**; this docs revision authorises no code, launch, merge or
deployment. The coordinator runs council round 14 first.

## Council round 14 findings and where they are fixed

Round 14 (5 Dec 2026) reviewed `7a04de41`: Claude Opus 5.5 **6/10**, Gemini 4 Neon **7/10**
(Daybreak Blue was out of quota). Two High classes: ledger retirement let the server replay
old signed invitations, and the cross-chain last-wrap guard gave readers different verdicts.
The guard had produced a High in rounds 11, 12, 13 and 14, so this revision removes the reason
it exists instead of scoping it again (the owner's "simplify" ruling).

**Audit before edits, against `7a04de41`.** Every finding holds:

- **Neon H1 (High) = Opus N2:** the guard counted every accepted version up to the current
  head across chains. Neon's lifecycle 1 holds as the coordinator checked: cv2 names grant
  head gr1 and an empty roster head, so it isn't excluded, and a replaying reader re-fails
  r2 and re-admits Alice. Lifecycle 2 (`guard heads` go stale on any later rotation) and 3
  (re-evaluation against G2's emptied roster) hold too, as do Opus N2's later joiner and its
  cross-chain ordering point (a grant head and a roster re-anchor share no order).
- **Opus N3:** item 4 said "a chain none names keeps nothing", and round 13 narrowed roster
  endings to calendars G currently holds, so Bob's v5 on C went to Rule 2 after gr4 lowered G.
- **Opus N4:** `POST /api/subscriptions` takes a plaintext Name and the server creates the
  calendar (`internal/api/subscriptions.go:78-97` at `dce10cd`), with no client record #1, and
  the route wasn't on EE1's allowlist; "read-only for everyone" left nobody to share or rotate.
- **Opus N5:** EE21 refuses new personal-to-group grants under `admin-signed`, but a `policy`
  switch from `confirm` left existing ones with roster endings admins couldn't name.
- **Neon M1:** the candidate-set root included bundle heads, so a linear bundle extension
  changed the root and re-blocked a confirmed contact; choice joins "by agreement" had no
  inactive rule for a resolved fork block and weren't associative.
- **Lows:** Opus L1 (a duplicated sentence), Opus L2 and Neon L1 (feed wording: the server
  reads feeds, `KY_ENCRYPTION_KEY` opens the sealed links, and the stolen row's columns), Opus
  L3 (the PR title), Neon L2 (no tie-breaker for equal CANCEL pairs; the pending row's
  account key version unstated).

**B, evaluated first: can removals stop deleting wraps?** Yes. A wrap is to the removed
holder's own key, which that holder could always have copied while a member, so deleting it
protects no confidentiality the threat model claims ("a malicious member reads what they could
read while a member"). Against a malicious server, deletion is also unenforceable: it may keep
the bytes. Deletion's only effect was the data-loss path the guard existed to stop. The
narrowing table ("only narrow, never widen, never destroy") holds better without it: a
removal now narrows access and destroys nothing. No concrete reason for deletion was found, so
the guard, `guard heads`, the staleness rule and custody anchors are deleted, not scoped.
Removing a holder still ends its access at once (the server stops serving it) and rotates
every chain it held (EE9(2)), so it reads nothing new.

| Round 14 finding | Fix | Planned proof |
|---|---|---|
| Neon H1, Opus N2 | Item 4 "Removals keep custody": no grant or roster removal, changed entry or `re-anchor` deletes a wrap; it ends future authority and serving, and the wraps stay as former custody. A removal applies by authority alone. The last-wrap guard, `guard heads`, staleness and custody anchors are deleted (items 3–4, EE6, EE13, Signed records, Threat model, Residual risks); admins are served only the key-version records their cutoffs name | P1 "removals keep custody" and "no removal resurrects or strands" (Neon's three lifecycles, Opus N2(a)'s later joiner); P3 admin fetch narrowed |
| Opus N1, Neon M2 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus N3 | Item 4: a route an earlier effective cutoff ended stays bounded by it; a later ending of another tuple needn't name that chain | P1 roster cutoff scope, extended: Bob's v5 keeps its trust |
| Opus N4 | Outside calendars: client-created calendar (owner-signed `create`, sealed name); hosted subscription routes take only the ID and URL and are on EE1's allowlist; read-only covers content, and the owner shares and rotates | P6 hosted subscribe |
| Opus N5 | EE22: a `policy` to `admin-signed` is refused while a personal calendar is granted to a group; a member's client seeing one committed halts as for a fork | P4 refused policy switch |
| Neon M1 | Item 3 and namespace table: the candidate-set root keys on identity only; a same-identity fork block is active while the active candidate holds two or more bundle heads and clears when a successor collapses them; `contact-choice` and `org-root-choice` are union sets | P1 same-identity fork and pin-join vectors, linear extension keeps a confirmation |
| Opus L1 | Duplicated sentence removed | none (text) |
| Opus L2, Neon L1 | Outside calendars disclosure, Threat model, Residual risks: the server reads feeds, `KY_ENCRYPTION_KEY` opens the links, the stolen row's columns are listed | none (text) |
| Neon L2 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus L3 | PR title reads "rounds 1 to 14" | none (PR) |
| KyCalendar PR #277 (sorrel) | P8 names the hosted startup gate it removes (`sealedModeComplete`) | none (text) |
| Header | Rounds 1–14 revised; council round 15 reviews this revision | Review status agrees |

The round 13 guard, its protected-version rule and its custody anchors, and the round 12
custody-anchor rule, are superseded, not additional active rules. Root and docs AGENTS.md
are intentionally unchanged. All runtime safety and mutation/revert proof remain
**unproven**; this docs revision authorises no code, launch, merge or deployment. The
coordinator runs council round 15 first.

## Council round 15 findings and where they are fixed

Round 15 (5 Dec 2026) reviewed `6fafb463`: Claude Opus 5.5 **6/10**, Gemini 4 Neon **7/10**.
Both reviewers independently found the same two High classes: the round 14 `retired` floor
could be got around, and a group refilled after its roster emptied (reachable once the guard
was deleted) got history and authority. The owner accepted the guard deletion on 5 Dec, so it
stays. Following the owner's "simplify" ruling, each fix removes a branch, not adds a case.

**Audit before edits, against `6fafb463`.** Every finding holds:

- **Opus N2 (High), Neon H1 (High):** EE21 accepted any non-self-signed `add` after an empty
  roster and checked it only relative to the calendar being wrapped. Under `confirm`, puppet
  P1 adds P2, P2 re-adds Alice, who is served her former wraps and later wraps G's history
  to the puppets (Opus); and G still holds `manager` on C, so a puppet signs grants or
  rotations on C that honest holders follow (Neon).
- **Opus N4:** `contact-choice` was a union with `clear`, not a semilattice: a parent that
  never saw a clear brings the cleared choice back at a merge.
- **Neon M2:** EE22's halt covered only `policy` (not `genesis` or `re-root`), blocked a
  personal owner's own `revoke`, and latched at the record's historical position.
- **Neon M3:** after a re-add, custody can be split so that no holder has every version;
  "wraps every version the chain holds" can't be met, and one pending row per share hides
  the missing versions.
- **Lows:** Opus L1 (a calendar emptied by a revoked device has no re-add signer but an
  admin, unnamed in Residual risks), Opus L3 (P8 should say `sealedModeComplete` is added by
  PR #277), and the PR title.

**B: is "an emptied roster is closed for good" safe for honest flows?** Yes. The only
signers the old refill branch accepted under `confirm` were any non-self account, which is
exactly the puppet path. EE6's handover reads the former group's roster at a named head and
needs no refill; a fresh grant from C's authority now goes to a new group, whose record #1
carries no history or grants. The cost is availability only (Residual risks), so the
reviewers' narrower fix isn't needed. Closing the roster also closes Neon H1: a refused `add`
makes no member, so the puppets have no role on C to sign with.

| Round 15 finding | Fix | Planned proof |
|---|---|---|
| Opus N1, Neon H2, Opus N3, Opus L2, Neon M1 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus N2, Neon H1 | EE21: an emptied roster is closed for good; only an admin under the pinned org root adds to it again, and a team makes a new group instead. The "`add` after an empty roster" branches and their display text are deleted (EE21, Chain core item 3) | P4 closed group: puppet refill, re-added former member, puppets read and sign nothing on C |
| Opus N4 | Item 3 and namespace table: `contact-choice` and `org-root-choice` are observed-remove sets of tags; a clear names the tag it removes; the ACI claim now matches | P1 clear-to-empty fork vector |
| Neon M2 | EE22: any `policy`, `genesis` or `re-root` from `confirm` to `admin-signed`; the halt pauses only org-root-dependent grant and roster signing, never an owner's own `revoke`, and clears once no such grant is live | P4 refused policy switch, extended |
| Neon M3 | EE6, Sharing steps 3–4, EE4: a share wraps every version the wrapper holds that the target lacks (restored former wraps count); pending shares are per version | P4 split custody |
| Opus L1 | Residual risks: an emptied group or calendar waits for an admin | none (text) |
| Opus L3 | P8: `sealedModeComplete` "added by PR #277" | none (text) |
| PR title | "rounds 1 to 15" | none (PR) |
| Header | Rounds 1–15 revised; council round 16 reviews this revision | Review status agrees |

The round 14 per-entry expiry clear and its UID-only floor condition, and the round 7 refill
rule (an `add` after an empty roster checked relative to C), are superseded, not additional
active rules. Root and docs AGENTS.md are intentionally unchanged. All runtime safety and
mutation/revert proof remain **unproven**; this docs revision authorises no code, launch,
merge or deployment. The coordinator runs council round 16 first.

## Council round 16 findings and where they are fixed

Round 16 (5 Dec 2026) reviewed `285538d6`: Claude Opus 5.5 **8/10** with no Critical or High,
Gemini 4 Neon **7/10** with two Highs. The coordinator audited both Highs against the text and
both hold. The owner's decisions stand: the guard deletion, and the closed roster of round 15.
Following the owner's "simplify" ruling, each fix removes a condition rather than adds a case.

**Audit before edits, against `285538d6`.** Every finding holds:

- **Neon F2 (High):** a `grant` to a group could name an empty roster head, and EE21 checked
  G's bootstrap relative to C only for wraps. A puppet's record #1 `add(P2)` then made P2 a
  member of G, which holds `manager` on C, and P2's grant of C to itself was followed.
  Choosing only (b), a non-empty named head, still left no rule for a later joiner served a
  substitute roster that never reaches that head, so (a) is applied too: it is one clause.
- **Opus N4, Neon F6 (M-E):** "lacks" counted wraps to keys the target can no longer reach.
- **Opus N5 (M-F):** EE21, P4 and item 3 disagreed on whether an admin's `add` reopens a group.
- **Lows:** Opus L1/Neon F5 (choice tags not unique, clear value, checkpoint tag bytes),
  Opus L5 (a closed forked roster), Opus L7/Neon (`migrations.go` lines +4); Opus L2, L3 and
  L6 were in the replay class.

| Round 16 finding | Fix | Planned proof |
|---|---|---|
| Neon F1, Opus L4 | Accepted (owner, 5 Dec): rule deleted | none |
| Neon F2 | Action table: a group-target grant always names a non-empty roster head ("empty only with no roster record" deleted). EE21: G counts on C, for wraps and for every authority (grant, revoke, handover, share, rotate), only from an admin-signed record #1 or one at or before that head | P4 grant to a group with no roster |
| Opus N1 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus N2 | Accepted (owner, 5 Dec): rule deleted | none |
| Neon F3 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus N3, Neon F4 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus N4, Neon F6 | Sharing step 3 defines "lacks" by reachable wraps; EE6's handover and EE9(2) use it | P4 unreachable former wraps |
| Opus N5 | EE21: an admin's `add` reopens a closed group until it empties again, and is named as a group-key distribution signer; item 3 and P4 agree | P4 closed group, extended |
| Opus L1, Neon F5 | Observed state root is the computed parent state's root; a choice clear's value is a sorted tag list; checkpoints keep removed tags as hashes | P1 clear-to-empty fork vector |
| Opus L2 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus L3 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus L5 | Residual risks: a forked roster whose removals end every member is replaced by a new group | none (text) |
| Opus L6 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus L7, Neon | `migrations.go` 712, 748, 754, 755 at `origin/main` `f033580` | none (text) |
| PR title, header | "rounds 1 to 16"; council round 17 reviews this revision | Review status agrees |

The round 15 floor condition ("no live signed-part entry", "unsigned entries never count") and
"a UID with only unsigned entries never retires" are superseded, not additional active rules.
Root and docs AGENTS.md are intentionally unchanged. All runtime safety and mutation/revert
proof remain **unproven**; this docs revision authorises no code, launch, merge or deployment.
The coordinator runs council round 17 first.

## Council round 17 findings and where they are fixed

Round 17 (5 Dec 2026) reviewed `479fd789`: Claude Opus 5.5 **8/10** with no Critical or High,
Gemini 4 Neon **8/10** with one High. The coordinator audited the High against the text and it
holds. Both reviewers found round 16's two Highs closed. The owner's decisions stand: the guard
deletion, the closed roster and the unconditional floor. Under the owner's "simplify" ruling,
each fix changes a number or a key, or deletes a clause.

**Audit before edits, against `479fd789`.** Every finding holds:

- **Opus M-3:** under `confirm`, an admin's reopening `add` of a group that holds a personal
  calendar kept G counting on it, so the owner's client wrapped C to an admin-chosen member,
  against EE21's personal-to-group rule and "Org admins get no key to members' content".
- **Lows:** Opus L-3 (the admin-signed record #1 disjunct now only admits a substitute roster),
  Neon L1 (choice evidence "may drop"; "a tag" against a tag list), Neon L3 (two wordings);
  Opus L-1, L-2 and Neon L2 were in the replay class.
- **PR security review (P2) at `b7bc1719`, on unchanged EE14 text:** KyPost checked only the
  booker iMIP's headers and scheduling fields, so a visitor, and later the manage-link holder,
  chose the body, `DESCRIPTION`, `URL`, `ATTACH` and extra parts of host-signed mail.

| Round 17 finding | Fix | Planned proof |
|---|---|---|
| Neon F1 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus M-1, Neon F3 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus M-2, Neon F2 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus M-3 | EE21: for a personal C, an admin's reopening `add` after the head C's grant names leaves G pending for C until the owner grants again | P4 closed group, personal calendar |
| Opus L-1, L-2 | Accepted (owner, 5 Dec): rule deleted | none |
| Opus L-3 | EE21: G counts on C only if the head C's grant names lies in G's roster chain; the admin-signed record #1 disjunct is deleted | P4 grant to a group with no roster, extended |
| Neon L1 | Checkpoints: removed tags' `choice` evidence drops; Chain core item 3: a clear names the tags it removes | P1 namespace vectors |
| Neon L2 | Accepted (owner, 5 Dec): rule deleted | none |
| Neon L3 | EE21: a group key is distributed only under a roster record valid under its signing rules; Sharing step 3: a group lacks a version unless a current member holds a reachable wrap of it | none (text) |
| PR security review P2 | EE14: the browser seals only `bind(name, note, manage link)` to KyPost, which renders booking, reschedule and cancel mail from a fixed template and refuses anything else; P6 and the KyPost dependency agree | P6 KyPost template-only booking mail |
| PR title, header | "rounds 1 to 17"; council round 18 reviews this revision | Review status agrees |

Round 16's floor value (the highest recorded DTSTAMP), its 16,384 unsigned-only UID rule, and
EE21's admin-signed record #1 disjunct are superseded, not additional active rules. Root and
docs AGENTS.md are intentionally unchanged. All runtime safety and mutation/revert proof remain
**unproven**; this docs revision authorises no code, launch, merge or deployment. The
coordinator runs council round 18 first.

## Council round 18 findings and where they are fixed

Round 18 (5 Dec 2026) reviewed `3592d271`: Claude Opus 5.5 **8/10** with one High, Gemini 4
Neon **9/10** with no Critical or High. Neon found Opus's High too and rated it Medium; the
coordinator audited it against the text, and it is High because it reopens round 17's H-1.
Both reviewers found round 17's fixes and the earlier rounds' classes holding. The owner's
decisions stand: the guard deletion, the closed roster and the unconditional floor. Under the
owner's "simplify" ruling, each fix adds a condition or a sentence, or deletes a mechanism.

**Audit before edits, against `3592d271`.** Every finding holds:

- **Lows:** L-2 (EE14 still said "the iMIP", and the payload wasn't bound to its booking), L-3
  ("the tag"; its `retire` half and L-1 were in the replay class).

| Round 18 finding | Fix | Planned proof |
|---|---|---|
| H-1 | Accepted (owner, 5 Dec): rule deleted | none |
| M-1 | Accepted (owner, 5 Dec): rule deleted | none |
| M-2 | Accepted (owner, 5 Dec): rule deleted | none |
| M-3 | Accepted (owner, 5 Dec): rule deleted | none |
| M-4 | Accepted (owner, 5 Dec): rule deleted | none |
| M-5 | Accepted (owner, 5 Dec): rule deleted | none |
| M-6 | Accepted (owner, 5 Dec): rule deleted | none |
| L-1 | Accepted (owner, 5 Dec): rule deleted | none |
| L-2 | EE14: the payload is `bind(UID, name, note, manage link)` under `kycalendar/e2ee/v2/booking-mail`; KyPost checks the UID, the manage URL prefix and the access-token hash against the booking, and `guest_link` against the cell's room-URL format | P6 KyPost template-only booking mail, extended |
| L-3 | `retire` half accepted (owner, 5 Dec): rule deleted; Chain core item 3 "the tags" stays | P1 namespace vectors |
| PR title, header | "rounds 1 to 18"; council round 19 reviews this revision | Review status agrees |

Round 17's writer clear of unsigned parts by receipt order is superseded, not an additional
active rule. Root and docs AGENTS.md are intentionally unchanged. All runtime safety and
mutation/revert proof remain **unproven**; this docs revision authorises no code, launch,
merge or deployment. The coordinator runs council round 19 first.

## Owner decision 5 Dec: replay accepted; what was deleted

After council round 18 the owner decided (5 Dec 2026, ~20:45 UTC): "Replay Accepted as a risk.
It is a calendar appointment. It is annoying but not a loss of data if a server can put a
meeting back on someone's calendar. Having a deleted appointment added back to a person's
calendar is not a high." A malicious server may now replay old signed invitations or replies,
bring back a cancelled or deleted appointment, roll an event back to an older signed version,
and withhold, delay, reorder or suppress scheduling messages (Residual risks). Confidentiality,
forgery, authority and data loss stay in scope, unchanged. In their place, a client orders
scheduling messages by RFC 5546's (`SEQUENCE`, `DTSTAMP`) rule, kept in each event copy's
sealed scheduling state (EE8).

**Audit before deleting, against `fed410a1`.** Each item was checked for a second job; where it
had one, that part stays:

- **`ledger-calendar`** also kept the server from choosing which owned calendar an invitation
  folds into, a confidentiality rule (round 6 Gemini H1, round 7 Gemini M2). It stays as the
  pin store's `event-calendar` entry, set only by a verified client's explicit choice and
  cleared when the copy leaves that calendar or is deleted. Nothing about ordering is in it.
- **`pending-completion`** also held the content for an unenrolled recipient. That content is
  the organizer's own copy of the event, sealed under the calendar key, so the entry and its
  separately sealed object go, and the copy's scheduling state lists the skeleton-only messages
  awaiting completion. The server can't write the copy, but an unverified web session and the
  calendar's co-holders can (corrected in round 19, H-2), so that list authorises nothing:
  only the device that sent a message completes it, from its own local record, while the
  copy's content, skeleton and pair match (round 20 H-1); everything else is sent as a new
  message after the user's approval in a verified client (round 5 Opus M3, round 6 Daybreak M1;
  round 21 H-1).
- **Signed versus unsigned parts** also stopped an unsigned message from blocking or changing
  a signed one (round 3 Daybreak H3, Opus N7), a forgery rule. It stays, on the copy: the
  signed and the unsigned pair are kept apart.
- **The authorised-signer checks and completions** are forgery rules (round 2 Opus M4, Gemini
  N9; round 3 Daybreak H4, Gemini L3; round 4 Opus M3). They stay in EE8.
- **A new inbox key at a recovery with no verified device left** also comes from EE9(1) and
  EE18, because a lost device holds the old inbox key, a confidentiality rule. Only EE8's
  ledger reason for it goes.
- **Epochs and checkpoints** also bound the pin store, which holds key pins and blocks, not
  scheduling. They stay for the pin store only.
- **Everything else below had no other job.** The never-lower `DTSTAMP` rule had one honest
  use, a device with a slow clock; one clause on the copy keeps it (EE8), with no synced `sent` entry.

| Deleted rule | Findings it closed, now accepted (owner) |
|---|---|
| The synced, signed scheduling ledger: the `ledger` chain kind, record type, unsigned form and HPKE info, the `pair`, `accepted`, `tombstone`, `reply-pair` and `reply-accepted` namespaces, `message` evidence, the ledger joins, and "after a `CANCEL` no equal or lower pair revives the event" across devices and folds | round 4 Opus H2; round 9 Daybreak H1 (ledger half); round 10 Opus N1 / Gemini H3 (ledger half), Gemini L3; round 11 Opus N8 / Gemini L1; round 13 Gemini M1 / Opus L1 (tombstone joins); round 14 Neon L2 (tombstone tie-break) |
| Ledger evidence judged at the delta's position, and sender membership for it | round 12 Opus N4/N8, Gemini H4; round 13 Opus M3 |
| Ledger epochs and checkpoints, accepted-ID pruning, the unverified-only unsigned checkpoint | round 12 Daybreak M1 / Opus N7 (ledger half); round 13 Opus M2, Gemini M4 / Opus L2 (pending-completion half) |
| Entry expiry, its `expiry` evidence and time observation, retirement (`retire`), the `retired` floor and its 180- and 185-day margins | round 11 Opus N2/N5 (tombstone expiry); round 12 Opus N9; round 14 Opus N1, Neon M2; round 15 Opus N1, Neon H2, Opus N3, Opus L2, Neon M1; round 16 Neon F1, Opus L4, Neon F3, Opus L2, Opus L3; round 17 Neon F1, Neon L2; round 18 H-1, M-1, M-3, M-5, L-1, L-3 (`retire` half) |
| The ledger's `sent` entry, the never-lower rule's `sent` source and the 24-hour future bound | round 16 Opus N1, Opus N3 / Neon F4, Opus L6; round 17 Opus M-2 / Neon F2, Opus L-1, L-2 |
| The unsigned-part caps | round 16 Opus N2; round 17 Opus M-1 / Neon F3; round 18 M-2 |
| A completion sent as a new message after 180 days | round 18 M-4 |
| The ledger head in the SAS exchange; the recovery queue; a new inbox key "because the ledger can't be trusted" | round 2 item 9 (Daybreak N5); round 3 item 9 (Daybreak H5), Gemini L2 (queue half) |
| The residual "a verified sender can fill the signed ledger part" | round 18 M-6 |

Round 16 Opus L1 / Neon F5 and round 17 Neon L1 concern pin choices and stay. Sections for
rounds 1 to 18 are history: where they name a rule above, it is deleted, not active. The P1, P2
and P5 vectors that tested only these rules are deleted, and the rest are rewritten for the
copy's pair. The spec was 3,349 lines at `fed410a1` and is 3,143 lines after this revision.
Root and docs AGENTS.md are intentionally unchanged. All runtime safety and mutation/revert
proof remain **unproven**; this docs revision authorises no code, launch, merge or deployment.
The coordinator runs council round 19 first.

## Council round 19 findings and where they are fixed

Round 19 (5 Dec 2026) reviewed `702c467c`: Claude Opus 5.5 **7/10** with one High, Gemini 4
Neon **7/10** with two Highs. Both confirm the replay machinery is gone from the normative text,
P1 to P8 and the migration, and that the four kept rules (`event-calendar`, the organizer's own
copy, the pin-store epochs and checkpoints, the never-lower clause) are right. The deletion left
two holes outside the replay class. The owner's replay decision stands: no ledger, floor,
tombstone, expiry or cap comes back.

**Audit before edits, against `702c467c`.** Every finding holds against the text:

- **H-1 (Opus N1 = Neon H-2).** EE8 checked a signer only against the `ORGANIZER` the incoming
  skeleton names, which the server writes, and the copy's state had no organizer in its key, so
  Mallory's signed `REQUEST` with Alice's UID and a higher `SEQUENCE` took over Bob's copy.
  Today's server refuses this (`Scheduler.find`, `internal/davbackend/scheduling.go:360`, at
  `origin/main` `6b6fd49`); the spec must too.
- **H-2 (Neon H-1).** The audit above said the server can't write the organizer's copy, but an
  unverified web session and the calendar's co-holders can, and the `awaiting` list can't say
  who sent a message, so "any verified device completes without asking" let web code get a
  device signature without the user (EE18).
- **Mediums and Lows:** each is a sentence or a deletion, as the table says.

| Round 19 finding | Fix | Planned proof |
|---|---|---|
| H-1 | EE8: a message applies to an existing copy only if its `ORGANIZER` equals the copy's sealed base's, else it is refused as `uid_taken` and alerts; a `REPLY` applies only if its attendee is already in the base. EE4(6): an envelope never explains a change of `ORGANIZER`, and a `REPLY` never adds an `ATTENDEE`. Threat model agrees | P1 scheduling authorization: Mallory's `REQUEST`, a non-attendee's `REPLY` |
| H-2 | EE8: only the verified device that sent a skeleton-only message completes it without asking, from its own local record, while the copy's content matches; every other case needs the user's approval of content and skeleton in a verified client; `awaiting` authorises nothing. EE23 and P5 lose "any verified device … without asking"; the audit above is corrected | P5 skeleton-only completion vectors |
| M-1 | EE23: filed as the copy's signed or unsigned state, by its signature | P5 unenrolled filing vector |
| M-2 | EE4(5): "64 KiB and" deleted; the header is capped by the object size limit, and no state is dropped to fit | P1 header-size vector |
| M-3 | EE8: the scheduling state's fields and `bind` order; `sent` is the attendee's own last reply on an attendee's copy | P1 ordering and `bind` vectors |
| M-4 | Launch trust: a recovery with no verified device left restores `event-calendar` and `default-calendar` as unset | P2 pin store |
| L-1 | EE23: "sends it as a new message (EE8)" | P5 |
| L-2 | Chain core item 4: "judged again" covers chain records; envelopes and replies are refused only if first received after the revocation (EE9(1)) | none (wording) |
| L-3 | EE18: a device-less recovery also makes a new inbox key version | none (wording; EE9(1) already did) |
| L-4 | EE8: the `REPLY` branch of completion authority is deleted; a web session's reply stays unsigned until the user answers again from a verified client | P1 completion by account |
| L-5 | "state and root" (`pins` only); `event-calendar` cleared when the copy is deleted; external organizers keyed by `mailto:` and the normalized address; P1 pin deltas cover `event-calendar`; a signed completion sets the signed pair only when the copy has no higher one | P1 pin deltas, completion by account |
| PR title, header | "rounds 1 to 19"; council round 20 reviews this revision | Review status agrees |

No new record type, signature format or synced state. Root and docs AGENTS.md are intentionally
unchanged. All runtime safety and mutation/revert proof remain **unproven**; this docs revision
authorises no code, launch, merge or deployment. The coordinator runs council round 20 first.

## Council round 20 findings and where they are fixed

Round 20 (5 Dec 2026) reviewed `38905992`: Claude Opus 5.5 **7/10** with one High, Gemini 4
Neon **8/10** with no Critical or High. Both confirm every round 19 finding is fixed, no replay
reference is left in the normative text, and the earlier defences hold. The owner's replay
decision stands.

**Audit before edits, against `38905992`.** Every finding holds against the text:

- **H-1 (Opus N1 = Neon M-2, rated High by the coordinator as round 19's H-2 class).** EE23's
  "moved past that message's pair" branch sent the copy's current content as a new signed
  message with no prompt, and P5 described it as automatic. Web code or a co-holder could
  rewrite the copy and raise its pair, and the next verified device would sign their version to
  the recipient. EE8's "content still matches" also left out the skeleton and the pair.
- **M-1 (Opus N2 + Neon M-1).** "Once" and "a second completion" defined no state change; a
  repeated completion is the organizer's own signed message, inside the accepted replay class.
  `replies` entries claimed fields a reply doesn't carry.
- **M-2 (Neon M-3).** A device-less recovery unset the two pins locally only, so a later device
  replaying `pins` restored them.
- **Lows:** each is a few words, as the table says.

| Round 20 finding | Fix | Planned proof |
|---|---|---|
| H-1 | EE8: the sending device completes without asking only while the copy's content, skeleton and pair still match; a changed skeleton or a moved pair needs the user's approval. EE23: the "moved past" branch sends a new message only after the user approves the copy's current content and skeleton in a verified client. P5 agrees | P5: content or a skeleton a web session or co-holder wrote after the skeleton-only message is never sent signed without approval |
| M-1 | EE8: "once" deleted; `replies` holds `bind(SEQUENCE, DTSTAMP)` pairs; an attendee's `sent` has an empty message ID and skeleton hash. P5: "a second completion or" deleted | P1 `bind` vectors |
| M-2 | Launch trust: the recovery's `pins` delta clears the restored `event-calendar` and `default-calendar` entries | P2 pin store |
| L-1 | EE8: `ORGANIZER` equality is of addresses normalized for account lookup (EE4(6)), against the same component in the copy's base; a `REPLY`'s attendee is checked in that `RECURRENCE-ID`'s component | P1 scheduling authorization |
| L-2 | Deletion table: "The ledger's `sent` entry" | none (wording) |
| L-3 | EE4(5): a fold or edit that would exceed the object size limit is refused and alerts; the inbox part stays | P1 base container vector |
| L-4 | EE8 rationale: "never block a signed one through ordering" | none (wording) |
| PR title, header | "rounds 1 to 20"; council round 21 reviews this revision | Review status agrees |

No new record type, signature format or synced state. Root and docs AGENTS.md are intentionally
unchanged. All runtime safety and mutation/revert proof remain **unproven**; this docs revision
authorises no code, launch, merge or deployment. The coordinator runs council round 21 first.

## Council round 21 findings and where they are fixed

Round 21 (6 Dec 2026) reviewed `9b25491c`: Claude Opus 5.5 **7/10** with one High, Gemini 4
Neon **9/10** with no Critical or High. Both confirm every round 20 finding and both round 19
Highs are fixed. The owner's replay decision stands.

**Audit before edits, against `9b25491c`.** Every finding holds against the text:

- **H-1 (Opus N1).** On the approval path a device signed a completion binding the pending
  skeleton hash from `awaiting`, which holds only `bind(recipient account, message ID, skeleton
  hash)`. Web code could send Bob an unsigned S' (an extra attendee, a huge `SEQUENCE`), list
  H(S'), and have the device sign it after the user approved S. The fix deletes the path: only
  the sending device completes; every other case is a new message after approval. This ends the
  completion series (round 19 H-2, round 20 H-1, round 21 H-1).
- **M-1 (Opus N2 = Neon F1).** "The same component in the copy's base" has none for a new
  override, so honest instance changes and instance replies were refused.
- **Lows:** each is a few words, as the table says.

| Round 21 finding | Fix | Planned proof |
|---|---|---|
| H-1 | EE8: only the sending device completes; in every other case the client sends a new message after the user approves the copy's current content and skeleton; a completion names a signed skeleton-only message, and "a signed completion of an unsigned skeleton-only message sets the signed pair" is deleted. EE23, P5 and the deletion audit agree | P1: S' never becomes signed; P5: laptop's invitation re-sent from the phone as a new message |
| M-1 | EE8: `ORGANIZER` equals the copy's (one per object, `itip.Organizer`); a `REPLY`'s attendee is in that `RECURRENCE-ID`'s component, or the master's when there is no override | P1 scheduling authorization: new override, instance reply |
| L-1 | EE8: the skeleton hash is the SHA-256 of the envelope's readable skeleton bytes as sent | P1 envelope AAD vector |
| L-2 | EE8: `sent`'s message ID is always empty; an attendee's reply's skeleton hash is empty too | P1 `bind` vectors |
| L-3 | P1: "and a header over its cap is refused" deleted | none (wording) |
| PR title, header | "rounds 1 to 21"; council round 22 reviews this revision | Review status agrees |

No new record type, signature format or synced state, and no field is added to `awaiting`.
Root and docs AGENTS.md are intentionally unchanged. All runtime safety and mutation/revert
proof remain **unproven**; this docs revision authorises no code, launch, merge or deployment.
The coordinator runs council round 22 first.

## Council round 22 findings and where they are fixed

Round 22 (6 Dec 2026) reviewed `5e4ddc4a`: Claude Opus 5.5 **9/10** and Gemini 4 Neon **9/10**,
with no Critical or High. Both confirm round 21's H-1, M-1 and L-1 to L-3 are fixed, and the
round 19 and 20 Highs still hold. **Council closed: round 22 clean (Opus 9, Neon 9); P1 started
6 Dec.** There is no further council round.

**Audit before edits, against `5e4ddc4a`.** Every Low holds against the text: EE8 compared
against "the copy's `ORGANIZER`" without saying which part, and said nothing about an envelope
naming two organizers; `sent` carried a message ID and skeleton hash that were always empty;
two council-map rows still described a completion after approval; one P1 vector repeated
another; EE8 kept a clause about the unsigned message's claimed sender that no rule uses; and
"sends a new message" didn't say to whom.

| Round 22 finding | Fix | Planned proof |
|---|---|---|
| L-1 (Opus N-1) | EE8: the `ORGANIZER` of the copy's base; an envelope whose skeleton or content VEVENTs name more than one `ORGANIZER` is refused, as `itip.Validate` (`internal/itip/itip.go:534-539`) | P1: a message with a mixed-`ORGANIZER` override is refused |
| L-2 (Opus N-2) | EE8: `sent` is a pair, `bind(SEQUENCE, DTSTAMP)`, like `replies`; the "always empty" sentence is deleted | P1 `bind` vectors |
| L-3 (Opus N-3) | Council-map rows for Opus M3 and Daybreak M1 say a new message goes after the user confirms the copy's current content (round 21 H-1) | none (wording) |
| L-4 (Opus N-4) | P1: the claimed-sender `CANCEL` vector is kept, labelled as a regression; P5: "the copy's current content and skeleton" | none (wording) |
| L-5 (Neon L-1) | EE8: ", never merely the account an unsigned message claims as its sender" and its rationale clause deleted | none (wording) |
| L-6 (Neon L-2) | EE8: "it sends a new message to recipients the merged object still lists" | none (wording) |
| PR title, header | "rounds 1 to 22, clean"; council closed | Review status agrees |

No new record type, signature format or synced state. Root and docs AGENTS.md are intentionally
unchanged. All runtime safety and mutation/revert proof remain **unproven** until P1 builds it.

## PR security review of the final revision

The PR security review of `d6269bda` (6 Dec 2026) found one P2, audited against the text and
holding: migration bundle B1 named the server-known legacy account key, and only an unsigned
rule ("B1 is a migration anchor only") kept clients from wrapping to it. A contact first shown
B1 while the server withheld its successor would verify the identity, pin B1 and wrap or seal
to a key the server knew, beyond the accepted first-contact risk.

| Finding | Fix | Planned proof |
|---|---|---|
| P2: migration B1 is targetable | Migration steps 2 to 4: B1 is deleted; the account's first bundle names only the new account key, and the `previous-key` record names the legacy key's version and public key, against which the opening client checks the key it opens. Signed records' `previous-key` row and EE9(1) agree | P1: a `previous-key` row whose opened key differs from its signed older public key is refused; P8: no migrated bundle names the legacy key, and the skipped shared calendar opens through the row |

This adds one field to one record type and deletes the migration-anchor rule. No council round
follows (the coordinator's brief); the change is the reviewer's own second option.

## Review findings this design closes

From the 29 Nov hosted review. The IDs are the review's own, and each is closed when its phase's
tests pass.

| Finding | Closed by |
|---|---|
| C2 | EE1, EE2, EE11; P2, P3 |
| H4 | EE8, EE10; P5 |
| H5 | EE6, EE7, EE9, EE17, EE21; P4 |
| H6 | EE1; P3 |
| M1 | EE14; P6 |
| M4 | EE15; P6 |

In hosted mode this design also changes the shape of H9 (P8), M2 (EE8), M3 (EE13) and M10 (EE3).
Each still needs its own fix in any mode that keeps the at-rest path.

## Owner answers (29 Nov 2026)

The owner approved this spec and answered every question below.

| Q | Answer |
|---|---|
| Q1 | As recommended: attendee addresses stay readable. |
| Q2 | Plain iMIP at launch, with the sender notice (EE10). |
| Q3 | As recommended: feeds are fetched by the server, and disclosed. |
| Q4 | As recommended: `admin-signed` is the business default. |
| Q5 | As recommended: no org recovery key at launch. |
| Q6 | As recommended: write-through, read-only offline. |
| Q7 | The iOS app is not a launch blocker. Until it ships, the launch claim names the supported platforms and points iPhone users to the web app. |
| Q8 | As recommended: single-tenant keeps at-rest mode. |
| Q9 | As recommended: format v2. |
| Q10 | As recommended: `cmd/kycalendar-bridge` in this repo. |
| Q11 | As recommended: re-seal history off by default, offered per calendar. |
| Q12 | As recommended: "private times" calendars after launch, if customers ask. |

The questions and recommendations as put to the owner:

1. **Metadata contract: do attendee addresses stay readable?** Recommend yes. Sealing them would
   move resource answers, replies and internal delivery onto clients, and the mail system sees the
   addresses anyway. Display names, alarms and everything else listed in EE3 are sealed.
2. **External invitations: plain iMIP or a protected link?** Recommend plain iMIP at launch, with
   the sender notice (EE10). After launch, offer a per-event "protected invitation": a generic
   mail with a link whose key sits in the URL fragment, and a reply sealed back. It is less
   interoperable (no calendar app reads it), so it should not be the default.
3. **Feeds: fetched by the server, or by devices?** Recommend server-fetched and disclosed (EE15).
   Device-fetched feeds stop updating when no device is online, which breaks shared feeds.
   Revisit if customers subscribe to private feed URLs that carry secrets.
4. **Share policy default.** Recommend `admin-signed` as the business default (EE7), `confirm`
   available, and `server-roster` opt-in only, with its weaker claim. Personal and Couple plans have
   no rosters to sign, so only explicit shares apply. Later, KyIdentity could sign roster changes
   itself from an admin's device, which would remove the approval click in KyCalendar.
5. **An org recovery key for business plans?** Recommend no at launch, because it would be escrow.
   If the owner wants one later: opt-in per org, shown to every member, held offline by the org
   (Shamir shares, `ky-primitives/shamir`), never by Krotri.
6. **Bridge offline writes.** Recommend write-through with read-only offline for v1 (EE12).
   Queued offline writes need a second conflict model; build them when users ask.
7. **iPhone and iPad.** iOS has no public API to add a CalDAV-style account provider, and a
   background loopback server isn't allowed (unverified in detail). Recommend a KyCalendar iOS
   app with its own calendar UI that also mirrors into an EventKit calendar on the device, with
   background refresh as iOS allows. Until it ships, the launch claim names the supported
   platforms and points iPhone users to the web app. The owner asked: is the iOS app a launch
   blocker? (Answer: no.)
8. **Does single-tenant keep at-rest mode?** Recommend yes, named "encryption at rest" in its own
   docs, with E2EE also available. Hosted is E2EE only (EE1).
9. **Format v2 or extend v1?** Recommend v2 (EE4). Org binding and signed wraps change AADs, and
   v1's vectors must not change.
10. **Bridge packaging.** Recommend `cmd/kycalendar-bridge` in this repo (EE5, EE12), with a
    small tray or menu-bar shell. Merge it into a shared Krotri desktop agent with KyDrive's
    client only when that agent exists.
11. **Re-seal history on member removal?** Recommend off by default, and offered per calendar
    (EE9).
12. **"Private times" calendars** (times sealed too, so no free/busy or booking). Recommend after
    launch, as a per-calendar option, if customers ask.

## Open owner questions (council rounds 3 and 4)

Each has a recommended default, which this revision applies until the owner answers.

13. **`server-roster` at hosted launch.** Q4's answer kept it as an opt-in policy, but it has no
    signer for its grant and roster records (council round 3 Daybreak H2). Recommend leaving it
    out of hosted launch (EE7): `admin-signed` and `confirm` cover Business, and an org that
    wants no approvals uses `confirm`. If the owner wants it, the design is an org-scoped
    `server-roster` signing key committed in the signed `policy` record, accepted only while that
    policy is pinned.
14. **Couple and Family members on outside domains.** With no `domains` record, an address whose
    pinned bundle names the org is internal (EE23), so family members with `@gmail.com` accounts
    get sealed invitations rather than external mail. The cost is that a server malicious at
    first contact could invent such a bundle, which is the owner-accepted first-contact limit.
    Recommend keeping this, and applying the rule only to shared platform domains once an org
    has a `domains` record.

15. **Bootstrapping a group or a holderless calendar with no pinned authority** (council round 4
    Daybreak N1). No listed member may sign its own first roster entry or a holderless
    calendar's first grant, so a suite group calendar in an org with no org root (no admin has
    enrolled) waits, shown as pending, until an admin enrolls or an authority of that calendar
    signs it (round 6: for a group, the calendar's grantor signs the group's first `add` in one
    batch with its grant, EE21; another calendar's authority, or a former one, never counts).
    Recommend keeping this fail-closed default; the alternative, trusting the server's list for
    the first member, is the self-authorisation round 4 found.

## Owner decisions (3 Dec 2026)

After council round 1 the owner decided, in writing:

- **Launch trust:** witnessed key transparency is a post-launch follow-on. Launch uses TOFU with
  a pin store, fingerprints and safety numbers: "trust first sight; verify optional", a hard
  block on any change to a pinned key until the user confirms the new safety number, and
  Business admins verifying a new member once when they approve them under `admin-signed`
  (Launch trust).
- **The owner accepts the residual risk:** a server that is malicious at first contact can
  substitute keys until a safety number is compared, and split views stay undetectable until the
  KT log ships.
- **Booking pages claim protection from data theft only.** The feature stays (EE14).
- **Every Critical and High council finding is fixed in the spec before any build PR.**
- Earlier decisions stand: the iOS app isn't a launch blocker; outside invitations are plain
  iMIP with a sender notice; Krotri Verify phases 1 and 2 ship at launch.
- **After council round 6, simplify:** with an honest server forks can't happen, so authorization
  chains don't merge automatically. A fork pauses the chain until a person re-anchors it (Chain
  core item 3). Key-version chains keep `resolve`, and the `pins` chain keeps its lossless merge (the
  `ledger` chain was deleted on 5 Dec). **The owner accepts that a malicious server can pause a group or calendar
  until a person re-anchors it:** availability, not confidentiality.

## Review status

- **29 Nov 2026:** the owner approved the first version.
- **Council round 1 (3 Dec 2026)** on `origin/main` `eaa47ee`: Claude Opus 5.5 **7/10**, OpenAI
  Daybreak Blue **4/10**, Gemini 4 Neon **8/10**. 14 Critical and High findings, all fixed in
  this revision (section "Council round 1 findings and where they are fixed"); the Medium and Low
  findings that touch P1's format are fixed, and M5 is left as known with its reason. The owner's
  3 Dec decisions above record the owner's written acceptance of the first-contact and
  split-view residual risks.
- **PR security review of this revision (3 Dec 2026)** found four more design defects, fixed
  before round 2: the recovery slot no longer holds the identity key (EE2, EE18); removing an
  admin needs a signed record, and the server alone can't move an org out of `admin-signed`
  (EE22); KyPost sending keys are signed by an offline release key and expire (EE10); and a
  batch admin approval authorises without verifying (EE7). The advisory review's merge
  contradiction is fixed in EE4(6), and its migration-ordering finding in Migration steps 4 and
  5. A further security finding (roster signing under `confirm` by a holder from another group)
  is fixed in EE7 and EE21, and unauthenticated slot public keys at account-key rotation in EE2,
  EE9(1) and the `slot` record. Slots exposed to a web session are retired by compromise
  recovery (EE18), which also rotates the inbox, group and calendar keys and wraps them
  to the replacement account key by the bundle-successor rule (EE19), and the advisory review's sharing deadlock is resolved by EE17's signer
  rule and the sharing flow. Replayed envelopes after a cancellation were refused by a
  scheduling ledger (EE8; deleted 5 Dec, when the owner accepted replay), and a lost rotation race is not a fork (EE17). A recovery with no surviving device
  blocks sharing to contacts missing from the restored pin store (Launch trust), and a group
  calendar with no current holder is handed over under EE6's `handover` rule. Deferred
  content for an unenrolled recipient arrives as a completion envelope (EE8, EE23).
- **Council round 2 (3 Dec 2026)** on `b156e929`: Claude Opus 5.5 **6/10**, OpenAI Daybreak
  Blue **4/10**, Gemini 4 Neon **6/10**. All three found High findings, so P1 doesn't start
  yet. All three agreed that round 1's items are mostly closed. The 15 Critical and High items,
  the Medium findings and the cheap Low ones are fixed in this revision (section "Council
  round 2 findings and where they are fixed"). The coordinator checked five of the claims
  against `b156e929`. Every other claim in Gemini's review was checked against the spec text
  and `origin/main` `a9df448` before changing anything, and each held. The routes it cites
  are at `internal/api/server.go:354-368` and `:413-414`. Admins resolve to no role even on a
  calendar they own (`internal/access/role.go:43-46`). The readable skeleton set is at
  `internal/skeleton/skeleton.go:21-39`. None was wrong; where a smaller fix sufficed, the
  section above says so. The PR security review of this revision then found that the tamper
  checks didn't cover an attendee address the server adds to a skeleton, which a later edit
  would send content to. The address set now comes from the sealed base, and an unexplained
  address gets nothing without the user's approval (EE4(6), EE8, Threat model; P1 and P5
  tests). It then found that a pin snapshot restored after a recovery with no device left could
  restore trust in a contact's retired key. Such a recovery now blocks sharing, roster signing
  and inbox sealing to every contact until its current safety number is confirmed (Launch
  trust, What this costs; P2 test). It then found that a rotation still wrapped new seeds to a
  blocked holder's last pinned key, which may be the retired one. A holder a rotating client
  can't seal to is now listed as pending, with no wrap, and gets the version by a later `share`
  (EE9(2), Signed records `chain`, Residual risks; P2 and P4 tests). The advisory review found
  that suite groups hold only `editor`, so a deleted suite group's calendar had no signer for
  its next grant; a former `editor` now qualifies too (EE6, EE21; P4 test). For the same reason
  migration step 5 now lets an `editor` convert a shared calendar (P8 test), and an `editor` may
  sign a calendar's `resolve` (EE17; P1 test). The security review then found that a granted
  group with a signed removal but no group rotation yet didn't make its calendars due; it now
  does, and that group stays pending in the calendar's rotation until its new key exists
  (EE9(2); P4 test). It then found that a holder whose account changed identity was blocked but
  didn't make the chain due; a blocked holder that still has a wrap in the head now does, once
  (EE9(2); P4 test).
- **Council round 3 (3 Dec 2026)** on `4698f939`: Claude Opus 5.5 **7/10**, OpenAI Daybreak
  Blue **5/10**, Gemini 4 Neon **7/10**. All three agreed that round 2's 15 items are closed or
  nearly closed, and all three still found High findings, so P1 doesn't start yet. The
  coordinator checked four claims against `4698f939`: a device-less recovery made no new account
  key, `bundle` had no cutoff field, EE9(1) only marked `rotate_required`, and the granted-group
  check was roster-only. Every other citation was checked against the spec text at `4698f939`
  before changing anything. All held except the first part of Gemini H4, which is refuted in
  section "Council round 3 findings and where they are fixed". Opus confirmed that the
  `migrations.go` line references match `eaa47ee`, the commit the 3 Dec revision names. Most
  High findings are fixed once, in the new Chain core section; the rest each take the smallest
  rule. Two product questions are open with recommended defaults (Q13, Q14).
- **Council round 4 (3 Dec 2026)** on `efb58693`: Claude Opus 5.5 **7/10**, OpenAI Daybreak
  Blue **7/10**, Gemini 4 Neon **8/10**. All three agreed that the Chain core works as one rule
  set and that round 3's High findings are closed or nearly closed. Four High findings remained,
  all inside the Chain core or a round 3 fix. The coordinator checked two claims against
  `efb58693`: the `chain` record had a singular `grant head hash` and `roster head hash`, and
  EE21 let "the own `add` of the first member on the server's list" be a group's first roster
  record. Every other citation was checked against the spec text at `efb58693` before changing
  anything, and each held; no finding is refuted. Opus's note that the ky-primitives default
  branch is `origin/master` also held. Each finding takes the smallest rule (section "Council
  round 4 findings and where they are fixed"). One product question is open with a fail-closed
  default (Q15). The PR security review of this revision then found that a client's fold had no
  check of the server's "never a shared calendar" delivery rule; a client now folds an inbox-key
  part only in a calendar it holds alone (EE8; P5 test). Round 5 changed that to "a calendar
  the recipient's account owns", which still refuses a calendar the server chose (Opus M2).
- **Council round 5 (3 Dec 2026)** on `cbb86cbf`: Claude Opus 5.5 **7/10**, OpenAI Daybreak
  Blue **7/10**, Gemini 4 Neon **8/10**. All three agreed that the Chain core is now one rule set
  and that round 4's Medium findings landed. Three High findings remained, two of them each found
  by two reviewers, and all narrow rules. The coordinator checked three claims against
  `cbb86cbf`: the authorization-chain `resolve` rows filled no field, EE21 said "(for a roster,
  of a calendar granted to the group)", and Chain core item 4 said "a merge's parents confer
  nothing". Every other citation was checked against the spec text at `cbb86cbf` before
  changing anything, and each held, except the first part of Gemini L1 and the line of one Opus
  citation, both answered in section "Council round 5 findings and where they are fixed".
  Under the owner's rule, any High finding sends the spec back for more fixes, so round 6
  follows.
- **Council round 6 (3 Dec 2026)** on `778e6e77`: Claude Opus 5.5 **7/10**, OpenAI Daybreak
  Blue **6/10**, Gemini 4 Neon **8/10**. Four High findings remained, all opened by round 5's
  own fixes. Rounds 4, 5 and 6 each closed the reported Highs and opened new ones, nearly all in
  automatic fork merging and cutoffs, so the owner chose to simplify (Owner decisions, 3 Dec).
  This revision deletes the merge machinery on authorization chains (automatic `resolve`,
  `accepted parents`, the recovery signers and the `chain` head lists) for a person-approved
  `re-anchor` with an explicit state, simplifies cutoffs to match, and fixes the two narrow
  Highs and the Mediums (section "Council round 6 findings and where they are fixed"). The
  normative sections are shorter than at `778e6e77` despite the new rules. Every P1, P2 and P4
  vector was re-checked against the new rules, and the merge vectors are replaced by re-anchor
  vectors. Every citation was checked against the spec text at `778e6e77`, and each held.
- **Council round 7 (3 Dec 2026)** on `9886c42d`: Claude Opus 5.5 **7/10**, OpenAI Daybreak
  Blue **8/10**, Gemini 4 Neon **7/10**. Daybreak Blue found no Critical or High, the first clean
  review, and all three found that the simplification holds. Four narrow High findings remained
  from two reviewers, in cutoffs after a stale head, a recovery pin store that omits a chain, the
  re-anchor's common ancestor and refilling an emptied group. The coordinator checked three
  quotes against `9886c42d`: "the common ancestor's minus every removal", "An empty state returns
  the chain to its bootstrap rule" and "refused after a `yes` head". Each held. This revision
  fixes the Highs, the Mediums and the Lows with narrow rules and no automatic merge (section
  "Council round 7 findings and where they are fixed"), and every P1, P2 and P4 vector was
  re-checked against them.
- **Council round 8 (4 Dec 2026)** on `34c3d3cb`: Claude Opus 5.5 **6/10**, OpenAI Daybreak
  Blue **5/10**, Gemini 4 Neon **7/10**. All three found that the re-anchor simplification
  holds. Every High but one sat in Chain core item 4's cutoffs, where each round's patch had
  opened the next hole, so the coordinator replaced its per-case rules with two rules for every
  ended authority (section "Council round 8 findings and where they are fixed"), under the
  owner's 3 Dec "simplify" ruling. Item 4 is shorter, the `pending` value and the `checkpoint`
  action are gone, and the stated cost is availability, not confidentiality. Every P1, P2 and
  P4 vector was re-checked against the two rules, and the built-on and pending vectors are
  replaced. Every finding was checked against the spec text at `34c3d3cb`, and each held.
- **Council round 9 (4 Dec 2026)** on `8226239f`: Claude Opus 5.5 **7/10**, OpenAI Daybreak
  Blue **7/10**, Gemini 4 Neon **7/10**. All round 8 Highs are fixed, and all three found that
  the two-rule cutoff and the re-anchor simplification hold. Four distinct Highs remained at
  the edges of Chain core items 3 and 4. Item 4's rule 1 is replaced by a per-chain table
  under one principle: after its cutoff an ended authority only narrows, never widens, and
  never destroys (section "Council round 9 findings and where they are fixed"). Every finding
  was checked against the spec text at `8226239f`, and each held; Gemini H1 held in part, and
  one part of Gemini H2 is moot. Every P1, P2 and P4 vector was re-checked against the table.
- **Council round 10 (4 Dec 2026)** on `f53dd93f`: Claude Opus 5.5 **7/10**, Daybreak Blue
  **6/10**, Gemini 4 Neon **7/10**. The re-anchor model holds; round 9 Daybreak H1 was only
  partly closed. Every round 10 finding was audited against the normative text before edits,
  including Gemini H1's two traversal outcomes and unsatisfiable three-way cycle, and H2(a)'s
  older-head/pending exemption separately from H2(b)'s missing cross-chain authority boundary.
  Every reported defect holds; H2(a)'s contradictory “latest” wording and explicit older-head
  acceptance are reconciled, not treated as a reason to dismiss it. The fixes and each Low
  map to section “Council round 10 findings and where they are fixed”. Gemini M2 remains an
  explicit availability residual, not a claimed fork-age bound. Planned vectors cover evidence,
  per-entry origins, last decryptors, order-free endings, pending signers, roster/grant cutoffs
  and all wire clarifications. They are **unproven** until implementation and revert tests.
- **Council round 11 (4 Dec 2026)** on `fc4e55dc`: Claude Opus 5.5 **6/10**, Daybreak Blue
  **5/10**, Gemini 4 Neon **6/10**. The round 10 order-free ending, roster/grant-cutoff and
  evidence rules hold. Every new finding was audited against that head before edits; none
  is rejected. In particular, Gemini H1's D-only authority check can restore A1 after A3's
  valid branch revocation, and its missing grant own-chain variant also holds. The complete
  audit and each finding's fix/proof map are in “Council round 11 findings and where they are
  fixed”. This revision replaces snapshots/origins with deltas, checks due-ness and trust by
  key version, guards the whole post-cutoff fork removal set at one fixed position, checks
  branch-parent authority without carrying additions into re-anchor, and requires explicit
  migration holder approval. The PR security reviewer then identified the retained legacy
  recovery slot as server-generated; the source audit confirmed it. Migration now replaces
  all legacy server-generated unlock slots with fresh client-side slots and a new recovery
  code, with P8 old-material-refusal and new-code-recovery vectors. Mediums/Lows and planned
  P1/P3/P4/P8 vectors agree. Runtime safety and mutation/revert proof remain **unproven**;
  P1 is still not authorised.
- **Council round 12 (4 Dec 2026)** on `3b56f03d`: Claude Opus 5.5 **6/10**, Daybreak Blue
  **6/10**, Gemini 4 Neon **6/10**. The round 11 High classes and delta rollback/omission fixes
  hold (Gemini partly). Every new finding was audited before edits, especially Gemini H2's
  missing custody anchors and H3's retroactive handover invalidation. No finding is rejected;
  H2's “always” is qualified to its missing-evidence path. The complete audit and fix/proof
  map are in “Council round 12 findings and where they are fixed”. One covering cutoff rule
  preserves key-version history and supplies public custody anchors; positional ledger
  evidence survives later sender revocation; the pin join preserves every identity candidate
  and incomparable verified head. The same pass defines canonical delta namespaces, bounded
  epochs/device checkpoints, evidence-bound expiry and a non-targetable migration B1, corrects
  SCC/vector wording and records old-seed backdating as a residual. The PR Guide then found
  the action table still forbade cutoffs on a replacement `add-admin`; both wire/action tables
  and P1 now distinguish replacement endings from fresh additions, and permit dropped-device
  re-anchor cutoffs too. Root/docs AGENTS remain
  unchanged. Runtime safety and mutation/revert proof remain **unproven**; P1 is not authorised.
- **Council round 13 (5 Dec 2026)** on `b86726d6`: Claude Opus 5.5 **7/10** (no High), Daybreak
  Blue **5/10**, Gemini 4 Neon **7/10**. Round 12's classes are closed or nearly so. Every finding
  was audited before edits and holds; the one High class (the last-wrap guard protected only
  named prefixes, so an ended authority's removal or a stale custody anchor could strand a later
  key version) is fixed by one covering rule: every accepted non-Rule-2 version up to the
  current head is protected, and custody anchors are a floor. The Mediums and Lows and the
  owner's 5 Dec additions (Android as its own client, "Outside calendars") map to section
  "Council round 13 findings and where they are fixed". Runtime safety and mutation/revert
  proof remain **unproven**; P1 is not authorised.
- **Council round 14 (5 Dec 2026)** on `7a04de41`: Claude Opus 5.5 **6/10**, Gemini 4 Neon
  **7/10** (Daybreak Blue out of quota). Two High classes: retiring ledger entries let the
  server replay old signed invitations, and the cross-chain last-wrap guard gave readers
  different verdicts. Every finding was audited before edits and holds. Ledger retirement now
  keeps a per-party `retired` floor. The guard is deleted rather than scoped: a removal never
  deletes a wrap, so there is nothing to guard. The Mediums and Lows map to section "Council
  round 14 findings and where they are fixed". Runtime safety and mutation/revert proof remain
  **unproven**; P1 is not authorised.
- **Council round 15 (5 Dec 2026)** on `6fafb463`: Claude Opus 5.5 **6/10**, Gemini 4 Neon
  **7/10**. Both found the same two High classes: the `retired` floor could be got around (an
  unsigned injection, a non-monotonic DTSTAMP), and a group refilled after its roster emptied
  got history and authority. Every finding was audited before edits and holds. The floor now
  counts only live signed-part entries and the highest verified DTSTAMP, and a UID retires in
  one step; an emptied roster is closed for good unless an admin adds to it. The owner
  accepted the guard deletion. The Mediums and Lows map to section "Council round 15
  findings and where they are fixed". Runtime safety and mutation/revert proof remain
  **unproven**; P1 is not authorised.
- **Council round 16 (5 Dec 2026)** on `285538d6`: Claude Opus 5.5 **8/10** with no Critical
  or High, Gemini 4 Neon **7/10** with two Highs: a ledger fork merged after a retirement
  revived a cancelled event, and a grant to a group with no roster let a puppet's record #1
  carry G's role on C. Every finding was audited before edits and holds. The floor is now
  unconditional, sits a year back and can't be raised from the future; a group-target grant
  names a non-empty roster head, and all of G's authority on C passes the bootstrap check. The
  Mediums and Lows map to section "Council round 16 findings and where they are fixed".
  Runtime safety and mutation/revert proof remain **unproven**; P1 is not authorised.
- **Council round 17 (5 Dec 2026)** on `479fd789`: Claude Opus 5.5 **8/10** with no Critical
  or High, Gemini 4 Neon **8/10** with one High: a withheld REQUEST from a second organizer
  device, dated just above what the recipient saw, revived a cancelled, retired event. Every
  finding was audited before edits and holds. The floor is now the retirement's proved expiry
  minus 180 days; unsigned parts are capped by entries and bytes; `sent` is keyed by organizer;
  an admin's reopen of a group leaves a personal calendar pending. The Mediums and Lows map to
  section "Council round 17 findings and where they are fixed". Runtime safety and
  mutation/revert proof remain **unproven**; P1 is not authorised.
- **Council round 18 (5 Dec 2026)** on `3592d271`: Claude Opus 5.5 **8/10** with one High,
  Gemini 4 Neon **9/10** with no Critical or High: citing the floor retired an unbounded or
  live series with no margin, so a withheld REQUEST revived it. Every finding was audited
  before edits and holds. Its fixes (`fed410a1`) were never gated: the High and every Medium
  were in the replay class the owner then accepted, so they are accepted, not fixed, and only
  L-2 (EE14) and L-3's tag wording stay (section "Council round 18 findings and where they are
  fixed"). Runtime safety and mutation/revert proof remain
  **unproven**; P1 is not authorised.
- **Owner decision (5 Dec 2026)** after round 18: the owner accepted scheduling replay as a
  risk (Residual risks). This revision deletes the synced scheduling ledger and every rule
  whose only job was defending it against replay, rollback and withholding, and orders
  scheduling messages by RFC 5546 on each event copy (EE8; section "Owner decision 5 Dec:
  replay accepted; what was deleted"). Runtime safety and mutation/revert proof remain
  **unproven**; P1 is not authorised.
- **Council round 19 (5 Dec 2026)** on `702c467c`: Claude Opus 5.5 **7/10** with one High,
  Gemini 4 Neon **7/10** with two Highs: a copy wasn't bound to its organizer, and any verified
  device signed a completion that web code could stage. Every finding was audited before edits
  and holds; each fix is a sentence or a deletion (section "Council round 19 findings and where
  they are fixed"). Runtime safety and mutation/revert proof remain **unproven**; P1 is not
  authorised.
- **Council round 20 (5 Dec 2026)** on `38905992`: Claude Opus 5.5 **7/10** with one High,
  Gemini 4 Neon **8/10** with no Critical or High: the "moved past" branch signed content web
  code or a co-holder wrote, with no prompt. Every finding was audited before edits and holds;
  each fix is a few words or a deletion (section "Council round 20 findings and where they are
  fixed"). Runtime safety and mutation/revert proof remain **unproven**; P1 is not authorised.
- **Council round 21 (6 Dec 2026)** on `9b25491c`: Claude Opus 5.5 **7/10** with one High,
  Gemini 4 Neon **9/10** with no Critical or High: an approved completion signed a pending
  skeleton the user never saw. Every finding was audited before edits and holds; the approved
  completion path is deleted (section "Council round 21 findings and where they are fixed").
  Runtime safety and mutation/revert proof remain **unproven**; P1 is not authorised.
- **Council round 22 (6 Dec 2026)** on `5e4ddc4a`: Claude Opus 5.5 **9/10** and Gemini 4 Neon
  **9/10**, with no Critical or High. Its six Lows are wording, fixed in one commit (section
  "Council round 22 findings and where they are fixed"). **Council closed: round 22 clean (Opus
  9, Neon 9); P1 started 6 Dec.** Runtime safety and mutation/revert proof remain **unproven**
  until P1's tests show them.
- **PR security review of `d6269bda` (6 Dec 2026):** one P2, migration B1 targetable; B1 is
  deleted and the `previous-key` record names the legacy key (section "PR security review of
  the final revision").
