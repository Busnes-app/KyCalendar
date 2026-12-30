package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// E2EE P4 (CE5) store helpers: direct account grants, per-version pending share queuing and
// targeted deletion (round 15 Neon M3 split custody), unreachable former wrap detection (round 16
// Opus N4), Sharing step 4 server wrap-acceptance enforcement, atomic bootstrap-group-grant,
// former-group handover access, and sharing audit records. Never decrypts or opens any slot/wrap.

// accountReachableVersionsTx returns the account key versions reachable from userID's current
// account_keys.key_version via stored account_previous_keys records (public metadata only).
func (e *e2eeStore) accountReachableVersionsTx(ctx context.Context, q txQuerier, userID string) (map[uint64]bool, error) {
	out := map[uint64]bool{}
	var cur int64
	err := q.QueryRowContext(ctx, e.q(`SELECT key_version FROM account_keys WHERE user_id = ?`), userID).Scan(&cur)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if cur <= 0 {
		return out, nil
	}
	out[uint64(cur)] = true
	rows, err := q.QueryContext(ctx, e.q(`SELECT key_version, record FROM account_previous_keys WHERE user_id = ?`), userID)
	if err != nil {
		return nil, err
	}
	edges := map[uint64][]uint64{}
	for rows.Next() {
		var older int64
		var raw []byte
		if err := rows.Scan(&older, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		if len(raw) == 0 || older <= 0 {
			continue
		}
		rec, derr := contentkey.DecodeRecord(raw)
		if derr != nil || rec.Type != contentkey.TypePreviousKey {
			continue
		}
		ov := rec.FieldInt("older version")
		nv := rec.FieldInt("newer version")
		if ov > 0 && nv > ov {
			edges[nv] = append(edges[nv], ov)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	queue := []uint64{uint64(cur)}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		for _, older := range edges[v] {
			if !out[older] {
				out[older] = true
				queue = append(queue, older)
			}
		}
	}
	return out, nil
}

func wrapTargetKeyVersion(raw []byte) uint64 {
	if len(raw) == 0 {
		return 0
	}
	r, err := contentkey.DecodeRecord(raw)
	if err != nil || r.Type != contentkey.TypeWrap {
		return 0
	}
	return r.FieldInt("target key version")
}

// queuePendingGroupMemberTx queues per-version pending_group_member_shares for every version in
// group_keys for groupID that userID lacks a reachable non-former wrap for.
func (e *e2eeStore) queuePendingGroupMemberTx(ctx context.Context, tx *sql.Tx, groupID, userID string, now time.Time) error {
	reach, err := e.accountReachableVersionsTx(ctx, tx, userID)
	if err != nil {
		return err
	}
	vrows, err := tx.QueryContext(ctx, e.q(`SELECT version FROM group_keys WHERE group_id = ? ORDER BY version`), groupID)
	if err != nil {
		return err
	}
	var vers []uint64
	for vrows.Next() {
		var v uint64
		if err := vrows.Scan(&v); err != nil {
			vrows.Close()
			return err
		}
		vers = append(vers, v)
	}
	vrows.Close()
	if err := vrows.Err(); err != nil {
		return err
	}
	for _, v := range vers {
		var wrapRec []byte
		var former bool
		err := tx.QueryRowContext(ctx, e.q(`SELECT wrap_record, former FROM group_key_holders WHERE group_id = ? AND version = ? AND user_id = ?`),
			groupID, v, userID).Scan(&wrapRec, &former)
		hasReachable := err == nil && !former && reach[wrapTargetKeyVersion(wrapRec)]
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if hasReachable {
			continue
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO pending_group_member_shares (group_id, user_id, version, queued_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`),
			groupID, userID, v, now); err != nil {
			return err
		}
	}
	return nil
}

// queuePendingCalendarAccountTx queues per-version pending_calendar_account_shares for every
// version in calendar_keys for calID that userID lacks a reachable non-former wrap for.
func (e *e2eeStore) queuePendingCalendarAccountTx(ctx context.Context, tx *sql.Tx, calID, userID string, now time.Time) error {
	reach, err := e.accountReachableVersionsTx(ctx, tx, userID)
	if err != nil {
		return err
	}
	vrows, err := tx.QueryContext(ctx, e.q(`SELECT version FROM calendar_keys WHERE calendar_id = ? ORDER BY version`), calID)
	if err != nil {
		return err
	}
	var vers []uint64
	for vrows.Next() {
		var v uint64
		if err := vrows.Scan(&v); err != nil {
			vrows.Close()
			return err
		}
		vers = append(vers, v)
	}
	vrows.Close()
	if err := vrows.Err(); err != nil {
		return err
	}
	for _, v := range vers {
		var wrapRec []byte
		var former bool
		err := tx.QueryRowContext(ctx, e.q(`SELECT wrap_record, former FROM calendar_key_holders WHERE calendar_id = ? AND version = ? AND user_id = ?`),
			calID, v, userID).Scan(&wrapRec, &former)
		hasReachable := err == nil && !former && reach[wrapTargetKeyVersion(wrapRec)]
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if hasReachable {
			continue
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO pending_calendar_account_shares (calendar_id, user_id, version, queued_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`),
			calID, userID, v, now); err != nil {
			return err
		}
	}
	return nil
}

// queuePendingCalendarGroupTx queues per-version pending_calendar_group_shares for every version
// in calendar_keys for calID that groupID lacks an active wrap for (or whose wrapped group key
// version has no current member holding a reachable wrap, round 16 Opus N4).
func (e *e2eeStore) queuePendingCalendarGroupTx(ctx context.Context, tx *sql.Tx, calID, groupID string, now time.Time) error {
	// Which group key versions currently have at least one active member holding a non-former wrap?
	reachableGVers := map[uint64]bool{}
	mrows, err := tx.QueryContext(ctx, e.q(`SELECT h.version, h.user_id, h.wrap_record
FROM group_key_holders h JOIN group_members gm ON gm.group_id = h.group_id AND gm.user_id = h.user_id
WHERE h.group_id = ? AND h.former = FALSE`), groupID)
	if err != nil {
		return err
	}
	type gvRow struct {
		ver     uint64
		userID  string
		wrapRec []byte
	}
	var gvs []gvRow
	for mrows.Next() {
		var r gvRow
		if err := mrows.Scan(&r.ver, &r.userID, &r.wrapRec); err != nil {
			mrows.Close()
			return err
		}
		gvs = append(gvs, r)
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return err
	}
	userReach := map[string]map[uint64]bool{}
	for _, r := range gvs {
		rm, ok := userReach[r.userID]
		if !ok {
			rm, err = e.accountReachableVersionsTx(ctx, tx, r.userID)
			if err != nil {
				return err
			}
			userReach[r.userID] = rm
		}
		if rm[wrapTargetKeyVersion(r.wrapRec)] {
			reachableGVers[r.ver] = true
		}
	}

	vrows, err := tx.QueryContext(ctx, e.q(`SELECT version FROM calendar_keys WHERE calendar_id = ? ORDER BY version`), calID)
	if err != nil {
		return err
	}
	var vers []uint64
	for vrows.Next() {
		var v uint64
		if err := vrows.Scan(&v); err != nil {
			vrows.Close()
			return err
		}
		vers = append(vers, v)
	}
	vrows.Close()
	if err := vrows.Err(); err != nil {
		return err
	}
	for _, v := range vers {
		var wrapRec []byte
		var former bool
		err := tx.QueryRowContext(ctx, e.q(`SELECT wrap_record, former FROM calendar_group_key_holders WHERE calendar_id = ? AND version = ? AND group_id = ?`),
			calID, v, groupID).Scan(&wrapRec, &former)
		hasReachable := err == nil && !former && reachableGVers[wrapTargetKeyVersion(wrapRec)]
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if hasReachable {
			continue
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO pending_calendar_group_shares (calendar_id, group_id, version, queued_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`),
			calID, groupID, v, now); err != nil {
			return err
		}
	}
	return nil
}

// markGroupMemberRemovedTx is what every way out of a group does to its keys. The caller holds the org's
// write lock since before its first read or write, as whoever adds a key does: either sees the other's rows.
func (e *e2eeStore) markGroupMemberRemovedTx(ctx context.Context, tx *sql.Tx, groupID, userID string) error {
	if err := e.exposeGroupCalendarsTx(ctx, tx, groupID, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, e.q(`UPDATE group_key_holders SET former = TRUE WHERE group_id = ? AND user_id = ?`), groupID, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, e.q(`DELETE FROM pending_group_member_shares WHERE group_id = ? AND user_id = ?`), groupID, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, e.q(`UPDATE groups SET rotate_required = TRUE WHERE id = ?`), groupID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendars SET rotate_required = TRUE WHERE id IN (SELECT calendar_id FROM calendar_grants WHERE group_id = ?)`), groupID); err != nil {
		return err
	}
	return nil
}

// exposeGroupCalendarsTx marks the newest key of each calendar that is sealed to a version of the group's key
// userID holds: they may have opened it (afterRemoval). That counts too if the calendar has been taken from the
// group since, because giving it back makes the same wrap valid again.
func (e *e2eeStore) exposeGroupCalendarsTx(ctx context.Context, tx *sql.Tx, groupID, userID string) error {
	held := map[uint64]bool{}
	if err := scanRows(ctx, tx, func(rows *sql.Rows) error {
		var v uint64
		err := rows.Scan(&v)
		held[v] = true
		return err
	}, e.q(`SELECT version FROM group_key_holders WHERE group_id = ? AND user_id = ?`), groupID, userID); err != nil || len(held) == 0 {
		return err
	}
	type key struct {
		calendar string
		version  uint64
	}
	var opened []key
	if err := scanRows(ctx, tx, func(rows *sql.Rows) error {
		var k key
		var wrap []byte
		err := rows.Scan(&k.calendar, &k.version, &wrap)
		if held[wrapTargetKeyVersion(wrap)] {
			opened = append(opened, k)
		}
		return err
	}, e.q(`SELECT h.calendar_id, h.version, h.wrap_record FROM calendar_group_key_holders h
WHERE h.group_id = ? AND h.version = (SELECT MAX(k.version) FROM calendar_keys k WHERE k.calendar_id = h.calendar_id)`), groupID); err != nil {
		return err
	}
	for _, k := range opened {
		if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendar_keys SET exposed = TRUE WHERE calendar_id = ? AND version = ?`), k.calendar, k.version); err != nil {
			return err
		}
	}
	return nil
}

// exposeToFormerTx marks a calendar's key that wrap seals to a group's key somebody who left has: it is theirs
// too, although it is newer (afterRemoval).
func (e *e2eeStore) exposeToFormerTx(ctx context.Context, tx *sql.Tx, calendarID string, version uint64, groupID string, wrap []byte) error {
	_, err := tx.ExecContext(ctx, e.q(`UPDATE calendar_keys SET exposed = TRUE WHERE calendar_id = ? AND version = ?
 AND EXISTS (SELECT 1 FROM group_key_holders h WHERE h.group_id = ? AND h.version = ? AND h.former = TRUE)`),
		calendarID, version, groupID, wrapTargetKeyVersion(wrap))
	return err
}

func scanRows(ctx context.Context, tx *sql.Tx, scan func(*sql.Rows) error, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (e *e2eeStore) markCalendarGroupRevokedTx(ctx context.Context, tx *sql.Tx, calID, groupID string) error {
	if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendar_group_key_holders SET former = TRUE WHERE calendar_id = ? AND group_id = ?`), calID, groupID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, e.q(`DELETE FROM pending_calendar_group_shares WHERE calendar_id = ? AND group_id = ?`), calID, groupID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendars SET rotate_required = TRUE WHERE id = ?`), calID); err != nil {
		return err
	}
	return nil
}

func (e *e2eeStore) markCalendarAccountRevokedTx(ctx context.Context, tx *sql.Tx, calID, userID string) error {
	if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendar_key_holders SET former = TRUE WHERE calendar_id = ? AND user_id = ?`), calID, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, e.q(`DELETE FROM pending_calendar_account_shares WHERE calendar_id = ? AND user_id = ?`), calID, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, e.q(`DELETE FROM pending_key_shares WHERE calendar_id = ? AND user_id = ?`), calID, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendars SET rotate_required = TRUE WHERE id = ?`), calID); err != nil {
		return err
	}
	return nil
}

// hasKeyTx reports whether userID has an account key, whatever the account's state is now.
func (e *e2eeStore) hasKeyTx(ctx context.Context, tx *sql.Tx, org OrgID, userID string) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM users u WHERE u.id = ? AND u.org_id = ?
  AND EXISTS (SELECT 1 FROM account_chain_records b WHERE b.user_id = u.id AND b.chain = 'bundle')`), userID, org).Scan(&n)
	return n == 1, err
}

