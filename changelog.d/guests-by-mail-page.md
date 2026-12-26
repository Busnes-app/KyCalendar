Added

- Hosted web app: invite people outside your organization by ordinary mail, where the operator has set
  `KYCALENDAR_INVITATIONS=outside`. The page marks who gets ordinary mail, shows each mail word for word before
  anything is saved, and says whether it was handed to the guest's mail provider. The mail goes out from the
  organizer's own address and names no other guest. Changes, cancellations and *Send again* work the same way.
  An answer that the guest's mail program sends waits until the organizer accepts it; the organizer can also set an
  answer by hand. Invitations from outside, and later changes to them, wait until the member accepts or dismisses
  them. If a member's address changed after their calendar was set up, events with guests can't be changed or
  answered, and messages that still wait to be sent stay back until they expire; the page says so. No migration.
