# Client scheduling (clientitip)

## Purpose
The client's half of scheduling under client-side E2EE (E2EE spec EE8, EE10, EE23; build plan P5):
classify recipients, plan and seal the messages an edit produces, complete or re-send
skeleton-only messages, and check, order and file the envelopes and replies that arrive. Design:
`docs/superpowers/specs/2026-11-29-calendar-client-e2ee-design.md`; formats:
`docs/CONTENT-ENCRYPTION-FORMAT.md`; the KyPost contract is KyPost's `docs/calendar-sealed-send-v2.md`,
KyCalendar's side `docs/KYPOST-SEALED-SCHEDULING.md`. `testdata/calendar-sealed-send-v2.json` is its example
file, byte for byte KyPost's, read by the tests of `internal/calpart`, `contentkey` and `kypost` too;
`TestSealedV2Examples` keeps the file itself sound.

## Ownership
Owns `Env` (what the client verified), `Classify`/`DroppedDomains` (EE23, EE22), `PlanEdit`
(EE8, EE10), `Complete`/`Resend` (EE8, EE23), `Receive`/`ReceiveReply` (EE8,
EE23) and `FoldTarget` (EE8), and hosted events with guests: `PlanGuests`, `Remind`, `Settle`, `Guests`
(`guests.go`, the organizer) and `OpenInvitation`, `PlanAnswer`, `FileReply`, `Discard` (`invitation.go`),
and for what came by ordinary mail `OpenMailAnswer`, `OpenMailInvitation` and `SetAnswer` (`mailed.go`).
Cryptography is `internal/contentkey`'s; the skeleton split, merge and ordering state are
`internal/skeleton`'s; the pure iTIP rules are `internal/itip.Outgoing`'s. No I/O, no store, no HTTP.

