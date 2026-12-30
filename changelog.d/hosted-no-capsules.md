Changed

- Multi-tenant servers make no capsules any more and don't pair with a KyRecovery: the hosting operator backs up
  the database and the object storage. `deposit`, `export-capsule` and `backup-drill` end with that message, the
  scheduled backup doesn't run, and a pairing or schedule that is already stored does nothing. Capsule copies a multi-tenant
  server wrote below `<prefix>/cells/<cell>/platform/backups/` are no longer pruned; delete them by hand when
  you don't need them. `KYCALENDAR_BACKUP_DEPOSIT_INTERVAL` is still accepted and has no effect there.
  No migration and no configuration change. Self-hosted servers: no change.
