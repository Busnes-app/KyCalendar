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
const maxKeyRecord = contentkey.MaxRecordSize

// A key wrapped for one person, group or device is 1169 bytes and its signed record about 3.7 KB. A chain
// record can bring hundreds of them.
const maxWrappedSeed, maxWrapRecord = 4 << 10, 8 << 10

// A record that takes access away has about 4 KB, a new identity's device 7 KB and its bundle 8 KB. The
// current heads of the chains it ends come beside that, about 150 bytes each: they are compared with the
// real ones, so there are no more of them than chains.
const maxRemoval, maxResetBundle, maxCutoff = 8 << 10, 16 << 10, 256

// keyLimits bound what one account keeps in key material on a hosted server, where it counts for no
// storage quota. A chain past contentkey.MaxChainRecords (1024), or for pins and slots past the API's
// maxChainLoad (4096), could not be read at all.
type keyLimits struct {
	Records, HardRecords int64 // in an account's pins or slot chain; one share adds a record to the pins
	Chain, HardChain     int64 // in any other chain; one share adds a record to the calendar's grants
	Bytes, HardBytes     int64 // in an account's own chains, slots and previous keys, and its calendars' chains and wraps; in a group's chains and wraps
	Reserve              int64 // bytes past HardBytes for usesLess
	Slots, PreviousKeys  int64 // of one account; neither is ever removed
}

// Sharing a calendar with one person once takes about 28 KB in 3 records. The hard limits leave room
// to change a key or start again after the others are reached (keyUse).
var hostedKeyLimits = keyLimits{Records: 3000, HardRecords: 4000, Chain: 750, HardChain: 1000,
	Bytes: 64 << 20, HardBytes: 96 << 20, Reserve: 32 << 20, Slots: 64, PreviousKeys: 256}

// keyUse is what a record does to the access somebody has. It decides which limit holds.
type keyUse int

const (
	usesMore  keyUse = iota // gives somebody or something access: the ordinary limits
	usesSame                // replaces a key, or keeps the chains in step: the hard ones, in a chain halfway to it
	usesLess                // takes access away, starts an identity again, or changes a key after a removal: room nothing else can use
	usesOther               // any record of another person on somebody's calendar: half the ordinary ones, the rest is the owner's
)

func useOf(rec contentkey.Record) keyUse {
	switch rec.Type {
	case contentkey.TypeOrgRoot, contentkey.TypeDevice, contentkey.TypeSlot, contentkey.TypeRoster, contentkey.TypeGrant:
		switch string(rec.Field("action")) {
		case "add", "grant", "add-admin":
			if rec.Type == contentkey.TypeGrant && string(rec.Field("target kind")) == "account" {
				// Only a lowered role has cutoffs (contentkey.VerifyGrants).
				if cutoffs, err := contentkey.DecodeCutoffs(rec.Field("cutoffs")); err == nil && len(cutoffs) > 0 {
					return usesLess
				}
			}
			return usesMore
		case "revoke", "remove", "remove-admin":
			return usesLess
		}
	case contentkey.TypeChain:
		if string(rec.Field("reason")) == "share" {
			return usesMore
		}
	}
	return usesSame
}

// TakesAccessAway reports whether rec is one the limits keep room for. It doesn't check it.
func TakesAccessAway(rec contentkey.Record) bool { return useOf(rec) == usesLess }

// limits are the most records in a chain of typ and the most bytes of an account for use.
func (l keyLimits) limits(typ string, use keyUse) (records, bytes int64) {
	soft, hard := l.Chain, l.HardChain
	if typ == contentkey.TypePins || typ == contentkey.TypeSlot {
		soft, hard = l.Records, l.HardRecords
	}
	switch use {
	case usesMore:
		return soft, l.Bytes
	case usesOther:
		return soft / 2, l.Bytes / 2
	case usesLess:
		return hard, l.HardBytes + l.Reserve
	}
	return (soft + hard) / 2, l.HardBytes // the last records of a chain only take access away
}

// byOther reports whether actor writes to a chain of somebody else's calendar, as everybody who may edit it
// can: clients refuse some of those grants, the server does not. actor is "" for the server's own writes.
func (e *e2eeStore) byOther(ctx context.Context, tx *sql.Tx, kind, scopeID, actor string) (other bool, err error) {
	if actor == "" || kind != "calendar" && kind != "grant" {
		return false, nil
	}
	err = tx.QueryRowContext(ctx, e.q(`SELECT EXISTS (SELECT 1 FROM calendars WHERE id = ? AND owner_kind = 'user' AND owner_id <> ?)`), scopeID, actor).Scan(&other)
	return other, err
}