func (e *e2eeStore) isUserEnrolledAndActiveTx(ctx context.Context, tx *sql.Tx, org OrgID, userID string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM users u
WHERE u.id = ? AND u.org_id = ? AND u.status = 'active' AND u.role <> 'admin'
  AND EXISTS (SELECT 1 FROM account_chain_records b WHERE b.user_id = u.id AND b.chain = 'bundle')`), userID, org).Scan(&n); err != nil {
		return false, err
	}
	return n == 1, nil
}

// wrapperHoldsGroupVersionTx reports whether wrapperID currently holds a non-former wrap of
// groupID's key version v.
func (e *e2eeStore) wrapperHoldsGroupVersionTx(ctx context.Context, tx *sql.Tx, groupID, wrapperID string, v uint64) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM group_key_holders h
JOIN group_members gm ON gm.group_id = h.group_id AND gm.user_id = h.user_id
WHERE h.group_id = ? AND h.version = ? AND h.user_id = ? AND h.former = FALSE`), groupID, v, wrapperID).Scan(&n); err != nil {
		return false, err
	}
	return n == 1, nil
}

// wrapperHoldsCalendarVersionTx reports whether wrapperID currently holds a non-former wrap of
// calID's key version v (either directly or via an active group membership+grant).
func (e *e2eeStore) wrapperHoldsCalendarVersionTx(ctx context.Context, tx *sql.Tx, calID, wrapperID string, v uint64) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM calendar_key_holders
WHERE calendar_id = ? AND version = ? AND user_id = ? AND former = FALSE`), calID, v, wrapperID).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM calendar_group_key_holders cg
JOIN calendar_grants g ON g.calendar_id = cg.calendar_id AND g.group_id = cg.group_id
JOIN group_members gm ON gm.group_id = cg.group_id AND gm.user_id = ?
JOIN group_key_holders gh ON gh.group_id = cg.group_id AND gh.user_id = ? AND gh.former = FALSE
WHERE cg.calendar_id = ? AND cg.version = ? AND cg.former = FALSE`), wrapperID, wrapperID, calID, v).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// wrapperHoldsFormerCalendarVersionTx reports whether wrapperID holds former custody of calID's
// version v through a former group wrap while calID currently has no active holders of v (EE6 handover).
func (e *e2eeStore) wrapperHoldsFormerCalendarVersionTx(ctx context.Context, tx *sql.Tx, calID, wrapperID string, v uint64) (bool, error) {
	// Ensure calendar has no active holder of version v (non-personal, no active calendar_key_holders
	// or active calendar_group_key_holders for active grants).
	var active int
	if err := tx.QueryRowContext(ctx, e.q(`SELECT
  (SELECT COUNT(1) FROM calendar_key_holders WHERE calendar_id = ? AND version = ? AND former = FALSE) +
  (SELECT COUNT(1) FROM calendar_group_key_holders cg JOIN calendar_grants g ON g.calendar_id = cg.calendar_id AND g.group_id = cg.group_id WHERE cg.calendar_id = ? AND cg.version = ? AND cg.former = FALSE)`),
		calID, v, calID, v).Scan(&active); err != nil {
		return false, err
	}
	if active > 0 {
		return false, nil
	}
	var former int
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM calendar_group_key_holders cg
JOIN groups g ON g.id = cg.group_id
JOIN group_key_holders gh ON gh.group_id = cg.group_id AND gh.user_id = ? AND gh.former = FALSE
WHERE cg.calendar_id = ? AND cg.version = ? AND cg.former = TRUE
  AND (g.deleted_at IS NOT NULL OR EXISTS (SELECT 1 FROM group_members gm WHERE gm.group_id = g.id AND gm.user_id = ?))`), wrapperID, calID, v, wrapperID).Scan(&former); err != nil {
		return false, err
	}
	return former > 0, nil
}

func (e *e2eeStore) hasCalendarAccountGrantOrOwnerTx(ctx context.Context, tx *sql.Tx, calID, userID string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, e.q(`SELECT
  (SELECT COUNT(1) FROM calendars WHERE id = ? AND owner_kind = 'user' AND owner_id = ?) +
  (SELECT COUNT(1) FROM calendar_account_grants WHERE calendar_id = ? AND user_id = ?)`),
		calID, userID, calID, userID).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (e *e2eeStore) hasCalendarGroupGrantTx(ctx context.Context, tx *sql.Tx, calID, groupID string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM calendar_grants cg
JOIN groups g ON g.id = cg.group_id
WHERE cg.calendar_id = ? AND cg.group_id = ? AND g.deleted_at IS NULL`), calID, groupID).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (e *e2eeStore) isGroupMemberTx(ctx context.Context, tx *sql.Tx, groupID, userID string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM group_members gm
JOIN groups g ON g.id = gm.group_id
WHERE gm.group_id = ? AND gm.user_id = ? AND g.deleted_at IS NULL`), groupID, userID).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

type wrapBindKey struct {
	version    uint64
	targetKind string
	targetID   string
	hash       [32]byte
}

func chainRecordWrapBindings(rec contentkey.Record) map[wrapBindKey]bool {
	out := map[wrapBindKey]bool{}
	if rec.Type != contentkey.TypeChain {
		return out
	}
	raw := rec.Field("wrap list")
	if len(raw) < 4 {
		return out
	}
	// Decode length-prefixed list: bind(count, bind(ver, kind, id, hash)...).
	readField := func(b []byte) ([]byte, []byte, bool) {
		if len(b) < 4 {
			return nil, nil, false
		}
		n := int(b[0])<<24 | int(b[1])<<16 | int(b[2])<<8 | int(b[3])
		if n < 0 || len(b)-4 < n {
			return nil, nil, false
		}
		return b[4 : 4+n], b[4+n:], true
	}
	cntB, rest, ok := readField(raw)
	if !ok {
		return out
	}
	cnt, err := strconv.Atoi(string(cntB))
	if err != nil || cnt < 0 {
		return out
	}
	for range cnt {
		elem, next, ok := readField(rest)
		if !ok {
			return out
		}
		rest = next
		vf, r1, ok1 := readField(elem)
		kf, r2, ok2 := readField(r1)
		idf, r3, ok3 := readField(r2)
		hf, r4, ok4 := readField(r3)
		if !ok1 || !ok2 || !ok3 || !ok4 || len(r4) != 0 || len(hf) != 32 {
			continue
		}
		ver, err := strconv.ParseUint(string(vf), 10, 64)
		if err != nil {
			continue
		}
		var h [32]byte
		copy(h[:], hf)
		out[wrapBindKey{version: ver, targetKind: string(kf), targetID: string(idf), hash: h}] = true
	}
	return out
}

func checkWrapRecordMeta(org OrgID, scope, scopeID string, version uint64, targetKind, targetID string, wrappedSeed, wrapRec []byte) error {
	if len(wrappedSeed) == 0 || len(wrapRec) == 0 {
		return ErrShareRefused
	}
	if err := wrapSize(wrappedSeed, wrapRec); err != nil {
		return err
	}
	wr, err := contentkey.DecodeRecord(wrapRec)
	if err != nil || wr.Type != contentkey.TypeWrap || wr.Scope != string(org) ||
		string(wr.Field("scope")) != scope || string(wr.Field("scope ID")) != scopeID ||
		wr.FieldInt("version") != version ||
		string(wr.Field("target kind")) != targetKind || string(wr.Field("target ID")) != targetID {
		return ErrShareRefused
	}
	h := sha256.Sum256(wrappedSeed)
	if !bytes.Equal(wr.Field("wrap hash"), h[:]) {
		return ErrShareRefused
	}
	return nil
}

// validateAndCommitWrapsTx enforces Sharing step 4 on every uploaded wrap, commits the wraps,
// deletes ONLY the exact (scope, target, version) pending share rows (preserving other versions
// for split custody, round 15 Neon M3), queues pending rows for unwrapped targets on rotate/resolve,
// and writes sharing/rotation audit records.
func (e *e2eeStore) validateAndCommitWrapsTx(ctx context.Context, tx *sql.Tx, org OrgID, req AppendChainRequest, rec contentkey.Record, now time.Time) error {
	if rec.Type != contentkey.TypeChain {
		return nil
	}
	reason := string(rec.Field("reason"))
	recVer := rec.FieldInt("version")
	isNewVer := reason == "create" || reason == "rotate" || reason == "reset" || reason == "resolve"
	bindings := chainRecordWrapBindings(rec)

	wrappedAccounts := map[string]bool{}
	wrappedGroups := map[string]bool{}

	for _, w := range req.CalendarWraps {
		if err := e.checkCalendarOrg(ctx, tx, org, w.CalendarID); err != nil {
			return err
		}
		if err := e.checkUserOrg(ctx, tx, org, w.UserID); err != nil {
			return err
		}
		if err := checkWrapRecordMeta(org, "calendar", w.CalendarID, w.Version, "account", w.UserID, w.WrappedSeed, w.WrapRecord); err != nil {
			return err
		}
		h := sha256.Sum256(w.WrappedSeed)
		if !bindings[wrapBindKey{version: w.Version, targetKind: "account", targetID: w.UserID, hash: h}] {
			return ErrShareRefused
		}
		if req.ActorUserID != "" && w.WrapperID != req.ActorUserID {
			return ErrShareRefused
		}
		if req.ActorDeviceID != "" && w.WrapperDevice != req.ActorDeviceID {
			return ErrShareRefused
		}
		var verExists int
		if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM calendar_keys WHERE calendar_id = ? AND version = ?`), w.CalendarID, w.Version).Scan(&verExists); err != nil {
			return err
		}
		if verExists == 0 {
			return ErrShareRefused
		}
		// Sharing step 4: wrapper must hold the version it wraps (unless creating this new version).
		if !(isNewVer && w.Version == recVer) {
			var holds bool
			var err error
			if reason == "handover" {
				holds, err = e.wrapperHoldsFormerCalendarVersionTx(ctx, tx, w.CalendarID, w.WrapperID, w.Version)
			} else {
				holds, err = e.wrapperHoldsCalendarVersionTx(ctx, tx, w.CalendarID, w.WrapperID, w.Version)
			}
			if err != nil {
				return err
			}
			if !holds {
				return ErrShareRefused
			}
		}
		// Sharing step 4 & 5: target must hold a current grant (or be owner) and be enrolled.
		granted, err := e.hasCalendarAccountGrantOrOwnerTx(ctx, tx, w.CalendarID, w.UserID)
		if err != nil {
			return err
		}
		if !granted {
			return ErrShareRefused
		}
		// A new version goes to everybody the signed grants name, also to a member who is switched
		// off for now: the signer can't know that, and refusing would leave the calendar without
		// its new key. They are served nothing until they are active again.
		enrolled, err := e.isUserEnrolledAndActiveTx(ctx, tx, org, w.UserID)
		if err == nil && !enrolled && isNewVer && w.Version == recVer {
			enrolled, err = e.hasKeyTx(ctx, tx, org, w.UserID)
		}
		if err != nil {
			return err
		}
		if !enrolled {
			return ErrShareRefused
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO calendar_key_holders (calendar_id, version, user_id, wrapped_seed, former, wrapper_id, wrapper_device, wrap_record)
VALUES (?, ?, ?, ?, FALSE, ?, ?, ?)
ON CONFLICT (calendar_id, version, user_id) DO UPDATE SET wrapped_seed = excluded.wrapped_seed, former = FALSE, wrapper_id = excluded.wrapper_id, wrapper_device = excluded.wrapper_device, wrap_record = excluded.wrap_record`),
			w.CalendarID, w.Version, w.UserID, w.WrappedSeed, w.WrapperID, w.WrapperDevice, w.WrapRecord); err != nil {
			return err
		}
		// Delete ONLY this exact version's pending row (split custody, round 15 Neon M3).
		if _, err := tx.ExecContext(ctx, e.q(`DELETE FROM pending_calendar_account_shares WHERE calendar_id = ? AND user_id = ? AND version = ?`),
			w.CalendarID, w.UserID, w.Version); err != nil {
			return err
		}
		if w.Version == recVer {
			wrappedAccounts[w.UserID] = true
		}
		if err := e.store.insertAudit(ctx, tx, AuditRecord{
			UserID: w.WrapperID, Action: "calendar_key_shared", Resource: w.CalendarID,
			Details:   fmt.Sprintf("target_kind=account target=%s version=%d reason=%s", w.UserID, w.Version, reason),
			CreatedAt: now,
		}); err != nil {
			return err
		}
	}

	for _, w := range req.CalendarGroupWraps {
		if err := e.checkCalendarOrg(ctx, tx, org, w.CalendarID); err != nil {
			return err
		}
		if err := e.checkActiveGroupOrg(ctx, tx, org, w.GroupID); err != nil {
			return err
		}
		if err := checkWrapRecordMeta(org, "calendar", w.CalendarID, w.Version, "group", w.GroupID, w.WrappedSeed, w.WrapRecord); err != nil {
			return err
		}
		h := sha256.Sum256(w.WrappedSeed)
		if !bindings[wrapBindKey{version: w.Version, targetKind: "group", targetID: w.GroupID, hash: h}] {
			return ErrShareRefused
		}
		if req.ActorUserID != "" && w.WrapperID != req.ActorUserID {
			return ErrShareRefused
		}
		if req.ActorDeviceID != "" && w.WrapperDevice != req.ActorDeviceID {
			return ErrShareRefused
		}
		var verExists int
		if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM calendar_keys WHERE calendar_id = ? AND version = ?`), w.CalendarID, w.Version).Scan(&verExists); err != nil {
			return err
		}
		if verExists == 0 {
			return ErrShareRefused
		}
		if !(isNewVer && w.Version == recVer) {
			var holds bool
			var err error
			if reason == "handover" {
				holds, err = e.wrapperHoldsFormerCalendarVersionTx(ctx, tx, w.CalendarID, w.WrapperID, w.Version)
			} else {
				holds, err = e.wrapperHoldsCalendarVersionTx(ctx, tx, w.CalendarID, w.WrapperID, w.Version)
			}
			if err != nil {
				return err
			}
			if !holds {
				return ErrShareRefused
			}
		}
		granted, err := e.hasCalendarGroupGrantTx(ctx, tx, w.CalendarID, w.GroupID)
		if err != nil {
			return err
		}
		if !granted {
			return ErrShareRefused
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO calendar_group_key_holders (calendar_id, version, group_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record, former)
VALUES (?, ?, ?, ?, ?, ?, ?, FALSE)
ON CONFLICT (calendar_id, version, group_id) DO UPDATE SET wrapped_seed = excluded.wrapped_seed, wrapper_id = excluded.wrapper_id, wrapper_device = excluded.wrapper_device, wrap_record = excluded.wrap_record, former = FALSE`),
			w.CalendarID, w.Version, w.GroupID, w.WrappedSeed, w.WrapperID, w.WrapperDevice, w.WrapRecord); err != nil {
			return err
		}
		if err := e.exposeToFormerTx(ctx, tx, w.CalendarID, w.Version, w.GroupID, w.WrapRecord); err != nil {
			return err
		}
		// Delete ONLY this exact version's pending row.
		if _, err := tx.ExecContext(ctx, e.q(`DELETE FROM pending_calendar_group_shares WHERE calendar_id = ? AND group_id = ? AND version = ?`),
			w.CalendarID, w.GroupID, w.Version); err != nil {
			return err
		}
		if w.Version == recVer {
			wrappedGroups[w.GroupID] = true
		}
		if err := e.store.insertAudit(ctx, tx, AuditRecord{
			UserID: w.WrapperID, Action: "calendar_key_shared", Resource: w.CalendarID,
			Details:   fmt.Sprintf("target_kind=group target=%s version=%d reason=%s", w.GroupID, w.Version, reason),
			CreatedAt: now,
		}); err != nil {
			return err
		}
	}

	for _, w := range req.GroupWraps {
		if err := e.checkActiveGroupOrg(ctx, tx, org, w.GroupID); err != nil {
			return err
		}
		if err := e.checkUserOrg(ctx, tx, org, w.UserID); err != nil {
			return err
		}
		if err := checkWrapRecordMeta(org, "group", w.GroupID, w.Version, "account", w.UserID, w.WrappedSeed, w.WrapRecord); err != nil {
			return err
		}
		h := sha256.Sum256(w.WrappedSeed)
		if !bindings[wrapBindKey{version: w.Version, targetKind: "account", targetID: w.UserID, hash: h}] {
			return ErrShareRefused
		}
		if req.ActorUserID != "" && w.WrapperID != req.ActorUserID {
			return ErrShareRefused
		}
		if req.ActorDeviceID != "" && w.WrapperDevice != req.ActorDeviceID {
			return ErrShareRefused
		}
		var verExists int
		if err := tx.QueryRowContext(ctx, e.q(`SELECT COUNT(1) FROM group_keys WHERE group_id = ? AND version = ?`), w.GroupID, w.Version).Scan(&verExists); err != nil {
			return err
		}
		if verExists == 0 {
			return ErrShareRefused
		}
		if !(isNewVer && w.Version == recVer) {
			holds, err := e.wrapperHoldsGroupVersionTx(ctx, tx, w.GroupID, w.WrapperID, w.Version)
			if err != nil {
				return err
			}
			if !holds {
				return ErrShareRefused
			}
		}
		isMem, err := e.isGroupMemberTx(ctx, tx, w.GroupID, w.UserID)
		if err != nil {
			return err
		}
		if !isMem {
			return ErrShareRefused
		}
		enrolled, err := e.isUserEnrolledAndActiveTx(ctx, tx, org, w.UserID)
		if err != nil {
			return err
		}
		if !enrolled {
			return ErrShareRefused
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO group_key_holders (group_id, version, user_id, wrapped_seed, wrapper_id, wrapper_device, wrap_record, former)
VALUES (?, ?, ?, ?, ?, ?, ?, FALSE)
ON CONFLICT (group_id, version, user_id) DO UPDATE SET wrapped_seed = excluded.wrapped_seed, wrapper_id = excluded.wrapper_id, wrapper_device = excluded.wrapper_device, wrap_record = excluded.wrap_record, former = FALSE`),
			w.GroupID, w.Version, w.UserID, w.WrappedSeed, w.WrapperID, w.WrapperDevice, w.WrapRecord); err != nil {
			return err
		}
		// Delete ONLY this exact version's pending row (split custody, round 15 Neon M3).
		if _, err := tx.ExecContext(ctx, e.q(`DELETE FROM pending_group_member_shares WHERE group_id = ? AND user_id = ? AND version = ?`),
			w.GroupID, w.UserID, w.Version); err != nil {
			return err
		}
		if w.Version == recVer {
			wrappedAccounts[w.UserID] = true
		}
		if err := e.store.insertAudit(ctx, tx, AuditRecord{
			UserID: w.WrapperID, Action: "group_key_shared", Resource: w.GroupID,
			Details:   fmt.Sprintf("target=%s version=%d reason=%s", w.UserID, w.Version, reason),
			CreatedAt: now,
		}); err != nil {
			return err
		}
	}

	// On rotate/resolve/create, queue pending share rows for any currently granted/member target
	// that did not receive a wrap of the new version (e.g., pending blocked contact or due group).
	if isNewVer && req.ChainKind == "calendar" && req.CalendarKey != nil {
		arows, err := tx.QueryContext(ctx, e.q(`SELECT user_id FROM calendar_account_grants WHERE calendar_id = ?`), req.ScopeID)
		if err != nil {
			return err
		}
		var uids []string
		for arows.Next() {
			var uid string
			if err := arows.Scan(&uid); err != nil {
				arows.Close()
				return err
			}
			uids = append(uids, uid)
		}
		arows.Close()
		for _, uid := range uids {
			if wrappedAccounts[uid] {
				continue
			}
			if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO pending_calendar_account_shares (calendar_id, user_id, version, queued_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`),
				req.ScopeID, uid, recVer, now); err != nil {
				return err
			}
		}
		grows, err := tx.QueryContext(ctx, e.q(`SELECT group_id FROM calendar_grants WHERE calendar_id = ?`), req.ScopeID)
		if err != nil {
			return err
		}
		var gids []string
		for grows.Next() {
			var gid string
			if err := grows.Scan(&gid); err != nil {
				grows.Close()
				return err
			}
			gids = append(gids, gid)
		}
		grows.Close()
		for _, gid := range gids {
			if wrappedGroups[gid] {
				continue
			}
			if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO pending_calendar_group_shares (calendar_id, group_id, version, queued_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`),
				req.ScopeID, gid, recVer, now); err != nil {
				return err
			}
		}
		if reason == "rotate" || reason == "resolve" {
			if req.ActorUserID != "" {
				if err := e.store.insertAudit(ctx, tx, AuditRecord{
					UserID: req.ActorUserID, Action: "calendar_key_rotated", Resource: req.ScopeID,
					Details: fmt.Sprintf("version=%d reason=%s", recVer, reason), CreatedAt: now,
				}); err != nil {
					return err
				}
			}
		}
	}
	if isNewVer && req.ChainKind == "group" && req.GroupKey != nil {
		mrows, err := tx.QueryContext(ctx, e.q(`SELECT user_id FROM group_members WHERE group_id = ?`), req.ScopeID)
		if err != nil {
			return err
		}
		var uids []string
		for mrows.Next() {
			var uid string
			if err := mrows.Scan(&uid); err != nil {
				mrows.Close()
				return err
			}
			uids = append(uids, uid)
		}
		mrows.Close()
		for _, uid := range uids {
			if wrappedAccounts[uid] {
				continue
			}
			if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO pending_group_member_shares (group_id, user_id, version, queued_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`),
				req.ScopeID, uid, recVer, now); err != nil {
				return err
			}
		}
		if reason == "rotate" || reason == "resolve" {
			if req.ActorUserID != "" {
				if err := e.store.insertAudit(ctx, tx, AuditRecord{
					UserID: req.ActorUserID, Action: "group_key_rotated", Resource: req.ScopeID,
					Details: fmt.Sprintf("version=%d reason=%s", recVer, reason), CreatedAt: now,
				}); err != nil {
					return err
				}
			}
		}
	}
	if reason == "handover" && req.ChainKind == "calendar" && req.ActorUserID != "" {
		if err := e.store.insertAudit(ctx, tx, AuditRecord{
			UserID: req.ActorUserID, Action: "calendar_key_handover", Resource: req.ScopeID,
			Details: fmt.Sprintf("version=%d", recVer), CreatedAt: now,
		}); err != nil {
			return err
		}
	}
	return nil
}

// applyGrantSideEffectsTx updates server-side access tables (calendar_grants /
// calendar_account_grants), former custody flags, pending share queues, rotate_required, and
// audit logs when a verified signed grant or revoke record commits.
func (e *e2eeStore) applyGrantSideEffectsTx(ctx context.Context, tx *sql.Tx, org OrgID, calID, actorID string, rec contentkey.Record, narrowed bool, now time.Time) error {
	action := string(rec.Field("action"))
	kind := string(rec.Field("target kind"))
	targetID := string(rec.Field("target ID"))
	role := string(rec.Field("role"))
	switch action {
	case "grant":
		if narrowed {
			return nil
		}
		if kind == "group" {
			if err := e.checkActiveGroupOrg(ctx, tx, org, targetID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO calendar_grants (calendar_id, group_id, role, org_id) VALUES (?, ?, ?, ?)
ON CONFLICT (calendar_id, group_id) DO UPDATE SET role = excluded.role`), calID, targetID, role, org); err != nil {
				return err
			}
			// Restore former wraps on verified re-grant (queuePendingCalendarGroupTx still queues
			// any version whose group key is unreachable by current members, round 16 Opus N4).
			if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendar_group_key_holders SET former = FALSE WHERE calendar_id = ? AND group_id = ?`), calID, targetID); err != nil {
				return err
			}
			if err := e.queuePendingCalendarGroupTx(ctx, tx, calID, targetID, now); err != nil {
				return err
			}
		} else if kind == "account" {
			if err := e.checkUserOrg(ctx, tx, org, targetID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO calendar_account_grants (calendar_id, user_id, role, org_id) VALUES (?, ?, ?, ?)
ON CONFLICT (calendar_id, user_id) DO UPDATE SET role = excluded.role`), calID, targetID, role, org); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, e.q(`UPDATE calendar_key_holders SET former = FALSE WHERE calendar_id = ? AND user_id = ?`), calID, targetID); err != nil {
				return err
			}
			if err := e.queuePendingCalendarAccountTx(ctx, tx, calID, targetID, now); err != nil {
				return err
			}
		}
		if actorID != "" {
			return e.store.insertAudit(ctx, tx, AuditRecord{
				UserID: actorID, Action: "calendar.grant_set", Resource: calID,
				Details: fmt.Sprintf("target_kind=%s target=%s role=%s", kind, targetID, role), CreatedAt: now,
			})
		}
	case "revoke":
		if kind == "group" {
			if _, err := tx.ExecContext(ctx, e.q(`DELETE FROM calendar_grants WHERE calendar_id = ? AND group_id = ?`), calID, targetID); err != nil {
				return err
			}
			if err := e.markCalendarGroupRevokedTx(ctx, tx, calID, targetID); err != nil {
				return err
			}
		} else if kind == "account" {
			if _, err := tx.ExecContext(ctx, e.q(`DELETE FROM calendar_account_grants WHERE calendar_id = ? AND user_id = ?`), calID, targetID); err != nil {
				return err
			}
			if err := e.markCalendarAccountRevokedTx(ctx, tx, calID, targetID); err != nil {
				return err
			}
		}
		if actorID != "" {
			return e.store.insertAudit(ctx, tx, AuditRecord{
				UserID: actorID, Action: "calendar.grant_revoke", Resource: calID,
				Details: fmt.Sprintf("target_kind=%s target=%s", kind, targetID), CreatedAt: now,
			})
		}
	}
	return nil
}

