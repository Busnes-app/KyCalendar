Added

- Hosted web app: guests of a repeating event. With `KYCALENDAR_INVITATIONS=plan`, a repeating event can have
  guests like any other. They see how it repeats and answer once, for all dates, and a change or a
  cancellation goes out for all dates together. Single dates of such an event can't be changed yet, and an
  event whose single dates were changed before, or that repeats more than once a day, can't get guests.
  Each date can last up to 7 days, and at most 500 dates can be left out. A new weekly event always takes
  place on the weekday it starts on. If a calendar has too many invitations to show, your own events come
  first and the page says that something is missing. No migration.
