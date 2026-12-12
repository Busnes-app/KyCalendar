package migrations

// Legacy kinds must still be representable when upgrading an existing single-tenant database.
const keyringSlotKinds = "('apppass', 'mcp', 'session', 'passkey', 'recovery', 'transition', 'passphrase', 'password', 'device', 'keyring')"

const keyringSlotPostgres = `ALTER TABLE key_slots DROP CONSTRAINT key_slots_kind_check;
ALTER TABLE key_slots ADD CONSTRAINT key_slots_kind_check CHECK (kind IN ` + keyringSlotKinds + `);`

// SQLite cannot replace a CHECK constraint in place. The existing primary key and
// user deletion cascade are the only index and foreign key owned by this table.
const slotColumns = "user_id, slot_id, kind, wrapped, params, created_at, last_used_at, public_key, account_wrap, account_key_version, account_wrap_record"

const keyringSlotSQLite = `CREATE TABLE key_slots_v55 (
 user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 slot_id TEXT NOT NULL,
 kind TEXT NOT NULL CHECK (kind IN ` + keyringSlotKinds + `),
 wrapped BLOB NOT NULL,
 params TEXT NOT NULL DEFAULT '',
 created_at DATETIME NOT NULL,
 last_used_at DATETIME,
 public_key BLOB,
 account_wrap BLOB,
 account_key_version BIGINT NOT NULL DEFAULT 1,
 account_wrap_record BLOB,
 PRIMARY KEY (user_id, slot_id)
);
INSERT INTO key_slots_v55 (` + slotColumns + `) SELECT ` + slotColumns + ` FROM key_slots;
DROP TABLE key_slots;
ALTER TABLE key_slots_v55 RENAME TO key_slots;`
