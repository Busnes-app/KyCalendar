# Content encryption format (version 2 / KCP2)

These are the byte formats of KyCalendar's client-side end-to-end encryption (format version 2,
`KCP2`). The design and its reasons are in
[the E2EE design spec](superpowers/specs/2026-11-29-calendar-client-e2ee-design.md); the code is
`internal/contentkey` and `internal/skeleton` (compiled natively and to WebAssembly for browsers,
EE5).

> **Legacy format v1 (`KCP1`) removed (Owner decision Option 2, 7 Dec 2026):** Unreleased
> server-side at-rest encryption (`KCP1`, passphrase/session/apppass/transition slots, and v1
> skeletons) was never enabled on any install and was removed completely. Decoders (`DecodePartsV2`,
> `IsPartsV2`) and the server store refuse `KCP1` bytes unconditionally, and server builds link no
> slot-opening or key-unwrapping helpers.

## Suite and primitives

There is one fixed cryptographic suite:

- **KEM:** X-Wing, ML-KEM-768 with X25519 (`MLKEM768X25519`, HPKE KEM ID `0x647a`), via
  `github.com/Busnes-app/ky-primitives/xwing`.
- **Signatures:** hybrid ML-DSA-65 + Ed25519 via `github.com/Busnes-app/ky-primitives/hybridsig`
  (both halves must verify). Every signed record uses it. One request proof doesn't: the Android app's
  phone writer signs its own writes with ECDSA P-256 over SHA-256, because Android's keystore can't hold a
  hybrid key. That key protects no content and signs no record (E2EE spec, EE20).
- **KDF:** HKDF-SHA256.
- **AEAD:** AES-256-GCM, 12-byte random nonce and 16-byte tag (`nonce(12) ‖ AES-256-GCM(key, aad, plaintext)`).

**Bindings.** An AAD or encoding written as `bind(a, b, …)` is each field as a 4-byte big-endian
length followed by its bytes, concatenated. No two field lists give the same bytes.

**HPKE sealing.** Format v2 wraps and envelopes use `ky-primitives/xwing`'s own envelope
(`version(1) ‖ enc(1120) ‖ ciphertext`). Pin-store payloads (`v2pins.go`) omit the leading version
byte on seal and restore `xwing.Version` on open.

**Keys and recovery codes:**
- **Account, device, inbox and group keys:** random 32-byte X-Wing seeds.
- **Calendar key:** a random 32-byte seed per version, deriving:
  - the X-Wing key pair from `HKDF-SHA256(seed, salt = none, info = "kycalendar content v1 calendar kem", 32)`;
  - the AES-256-GCM key from `HKDF-SHA256(seed, salt = none, info = "kycalendar content v1 calendar aes", 32)`.
  (The historical HKDF info labels are preserved unchanged by EE2.)
- **Worker key:** a random 32-byte AES-256-GCM key with a random 16-byte ID (32 lowercase hex chars).
- **Passkey / recovery slot KEK (`SecretKEK`):** only `passkey` (WebAuthn PRF output) and `recovery`
  slots use `SecretKEK`, requiring at least 16 bytes of high-entropy secret:
  `HKDF-SHA256(secret, salt = bind(account ID, slot ID), info = "kycalendar content v1 slot " + kind, 32)`.
  Passphrase, password, session, app-password, MCP and transition slots do not exist.
- **Recovery code:** 16 random bytes, shown as 26 RFC 4648 base32 symbols without padding in groups
  of 4, 4, 4, 4, 5 and 5. Parsing ignores case, spaces and dashes.

**Patch operations and iCalendar writer (`internal/skeleton`):**
- A patch's plaintext (`EncodePatchV2`/`DecodePatchV2`) is a JSON array of operations (`set`,
  `remove`, `conference`) targeting `VEVENT` or `VTODO` content properties only (never readable
  properties in `readableV2`, and never structural `BEGIN`/`END` lines). Component and property
  names are upper-cased; values are in iCalendar escaped wire form with no raw control characters
  other than tab; parameter names/values must fit one content line; one operation's values or room
  link are capped at 2048 bytes. A patch's readable label (`Label`) is
  `op property component recurrence-id` joined by `;`, or `conference`, never carrying a value.
- `internal/skeleton`'s own writer emits properties and parameters in sorted name order, quotes
  parameter values holding `:`, `;` or `,`, folds lines at 75 octets on UTF-8 boundaries, and
  checks every output decodes back with `go-ical`.

## Version 2: signed records, chains, parts and lifecycle

Format version 2 is the client-side E2EE format of
[the E2EE spec](superpowers/specs/2026-11-29-calendar-client-e2ee-design.md) (EE1–EE23,
"Chain core", "Signed records"). Every AAD binds `org_id`. This section covers the encoding, every
signed record type, bundle chains, device chains, the org root, rosters, grants, key-version
chains, signed wraps, slot chains, pin store, device lifecycle sealing, `KCP2` part lists,
`BoundV2` size bounds, skeletons, base containers, merges, and scheduling envelopes/replies.

**Encoding.** Length-prefixed `bind`, plus: integers are decimal ASCII with no sign or leading
zeros; a flag is ASCII `yes` or `no`; hashes are 32 raw bytes; an absent single value is zero
bytes; a list is `bind(count, element…)` with elements strictly increasing bytewise (no
duplicates), a tuple element being `bind(…)` of its fields, and an empty list is `bind("0")`. A
chain ID is `bind(kind, scope ID)`. A cutoff is `bind(chain ID, head hash, current)`. Decoders
refuse any other encoding, trailing bytes, and a record over 1 MiB before verifying anything.

