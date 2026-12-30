Fixed

- Self-hosted without KyIdentity's installer: accept KyIdentity's current directory message format on
  `/api/sso/kysignon/sync`. The first format is no longer accepted and gets 410; update KyIdentity before
  KyCalendar if yours still sends it. No migration.
