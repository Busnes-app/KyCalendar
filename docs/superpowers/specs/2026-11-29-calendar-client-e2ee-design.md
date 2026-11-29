# Client-side end-to-end encryption and shared calendar keys, KyCalendar design

Date: 2026-11-29. **Status: approved by the owner, 29 Nov 2026.** A council review still comes before any build
PR (Review status). Docs only; nothing here is built.

This spec designs true client-side end-to-end encryption (E2EE) for KyCalendar: devices hold the
keys and the server never decrypts. It also designs shared and group calendar keying (CE5). It
builds on the at-rest design (`2026-11-22-content-encryption-design.md`, "the at-rest spec"),
whose formats, skeleton split and part lists it keeps, and replaces the parts of it that need the
server to unwrap keys. That spec's section "Leaving the door open for option 1" is where this one
starts.

Line references are to KyCalendar `origin/main` at `344dc8a`. "Unverified" marks a claim this spec
did not check in code or on a device.

## Owner decisions (fixed, not reopened here)

- **Hosted KyCalendar is end-to-end encrypted before launch.** Keys are held by clients, and a
  client-side CalDAV bridge keeps native calendar apps working. The product is not relabelled as
  encryption at rest.
- **Shared and group calendar keying (CE5) is built before launch.** Sealing never ships with
  sharing missing.
- **Attendee display names are sealed.** Where a title surfaces in another app (a KyMessages
  room), it is generic by default, and the real title is sent only when the user chooses to.
- Suite decisions this spec depends on:
  - **Key transparency.** A witnessed key-transparency log, with a witness outside Zentri staff,
    anchors first-sight keys before launch. It is designed in ky-primitives
    (`docs/superpowers/specs/2026-11-29-key-transparency-design.md`, in progress).
  - **Web decryption.** A web app may decrypt with a "not verified" notice, and the claim reads
    "verified with Zentri Verify or our apps".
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

## Summary

The server keeps doing everything that needs only times. It stops doing everything that needs
content.

- **Devices own the keys.** Each device has its own key pair. The account key is sealed to each
  enrolled device, to the passkey (opened in the browser) and to the recovery code (opened on the
  client). The server stores wraps it cannot open. There are no app-password, MCP, session,
  server-side passphrase or transition slots in hosted mode.
- **Clients split and seal.** A client splits each object into the readable skeleton and the
  content (at-rest spec E1, E2, tightened in EE3), seals the content under the calendar key, and
  uploads both. The server checks sizes and stores them. It serves the skeleton to free/busy,
  booking availability, rooms and the scheduling planner, exactly as today.
- **Native apps talk to a local bridge.** On a desktop, `kycalendar-bridge` serves CalDAV on
  loopback to Apple Calendar, Thunderbird, Outlook (through a CalDAV plug-in) and others, and
  syncs sealed objects with the server. On Android, an app syncs into the system calendar. iPhone
  gets its own app, which is not a launch blocker (Q7).
- **Producers that are not the user seal to public keys.** These are inbound invitations, booking
  pages, rooms, feeds and KyMessages room links. They seal to a calendar's or an account's public
  key, so they can write content but never read it. When the producer is a browser (the booking
  page), the content is sealed in that browser.
- **Sharing is client-to-client, and membership is signed.** A holder's client wraps the calendar
  key to a new member's account key, verified in the key-transparency log, and signs the wrap.
  Each calendar key version carries a signed, hash-chained record of who holds it (EE17). A
  member is added only under an org admin's signed roster entry or a holder's approval (EE7), never
  on the server's word alone. A removal deletes the wrap and makes the next holder online rotate
  the calendar key.

| Who | Can read content today (at-rest, when built) | After this spec |
|---|---|---|
| Stolen database, WAL, replica, backup or capsule | the at-rest spec's exceptions (transition window, queued messages, holds) | nothing; times, addresses and sizes only |
| Zentri operator or staff (KyCalendar) | as a stolen database, plus a running server's requests | as a stolen database, unless the org opts into `server-roster` (EE7) |
| Zentri operator (KyPost) | external invitations and inbound mail | unchanged: KyPost sends external invitations and receives inbound mail (EE10) |
| Compromised running server | everything in requests it handles | content that is server-originated (inbound mail, feeds) as it arrives, and what modified web code can take from a web session (EE11) |
| Native calendar apps | work directly against the server | work through the bridge or the Android app |

## Decisions this spec makes