**Records.** A record is `bind(type, body, signature list)`: `body` is `bind(org_id, fields…)`
(`bind(cell, …)` for `kypost-key` and `kypost-arrival-key`) with the type's fields in the spec's order, and the signature
list is `bind(count, bind(signer reference, signature)…)` in signing order. A signer reference
is `bind(kind, ID, version)`: (`identity`, account ID, identity key version), (`device`, account
ID, device ID) or (`kypost-release`, release key ID, empty). Each signature is a
ky-primitives `hybridsig` signature (ML-DSA-65 and Ed25519; both halves must verify) over
`bind(signer reference, body)` with label `kycalendar/e2ee/v2/<type>`. A record's hash is
`SHA-256(bind("kycalendar/e2ee/v2/hash", type, body, signature list))`. ML-DSA is hedged, so a
retry resends the stored bytes; a re-signed record is a different record.

Per type the code checks the field count and kinds, the action-field table (a field the action
leaves empty must be empty, one it fills must be filled), and these rules: record #1, and only
it, has sequence 1 and no parent; only a merge (`re-anchor`, `resolve`, `re-root`,
`bundle`, `pins`) has several parents; a group grant names a roster head and an
account grant none; a chain record names only its own scope's authority head and a pending
holder has an empty head hash; a skeleton-only envelope has neither inbox key nor ciphertext
hash. Signer kinds and counts are per type, and the signer's account must be the record's own
for account records, the sender for an envelope and the attendee for a reply. Only
`account-wrap`, `envelope` and `reply` may have an empty signature list. The
`not-before` and `not-after` of a `kypost-key` and a `kypost-arrival-key` are Unix seconds. A `previous-key` record names the older key's public key, and
`CheckPreviousKey` refuses an opened key that differs from it or from the bundle chain's key
for that version.

**Bundle chains** (`VerifyBundles`): each bundle is signed first by the identity key it names; a
successor keeps the identity, or changes it to a higher version with cutoffs, signed second by
the previous identity key (a rotation) or not (a reset, reported as a key change). Key versions
never go back and a version keeps its key. Once an identity change is accepted, a bundle signed
by the old identity key off that change's ancestry is refused. A fork under one identity is
resolved silently by the next bundle naming every head; a fork across identities is a key
change. Wraps and seals go only to the single current head under the pinned identity
(`SealTarget`, `CheckWrapTarget`).

**Device chains** (`VerifyDeviceChain`): a record is signed by a device its parent's state lists,
or by an identity key for record #1 (or an empty state), for the records of a reset following
the device head its bundle's cutoffs name, and for a re-anchor; an ended identity key signs only
at or before the device heads its ending names. An `add` names a device ID new to the chain, a
`revoke` one still listed. A successor that skips only refused records is the branch; two
accepted records on one effective parent are a fork. Competing revokes run through the Chain
core's ending graph: a one-way ending refuses the ended device's records off its ancestry;
mutual endings stay a fork until a re-anchor whose state is the nearest common dominator's minus
every branch revoke, with cutoffs when it drops a device a branch added. A device the
re-anchor drops that the dominator held ends at the re-anchor's cutoffs; one only a branch added
has no kept part. `VerifyLive` refuses a
live record by a revoked device first received after the revocation.

**Authorization chains** (Chain core items 3 and 4, EE17, EE21, EE22): the org root
(`VerifyOrgRoot`), each group's roster (`VerifyRoster`) and each calendar's grants
(`VerifyGrants`) share one engine. Each authority a record relies on is a route (an admin, a
member entry, a grant tuple, a personal owner); a record that ends one (a removal, revoke,
replacement or lowering) carries cutoffs, and the route keeps only the part of every chain at or
before each head those cutoffs name for it, nothing when none is named. A route ended more than once keeps each ending's cutoffs apart and stands only as far as the narrowest leaves it: a later ending never widens an earlier one. A record signed through
an ended route outside its kept part is refused when one of its parents lies strictly before a
named head, otherwise narrowed: on a roster or grant chain only its removals count (its additions
are void and listed in `Void`), and on the org root it is refused. A device's revocation ends its
records the same way, and the share policy at a position comes from the org root's transitions
through their cutoffs: only those on a current head's line (a merge that keeps the stricter policy is
itself a transition back to it), and the stricter of the heads' answers while the root is forked. A re-anchor's state is its dominator's minus every branch removal, a kept
grant folded to its least role. A re-root ends every admin a parent held except the re-rooter under its unchanged bundle; naming every fork head, it ends one the dominator held at its cutoffs, and one only a branch added with no kept part. An ending never refuses its own ancestry, for a merge every parent's line. Record #1 of a roster is never signed by the member it adds, an
emptied roster reopens only by an admin, and a re-root needs an out-of-band approval.