// afterRemoval reports whether req brings the next key of a calendar or group whose newest key somebody
// removed still holds. The server marked them when the removal was stored; no client's flag counts.
func (e *e2eeStore) afterRemoval(ctx context.Context, tx *sql.Tx, req AppendChainRequest) (due bool, err error) {
	switch {
	case req.ChainKind == "group" && req.GroupKey != nil:
		err = tx.QueryRowContext(ctx, e.q(`SELECT EXISTS (SELECT 1 FROM group_key_holders h WHERE h.group_id = ? AND h.former = TRUE AND h.version = k.newest) AND k.newest < ?
FROM (SELECT COALESCE(MAX(version), 0) AS newest FROM group_keys WHERE group_id = ?) k`), req.ScopeID, req.GroupKey.Version, req.ScopeID).Scan(&due)
	case req.ChainKind == "calendar" && req.CalendarKey != nil:
		err = tx.QueryRowContext(ctx, e.q(`SELECT (EXISTS (SELECT 1 FROM calendar_key_holders h WHERE h.calendar_id = ? AND h.former = TRUE AND h.version = k.newest)
 OR EXISTS (SELECT 1 FROM calendar_group_key_holders g WHERE g.calendar_id = ? AND g.former = TRUE AND g.version = k.newest)) AND k.newest < ?
FROM (SELECT COALESCE(MAX(version), 0) AS newest FROM calendar_keys WHERE calendar_id = ?) k`), req.ScopeID, req.ScopeID, req.CalendarKey.Version, req.ScopeID).Scan(&due)
	}
	return due, err
}

// removalSize refuses a record of usesLess that is larger than one has to be: limit without the current heads.
func removalSize(raw []byte, rec contentkey.Record, limit int) error {
	size := len(raw)
	if cutoffs, err := contentkey.DecodeCutoffs(recordCutoffsField(rec)); err == nil {
		for _, c := range cutoffs {
			if c.Current { // checkCutoffsTx compares it
				size -= min(len(c.ChainID)+len(c.Head), maxCutoff)
			}
		}
	}
	if size > limit {
		return ErrObjectTooLarge
	}
	return nil
}

// keyRows is how many slots and previous keys a write added: one that only replaces a row is as good as
// none, so whoever is at the limit can still renew what they have.
type keyRows struct{ slots, previous int }