// applyRosterSideEffectsTx updates group_members, restores former wraps ONLY on verified signed
// add (enabling split custody while preventing unverified/puppet restoration), queues pending
// group shares for lacked/unreachable versions, marks former+rotate_required on remove, and audits.
func (e *e2eeStore) applyRosterSideEffectsTx(ctx context.Context, tx *sql.Tx, org OrgID, groupID, actorID string, rec contentkey.Record, narrowed bool, now time.Time) error {
	action := string(rec.Field("action"))
	memberID := string(rec.Field("member account ID"))
	switch action {
	case "add":
		if narrowed {
			return nil
		}
		if err := e.checkActiveGroupOrg(ctx, tx, org, groupID); err != nil {
			return err
		}
		if err := e.checkUserOrg(ctx, tx, org, memberID); err != nil {
			return err
		}
		// Administrators cannot be group members (they never hold keys).
		var role, status string
		if err := tx.QueryRowContext(ctx, e.q(`SELECT role, status FROM users WHERE id = ? AND org_id = ?`), memberID, org).Scan(&role, &status); err != nil {
			return err
		}
		if role == "admin" || status != "active" {
			return ErrShareRefused
		}
		if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO group_members (group_id, user_id, org_id) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`), groupID, memberID, org); err != nil {
			return err
		}
		// Restore former wraps ONLY on verified signed roster add (round 15 Neon M3 split custody).
		if _, err := tx.ExecContext(ctx, e.q(`UPDATE group_key_holders SET former = FALSE WHERE group_id = ? AND user_id = ?`), groupID, memberID); err != nil {
			return err
		}
		// Queue pending shares for any group key version the member lacks a reachable wrap for
		// (covering new members AND round 16 Opus N4 unreachable former wraps after reset).
		if err := e.queuePendingGroupMemberTx(ctx, tx, groupID, memberID, now); err != nil {
			return err
		}
		if actorID != "" {
			return e.store.insertAudit(ctx, tx, AuditRecord{
				UserID: actorID, Action: "group.roster_add", Resource: groupID,
				Details: fmt.Sprintf("member=%s compared=%s", memberID, string(rec.Field("compared"))), CreatedAt: now,
			})
		}
	case "remove":
		if _, err := tx.ExecContext(ctx, e.q(`DELETE FROM group_members WHERE group_id = ? AND user_id = ?`), groupID, memberID); err != nil {
			return err
		}
		if err := e.markGroupMemberRemovedTx(ctx, tx, groupID, memberID); err != nil {
			return err
		}
		if actorID != "" {
			return e.store.insertAudit(ctx, tx, AuditRecord{
				UserID: actorID, Action: "group.roster_remove", Resource: groupID,
				Details: fmt.Sprintf("member=%s", memberID), CreatedAt: now,
			})
		}
	}
	return nil
}

// BootstrapGroupGrant atomically commits groupID's roster record #1 and calendarID's grant
// record naming that roster record's hash in one transaction (EE21, round 5, round 16 Neon F2).
// When requireEmptyLocal is true (non-admin callers under confirm), groupID must be an active
// local group with no directory/existing members and no existing calendar grants.
func (e *e2eeStore) BootstrapGroupGrant(ctx context.Context, org OrgID, calID, groupID string, rosterRaw, grantRaw []byte, actorID string, requireEmptyLocal bool, writer *WriterCheck) error {
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := e.checkOrgActive(ctx, tx, org); err != nil {
		return err
	}
	if err := e.store.lockKey(ctx, tx, orgLockKey(org)); err != nil {
		return err
	}
	if err := e.checkCalendarOrg(ctx, tx, org, calID); err != nil {
		return err
	}
	if err := writer.ask(ctx, e.store, tx, org); err != nil {
		return err
	}
	if err := e.checkActiveGroupOrg(ctx, tx, org, groupID); err != nil {
		return err
	}
	if requireEmptyLocal {
		var source string
		if err := tx.QueryRowContext(ctx, e.q(`SELECT source FROM groups WHERE id = ? AND org_id = ? AND deleted_at IS NULL`), groupID, org).Scan(&source); err != nil {
			return err
		}
		if source != GroupSourceLocal {
			return ErrShareRefused
		}
		var existing int
		if err := tx.QueryRowContext(ctx, e.q(`SELECT (SELECT COUNT(1) FROM group_members WHERE group_id = ?) + (SELECT COUNT(1) FROM calendar_grants WHERE group_id = ?)`), groupID, groupID).Scan(&existing); err != nil {
			return err
		}
		if existing > 0 {
			return ErrShareRefused
		}
	}
	rSeq, _, err := e.chainHeadTx(ctx, tx, "roster", groupID)
	if err != nil {
		return err
	}
	if rSeq != 0 {
		return ErrChainConflict
	}
	now := time.Now().UTC()
	rRec, err := e.insertChainRecordTx(ctx, tx, org, "roster", groupID, rosterRaw, nil, 0, usesMore, now)
	if err != nil {
		return err
	}
	rHash := rRec.Hash()
	gRec, err := contentkey.DecodeRecord(grantRaw)
	if err != nil || gRec.Type != contentkey.TypeGrant || string(gRec.Field("action")) != "grant" ||
		string(gRec.Field("target kind")) != "group" || string(gRec.Field("target ID")) != groupID ||
		!bytes.Equal(gRec.Field("group roster head hash"), rHash[:]) {
		return ErrChainConflict
	}
	if err := e.checkCutoffsTx(ctx, tx, org, gRec); err != nil {
		return err
	}
	use := usesMore
	if other, err := e.byOther(ctx, tx, "grant", calID, actorID); err != nil {
		return err
	} else if other {
		use = usesOther
	}
	if _, err := e.insertChainRecordTx(ctx, tx, org, "grant", calID, grantRaw, nil, 0, use, now); err != nil {
		return err
	}
	if err := e.applyRosterSideEffectsTx(ctx, tx, org, groupID, actorID, rRec, false, now); err != nil {
		return err
	}
	if err := e.applyGrantSideEffectsTx(ctx, tx, org, calID, actorID, gRec, false, now); err != nil {
		return err
	}
	if err := errors.Join(e.keyRoom(ctx, tx, "grant", calID, actorID, use, keyRows{}), e.keyRoom(ctx, tx, "roster", groupID, actorID, usesMore, keyRows{})); err != nil {
		return err
	}
	return tx.Commit()
}

// queueResetPendingSharesTx queues pending share rows for all active calendars and groups of
// userID after an identity reset (when no previous-key row links old account key versions).
func (e *e2eeStore) queueResetPendingSharesTx(ctx context.Context, tx *sql.Tx, userID string, now time.Time) error {
	grows, err := tx.QueryContext(ctx, e.q(`SELECT group_id FROM group_members WHERE user_id = ?`), userID)
	if err != nil {
		return err
	}
	var gids []string
	for grows.Next() {
		var gid string
		if err := grows.Scan(&gid); err != nil {
			grows.Close()
			return err
		}
		gids = append(gids, gid)
	}
	grows.Close()
	for _, gid := range gids {
		if err := e.queuePendingGroupMemberTx(ctx, tx, gid, userID, now); err != nil {
			return err
		}
	}
	crows, err := tx.QueryContext(ctx, e.q(`SELECT calendar_id FROM calendar_account_grants WHERE user_id = ?`), userID)
	if err != nil {
		return err
	}
	var cids []string
	for crows.Next() {
		var cid string
		if err := crows.Scan(&cid); err != nil {
			crows.Close()
			return err
		}
		cids = append(cids, cid)
	}
	crows.Close()
	for _, cid := range cids {
		if err := e.queuePendingCalendarAccountTx(ctx, tx, cid, userID, now); err != nil {
			return err
		}
	}
	return nil
}

func (e *e2eeStore) UserAccountGrants(ctx context.Context, org OrgID, userID string) ([]CalendarAccountGrant, error) {
	return e.userAccountGrants(ctx, e.store.db, org, userID)
}

func (e *e2eeStore) userAccountGrants(ctx context.Context, db interface {
	queryer
	rowQuerier
}, org OrgID, userID string) ([]CalendarAccountGrant, error) {
	if err := e.checkUserOrg(ctx, db, org, userID); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, e.q(`SELECT g.calendar_id, g.user_id, g.role
FROM calendar_account_grants g JOIN calendars c ON c.id = g.calendar_id
WHERE g.user_id = ? AND c.org_id = ? ORDER BY g.calendar_id`), userID, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CalendarAccountGrant
	for rows.Next() {
		var g CalendarAccountGrant
		if err := rows.Scan(&g.CalendarID, &g.UserID, &g.Role); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (e *e2eeStore) ListCalendarAccountGrants(ctx context.Context, org OrgID, calendarID string) ([]CalendarAccountGrant, error) {
	if err := e.checkCalendarOrg(ctx, e.store.db, org, calendarID); err != nil {
		return nil, err
	}
	rows, err := e.store.db.QueryContext(ctx, e.q(`SELECT calendar_id, user_id, role FROM calendar_account_grants WHERE calendar_id = ? AND org_id = ? ORDER BY user_id`), calendarID, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CalendarAccountGrant
	for rows.Next() {
		var g CalendarAccountGrant
		if err := rows.Scan(&g.CalendarID, &g.UserID, &g.Role); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// HasPersonalCalendarGrantForGroup reports whether ownerID owns a personal calendar in org
// that currently has a calendar_grants row naming groupID.
func (e *e2eeStore) HasPersonalCalendarGrantForGroup(ctx context.Context, org OrgID, ownerID, groupID string) (bool, error) {
	if err := e.checkUserOrg(ctx, e.store.db, org, ownerID); err != nil {
		return false, err
	}
	var n int
	err := e.store.db.QueryRowContext(ctx, e.q(`SELECT COUNT(1)
FROM calendar_grants cg JOIN calendars c ON c.id = cg.calendar_id
WHERE c.org_id = ? AND c.owner_kind = 'user' AND c.owner_id = ? AND cg.group_id = ?`), org, ownerID, groupID).Scan(&n)
	return n > 0, err
}

// CountPersonalGroupGrants returns the count of personal calendars in org that currently hold at
// least one group grant (EE22, round 14 Opus N5: count only, never the sharing graph).
func (e *e2eeStore) CountPersonalGroupGrants(ctx context.Context, org OrgID) (int, error) {
	if err := e.checkOrgActive(ctx, e.store.db, org); err != nil {
		return 0, err
	}
	var n int
	err := e.store.db.QueryRowContext(ctx, e.q(`SELECT COUNT(DISTINCT cg.calendar_id)
FROM calendar_grants cg JOIN calendars c ON c.id = cg.calendar_id
WHERE c.org_id = ? AND c.owner_kind = 'user'`), org).Scan(&n)
	return n, err
}

// ListCalendarSharingAudit returns sharing and key lifecycle audit events for calendarID in org.
func (e *e2eeStore) ListCalendarSharingAudit(ctx context.Context, org OrgID, calendarID string, limit int) ([]AuditRecord, error) {
	if err := e.checkCalendarOrg(ctx, e.store.db, org, calendarID); err != nil {
		return nil, err
	}
	limit = clampLimit(limit)
	rows, err := e.store.db.QueryContext(ctx, e.q(`SELECT id, user_id, action, resource, details, ip_address, created_at
FROM audit_records
WHERE org_id = ? AND resource = ? AND action IN ('calendar_key_shared', 'calendar_key_rotated', 'calendar_key_handover', 'calendar.grant_set', 'calendar.grant_revoke', 'e2ee.share_refused', 'e2ee.grant_refused')
ORDER BY created_at DESC, id DESC LIMIT ?`), org, calendarID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRecord
	for rows.Next() {
		var r AuditRecord
		if err := rows.Scan(&r.ID, &r.UserID, &r.Action, &r.Resource, &r.Details, &r.IPAddress, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