Every chain has one start: when more than one record #1 would be accepted, all of them are
refused (`ErrRoots`), and a record whose parents are all refused is a gap, never a new start.
An org root whose served records are all refused holds the org to admin-signed with no admin,
never back to confirm. A group grant vouches only for the roster line its named head is on: a
member a competing branch added gets nothing through it. Routes and composite state keys are length-prefixed tuples (`bind`), matched field by field, so no account ID or hash byte makes one authority read as another. A signer holding several routes (an admin's old and replaced tuples) relies on the one with the best standing, then one no ending names, then the least, so every client judges a record the same way.

**Key-version chains** (`VerifyKeyChain`, EE17): record #1 is version 1, by the personal owner
(by its identity key only at a web enrollment) or a holder the named grant covers. An identity
key signs record #1 only under a version no two accepted bundles name with different keys; a
version an accepted identity change ended keeps its record #1 only under Rule 2, because such a
record has no place on the device chain to fall inside the ended version's kept part. Named
authority heads only move forward and must be served. A calendar's record made before its first grant
names none. Once there are grants, only record #1 and a personal owner's rotate, reset or resolve may name
none: the owner signs it, is its only holder, and it follows no record that names one. A share keeps the
newest version, every other record adds one above the highest; a rotate, reset or resolve lists exactly the holders its
head covers; only a resolve merges. On a calendar a manager or editor shares and rotates, and with
no holder left after the last group's revoke, a manager or editor member of that group signs the
handover and the next grant (EE6). A personal calendar never hands over: its owner is always a
holder; on a group any member at the named roster head. A record an ended or void-added authority made is
kept readable under Rule 2: its version is `Untrusted`, and the chain is `Due` while its head's
version is untrusted or its holders no longer match the authority's head. A chain is `Due` too
when a grant or roster record took somebody out who was let in before, or a roster record gave a member another
bundle, unless the record that made the newest version names that record or a later one; letting them in again
doesn't change this. A member checks of the holders' own keys only the owner's, whose bundles they know.

**Wraps** (EE4(2), EE9(1)): a calendar or group key wrap (`VerifyWrap`) is valid while an
accepted key-chain record binds its ciphertext hash to the wrap's own version and target, and is
signed by the account that signed that record, with a device key or, for a web enrollment's
self-wrap, its identity key (refused under a conflicting identity version, and reported
untrusted under an ended one); it stays valid after that device's revocation. Version-creating
records (`create`, `rotate`, `reset`, `resolve`) and Rule 2 records bind only wraps of their own
version (a Rule 2 `share`/`handover` never vouches for a clean version); clean `share` and
`handover` records may also bind wraps of historical versions already present in the chain
(`v ≤ record.version`) for multi-version sharing, handover and split custody (Sharing step 3,
round 15 Neon M3). `VerifyWrap` reports a wrap whose version is `Untrusted`. An account wrap (`VerifyAccountWrap`) on a device slot or
a signed slot must be signed by a device key the account's chain added; only a passkey or
recovery slot an unverified web session wrote may be unsigned. Whatever its signature, the
opened account key must be the signed bundle's. A previous-key row (`VerifyPreviousKey`) is
always device-signed.

**Slot chains** (`VerifySlotChain`, E2EE P2, EE2, EE19): a slot record is signed by a device
the account's device chain added, refused outside the kept part its endings leave on the slot
chain, or by the identity key: record #1 and the run after it, the run after the slot head a
reset's bundle names, and a re-anchor by an identity version no change ended. A record whose
every parent is refused is a gap, and two record #1s leave the chain with no start. A re-anchor
states the dominator's slots minus every slot a fork branch removed or replaced, with no branch
addition. `WrapSlots` gives the stored slots a new account key version is wrapped to: those whose
ID, kind and public key equal a descriptor at the slot chain's single head, which must be the
slot head named by the account's single bundle head under the identity the client pinned
(`SealTarget`). A head under an unconfirmed identity, or a forked or truncated chain, gets none.

**Part trust** (EE4(4), M2): `KeyChain.PartUntrusted` reports a part no holder vouches for,
whatever its label or trust map says: one under a worker or inbox key, one under a version the
chain doesn't reach or Rule 2 keeps, and one under a superseded version that arrived (by the
change feed's sequence) after the client saw the rotate.

**v2 skeleton** (EE3, `internal/skeleton` `SplitV2`, `ValidateV2`): readable components are
`VCALENDAR` (`VERSION`, `PRODID`, `CALSCALE`, `METHOD`), `VEVENT` and `VTODO` (`UID`, `DTSTART`,
`DTEND`, `DUE`, `DURATION`, `RRULE`, `RDATE`, `EXDATE`, `RECURRENCE-ID`, `SEQUENCE`, `DTSTAMP`,
`CREATED`, `LAST-MODIFIED`, `STATUS`, `TRANSP`, `CLASS`, `PRIORITY`, `COMPLETED`,
`PERCENT-COMPLETE`, `ORGANIZER`, `ATTENDEE`, `X-KY-ESTIMATE`, `X-KY-SOURCE`,
`X-KYCALENDAR-ORGANIZER-SEQUENCE`, `X-KYCALENDAR-OUT-OF-OFFICE`, `X-KYCALENDAR-BOOKING-TYPE`,
`X-KY-ROOM`), and `VTIMEZONE` (`TZID`, `LAST-MODIFIED`, plus `STANDARD`/`DAYLIGHT` rules
`DTSTART`, `TZOFFSETFROM`, `TZOFFSETTO`, `RRULE`, `RDATE`). `ATTENDEE` and `ORGANIZER` keep
their address and only `PARTSTAT`, `ROLE`, `RSVP`, `CUTYPE`, `SCHEDULE-AGENT` and
`SCHEDULE-STATUS`. `VALARM` and every other component or property (including `X-KY-REPEAT-FROM`,
`X-KY-HABIT` and `X-KY-REF`) are content. Other readable properties keep their parameters. The
server refuses a skeleton with anything else. v2 patches (`EncodePatchV2`) follow the same set.

**v2 base container** (EE4(5)): `"KYB2" ‖ header_len (u32, big-endian) ‖ header ‖ iCalendar`.
The header is `bind(trust map, sidecars, scheduling state)`, each a sorted list (EE20), and the
base is capped only by the object's size limit: a fold or edit over it is refused
(`ErrTooLarge`). The iCalendar keeps no parameter on `ATTENDEE` or `ORGANIZER`.
- A **trust-map entry** is `bind(component key, kind, name, source)`. The component key is
  `bind(component name, UID or TZID, RECURRENCE-ID)`. The kind is `component`, `property`
  (named by property name), `alarm` (named by its index among the component's `VALARM`
  children) or `params` (component key empty, named by the sidecar key). The source is
  `holder`, a provenance (`mail`, `booking`, `feed`, `room`, `meeting`) or `signed:<account>`.
- A **sidecar** is `bind(key, sorted list of bind(parameter name, bind(values…)))`, where the key
  is `bind(UID, RECURRENCE-ID, property name, address normalized as for account lookup,
  duplicate index among equal addresses in document order)`. It never holds a scheduling
  parameter. A base has one encoding: a decoder refuses two trust entries for one item, two
  sidecars for one key, or one parameter twice in a sidecar. Because the header is binary, a
  sidecar parameter must also fit one content line: a name with a control character or any of
  `"=;:,`, an empty name, or a value with a control character or `"` is refused on decode and on
  encode, and the iCalendar writer refuses such a parameter whatever path it came by. Only a `VEVENT`'s or `VTODO`'s addresses have sidecars; any other component (an
  `EMAIL` alarm, a `VJOURNAL`) is content whole and keeps its addresses' parameters in the base.
- The **scheduling state** is EE8's sorted list of `bind(RECURRENCE-ID, signed, unsigned, sent,
  replies, awaiting)`, with `DTSTAMP` in UTC basic form (`20261201T090000Z`). A message in `signed` or
  `unsigned` has two more fields, `key` and `marked`, only where one of them says something: the version of the
  arrival key on whose word an unsigned message was filed (`0` for none), and the list
  `bind(bind(RECURRENCE-ID, STATUS before, added)…)` of what an unsigned CANCEL marked as cancelled, each
  RECURRENCE-ID once, `added` `1` where the series had no entry for the date before. An empty list with a key: nothing is
  marked, or it was taken back. The entry of a single date on a guest's copy has a seventh field, `answered`, only
  where there is something to note about their own answer to it: `1`, it came from their answer to the series, which
  was asked again since, so the next answer to the series is for this date too; `2`, it was given to this date alone
  and the organizer wasn't told, so it stays when the series is answered. Any other value, and the field on the
  series' entry, is refused. A reader that knows only six fields refuses the state, so it can't drop the note.
- The **guests** are a fourth header field that only the organizer's copy of a hosted event with guests
  has: `bind(trust map, sidecars, scheduling state, guests)`, the sorted list of `bind(RECURRENCE-ID,
  moved, guests)`. `moved` is the SEQUENCE since which time and place are what they are: 0, or no entry, for a
  single date means it goes with the series, and a date that stays when the series changes has its own. A guest is
  `bind(address, removed, versions, answer, earlier)`, a version `bind(sequence, since, message ID,
  arrived, times only, cancel)`, at most 8 per guest, and an answer `bind(PARTSTAT, sequence, by)`
  or zero bytes, the sequence empty when the answer named none. An answer `by` `mail` has the version of the arrival
  key as a fourth field if it was filed on that key's word. A guest who isn't a colleague has two more fields: how they were told last, `outside` (ordinary
  mail) or `krotri` (reserved: in the calendar of somebody in another organization), and the sequence of the version
  that invited them; a colleague has them, with the value for a colleague, only when that sequence isn't 0. No answer
  from before it counts, by mail or not; without it, none to a single date from before the last change of the series does. An answer's `by` is empty for a signed one, else `unconfirmed`,
  `mail` or `organizer`. A base without guests keeps the three-field header, byte for byte. A reader that knows
  only three fields refuses a base with four, so it can't drop what it doesn't know. The field follows the
  scheduling state's rules in a merge and a fold.

**v2 merge** (EE4(6), `MergeV2`, `FoldV2`):
- Readable properties and scheduling parameters come from the skeleton. Content, the set of
  `ORGANIZER` and `ATTENDEE` addresses, and their sealed parameters come from the newest base,
  matched by address and duplicate index, never by position.
- A skeleton address the base lacks, which no signed envelope or own write explains, is
  flagged and left out, including on a skeleton component the base has no match for. A base address the skeleton dropped is kept with its
  sealed parameters and flagged, so a fold never erases them. A sidecar no base address names is
  flagged as unmatched and attaches to nobody.
- Each component's alarms are taken whole from the alarm source. Patches after the newest base
  apply, and whatever a patch changes takes the patch's source.
- A fold copies every trust entry from the part it took the item from, and keeps the newest
  trusted base's scheduling state. The scheduling state comes only from the newest base with no
  caller-given source: a newer base under a worker or inbox key, a Rule 2 version or a superseded
  one sets nothing, and a state it carries is flagged (`untrusted-state`). A base under a worker or inbox key, a Rule 2 version or a superseded
  one takes the source its caller gives, whatever its own map claims.

**Scheduling on a copy** (EE8, `v2sched.go`, `v2auth.go`):
- `Authorize` refuses:
  - a signed organizer message from anyone but the `ORGANIZER`'s account;
  - a `REPLY` from anyone but the attendee it answers for, or for an attendee the copy's base
    lacks there (or in the master, for an instance with no override);
  - a message whose `ORGANIZER` isn't the copy's (`uid_taken`), or whose UID isn't;
  - one naming two `ORGANIZER`s.
- `ApplyMessage` and `ApplyReply` keep RFC 5546's order:
  - a signed message applies only above the signed pair;
  - replies are ordered per attendee;
  - an unsigned message never changes a signed state: at or below the signed pair it is old, above it
    only shown. Where there is no signed pair it applies against the unsigned one.
- `Completes` matches only the signed message the copy holds.
- `NextDTStamp` keeps a slow clock's messages moving.

**Parts** (EE4(1), (3), (4)): each v2 part carries a kind (`1` = base `KYB2` container, `2` =
patch), `keep-alarms` flag (base only), unique `seq`, key reference (`calendar`, `worker` or
`inbox`, with the calendar or inbox key version), worker key ID (for `worker` parts), provenance
label (`client`, `mail`, `booking`, `feed`, `room`, `meeting`), and patch label (empty on bases).
Its AES-GCM AAD is `bind("kycalendar/e2ee/v2/part", org_id, calendar ID, UID, kind, keep-alarms,
sequence, key reference, key version, worker key ID, provenance, label)`. A v2 worker key is
wrapped with HPKE info `kycalendar/e2ee/v2/worker-key` and AAD `bind(org_id, calendar ID,
calendar key version, worker key ID)`. v2 HPKE output is ky-primitives xwing's own envelope,
version byte included. A part under a worker or inbox key is untrusted whatever its label
(`Untrusted`).

**Sealed calendar metadata (EE3, P6):** a client-created calendar's name and description are a
`KCP2` list of exactly one calendar-level part: a base (`kind = 1`, no `keep-alarms`), `ref =
calendar` at the version it was sealed under, provenance `client`, sealed with the part AAD above
and an empty UID, over `bind(name, description)` (at most 255 and 4096 bytes of UTF-8;
`SealCalendarMeta`/`OpenCalendarMeta`). The server can't open it; it stores it only when it has
that shape (`CalendarMetaVersion`), at most 8 KiB, under version 1 at creation and under the
newest version on update, and it refuses a slug other than the calendar's ID. A hosted
browser that creates a collection for a subscription seals the description
`kycalendar:outside-calendar`, keeps it on renames while nobody else ever held a key, and opens `feed` worker parts only in a
collection that carries it.

**What a reading client opens** (`clientcore.OpenItem`): parts under every key version it holds a
verified wrap of, not only the newest. Of worker parts it opens a feed's base as above, a
`booking` base that is the event's first and only base with no calendar-key part beside it, and a `meeting` patch of the one operation
`conference`; any other keeps the entry closed. All of these, and parts under a Rule 2 version,
are untrusted: the entry is shown and exported, and not sealed again as the holder's own. The
skeleton's times must match the newest base, except for a booking: moving one changes only the
skeleton (EE14). A booking is one event at one time with its text, its two people and the time zones
it names; with a repetition, an alarm, an attachment, a link (but the `meeting` one), any other
component or property, a second title or note, or a control character in a value it stays closed. The client says of each such entry where it comes from, and shows
its text without characters that change its direction. A `meeting` link must be an absolute `https` address with a host, without credentials,
spaces or characters that don't show.

The parts of one entry must be one hand's, else it stays closed: in the order of `seq` the key version
never goes down, and a calendar-key part that is not the holder's word (under a Rule 2 version, or late, see
below) never stands beside one that is. Whoever lost access keeps the older keys, and could otherwise add to
an entry in the holder's name. A Rule 2 version never vouches for the calendar's name either: the
calendar then opens without one. The same holds for a name under a superseded version. The owner's
client seals a name under the new key in the same upload: the one the calendar has only while every record of
its key chain lists the owner alone as holder, since anybody else who was given a key could have sealed it;
otherwise only a name the owner confirmed for this change. Without one the calendar has no name until its owner
gives it one. The server takes a personal calendar's name from its owner alone, whatever role somebody else
holds; a group's calendar takes it from its managers. The description that marks a subscription counts only while every record of the
calendar's key chain lists its owner alone as holder, and a rename doesn't carry it on otherwise.

**The newest key only.** The server refuses a write with a part under a calendar key that is not the
calendar's newest version (`409 rotate_required`), whoever sends it. A part the entry already holds may
stay as it is, byte for byte. A calendar's sealed name must be under the newest version too. While
`rotate_required` is set, both are refused under every version there is. A client that gets this answer reads the
calendar and its keys again before it writes. A part under a worker or an inbox key is taken from a client only if
the entry holds it already, byte for byte (else `400 invalid_parts`); a client may drop one. How the server writes
its worker parts is below.

A part under a superseded version counts as the holder's only if the client saw it before, or before it knew
the newer version (Part trust). `clientcore.LateParts` decides that from two readings of an entry, by its
parts: the client keeps the parts of the last reading, which of them were late, and the newest version it
knew then. Between two readings the change feed only moves forward, so what is new in the second arrived
after the first. A client that starts anew has nothing to go by and takes what is there. The server takes no
such part, so this is the client's own check that it didn't. An entry it can't check stays closed; an earlier
reading it can't compare with counts as none, so every calendar-key part under a superseded version is late.

The web client also keeps the newest key version each calendar opened with, and shows a calendar that comes back
with an older one as closed. **Limits:** all of this lasts as long as the page is loaded and unlocked. A page
loaded anew takes the key version, the entries and the contact chains it is served, as far as the signed chains
and the account's pins allow; it can't compare them with what an earlier page saw. A shared calendar that is missing from one listing
and back in the next is read as by a new page. A calendar restored from a backup under an older key opens again after
a reload, unless its grant records are older too.

**The newest grant record (`clientcore.ServedGrants`)** is the one thing the web client keeps beyond the page. Per
calendar it stores the sequence and hash of the newest grant record it verified, or signed and the server stored,
in the browser's `localStorage`, each record as an item of its own so that no tab replaces a newer one with an
older one; it stays there after a sign-out. Served grants that don't contain that record are
older ones, from before somebody's access was lowered or ended: the calendar stays closed, and nothing is signed or
sealed for it. The record counts, too, when the calendar doesn't open, for example because it ends this account's own
access (`clientcore.ServedHead`; only people whose identity the account confirmed count as its signers). A calendar
opened before the record was seen is read again before anything more is sealed in it. A browser that never saw the newer record, or whose storage was cleared, can't tell. If the browser doesn't
store the record (its storage is full or blocked), the page says so and tries again when it next reads the calendar. An export-only
sign-in keeps the mark in the page's memory only.

**Who wrote an entry isn't proven.** Everybody a calendar is shared with holds its key, readers too, and an entry carries no
signature of its writer. The server takes changes only from those who may edit, and decides that in the transaction of the write; the client
can't check that it did. The settings page of the web client says so beside the safety number.

**Worker parts from the server (EE15, P6):** a hosted feed refresh seals the entries that changed
under one fresh worker key per run, wrapped to the newest calendar key version: one base per
object with provenance `feed` and the object's UID. Entries that didn't change keep their part and
its worker key; a new calendar key version seals them all again. Worker keys no entry is under any
more go in the same transaction (`worker_keys`), and `GET /api/e2ee/v1/calendars/{id}/objects/{name}`
returns the wraps its parts name as `worker_keys` (`id`, `key_version`, `wrapped`).

**Meeting room links (EE15, P6):** when a sealed event's KyMessages room has a link, the server
appends one patch (`kind = 2`, the next `seq`) with provenance `meeting` and label `conference`,
over `[{"op":"conference","url":…}]`, under a fresh worker key wrapped to the newest calendar key
version; it replaces an older patch with that provenance and label and leaves every other part as
it is. The skeleton carries the link as the readable `X-KY-ROOM` marker, which the sync compares.
When the room closes, the server drops that patch and the marker and seals nothing new. The
worker key's version must be the calendar's newest when the write lands (else `rotate_required`).
The room's title is `Meeting`: the server never sends a sealed event's title.

**Booking pages (EE14, P6):** the visitor's browser (`internal/clientbooking`) seals a booking to
what the hosted page serves as `seal` (`booking.Seal`: org, cell, calendar ID, newest key version
and public key, chain head, type, title, host address, zone, `manage_prefix`
`https://<host>/book/m#`). It makes a fresh worker key wrapped to that version, a 32-hex UID (also
the booking ID), a 64-hex access token and a 32-byte copy key; the manage link is
`<manage_prefix><UID>.<token>.<copy key base64url, 43 characters>`, and only the token's SHA-256
reaches the server. The hold body (`booking.SealedHold`) holds:
- `hold`: one base, `ref = worker`, provenance `booking`, the UID in its AAD, over
  `bind(name, note)` (`SealBookingHold`/`OpenBookingHold`);
