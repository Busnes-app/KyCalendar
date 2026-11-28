package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

// SetBetweenSCIMWritesForTest runs f between UpdateSCIMUser's removal and grant transactions and
// returns the restore func. Test-only.
func SetBetweenSCIMWritesForTest(f func()) func() {
	old := betweenSCIMWrites
	betweenSCIMWrites = f
	return func() { betweenSCIMWrites = old }
}

// OutboxBodyLenForTest is the stored body length of outbox row id, and whether the row exists.
func OutboxBodyLenForTest(st Store, id string) (int, bool) {
	s := st.(*SQLStore)
	var n int
	err := s.db.QueryRow(s.rebind(`SELECT LENGTH(body) FROM scheduling_outbox WHERE id = ?`), id).Scan(&n)
	return n, err == nil
}

// LockHolderForTest is the backend pid holding name's session lock in this schema.
func LockHolderForTest(st Store, name string) (int, error) {
	s := st.(*SQLStore)
	var pid int
	err := s.db.QueryRow(`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND granted AND classid = 3
AND objid = ((hashtext(current_schema() || ':' || $1)::bigint + 4294967296) % 4294967296)::text::oid
AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, name).Scan(&pid)
	return pid, err
}

// TerminateBackendForTest ends backend pid, as a database restart or an operator would.
func TerminateBackendForTest(st Store, pid int) error {
	_, err := st.(*SQLStore).db.Exec(`SELECT pg_terminate_backend($1)`, pid)
	return err
}

// RowCountForTest counts table's rows matching where.
func RowCountForTest(st Store, table, where string) (int, error) {
	var n int
	err := st.(*SQLStore).db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE ` + where).Scan(&n)
	return n, err
}

// HoldLockForTest begins a transaction holding key's advisory lock, as BindSignIn holds
// local-admins, and returns a func that runs stmt in it and commits.
func HoldLockForTest(st Store, key string) (func(stmt string, args ...any) error, error) {
	s := st.(*SQLStore)
	tx, err := s.lockedTx(context.Background(), key)
	if err != nil {
		return nil, err
	}
	return func(stmt string, args ...any) error {
		defer tx.Rollback()
		if _, err := tx.Exec(s.rebind(stmt), args...); err != nil {
			return err
		}
		return tx.Commit()
	}, nil
}

// DBForTest is st's database and its placeholder rebinding. Test-only.
func DBForTest(st Store) (*sql.DB, func(string) string) {
	s := st.(*SQLStore)
	return s.db, s.rebind
}

// SetSweepHookForTest runs f after each row a sweep batch seals; an error aborts the batch.
func SetSweepHookForTest(f func(sealed int) error) func() {
	old := sweepHook
	sweepHook = f
	return func() { sweepHook = old }
}

// SetSweepReadHookForTest runs f between a sweep batch's read and its transaction.
func SetSweepReadHookForTest(f func()) func() {
	old := sweepReadHook
	sweepReadHook = f
	return func() { sweepReadHook = old }
}

// WaitingOnLockForTest reports whether some transaction is waiting for key's advisory lock.
func WaitingOnLockForTest(st Store, key string) (bool, error) {
	var waiting bool
	err := st.(*SQLStore).db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
AND objsubid = 1 AND ((classid::bigint << 32) | objid::bigint) = hashtextextended($1, 0))`, key).Scan(&waiting)
	return waiting, err
}

// OpenObjectForTest merges o, an object read earlier, for ctx's credential, as a read does.
func OpenObjectForTest(ctx context.Context, st Store, o *CalendarObject) error {
	return st.(*SQLStore).calendars.openObjects(ctx, []*CalendarObject{o})
}

// SetBetweenAccountAndSlotForTest runs f between openAccount's account and slot reads and
// returns the restore func.
func SetBetweenAccountAndSlotForTest(f func()) func() {
	old := betweenAccountAndSlot
	betweenAccountAndSlot = f
	return func() { betweenAccountAndSlot = old }
}

// SetFoldHookForTest runs f between a fold's read and its write, and returns the restore func.
func SetFoldHookForTest(f func()) func() {
	old := foldHook
	foldHook = f
	return func() { foldHook = old }
}

// SetBeforeObjectWriteForTest runs f inside an object write between its read and its write, and
// returns the restore func.
func SetBeforeObjectWriteForTest(f func()) func() {
	old := beforeObjectWrite
	beforeObjectWrite = f
	return func() { beforeObjectWrite = old }
}

// SizesCheck is one sealed row's stored sizes beside two recomputations (E4): Derived from the
// stored skeleton, parts and records, and Fresh from records made again from the opened parts.
type SizesCheck struct {
	Stored, Derived, Fresh Sizes
	Merged                 []byte // what ctx's reader is served, read without folding
}

// Sizes are plain_size, alarm_bytes and content_sizes.
type Sizes struct {
	Plain, Alarms int64
	Records       string
}

// SizesForTest recomputes calendarID/name's sizes; ctx must unlock the calendar.
func SizesForTest(ctx context.Context, st Store, calendarID, name string) (SizesCheck, error) {
	s := st.(*SQLStore)
	var out SizesCheck
	o := &CalendarObject{CalendarID: calendarID, Name: name}
	var plain sql.NullInt64
	if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT uid, data, sealed, plain_size, alarm_bytes, content_sizes FROM calendar_objects WHERE calendar_id = ? AND name = ?`),
		calendarID, name).Scan(&o.UID, &o.Data, &o.Sealed, &plain, &out.Stored.Alarms, &out.Stored.Records); err != nil {
		return out, err
	}
	if o.Sealed == nil || !plain.Valid {
		return out, errors.New("not a sealed row")
	}
	out.Stored.Plain = plain.Int64
	w := sealedWrite{data: o.Data, sealed: o.Sealed, records: parseRecords(out.Stored.Records)}
	if err := w.derive(); err != nil {
		return out, err
	}
	out.Derived = Sizes{w.plainSize.Int64, w.alarms, w.sizesJSON()}
	u := unlockOf(ctx)
	if _, err := u.Account(ctx); err != nil {
		return out, err
	}
	merged, layers, err := s.calendars.openParts(ctx, u, o)
	if err != nil {
		return out, err
	}
	out.Merged = merged
	fresh := sealedWrite{data: o.Data, sealed: o.Sealed}
	for _, l := range layers {
		if l.Base {
			err = fresh.recordBase(int64(l.Seq), l.Plaintext)
		} else {
			var ops []skeleton.Op
			if ops, err = skeleton.DecodePatch(l.Plaintext); err == nil {
				fresh.record(int64(l.Seq), skeleton.Record{Edits: skeleton.Edits(ops)})
			}
		}
		if err != nil {
			return out, err
		}
	}
	if err := fresh.derive(); err != nil {
		return out, err
	}
	out.Fresh = Sizes{fresh.plainSize.Int64, fresh.alarms, fresh.sizesJSON()}
	return out, nil
}
