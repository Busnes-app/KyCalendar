# internal/scheduling

## Purpose
Server-side calendar write orchestration, iTIP scheduling delivery (internal and KyPost external), free/busy calculation, KyPost out-of-office sync, and KyMessages meeting presence. Extracted from the removed `internal/davbackend` with zero `go-webdav` dependencies.

## Ownership
Owns `Write`, `WriteMeeting`, `Delete`, `Prepare`, `EnsureDefault`, `PersonalBusy`, `GuestWrite`, `FreeBusyPeriod`, `FreeBusyType`, `Scheduler`, `ApplyOutOfOffice`, `OutOfOfficeUID`, `MeetingBlocks`, `Address`, `InviteLimit`, and `ErrTooLarge`/`ErrInvalidResource`/`ErrFreeBusyTooBig`.

## Local Contracts
- Zero `github.com/emersion/go-webdav` imports; free/busy periods use native `FreeBusyPeriod` / `FreeBusyType` types.
- `Write` / `WriteMeeting` / `Delete` enforce `calendar.MaxObjectSize`, `calendar.ValidateObject`, calendar component sets, `If-Match` preconditions, completion logging (`tasks.Change`), and resource settlement inside store transactions.
- `Scheduler` plans iTIP inside `PutObjectPlanned` / `DeleteObjectPlanned`, delivers internal copies under sender quota and cancellation reservations, refuses overwriting `KCP2` sealed objects (`TestSchedulerDeliveryRefusesOverwritingSealedObject`), and forwards external messages through KyPost.
- **Hosted mode (`Scheduler.Hosted`, E2EE P5):** an outbox row with a `kind` is client-sealed. `deliverSealed` files an envelope or reply in the recipient's scheduling inbox, or hands KyPost mail to `SendSealed` until its `expires_at` (only 410 and refusals about the payload itself delete it, `kypost.SealedFinal`; every other answer is retried). The server writes only skeleton-only, unsigned answers (`RespondSkeleton` for the RSVP card, out-of-office auto-tentative) and skeleton-only out-of-office events (`outOfOfficeSkeleton`): no title, no comment. `PersonalBusy` adds the inbox's latest whole-series REQUEST per UID and ORGANIZER unless a stored copy from that organizer is at least as new or a CANCEL followed it; a message from another organizer than a stored copy's counts for nothing (EE8), and mail counts only for the organizer that is its DKIM-aligned sender (`mailFromOrganizer`) and only for a meeting the account already holds from that organizer: a new mailed invitation marks no busy time (`TestE2EEFreeBusyCountsMailOnlyForAHeldMeeting`). A full recipient inbox is retried, not dropped. A message goes only to the account it was checked for (`recipientAccount`): an address that belongs to another account by then, or to one no longer active, is final (`unknown_recipient`, `TestGuestsMessageNeverReachesTheNextOwnerOfAnAddress`).
- `PersonalBusy` caps lookups at `MaxFreeBusyPeople` (50) and `MaxFreeBusyRange` (62 days), returning times only (`ErrFreeBusyTooBig` past bounds). Its inbox read is bounded too. It first finds the copies the account holds for the inbox's UIDs, whatever their time (`InboxUIDs`, `HeldSkeletons`), so organizer binding doesn't depend on the queried range. It then reads only REQUEST and CANCEL skeletons of at most `maxFreeBusySkeleton` (64 KiB): colleagues' items, and mail only for held UIDs (`InboxSkeletons`). It decodes each once, inside the `maxFreeBusyTime` budget (`TestE2EEFreeBusyBindsCopiesOutsideTheRange`, `TestInboxSkeletonsReadsOnlyWhatFreeBusyNeeds`, `TestParseInboxStopsAtTheTimeBudget`).
- On a hosted server `PersonalBusy` counts someone else's meeting by the account's own answer (`countAnswer`): accepted is busy, declined free, anything else tentative. Only the stored copy holds an answer: a message still in the inbox is tentative, whatever PARTSTAT its sender gave it, and `TRANSP:TRANSPARENT` frees the time only once there is an answer (`TestAnUnansweredInvitationIsTentative`). A meeting whose mark the account holds (`itip.Mark`) blocks nothing, whatever newer invitation waits in the inbox. Single-tenant servers count a meeting as its STATUS says.
- `GuestWrite.Check` (`guests.go`, hosted) is who must be told of a change to an event with guests: the organizer accounts for everyone on the old and the new list exactly once (REQUEST, CANCEL or not told), unless they say that nothing changed for the guests (`Unchanged`: an answer filed, a message sent again) and nothing the server reads speaks against it; a guest sends at most one REPLY, their own, that says what their copy says, or says that they don't. At most `MaxGuests` (25), one event, no RRULE, RDATE or RECURRENCE-ID.

Hosted scheduling looks up existing event calendars. Only browser enrollment or an authorized sealed create supplies one.

## Verification
- `go test -race ./internal/scheduling/`

## Child DOX Index
None.
