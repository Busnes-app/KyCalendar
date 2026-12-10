# Claims register and metadata contract

[Assurance case](ASSURANCE-CASE.md) · [Clients](CLIENTS.md) · [Strong crypto](STRONG-CRYPTO.md)

This is what KyCalendar claims about hosted (Krotri) calendars, what it does not claim, and the
limits the owner has accepted. The design is
[the client-side E2EE spec](superpowers/specs/2026-11-29-calendar-client-e2ee-design.md); this
page is its published form.

## Status

**The hosted gate is closed.** A hosted (`kyhosted`) build refuses to start until the hosted web
client exists and has been verified: owner decision D2, `sealedModeComplete` in
`internal/config/hosted.go`. The server side of sealing is built and tested: sealed objects, signed
chains, wraps, sharing, scheduling, booking, feeds, meetings and the export below. The clients are
not all built. The hosted web client is in progress and opens nothing yet; the desktop bridge and
the Android app are separate work. Until the gate opens, **none of the claims below describes a
running hosted service.** They describe what the hosted build will promise and what its tests
already pin. The gate does not open on this page or on the server tests alone: it opens when the
web client passes its review and staging check.

## The metadata contract (EE3)

A hosted server stores, and can read, exactly this per object (the **readable set**), plus sizes
and counts below. The server refuses a skeleton that carries anything else
(`skeleton.ValidateV2`, `TestHostedModeRefusesPlaintextAndBadSkeletons`).

<!-- readable-set:start -->
- `VCALENDAR`: `CALSCALE`, `METHOD`, `PRODID`, `VERSION`
- `VEVENT`: `ATTENDEE`, `CLASS`, `COMPLETED`, `CREATED`, `DTEND`, `DTSTAMP`, `DTSTART`, `DUE`, `DURATION`, `EXDATE`, `LAST-MODIFIED`, `ORGANIZER`, `PERCENT-COMPLETE`, `PRIORITY`, `RDATE`, `RECURRENCE-ID`, `RRULE`, `SEQUENCE`, `STATUS`, `TRANSP`, `UID`, `X-KY-ESTIMATE`, `X-KY-ROOM`, `X-KY-SOURCE`, `X-KYCALENDAR-BOOKING-TYPE`, `X-KYCALENDAR-ORGANIZER-SEQUENCE`, `X-KYCALENDAR-OUT-OF-OFFICE`
- `VTODO`: `ATTENDEE`, `CLASS`, `COMPLETED`, `CREATED`, `DTEND`, `DTSTAMP`, `DTSTART`, `DUE`, `DURATION`, `EXDATE`, `LAST-MODIFIED`, `ORGANIZER`, `PERCENT-COMPLETE`, `PRIORITY`, `RDATE`, `RECURRENCE-ID`, `RRULE`, `SEQUENCE`, `STATUS`, `TRANSP`, `UID`, `X-KY-ESTIMATE`, `X-KY-ROOM`, `X-KY-SOURCE`, `X-KYCALENDAR-BOOKING-TYPE`, `X-KYCALENDAR-ORGANIZER-SEQUENCE`, `X-KYCALENDAR-OUT-OF-OFFICE`
- `VTIMEZONE`: `LAST-MODIFIED`, `TZID`
- `STANDARD`: `DTSTART`, `RDATE`, `RRULE`, `TZOFFSETFROM`, `TZOFFSETTO`
- `DAYLIGHT`: `DTSTART`, `RDATE`, `RRULE`, `TZOFFSETFROM`, `TZOFFSETTO`
<!-- readable-set:end -->

`STANDARD` and `DAYLIGHT` are the rules inside a `VTIMEZONE`. `ATTENDEE` and `ORGANIZER` keep
their address and only the scheduling parameters `PARTSTAT`, `ROLE`, `RSVP`, `CUTYPE`,
`SCHEDULE-AGENT` and `SCHEDULE-STATUS`; their `CN`, `DIR`, `SENT-BY`, `X-*` and every other
parameter are sealed. A test fails if this list and the server's check differ in either
direction (`TestClaimsRegisterListsTheWholeReadableSet`).

Also readable by the server, beyond the properties:

- object sizes, object counts and the times the server needs for free/busy and booking;
- object UIDs. Clients make every new UID random. A native app that writes through the bridge
  chooses its own UID, usually random, and the server cannot tell;
- the object name is random, never the app's href;
- suite group calendar names, which KyIdentity already holds. Every other calendar name and
  description is sealed;
- booking visitors' email addresses and times (not their name or note, which the visitor's browser
  seals);
- subscription links and the content of feeds the server fetches (below).

**Sealed, which the server cannot read:** titles, descriptions, locations, notes, alarms, attendee
display names, every other property and parameter, calendar names and descriptions, task habits
and references, and booking visitor names and notes.

## Launch trust claims

Each claim says what it covers, what it does not, and where it is tested.

