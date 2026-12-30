# Claims register and metadata contract

[Assurance case](ASSURANCE-CASE.md) · [Clients](CLIENTS.md) · [Strong crypto](STRONG-CRYPTO.md)

This is what KyCalendar claims about hosted (Krotri) calendars, what it does not claim, and the
limits the owner has accepted. The design is
[the client-side E2EE spec](superpowers/specs/2026-11-29-calendar-client-e2ee-design.md); this
page is its published form.

## Status

**The hosted gate is open.** A hosted (`kyhosted`) build starts now that the hosted web client
exists and has passed review: owner decision D2, `sealedModeComplete` in
`internal/config/hosted.go`, opened by the owner on 15 Dec 2026. The server side of sealing is
built and tested: sealed objects, signed chains, wraps, sharing, scheduling, booking, feeds,
meetings. The web client covers personal calendars and tasks, calendars other members share and
sealed booking pages; sharing one's own calendar and stopping it is built and waits for the server's switch
(`KYCALENDAR_SHARING`, off by default); group calendars and scheduling in the browser, the desktop bridge and the Android app are separate work. Claims below about those parts
describe what the hosted build promises and what its tests pin, not something a hosted user can
use yet.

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
parameter are sealed. **Parameters on the other readable properties** (such as `TZID` and `VALUE`
on `DTSTART`) are kept as written, and the server's check does not restrict which parameters they
carry; the register lists property names, and a client that puts other parameters there makes them
readable. Whether the server should refuse them is an open owner decision. A test fails if this list and the server's check differ in either
direction (`TestClaimsRegisterListsTheWholeReadableSet`).

Also readable by the server, beyond the properties:

- object sizes, object counts and the times the server needs for free/busy and booking;
- object UIDs. Clients make every new UID random. A native app that writes through the bridge
  chooses its own UID, usually random, and the server cannot tell;
- the object name is random, never the app's href;
- suite group calendar names, which KyIdentity already holds. Every other calendar name and
  description is sealed;
- members' names and mailbox addresses. On a multi-tenant server the username KyIdentity sent is
  kept too; it is not shown to other members and not in the `export-org` archive;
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
   (the server links no code that opens a slot, wrap or part).
2. **Krotri operator and staff** see what a stolen database shows, for KyCalendar. Tooling that
   shows content cannot exist, so support works from metadata. KyPost is a separate boundary: it
   sends external invitations and receives inbound mail in plaintext, as any mail system does.
3. **Hosted mode has no plaintext route and no server-held key slot.** The hosted mux is an
   allowlist; hosted slots are `device`, `passkey` and `recovery` only (no passphrase, password,
   session, app-password, MCP or transition slot). *Tests:* `TestHostedMuxAllowlist`,
   `TestV2SlotChainSigners`.
4. **Sharing is client to client and membership is signed.** The server cannot add a holder no
   authorised member signed for, hand a holder a seed it knows, or grant itself admin authority. A
   calendar shared with a member opens in the browser only with its owner's signed chain, a grant the
   owner signed for that member and an identity of the owner the member accepted; the owner and the
   right to write come from those signatures, not from the server's list. *Tests:*
   `TestSharedCalendarOpensForItsMember`, `TestSharedCalendarRefusesTampering`. When the owner stops
   a share, the server closes the calendar to that person at once and takes no write until a new key
   was made for those who stay; the person's old key opens nothing written from then on, and the
   calendar's name counts only under the new key, where it stays only as the owner confirmed it. They may keep what they opened before, and what was
   written before is not sealed again: somebody with their old key and a copy of the server's data can
   read that part. A browser that saw the end of somebody's access refuses the records from before it.
   *Tests:* `TestStopSharing`, `TestNameWithANewKey`, `TestHostedStopSharing`, `TestOlderGrantsAreRefused`,
   `TestGrantHeadOfAClosedCalendar`, `TestHostedWriterRole`.
   **Not claimed:** which of its people wrote an entry in a shared calendar. All of them hold its key, readers too, and
   entries carry no signature of their writer, so that only editors change it is the server's word. The settings page says so (`PersonalSettings.test.tsx`).
