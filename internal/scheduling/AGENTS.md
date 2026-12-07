# internal/scheduling

## Purpose
Server-side calendar write orchestration, iTIP scheduling delivery (internal and KyPost external), free/busy calculation, KyPost out-of-office sync, and KyMessages meeting presence. Extracted from the removed `internal/davbackend` with zero `go-webdav` dependencies.

## Ownership
Owns `Write`, `WriteMeeting`, `Delete`, `Prepare`, `EnsureDefault`, `PersonalBusy`, `FreeBusyPeriod`, `FreeBusyType`, `Scheduler`, `ApplyOutOfOffice`, `OutOfOfficeUID`, `MeetingBlocks`, `Address`, `InviteLimit`, and `ErrTooLarge`/`ErrInvalidResource`/`ErrFreeBusyTooBig`.

## Local Contracts
- Zero `github.com/emersion/go-webdav` imports; free/busy periods use native `FreeBusyPeriod` / `FreeBusyType` types.
- `Write` / `WriteMeeting` / `Delete` enforce `calendar.MaxObjectSize`, `calendar.ValidateObject`, calendar component sets, `If-Match` preconditions, completion logging (`tasks.Change`), and resource settlement inside store transactions.
- `Scheduler` plans iTIP inside `PutObjectPlanned` / `DeleteObjectPlanned`, delivers internal copies under sender quota and cancellation reservations, refuses overwriting `KCP2` sealed objects (`TestSchedulerDeliveryRefusesOverwritingSealedObject`), and forwards external messages through KyPost.
- `PersonalBusy` caps lookups at `MaxFreeBusyPeople` (50) and `MaxFreeBusyRange` (62 days), returning times only (`ErrFreeBusyTooBig` past bounds).

## Verification
- `go test -race ./internal/scheduling/`

## Child DOX Index
None.
