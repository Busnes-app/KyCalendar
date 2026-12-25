Fixed

- Hosted calendars: the browser opens entries written before a calendar's encryption key was changed, bookings
  and events with a meeting link, and the calendar export contains them. Before, they were shown as closed.
  Bookings and events with a meeting link are view only, and so is an entry that turns up under the old key after
  the browser knew the new one, until the page is loaded again. No migration.
- The server takes new or changed entries, and a calendar's name, only under the calendar's newest encryption key. A
  page that still has an earlier one is told so and reads the calendar again.
- A calendar whose encryption key must be replaced says so in the list and can't be renamed until then.
