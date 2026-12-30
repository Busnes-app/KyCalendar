Fixed

- Hosted calendars: the event and task windows and the export's *Overview* page say when an entry was booked by
  a visitor and by whom, when the server added its video link, and when it was saved with a key that people
  whose access had ended may still have. Such text is shown without characters that change its reading direction. A booking that holds more
  than a booking page makes, such as a repetition, an alarm or an attachment, stays closed.
- When a calendar's encryption key changes while its entries are read or exported, the browser reads the keys once
  more before it shows or lists an entry as one that can't be opened.
- A calendar somebody shares with you is view only, and says why, once its owner's account key was replaced and
  the calendar's key wasn't yet.
- Hosted calendars: a booking, and any other event with text that isn't from the calendar's people, can be removed
  with *Remove from calendar*. Nobody is mailed; the visitor's manage page then says that the booking is cancelled.
  The window names the visitor's confirmed address first, then the name they gave.
- A task window says when its list is view only because the list's encryption key is due for replacement.
- Locking the session or signing out clears the opened entries from the page's memory. No migration.
