# internal/itip

## Purpose
Pure iTIP (RFC 5546) rules for server-side scheduling (RFC 6638): which messages a write
produces, how inbound messages are checked, and how replies and organizer updates land in a
stored object. Design: `docs/superpowers/specs/2026-10-17-kycalendar-v1b-invitations-design.md`.

## Ownership
Owns calendar user addresses, message building, the inbound boundary and reply merging.
Delivery, queues, credentials and storage belong to their callers; nothing here does I/O.

## Local Contracts
- `Address` is `mailto:` plus a lower-cased RFC 5322 addr-spec of at most 254 bytes, with no
  display name, CR/LF, comma, semicolon, space, quote or angle bracket. `ParseAddress` is the
  only constructor.
- `Outgoing(self, old, new, now)` (old nil: create; new nil: delete):
  - **Organizer** (ORGANIZER is self):
    - REQUEST to every server-scheduled attendee on a create or when `Changed`;
    - CANCEL to removed attendees;
    - CANCEL to all on delete, and on a write that drops ORGANIZER (the last attendee removed), built
      from the previous version so it still names the organizer.
    An answer recorded on the organizer's copy (PARTSTAT only) sends nothing.
  - **Attendee:** a REPLY to the organizer only when self's own PARTSTAT changed and ORGANIZER is
    unchanged since the previous version (so a rewritten ORGANIZER cannot aim a reply at any
    address); a delete is a DECLINED REPLY; an attendee's first write and their other edits send
    nothing.
  - **Anyone else, or no ORGANIZER:** nothing.
  - **Never scheduled by the server:** attendees with `SCHEDULE-AGENT` other than SERVER.
- A **mark** (`Mark`) is what stays in place of a meeting that ended or was removed: one cancelled
  event with its ORGANIZER and no ATTENDEE. `Shared` is an event with attendees or a mark. `Guests`
  lists everyone but the organizer, whatever their SCHEDULE-AGENT, and reports a doubled or
  unreadable attendee. `MaxGuests` (25) is a hosted event's limit, for the server and the client.
- Messages never carry VALARMs or the SCHEDULE-AGENT, SCHEDULE-STATUS and SCHEDULE-FORCE-SEND
  parameters. A REPLY carries only UID, RECURRENCE-ID, DTSTART, SEQUENCE, ORGANIZER, DTSTAMP and
  self's ATTENDEE, so other attendees and the text never leave in a reply. Building a message
  never changes the stored object.
- Single dates of a hosted series (`dates.go`): a date is the value of its RECURRENCE-ID, `""` the series.
  `SeriesMoved` and `DatesMoved` say whose answers stop counting: a changed date asks only about itself, a
  cancelled one nobody. `SeriesCopy` takes an update into a guest's copy and keeps their answers date by date;
  `OneList` is that every date has the same guests. Self-hosted scheduling keeps `AttendeeCopy` and `Significant`.
- `Significant`: DTSTART, DTEND, DURATION, DUE, RRULE, RDATE, EXDATE, STATUS or LOCATION
  changed (a value read as another type, such as a date for a time, too), or an occurrence added or removed. `Changed` adds SUMMARY, DESCRIPTION, ORGANIZER,
  CONFERENCE and the attendee set.
- `BumpSequence` raises SEQUENCE past the old object's highest on a significant change the
  client did not number.
- Inbound is hostile input:
  - `Decode` refuses bodies over `calendar.MaxObjectSize` and `calendar.LongParams` input, and
    turns go-ical panics into `ErrInvalid`.
  - `Validate` accepts METHOD REQUEST, REPLY or CANCEL; VEVENT and VTIMEZONE only; one UID;
    the same ORGANIZER on every VEVENT (the sender is checked against the first); at most 100 attendees per VEVENT and 1000 per object; every
    address valid.
- `ApplyReply(stored, reply, sender)`:
  - changes only the PARTSTAT of the ATTENDEE equal to sender, never times, text, other
    attendees, or overrides the object lacks;
  - ignores a reply to an older SEQUENCE and an unknown PARTSTAT;
  - refuses another UID (`ErrUIDMismatch`) and a sender who is not an attendee
    (`ErrNotAttendee`).
- Building a message or copy re-encodes the object. go-ical's encoder is stricter than its decoder,
  so a client's object can decode and still not encode: `Outgoing` and `AttendeeCopy` return
  `ErrInvalid` then, never panic (the delivery worker runs outside HTTP recovery).
- `AttendeeCopy(request, existing, self)`: the organizer's object without METHOD. It keeps
  self's VALARMs from `existing`, and self's PARTSTAT unless the change is significant, which
  resets it to NEEDS-ACTION.

- `SharedAttendeeCopy` applies the same copy/VALARM rules while preserving every attendee's stored PARTSTAT (or resetting to NEEDS-ACTION on a significant change). A REQUEST for a different guest cannot inject an answer into a shared physical copy. Transport/storage callers still prove the identity of a responding writer before changing quota ownership.

## Verification
- `go test -race ./internal/itip/`
- `go test ./internal/itip/ -run '^$' -fuzz FuzzInbound -fuzztime 60s` (3.6M inputs clean with Outgoing and AttendeeCopy in the target, 2026-10-19)

## Child DOX Index
None.
