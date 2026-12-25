Added

- Multi-tenant: a server no longer serves a database that was restored to an earlier time. It keeps a number
  in the database and in the object storage that only goes up; if the database's is lower, or the object storage's is missing, the server refuses to start, or stops. The new command
  `kycalendar fence-restored-database` makes such a database safe: it ends all sign-ins, device pairings,
  app passwords and queued invitations, renews the storage reports, and lets the organizations wait for
  KyIdentity. Run it after every restore of a multi-tenant database (`docs/RESTORE.md`). A start now also needs the object
  storage: while that doesn't answer (no connection, 429 or 5xx), the server waits, says so in its log, and `/readyz` answers 503 with
  `"waiting_for":"object_storage"`. If it refuses (403, 404), the start ends with the reason. The storage key has to be allowed to list and write, and should be allowed to delete, below `<prefix>/cells/<cell>/platform/restore/`.
  No migration and no configuration change. Self-hosted servers: no change.
