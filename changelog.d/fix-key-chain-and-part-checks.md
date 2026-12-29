Fixed

- A personal calendar whose key was changed before it was first shared opens again after it is shared. Clients
  of an earlier version still refuse such a calendar. No migration.
- Hosted web app and sync clients: a client's write of an entry can no longer add or change the parts only the
  server makes (a subscription's entries, a meeting's link, a booking); it may keep them as they are or leave
  them out. Another write is answered 400 `invalid_parts` and nothing is saved. No migration.
- A calendar's or group's key is changed before the next write when somebody was removed since that key was
  made, also if no key record names them or they were let in again; a group's key also when a member was
  added again with new keys. No migration.
