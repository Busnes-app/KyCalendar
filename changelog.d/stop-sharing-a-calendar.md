Added

- Hosted web app: whom a calendar is shared with, a change of their access and *Stop sharing*. Stopping ends
  the person's access at once and gives the calendar a new key for the others; its name stays as
  the owner confirms it. A stop that was interrupted is finished when the calendars next load; the calendar may then
  need its name again. Sharing with somebody new, or giving somebody more access, stays switched off.
  Every replica must run this version before calendars are shared: an earlier one refuses such a key change,
  stores nothing of it, and the calendar stays view only until the change is made. No migration.
