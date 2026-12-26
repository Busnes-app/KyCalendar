# KyPost sealed scheduling: KyCalendar's side

**The contract is KyPost's** `docs/calendar-sealed-send.md` (KyPost-Server, drafted in
KyPost-Server PR #856, owner-approved 9 Dec 2026). It fixes the sealed payload, the routes both
ways, auth, answers, delete rules and the inbound deferral. This file says where KyCalendar
implements each part and records the one piece KyCalendar owns alone: the release pin file. When
the two differ, KyPost's file wins and this one is fixed.

Version 2, for guests outside, is agreed and **not built**: KyPost's
`docs/calendar-sealed-send-v2.md`. Its shared examples are
`internal/clientitip/testdata/calendar-sealed-send-v2.json`, the same bytes as KyPost's
`testdata/calendar-sealed-send-v2.json`; a change goes to both repositories. Everything below describes
version 1.

Design: the E2EE spec (`docs/superpowers/specs/2026-11-29-calendar-client-e2ee-design.md`, EE8,
EE10, EE15, EE23). Formats: `docs/CONTENT-ENCRYPTION-FORMAT.md`.

## 1. The pin file (KyCalendar's)

- KyPost's sending keys are `kypost-key` records, `bind(cell, key version, public key,
  not-before, not-after)` (Unix seconds), signed only by KyPost's offline release-signing key
  (ky-primitives `hybridsig`; signer reference `(kypost-release, release key ID, empty)`). A
  sending key never signs another.
- Clients take them only from their build: `internal/contentkey/kypost-pins.json`, embedded at
  build time, format `kycalendar-kypost-pins/1`:

  ```json
  {
    "format": "kycalendar-kypost-pins/1",
    "cells": {
      "<cell>": {
        "release_keys": { "<release key ID>": "<base64 hybridsig public key>" },
        "sending_keys": [ "<base64 encoded kypost-key record>", "..." ]
      }
    }
  }
  ```

- A release carries the current and the next key with overlapping `not-after`. Clients refuse a
  key outside `not-before ≤ now < not-after`, and drop both records when one version appears
  twice. Unknown fields, another format, an empty cell or a release key that doesn't parse make
  the whole file pin nothing.
- The repository's file pins nothing, and tests generate their own release and sending keys. The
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
kycalendar-kypost-keys check -pins <file> [-signing-key <file>] [-sending-keys <file>]
kycalendar-kypost-keys next  -signing-key <file> -pins <file> -out <new directory>
```

| File | | Where it belongs |
|---|---|---|
| `signing-key.json` | secret, sealed with the passphrase (Argon2id, AES-256-GCM) | on two sticks in two places, never on a server |
| `calendar-sending-keys.json` | secret, **not** sealed | KyPost's secret store (`KYPOST_CALENDAR_SENDING_KEYS_FILE`); delete every other copy |
| `kypost-pins.json` | public | the hosted build, in place of `internal/contentkey/kypost-pins.json` |

The page's `calendar.wasm` and the server both embed the pin file. The hosted build therefore replaces it
**before** `npm run build` in `web/`, and only then runs `go build -tags kyhosted`. Use a run's files only
when it ended with "OK".

- `new` makes the signing key and two sending keys, for 12 and 24 months. Both are valid at once.
  Browsers take the newest; the other is the reserve. The passphrase has at least six random words.
- `check` says "OK" only when every key of every cell in the pin file can be used today. With
  `-sending-keys` KyPost's file must also hold the secret of every one of them; older secrets beside
  them are fine. A signing key is compared with its own cell only; the output names
  the others. After the release, run it on the released file with each cell's signing key: this shows
  that the build carries the owner's keys. The short number is 80 bits of the signing key's ID.
- `next` keeps the newest key as the reserve and adds one for 24 months. Run it two months before the
  first key ends (`check` names the day). Its `calendar-sending-keys.json` holds only the new key.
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

  All three files hold secrets. `merged.json` is made with mode 0600, and the command stops if there is one
  already. KyPost's file keeps that mode, readable by KyPost's user alone. Delete the working copies afterwards.

