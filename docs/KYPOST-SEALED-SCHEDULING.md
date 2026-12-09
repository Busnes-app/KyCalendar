# KyPost sealed scheduling: the contract between KyCalendar and KyPost

Status: KyCalendar's client half is built (E2EE build plan P5a); its server handoff is P5b;
KyPost's half is not built. This file is the interface a KyPost worker implements. Design: the E2EE spec
(`docs/superpowers/specs/2026-11-29-calendar-client-e2ee-design.md`, EE8, EE10, EE15, EE23).
Formats: `docs/CONTENT-ENCRYPTION-FORMAT.md`.

KyCalendar's server never reads an external invitation. The organizer's client builds the plain
iMIP message, seals it to KyPost's sending key for the cell, and queues the ciphertext. KyCalendar
hands it to KyPost, which opens it only to send it.

## 1. Sending keys and the pin file

- KyPost holds one **sending key** (X-Wing, ky-primitives `xwing`) per cell and version, and an
  offline **release-signing key** (ky-primitives `hybridsig`, ML-DSA-65 + Ed25519).
- Each sending key is published as a `kypost-key` record: `bind(cell, key version, public key,
  not-before, not-after)` (Unix seconds), signed only by a release-signing key (signer reference
  `(kypost-release, release key ID, empty)`). A sending key never signs another.
- A release carries the **current and the next** key with overlapping validity, so a client one
  release behind still sends. Clients refuse a key outside `not-before ≤ now < not-after`, and
  drop both records when one version appears twice.
- Clients take keys only from their build: `internal/contentkey/kypost-pins.json`, embedded at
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

  The repository's file pins nothing. The real release-signing key is an owner ceremony before
  P8; a release replaces this file and rebuilds, with no code change. Unknown fields, another
  format, an empty cell or a release key that doesn't parse make the whole file pin nothing.
- **Until Krotri Verify ships**, the web client carries this file in its served bundle, so the
  web pin is only as trustworthy as the server that serves the bundle. Native builds pin it in
  the build. A Verify-pinned bundle later carries the same file unchanged.

## 2. The sealed payload

- Plaintext: the iMIP iCalendar object exactly as the recipient should receive it (`METHOD`
  `REQUEST`, `CANCEL` or `REPLY`), UTF-8, at most KyCalendar's object size limit.
- Sealing: HPKE through ky-primitives `xwing` (X-Wing, HKDF-SHA256, AES-256-GCM, xwing's own
  envelope with its version byte), info `kycalendar/e2ee/v2/kypost-mail`, AAD

  ```
  bind(cell, org_id, sender account ID, sender address, recipient address, method,
       message ID, sending key version)
  ```

  with `bind` the length-prefixed encoding of the format document, addresses as lower-case
  addr-specs (no `mailto:`), and the key version in decimal ASCII.
- The message ID is 128 random bits, base64url without padding (22 characters), chosen by the
  client and never derived from content. It is also the outbox dedupe key.
- Before sending, the client shows the sender "Details go to example.com by ordinary email."

## 3. The handoff (KyCalendar → KyPost)

KyCalendar calls KyPost the way it calls `POST /api/calendar/itip/send` today: the same signed
peer request (`internal/kypost`, event name and HMAC, replay window), with an idempotency ID equal
to the message ID.

`POST /api/calendar/itip/send-sealed`

```json
{
  "user": { "...": "the sender, as for itip/send (KyPost account and org)" },
  "cell": "eu-central-1",
  "org_id": "org_…",
  "sender_account": "usr_…",
  "from": "alice@acme.example",
  "recipient": "pat@partner.example",
  "method": "REQUEST",
  "message_id": "hpJ0fFdK0d2TWROZGTq_DA",
  "key_version": 2,
  "sealed": "<base64 ciphertext>"
}
```

KyPost must:

1. Verify the peer signature and the replay window as for `itip/send`.
2. Rebuild the AAD from the request's own fields and open `sealed` with the sending key of
   `key_version` for `cell`. Any failure is a permanent refusal (`bad_seal`); KyPost never
   retries an open with another key or AAD.
3. Check the opened iMIP: one `METHOD` equal to `method`; for `REQUEST`/`CANCEL` the `ORGANIZER`
   is `from`, for `REPLY` the single `ATTENDEE` is `from` and the `ORGANIZER` is `recipient`.
   Otherwise refuse (`bad_body`).
4. Send it from `from`'s mailbox to `recipient` only, once per `message_id` (a repeat with the
   same ID is a successful no-op).
5. Keep no plaintext or ciphertext after sending, and none in logs.

Answers: `200` sent (or a repeat), `409 {"code": …}` permanent refusal (`bad_seal`, `bad_body`,
`no_mailbox`, `not_connected`), anything else retried by KyCalendar with backoff.

## 4. Retention: delete at delivery, 24 hours at most

- KyCalendar deletes a payload when delivery succeeds or fails permanently, keeping only the
  dedupe key and the outcome.
- A pending payload is deleted 24 hours after it was queued **whether or not delivery is
  paused** (a suspended org, KyPost unreachable). The sender's client then shows the message as
  not sent.
- KyPost keeps nothing after its answer.

## 5. Inbound iTIP (KyPost → KyCalendar)

- KyPost seals inbound iTIP at its edge to the recipient's inbox key, as an `envelope` with
  provenance `mail`, empty sender fields and no signature, under EE8's AAD, and posts it to
  `POST /api/itip/inbound`. KyCalendar never accepts plaintext iTIP in hosted mode.
- For an account that has not enrolled (no inbox key), KyPost **defers** the message with
  bounded retention and retry, and reports a visible failure to the sender when retention ends.
  The owner is reconsidering this rule (9 Dec 2026); the cross-repo test for it is on hold.

## 6. What KyCalendar's client does with KyPost material

- `contentkey.ParseKyPostPins` reads only a release's pin file; `contentkey.SealKyPostMail`
  seals; `clientitip.PlanEdit` picks the newest valid pinned key for the cell and sends nothing
  when none is valid. No server response reaches the pin set.
