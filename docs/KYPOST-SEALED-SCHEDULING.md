# KyPost sealed scheduling: KyCalendar's side

**The contract is KyPost's** `docs/calendar-sealed-send-v2.md`, together with sections 1 (sending keys) and 5
(booking mail) of its `docs/calendar-sealed-send.md`. It fixes the sealed payload, the routes both ways,
the answers, the limits, the skeleton and what is kept how long, for multi-tenant servers. This file says
where KyCalendar implements each part and records the one piece KyCalendar owns alone: the release pin
file. When the two differ, KyPost's file wins and this one is fixed.

The shared examples are `internal/clientitip/testdata/calendar-sealed-send-v2.json`, the same bytes as
KyPost's `testdata/calendar-sealed-send-v2.json`; a change goes to both repositories.

Design: the E2EE spec (`docs/superpowers/specs/2026-11-29-calendar-client-e2ee-design.md`, EE8,
EE10, EE15, EE23). Formats: `docs/CONTENT-ENCRYPTION-FORMAT.md`.

## 1. The pin file (KyCalendar's)

- KyPost's sending keys are `kypost-key` records, `bind(cell, key version, public key,
  not-before, not-after)` (Unix seconds), signed only by KyPost's offline release-signing key
  (ky-primitives `hybridsig`; signer reference `(kypost-release, release key ID, empty)`). A
  sending key never signs another.
- Its **arrival keys** are `kypost-arrival-key` records with the same fields and the same signer. The
  process that receives mail signs each calendar part with one (contract, section 4). Neither kind of
  key can stand in for the other: the record type is part of what the release-signing key signed.
- Clients take them only from their build: `internal/contentkey/kypost-pins.json`, embedded at
  build time, format `kycalendar-kypost-pins/1`:

  ```json
  {
    "format": "kycalendar-kypost-pins/1",
    "cells": {
      "<cell>": {
        "release_keys": { "<release key ID>": "<base64 hybridsig public key>" },
        "sending_keys": [ "<base64 encoded kypost-key record>", "..." ],
        "arrival_keys": [ "<base64 encoded kypost-arrival-key record>", "..." ]
      }
    }
  }
  ```

- A release carries the current and the next key of each kind with overlapping `not-after`. Clients
  refuse a sending key outside `not-before ≤ now < not-after`, and drop both records when one version
  of a kind appears twice. An arrival key counts for what arrived in `not-before ≤ arrived_at <
  not-after`, until 120 days after its end: a part can wait 30 days in KyPost and 90 in the inbox.
  `arrival_keys` may be missing: then no arriving mail is proven. Unknown fields, another format, an empty cell or a release key that doesn't parse make
  the whole file pin nothing.
- The repository's file pins nothing, and tests generate their own keys of every kind. The
  real keys are made as "Making the keys" below says; the hosted build puts them in place of this
  file, with no code change. They are never committed here (`TestV2KyPostPinFile`).
- **Until Krotri Verify ships**, the web client carries this file in its served bundle, so the
  web pin is only as trustworthy as the server that serves the bundle. Native builds pin it in
  the build. A Verify-pinned bundle later carries the same file unchanged.

### Making the keys

`cmd/kycalendar-kypost-keys` makes them. It opens no network connection, writes only into a new
directory that its owner alone can read, prints no secret, and checks what it wrote. Build it with
`go build ./cmd/kycalendar-kypost-keys`, then go offline.

```
kycalendar-kypost-keys new   -cell <cell> -out <new directory>
kycalendar-kypost-keys check -pins <file> [-signing-key <file>] [-sending-keys <file>] [-arrival-keys <file>]
kycalendar-kypost-keys next  -signing-key <file> -pins <file> -out <new directory>
```

| File | | Where it belongs |
|---|---|---|
| `signing-key.json` | secret, sealed with the passphrase (Argon2id, AES-256-GCM) | on two sticks in two places, never on a server |
| `calendar-sending-keys.json` | secret, **not** sealed | KyPost's secret store (`KYPOST_CALENDAR_SENDING_KEYS_FILE`); delete every other copy |
| `calendar-arrival-keys.json` | secret, **not** sealed | the secret store of KyPost's receiving process alone (`KYPOST_CALENDAR_ARRIVAL_KEYS_FILE`); delete every other copy |
| `kypost-pins.json` | public | the hosted build, in place of `internal/contentkey/kypost-pins.json` |

The page's `calendar.wasm` and the server both embed the pin file. The hosted build therefore replaces it
**before** `npm run build` in `web/`, and only then runs `go build -tags kyhosted`. Use a run's files only
when it ended with "OK".

- `new` makes the signing key, two sending keys and two arrival keys, each pair for 12 and 24 months.
  All are valid at once. Browsers seal to the newest sending key; the other is the reserve. KyPost signs
  with the older arrival key while it is valid, since more builds know it. The passphrase has at least six random words.
- `check` says "OK" only when every key of every cell in the pin file can be used today. With
  `-sending-keys` KyPost's file must also hold the secret of every one of them; older secrets beside
  them are fine. With `-arrival-keys` it works out the public half of every secret in KyPost's file and
  compares it, and both times, with the record in the pin file. It fails for a secret that is missing,
  belongs to another record or has ended. It names the day by which the next arrival key is due and
  warns when that day has passed or no arrival key is valid; neither holds up a release. A signing key is compared with its own cell only; the output names
  the others. After the release, run it on the released file with each cell's signing key: this shows
  that the build carries the owner's keys. The short number is 80 bits of the signing key's ID.
- `next` keeps the newest key as the reserve and adds one for 24 months. Run it two months before the
  first key ends (`check` names the day). Its two secret files hold only the new keys.
  The new arrival key signs from 90 days later on, so that builds which know it are out by then. Records
  of arrival keys stay in the pin file until 120 days after their end. A cell that had none gets two that
  are valid at once.
  It refuses when no old key is valid any more (use `new`), and when an old key was made later than
  this computer's clock says. It checks its own cell and says "OK for <cell> only" when the pin file has
  others: run `check` on the whole file then.
- **KyPost gets the new secrets before the release that pins their keys, beside the ones it has.** This
  holds for `next`, and for `new` when it replaces a signing key or adds a cell: browsers with an older
  build go on using the old keys. Never overwrite KyPost's file; add to it (`has.json` is KyPost's file,
  `new.json` the new one), and give the result to `check` with the new pin file:

  ```
  (umask 077; set -C; jq -s --arg cell <cell> '.[1].cells[$cell] as $add |
    if ($add|length)==0 then error("no keys for " + $cell)
    else .[0].cells[$cell] += $add | .[0] end' has.json new.json > merged.json)
  ```

  The arrival keys are joined in the same way, in their own files. There the secret of a key that has
  ended is taken out as well; `check` says which.

  All three files hold secrets. `merged.json` is made with mode 0600, and the command stops if there is one
  already. KyPost's file keeps that mode, readable by KyPost's user alone. Delete the working copies afterwards.

- `new` writes a pin file with its own cell alone. Join it with the pins of the other cells; for the same
  cell the new entry takes the old one's place:
  `jq -s '.[0].cells += .[1].cells | .[0]' has-pins.json new-pins.json > pins.json`.
- **A signing key that may be in other hands** is replaced with `new`, never with `next`. A lost one
  too, before the first sending key ends. For a stolen sending or arrival key take its record out of the
  pin file and out of KyPost's file, and release. A build without an arrival key's record takes nothing it
  signed as proven. What was filed on its word before names the key's version in the event's sealed state.

## 2. Where KyCalendar implements the contract

| Contract part | KyCalendar |
|---|---|
| 2 sealed payload | `contentkey.SealKyPostMail`, `KyPostMail.AAD`, `ValidKyPostMessageID`. The browser takes the cell's newest valid pinned key, sets `expires` 24 h ahead, and sends nothing when no key is valid |
| 2a the object for one guest, 3d the text of the mail | `internal/calpart`, the same code as KyPost's: the server never sees either, the browser builds and shows them. The text names at most ten dates that differ, at least one of each kind; the browser puts the newest cancelled and the newest changed date first in the object, so the date a mail is about is among them |
| 3 `POST /api/calendar/itip/sealed` | `kypost{cell, key_version, class, expires}` on `POST /api/e2ee/v1/outbox` (answers) and on the guests route (`internal/api/AGENTS.md`) stores the sealed bytes only: `internal_recipient` or `guest_inside` for an address of the organization, `503 unavailable` when that lookup fails, so an error never lets a colleague's address out as mail. `scheduling.sendSealed` sends it. `sent` and every final refusal end it; `queued` and `duplicate` delete the content and leave the row `with_mail`; anything else, and a KyPost that isn't linked, retries until `expires`, when `outbox-expiry` wipes the payload, paused organization or not |
| 4.5 4a `POST /api/kypost/inbox-key` | `handleKyPostInboxKey`, from the account's accepted bundle head; `404 no_user` for an unknown account, `403 org_not_active` for one of a paused organization. A new bundle record and an identity reset both tell KyPost to ask again (`notifyEnrolled`) |
| 4.5 4b `POST /api/itip/inbound` | `handleSealedInbound` files skeleton and sealed object in the account's scheduling inbox with `proof`, `inbox_key_hash` and, where KyPost sent one, `signed`. Of `signed` (`key_version`, `mailbox`, `arrived_at`, `signature`) it checks only the form (`400 bad_body`), and judges and logs nothing. It stores `key_version`, `arrived_at` and `signature` and hands them to the browser; `mailbox` isn't kept, since the browser takes its own account's address. `409 stale_key` for another key than the current one (the previous key's 7 days aren't built), `409 inbox_full`, `422 bad_itip` for a REQUEST or CANCEL whose one ORGANIZER isn't `from`, or a REPLY that doesn't answer the account's own meeting. A repeat is filed under the same ID again, so an answer that got lost never loses the mail |
| 4.5 4d `POST /api/calendar/enrolled` | `notifyEnrolled`, retrying, at every accepted bundle |
| 6 `POST /api/calendar/recipients` | `POST /api/e2ee/v1/mail/recipients` passes it on |
| 7 `POST /api/calendar/itip/states` | Job `mail-states` (`scheduling.AskMail`): each `with_mail` row every 5 minutes until its end, given up as `kypost_uncertain` a week after its expiry. `GET /api/e2ee/v1/mail/missed` asks for the number alone |
| 8 what arrived | The browser, as the next paragraph says. Mailed items end after 90 days (`PruneInboxMail`) |

**What counts of a mailed message** (contract, sections 4 and 8; `contentkey.VerifyArrival`,
`internal/clientitip/mailed.go` and `marks.go`). `proof` counts only together with a valid signature: by an
arrival key that the build pins for the cell, for this account's own address as `mailbox`, over the sealed
bytes. Without one, whatever the cause, the part is treated as `provider`. The arrival that caps `DTSTAMP`
is the signed one; without a signature it is the moment KyCalendar took the delivery. With `proof` `sender`:

- An **answer** is filed without a question, as "answered by mail", if it comes from a guest who was told by
  ordinary mail and never answered with a signature, and is about the event, or the date, as it is. If it
  names a start, that must be the same instant (the same day for an all-day event); one that differs or can't
  be read is only offered. It never replaces what the organizer set later.
- A **cancellation** that meets the four conditions of section 8 marks the event, or only its date, without a
  question. The page says "cancelled by e-mail" and by whom. Nothing is deleted, and one click takes the mark
  back. The same cancellation or an older one doesn't mark it again; a newer message counts anew.
- A new or changed **invitation** always waits for the member.

The version of the arrival key is kept in the event's sealed state with everything filed this way. A
server without arrival keys, self-hosted ones among them, offers every mailed message to the member and files
none by itself.

**Where delivered messages wait.** Envelopes, replies and sealed mail go to the recipient's
**scheduling inbox**, not into a calendar: a calendar object has nowhere to keep the envelope's
signed record, which the recipient's client needs to verify it. Free/busy reads the inbox
(`scheduling.PersonalBusy`), so times count with no device online. The client files an item by
writing the object with `fold_inbox_id`; the server checks that the item is the writer's own and
the calendar is the writer's, keeps the sender charged for a new invitation's copy (only up to
the bytes the sender delivered, plus `store.FoldResealAllowance`), and deletes the item in the
same transaction. Free/busy binds a copy to its organizer: an inbox message supersedes a stored
copy only when its one ORGANIZER is the copy's, and a client envelope must name its sender as
ORGANIZER. Mail counts for nothing in free/busy until the client files it, whatever it says about a
meeting the account holds: only the client judges how far its sender is proven, and nobody outside
can mark anyone busy or free. Free/busy reads no skeleton over 64 KiB, and decodes the inbox inside its
2-second budget. Mail rows (no sending account) may use at most `store.MaxInboxMail` rows and
`store.MaxInboxMailBytes` of an inbox, no item is larger than an object (1 MiB), and a
colleague's envelope that meets a full inbox is retried until its expiry, never dropped.

## 3. The day-one experience (owner, 9 Dec 2026)

A new hire whose account IT created before they first signed in:

- **Invitations from colleagues** (same org, EE23) are skeleton-only envelopes in the account's
  scheduling inbox from the moment they are sent. Free/busy reads them before any device exists.
  At first sign-in the client files them into the personal calendar. The new hire sees each
  meeting's **time block, organizer, attendees, recurrence and status**, labelled "details
  arrive when the organizer is next online". There is no title yet: `SUMMARY`, `DESCRIPTION`
  and `LOCATION` are never in a skeleton.
- **When the organizer's sending device next comes online**, it sees the new hire's bundle and
  sends a completion envelope sealed to their inbox key. Title, description, location and the
  rest fill in. If the organizer has changed the copy since, or the sending device is gone, the
  organizer approves a new message in a verified client instead.
- **Invitations from outside by mail** are held by KyPost (its contract, §4c) and delivered
  sealed at enrollment, complete but shown as mail, untrusted. If the new hire doesn't enroll
  within 30 days, KyPost deletes the held item and tells the **recipient** in their inbox.
- Hosted accounts are not all enrolled at Emergency-Kit setup today (KyIdentity; see the P5a
  pull request), so the skeleton-only path is what makes day one work.
