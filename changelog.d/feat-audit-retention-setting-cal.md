Added

- `KY_AUDIT_RETENTION_DAYS` sets how many days audit records are kept (1 to 36500). The default stays 365. Old
  records are now deleted in small portions, and hourly when only one day is kept. `fence-restored-database`
  shows the time of the last write instead of the newest audit entry. No migration.
