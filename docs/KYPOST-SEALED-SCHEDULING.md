# KyPost sealed scheduling: KyCalendar's side

**The contract is KyPost's** `docs/calendar-sealed-send.md` (KyPost-Server, drafted in
KyPost-Server PR #856, owner-approved 9 Dec 2026). It fixes the sealed payload, the routes both
ways, auth, answers, delete rules and the inbound deferral. This file says where KyCalendar
implements each part and records the one piece KyCalendar owns alone: the release pin file. When
the two differ, KyPost's file wins and this one is fixed.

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

| Contract part | KyCalendar | Built in |
|---|---|---|
| §2 sealed payload: plaintext, `info`, AAD with `expires`, message ID | `contentkey.SealKyPostMail`, `KyPostMail.AAD`, `ValidKyPostMessageID`; `clientitip.PlanEdit` picks the cell's newest valid pinned key, sets `expires` 24 h ahead, and sends nothing when no key is valid | P5a |
| §3 `POST /api/calendar/itip/sealed`; delete on the listed answers and at `expires`; never re-seal | the scheduling outbox and `internal/kypost` | P5b |
| §4a `POST /api/kypost/inbox-key` | server route answering from the account's accepted bundle | P5b |
| §4b sealed inbound to `/api/itip/inbound` | the server stores `skeleton` and `sealed`; the client opens it with `clientitip.OpenMail` / `ReceiveMail` (`contentkey.OpenKyPostInbound`), splits it itself, and shows it as mail | client P5a, server P5b |
| §4d `POST /api/calendar/enrolled` | sent when an account's first inbox key is accepted | P5b |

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
