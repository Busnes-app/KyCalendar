Added

- Hosted server: people outside as guests, by ordinary mail (the server's half; the web app follows). With the
  new value `KYCALENDAR_INVITATIONS=outside`, an organizer's browser seals one mail for each guest to KyPost's
  key, and the server hands it over and keeps track of whether it went out. Answers and invitations that arrive
  by mail wait, encrypted, for the member's browser and are deleted after 90 days if it never files them.
  `off` and `plan` work as before. Set `outside` only after every server runs this version, and only with a
  KyPost that serves calendar mail of version 2 (`docs/RUNNING.md`). Migration 68 adds three columns.
- `GET /api/e2ee/v1/accounts/me/inbox` is paged: a full page has `next`, given back as `after`.
