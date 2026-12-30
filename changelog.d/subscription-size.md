Changed

- Multi-tenant: a subscribed calendar can take at most 48 MiB of storage. A larger one is refused with "the
  calendar is too large" instead of a message about full storage, and events fetched earlier stay readable.
  Self-hosted servers have no such limit. No migration.
