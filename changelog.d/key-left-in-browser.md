Fixed

- Hosted web app: if the browser couldn't delete the calendar key at a sign-out, or after a sign-in that ended while
  the app was closed, Calendar now says so after the sign-out too, and what to do: clear this site's data. The next
  sign-in no longer starts by itself in that case.
- Hosted web app: Calendar now says when the browser couldn't store the newest security record of a shared calendar,
  and stores it as soon as it can.
- Multi-tenant: a deleted organization that is still listed gets no new usage row after its data was purged. No
  migration.