- `parts`: the event's base (`skeleton.SplitV2(…, "booking")`) under the same worker key;
- `copy`: `bind(AES-GCM(copy key, bind("kycalendar/e2ee/v2/booking-copy-key", org, UID), booking
  key), AES-GCM(booking key, bind("kycalendar/e2ee/v2/booking-copy", org, UID), bind(name, note)))`
  (`SealBookingCopy`/`OpenBookingCopy`);
- `mail`: `xwing.Seal(KyPost sending key, "kycalendar/e2ee/v2/booking-mail", bind(org_id, UID),
  bind(UID, name, note, manage link))` (`SealBookingMail`; `OpenBookingMail` is KyPost's side),
  with `mail_key_version`.

The server takes only that shape (`BookingParts`: one base, `seq` 1, under the hold's worker key and
version with provenance `booking`; bounded wrap, copy and mail) at the calendar's newest version,
and builds the event's skeleton itself from the UID, type, title, host, booker address and times.
Confirmation stores the hold's parts unchanged as the event under the hold's version, UID and
calendar, inserts the worker key's wrap, and queues the mail payload in the outbox (`kind =
booking`) in the same transaction; the row then forgets the email, the hold and the payload. A
reschedule moves the skeleton only; a reschedule or cancel brings a new payload the manage page
sealed from the booker copy.

**v2 part list (`KCP2`, E2EE P3):** `calendar_objects.sealed` for a v2 row is:

```
"KCP2" ‖ count(u16)
then, per part:
  kind(u8) ‖ flags(u8) ‖ seq(u64) ‖ ref(u8) ‖ key_version(u64)
  ‖ provenance_len(u8) ‖ provenance ‖ label_len(u8) ‖ label
  ‖ worker_key_id_len(u8) ‖ worker_key_id ‖ sealed_len(u32) ‖ sealed
```

All integers are big-endian. `ref` is `1` (`calendar`), `2` (`worker`) or `3` (`inbox`); `key_version`
is at least 1; `worker_key_id` is empty unless `ref = 2` (16 raw bytes); `sealed` is 1 byte to 2 MiB;
at most 64 parts with unique `seq`. Decoders refuse any other magic (including legacy `KCP1`
unconditionally), unknown flags/refs/provenances, empty ciphertexts, or trailing bytes.

**Server size bound (`BoundV2`, EE16, council F11):** in hosted mode quotas count stored bytes
(`len(skeleton) + len(sealed)`), never a client-declared plaintext size, and `alarm_bytes` is 0.
`BoundV2` bounds the merged object against `MaxObjectSize` as `len(skeleton) + base_sealed +
alarm_base_sealed + sum(later_parts_sealed) * (1 + overrides_added_since_base)`, recording the
base's override `RECURRENCE-ID` set server-side so folded overrides count once inside the base.

**The client planner** (P5, `internal/clientitip`, EE8, EE23): an envelope's content is the
message's v2 base container (`EncodeBase` of `SplitV2(message, signed:<sender>)`), its readable
skeleton the split's skeleton (the iTIP object with `METHOD`), its message ID 16 random bytes in
unpadded base64url. A skeleton-only envelope to an address with no account yet names the
normalized `mailto:` address as its recipient account. A reply record is signed with the
attendee's device key; its organizer field is the organizer's account, or its address when the
organizer has no account.

**Envelopes and replies** (EE8): the envelope's content is sealed to the recipient's inbox key
with HPKE info `kycalendar/e2ee/v2/envelope` and AAD `bind(org_id, sender account, sender
bundle hash, recipient account, recipient inbox key version, recipient inbox key fingerprint,
method, UID, RECURRENCE-ID, SEQUENCE, DTSTAMP, provenance, skeleton hash, message ID,
completes)`. The fingerprint is the SHA-256 of the inbox public key's encoding, and the
skeleton hash the SHA-256 of the readable skeleton bytes as sent. The `envelope` record is those
fields and then the ciphertext's SHA-256, which is signed but not in the AAD. A skeleton-only
envelope has an empty inbox key version, fingerprint and ciphertext hash; delivery stores the
content as an `inbox` part. A reply's `COMMENT` is sealed to the organizer's inbox key with info
`kycalendar/e2ee/v2/comment` and AAD `bind(org_id, attendee account, organizer account, UID,
RECURRENCE-ID, SEQUENCE, DTSTAMP)`; the reply record's comment hash is its ciphertext's SHA-256.

**Launch trust** (E2EE P2, `v2trust.go`, spec "Launch trust" and EE18):
- An **identity safety number** is `SHA-256(bind("kycalendar/e2ee/v2/safety/identity", org_id,
  account ID, identity key version, identity public key))`; a **chain-head safety number** is
  `SHA-256(bind("kycalendar/e2ee/v2/safety/chain", chain ID, list of head hashes))`, one head or
  every fork head, refusing an empty or repeated head. Both are shown as the digest's first 30
  bytes read as six 5-byte big-endian integers, each mod 100000 in five digits; the QR payload is
  `0x01` then the whole digest.
- A **device link** has each device send `SHA-256(bind("kycalendar/e2ee/v2/link-commit", role,
  device ID, X-Wing public key, signing public key, client kind, nonce))` (role `existing` or
  `new`, a fresh 32-byte nonce) and reveal its fields only after holding the other's commitment.
  The SAS is `SHA-256(bind("kycalendar/e2ee/v2/link-sas", org_id, account ID, the existing
  device's six fields, then the new device's six fields))`, shown as its first 4 bytes big-endian
  mod 1000000 in six digits; its QR payload is `0x01` then the digest. A reveal that doesn't
  match its commitment, a second commitment, two parties with one role, and two parties sharing
  a device ID, a key or a nonce are refused.
- A client takes **KyPost sending keys** only from its build (`KyPostSendingKeys`): a `kypost-key`
  record for the cell, signed by one of the build's pinned release-signing keys, with
  `not-before ≤ now < not-after`. Two records for one key version are both dropped. **KyPost arrival keys**
  (`ArrivalKeys`) are `kypost-arrival-key` records under the same rules, except for their times: a signature
  counts if the arrival lies in `not-before ≤ arrived at < not-after` and `now < not-after + 120 days`.
- **The KyPost pin file** (P5, `internal/contentkey/kypost-pins.json`, embedded at build time) is
  JSON `{"format": "kycalendar-kypost-pins/1", "cells": {cell: {"release_keys": {release key ID:
  base64 hybridsig public key}, "sending_keys": [base64 kypost-key record…], "arrival_keys": [base64
  kypost-arrival-key record…]}}}` (`ParseKyPostPins`), where `arrival_keys` may be missing; unknown fields, another format, an empty cell or a release key that doesn't
  parse refuse the whole file, and a malformed embedded file pins nothing. The repository's file
  pins no cell; a release replaces it. Until Krotri Verify ships, the web bundle that carries it
  is only as trustworthy as the server that serves the bundle.
- **External mail** (EE10, `SealKyPostMail`) is `bind(object, record)` sealed to a pinned sending key with
  HPKE info `kycalendar/e2ee/v3/kypost-mail` and AAD `bind("2", cell, org_id, sender account, sender
  address, recipient address, class, method, message ID, key version, expires)`: the object for this one
  recipient (at most 40,960 bytes), `record` empty or, for a REQUEST to somebody invited before, `changed`,
  addresses as lower-case addr-specs without `mailto:`, `class` `outside`, the message ID 22 to 64
  base64url characters, and `expires` Unix seconds at most 24 hours after sealing.
- **Inbound mail** (EE23, `OpenKyPostInbound`) is the whole mailed object KyPost sealed at its
  edge to the recipient's inbox key with info `kycalendar/e2ee/v3/kypost-inbound` and AAD
  `bind("2", cell, org_id, account, from, method, event ID, inbox key version, inbox key hash, proof)`,
  the hash being SHA-256 of the public key in small hex letters and `proof` how far KyPost checked the
  sender (`sender`, `sender_partly`, `provider`).
- **An arrival's signature** (`VerifyArrival`) is a hybridsig signature by an arrival key with label
  `kycalendar/e2ee/v3/kypost-arrival` over `bind("1", arrival key version, cell, org_id, account, mailbox, from,
  method, event ID, proof, arrived at, inbox key version, inbox key hash, sealed hash)`: `mailbox` the main
  address of the mailbox in small letters, `arrived at` Unix seconds, and the sealed hash SHA-256 of the sealed bytes
  in small hex letters. `proof` counts only with it. The contract for all three is
  KyPost's `docs/calendar-sealed-send-v2.md`; KyCalendar's side is `docs/KYPOST-SEALED-SCHEDULING.md`.

**The pin store** (E2EE P2, `v2pins.go`, spec "Launch trust", Signed records "Sealed state",
Chain core item 3):
- Each `pins` record names the SHA-256 of a payload sealed to the account key with info
  `kycalendar/e2ee/v2/pins` and AAD `bind(org_id, account ID, account key version, pin
  sequence)`. The plaintext is `bind("delta", changes, evidence table)` or `bind("checkpoint",
  covered heads, authority heads, state entries, evidence table, state root)`; a change is
  `bind(entry key, set|clear, value, evidence references)`, a state entry `bind(entry key, value,
  evidence references)`, and an evidence item `bind(SHA-256(bind(kind, bytes)), kind, bytes)`
  with kind `head` or `choice`. Decoding refuses an unknown namespace, kind or operation, wrong
  arity, a repeated key, an unsorted list, a missing or unreferenced evidence item, a block whose
  key doesn't name its own candidate-set root, more than 1024 changes or 1 MiB in a delta, more
  than 65536 entries or 64 MiB in a checkpoint, and an evidence item over 1 MiB.
- A reader folds each record's own changes onto the join of its parents' computed states. The
  join is a union (contact heads, choice tags added and removed, blocks, marks, high-water heads,
  org-root candidates), the stricter share policy, and for the default and event calendars the
  value every parent holds, else unset. A head is dropped only when the reader's own chain store
  proves it an ancestor of another kept head.
- A `set` counts only with its proof: a contact's bundle heads and a high-water head (with its own
  sequence) must be records the reader has verified, a share policy a verified org-root record
  naming it, an org-root pin a verified record #1, a verification mark this exact key's identity
  safety number, and a choice exactly one `choice` item for its key whose observed root is the
  parent state's root (covered heads = the record's parents, no authority heads). A clear of a
  choice names tags its parent holds. A writer that only narrows (an ended authority) adds only
  blocks, verified high-water heads, a candidate beside an existing pin and `admin-signed`.
- A checkpoint is accepted only from a full-standing writer, covering exactly its record's
  parents, with the reader's computed state and root; `state root` is
  `SHA-256(bind("kycalendar/e2ee/v2/state", chain ID, covered heads, authority heads, state
  entries, evidence table))`.
- Toward a contact, two or more candidates without exactly one live choice over the current
  candidate-set root, or a stored block over that root, leave no sealing key; so does an active
  candidate holding two or more bundle heads. A recovery with no surviving device writes deltas
  that block every contact, clear every live choice and clear the default and event calendars;
  each fits the delta caps, and a contact's block shares a delta with the clears of its choices.
- Decoding checks a list's count against its cap before splitting any element, and splits the
  payload into exactly its 3 or 6 fields.

**Device lifecycle sealing** (E2EE P2, `v2lifecycle.go`, spec EE2, EE4(1), EE8, EE9(1)(2),
EE11, EE18, EE19):
- Hosted slots accept only `device`, `passkey` and `recovery` (never `passphrase` or server-opened
  kinds). A `passkey` or `recovery` slot's private seed is AES-256-GCM sealed under its
  `SecretKEK` with AAD `bind("kycalendar/e2ee/v2/slot", org_id, kind, account ID, slot ID)`.
- Org-bound HPKE wraps use ky-primitives xwing's own envelope:
  - account key to hosted slot: info `kycalendar/e2ee/v2/account-wrap`, AAD `bind(org_id, kind,
    account ID, slot ID, account key version)`; opening checks `VerifyAccountWrap` against the
    account's verified bundle chain before and after decryption;
  - older account key to newer account key: info `kycalendar/e2ee/v2/previous-key`, AAD
    `bind(org_id, account ID, older version, newer version)`; opening checks `VerifyPreviousKey`
    and stays valid after its signer's revocation;
  - inbox private key to account key: info `kycalendar/e2ee/v2/inbox-key`, AAD `bind(org_id,
    account ID, inbox key version, account key version)`;
  - identity private key (`bind(mldsaSeed, edSeed)`) to a verified device's X-Wing key only
    (never to a passkey or recovery slot): info `kycalendar/e2ee/v2/identity-key`, AAD
    `bind(org_id, account ID, identity key version, device ID, client kind)`;
  - calendar or group seed wrap: info `kycalendar/e2ee/v2/seed-wrap`, AAD `bind(org_id, scope,
    scope ID, version, target kind, target ID, target key version)`;
  - SAS-gated device-add transfer (`bind(acctVer, acctSeed, idVer, mldsaSeed, edSeed, inboxVer,
    inboxSeed, optional checkpoint)`): info `kycalendar/e2ee/v2/link-transfer`, AAD `bind(org_id,
    account ID, SAS digest, existing device ID, new device ID)`.
- `VerifyPinChain` computes each `pins` record's `PinMode` from the account's verified device
  and bundle chains (`IdentityEpoch.PinsEndHeads`) before folding with `FoldPins`: post-cutoff
  deltas narrow only, and post-cutoff checkpoints are refused.

The vectors in `internal/contentkey/testdata/v2-records.json` hold one signed record of every
type; any implementation must decode, verify and hash them (`TestV2VectorsStillVerify`;
regenerate only with `-update-v2` for a new format), and those in `v2-parts.json` must open
(`TestV2PartVectorsStillOpen`). `v2-actions.json` holds the canonical record of every row of the
action-field table and of every `chain` reason, which must decode to the same body, verify and
hash (`TestV2ActionVectorsStillVerify`). `internal/skeleton/testdata/v2-split.json` holds whole
v2 splits: an object, its skeleton and base container, and their merge, which any
implementation must reproduce byte for byte (`TestV2SplitVectors`). `v2-trust.json` holds the
safety-number, SAS (with one substituted vector per transcript field) and KyPost key vectors
(`TestV2TrustVectors`). `v2-pins.json` holds a positive and a rejected delta for every pin
namespace, a checkpoint with its state root, a candidate-set root and a pins AAD
(`TestV2PinVectors`).