- `new` writes a pin file with its own cell alone. Join it with the pins of the other cells; for the same
  cell the new entry takes the old one's place:
  `jq -s '.[0].cells += .[1].cells | .[0]' has-pins.json new-pins.json > pins.json`.
- **A signing key that may be in other hands** is replaced with `new`, never with `next`. A lost one
  too, before the first sending key ends. For a stolen sending key take its record out of the pin
  file and out of KyPost's file, and release.

## 2. Where KyCalendar implements the contract

| Contract part | KyCalendar | Built in |
|---|---|---|
| §2 sealed payload: plaintext, `info`, AAD with `expires`, message ID | `contentkey.SealKyPostMail`, `KyPostMail.AAD`, `ValidKyPostMessageID`; `clientitip.PlanEdit` picks the cell's newest valid pinned key, sets `expires` 24 h ahead, and sends nothing when no key is valid | P5a |
| §3 `POST /api/calendar/itip/sealed`; delete on the listed answers and at `expires`; never re-seal | `POST /api/e2ee/v1/outbox` with `kypost{cell, key_version, expires}` stores the sealed bytes only (`internal_recipient` for an org address, and `503 unavailable` when the recipient lookup fails, so a store error never lets an org address out as mail); `scheduling.deliverSealed` sends them with `kypost.Client.SendSealed` under event ID `kycal-sealed-<message ID>`; 2xx, 410 and the refusals about the payload itself (`duplicate`, `bad_body`, `bad_from`, `sending_off`, `bad_seal`, `bad_ics`, `bad_recipient`, `no_invitation`, `external_send_blocked`, `too_many_recipients`, `suppressed`, `send_safety`: `kypost.SealedFinal`) delete, and everything else retries until `expires` (429, 5xx, network errors, `401 bad_signature`, `404 kycalendar_off`/`sealed_off`/`no_user`, `403 send_paused` and any code on neither list); the `outbox-expiry` job wipes a pending payload at its `expires`, paused org or not | P5b |
| §4a `POST /api/kypost/inbox-key` | `handleKyPostInboxKey` answers from the account's accepted bundle head; `404 no_user` for an unknown account, and `404 e2ee_off` when hosted E2EE is off, the only answer that lets KyPost forward in plaintext | P5b |
| §4b sealed inbound to `/api/itip/inbound` | `handleSealedInbound` stores `skeleton` and `sealed` in the account's scheduling inbox (409 `stale_key` for another inbox key version, 409 `inbox_full` when the inbox's mail share is full, 422 `bad_itip` for a REQUEST or CANCEL whose one ORGANIZER isn't `from`, or a REPLY that doesn't answer the account's own meeting: only an organizer speaks for their meeting, as for plaintext mail); the client opens it with `clientitip.OpenMail` / `ReceiveMail` (`contentkey.OpenKyPostInbound`), splits it itself, and shows it as mail | client P5a, server P5b |
| §4d `POST /api/calendar/enrolled` | `notifyEnrolled` sends it, retrying, when an account's first bundle is accepted | P5b |

**Where delivered messages wait.** Envelopes, replies and sealed mail go to the recipient's
**scheduling inbox**, not into a calendar: a calendar object has nowhere to keep the envelope's
signed record, which the recipient's client needs to verify it. Free/busy reads the inbox
(`scheduling.PersonalBusy`), so times count with no device online. The client files an item by
writing the object with `fold_inbox_id`; the server checks that the item is the writer's own and
the calendar is the writer's, keeps the sender charged for a new invitation's copy (only up to
the bytes the sender delivered, plus `store.FoldResealAllowance`), and deletes the item in the
same transaction. Free/busy binds a copy to its organizer: an inbox message supersedes a stored
copy only when its one ORGANIZER is the copy's, and a client envelope must name its sender as
ORGANIZER. Mailed REQUESTs count only for a meeting the account already holds from that
organizer: a new mailed invitation adds no busy time until the client files it, as plaintext
mail stays pending, so an outside sender can't mark anyone busy. Free/busy doesn't even read mail
for a meeting the account doesn't hold, reads no skeleton over 64 KiB, and decodes the inbox
inside its 2-second budget. Mail rows (no sending account) may use at most `store.MaxInboxMail` rows and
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
