Fixed

- Hosted web app: after a repeating event changed, a guest's new answer to the whole event is again for every date
  they never answered on its own, in their own calendar as in the organizer's. A date they did answer on its own
  keeps that answer. An answer by mail to a date that was changed on its own now also counts when the rest of the
  event changed in the meantime. No migration. Pages that were open before the update need a reload.
