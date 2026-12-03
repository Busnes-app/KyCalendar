# Client-side end-to-end encryption and shared calendar keys, KyCalendar design

Date: 2026-11-29, revised 2026-12-03 after council round 1. **Status: approved by the owner,
29 Nov 2026; revised for every Critical and High finding of council round 1 (3 Dec 2026).**
Council round 2 reviews this revision before any build PR (Review status). Docs only; nothing
here is built.

This spec designs true client-side end-to-end encryption (E2EE) for KyCalendar: devices hold the
keys and the server never decrypts. It also designs shared and group calendar keying (CE5). It
builds on the at-rest design (`2026-11-22-content-encryption-design.md`, "the at-rest spec"),
whose formats, skeleton split and part lists it keeps, and replaces the parts of it that need the
server to unwrap keys. That spec's section "Leaving the door open for option 1" is where this one
starts.

Line references from the first version are to KyCalendar `origin/main` at `344dc8a`. References
added in the 3 Dec revision are to `origin/main` at `eaa47ee`, and to ky-primitives `origin/main`
for `hybridsig`. "Unverified" marks a claim this spec did not check in code or on a device.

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
  - **Web decryption.** A web app may decrypt with a "not verified" notice, and the claim reads
    "verified with Krotri Verify or our apps". Krotri Verify phases 1 and 2 (verified web code,
    the extension key store and device link) ship at launch.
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

## Summary

The server keeps doing everything that needs only times. It stops doing everything that needs
content.

- **Devices own the keys.** Each verified client has its own encryption key pair and its own
  signing key. The account key is sealed to each enrolled device, to the passkey (opened in the
  browser) and to the recovery code (opened on the client). The account's identity key, which
  signs the account's key bundle, is sealed only to verified devices: never to the passkey or the
  recovery code, which web sessions open. The server stores wraps it cannot open. There are no app-password, MCP,
  session, server-side passphrase or transition slots in hosted mode.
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
  syncs sealed objects with the server. On Android, an app syncs into the system calendar. iPhone
  gets its own app, which is not a launch blocker (Q7).
- **Producers that are not the user seal to public keys.** These are inbound invitations, booking
  pages, rooms, feeds and KyMessages room links. They seal to a calendar's or an account's public
  key, so they can write content but never read it. When the producer is a browser (the booking
  page), the content is sealed in that browser.
- **Sharing is client-to-client, and membership is signed.** Grants and group rosters are
  signed, hash-chained records (EE21). A holder's client wraps the calendar key only to a member
  that the latest signed grant and roster cover, only to keys in that member's signed bundle, and
  signs the wrap. Each calendar key version carries a signed, hash-chained record of who holds it
  (EE17). A removal deletes the wrap, and every holder's client rotates the calendar key when the
  signed records no longer cover a holder.

| Who | Can read content today (at-rest, when built) | After this spec |
|---|---|---|
| Stolen database, WAL, replica, backup or capsule | the at-rest spec's exceptions (transition window, queued messages, holds) | nothing; times, addresses and sizes only |
| Krotri operator or staff (KyCalendar) | as a stolen database, plus a running server's requests | as a stolen database, unless the org opts into `server-roster` (EE7), and subject to the first-contact limit (Launch trust) |
| Krotri operator (KyPost) | external invitations and inbound mail | unchanged: KyPost sends external invitations and receives inbound mail (EE10) |
| Compromised running server | everything in requests it handles | content that is server-originated (inbound mail, feeds) as it arrives; what modified web code can take from an unverified web session (EE11); booking visitor data (EE14); keys it substitutes at a first contact nobody verified (Launch trust) |
| Native calendar apps | work directly against the server | work through the bridge or the Android app |

## Decisions this spec makes