## Local Contracts
- Runs in browsers as WebAssembly (EE5): it builds and passes its tests for `GOOS=js GOARCH=wasm`
  (CI's "Client crypto as WebAssembly" step). Keep OS-specific, cgo and server imports out.
- Server packages never import it (`TestServerForbiddenImports`): it opens envelopes and comments.
- Recipients come only from the merged object (never an address only the skeleton carries), and
  a flagged address gets nothing unless the user approved it.
- Classification never trusts the server: an org-domain address, a signed roster member or a
  bundle naming this org (platform domain, or no `domains` record yet) is internal and never
  becomes KyPost mail; an internal recipient with no pinned key is skeleton-only; a key-change
  block or forked bundle chain gets nothing.
- KyPost mail is sealed only to `contentkey.KyPostPins` from the release (`Env.KyPost`, nil for
  `ReleaseKyPostPins()`), never to a key a server returned. No valid pinned key: nothing is sent.
- Message IDs (also the outbox dedupe keys) are 128 random bits, never derived from content.
  KyPost mail binds an `expires` at most 24 hours ahead.
- Mail KyPost sealed at its edge opens only for this account's cell, org, account and inbox key
  version. The client cuts the skeleton again with `calpart`; one that differs from the stored one was changed
  on the way and is refused. It is never signed: at best `Proof` says that the sender's own domain signed the
  mail (contract section 8; both tables `arrived_answers` and `cancellations` run through `mailed.go`).
- Only the sending verified device completes a skeleton-only message, from its own `Pending`
  record, while the copy's merged object and pair are unchanged and the message is still the
  latest awaiting one. Everything else goes through `Resend`, which needs the user's `Approval`
  of exactly the current object. An unverified web session (`Env.Device` nil) signs nothing,
  keeps no `Pending`, and completes or re-sends nothing. The hosted `web-keyring` signer is shared
  by every browser of the account, so it keeps no `Pending` and never completes; it re-sends after
  approval, and recipients refuse a completion it signed (spec §2.4, Q9).
- `Receive` trusts an envelope only with a valid signature by the ORGANIZER's device; anything
  else is shown as untrusted (`Source` "mail") and never changes what a signed message set. A
  completion applies only to the signed skeleton-only message the copy holds at its pair, method
  and skeleton hash.
- `FoldTarget` folds only into a calendar whose verified chain's record #1 is this account's own
  `create` as owner, and that is its pinned default, has it as sole holder, or is the pin store's
  `event-calendar` for (ORGANIZER, UID). Nothing stored in the calendar (a co-holder's stub)
  counts.
- A reply's COMMENT is sealed to the organizer's inbox key; `ReceiveReply` returns it for the
  organizer's own account-sealed store, never for a calendar part or base.
- Hosted events with guests (`Env.Colleagues`: an address without keys is a colleague who hasn't set them
  up, and gets the times only):
  - A plan says for every guest, before and after the change, what they are told or that the organizer left
    them out, as `scheduling.GuestWrite.Check` asks (`guests_server_test.go` runs its plans through it). One
    guest with a changed key stops the whole save (`Refused`), and nothing is sealed. `Env.Meet` hears of
    exactly those something goes to, before that, and may refuse or remember them. A `NotTold` entry that
    names no guest is refused: whoever was meant would be told.
  - A guest gets only `guestProps`, a CANCEL no text and nobody else's address. The same filter is applied to
    what arrives, time zones and parameters included. At most `MaxGuestText` (40 KB) and `itip.MaxGuests`.
  - A series is one event: every message of the organizer carries its rule, its deleted dates and every date changed
    on its own (`RRULE`, `EXDATE`, `RECURRENCE-ID`) under one version number (`TestWholeSeries`). Refused
    (`ErrRepeats`, `ErrEnvelope`): what `calendar.ShareableSeries` doesn't take and a date with other guests than
    the rest (`itip.OneList`), on both sides.
  - An answer is for the series or for one date, never both: a REPLY has exactly one component. The state keeps one
    per date (`State.Instance(rid)`; the versions sent stay on the series), and one for an unchanged date stays
    there: the other guests aren't told. One that arrives counts if it names a
    version since which that date is what it is (`State.Since`), else it is `Earlier` (`AnsweredOn`). By mail it is the
    same for an answer that names its version (`OpenMailAnswer`, `TestAMailedAnswerToAChangedDate`). A date changed on its own compares with its own last move only,
    also after the series got another end or place, and an answer already filed for it stays
    (`TestSeriesChangesAroundADate`); `askAgain` gives such a date the series' old `Moved` when the series moves and
    it has none yet (`TestSeriesChangesAfterItsDates`). Any other date goes with the series. No answer from
    before the guest was invited, or invited again, counts for anything (`Invited`, `TestDatesOfAGuestInvitedAgain`,
    `TestDatesOfAMailedGuestInvitedAgain`); where `Invited` is 0, none from before the last change of the series does.
    So the first version of an event with guests is 1, never 0. An answer to
    the series leaves an answer to a date as it is. An
    answer for a date the event doesn't have (cancelled, never there) is dropped. A guest's own copy holds
    their answer to one date as an override, and `SeriesCopy` carries it over an update (`TestSingleDates`,
    `TestSingleDatesMeet`, `TestSingleDatesByMail`).
  - A guest's answer to the series is also for every date they never answered on its own (`ownDates`): both copies
    say the same then. The copy knows a date answered on its own by the message sent for it (`Sent`) or an answer
    that differs from the series' one. Where that would be wrong it has a note (`skeleton.DateAnswer`): `WithSeries`
    when the series asks again and a changed date keeps an answer that only came from the series, `Alone` for an
    answer to the date that the organizer wasn't told. The next answer to the series or to the date takes
    `WithSeries` away. A copy without notes goes by the two signs above, until the next answer
    (`TestDatesGoWithTheSeries`, `TestDatesAnsweredAloneStay`, `TestADateAnsweredLikeTheSeriesStays`).
  - An older message that arrives late changes nothing, for one date or the series; the next one, or a
    reminder, makes good one that never arrived, with the dates cancelled since (`TestSingleDatesOutOfOrder`).
    The mail to a guest outside puts what was changed last first (`newestFirst`): its text names ten dates
    at most, and at least one of each kind (`TestMailNamesTheDateItIsAbout`).
  - A changed time or place asks everybody again; an answer to an earlier version is kept beside the one that
    counts, and so is one from before a removal or to an event that was called off (`TestAnswerFromBefore`).
    Somebody invited again after a removal starts over (`TestAnswerFromBeforeARemoval`).
    Nothing unsigned counts or changes a signed copy, also after its end.
  - A message is refused that names no organizer, is about another event than the copy, or is larger than what
    this client sends (`guests_edge_test.go`).
    A signed CANCEL or times-only change keeps the copy's text, so `Copy.Source` decides whose it stays:
    not one and the same signer's means "mail" (`TestSignedChangeOverUnconfirmedText`). Of a `Foreign` copy (text
    of a visitor, the server or somebody whose access ended) no text goes on: the message's own is filed (`cmd/calendarwasm` `TestAnswerSealsNoForeignText`).
  - What was called off or removed doesn't come back by itself: `InvitationAgain` is the person's decision.
  - People outside (`outside.go`) get ordinary mail through KyPost, sealed to a pinned sending key (`ErrNoMail`
    without one). `Env.Outside` says who they are; whoever is remembered or served as a colleague never is. A plan
    seals nothing, for anybody, before the organizer has seen each mail word for word (`GuestPlan.Mail`, then
    `Env.Approved`, which also binds the attached event: `eventHash`, `TestApprovalCoversTheWholeMail`). `forOutside` names nobody but the guest, and `calpart.CheckOutgoing`, KyPost's own check,
    runs on it before it is shown. An organizer outside is answered by mail only if the invitation came by mail
    and in no other way (`byMail`); what was encrypted until now never goes out as mail by itself
    (`outside_test.go`). KyPost refuses an answer to an invitation nobody proved, so none is planned
    (`mailUnrecorded`, `ErrNoRecord`).
  - What came by mail (`mailed.go`): `Proof` counts only under KyPost's signature (`Env.proven`: the build's arrival
    key, this account's own address, the sealed bytes), and so does the arrival it names. With `sender` proven, two
    things are filed without a question. An answer about the event or date as it is, start included if it names one
    (`TestProvenAnswerFilesItself`), as `AnswerMail`. And a cancellation (`Invitation.Proven`), which only marks
    (`TestProvenCancellationMarks`). Both keep the key's version. New and changed invitations always wait for the person.
  - Only an answer from a guest last told by mail (`ToldOutside`) who gave no signed answer counts or is offered
    (`TestMailedAnswerForAColleague`), and only a change or cancellation from who invited by mail, addressed to this
    account and newer than what the copy holds. The rest is history. An answer the organizer accepts is their word
    (`AnswerOrganizer`), for the series or the one date it names, and about the version it answered: a date moved
    since stays unanswered (`TestSingleDatesByMail`). An event from a signed invitation is never touched.
  - Marks (`marks.go`): the message keeps what it marked (`Message.Marked`), and `AnswerEdit.Undo` puts exactly that
    back and keeps the message, so the same or an older cancellation marks nothing again. A signed message for the
    event replaces them (`TestSignedMessageReplacesMarks`).
- Every safety rule has a test that fails with the rule reverted (the PR records the run).

## Verification
`go test ./internal/clientitip` and
`GOOS=js GOARCH=wasm go test -exec="$(go env GOROOT)/lib/wasm/go_js_wasm_exec" ./internal/clientitip`,
plus the repository's `make ci`.

## Child DOX Index
None.