1. **Stolen database, backup, replica, capsule or `export-org` archive.** It yields the readable
   set, sizes, wraps, signed records and ciphertext. Reading content needs a device key, a passkey
   output or the recovery code. *Does not cover:* a user's own unlocked device. *Tests:*
   `TestServerBuildOpensNoSlot`, `TestHostedBuildOpensNoSlot`, `TestServerPackagesCallNoSlotOpener`
   (the server links no code that opens a slot, wrap or part). The `export-org` tests
   (`cmd/server/exportorg_sealed_test.go`) show an archive holds no readable content and opens with
   the recovery code.
2. **Krotri operator and staff** see what a stolen database shows, for KyCalendar. Tooling that
   shows content cannot exist, so support works from metadata. KyPost is a separate boundary: it
   sends external invitations and receives inbound mail in plaintext, as any mail system does.
3. **Hosted mode has no plaintext route and no server-held key slot.** The hosted mux is an
   allowlist; hosted slots are `device`, `passkey` and `recovery` only (no passphrase, password,
   session, app-password, MCP or transition slot). *Tests:* `TestHostedMuxAllowlist`,
   `TestV2SlotChainSigners`.
4. **Sharing is client to client and membership is signed.** The server cannot add a holder no
   authorised member signed for, hand a holder a seed it knows, or grant itself admin authority.
5. **Keys are trusted on first sight and pinned.** A later change to a pinned identity key blocks
   sharing and sealing to that account until the user confirms the new safety number. Comparing
   safety numbers is optional; business admins compare when they approve a member.
6. **Verified clients and unverified web sessions differ.** The bridge, the native apps and Krotri
   Verify-pinned sessions run code that was checked. An unverified web session trusts the code the
   server serves, so a compromised server could take the keys that session unlocks. The claim is
   "verified with Krotri Verify or our apps", and the web app shows a "not verified" notice
   otherwise.
7. **Booking pages protect from data theft only.** A visitor's name and note are sealed in the
   visitor's browser against a stolen database or backup. A malicious running server could serve a
   modified page. The page does not claim otherwise.
8. **Outside calendars are seen by the server.** It fetches subscription feeds, so it sees the link
   (including a private token) and the content, and seals it on arrival. A stolen database opens a
   stored link together with `KY_ENCRYPTION_KEY`.
9. **External invitations are ordinary email** once they leave KyPost. Inside the org they are
   signed envelopes.
10. **There is no escrow.** Lost secrets lose content. A recovery code is the user's own.
11. **`export-org` says what it holds.** A sealed calendar is exported as ciphertext in the sealed
    layout, with a manifest notice, never as a readable file that looks complete. Each member opens
    theirs offline with `kycalendar-open-export` and their recovery code. Objects that do not open
    are listed, not dropped (`cmd/server/exportorg_sealed_test.go`).

## Owner-accepted limits

Findings in these classes are accepted, not fixed, unless the owner reopens them.

- **First contact (3 Dec 2026).** A server malicious at first contact can substitute keys until a
  safety number is compared.
- **Split views (3 Dec 2026).** Undetectable until two devices compare or the transparency log
  ships. Launch uses trust on first use; witnessed key transparency is a post-launch follow-on.
- **Scheduling replay (5 Dec 2026).** A malicious server can replay old signed invitations or
  replies, bring back a cancelled or deleted appointment, roll an event back to an older signed
  version, and withhold, delay or reorder scheduling messages. It cannot read content or keys,
  make a message appear signed by someone who did not sign it, or move an invitation without the
  organizer's signature.
- **A malicious server can pause a group or calendar (3 Dec 2026)** by forking an authorization
  chain, until a person re-anchors it. This is availability, not confidentiality.
- **An emptied group or calendar waits for an admin (5 Dec 2026).** An org without an admin adopts
  an org root first. Nothing is deleted.
- **Stale cutoffs cost availability, not confidentiality.** A server can choose how stale a
  revoker's view of a chain is, which voids an ended authority's honest additions made after that
  point (the coordinator's 4 Dec decisions under the owner's 3 Dec "simplify" ruling).
- **Scheduling parameters other than `PARTSTAT`** (`ROLE`, `RSVP`, `CUTYPE`, `SCHEDULE-*`) can be
  changed by the server; only a device that saw the earlier skeleton notices.
- **Old seeds cannot authenticate creation time.** A former holder who kept a calendar seed can
  forge a base claiming to predate a rotation. This is an integrity limit, not a confidentiality
  one for content written under a clean version.
- **Plaintext on devices.** Desktop calendar apps behind the bridge hold plaintext in their own
  stores, as any calendar app does.

## What is not claimed

No claim is made about a user's unlocked device, a compromised verified client, KyPost mail in
transit or at rest after it leaves KyCalendar, or any hosted service that is running today: the
hosted gate is closed.
