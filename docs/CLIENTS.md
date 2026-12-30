# Clients

[Product overview](../README.md) · [Standalone installation](../INSTALL.md)

Commands and unlinked file paths below are relative to the repository root.

## Connect a phone

Native clients need the server on HTTPS. With an `https://` `KY_APP_URL`, session cookies are
`Secure` and HSTS is sent; `KY_COOKIE_SECURE=false` overrides that for local testing only. Sign in as an everyday user (administrators are refused
on CalDAV), open **Settings** (the gear beside Sign out) → **Phones & apps**, name the device and create an app password. The page shows
the server, your user name and the password once; revoke it there at any time.

- iPhone and iPad: Settings > Calendar > Accounts > Add Account > Other > Add CalDAV Account.
- Android: DAVx5 > Add account > Login with URL and user name, URL `https://<your host>/`.
- Thunderbird: New Calendar > On the Network, location `https://<your host>/`.

Enter the app password where the client asks for a password. Per-user caps are in
[Calendar limits](ACCOUNTS-AND-GROUPS.md#calendar-limits).

## Hosted Krotri calendars: what works today

Hosted calendars are end-to-end encrypted: your browser seals what you write before it leaves,
and the server stores only what it needs to schedule. Sign in with your Krotri account; Calendar
unlocks from your suite keyring, so there is no separate Calendar password or recovery code (keep
your Krotri Emergency Kit). In the web app you can:

- keep personal calendars and task lists, and create more of them;
- see your own safety number;
- open calendars and task lists that members of your organization share with you, to view or to
  edit. The first one from a person opens after you accept them: compare the safety number shown with
  the one in their Calendar settings. You can know up to 50 people this way per account. A person
  whose encryption key has changed stays blocked, and calendars shared with or by them stay closed,
  until you confirm the change;
- where your organization has invitations switched on, invite up to 25 colleagues to an event, also a
  repeating one, and answer theirs ([below](#inviting-colleagues-to-a-hosted-event));
- take bookings through booking pages, which seal the visitor's details in their browser. Hosted
  booking stays off until a release pins KyPost's sending key.

- share a calendar of your own with a member of your organization, to view or to edit, change that and stop it,
  once the server allows it ([`KYCALENDAR_SHARING`](RUNNING.md#sharing-calendars-on-a-multi-tenant-server)).
  They are found only by their main mailbox address, not by an alias. Stopping gives the calendar a new key; the person may keep what they opened before. Which of its people wrote an
  entry in a shared calendar can't be proven.

Not yet in the browser: group calendars. Also:

- **Server-side CalDAV, app passwords and the `/mcp` endpoint were removed in every mode**
  (`AGENTS.md`, Option 2 Cleanup-2), so the phone, app-password and AI-agent sections of this
  page are out of date and describe nothing you can set up now. Native calendar apps are meant to
  reach calendars through a local bridge on your computer, and Android through its own app. Neither
  is built or released yet, and the iPhone app is not planned for launch (web on iPhone instead).
  The web app is the client that works today on a single-tenant install.

### Inviting people to a hosted event

- **Invite.** Add addresses under *People* in the event window. Before anything is saved, Calendar asks who
  is told. Somebody you leave out stays marked as not told. Guests get the event in their Calendar, not by
  mail. The server reads who is invited, when the event is and what each person answers; title, place and
  notes are encrypted.
- **Answer.** *Invitations* above the calendar counts what waits for you. Your calendar files later changes
  and cancellations that people you know have signed by itself, whenever it is open.
- **Change or cancel.** Every change asks again who is told. An event with guests is moved in its window,
  not by dragging. A cancelled event stays crossed out until everybody was told; then you can remove it. It
  can't be switched on again: use *Copy as new event*.
- **Repeating events** are one invitation: guests see how it repeats, answer for all dates, and can
  answer differently for the date they opened. The same people are invited to every date. *This event* changes
  or cancels only the date that is open, and only that date asks again if its time or place changed; a cancelled
  date disappears from everybody's calendar. *All events* changes or cancels the whole event: another start or
  another repeat rule puts dates that you had changed or cancelled back, and Calendar says so first. "This and
  all following" isn't offered. People outside get the whole event again by mail, with the change in words. An
  event can't have guests if it repeats more than once a day. It has to start on one of its own days, each date can last up to 7 days,
  and at most 500 dates can be left out.
- **Each guest's line** shows the answer and whether the last message arrived. A message that couldn't be
  delivered within 24 hours is given up; *Send again* sends the event as it is now. *Times only* means that
  the guest hadn't set up encryption: use *Send details* once they have. *Delivery couldn't be confirmed* means
  that the server no longer knows the message; you can send it again.
- **People outside**, once the operator has switched it on: they get an ordinary mail from your address, with
  the event attached for their calendar program. Ordinary mail isn't end-to-end encrypted, so their mail
  provider can read the invitation. Calendar shows you the whole mail before it goes. It names no other guest.
  *Handed to their mail provider* means just that: it doesn't say that they read it. Customers of Krotri in another
  organization can't be invited yet.
- **Answers by mail.** When somebody outside presses Yes, Maybe or No in their mail program, the event shows
  it as *answered by mail* if Krotri Mail could prove the sender's address. Otherwise the answer waits
  under *Invitations*, with the sender's address, until you accept it. Calendar says if it may be about an earlier
  time or place. An answer that a colleague signed is never replaced by a mail. If somebody outside writes back in
  words or phone you, open the event and use *Set answer*. The mail itself is in your mailbox too.
- **Invitations from outside** wait under *Invitations* and are always *Not confirmed*. Nothing is in your
  calendar before you decide. Your answer goes back by ordinary mail. If nobody has proven who sent the
  invitation, answer in the mail itself; you can still add the event. A later change from the same address
  waits there too, until you accept it. A cancellation crosses the event or the date out if Krotri Mail could
  prove the sender's address, and *Undo* in the event takes that back; otherwise it waits as well. An event that a colleague signed is
  never changed by ordinary mail.
- **Somebody who has left** can't be told. Leave them out when you save, or send again to the others one by
  one. An event whose organizer has left can be removed without telling them.
- **"Not confirmed yet"** means that you haven't compared safety numbers with that person. **"Not
  confirmed"** means that nobody signed the message, so we can't tell who sent it. When somebody's key has
  changed, nothing goes to them and no answer of theirs is filed until you compare the new number. You can
  know up to 50 people this way.

## Book a room from a phone or desktop app

Add the room's calendar address as an attendee (an administrator copies it from Rooms and
equipment; it looks like `resource-<id>@kycalendar.invalid`). KyCalendar answers for the room
when the event is saved: Accepted, Declined, or Needs action while an approver decides. Your
app shows the answer after its next sync. The web calendar also says why a room was declined.
Nothing is ever mailed to a room address.

### Tasks

Task lists are CalDAV calendars holding to-dos (VTODO), so the same tasks show in the web
Tasks screen and in your apps. On Android, add the account in DAVx5 and open the task lists in
Tasks.org or jtx Board. Apple Reminders and Thunderbird pick them up from the same account.
Priority, status, due and start dates, notes, tags, subtasks, repeats and reminders are standard
properties, and edits in the web keep everything an app wrote that the web does not show.
Areas, saved views, estimates and habits exist only in KyCalendar; apps see ordinary lists and
tasks.

## Connect an AI agent

AI agents such as OpenClaw and Hermes Agent reach your personal calendars over MCP at
`https://<your host>/mcp`. On **Settings** → **Phones & apps**, choose **AI agent** and an access level:

- **Read only** (the default): the agent sees your schedule, your tasks and the free gaps in a
  day (busy times only, no titles).
- **Read and write**: it can also add events and tasks and change, complete or place in the day
  the ones it created. The switch **Can also change events it did not create** lets it change
  any of your events and tasks.

No agent can delete events, tasks or lists, or see group calendars and group task lists. The page shows the token once, with config
for both agents that reads it from `KYCAL_TOKEN`, and the command to install the KyCalendar
skill (served at `/agent/skills/kycalendar/SKILL.md`), which teaches the agent the tools and
when to ask you first. You can change an agent's access there later. An agent token unused for
90 days is revoked; an agent token never works over CalDAV, nor a phone's password over MCP.

Event text can come from other people, and an agent may treat it as instructions. Give an
agent write access only if you trust everyone who can message it.

## Exporting a sealed organization

`kycalendar export-org -org <id> -out <dir> -signing-key <keyfile>` (or `KY_EXPORT_SIGNING_KEY_FILE`)
writes a sealed calendar as ciphertext, not as a readable file, and signs a snapshot commitment
(`commitment.json`) covering the org ID, export timestamp, every archive file's digest, exact
calendar IDs, and current chain heads. See [Sealed export signing key](RUNNING.md#sealed-export-signing-key)
for generating, provisioning, and rotating the export signing keypair. Each member verifies the
archive against the authorized export public key and opens their own calendars offline, with the
recovery code read from standard input so it never reaches a command line:

```
kycalendar-open-export -in <export folder> -out <new folder> -export-key <pubkey-file> -recovery-code -
```

`export-org` reports success only once the archive is on disk: it syncs every file and folder
before moving the finished archive to `-out`, and the folder above after, and it never replaces
anything already at `-out`, even an empty folder. On a filesystem without an atomic no-replace
rename it first creates `-out` as an empty folder to claim the name; a crash at that moment can
leave that empty folder behind, which is not an archive: delete it and run the export again. If
the export fails after the move and cannot remove `-out` either, it says so: delete `-out` before
running it again.

The archive opens only with a recovery code. A member who set up Calendar in the browser with their
suite key has none, and nothing opens their calendars from the archive. While the organization is due
for deletion, or suspended because it wasn't paid, they sign in to Calendar as usual and download their calendars as readable files; make
sure they do that before the purge.

Before an org is purged (the purge deletes the only other copy):

1. Keep the archive on storage separate from the server.
2. Keep, apart from the archive, a copy of `kycalendar-open-export`, the trusted public signing
   key (`-export-key`), and each member's recovery code (the member keeps their own).
3. Have a member open the archive once with `kycalendar-open-export` as a test. It must exit with
   status 0, or every calendar and object it reports must have been dealt with as described below.

Pass `-org <id>` and `-not-before <RFC3339>` to enforce an expected org ID and minimum export time.
By default, `export-org` checks that the archive stays within `kycalendar-open-export`'s conservative
default limits (64 MiB per file, 512 MiB total archive bytes, 10,000 files, 1,000 members, 2,000
calendars, 256 chunks per calendar, 4,096 total chunks, 100,000 objects per calendar, 250,000 total
objects, 256 MiB archive-wide decoded output, per-member decoded output, and live decoded
memory, and 1,024 distinct time zone definitions per calendar); `kycalendar-open-export` streams verified calendars to disk so live memory stays bounded to
the active calendar. Pass `-allow-large` to `export-org` and the reported `-max-*` limit flags
(including optional `-max-member-decoded-bytes` and `-max-memory-bytes`) to `kycalendar-open-export`
when exporting a larger organization. `export-org` sees only the time zone rules a skeleton keeps,
not sealed zone names, so a calendar can hold more distinct definitions than it reports; the
opener then names the calendar and the `-max-timezones` value that opens it. Raising that limit
never raises `-max-memory-bytes`.

When `kycalendar-open-export` names a limit for a calendar (on standard error and under
`not_recovered` in `report.json`), open the same archive again into a new `-out` folder, with the
same command plus the flag and value it named, for example `-max-timezones 1300`. The archive is
not changed by opening it, so nothing is lost by the first attempt. If the second attempt stops
with a memory limit instead, also raise `-max-memory-bytes` on a machine with that much free
memory. Repeat until the command exits 0, then keep that folder.

An object with a parameter value over 1 KiB (which current clients never seal) opens but cannot go
into the calendar file. It is saved byte for byte in its own `.ics` file, in a folder named after
the calendar file with `.import-by-hand` added, and listed under `import_by_hand` in `report.json`
and on standard error with its file and what it leaves out. Check it with the member and import it
by hand. The calendar is marked `partly_recovered` and the command exits non-zero, whatever flags
are given.

Events and names sealed under a key the calendar no longer uses, for example since somebody's access
ended, are kept apart: the events in their own file named after the calendar file with `.older-key`
added, the name under `older_key` in `report.json`, both with a note there and on standard error.
Whoever had access at that time could have changed them or brought them back later, and an archive
can't show whether they did, so check them with the member before importing them. They don't count as
missing. If only the calendar's own events are over the time zone limit, the older ones are still
saved: the calendar then has the status `not_recovered` and no file, the reason is under the member's
`not_recovered`, and the command exits non-zero. Content under a key version the member doesn't hold is listed as a problem with that version
and does count.

The tool prints the verified org ID and export timestamp and
records them in `report.json`; objects that do not open are listed in `report.json`, never left out
silently. It prints each calendar it recovered and where it wrote it. A calendar in which some
events or its name did not open is written with everything that did, marked `partly_recovered` in
`report.json` with the number `missing` and the problems listed. A calendar you hold a key for
that cannot be recovered at all (for example one with more time zone definitions than
`-max-timezones` allows, or one whose file cannot be written) is skipped on its own: the others are still
written, and the skipped one is named with the reason on standard error and under `not_recovered`
in `report.json`. If any calendar is partly recovered or not recovered, the command exits non-zero. File and folder names are made safe for Linux, macOS and Windows: long IDs
are shortened with a hash suffix and Windows device names such as `CON` get a `_` prefix; the
calendar's real ID is in `report.json`. This is the only way to read a sealed export; the hosted web
client holds the keys for everyday use.
