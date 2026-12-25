Added

- Hosted web app: invite people outside your organization by ordinary mail, where the operator has set
  `KYCALENDAR_INVITATIONS=outside`. The page marks who gets ordinary mail, shows each mail word for word before
  anything is saved, and says whether it was handed to the guest's mail provider. The mail goes out from the
  organizer's own address and names no other guest. Changes, cancellations and *Send again* work the same way.
  An answer that the guest's mail program sends is filed in the event when their own mail domain signed it, and
  otherwise waits for the organizer, who can also set an answer by hand. Invitations from outside wait until the
  member adds, answers or dismisses them. If a member's address changed after their calendar was set up, events
  with guests can't be changed or answered, and what still waits to be sent isn't; the page says so. No migration.
