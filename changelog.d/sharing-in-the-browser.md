Added

- Hosted web app: share a calendar of your own with a member of your organization, to view or to edit. Multi-tenant
  servers offer it once `KYCALENDAR_SHARING` is `true`; it stays `false` by default. Read
  [Sharing calendars](docs/RUNNING.md#sharing-calendars-on-a-multi-tenant-server) before you switch it on: every
  server must run this version first. A browser remembers the newest change of a calendar's access it saw and keeps
  the calendar closed if a server comes back with an older state, also after a restore from a backup. No migration.