| # | Decision | Why |
|---|---|---|
| EE1 | **Hosted mode is E2EE only, from the first write.** A hosted org's accounts enroll a first device at their first sign-in, and nothing can be written before that. The server refuses every object, outbox row and booking hold that is not in the sealed format. Hosted mode has no legacy rows, no sweep and no transition. A single-tenant install keeps the at-rest mode as a choice and names it "encryption at rest" (Q8). | No hosted install has run yet, so hosted starts with no plaintext to migrate. A plaintext state that is normal, or a fallback to it, would make the claim false for whoever falls into it. |
| EE2 | **Key hierarchy.** device key → account key → (group key) → calendar key → content. There are seven kinds of key. **Device key:** an X-Wing key pair per device, generated on it and kept in the OS key store where one exists (Keychain, Android Keystore, Secret Service, Windows DPAPI). **Account key:** X-Wing, versioned, as today, sealed to each device key, to a passkey PRF slot and to the recovery slot. **Account identity key:** a signing key (algorithm from the key-transparency spec; recommend hybrid ML-DSA-65 + Ed25519) that signs the account's device list, every wrap the account makes, and every calendar key version it creates. Its public half and the account public key are published in the key-transparency log. **Scheduling inbox key:** X-Wing, per account, versioned, published in the log; senders seal invitations to it (EE8). **Group key:** X-Wing, versioned, per group (EE6). **Calendar key:** a 32-byte seed per version, giving the X-Wing pair and the AES key exactly as format v1 does. **Booking key:** per booking, as in the at-rest spec. | It is the at-rest hierarchy with the server-opened slots removed and signatures added. A key the server serves can't be trusted by a client unless the client can check who made it: HPKE base mode does not authenticate the sender. Without signatures, a server could wrap a seed it knows to a holder, and the holder would then seal new content under a key the server holds. |
| EE3 | **Readable metadata (the hosted metadata contract).** The skeleton keeps the at-rest spec's E1 allowlist, except for two changes. First, `ATTENDEE` and `ORGANIZER` keep their addresses and the parameters scheduling needs (`PARTSTAT`, `ROLE`, `RSVP`, `CUTYPE`, `SCHEDULE-AGENT`, `SCHEDULE-STATUS`), and their `CN` and every other parameter become content. Second, `VALARM` becomes content entirely, because no server code reads alarms (there is no server-side reminder). v2's merge rule changes with it: a component's alarms are the `VALARM` children of the alarm-source base's matching component (the newest base not marked `keep-alarms`, as v1), taken whole, never from the skeleton. `keep-alarms` stays a part flag that a client's merge and fold obey; the server writes skeletons only and never merges. `alarm_bytes` is not derived for v2 rows (EE16). Everything else readable stays as it is, and the contract is published in the claims register. Clients make every new UID random. | Display names are sealed. Addresses stay readable because the server routes invitations, resource answers and replies by them, and the mail system sees them anyway. Sealing alarms removes trigger times from the readable set at no cost. Readable UIDs must carry nothing about the content. |
| EE4 | **Format version 2.** It keeps v1's suite (X-Wing, HKDF-SHA256, AES-256-GCM), its part list, its patch operations and its merge rules. It changes five things. (1) Every AAD binds `org_id` as well as the global IDs, which v1 leaves to callers. (2) Holder, group and device wraps, and calendar key version records, carry the wrapper's account ID, identity key version and a signature over `bind(format, wrap fields, ciphertext)`. (3) A part's key reference can be a calendar AES key version, a worker key, or an account's scheduling inbox key version (EE8). (4) A part carries a provenance label (`client`, `mail`, `booking`, `feed`, `room`, `meeting`), bound in its AAD. **Trust comes from the key reference and the sealed trust map, never the label:** a part under a worker key or an inbox key could have been written by anyone with the public key, the server included, and is shown as such whatever its label says. An envelope part also carries its sender's signature (EE8). **Trust survives folds.** In hosted mode only clients fold. A v2 base sealed under the calendar AES key carries, inside its plaintext, a trust map: for each component and content property, either `holder` or the source it came from (`mail`, `booking`, `feed`, `room`, `meeting`, or `signed:<account>` for a verified envelope). A fold copies each property's entry from the part it took the property from, so content the server could have written stays marked untrusted after re-sealing, on every device. An entry becomes `holder` only when a holder edits that property or explicitly accepts it. The map is inside the AES seal, which only holders can write, so the server can't upgrade it. (5) Skeletons and the alarm merge follow EE3. v2 lives beside v1 in `internal/contentkey` and `internal/skeleton`, with its own test vectors. A server never writes v1 in hosted mode. v2 needs a new migration: `calendar_key_holders` gains group holders and wrapper/signature columns, `pending_key_shares` gains group rows, and the key-version chain (EE17) gets its own table. | Org binding closes the gap the format document states (`docs/CONTENT-ENCRYPTION-FORMAT.md`, "Tenant and organization binding"). A label the server could set is a display hint at best. Never edit v1 or a merged migration: v1's vectors are stored and released. |
| EE5 | **One implementation of the formats.** The bridge, the Android core and the browser all use the Go code in `internal/contentkey` and `internal/skeleton`, through three builds. The bridge is the same module (`cmd/kycalendar-bridge`). The browser uses a WebAssembly build of the same packages. Android uses a `gomobile` binding (unverified for size and startup). A second implementation exists only if a platform can't run Go, and it must pass the same vectors. | The split, merge and sizes are subtle: the at-rest spec's merge rules took several PRs. Two implementations would drift, and a client that merges differently writes the wrong content back. WebCrypto has no ML-KEM, so the browser needs code either way. |
| EE6 | **Group keys (CE5).** A grant to a group wraps the calendar seed to the **group key**, and a direct share wraps it to the holder's account key. Every member's account key holds a wrap of the group key. **Adding a member** wraps every kept group key version to the new member. Any member's client does it, after checking three things: the new member's account and identity keys in the key-transparency log; that the server's membership list includes them; and the org's share policy (EE7). The wrap is signed and audited (`calendar_key_shared` / `group_key_shared`). **Removing a member** deletes their group key wraps on the server at once, as an access decision, and marks the group `rotate_required`. The next member online makes a new group key version, wraps it to the remaining members, and rotates every calendar key granted to the group (EE9). **Removing a grant** (a group loses a calendar) rotates that calendar the same way, so the group's members read nothing written afterwards. **Group calendars outlive their group** (at-rest E13): when the last grant goes, the calendar seed's wrap to that group stays as a *former* wrap, usable only to complete the next grant's shares, until another current holder has the seed. A former wrap never receives a newer version. | With a group key, a join costs one wrap per kept group version, not one per calendar and version. A suite group with 40 calendars stays cheap. The server's membership list decides who may fetch ciphertext. The client's checks decide who gets keys. Neither is enough alone. |
| EE7 | **Who may be given a key: share policy, per org, shown to members.** The server's membership list decides who may fetch ciphertext. It never decides alone who gets a key. **`admin-signed` (default for business plans):** each org has an **org trust root**, the identity keys of its admins. The first admin's key is pinned at org creation and published in the log; every later change to the admin set is signed by an existing admin. When KyIdentity reports a membership change, an admin's KyCalendar client shows it ("Ana joined Sales"), and the admin approves it, one click for a batch. The client then signs a roster entry (group, member, member's identity key, roster sequence). A member's client completes a share only under a valid signed entry. **`confirm`:** a holder approves each new member themselves. **`server-roster` (opt-in, labelled):** clients trust the server's list. This is for orgs that want no approvals and accept that whoever controls the roster can get a key. Personal shares (my calendar to a person) are always explicit and signed by the sharer. Every completed share is in the key-version chain (EE17), which every holder's client checks, so "Shared with" comes from signed records, not from the server's say-so. | Signatures alone prove only that *some* logged account signed. They don't prove it was allowed to. Without an authority outside the server, an operator could add an account it controls to a roster and have clients wrap keys to it. An admin approval costs one click per hire and keeps the week-one path working. Orgs that want zero friction choose `server-roster`, and the claim register says what that gives up. |
| EE8 | **Scheduling (iTIP) moves to clients, with readable envelopes.** The organizer's client (the bridge, the Android app or the web) plans messages with the planner that already exists (`internal/itip`, `internal/davbackend`). The bridge reuses it as is (EE12). **For each internal recipient** it sends an *envelope*: the readable skeleton of the message (method, UID, sequence, times, organizer, attendee addresses and `PARTSTAT`) and its content sealed to the recipient's scheduling inbox key. The client gets that key from the server and checks it in the log. **Whether a recipient is internal is decided by the client** (the address has a verified account in the log for this org), never by the server, so a server can't turn an internal invitation into a plaintext external one. **The envelope is signed** by the organizer's identity key over the skeleton, the ciphertext and the recipient. The recipient's client verifies it before folding and shows unsigned or wrongly signed content as untrusted. At delivery the server writes the envelope's skeleton into the target calendar (the recipient's personal default calendar; never a shared calendar), as delivery does today, and stores the signed, sealed content as a part whose key reference is the inbox key (EE4). The server writes skeletons only; it merges nothing. **The inbox private key** is sealed to the account key, so every device of the account opens it. The recipient's next client open re-seals the part under the calendar key, as a fold (at-rest E4), so free/busy, rooms and `PARTSTAT` stay correct with no device online. An organizer's update to an existing copy is a `keep-alarms` base, as in CE3, which the recipient's client merges with the copy's sealed alarms (EE3). **Rooms and resources** receive skeletons only, as today, because they have no device and no one reads their content. **Replies** carry only the readable `PARTSTAT` change, plus an optional `COMMENT` sealed to the organizer's inbox key and signed. **For external recipients**, see EE10. | The server keeps doing what needs only times (free/busy for an invitation nobody has opened yet, room conflicts, `PARTSTAT` from replies), and never sees content. A sender doesn't know which of the recipient's calendars receives the invitation, so it seals to the account's inbox key, and the recipient's own device moves it to the calendar key. The existing outbox, delivery and dedupe machinery stays, carrying only skeletons and ciphertext. |
| EE9 | **Rotation and revocation are forward-only and run on clients.** Five events lead to a rotation. (1) **Revoking a device** (or its loss) deletes its wraps on the server, then another device rotates everything that device held: a new account key version (the old one sealed to the new, as `account_previous_keys`), a new identity key and inbox key with log entries that revoke the old ones, and `rotate_required` on every calendar and group the account holds. A device can't be revoked from itself or from an unverified web session alone (EE18). (2) **Removing a member, or a grant,** marks the calendar (or the group, EE6) `rotate_required`. The next holder online makes a new calendar key version, wraps it to the current holders and signs its chain record (EE17). Until then the server refuses client writes under the old version (`409 rotate_required`; the client rotates and retries). Two holders rotating at once race on the chain's next sequence number, and the server keeps the first (compare-and-set); the second re-reads and uses it. (3) **Resetting encryption** (every secret lost) works as at-rest Web flows "Reset encryption": the account gets new keys and a new log entry, and getting shared calendars back needs a holder's approval (or, under `admin-signed`, an admin's new roster entry), never `server-roster` alone. (4) **Scheduled rotation:** none; there is no exposure that time adds. (5) **A server-originated write** seals to the newest version in the signed chain. Producers that can check the chain (clients, booking pages, KyPost's edge) refuse a version older than their high-water mark. In the window between a removal and the rotation, it is the old version (Residual risks). Old content is not re-sealed by default: a removed member or a revoked device could already read it. A holder can choose "re-seal history" for a calendar, which re-seals every object under the current version in batches. | Rotation needs a seed, and only clients hold seeds. Making the server refuse old-version writes turns a lazy rotation into a prompt one: the first holder who writes rotates. Re-sealing history protects nothing the removed party did not already hold, unless they kept no copy. It is offered, not forced. |
| EE10 | **External invitations are sent by KyPost from ciphertext the KyCalendar server can't open.** The organizer's client builds the iMIP message (the plaintext external recipients get, as with any calendar). It seals the message to **KyPost's sending key**, the public key of KyPost's outbound edge for the cell, published in the key-transparency log, so a client checks it there, not on the KyCalendar server's word. It queues it in the outbox. KyCalendar hands the ciphertext to KyPost, which opens it only to send it. **The outbox never holds readable content.** Internal rows hold envelopes (EE8), external rows hold ciphertext for KyPost. Every payload is deleted at delivery. A pending payload is deleted at 24 hours whether or not delivery is paused, for example for a suspended org. The dedupe key is a random message ID the client chooses, never derived from content. The sender sees, before sending, "Details go to example.com by ordinary email." | Mail to people outside Zentri is plaintext by nature, and KyPost sees it as it sends, so an external invitation is not end-to-end encrypted, and the claim says so. What this removes is every copy at rest in KyCalendar: the database, WAL, standby and backups. Dedupe keys carry no content. |
| EE11 | **Clients and where they decrypt.** **Desktop:** `kycalendar-bridge` (EE12). **Android:** a KyCalendar app that runs a sync adapter into `CalendarProvider`, so the stock and third-party calendar apps work. It keeps sealed objects and keys in app storage, and only the events it mirrors are in the provider. **iPhone and iPad:** Q7. **Web:** the existing web app decrypts in the browser through the WebAssembly build (EE5), unlocking with a passkey PRF or the recovery code. Under the suite's web rule, it shows the "not verified" notice unless KyVerify pins its code. **MCP and bots:** the bridge offers a local MCP server under its own device key, paired like any device. Hosted mode has no server-side MCP that reads content. | A native calendar app needs plaintext on the device, so the bridge and the Android app put it there and nowhere else. Server-served web code is the weak point of every web E2EE product. The suite has already decided how to state it. |
| EE12 | **The bridge is a single-user KyCalendar on loopback.** It runs the same `davbackend`, `store` (SQLite) and planner the server runs, as one local user. `store`'s unlocked path today opens server-side slots (app password, session), which hosted mode removes, so the bridge needs a new seam: a key provider that hands `store` the calendar keys the device already holds, instead of a credential to open. With it, CalDAV, `text-match`, `calendar-query`, multiget, sync-collection and task search run locally on the server's own code (unverified: how much of `store` assumes a server configuration; P7 measures it). Its sync engine mirrors sealed rows with the hosted server, through the sync API (EE13). It writes through: a native app's PUT returns only after the hosted server accepted the sealed write, and a conflict there becomes a `412` to the app. When the server can't be reached, the bridge serves reads from its mirror and refuses writes (`503`, Q6). **Local safety:** it listens on `127.0.0.1` only. It refuses a `Host` other than `localhost`/`127.0.0.1` (DNS rebinding) and any request with a browser `Origin`. It gives each native app its own random local password, shown once. Its mirror stores the sealed form, with keys under the device key, and plaintext exists only in memory and in the native apps' own stores. | Reusing the server code means the bridge's CalDAV behaviour is the server's, which the interop fixtures already test. It's the cheapest route to "native apps still work". Write-through avoids a second conflict model in v1. Loopback servers are reachable from web pages and other local users, and the checks above are the usual defence. |
| EE13 | **A sealed sync API, beside CalDAV.** It lives under `/api/e2ee/v1/`, authenticated with the device's KyIdentity session and a device-bound proof (DPoP-style, recommend). It offers: a change feed per calendar (the existing `calendar_changes` sequence and RFC 6578 sync tokens), with `limit` paging; object GET and conditional PUT and DELETE of skeleton plus parts (`If-Match` on the ETag, `parts_version` CAS); key material (wraps addressed to this device or account, calendar key version records, pending shares); and the outbox submit (EE8, EE10). Every route checks the org's cell (`KY_CELLS`) and the caller's org, like every other route. Page sizes are capped, and an XML body is never parsed. Hosted mode does not mount CalDAV. | A device needs rows as stored, which CalDAV can't express. Hosted mode serves no plaintext, so a CalDAV endpoint would serve skeletons that native apps would write back over content (at-rest E10). Paging and caps from day one keep this API free of the request-ceiling work CalDAV still needs. |
| EE14 | **Booking pages seal in the visitor's browser.** The booking page fetches the host calendar's signed public key and the booking type's public fields. In the visitor's browser it seals: the visitor's name and note as the hold (to the host calendar's key); the event content (to the host calendar's key); the booker copy (to a booking key it makes); and the booker's invitation iMIP (to KyPost's sending key, EE10). **The manage link carries two separate secrets, and the server never sees the one that decrypts.** The browser generates both. The *access token* authorizes manage requests, and the server stores only its SHA-256. The *copy key* unwraps the booking key, and it travels only in the link's URL fragment, which browsers never send to the server. The browser puts the whole link in the booker's invitation mail, sealed to KyPost's sending key, so KyCalendar never handles the link. On the manage page, the browser reads the copy key from the fragment, opens the booker copy locally, and sends the server only the access token and ciphertext. The server stores only ciphertext, plus the visitor's email, which the confirmation link is mailed to, and which it clears at confirmation as today. A reschedule or cancel on the manage page is built in the visitor's browser from the booker copy, the same way. Mail the server writes itself (the confirmation link, the host's notice) carries only the public booking type name and the times. | The visitor is the only party who knows the name and the note. Sealing them in their browser means the server never holds them, even for the 15 minutes of a hold. The page is served by the server, so the suite's web rule applies to it as to the web app. |
| EE15 | **Server-originated content that stays.** Four producers still write content on the server. **Feeds** are fetched and sealed by the server, which sees the feed URL and content (Q3). **Rooms** write a `LOCATION` patch with the room's public name. **KyMessages room links** are a `conference` patch: the room URL is a readable marker, `X-KY-ROOM`, so the sync compares it without reading content. The room title is generic (`Meeting`) unless the organizer chose to send the real title, which their client then sends to KyMessages itself. **KyPost task flags** become a KyPost client action: the KyPost client seals the task to the inbox list's calendar key and sends it through KyPost's signed integration call. Each carries its provenance (EE4), and the metadata contract lists all four. | Each of these is either public (a room's name), owned by another app that already has the value (KyMessages has the URL), or fetched from a third party. Listing them is the honest claim. Inbound mail is sealed at KyPost's edge to the owner's key, so KyPost's server has no plaintext flag to forward. |
| EE16 | **Search, free/busy and quotas.** **Search** runs on clients only. The bridge and the Android app search their local stores, and the web keeps an index in IndexedDB under a non-extractable WebCrypto key for that session. **Free/busy, presence, booking availability and room conflicts** read skeletons on the server, unchanged. **Quotas** in hosted mode count stored bytes: skeleton plus sealed parts. **`MaxObjectSize`** is enforced twice. Clients refuse to write or merge an object whose merged plaintext would pass it. The server, which can't merge, bounds what a merge can produce from what it stores: a merged object is at most the parts' sealed lengths times (1 + the skeleton's overrides), the same shape as the at-rest bound for unrecorded parts, and the server refuses a write past `MaxObjectSize` by that bound. A plaintext size declared by a client is never used for accounting. **Envelopes** (EE8) count against the sender's quota and the existing per-sender invitation caps, as internal invitations do today (`AGENTS.md`, internal delivered invitations). The delivered copy keeps the sender as its sponsor through every fold, re-seal and sync: a fold is not a response. The charge moves to the recipient only when the recipient's own authenticated write changes their own `PARTSTAT`, in the same transaction that checks the recipient's quota. A response refused for quota leaves the sender charged. | Search over sealed content on the server would need searchable encryption, which leaks what this spec is trying to hide. Times are readable by decision, so availability needs nothing new. The server can't measure plaintext, so its limit is a bound it can compute, and a sender can't fill a recipient's quota by inviting them. |
| EE17 | **Every calendar and group key version has a signed, hash-chained record.** The record lists the version number, the public key, the holder set (accounts and groups, each with identity key version), the previous record's hash, and the reason (`create`, `share`, `rotate`, `reset`). A holder of the previous version signs it, under a roster entry or approval where EE7 needs one. The first record is signed by the creator. Clients verify the whole chain from the first record, keep a high-water mark per calendar, and refuse a version, a holder or a public key the chain doesn't reach. The server stores the chain and can't extend it. | This turns "who has the key" from a server table into something the server can't forge or roll back unnoticed: a client that has seen version 7 refuses to be told 6 is current, and a holder no holder signed for never gets a wrap. |
| EE18 | **Device changes need a verified client.** A device is added only from an already enrolled bridge or app, or from a web session whose code KyVerify has pinned. The short authentication string commits to both public keys (each side commits to its key before seeing the other's), so a relay can't swap either. A device add or revocation from an unverified web session is refused unless the account has no other device. Every device of the account shows "a new device was added" with its fingerprint. Clients monitor the log for their own account's keys and alert on an entry they didn't make. | The web code is served by the server (EE11). Letting it add devices would turn a one-session exposure into lasting account access. Self-monitoring is what makes a log catch a key the operator inserted. |

## Key flows

### First sign-in (enrollment)

1. The user signs in with KyIdentity. KyCalendar sees an account with no account key.
2. The client generates, on the device: the device key, the account key, the identity key and
   the inbox key. It also generates a recovery code (128 bits, at-rest E9).
3. The client seals the account key to the device key and to the recovery slot. In the browser,
   it also seals it to a passkey PRF slot. The passkey is the web unlock; a passphrase stretched
   in the browser is the fallback where PRF is missing (at-rest E8).
4. The client makes the personal calendar's first key version and the default task list's, wraps
   them to the account key and signs them.
5. The client publishes the account, identity and inbox public keys and the device to the
   key-transparency log, and uploads the wraps. The user types the recovery code back.
6. Only then does the server accept writes for the account (EE1).

### Adding a device

- **From another verified device (EE18):** both devices show a short authentication string
  that commits to both public keys, and a QR code where there is a camera. The user confirms the
  strings match on both screens. The enrolled device then seals the account key (and so the inbox
  key) to the new device, signs a device-list entry and publishes it. Every other device of the
  account shows the addition. Without the comparison, a relay could insert its own device key.
- **With only the recovery code:** the device opens the recovery slot itself, and the user must
  register a new passkey or device and may replace the code (at-rest Web flows).

### Sharing and membership (CE5)

1. **A grant or a membership change** queues pending shares: per (group, member) for groups, and
   per (calendar, account) for direct shares. Migration 38's `pending_key_shares` has only the
   second shape, so v2's migration adds the first (EE4).
2. **Under `admin-signed`,** an admin's client approves the change and signs a roster entry (EE7).
   Under `confirm`, the approving holder signs instead.
3. **Any holder's client that comes online** fetches its pending shares. For each one it re-reads
   the grant and the membership from the server, verifies the target's keys in the log and the
   roster entry or approval the policy needs, wraps every kept version, appends a signed `share`
   record to the key-version chain (EE17), and uploads both.
4. **The server accepts a wrap only if** the wrapper holds the key it wraps, the target has the
   grant now, the chain record extends the current head, and the signature checks against the
   wrapper's published identity key. Then it deletes the pending row and audits the share. The
   server's checks are for access; the clients' checks of the chain are what make the share
   trustworthy.
5. **A member who has not enrolled** gets no wrap. Their share stays pending until they enroll.
6. **Removal** is described in EE6 and EE9. **Deleting a group or its last member** warns the admin
   when the calendar would lose its last holder, as at-rest E13 does.

### Org lifecycle

- **A departing member's personal calendars** are readable only by their holders. Erasure deletes
  their wraps. Shared calendars pass to another holder, who already has their own wrap.
- **Org admins get no key to members' content.** There is no org recovery key at launch (Q5).
- **`export-org`** exports skeletons, sealed parts, wraps and log proofs: an archive that each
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
2. **The client makes a new account key version and new keys** (device, identity, inbox), and
   publishes them to the log where the install has one.
3. **For each calendar the account holds, it makes a new calendar key version and re-seals every
   object** under it as one v2 base. It works in batches, with a `parts_version` CAS on each
   object, and resumes where it stopped.
4. **The server then deletes** the account's app-password, MCP, session, server-side passphrase,
   password and transition slots, and the wraps of the versions that a server-opened slot could
   reach.
5. **A shared calendar moves when its last holder has moved,** as the at-rest protection point
   does (at-rest E11). Until then it stays in at-rest mode for everyone, and the admin page shows
   it.

**Limits, stated plainly:**
- The server could read this content while it ran in at-rest mode. Re-sealing protects copies made
  after the migration, not ones made before it.
- Backups taken before the migration still open with the old keys and the deployment key. Expire
  them (the suite's backup decision already expires transition-window backups).
- Native apps on that account move to the bridge at step 4, because their app passwords stop
  working.

## Threat model

- **Stolen database, WAL, replica, physical backup, capsule or `export-org` archive.** It gets
  skeletons (EE3), sizes, wraps, signatures and ciphertext. To read content, the thief must break a
  device key, a passkey PRF output, the recovery code, or a browser-stretched passphrase (the weak
  point, at-rest E8). The deployment key (`KY_ENCRYPTION_KEY`) opens no content in hosted mode.
- **Zentri operator or staff:** the same as a stolen database, for KyCalendar, under
  `admin-signed` or `confirm` (EE7). Under `server-roster`, whoever controls the roster can get a
  key for an account they control, and the claim for that org says so. Staff tooling that shows
  content isn't possible, and support works from metadata. KyPost is a separate boundary: it sends
  external invitations and receives inbound mail in plaintext as any mail system does (EE10).
- **Compromised running server.** It sees metadata and server-originated content as it arrives
  (EE15). It sees external invitations only if it also compromises KyPost's sending edge. It can:
  - **serve modified web code** that takes keys from a web session (the suite's web rule; the
    bridge and the native apps aren't exposed to this);
  - **forge a roster entry**, which gets it nothing under `admin-signed` or `confirm`, and a key
    under `server-roster` (EE7);
  - **inject content** sealed to a public key. Clients show it as not written by a holder (EE4),
    and an invitation without a valid sender signature as untrusted (EE8). Clients parse every
    opened base under the same limits the server applies to uploads, so malformed content from
    anyone, a holder included, is refused, not merged;
  - **change readable properties** (times, `PARTSTAT`) in a skeleton. A client compares the
    skeleton with its own base's skeleton and flags changes it didn't make and that no scheduling
    message explains;
  - **roll back or withhold objects.** Clients keep a per-calendar high-water mark of the sync
    sequence and refuse to go back, so a rollback is detected only within what a device has seen.
  - **keep advertising an old key version**, which clients and checking producers refuse once
    they have seen a newer one (EE17).
  It can't swap a member's key unnoticed (the log, and each client monitoring its own entries,
  EE18), hand a holder a seed it knows (signed wraps, EE2), or add a holder no holder signed for
  (EE17).
- **A malicious member** reads what they could read while a member. After removal, they read
  nothing written under a later version (EE9).
- **A lost or stolen device:** revoking it rotates the account, identity and inbox keys and every
  calendar and group the account holds (EE9). It keeps what it already had. Until revocation, the
  device's own OS protections apply.
- **A compromised identity key** (a stolen device that wasn't revoked) can sign as the user. The
  account's other devices see its log entries (EE18), and revocation replaces the identity key.

## Residual risks

- **Readable metadata:** times, recurrence, organizer and attendee addresses, `PARTSTAT`, status,
  sizes, the room marker and object counts. This is the price of keeping availability and
  scheduling on the server.
- **External invitations are ordinary email** once they leave KyPost (EE10).
- **Feeds are fetched and seen by the server** (EE15, Q3).
- **Between a removal and the next holder's rotation,** server-originated writes are sealed to
  the old version (EE9). The removed party needs the ciphertext to use this, and their server
  access is already gone. The window ends at the first holder's write. A producer that can't check
  the chain (the feed worker, rooms) trusts the server for the current version.
- **Lost secrets lose content.** There is no escrow (Q5).
- **Web sessions trust the served code** until KyVerify pins it.
- **Plaintext on devices:** native apps' own stores and the Android calendar provider hold
  plaintext, as any calendar app's do. Any Android app with calendar permission can read the
  mirrored events.

## What this costs

- **Hosted CalDAV, app passwords and server-side MCP go away.** Every desktop user installs the
  bridge, and every phone user installs an app or uses the web.
- **New builds:**
  - the bridge, as a Go daemon with a tray or menu-bar shell (packaging can follow
    `kydrive-desktop`'s Go core with a Qt/QML shell);
  - an Android app;
  - the iPhone answer (Q7);
  - the WebAssembly build;
  - format v2;
  - the sync API;
  - client-side scheduling submission;
  - KyPost's sealed sending key and submission;
  - the KyMessages title choice;
  - the key-transparency integration.
- **Cross-repo dependencies:**
  - **KyPost:** a sending key per cell, published in the key-transparency log, and a submit
    endpoint for sealed iMIP (EE10); the task-flag path from its client (EE15).
  - **KyIdentity:** device-bound sessions for the sync API, roster change events for admin approval (EE7), and
    the cell check.
  - **ky-primitives:** the key-transparency log and its client.
  - **KyMessages:** an explicit title field (EE15).
- **Locking:** this spec adds no lock. Server writes are compare-and-set on `parts_version` and
  the ETag. The rotation check reads `rotate_required` under the per-calendar lock, in whatever
  order the per-org locking work (KC-1) sets.

## Phased build plan

Each phase ships behind the hosted gate: multi-tenant startup stays refused until P8 is done, and
the tenancy spec's gate list gains it. Every phase has the tests listed, and every safety test is
shown to fail with its fix reverted.

1. **P1, format v2** (`internal/contentkey`, `internal/skeleton`):
   - what it builds: org-bound AAD, signed wraps, the key-version chain (EE17), inbox key
     references, provenance, EE3's skeleton and alarm merge, v2's migration, and vectors.
   - Tests:
     - every v1 vector still opens;
     - a v2 part moved across orgs, calendars or objects fails to open;
     - a wrap with a bad or missing signature, or one signed by a key that is not the wrapper's,
       is refused;
     - a chain with a gap, a fork, a holder no holder signed for, or a version older than the
       high-water mark is refused;
     - a part under a worker or inbox key is reported as untrusted whatever its label;
     - a worker's room-link patch, folded on one device, is still marked untrusted when a second
       device reads the folded base, and becomes trusted only after a holder accepts or edits it;
     - a skeleton holds no `CN` and no `VALARM`, and a merge keeps every alarm of the alarm source,
       including across a `keep-alarms` base.
2. **P2, keys and enrollment:**
   - what it builds: device, account, identity and inbox keys; the passkey PRF and recovery
     slots, opened on the client; the WebAssembly build; enrollment and device add with the
     committed short authentication string (EE18); key-transparency publication and
     self-monitoring; device revocation with its full rotation (EE9).
   - Tests:
     - the hosted build has no code path that opens a slot (a check script, like
       `scripts/check-test-build-tag.sh`, fails the build if one is linked);
     - a device added without a matching string, or from an unverified web session while another
       device exists, is refused;
     - after a revocation, nothing written afterwards opens with the revoked device's keys, and
       its old identity key's signatures are refused;
     - a log entry for the account that no device made raises an alert on every device.
3. **P3, sync API and sealed writes:**
   - what it builds: `/api/e2ee/v1/` (EE13); refusal of non-sealed writes in hosted mode (EE1);
     quotas on stored bytes (EE16); no CalDAV mount in hosted mode.
   - Tests: a plaintext PUT is refused. A database, WAL and backup made after a session that wrote
     events with a marker title hold no copy of the marker (the suite's grep test). A cross-org and
     cross-cell matrix with valid bodies is refused on every route.
4. **P4, sharing (CE5):**
   - what it builds: group keys, pending shares, share policy, removal and `rotate_required`, and
     the "Shared with" list with audit (EE6, EE7, EE9).
   - Tests:
     - the at-rest CE5 tests (at-rest Phased build plan 5), re-run with client-made wraps;
     - a new member reads every kept version after a holder comes online, and not before;
     - a removed member's next fetch is refused, and nothing written after the next rotation opens
       with their keys;
     - a write under the old version after a removal gets `409 rotate_required`;
     - under `admin-signed`, nothing is shared until an admin signs the roster entry, and a roster
       entry the server adds on its own produces no wrap;
     - under `confirm`, nothing is shared until a holder approves;
     - removing a grant rotates the calendar, and the group's members read nothing written
       afterwards;
     - two holders rotating at once end with one chain and one new version;
     - after a reset, shared calendars stay locked until a holder or admin approves;
     - a pending row and a key row inserted directly by SQL for an account with no grant produce no
       wrap.
5. **P5, scheduling:**
   - what it builds: envelopes to inbox keys (EE8), the outbox with no readable content, and
     KyPost sealed sending (EE10).
   - Tests:
     - an invitation's free/busy shows on the recipient's side before any recipient device is
       online;
     - an envelope without the organizer's valid signature is shown as untrusted;
     - an address with a verified account in the org is never sent as external mail, whatever the
       server reports;
     - the outbox, at every state, holds no marker title;
     - a pending payload is gone at 24 hours for a suspended org;
     - dedupe keys are random;
     - folding an unanswered invitation leaves the sender charged and the recipient's usage
       unchanged, including when the recipient's quota is full; the charge moves only with the
       recipient's own answer;
     - an organizer update keeps the attendee's alarms after the client merges.
6. **P6, producers:**
   - what it builds: booking pages sealed in the browser (EE14); room, meeting and feed provenance
     (EE15); generic KyMessages titles, with the real title sent only from the client when the
     organizer chooses it.
   - Tests: a hold, a confirmed booking and a reschedule leave no visitor name or note readable in
     the database. Across booking, mailing and a manage-link reschedule, no request to KyCalendar
     contains the copy key or the plaintext manage link. A KyMessages room created
     without the choice carries the generic title.
7. **P7, clients:**
   - what it builds: the bridge (EE12) and its loopback checks; the Android app; the iPhone answer
     (Q7); client search (EE16); local MCP (EE11).
   - Tests:
     - the CE1 client corpus (Apple, Google, Outlook, Thunderbird and DAVx5 exports, at-rest
       Phased build plan 1) round-trips byte for byte through the bridge over CalDAV;
     - a request with a foreign `Host` or a browser `Origin` is refused;
     - a write with the server unreachable is refused, and reads keep working;
     - the real-device interop gate (Apple Calendar, Thunderbird, Outlook with a CalDAV plug-in,
       DAVx5) is run by an operator with real devices.
8. **P8, migration and claims:**
   - what it builds: single-tenant migration (section above); `export-org` and `open-export` for
     sealed archives; the published metadata contract and claims register entries; and updates to
     `docs/ASSURANCE-CASE.md`, `docs/STRONG-CRYPTO.md`, `docs/CLIENTS.md` and `AGENTS.md`.
   - Tests: a migrated account has no server-opened slot left, and every object opens only under
     the new versions. An interrupted migration resumes. An `export-org` archive opens on a client
     with the recovery code.

## Review findings this design closes

From the 29 Nov hosted review. The IDs are the review's own, and each is closed when its phase's
tests pass.

| Finding | Closed by |
|---|---|
| C2 | EE1, EE2, EE11; P2, P3 |
| H4 | EE8, EE10; P5 |
| H5 | EE6, EE7, EE9, EE17; P4 |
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
   (Shamir shares, `ky-primitives/shamir`), never by Zentri.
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
    small tray or menu-bar shell. Merge it into a shared Zentri desktop agent with KyDrive's
    client only when that agent exists.
11. **Re-seal history on member removal?** Recommend off by default, and offered per calendar
    (EE9).
12. **"Private times" calendars** (times sealed too, so no free/busy or booking). Recommend after
    launch, as a per-calendar option, if customers ask.

## Review status

The owner approved this spec on 29 Nov 2026. The council still reviews it before any build PR. Every Critical and High finding of that review
needs a fix in the spec, or the owner's written acceptance.
