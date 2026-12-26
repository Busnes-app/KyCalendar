# internal/kypost

## Purpose
The one definition of what KyCalendar and KyPost send each other about invitations, and
KyCalendar's client for it. KyPost implements the other half; its contract doc lives in
kypost-server's `docs/` once written.

## Local Contracts
- **Signing.** Every request is signed with `ky-primitives/syncauth` (scheme v1) under one shared
  secret of at least 32 bytes: `KYCALENDAR_KYPOST_SECRET_FILE`, or KyIdentity's 32-byte pair
  secret (`internal/api/kypost_link.go`). The event type names route and direction:
  - `kycalendar.itip.send`: KyCalendar to KyPost, `POST /api/calendar/itip/send`;
  - `kypost.itip.inbound`, `kypost.itip.respond`, `kypost.ooo.set`: KyPost to KyCalendar.
  - Multi-tenant only (`sealed.go`; KyPost's `docs/calendar-sealed-send-v2.md`): `kycalendar.itip.sealed`
    (`SendSealed`, `POST /api/calendar/itip/sealed`, event ID `kycal-sealed-<message ID>`),
    `kycalendar.recipients` (`AskRecipients`), `kycalendar.itip.states` (`AskStates`),
    `kycalendar.account.enrolled` (`SendEnrolled`, `POST /api/calendar/enrolled`, at every new inbox key) and
    `kypost.calendar.inbox_key` (KyPost to KyCalendar, `POST /api/kypost/inbox-key`). Mail that arrives is a
    `SealedInbound`: its strict JSON takes the contract's fields and values and nothing else. `InboundRequest`
    is the plain one of single-tenant servers.

  A request is never accepted under another type, so one cannot be reflected back at its sender.
- **The event ID** is stable across retries of one message (the outbox dedupe key). A verified
  replay is acknowledged (`replayed`) and not acted on again, so a retry after a lost response is
  idempotent. An event verified but not acted on (429, or a 500 from applying it) is forgotten by
  the guard (`internal/api` `kypostReplay`), so KyPost's retry under the same ID is applied and
  recorded afresh for a full window.
- **Every body** names the user as `{sub, issuer}`: their KyIdentity subject and issuer URL. In
  multi-tenant mode it adds `org_id` (`store.PeerOrg`), and inbound requires the account's own
  (tenancy spec D10).
  Local accounts have none, so their external invitations fail `no_kypost_account`.
- **`Send` outcomes:**
  - 2xx: delivered.
  - 429, 5xx or a network error: `ErrRetry`.
  - Anything else: `Refused{Code}`. Only a 1-64 character `[a-z0-9_]` code from the peer is
    kept, else `status_<n>`.
  - At most 64 KiB of the reply is read.
- **`SendSealed` outcomes** follow the contract's closed tables, status and code together: `sealedFinal` is
  `Refused`, `sealedAgain` is `Later` (an `ErrRetry` that names the reason), and an answer in neither is
  `Later{unknown_answer}`, never final. `TestSendSealedSharedExamples` goes through every row of the shared examples.
- **`Verify`** reads at most 2 MiB, checks the event type, then the signature and replay window.
- **`Link`** (`link.go`) is the live connection: a `Peer` (URL, secret, source `environment` or
  `kyidentity`) swapped atomically, nil while unlinked. `Send` with no peer is `ErrNotConnected`
  (the scheduler's `no_transport`; for sealed mail a retry, `kypost_not_connected`, until the
  payload expires). On a `kyidentity` peer a `bad_signature`/`status_401` refusal calls `Rotated`
  (a lookup soon) and is `ErrRetry`, a `Later` keeping its reason and never a `Refused`, which
  would end the message; on an environment peer it stays `Refused`.
- **What KyPost must enforce** (its half of the contract):
  - **Sender:** mail only for a user who turned calendar sending on, only from their own address
    or a verified send-as alias.
  - **Recipients:** only the ATTENDEEs, or for a REPLY the ORGANIZER, of the object sent.
  - **Message:** build it from a fixed template, charged to the user's send quota.
  - **REPLY provenance:** send a REPLY only when the user's mailbox holds an invitation with that
    UID from that organizer. KyCalendar cannot prove the invitation was real; without the check, a
    user could aim replies at any address.
  - **Inbound:** forward only mail whose DKIM signature is aligned with its From domain and
    covers From.

## Verification
- `go test -race ./internal/kypost/ ./internal/api/ -run 'TestSend|TestVerify|TestLinkSend|TestKyPost|TestSchedulingModes|TestE2EEKyPost|TestE2EEEnrollment'`
