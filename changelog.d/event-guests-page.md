Added

- Hosted web app: guests of an event. With `KYCALENDAR_INVITATIONS=plan`, a member can add up to 25
  colleagues to an event that doesn't repeat. Before anything is saved, the page asks who is told.
  *Invitations* above the calendar lists what waits for an answer, later changes from known people are
  filed by themselves, and each guest's line shows the answer and whether the last message arrived, with
  *Send again* and *Send details* for that guest. A cancelled event stays crossed out until everybody was told. Events
  with guests that already exist can be changed, answered and called off whether or not the setting is on.
  `GET /api/settings` says `invitations: true` to a signed-in member while the setting is `plan`. The
  self-hosted web app stays as it is. No migration.
