package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// maxKeyRecord bounds one signed record, wrap, slot or previous key with what is sealed beside it.
// The largest is a new key version's record, which names every holder in about 200 bytes. A request
// (maxE2EEBody) has room for some 320 holders' wraps, so for a record of 64 KiB.
const maxKeyRecord = 128 << 10

// keyLimits bound what one account keeps in key material on a hosted server, where it counts for no
// storage quota. A chain past the API's maxChainLoad (4096) could not be read at all.
type keyLimits struct {
	Records, HardRecords int64 // in one chain
	Bytes, HardBytes     int64 // in an account's own chains, slots and previous keys, and its calendars' chains and wraps
	Slots, PreviousKeys  int64 // of one account; neither is ever removed
}

// Sharing a calendar with one person once takes about 28 KB in 3 records. The hard limits leave room
// to take access away, change a key or start again after the others are reached (growsKeys).
var hostedKeyLimits = keyLimits{Records: 3000, HardRecords: 4000, Bytes: 64 << 20, HardBytes: 96 << 20, Slots: 64, PreviousKeys: 256}

// growsKeys reports whether a record gives somebody or something access. Every other one takes access
// away, replaces a key or keeps the chains in step with that.
func growsKeys(rec contentkey.Record) bool {
	switch rec.Type {
	case contentkey.TypeOrgRoot, contentkey.TypeDevice, contentkey.TypeSlot, contentkey.TypeRoster, contentkey.TypeGrant:
		action := string(rec.Field("action"))
		return action == "add" || action == "grant" || action == "add-admin"
	case contentkey.TypeChain:
		return string(rec.Field("reason")) == "share"
	}
	return false
}

func keySize(parts ...[]byte) error {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	if n > maxKeyRecord {
		return ErrObjectTooLarge
	}
	return nil
}

// chainRoom refuses rec as its chain's seq-th record. Chains have no gaps, so seq is the length.
func (e *e2eeStore) chainRoom(rec contentkey.Record, seq uint64) error {
	if !e.store.requireSealed.Load() {
		return nil
	}
	limit := e.store.keyLimits.HardRecords
	if growsKeys(rec) {
		limit = e.store.keyLimits.Records
	}
	if seq > uint64(limit) {
		return countQuota(QuotaUserCap, "key records", int(limit), int(seq)-1, 1)
	}
	return nil
}

// keyRoom is checked after a write to scopeID's chain of kind, in its transaction: what the account it
// belongs to now keeps. A group's or an organization's chain belongs to no account.
func (e *e2eeStore) keyRoom(ctx context.Context, tx *sql.Tx, kind, scopeID string, grows bool) error {
	if !e.store.requireSealed.Load() {
		return nil
	}
	user := scopeID
	switch kind {
	case "calendar", "grant":
		err := tx.QueryRowContext(ctx, e.q(`SELECT owner_id FROM calendars WHERE id = ? AND owner_kind = 'user'`), scopeID).Scan(&user)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	case "group", "roster", "org-root":
		return nil
	}
	var bytes, slots, previous int64
	err := tx.QueryRowContext(ctx, e.q(`SELECT
 COALESCE((SELECT SUM(LENGTH(record) + COALESCE(LENGTH(sealed), 0)) FROM account_chain_records WHERE user_id = u.id), 0)
 + COALESCE((SELECT SUM(LENGTH(wrapped) + LENGTH(params) + COALESCE(LENGTH(account_wrap), 0) + COALESCE(LENGTH(account_wrap_record), 0)) FROM key_slots WHERE user_id = u.id), 0)
 + COALESCE((SELECT SUM(LENGTH(sealed_seed) + COALESCE(LENGTH(record), 0)) FROM account_previous_keys WHERE user_id = u.id), 0)
 + COALESCE((SELECT SUM(LENGTH(r.record)) FROM calendars c JOIN calendar_chain_records r ON r.calendar_id = c.id WHERE c.owner_kind = 'user' AND c.owner_id = u.id), 0)
 + COALESCE((SELECT SUM(LENGTH(h.wrapped_seed) + COALESCE(LENGTH(h.wrap_record), 0)) FROM calendars c JOIN calendar_key_holders h ON h.calendar_id = c.id WHERE c.owner_kind = 'user' AND c.owner_id = u.id), 0),
 (SELECT COUNT(*) FROM key_slots WHERE user_id = u.id), (SELECT COUNT(*) FROM account_previous_keys WHERE user_id = u.id)
FROM users u WHERE u.id = ?`), user).Scan(&bytes, &slots, &previous)
	if err != nil {
		return err
	}
	l := e.store.keyLimits
	limit := l.HardBytes
	if grows {
		limit = l.Bytes
	}
	switch {
	case bytes > limit:
		return byteQuota(QuotaUserCap, limit, bytes, 0)
	case slots > l.Slots:
		return countQuota(QuotaUserCap, "key slots", int(l.Slots), int(slots)-1, 1)
	case previous > l.PreviousKeys:
		return countQuota(QuotaUserCap, "previous keys", int(l.PreviousKeys), int(previous)-1, 1)
	}
	return nil
}