5. **Keys are trusted on first sight and pinned.** A later change to a pinned identity key blocks
   sharing and sealing to that account, and opening calendars it shares, until the user confirms the
   new safety number (`TestSharedCalendarOwnerKeyChange`). Comparing
   safety numbers is optional; business admins compare when they approve a member.
6. **Verified clients and unverified web sessions differ.** The bridge, the native apps and Krotri
   Verify-pinned sessions run code that was checked. An unverified web session trusts the code the
   server serves, so a compromised server could take the keys that session unlocks. The claim is
   "verified with Krotri Verify or our apps". For everyone else the hosted web app says in
   Settings → Account what someone using a browser trusts; it shows no notice on the pages.
7. **Booking pages protect from data theft only.** A visitor's name and note are sealed in the
   visitor's browser against a stolen database or backup. A malicious running server could serve a
   modified page. The page says exactly this under the booking form (`web/src/pages/BookingPublic.tsx`).
8. **Outside calendars are seen by the server.** It fetches subscription feeds, so it sees the link
   (including a private token) and the content, and seals it on arrival. A stolen database opens a
   stored link together with `KY_ENCRYPTION_KEY`.
9. **External invitations are ordinary email** once they leave KyPost: every mail provider on the way can
   read them, and the page says so above the whole text before anything is sent. The browser seals each mail
   to a key of KyPost that the release pins, so KyCalendar's server doesn't read its title, place or notes.
   What comes back by mail was readable to KyPost and every provider on the way; KyPost seals it to the member's
   key when it arrives. The sender signs nothing that the browser can check, so an invitation from outside is
   always "Not confirmed", and it and every later change wait until the member accepts them. Where KyPost could
   prove the sender's address, it signs that with a key that the release pins. Then an answer is filed as
   "answered by mail", and a cancellation marks the event, which the member can undo. Both rest on KyPost's word.
   Without that signature they wait for the member too, and the page says that nobody has proven who sent them.
   Inside the org they are
   signed envelopes: in the hosted web app the organizer's browser seals the event's text for each
   guest and signs it. The server reads who is invited, the times and the answers. A guest who has no
   encryption keys gets the times only. An organizer shows as "Not confirmed yet" until their safety
   number is compared, and a message without a signature the browser can check as "Not confirmed".
   *Tests:* `TestGuestOutsideInTheModule`, `internal/clientitip/outside_test.go`, `internal/clientitip/mailed_test.go`, `internal/clientitip/marks_test.go`, `TestV2KyPostArrival`, `cmd/calendarwasm/mailed_test.go`, `TestGuestsRoundTrip`, `TestGuestsUnconfirmed`, `TestGuestsWithAChangedKey`,
   `web/browser/keyring-integrity.spec.mjs` ("events with guests").
10. **There is no escrow.** Lost secrets lose content. A recovery code is the user's own.

## Owner-accepted limits

Findings in these classes are accepted, not fixed, unless the owner reopens them.

- **First contact (3 Dec 2026).** A server malicious at first contact can substitute keys until a
  safety number is compared.
- **Split views (3 Dec 2026).** Undetectable until two devices compare or the transparency log
  ships. Launch uses trust on first use; witnessed key transparency is a post-launch follow-on.
- **Scheduling replay (5 Dec 2026).** A malicious server can replay old signed invitations or
  replies, bring back a cancelled or deleted appointment, roll an event back to an older signed
  version, and withhold, delay or reorder scheduling messages. It cannot read content or keys,
  make a message appear signed by someone who did not sign it, or move a signed invitation without the
  organizer's signature. An event that came by ordinary mail has no such signature: the hosted web app
  changes it only when the member accepts the change, or marks it as cancelled on KyPost's word (item 9). The hosted web app drops a message older than the event it holds, and asks
  before an event that ended comes back; a browser that no longer has the event can't tell.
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
  one for content written under a clean version. The server refuses new content under a replaced
  version, so the former holder needs the server's help; a browser that hadn't seen the entry before
  can't tell the difference.
- **Plaintext on devices.** Desktop calendar apps behind the bridge hold plaintext in their own
  stores, as any calendar app does.

## What is not claimed

No claim is made about a user's unlocked device, a compromised verified client, KyPost mail in
transit or at rest after it leaves KyCalendar, or a hosted feature the web client doesn't offer
yet (see Status).