// room is how many slots and previous keys an account may have after a write that added rows. The ordinary
// numbers hold for every use. Only what the use can't do without may pass them, up to twice as many: a
// removal brings the old account key, a new identity (reset) also its device and recovery slot.
func (l keyLimits) room(use keyUse, reset bool, added keyRows) (slots, previous int64) {
	slots, previous = l.Slots, l.PreviousKeys
	if use == usesLess {
		previous *= 2
		if reset && added.slots <= 2 {
			slots *= 2
		}
	}
	return slots, previous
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

func wrapSize(seed, rec []byte) error {
	if len(seed) > maxWrappedSeed || len(rec) > maxWrapRecord {
		return ErrObjectTooLarge
	}
	return nil
}

// chainRoom refuses a record of type typ as its chain's seq-th. Chains have no gaps, so seq is the length.
func (e *e2eeStore) chainRoom(typ string, use keyUse, seq uint64) error {
	if !e.store.requireSealed.Load() {
		return nil
	}
	if limit, _ := e.store.keyLimits.limits(typ, use); seq > uint64(limit) {
		return &QuotaError{Reason: QuotaUserCap, Unit: unitKeyRecords, Limit: limit, Used: limit, Adding: 1} // Used: at least
	}
	return nil
}

// keyRoom is checked after a write to scopeID's chain of kind, in its transaction and under the
// organization's lock: what the account it belongs to, or the group, now keeps. added are the slots and
// previous keys the write added: only then their number counts. A group belongs to nobody, so actor may
// use half of its room: one person alone never keeps the others from changing its key or its members.
func (e *e2eeStore) keyRoom(ctx context.Context, tx *sql.Tx, kind, scopeID, actor string, use keyUse, added keyRows) error {
	if !e.store.requireSealed.Load() {
		return nil
	}
	l := e.store.keyLimits
	_, limit := l.limits("", use)
	var bytes, slots, previous int64
	full := func() error { return &QuotaError{Reason: QuotaUserCap, Unit: unitKeyBytes, Limit: limit, Used: bytes} }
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
	case "group", "roster":
		err := tx.QueryRowContext(ctx, e.q(`SELECT COALESCE((SELECT SUM(LENGTH(record)) FROM group_chain_records WHERE group_id = ?), 0)
 + COALESCE((SELECT SUM(LENGTH(wrapped_seed) + COALESCE(LENGTH(wrap_record), 0)) FROM group_key_holders WHERE group_id = ?), 0)`), scopeID, scopeID).Scan(&bytes)
		if err != nil {
			return err
		}
		if bytes > limit {
			return full()
		}
		return e.groupShare(ctx, tx, kind, scopeID, actor, use, bytes)
	case "org-root": // no wraps, and administrators only
		return nil
	}
	err := tx.QueryRowContext(ctx, e.q(`SELECT
 COALESCE((SELECT SUM(LENGTH(record) + COALESCE(LENGTH(sealed), 0)) FROM account_chain_records WHERE user_id = u.id), 0)
 + COALESCE((SELECT SUM(LENGTH(wrapped) + OCTET_LENGTH(params) + COALESCE(LENGTH(account_wrap), 0) + COALESCE(LENGTH(account_wrap_record), 0)) FROM key_slots WHERE user_id = u.id), 0)
 + COALESCE((SELECT SUM(LENGTH(sealed_seed) + COALESCE(LENGTH(record), 0)) FROM account_previous_keys WHERE user_id = u.id), 0)
 + COALESCE((SELECT SUM(LENGTH(r.record)) FROM calendars c JOIN calendar_chain_records r ON r.calendar_id = c.id WHERE c.owner_kind = 'user' AND c.owner_id = u.id), 0)
 + COALESCE((SELECT SUM(LENGTH(h.wrapped_seed) + COALESCE(LENGTH(h.wrap_record), 0)) FROM calendars c JOIN calendar_key_holders h ON h.calendar_id = c.id WHERE c.owner_kind = 'user' AND c.owner_id = u.id), 0)
 + COALESCE((SELECT SUM(LENGTH(h.wrapped_seed) + COALESCE(LENGTH(h.wrap_record), 0)) FROM calendars c JOIN calendar_group_key_holders h ON h.calendar_id = c.id WHERE c.owner_kind = 'user' AND c.owner_id = u.id), 0),
 (SELECT COUNT(*) FROM key_slots WHERE user_id = u.id), (SELECT COUNT(*) FROM account_previous_keys WHERE user_id = u.id)
FROM users u WHERE u.id = ?`), user).Scan(&bytes, &slots, &previous)
	if err != nil {
		return err
	}
	maxSlots, maxPrevious := l.room(use, kind == "bundle", added)
	switch {
	case bytes > limit:
		return full()
	case added.slots > 0 && slots > maxSlots:
		return countQuota(QuotaUserCap, unitKeySlots, int(maxSlots), int(slots)-added.slots, added.slots)
	case added.previous > 0 && previous > maxPrevious:
		return countQuota(QuotaUserCap, unitPreviousKeys, int(maxPrevious), int(previous)-added.previous, added.previous)
	}
	return nil
}

// groupShare refuses actor's record in groupID's chain of kind, already written, when more than half of
// the records use allows are theirs. In bytes they may have half of what adding somebody allows, so that
// there is always room to add somebody, and half of the hard limit when they take access away. total is
// all the group keeps.
func (e *e2eeStore) groupShare(ctx context.Context, tx *sql.Tx, kind, groupID, actor string, use keyUse, total int64) error {
	records, _ := e.store.keyLimits.limits("", use)
	records, limit := records/2, e.store.keyLimits.Bytes/2
	if use == usesLess {
		limit = e.store.keyLimits.HardBytes / 2
	}
	var length, own, bytes int64
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(*) FROM group_chain_records WHERE group_id = ? AND chain = ?`), groupID, kind).Scan(&length); err != nil {
		return err
	}
	if length <= records && total <= limit {
		return nil // so nobody has more
	}
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COALESCE(SUM(LENGTH(wrapped_seed) + COALESCE(LENGTH(wrap_record), 0)), 0) FROM group_key_holders WHERE group_id = ? AND wrapper_id = ?`), groupID, actor).Scan(&bytes); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, e.q(`SELECT chain, record FROM group_chain_records WHERE group_id = ?`), groupID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var chain string
		var raw []byte
		if err := rows.Scan(&chain, &raw); err != nil {
			return err
		}
		rec, err := contentkey.DecodeRecord(raw)
		if err != nil {
			return err
		}
		if len(rec.Sigs) == 0 || rec.Sigs[0].Signer.ID != actor { // a chain record has one signer
			continue
		}
		bytes += int64(len(raw))
		if chain == kind {
			own++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	switch {
	case own > records:
		return &QuotaError{Reason: QuotaUserCap, Unit: unitKeyRecords, Limit: records, Used: own - 1, Adding: 1}
	case bytes > limit:
		return &QuotaError{Reason: QuotaUserCap, Unit: unitKeyBytes, Limit: limit, Used: bytes}
	}
	return nil
}
