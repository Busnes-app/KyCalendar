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
	Bytes, HardBytes     int64 // in an account's own chains, slots and previous keys, and its calendars' chains and wraps; in the chains and wraps of a group, or of one calendar a group owns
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
// removed still holds, from the calendar or from a group that has it (calendar_keys.exposed: that a member
// has shared the same key with the group again since changes nothing). The server marked it when the removal
// was stored; no client's flag counts.
func (e *e2eeStore) afterRemoval(ctx context.Context, tx *sql.Tx, req AppendChainRequest) (due bool, err error) {
	switch {
	case req.ChainKind == "group" && req.GroupKey != nil:
		err = tx.QueryRowContext(ctx, e.q(`SELECT EXISTS (SELECT 1 FROM group_key_holders h WHERE h.group_id = ? AND h.former = TRUE AND h.version = k.newest) AND k.newest < ?
FROM (SELECT COALESCE(MAX(version), 0) AS newest FROM group_keys WHERE group_id = ?) k`), req.ScopeID, req.GroupKey.Version, req.ScopeID).Scan(&due)
	case req.ChainKind == "calendar" && req.CalendarKey != nil:
		err = tx.QueryRowContext(ctx, e.q(`SELECT (EXISTS (SELECT 1 FROM calendar_keys x WHERE x.calendar_id = ? AND x.exposed = TRUE AND x.version = k.newest)
 OR EXISTS (SELECT 1 FROM calendar_key_holders h WHERE h.calendar_id = ? AND h.former = TRUE AND h.version = k.newest)
 OR EXISTS (SELECT 1 FROM calendar_group_key_holders g WHERE g.calendar_id = ? AND g.former = TRUE AND g.version = k.newest)) AND k.newest < ?
FROM (SELECT COALESCE(MAX(version), 0) AS newest FROM calendar_keys WHERE calendar_id = ?) k`), req.ScopeID, req.ScopeID, req.ScopeID, req.CalendarKey.Version, req.ScopeID).Scan(&due)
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
// organization's lock: what the account it belongs to, or the group, or a group's calendar, now keeps. added
// are the slots and previous keys the write added: only then their number counts.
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
			return e.sharedRoom(ctx, tx, calendarKeyTables, kind, scopeID, actor, use)
		}
		if err != nil {
			return err
		}
	case "group", "roster":
		return e.sharedRoom(ctx, tx, groupKeyTables, kind, scopeID, actor, use)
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

// keyTables are where a group's or a calendar's key material is: its chains, and who has its keys.
type keyTables struct {
	chains, id string
	holders    []string
}

var (
	groupKeyTables    = keyTables{"group_chain_records", "group_id", []string{"group_key_holders"}}
	calendarKeyTables = keyTables{"calendar_chain_records", "calendar_id", []string{"calendar_key_holders", "calendar_group_key_holders"}}
)

// noSigner stands for the account of a record without a signature, so that it isn't looked for again.
const noSigner = "-"

// recordSigner is the account rec counts for in a group's or calendar's chain: a chain record has one signer.
func recordSigner(rec contentkey.Record) string {
	if len(rec.Sigs) == 0 || rec.Sigs[0].Signer.ID == "" {
		return noSigner
	}
	return rec.Sigs[0].Signer.ID
}

// sharedRoom is keyRoom for what belongs to several people: a group, and a calendar a group owns. All it
// keeps has one limit, and actor may use half of that: one person alone never keeps the others from
// changing its key or its members. So it refuses actor's record in id's chain of kind, already written, when
// more than half of the records use allows are theirs. In bytes they may have half of what adding somebody
// allows, so that there is always room to add somebody, and half of the hard limit when they take access away.
func (e *e2eeStore) sharedRoom(ctx context.Context, tx *sql.Tx, t keyTables, kind, id, actor string, use keyUse) error {
	l := e.store.keyLimits
	records, limit := l.limits("", use)
	var length, own, total, bytes int64
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COALESCE(SUM(CASE WHEN chain = ? THEN 1 ELSE 0 END), 0), COALESCE(SUM(LENGTH(record)), 0) FROM `+t.chains+` WHERE `+t.id+` = ?`), kind, id).Scan(&length, &total); err != nil {
		return err
	}
	for _, holders := range t.holders {
		var all, theirs int64
		if err := tx.QueryRowContext(ctx, e.q(`SELECT COALESCE(SUM(n), 0), COALESCE(SUM(CASE WHEN wrapper_id = ? THEN n ELSE 0 END), 0)
FROM (SELECT wrapper_id, LENGTH(wrapped_seed) + COALESCE(LENGTH(wrap_record), 0) AS n FROM `+holders+` WHERE `+t.id+` = ?) h`), actor, id).Scan(&all, &theirs); err != nil {
			return err
		}
		total, bytes = total+all, bytes+theirs
	}
	if total > limit {
		return &QuotaError{Reason: QuotaUserCap, Unit: unitKeyBytes, Limit: limit, Used: total}
	}
	records, limit = records/2, l.Bytes/2
	if use == usesLess {
		limit = l.HardBytes / 2
	}
	if actor == "" || length <= records && total <= limit {
		return nil // the server's own write, or nobody has more
	}
	if err := e.fillSigners(ctx, tx, t, id); err != nil {
		return err
	}
	var written int64
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COALESCE(SUM(CASE WHEN chain = ? THEN 1 ELSE 0 END), 0), COALESCE(SUM(LENGTH(record)), 0) FROM `+t.chains+` WHERE `+t.id+` = ? AND signer = ?`), kind, id, actor).Scan(&own, &written); err != nil {
		return err
	}
	bytes += written
	switch {
	case own > records:
		return &QuotaError{Reason: QuotaUserCap, Unit: unitKeyRecords, Limit: records, Used: own - 1, Adding: 1}
	case bytes > limit:
		return &QuotaError{Reason: QuotaUserCap, Unit: unitKeyBytes, Limit: limit, Used: bytes}
	}
	return nil
}

// fillSigners writes the signer of id's records that have none yet: those from before migration 71 and those
// of an older server. So each is decoded once; a write that is refused undoes it.
func (e *e2eeStore) fillSigners(ctx context.Context, tx *sql.Tx, t keyTables, id string) error {
	type row struct {
		chain, signer string
		seq           int64
	}
	var missing []row
	rows, err := tx.QueryContext(ctx, e.q(`SELECT chain, seq, record FROM `+t.chains+` WHERE `+t.id+` = ? AND signer = ''`), id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r row
		var raw []byte
		if err := rows.Scan(&r.chain, &r.seq, &raw); err != nil {
			return err
		}
		rec, err := contentkey.DecodeRecord(raw)
		if err != nil {
			return err
		}
		r.signer = recordSigner(rec)
		missing = append(missing, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range missing {
		if _, err := tx.ExecContext(ctx, e.q(`UPDATE `+t.chains+` SET signer = ? WHERE `+t.id+` = ? AND chain = ? AND seq = ?`), r.signer, id, r.chain, r.seq); err != nil {
			return err
		}
	}
	return nil
}