| # | Decision | Why |
|---|---|---|
| EE1 | **Hosted mode is E2EE only, from the first write.** A hosted org's accounts enroll a first device at their first sign-in, and nothing can be written before that. The server refuses every object, outbox row and booking hold that is not in the sealed format. Hosted mode has no legacy rows, no sweep and no transition. **Hosted mode mounts no plaintext route:** CalDAV (`/dav/`, `/.well-known/caldav`, `internal/api/server.go:484-485`), `GET /api/export` (`server.go:412`), the `/api/events` and `/api/tasks` families with their create routes under `/api/calendars/{id}/` (`server.go:416-444`) and CSV import (`POST /api/calendars/{id}/import`, `server.go:480`) are not registered, and a route test lists the hosted mux. A single-tenant install keeps the at-rest mode as a choice and names it "encryption at rest" (Q8). | No hosted install has run yet, so hosted starts with no plaintext to migrate. A plaintext state that is normal, or a fallback to it, would make the claim false for whoever falls into it. A legacy route left mounted would accept or serve plaintext beside the sealed API (council F12). |
| EE2 | **Key hierarchy.** device key → account key → (group key) → calendar key → content, with signing keys beside it. **Device keys:** each verified client (EE11) has an X-Wing key pair for wraps and a **device signing key** (hybrid ML-DSA-65 + Ed25519, EE20), both generated on it and kept in the OS key store where one exists (Keychain, Android Keystore, Secret Service, Windows DPAPI) or, for the web, in the Krotri Verify extension's key store, never in page script. **Account key:** X-Wing, versioned, as today, sealed to each device's X-Wing key, to a passkey PRF slot and to the recovery slot. **Every slot has a signed slot descriptor** (EE20: account ID, slot ID, kind, the slot's public key from `key_slots.public_key`, `migrations.go:750`), and a client wraps a new account key version only to a slot whose descriptor a device in the account's device chain signed (or the identity key at enrollment). A slot an unverified web session adds (a new passkey) has no valid descriptor, and receives later versions only after a verified device shows it to the user and signs its descriptor. **Account identity key:** a hybrid signing key, versioned, that signs the account's key bundles (EE19) and its device chain additions. Its private half is sealed only to the X-Wing keys of verified devices, **never to the passkey slot or the recovery slot**, because an unverified web session can open both (EE11); a web session therefore never holds it, except the one that enrolls a web-only account, which destroys it (EE18). An account that loses every verified device keeps its content through the recovery code, and its next verified client makes a new identity key version, which contacts see as a key change (Launch trust). **Scheduling inbox key:** X-Wing, per account, versioned; senders seal invitations to it (EE8). **Group key:** X-Wing, versioned, per group (EE6). **Calendar key:** a 32-byte seed per version, giving the X-Wing pair and the AES key exactly as format v1 does. **Booking key:** per booking, as in the at-rest spec. The account, identity and inbox public keys and the device list are published only inside the account's signed bundle (EE19). | It is the at-rest hierarchy with the server-opened slots removed and signatures added. A key the server serves can't be trusted by a client unless the client can check who made it: HPKE base mode does not authenticate the sender. Without signatures, a server could wrap a seed it knows to a holder, and the holder would then seal new content under a key the server holds. Per-device signing keys mean a lost device revokes only its own key (EE9), and a web page the server serves never carries lasting signing authority (council H1, F5). |
| EE3 | **Readable metadata (the hosted metadata contract).** The skeleton keeps the at-rest spec's E1 allowlist (`internal/skeleton/skeleton.go:33-40`), with four changes. First, `ATTENDEE` and `ORGANIZER` keep their addresses and the parameters scheduling needs (`PARTSTAT`, `ROLE`, `RSVP`, `CUTYPE`, `SCHEDULE-AGENT`, `SCHEDULE-STATUS`); their `CN`, `DIR`, `SENT-BY`, `X-*` and every other parameter become content in a parameter sidecar (EE4(6)). Second, `VALARM` becomes content entirely, because no server code reads alarms (there is no server-side reminder). v2's merge rule changes with it: a component's alarms are the `VALARM` children of the alarm-source base's matching component (the newest base not marked `keep-alarms`, as v1), taken whole, never from the skeleton. `keep-alarms` stays a part flag that a client's merge and fold obey; the server writes skeletons only and never merges. `alarm_bytes` is not derived for v2 rows (EE16). Third, `X-KY-REPEAT-FROM`, `X-KY-HABIT` and `X-KY-REF` become content: in hosted mode their only server readers (task completion in `internal/tasks`, `/api/tasks/{cal}/{uid}/habit` and `/api/tasks/flag`) are gone (EE1, EE15). Fourth, **calendar names and descriptions are sealed** under the calendar key as a calendar-level part; only a group calendar the server itself creates for a suite group keeps the group's name, which KyIdentity already holds. **The server validates every skeleton** against this allowlist and refuses one that carries anything else. Everything else readable stays as it is, and the contract is published in the claims register. Clients make every new UID random; UIDs of objects a native app creates through the bridge are the app's own choice (usually random), and the contract says so. The bridge maps each native href to a random server object name. | Display names are sealed. Addresses stay readable because the server routes invitations, resource answers and replies by them, and the mail system sees them anyway. Sealing alarms removes trigger times from the readable set at no cost. Readable UIDs and names must carry nothing about the content. A server check of the allowlist stops a buggy or old client from leaking content into the readable skeleton (council M3, M4, L4). |
| EE4 | **Format version 2.** It keeps v1's suite (X-Wing, HKDF-SHA256, AES-256-GCM), its part list, its patch operations and its merge rules. It changes seven things. (1) Every AAD binds `org_id` as well as the global IDs, which v1 leaves to callers. (2) Holder, group and device wraps, `key_slots.account_wrap` (`internal/store/migrations/migrations.go:751`), `account_previous_keys` rows (`migrations.go:744`), and calendar and group key version records are signed records (EE20) that name the signer's device key and the target's bundle hash (EE19). (3) A part's key reference can be a calendar AES key version, a worker key, or an account's scheduling inbox key version (EE8). (4) A part carries a provenance label (`client`, `mail`, `booking`, `feed`, `room`, `meeting`), bound in its AAD. **Trust comes from the key reference and the sealed trust map, never the label:** a part under a worker key or an inbox key could have been written by anyone with the public key, the server included, and is shown as such whatever its label says. An envelope part also carries its sender's signature (EE8). **A part under a calendar key version that arrives after the client has seen a `rotate` record superseding that version** (by the change feed's sequence) is untrusted, whatever key wrote it. (5) **Trust survives folds.** In hosted mode only clients fold. A v2 base sealed under the calendar AES key carries, inside its plaintext, a trust map: for each component, content property, sealed parameter set and whole `VALARM` child, either `holder` or the source it came from (`mail`, `booking`, `feed`, `room`, `meeting`, or `signed:<account>` for a verified envelope). A fold copies each entry from the part it took the item from, so content the server could have written stays marked untrusted after re-sealing, on every device. An entry becomes `holder` only when a holder edits that item or explicitly accepts it. The map is inside the AES seal, which only holders can write, so the server can't upgrade it. **The base plaintext container** is `"KYB2" ‖ header_len(u32) ‖ header ‖ iCalendar`, where the header is a `bind(...)` list (EE20) of the trust map and the parameter sidecars, capped at 64 KiB and at the object's own size limit, and the iCalendar is raw RFC 5545 text with no sealed parameter left on `ATTENDEE` or `ORGANIZER`. (6) **Parameter sidecars:** each sealed parameter set is keyed by (component UID and `RECURRENCE-ID`, property name, the address normalized as for account lookup, duplicate index among equal addresses in document order), and that key is part of the sidecar's entry in the container. A merge attaches parameters by canonical address: scheduling parameters always come from the skeleton, everything else from the base. The base keeps no copy of scheduling parameters, so a skeleton-only `PARTSTAT` change (a reply, EE8) merges without touching the sidecars. A sidecar whose address has no matching skeleton property is flagged as tampering, not merged silently, and a skeleton scheduling-parameter change that no signed reply or envelope, and no write of the client's own, explains is flagged as the Threat model says. (7) Skeletons and the alarm merge follow EE3. v2 lives beside v1 in `internal/contentkey` and `internal/skeleton`, with its own test vectors. A server never writes v1 in hosted mode. v2 needs a new migration: `calendar_key_holders` gains group holders and wrapper, device and signature columns; `pending_key_shares` (`migrations.go:708`) gains group-member and calendar-group rows; and the key-version chains (EE17), grant and roster chains (EE21), org root (EE22), bundles and device chains (EE19) and the pin store (Launch trust) get tables. | Org binding closes the gap the format document states (`docs/CONTENT-ENCRYPTION-FORMAT.md`, "Tenant and organization binding"). A label the server could set is a display hint at best. Signing the account wrap and previous-key rows closes the path where a server swaps the account key a device unwraps (council EE4(2)). A defined container and address-keyed sidecars make the split of attendee lines between skeleton and content testable (council F9, F10, Daybreak 6). Never edit v1 or a merged migration: v1's vectors are stored and released. |
| EE5 | **One implementation of the formats.** The bridge, the Android core and the browser all use the Go code in `internal/contentkey` and `internal/skeleton`, through three builds. The bridge is the same module (`cmd/kycalendar-bridge`). The browser uses a WebAssembly build of the same packages. Android uses a `gomobile` binding (unverified for size and startup). Signatures use ky-primitives `hybridsig`, which already has a WebAssembly export (`cmd/pqwasm`). A second implementation exists only if a platform can't run Go, and it must pass the same vectors. | The split, merge and sizes are subtle: the at-rest spec's merge rules took several PRs. Two implementations would drift, and a client that merges differently writes the wrong content back. WebCrypto has no ML-KEM or ML-DSA, so the browser needs code either way. |
| EE6 | **Group keys (CE5).** A grant to a group wraps the calendar seed to the **group key**, and a direct share wraps it to the holder's account key. Every member's account key holds a wrap of the group key. **Adding a member** wraps every kept group key version to the new member. Any member's client with a verified device key does it (a group chain's `share` needs only group membership, EE17), only under the group's latest signed roster entry `add` for that member (EE21), and only to the account key of the latest successor of the bundle that entry names (EE19). The wrap is signed and audited (`calendar_key_shared` / `group_key_shared`). **Removing a member** deletes their group key wraps on the server at once, as an access decision, marks the group `rotate_required`, and appends a signed `remove` to the roster. Every member's client that sees the `remove` rotates the group key itself if the group's chain head still lists the member, whatever the server's flag says (EE21); it then rotates every calendar key granted to the group (EE9). **Removing a grant** (a group loses a calendar) is a signed `revoke` in the calendar's grant chain and rotates that calendar the same way, so the group's members read nothing written afterwards. **Group calendars outlive their group** (at-rest E13): when the last grant goes, the calendar seed's wrap to that group stays as a *former* wrap, usable only to complete the next grant's shares, until another current holder has the seed. **The handover:** a member of the former group (by its signed roster), on a verified client, appends a `handover` record. It is allowed only when the latest signed grants revoked the former group and then granted the calendar to someone new, and when the chain head has no current holder. It wraps every kept version to exactly the targets of the latest signed grants, and creates no version. The calendar is then `rotate_required`, and the new grantee's first `editor` or `manager` client rotates it, which cuts off the former group. A former wrap never receives a newer version, and a former holder never creates a version. **A group's public key is attested by its own chain** (EE17), whose records name the roster head they rely on but not the members, so a holder wrapping a calendar to the group verifies the group key without reading the group's member list. | With a group key, a join costs one wrap per kept group version, not one per calendar and version. A suite group with 40 calendars stays cheap. The server's membership list decides who may fetch ciphertext. Signed records decide who gets keys. Neither is enough alone (council M1, F8). |
| EE7 | **Who may be given a key: share policy, per org, shown to members.** The server's membership list decides who may fetch ciphertext. It never decides alone who gets a key. **`admin-signed` (default for business plans):** each org has an **org trust root** (EE22), the identity keys of its admins. When KyIdentity reports a membership change, an admin's KyCalendar client shows it ("Ana joined Sales") with the new member's safety number, and the admin approves it. **This approval is where the admin verifies a new member once** (owner, 3 Dec). A member counts as verified only after a per-member comparison: the admin scans the member's safety-number QR code or types the code the member's device shows. The signed roster entry names the member's bundle hash and records whether that comparison happened (`compared`). Members without a comparison can still be approved in a batch with one click; their entries say `compared = no`, and every client shows those members as not verified (trusted on first sight) until someone compares. Every other member trusts the bundle an admin-signed entry names instead of the one the server serves. Grants are signed by an admin too. **`confirm`:** a holder with the `manager` role on the calendar signs grants, and a current member of that same group (by its own signed roster) signs its roster entries, never a holder who reaches the group's calendars only through another group or a direct share. **`server-roster` (opt-in, labelled):** clients trust the server's list and grants. This is for orgs that want no approvals and accept that whoever controls the roster can get a key. Personal shares (my calendar to a person) are always explicit and signed by the sharer. Every signed action is in a hash chain (EE21), and every completed share is in the key-version chain (EE17), which every holder's client checks, so "Shared with" comes from signed records, not from the server's say-so. Signing any of these records needs a verified device key (EE18). | Signatures alone prove only that *some* account signed. They don't prove it was allowed to. Without an authority outside the server, an operator could add an account it controls to a roster or a grant and have clients wrap keys to it. An admin approval costs one click per hire and keeps the week-one path working. Orgs that want zero friction choose `server-roster`, and the claim register says what that gives up. |
| EE8 | **Scheduling (iTIP) moves to clients, with readable envelopes.** **The planner:** the client reuses only the pure rules of `internal/itip.Outgoing` (`internal/itip/itip.go:194`), which compute which messages an edit produces. It does not reuse the server's delivery code. The client planner resolves each recipient through the pinned directory, signed rosters and the org's signed domain list (EE23), seals envelopes and KyPost mail, picks a random message ID for each message, and fails closed: a recipient it can't resolve or seal to gets no content (EE23). **For each internal recipient** it sends an *envelope*: the readable skeleton of the message (method, UID, `SEQUENCE`, `DTSTAMP`, times, organizer, attendee addresses and `PARTSTAT`) and its content sealed to the recipient's scheduling inbox key from the recipient's signed bundle. **The envelope is signed** by the sender's device key (EE20). Its AAD and signature input are `bind(org_id, sender account, sender bundle hash, recipient account, recipient inbox key version, recipient inbox key fingerprint, method, UID, SEQUENCE, DTSTAMP, provenance, skeleton hash, ciphertext hash, message ID, completes)`, where `completes` is empty or names a skeleton-only message (EE23); they name no recipient calendar and no server sequence, which the sender can't know. The recipient's client verifies the signature and the bound fields before folding, shows unsigned or wrongly signed content as untrusted, and **keeps a scheduling ledger and refuses replays.** For each organizer, UID and `RECURRENCE-ID`, the ledger holds the highest accepted (`SEQUENCE`, `DTSTAMP`), the accepted message IDs and a cancellation tombstone. An envelope is accepted only if its (`SEQUENCE`, `DTSTAMP`) is higher than the ledger's. At an equal pair, a `CANCEL` beats a `REQUEST`, a message ID already accepted is ignored as a duplicate, and any other message is refused, except a **completion**: an envelope whose `completes` names an accepted skeleton-only message with the same pair, method and skeleton hash, which the ledger accepts once and then marks complete. After a `CANCEL`, no envelope with an equal or lower pair revives the event. The ledger is sealed under the account key, signed by a device, synced like the pin store, and survives folds and object deletion. A tombstone is kept until a year after the cancelled event's last occurrence, or for as long as an unbounded recurrence lasts. An unverified web session's ledger additions are unsigned, and the next verified client re-checks them. At delivery the server writes the envelope's skeleton into the target calendar (the recipient's personal default calendar; never a shared calendar), as delivery does today, and stores the signed, sealed content as a part whose key reference is the inbox key (EE4). The server writes skeletons only; it merges nothing. **The inbox private key** is sealed to the account key, so every device of the account opens it. The recipient's next client open re-seals the part under the calendar key, as a fold (at-rest E4), so free/busy, rooms and `PARTSTAT` stay correct with no device online. An organizer's update to an existing copy is a `keep-alarms` base, as in CE3, which the recipient's client merges with the copy's sealed alarms (EE3). **Rooms and resources** receive skeletons only, as today, because they have no device and no one reads their content. **Replies:** an attendee's client signs its `PARTSTAT` with `bind(org_id, attendee account, attendee bundle hash, organizer account, UID, RECURRENCE-ID, SEQUENCE, DTSTAMP, PARTSTAT, comment hash)`. An optional `COMMENT` is sealed to the organizer's inbox key and stored as a **per-organizer sidecar** on the organizer's copy: the organizer's client folds it into the organizer's own account-sealed store, never into a part or base of a calendar other holders read. **Server-side scheduling paths in hosted mode:** the KyPost RSVP card answer (`handleITIPRespond`, `internal/api/itip_handlers.go:241`) sends a skeleton-only `PARTSTAT`, unsigned and shown as "answered from mail", with no comment; out-of-office auto-tentative (`autoTentative`, `internal/davbackend/out_of_office.go:98`) sends a skeleton-only `TENTATIVE` with no server-written comment; and `ApplyOutOfOffice` (`out_of_office.go:26`) writes a skeleton-only event (times, `TRANSP:OPAQUE`, the out-of-office marker) with no summary or message text, which clients label. **For external recipients**, see EE10; for unenrolled ones, EE23. | The server keeps doing what needs only times (free/busy for an invitation nobody has opened yet, room conflicts, `PARTSTAT` from replies), and never sees content. A sender doesn't know which of the recipient's calendars receives the invitation, so it seals to the account's inbox key, and the AAD binds only what the sender knows. The server's planner resolves recipients from server tables and would write plaintext, so only its pure rules carry over (council Daybreak 4, F6). The existing outbox, delivery and dedupe machinery stays, carrying only skeletons and ciphertext. |
| EE9 | **Rotation and revocation are forward-only and run on clients.** Five events lead to a rotation. (1) **Revoking a device** (or its loss) appends a signed `revoke` to the account's device chain (EE19), signed by another verified device, and deletes the device's wraps on the server. The revoked device's signing key is refused **for records after the revocation point** in each chain (the chain heads the revoking device names in the `revoke`), and for envelopes, replies or wraps signed by it that a client first receives after it learns of the revocation. Records it signed before that point stay valid, so history keeps verifying. Because the device could open the account and inbox keys, another device makes a new account key version (the old one sealed to the new, as a signed `account_previous_keys` row), wraps it to the remaining devices and to the slots with valid signed descriptors only (EE2), and makes a new inbox key version in a new bundle, and marks `rotate_required` on every calendar and group the account holds. The identity key is not changed by a device revocation: losing a device revokes only that device's key. The revoking client offers an identity rotation when the lost device was not wiped, because a device that could open the identity key could sign bundles (Residual risks); contacts see an identity rotation as a key change (Launch trust). A device can't be revoked from itself or from an unverified web session alone (EE18). (2) **Removing a member, or a grant,** marks the calendar (or the group, EE6) `rotate_required` and appends a signed `remove` or `revoke` (EE21). **Every holder's client also rotates on its own** when the latest signed grants and rosters no longer cover a holder in the chain head, whatever `rotate_required` says. The next holder online with the `manager` or `editor` role makes a new calendar key version, wraps it to the holders the signed records cover and signs its chain record (EE17). Until then the server refuses client writes under the old version (`409 rotate_required`; the client rotates and retries). Two holders rotating at once race on the chain's next sequence number, and the server keeps the first (compare-and-set); the second re-reads and uses it. (3) **Resetting encryption** (every secret lost) works as at-rest Web flows "Reset encryption": the account gets a new identity key version and new keys, contacts see a key change (Launch trust), and getting shared calendars back needs a holder's approval (or, under `admin-signed`, an admin's new roster entry), never `server-roster` alone. (4) **Scheduled rotation:** none; there is no exposure that time adds. (5) **A server-originated write** seals to the newest version in the signed chain. Producers that can check the chain (clients, booking pages, KyPost's edge) refuse a version older than their high-water mark. In the window between a removal and the rotation, it is the old version (Residual risks). Old content is not re-sealed by default: a removed member or a revoked device could already read it. A holder can choose "re-seal history" for a calendar, which re-seals every object under the current version in batches. | Rotation needs a seed, and only clients hold seeds. Making the server refuse old-version writes turns a lazy rotation into a prompt one: the first holder who writes rotates. Rotating on the signed records rather than on the server's flag stops a server that "forgets" to set the flag from keeping a removed member a holder (council F3). A scoped cutoff keeps old signatures valid, so a revocation never breaks history (council H4, F7). |
| EE10 | **External invitations are sent by KyPost from ciphertext the KyCalendar server can't open.** The organizer's client builds the iMIP message (the plaintext external recipients get, as with any calendar). It seals the message to **KyPost's sending key** for the cell. That key is **pinned in client builds and in the Krotri Verify-pinned web bundle** (Launch trust), and is delivered only in releases, never by the KyCalendar server at run time. Each sending key is a `kypost-key` record signed by a **KyPost release-signing key** (hybrid, EE20) that is held offline and itself pinned in builds and the Krotri Verify bundle; a sending key never signs another. Every sending key has a `not-after`, which clients enforce. A release carries the current and the next key, with overlapping validity, so a client one release behind still sends. It queues the message in the outbox. KyCalendar hands the ciphertext to KyPost, which opens it only to send it. **The outbox never holds readable content.** Internal rows hold envelopes (EE8), external rows hold ciphertext for KyPost. Every payload is deleted at delivery. A pending payload is deleted at 24 hours whether or not delivery is paused, for example for a suspended org. The dedupe key is a random message ID the client chooses, never derived from content. The sender sees, before sending, "Details go to example.com by ordinary email." An address in the org's signed domain list is never sent as external mail (EE23). | Mail to people outside Krotri is plaintext by nature, and KyPost sees it as it sends, so an external invitation is not end-to-end encrypted, and the claim says so. What this removes is every copy at rest in KyCalendar: the database, WAL, standby and backups. A sending key the KyCalendar server served would let it read every external invitation, so the key comes with the client (council M7, KT-4). Dedupe keys carry no content. |
| EE11 | **Clients and where they decrypt.** A **verified client** is one whose code the server can't change: the bridge, the Android app, the iPhone app when it ships, and the web app running under Krotri Verify with its extension key store (the device key lives in the extension, not in page script). Only verified clients hold a device signing key or the identity key. **Desktop:** `kycalendar-bridge` (EE12). **Android:** a KyCalendar app that runs a sync adapter into `CalendarProvider`, so the stock and third-party calendar apps work. It keeps sealed objects and keys in app storage, and only the events it mirrors are in the provider. **iPhone and iPad:** Q7. **Web:** the existing web app decrypts in the browser through the WebAssembly build (EE5), unlocking with a passkey PRF or the recovery code. Without Krotri Verify it is an **unverified web session**: it shows the "not verified" notice, reads and writes content under existing key versions, and signs nothing (EE18). **MCP and bots:** the bridge offers a local MCP server under its own device key, paired like any device. Hosted mode has no server-side MCP that reads content. | A native calendar app needs plaintext on the device, so the bridge and the Android app put it there and nowhere else. Server-served web code is the weak point of every web E2EE product. The suite has already decided how to state it, and keeping signing keys out of it bounds what modified code can do. |
| EE12 | **The bridge is a single-user KyCalendar on loopback.** It runs the same `davbackend`, `store` (SQLite) and the pure `itip` rules the server runs, as one local user, with the client planner of EE8 in place of server delivery. `store`'s unlocked path today opens server-side slots (app password, session), which hosted mode removes, so the bridge needs a new seam: a key provider that hands `store` the calendar keys the device already holds, instead of a credential to open. With it, CalDAV, `text-match`, `calendar-query`, multiget, sync-collection and task search run locally on the server's own code (unverified: how much of `store` assumes a server configuration; P7 measures it). Its sync engine mirrors sealed rows with the hosted server, through the sync API (EE13). It writes through: a native app's PUT returns only after the hosted server accepted the sealed write, and a conflict there becomes a `412` to the app. **A native app PUTs whole objects, so the bridge diffs each PUT against the object's current base** and keeps every unchanged property's trust entry; only properties the app changed become `holder` (EE4(5)). When the server can't be reached, the bridge serves reads from its mirror and refuses writes (`503`, Q6). **Local safety:** it listens on `127.0.0.1` only. It refuses a `Host` other than `localhost`/`127.0.0.1` (DNS rebinding) and any request with a browser `Origin`. It gives each native app its own random local password, shown once. Its mirror stores the sealed form, with keys under the device key, and plaintext exists only in memory and in the native apps' own stores. | Reusing the server code means the bridge's CalDAV behaviour is the server's, which the interop fixtures already test. It's the cheapest route to "native apps still work". Write-through avoids a second conflict model in v1. Without the diff, every native edit would mark injected content as the holder's own (council F10). Loopback servers are reachable from web pages and other local users, and the checks above are the usual defence. |
| EE13 | **A sealed sync API, beside CalDAV.** It lives under `/api/e2ee/v1/`, authenticated with the device's KyIdentity session and a device-bound proof (DPoP-style, recommend). It offers: a change feed per calendar (the existing `calendar_changes` sequence and RFC 6578 sync tokens), with `limit` paging; object GET and conditional PUT and DELETE of skeleton plus parts (`If-Match` on the ETag, `parts_version` CAS); key material (wraps addressed to this device or account, chain records, bundles, device chains, grant and roster chains, the org root, the pin store, pending shares); and the outbox submit (EE8, EE10). Every route checks the org's cell (`KY_CELLS`) and the caller's org, like every other route. Page sizes are capped, and an XML body is never parsed. Hosted mode does not mount CalDAV or any other plaintext route (EE1). | A device needs rows as stored, which CalDAV can't express. Hosted mode serves no plaintext, so a CalDAV endpoint would serve skeletons that native apps would write back over content (at-rest E10). Paging and caps from day one keep this API free of the request-ceiling work CalDAV still needs. |
| EE14 | **Booking pages seal in the visitor's browser, and claim protection from data theft only.** The booking page fetches the host calendar's public key (with its signed chain head) and the booking type's public fields. In the visitor's browser it seals: the visitor's name and note as the hold (to the host calendar's key); the event content (to the host calendar's key); the booker copy (to a booking key it makes); and the booker's invitation iMIP (to KyPost's sending key, EE10). **The manage link carries two separate secrets, and the server never sees the one that decrypts.** The browser generates both. The *access token* authorizes manage requests, and the server stores only its SHA-256. The *copy key* unwraps the booking key, and it travels only in the link's URL fragment, which browsers never send to the server. The browser puts the whole link in the booker's invitation mail, sealed to KyPost's sending key, so KyCalendar never handles the link. On the manage page, the browser reads the copy key from the fragment, opens the booker copy locally, and sends the server only the access token and ciphertext. **The hold-to-confirm staging contract:** a hold (`handleBookingHold`, `internal/api/booking.go:559`) stores a random hold ID, the booking type ID, the host calendar ID, the **calendar key version the browser sealed to**, the times, the visitor's email, the sealed hold and event parts and the sealed iMIP, and expires as today. Confirmation moves the sealed parts into the event object unchanged, under that version; if the calendar rotated in between, the parts stay under the hold's version (holders keep old versions, EE9), carry `booking` provenance, and are re-sealed at the next holder fold. Nothing is re-sealed by the server. **KyPost enforces the booking's server-bound constraints after unsealing** the booker's iMIP: From is the host, there is exactly one recipient and it equals the booking's email, the UID and times are the booking's, `METHOD` is `REQUEST` or `CANCEL`, and the summary starts with the booking type's public name. KyCalendar sends these constraints beside the ciphertext in its signed KyPost call, and KyPost refuses a message that breaks any of them, so a visitor's browser can't make KyPost send arbitrary DKIM-signed mail. **A KyMessages guest link** (today added server-side, `AddGuestLine`, `internal/calendar/conference.go:94`, held by `errGuestPending`, `internal/davbackend/external.go:31`) travels as a `guest_link` field in the KyPost call, which KyPost adds to the message after unsealing. The server stores only ciphertext, plus the visitor's email, which the confirmation link is mailed to, and which it clears at confirmation as today. A reschedule or cancel on the manage page is built in the visitor's browser from the booker copy, the same way. Mail the server writes itself (the confirmation link, the host's notice) carries only the public booking type name and the times. **The claim is protection from data theft only** (owner, 3 Dec): a stolen database or backup holds no visitor name or note, but the page is served by the server, so an active malicious server could serve a page that sends them in the clear. | The visitor is the only party who knows the name and the note. Sealing them in their browser means a stolen database never holds them, even for a hold. Without server-bound constraints, a sealed iMIP is a way to send any mail under the host's domain (council F4). The page is served by the server, so the claim stops at data theft. |
| EE15 | **Server-originated content that stays.** These producers still write content or skeletons on the server. **Feeds** are fetched and sealed by the server, which sees the feed URL and content (Q3). **Rooms** write a `LOCATION` patch with the room's public name. **KyMessages room links** are a `conference` patch: the room URL is a readable marker, `X-KY-ROOM`, so the sync compares it without reading content. The room title is generic (`Meeting`) unless the organizer chose to send the real title, which their client then sends to KyMessages itself. **KyPost task flags** become a KyPost client action: the KyPost client seals the task to the inbox list's calendar key and sends it through KyPost's signed integration call. **Scheduling from mail and out-of-office** (EE8) write skeleton-only `PARTSTAT`, `TENTATIVE` and out-of-office events, with no text. **Inbound iTIP for an account that has not enrolled** is deferred by KyPost (EE23), never stored here in plaintext. Each carries its provenance (EE4), and the metadata contract lists them all. | Each of these is either public (a room's name), owned by another app that already has the value (KyMessages has the URL), fetched from a third party, or carries times only. Listing them is the honest claim. Inbound mail is sealed at KyPost's edge to the owner's key, so KyPost's server has no plaintext flag to forward. |
| EE16 | **Search, free/busy and quotas.** **Search** runs on clients only. The bridge and the Android app search their local stores, and the web keeps an index in IndexedDB under a non-extractable WebCrypto key for that session. **Free/busy, presence, booking availability and room conflicts** read skeletons on the server, unchanged. **Quotas** in hosted mode count stored bytes: skeleton plus sealed parts. **`MaxObjectSize`** (`internal/calendar/object.go:16`, 1 MiB) is enforced twice. Clients refuse to write or merge an object whose merged plaintext would pass it. The server, which can't merge, bounds what a merge can produce from what it stores: a merged object is at most the base's sealed length plus the later parts' sealed lengths times (1 + the overrides added since the base was written), the same shape as the at-rest bound for unrecorded parts, and the server refuses a write past `MaxObjectSize` by that bound. Overrides already folded into the base count once, inside its length. A plaintext size declared by a client is never used for accounting. **Envelopes** (EE8) count against the sender's quota and the existing per-sender invitation caps, as internal invitations do today (`AGENTS.md`, internal delivered invitations). The delivered copy keeps the sender as its sponsor through every fold, re-seal and sync: a fold is not a response. The charge moves to the recipient only when the recipient's own authenticated write changes their own `PARTSTAT`, in the same transaction that checks the recipient's quota. A response refused for quota leaves the sender charged. | Search over sealed content on the server would need searchable encryption, which leaks what this spec is trying to hide. Times are readable by decision, so availability needs nothing new. The server can't measure plaintext, so its limit is a bound it can compute, and counting folded overrides once keeps a long-lived recurring event writable (council F11). A sender can't fill a recipient's quota by inviting them. |
| EE17 | **Every calendar and group key version has a signed, hash-chained record.** The record (EE20) lists the version number, the public key, the holder set (accounts with their bundle hashes, and groups with their group chain head hashes), the head hashes of the grant and roster chains it relies on (EE21), the previous record's hash, and the reason (`create`, `share`, `rotate`, `reset`, `handover`). It is signed by a verified device key of a member the latest signed grant or roster authorises: **record #1** by the creator, who must be the calendar's owner or, for a calendar created for a group, a member covered by the signed grant; on a calendar chain, `share` and `rotate` records **only by a holder with the `manager` or `editor` role**, so a reader never extends a calendar chain, and a share or rotation waits until such a holder is online; on a group chain, by any member of the group by its own signed roster. A `handover` record (EE6) is signed by a former group's member, and only under EE6's conditions. The holder set of every `rotate` must equal what the latest signed grants and rosters cover. Clients verify the whole chain from the first record, keep a high-water mark per calendar and group, and refuse a version, a holder or a public key the chain doesn't reach. **Two committed records with the same previous hash are a fork.** A committed record is one the server serves as part of the chain. A client that sees a fork halts writes to that calendar or group, alerts the user and its holders, and resumes only after a holder with `manager` signs a resolving record. A client's own candidate that the server's compare-and-set refused (a rotation race, EE9(2)) is not a fork. The client discards it, never uploads it again, and builds on the winning record. If the server ever serves that discarded candidate, it is a fork. Each chain head has a **chain-head safety number** that holders can compare. The server stores the chains and can't extend them. | This turns "who has the key" from a server table into something the server can't forge, and can't roll back for a client that has seen a later head. With no log, the server can still show different devices different heads (a split view); fork detection catches it whenever one client sees both branches, and comparing chain-head safety numbers catches it otherwise (council Daybreak 2, F8). |
| EE18 | **Device changes and signatures need a verified client.** A device is added only from an already enrolled verified client: both show a short authentication string (SAS) that commits to both public keys (each side commits to its key before seeing the other's), so a relay can't swap either. The adding device seals the account key, the identity key (if the new device is verified) and the pin store (Launch trust) to the new device, appends a signed `add` to the device chain and signs a new bundle. **An unverified web session never holds the identity key or a device signing key.** It can't add or revoke devices (unless the account has no other device, in which case enrollment and recovery run there, with the limit below), sign roster, grant, device-list, `create`, `share` or `rotate` records, or sign envelopes and replies; its messages arrive marked "sent from an unverified web session". **When an account enrolls from an unverified web session** (no verified client exists yet), the identity key is generated there, signs the first bundle and the personal calendar's and task list's `create` records, and is erased from the session without being sealed anywhere. **The account's first verified client always makes a new identity key version** (a key change contacts confirm), so a web-enrollment identity key is never trusted past that point. **The recovery code never opens the identity key** (EE2), so a recovery in an unverified web session, even while the account has verified devices, yields the account key and nothing that can sign. **A key unlocked in an unverified web session is exposed until the account rotates it:** modified web code could copy the web-enrollment identity key during enrollment, and the account key and the opened slot's private key (passkey or recovery) whenever a web session unlocks. A routine rotation (EE9) still wraps to the account's signed slots, so it doesn't end that exposure. **Compromise recovery** does: from a verified client, the user retires every passkey and recovery slot descriptor (signed `slot` `remove`), the client makes a new account key version wrapped only to verified devices and a new inbox key version in a new bundle, marks `rotate_required` on every calendar and group the account holds (as a device revocation does, EE9(1)), issues a new recovery code and slot, and the user registers passkeys again as new slots. Recovery shows as pending until every one of those groups and calendars has a new version whose wrap to this account targets the replacement account key (by the bundle-successor rule, EE19); clients and checking producers then refuse the superseded versions (EE9(5), EE17). The client offers it whenever the user suspects a web session, and after any recovery-code use in an unverified web session that a verified client learns of. Every device of the account shows "a new device was added" with its fingerprint **when it next syncs the device chain**; the server can withhold the entry from a device until the KT log ships (Launch trust). | The web code is served by the server (EE11). A signing key in it would let modified code sign rosters, shares and devices for as long as it lasts, not just read what that session sees (council H1, F5). The old claim that a web key is a one-session exposure was wrong: a copied key works until it is rotated. With no log, "every device sees it" is true only for what the server shows each device. |
| EE19 | **Signed key bundles, and device chains.** Each account has a hash-chained series of **key bundles**. A bundle (EE20) names: `org_id`, account ID, email, bundle version and the previous bundle's hash, the identity key version and public key, the account key version and public key, the inbox key version and public key, and the head hash of the account's **device chain**. Each bundle is signed by the identity key version it names; a bundle that changes the identity key version is also signed by the previous identity key where the account still has it. The device chain is a hash chain of `add` and `revoke` records, each naming the device ID, its X-Wing public key, its signing public key and its client kind (`bridge`, `android`, `ios`, `verify-extension`), and signed by a verified device key already in the chain (the first by the identity key at enrollment). **A client wraps or seals only to account and inbox keys in a bundle signed by the identity key it has pinned for that account** (or, under `admin-signed`, the bundle an admin's roster entry names), **and always to the latest bundle that extends that one under the same identity key (the bundle-successor rule), never to the keys of a superseded bundle**. A roster entry or pin names a bundle as an anchor, not as the keys to use, so a rotation after a device revocation or compromise recovery wraps to the replacement account key without a new roster entry, and checks a device signature only against a key the pinned account's device chain lists. Roster entries, chain records, wraps and envelopes name the bundle hash they used, so the receiving side checks inside normal traffic that the keys used are its own current ones. **When the KT follow-on ships, it logs these bundles, device chains and the org root as they are**; the format doesn't change. | Before this, nothing tied an account's current account and inbox keys to its identity key: a server could serve a valid identity key beside its own encryption key (council C1, F1, Daybreak 1). A hash-chained bundle lets a client accept a signed change (a new inbox key version) without a prompt, and refuse a rollback. |
| EE20 | **Signature format (normative, before P1).** Suite: ky-primitives `hybridsig` (`hybridsig/hybridsig.go`, `docs/HYBRIDSIG.md`): ML-DSA-65 (FIPS 204, hedged, empty context) and Ed25519 both sign `SHA-256(label ‖ 0x00 ‖ msg)`, and **a signature verifies only if both halves do**; an unknown algorithm tag is refused, with no negotiation and no single-half fallback. Labels are `kycalendar/e2ee/v2/<type>`, one per record type (section "Signed records"). `msg` is `bind(...)` exactly as `docs/CONTENT-ENCRYPTION-FORMAT.md` "Bindings" defines it (each field a 4-byte big-endian length then its bytes), over the type's fields in the listed order. Integers are decimal ASCII with no leading zeros, as v1 writes versions; hashes are 32 raw bytes; public keys are their published encodings; an absent optional field is zero bytes; a list is `bind(count, each element)` with elements sorted bytewise. Every `msg` begins with the signer reference `bind(account ID, "identity" or "device", identity key version or device ID)`, so a signature names the key that made it. A record's hash is `SHA-256(bind("kycalendar/e2ee/v2/hash", type, msg, signature))`. A record with an extra or missing field, or under another type's label, is refused. The identity private key lives where EE2 says; device signing keys never leave their device or the Krotri Verify extension store. | Without a normative encoding two implementations could sign the same record differently, and a missing domain separator would let one record type be replayed as another (council Daybreak 3). Reusing v1's `bind` keeps one encoding in the codebase, and `hybridsig` is the suite's shared signer with WebAssembly vectors. |
| EE21 | **Signed grants and signed roster chains.** Grants and roster changes are signed, hash-chained records, not server rows. A **grant chain** per calendar holds `grant` and `revoke` records (`org_id`, calendar ID, target kind and ID, role, `grant_seq`, previous hash). A **roster chain** per group holds `add` and `remove` records (`org_id`, group ID, member account ID, member bundle hash, `roster_seq`, previous hash). Who signs: an admin of the org root (EE22) under `admin-signed`; under `confirm`, a `manager` holder of the calendar for grants, and for a group's roster only a current member of that same group by its own signed roster (a holder who reaches a calendar through another group or a direct share has no authority over this group's roster, because a group key opens every calendar granted to the group); under `confirm`, the first grant of a calendar that has no holder yet (one the server made for a suite group) is signed by the first covered member who opens it, who is shown that they are confirming it, and that member's own roster `add` is the group's first roster record. A client distributes a group key only under a roster record whose signer the group's own roster authorises. Clients keep a high-water mark per group and per calendar and refuse to go back. **A client never wraps to a member whose latest signed roster action is `remove`,** and treats a replayed older `add` as stale. **A client rotates on its own** when the signed grants and rosters no longer cover a holder in the chain head (EE9). A grant or roster row the server holds without a matching signed record produces no wrap. Pending shares gain a `(calendar, group)` shape beside `(group, member)` and `(calendar, account)` (EE4). | Signing a roster `add` without signing `remove` let a server replay an old `add` or never record a removal, and unsigned grants let it grant a group it controls (council F2, F3, H2). Hash chains with high-water marks make both detectable. |
| EE22 | **The org trust root's lifecycle.** The org root is a hash chain of admin records (EE20). **Its genesis is pinned at the first admin's enrollment:** the first admin's verified client signs it, and every member's client pins it on first sight and shows the admins' names and safety numbers on the org page. **Adding admin authority** needs a record signed by an existing admin's device key. **Removing admin authority** needs a signed `remove-admin` record, signed by another admin or by the removed admin; the client refuses that admin's signatures after it. An admin that drops off the server's list with no signed record is shown to members as an alert only, and keeps its authority in the root. **When a signed record removes the last admin,** the org falls back to `confirm` on every client, with an org-wide notice. **When every admin's devices are lost** (no signed removal is possible), the org stays `admin-signed` with new shares paused and a notice shown. Either state lasts until a re-root: a new genesis that each member's client accepts only when that member approves it (with the new admin's safety number shown). The server alone can never move an org out of `admin-signed`. **An admin who holds no calendars** (administrators resolve to no role on any calendar, `internal/access/role.go:40-45`) enrolls like any account, with a device and bundle, and signs only org root, grant and roster records; it never receives a calendar key. **The org's verified email domains** (from KyIdentity) are a signed record in the org root, signed by an admin's client after it reads them; clients use that list (EE23). | The root decides who may grant keys, so its own changes need the same care. An unsigned addition would hand the server admin authority, and an unsigned removal of the last admin would let the server switch an org to `confirm`, where any holder signs rosters and new members are trusted on first sight. Pausing, rather than falling back, keeps the policy the org chose when every admin device is lost (council H5, F2.3). |
| EE23 | **Classifying recipients without the log, and unenrolled recipients.** The client classifies an address as **internal** if its domain is in the org's verified domain list signed under the pinned org root (EE22), or the address is in a signed roster. **A client never sends an org-domain address as external mail**, whatever the server says. An internal recipient with no pinned or authenticated inbox key yet (they have not enrolled) gets a **skeleton-only envelope** (times, so free/busy works), and the content waits in the organizer's own sealed state, shown as "recipient hasn't set up encryption"; the organizer's client sends the sealed content once the recipient's bundle appears, as a completion envelope (EE8) whose `completes` names the skeleton-only message, so it applies even after the recipient has already synced the skeleton; it never falls back to external mail. **KyPost defers inbound iTIP for an account that has not enrolled,** with bounded retention and retry, and a visible failure to the sender when retention ends. **KyCalendar never accepts plaintext** for such an account. Other Krotri orgs' users are external to this org and get plain iMIP through KyPost (EE10), which KyPost then delivers sealed to their own KyCalendar. | The old rule ("a verified account in the log") needed the log, which ships later. A server that claims an internal address is external could otherwise get the invitation in plaintext through KyPost (council H3, Daybreak 1 and 5, KT-3). |

## Launch trust (no KT)

Launch has no key-transparency log (owner, 3 Dec). This section is what replaces it.

- **Signed bundles** (EE19). Every account key and inbox key a client uses comes from a bundle
  signed by an identity key the client has pinned, and every device signature is checked against
  the pinned account's device chain.
- **Trust first sight; verify optional.** A client pins an account's identity key the first time
  it uses it, from that account's bundle (or, under `admin-signed`, from the bundle an admin's
  roster entry names; that entry marks the member verified only if the admin compared their
  safety number, EE7). Safety numbers are derived from the
  identity public keys and shown on every contact and member page; comparing them is optional
  and marks the contact "verified".
- **One pin store per account.** Pins (identity keys and bundle high-water marks of contacts, the
  org root's head, the high-water marks of every chain the account has seen, verification marks
  and blocked changes) live in one store per account, sealed under the account key and signed by
  the writing device (EE20), with its own sequence and high-water mark. A new device receives it
  inside the SAS exchange (EE18), from a device whose copy is current, so it doesn't trust on
  first use again. **A recovery with no verified device left has no trusted checkpoint:** the
  server could serve an older, authentic copy. The client restores those pins for display and
  for the key-change block, but until the user confirms a safety number it blocks sharing, roster
  signing and inbox sealing to any contact that isn't in the restored copy (members that an
  admin-signed roster entry names excepted, EE7). A contact the server drops from the copy is
  therefore never silently trusted on first sight again. A recovery while a verified device
  survives takes the pin store from that device instead.
- **The key-change block.** The pinned key is the identity key. A bundle signed by the pinned
  identity key that extends the pinned bundle chain is accepted silently (a new inbox key
  version, a new device). **Any other change** (a new identity key version, a bundle that
  doesn't extend the pinned chain, or a fork) **blocks sharing, roster signing and inbox sealing
  to that account** until the user confirms the new safety number. Display keeps working, and
  content signed under the old pin stays marked as it was.
- **Checks inside normal traffic** (replacing self-monitoring of the log):
  - each device reads its own account's bundle and device chain heads at every sync and alerts
    on any entry no device of the account made (each device knows its account's entries through
    the pin store);
  - every wrap, roster entry, chain record and envelope names the bundle hash it used, and the
    recipient's client alerts when it names a bundle or inbox key that isn't the recipient's own
    current one ("someone sealed to a key that isn't yours");
  - clients refuse any chain going back past its high-water mark and halt on a fork (EE17);
  - holders can compare chain-head safety numbers (EE17).
- **The org trust root** is pinned at the first admin's enrollment and shown to members (EE22).
- **The pinned KyPost sending keys** (EE10) come with the client build and the Krotri
  Verify-pinned web bundle, one per cell, only in releases, each signed by KyPost's offline
  release-signing key and refused after its `not-after`.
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

## Signed records

Every record below is signed under EE20, with label `kycalendar/e2ee/v2/<type>` and `msg` =
`bind(signer reference, org_id, …fields in this order)`.

| Type | Fields after the signer reference and `org_id` | Signed by |
|---|---|---|
| `bundle` | account ID, email (as normalized for account lookup), bundle version, previous bundle hash, identity key version, identity public key, account key version, account public key, inbox key version, inbox public key, device chain head hash | the identity key it names (and the previous identity key on an identity change, where available) |
| `device` | account ID, device sequence, previous hash, action (`add`/`revoke`), device ID, X-Wing public key, signing public key, client kind; for `revoke`, the list of (chain, head hash) revocation points | a verified device key in the chain (the first by the identity key) |
| `org-root` | root sequence, previous hash, action (`genesis`/`add-admin`/`remove-admin`/`re-root`/`domains`), admin account ID, admin bundle hash, sorted domain list | the first admin (genesis), an existing admin (`add-admin`, `domains`), another admin or the removed admin (`remove-admin`), the new admin (`re-root`, accepted per member) |
| `grant` | calendar ID, grant sequence, previous hash, action (`grant`/`revoke`), target kind, target ID, role | EE21 |
| `roster` | group ID, roster sequence, previous hash, action (`add`/`remove`), member account ID, member bundle hash, `compared` (`yes`/`no`) | EE21 |
| `chain` | scope (`calendar`/`group`), scope ID, version, previous hash, reason, public key, sorted holder list (kind, ID, bundle or group chain head hash), grant head hash, roster head hash | EE17 |
| `wrap` | scope, scope ID, version, target kind, target ID, target key version, target bundle hash, SHA-256 of the wrap ciphertext | the wrapper's device key |
| `slot` | account ID, slot ID, kind (`passkey`/`recovery`/`device`), slot public key, descriptor sequence, previous hash, action (`add`/`remove`) | a device key of the account (the identity key at enrollment); the first verified client after a web enrollment re-signs the slots the user keeps |
| `account-wrap` | account ID, slot ID, slot public key, account key version, SHA-256 of `key_slots.account_wrap` | a device key of the account (the identity key at enrollment). A passkey or recovery slot that an unverified web session writes is unsigned, so every client that opens any slot also checks the opened account key against the account public key in the account's signed bundle (EE19) and refuses a mismatch |
| `previous-key` | account ID, older version, newer version, SHA-256 of the `account_previous_keys` ciphertext | a device key of the account (as `account-wrap`) |
| `envelope` | the fields of EE8's envelope AAD | the sender's device key |
| `reply` | the fields of EE8's reply signature | the attendee's device key |
| `ledger` | account ID, ledger sequence, previous hash, SHA-256 of the sealed scheduling ledger | a device key of the account (as `account-wrap`) |
| `pins` | account ID, pin sequence, previous hash, SHA-256 of the sealed pin store | a device key of the account (as `account-wrap`) |
| `kypost-key` | cell, key version, public key, not-before, not-after | KyPost's offline release-signing key, pinned in builds (never a sending key) |

A client refuses a record whose signer isn't authorised for its type at that point in the
relevant chain, as well as one whose signature fails.

## Key flows

### First sign-in (enrollment)

1. The user signs in with KyIdentity. KyCalendar sees an account with no account key.
2. The client generates, on the device: the device keys (X-Wing and signing, on a verified
   client), the account key, the identity key and the inbox key. It also generates a recovery
   code (128 bits, at-rest E9).
3. The client seals the account key to the device key and to the recovery slot, and, on a
   verified client, the identity key to the device key only. In the browser, it also seals the
   account key to a passkey PRF slot. The passkey is the web unlock; a passphrase stretched in
   the browser is the fallback where PRF is missing (at-rest E8). The identity key is never
   sealed to the passkey slot or the recovery slot.
4. The client signs the first device chain entry and the first bundle (EE19), and makes the
   personal calendar's first key version and the default task list's, wraps them to the account
   key and signs their `create` records.
5. The client uploads the bundle, device chain, wraps and records, and an empty signed pin store
   with the org root pinned. The user types the recovery code back. An unverified web session
   erases the identity key now, unsealed (EE18).
6. The first admin of an org also signs the org root's genesis (EE22) from a verified client.
7. Only then does the server accept writes for the account (EE1).

### Adding a device

- **From another verified device (EE18):** both devices show a short authentication string
  that commits to both public keys, and a QR code where there is a camera. The user confirms the
  strings match on both screens. The enrolled device then seals the account key (and so the inbox
  key), the identity key and the pin store to the new device, appends a signed device-chain
  `add` and a new bundle. The account's other devices show the addition when they next sync.
  Without the comparison, a relay could insert its own device key.
- **With only the recovery code:** the new client opens the recovery slot itself (the account
  key, and so the inbox key and the pin store, but never the identity key), and the user must
  register a new passkey or device and may replace the code (at-rest Web flows). A verified client
  recovering an account with no verified device left makes a new identity key version, a new
  device chain and a new bundle; contacts see a key change (Launch trust). An unverified web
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
   applies the key-change block, wraps every kept version, appends a signed `share` record to the
   key-version chain (EE17), and uploads both.
4. **The server accepts a wrap only if** the wrapper holds the key it wraps, the target has the
   grant now, the chain record extends the current head, and the signature checks against a
   device key in the wrapper's device chain. Then it deletes the pending row and audits the share.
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

## Migration from server-sealed data

Hosted needs no migration (EE1): no hosted install has stored data, and hosted starts E2EE. This
section covers single-tenant installs that turned on the at-rest mode and later choose E2EE.

1. **The user's client opens the existing account key itself,** from the recovery slot or the
   passphrase slot (formats in `docs/CONTENT-ENCRYPTION-FORMAT.md`). The server doesn't unwrap
   anything.
2. **The client makes a new account key version and new keys** (device, identity, inbox) and
   signs its first bundle (EE19).
3. **For each calendar only this account holds, it makes a new calendar key version and
   re-seals every object** under it as one v2 base. It works in batches, with a `parts_version`
   CAS on each object, and resumes where it stopped.
4. **The server then deletes** the account's app-password, MCP, session, server-side passphrase,
   password and transition slots, and the wraps of the versions that a server-opened slot could
   reach, **except the account's wraps of shared calendars that step 5 skips**. The old account
   key stays as a signed `account_previous_keys` row sealed to the new version (EE4(2)), so the
   migrated holder's client opens those wraps itself.
5. **A shared calendar is skipped until every holder has enrolled E2EE.** No holder's migration
   converts it before then; it stays in at-rest mode for everyone, and the admin page shows it.
   The migrated holder's client reads and writes it in the v1 format, with the calendar key it
   opens through the old account key, while the holders who haven't migrated keep using it
   through the server as before.
   When the last holder enrolls, that holder's client converts it, with a `create` record whose
   holder set is the signed grants' (EE17, EE21).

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
  skeletons (EE3), sizes, wraps, signed records and ciphertext. To read content, the thief must
  break a device key, a passkey PRF output, the recovery code, or a browser-stretched passphrase
  (the weak point, at-rest E8). The deployment key (`KY_ENCRYPTION_KEY`) opens no content in
  hosted mode. Booking visitor names and notes are among what it can't read (EE14).
- **Krotri operator or staff:** the same as a stolen database, for KyCalendar, under
  `admin-signed` or `confirm` (EE7), except at a first contact (below). Under `server-roster`,
  whoever controls the roster can get a key for an account they control, and the claim for that
  org says so. Staff tooling that shows content isn't possible, and support works from metadata.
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
    Verify-pinned sessions aren't exposed to this;
  - **serve a modified booking page** that sends a visitor's name and note in the clear; booking
    pages claim protection from data theft only (EE14);
  - **forge a roster or grant row**, which gets it nothing under `admin-signed` or `confirm`
    (EE21), and a key under `server-roster` (EE7);
  - **inject content** sealed to a public key. Clients show it as not written by a holder (EE4),
    and an invitation without a valid sender signature as untrusted (EE8). Clients parse every
    opened base under the same limits the server applies to uploads, so malformed content from
    anyone, a holder included, is refused, not merged;
  - **change readable properties** (times, `PARTSTAT`) in a skeleton. A client compares the
    skeleton with its own base's skeleton and flags changes it didn't make and that no signed
    scheduling message explains;
  - **roll back or withhold objects.** Clients keep a per-calendar high-water mark of the sync
    sequence and refuse to go back, so a rollback is detected only within what a device has seen;
  - **keep advertising an old key version**, which clients and checking producers refuse once
    they have seen a newer one (EE17).
  It can't, for an account a client has already pinned, swap that account's keys without the
  key-change block (EE19, Launch trust); hand a holder a seed it knows (signed wraps, EE2); add a
  holder no authorised member signed for (EE17, EE21); or grant itself admin authority or remove
  an org's admins (EE22).
- **A malicious member** reads what they could read while a member. After removal, they read
  nothing written under a later version (EE9). A reader can't extend a key-version chain (EE17).
- **A lost or stolen device:** revoking it revokes that device's signing key from the revocation
  point, rotates the account and inbox keys and every calendar and group the account holds
  (EE9). It keeps what it already had. Until revocation, the device's own OS protections apply.
- **A compromised identity key** (taken from a device that wasn't wiped, or from a web session
  the account enrolled in) can sign bundles as the user. The account's own devices see a bundle
  or device entry they didn't make at their next sync, unless the server hides it (split view);
  rotating the identity key ends it, and contacts see that rotation as a key change.

## Residual risks

- **First contact (owner-accepted, 3 Dec):** a server malicious at first contact can substitute
  keys until a safety number is compared.
- **Split views (owner-accepted, 3 Dec):** undetectable until two devices compare or the KT log
  ships; detected when one client sees both branches.
- **Readable metadata:** times, recurrence, organizer and attendee addresses, `PARTSTAT`, status,
  sizes, the room marker, object counts, UIDs native apps choose and suite group calendar names.
  This is the price of keeping availability and scheduling on the server.
- **External invitations are ordinary email** once they leave KyPost (EE10).
- **Feeds are fetched and seen by the server** (EE15, Q3).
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
- **Lost secrets lose content.** There is no escrow (Q5).
- **Web sessions trust the served code** until Krotri Verify pins it.
- **Plaintext on devices:** native apps' own stores and the Android calendar provider hold
  plaintext, as any calendar app's do. Any Android app with calendar permission can read the
  mirrored events.

## What this costs

- **Hosted CalDAV, app passwords and server-side MCP go away.** Every desktop user installs the
  bridge, and every phone user installs an app or uses the web.
- **Losing every verified device is a key change for contacts** (EE2): the recovery code keeps
  the content, but the identity key is new, and contacts confirm it (or an admin re-approves).
- **Unverified web sessions sign nothing** (EE18). An account whose only client is an unverified
  web session (an iPhone user before the iOS app, without Krotri Verify) reads and writes its
  calendars, but can't create or share a calendar, approve a member, rotate a calendar or sign
  its invitations until it adds a verified client. Others can still share with it.
- **New builds:**
  - the bridge, as a Go daemon with a tray or menu-bar shell (packaging can follow
    `kydrive-desktop`'s Go core with a Qt/QML shell);
  - an Android app;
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
    submit endpoint for sealed iMIP that enforces booking constraints and applies `guest_link`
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
     - **a wrap or seal to an account or inbox key outside the target's signed bundle is
       refused**, as is one to a bundle signed by an identity key other than the pinned one;
     - an unsigned or wrongly signed `key_slots.account_wrap` or `account_previous_keys` row is
       refused;
     - a wrap with a bad or missing signature, or one signed by a key that is not in the
       wrapper's device chain, is refused;
     - a chain with a gap, a holder no authorised member signed for, a record #1 signed by an
       unauthorised member, or a version older than the high-water mark is refused; **a fork
       (two records on one head) halts writes**;
     - **a `share` or `rotate` record signed by a reader is refused, and a `rotate` whose holder
       set differs from the latest signed grants and rosters is refused**;
     - **the revocation cutoff:** a record signed by a revoked device after its revocation point
       is refused, one before it still verifies, and an envelope first received after the client
       learned of the revocation is refused;
     - **a part under a superseded key version that arrives after the `rotate` record is
       untrusted** (M2);
     - a part under a worker or inbox key is reported as untrusted whatever its label;
     - a worker's room-link patch, folded on one device, is still marked untrusted when a second
       device reads the folded base, and becomes trusted only after a holder accepts or edits it;
     - **parameter sidecar vectors**: reordered attendees, duplicate attendees and a sidecar for
       a wrong address merge as EE4(6) says or are flagged; **`CN` survives a skeleton-only
       `PARTSTAT` update**; the trust map covers parameters and whole `VALARM` children;
     - base container vectors, and a header over its cap is refused;
     - **envelope AAD**: changing any bound field fails to open; an envelope with an older
       `SEQUENCE`, or the same `SEQUENCE` and an older `DTSTAMP`, is refused; a reply whose
       signed `PARTSTAT` differs from the skeleton is flagged;
     - **the scheduling ledger:** after a `CANCEL`, a duplicate or earlier signed `REQUEST` with
       an equal or lower (`SEQUENCE`, `DTSTAMP`) doesn't revive the event, on the same device,
       after a fold, and on a second device that syncs the ledger;
     - a skeleton holds no `CN`, `VALARM`, `X-KY-REPEAT-FROM`, `X-KY-HABIT` or `X-KY-REF`, and a
       merge keeps every alarm of the alarm source, including across a `keep-alarms` base.
2. **P2, keys, enrollment and launch trust:**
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
       device revocation, nothing written afterwards opens with the revoked device's keys, its
       records after the revocation point are refused, and its earlier records still verify;
     - **the key-change block:** after a pinned account's identity key changes, sharing, roster
       signing and inbox sealing to it are refused until the user confirms the new safety number,
       and its existing events still display;
     - **the pin store:** a device added by SAS, and one restored with the recovery code, refuse
       a contact key the server swapped after the first pin, without a new first use; **after a
       recovery with no local state and no surviving device, from an authentic pin store older
       than a contact's verification, a substituted key for that contact stays blocked** for
       sharing and sealing until the user confirms a safety number;
     - **checks in normal traffic** (replaces "alerts on every device"): a bundle or device entry
       that no device of the account made raises an alert on a device that syncs it, and a wrap
       or envelope naming a bundle or inbox key that isn't the recipient's own raises an alert;
     - **the org root:** an `add-admin` without an existing admin's signature is refused; **when
       the server's admin list drops every admin with no signed record, clients stay
       `admin-signed`, refuse roster records signed by a non-admin holder and show no re-root
       prompt**; a signed `remove-admin` of the last admin makes clients behave as `confirm` and
       show the notice; a re-root is used only after the member approves;
     - **the KyPost key pin:** a `kypost-key` record signed by a previous sending key rather than
       the release-signing key is refused; one signed by the release-signing key but past its
       `not-after` is refused; and the client never accepts a sending key from the KyCalendar
       server.
3. **P3, sync API and sealed writes:**
   - what it builds: `/api/e2ee/v1/` (EE13); refusal of non-sealed writes in hosted mode (EE1);
     server validation of skeletons (EE3); quotas on stored bytes and the size bound (EE16); no
     CalDAV or legacy plaintext route mounted in hosted mode (EE1).
   - Tests: a plaintext PUT is refused. **A skeleton carrying `SUMMARY`, `CN`, a `VALARM` or a
     marker EE3 seals is refused** (M3). **The hosted route list has no `/dav/`,
     `/.well-known/caldav`, `/api/events`, `/api/tasks`, `/api/calendars/{id}/events`,
     `/api/calendars/{id}/tasks`, `/api/calendars/{id}/import` or `/api/export` route** (F12). A recurring object whose overrides were folded into its base
     stays writable under the bound (F11). A database, WAL and backup made after a session that
     wrote events with a marker title hold no copy of the marker (the suite's grep test). A
     cross-org and cross-cell matrix with valid bodies is refused on every route.
4. **P4, sharing (CE5):**
   - what it builds: group keys, pending shares (including `(calendar, group)`), the signed grant
     and roster chains, share policy, removal and `rotate_required`, and the "Shared with" list
     with audit (EE6, EE7, EE9, EE21, EE22).
   - Tests:
     - the at-rest CE5 tests (at-rest Phased build plan 5), re-run with client-made wraps;
     - a new member reads every kept version after a holder comes online, and not before;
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
       without its member list;
     - **with only a reader holder online, a pending calendar share stays pending and is
       completed when an editor or manager comes online**; a pending group-member share is
       completed by any group member;
     - removing a grant rotates the calendar, and the group's members read nothing written
       afterwards;
     - **a group calendar whose last grant was removed and then granted to a different group is
       handed over by a former member and rotated by the new group's first editor; the former
       group reads nothing written after that rotation, and a `handover` outside EE6's
       conditions is refused**;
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
     content, and KyPost sealed sending with pinned keys (EE10).
   - Tests:
     - an invitation's free/busy shows on the recipient's side before any recipient device is
       online;
     - an envelope without the sender's valid signature is shown as untrusted, and a replayed
       older envelope is refused;
     - **an address in the org's signed domain list, or in a signed roster, is never sent as
       external mail, whatever the server reports** (replaces "verified account in the org");
     - **an internal recipient who hasn't enrolled gets a skeleton-only envelope, the content
       waits, and no external mail is sent**; it is delivered after they enroll, as a completion
       that applies even when the recipient synced the skeleton first, and a second completion or
       one with another skeleton hash is refused;
     - **a reply's `COMMENT` never appears in a part or base of a shared calendar**;
     - **in hosted mode, an RSVP card answer, an out-of-office auto-tentative and an
       out-of-office event store no text** beyond the skeleton;
     - the outbox, at every state, holds no marker title;
     - a pending payload is gone at 24 hours for a suspended org;
     - dedupe keys are random;
     - folding an unanswered invitation leaves the sender charged and the recipient's usage
       unchanged, including when the recipient's quota is full; the charge moves only with the
       recipient's own answer;
     - an organizer update keeps the attendee's alarms after the client merges.
   - Cross-repo, in KyPost's own tests: inbound iTIP for an unenrolled account is deferred, then
     fails visibly when retention ends.
6. **P6, producers:**
   - what it builds: booking pages sealed in the browser with the staging contract (EE14); room,
     meeting and feed provenance (EE15); generic KyMessages titles, with the real title sent only
     from the client when the organizer chooses it; sealed calendar names (EE3).
   - Tests: a hold, a confirmed booking and a reschedule leave no visitor name or note readable in
     the database. Across booking, mailing and a manage-link reschedule, no request to KyCalendar
     contains the copy key or the plaintext manage link. **A hold confirmed after a rotation keeps
     its parts under the hold's version and opens for holders.** **KyPost refuses a booking iMIP
     with another From, a second recipient, another recipient, another UID or times, another
     `METHOD`, or a summary without the type's name** (in KyPost's tests, driven by KyCalendar's
     call). The guest link arrives in the mail through `guest_link`. A KyMessages room created
     without the choice carries the generic title. **A client-created calendar's name and
     description aren't readable in the database.**
7. **P7, clients:**
   - what it builds: the bridge (EE12) and its loopback checks; the Android app; the iPhone answer
     (Q7); client search (EE16); local MCP (EE11).
   - Tests:
     - the CE1 client corpus (Apple, Google, Outlook, Thunderbird and DAVx5 exports, at-rest
       Phased build plan 1) round-trips byte for byte through the bridge over CalDAV;
     - **a native PUT that changes one property keeps every other property's trust entry**;
     - the server's object names are random, not the native hrefs;
     - a request with a foreign `Host` or a browser `Origin` is refused;
     - a write with the server unreachable is refused, and reads keep working;
     - the real-device interop gate (Apple Calendar, Thunderbird, Outlook with a CalDAV plug-in,
       DAVx5) is run by an operator with real devices.
8. **P8, migration and claims:**
   - what it builds: single-tenant migration (section above); `export-org` and `open-export` for
     sealed archives; the published metadata contract and claims register entries, with the
     launch trust claims and owner-accepted limits; and updates to `docs/ASSURANCE-CASE.md`,
     `docs/STRONG-CRYPTO.md`, `docs/CLIENTS.md` and `AGENTS.md`.
   - Tests: a migrated account has no server-opened slot left, and every object of a converted calendar
     opens only under the new versions. An interrupted migration resumes. **A shared calendar is not converted
     while any holder hasn't enrolled, and a holder who migrated first still reads and writes it
     until it converts.** An `export-org` archive opens on a client with the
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
  rule and the sharing flow. Replayed envelopes after a cancellation are refused by the
  scheduling ledger (EE8), and a lost rotation race is not a fork (EE17). A recovery with no surviving device
  blocks sharing to contacts missing from the restored pin store (Launch trust), and a group
  calendar with no current holder is handed over under EE6's `handover` rule. Deferred
  content for an unenrolled recipient arrives as a completion envelope (EE8, EE23).
- **Council round 2** reviews this revision before any build PR. Every Critical and High finding
  of that round needs a fix in the spec, or the owner's written acceptance.
