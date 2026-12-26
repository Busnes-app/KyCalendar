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
  real release-signing key is an owner ceremony before P8; a release replaces this file and
  rebuilds, with no code change.
- **Until Krotri Verify ships**, the web client carries this file in its served bundle, so the
  web pin is only as trustworthy as the server that serves the bundle. Native builds pin it in
  the build. A Verify-pinned bundle later carries the same file unchanged.

## 2. Where KyCalendar implements the contract

| Contract part | KyCalendar |
|---|---|
| 2 sealed payload | `contentkey.SealKyPostMail`, `KyPostMail.AAD`, `ValidKyPostMessageID`. The browser takes the cell's newest valid pinned key, sets `expires` 24 h ahead, and sends nothing when no key is valid |
| 2a the object for one guest, 3d the text of the mail | `internal/calpart`, the same code as KyPost's: the server never sees either, the browser builds and shows them |
| 3 `POST /api/calendar/itip/sealed` | `kypost{cell, key_version, class, expires}` on `POST /api/e2ee/v1/outbox` (answers) and on the guests route (`internal/api/AGENTS.md`) stores the sealed bytes only: `internal_recipient` or `guest_inside` for an address of the organization, `503 unavailable` when that lookup fails, so an error never lets a colleague's address out as mail. `scheduling.sendSealed` sends it. `sent` and every final refusal end it; `queued` and `duplicate` delete the content and leave the row `with_mail`; anything else, and a KyPost that isn't linked, retries until `expires`, when `outbox-expiry` wipes the payload, paused organization or not |
| 4.5 4a `POST /api/kypost/inbox-key` | `handleKyPostInboxKey`, from the account's accepted bundle head; `404 no_user` for an unknown account, `403 org_not_active` for one of a paused organization. A new bundle record and an identity reset both tell KyPost to ask again (`notifyEnrolled`) |
| 4.5 4b `POST /api/itip/inbound` | `handleSealedInbound` files skeleton and sealed object in the account's scheduling inbox with `proof` and `inbox_key_hash`. `409 stale_key` for another key than the current one (the previous key's 7 days aren't built), `409 inbox_full`, `422 bad_itip` for a REQUEST or CANCEL whose one ORGANIZER isn't `from`, or a REPLY that doesn't answer the account's own meeting. A repeat is filed under the same ID again, so an answer that got lost never loses the mail |
| 4.5 4d `POST /api/calendar/enrolled` | `notifyEnrolled`, retrying, at every accepted bundle |
| 6 `POST /api/calendar/recipients` | `POST /api/e2ee/v1/mail/recipients` passes it on |
| 7 `POST /api/calendar/itip/states` | Job `mail-states` (`scheduling.AskMail`): each `with_mail` row every 5 minutes until its end, given up as `kypost_uncertain` a week after its expiry. `GET /api/e2ee/v1/mail/missed` asks for the number alone |
| 8 what arrived | The browser. Mailed items end after 90 days (`PruneInboxMail`) |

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
