Fixed

- Hosted calendars: the browser opens entries written before a calendar's encryption key was changed, bookings
  and events with a meeting link, and the calendar export contains them. Before, they were shown as closed.
  Bookings and events with a meeting link are view only, and so is an entry that turns up under the old key after
  the browser knew the new one, until the page is loaded again. No migration.
