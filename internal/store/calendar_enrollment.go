package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

var ErrEnrollmentProof = errors.New("store: Calendar enrollment proof required")

// ErrNoAddress: keys are signed for an address once, so none are made for an account that has none yet.
var ErrNoAddress = errors.New("store: account has no calendar address")

// ErrAddressChanged: a key bundle names another address than its account has (multi-tenant mode).
var ErrAddressChanged = errors.New("store: the key bundle names another address than the account has")

// ErrKeyringMoved: the stored keyring copy is not the one a replacement was made from.
var ErrKeyringMoved = errors.New("store: the keyring copy has changed")

// ErrSignInAgain: the session has ended, or its sign-in is too old for what was asked.
var ErrSignInAgain = errors.New("store: a new sign-in is needed")

// KeyringCopy replaces the copy of an account's seeds that its keyring key opens, and nothing else of the account.
type KeyringCopy struct {
	UserID, SessionID, SignerDevice string
	SignedInSince                   time.Time // the session's sign-in must be from then or later
	Replaces                        [sha256.Size]byte
	Wrapped                         []byte
}

// ReplaceKeyringCopy stores the same seeds sealed under another keyring key: the slot keeps its public key and
// its signed records. The server can't open either copy, so it takes one only from the account's live web device
// in a recent sign-in, and only over the copy that device read: of two writers one wins. Session, role and
// device are read again under the lock that a removal takes.
func (e *e2eeStore) ReplaceKeyringCopy(ctx context.Context, org OrgID, c KeyringCopy) error {
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = e.store.lockKey(ctx, tx, orgLockKey(org)); err != nil {
		return err
	}
	if err = e.checkOrgActive(ctx, tx, org); err != nil {
		return err
	}
	now := time.Now().UTC()
	query := `SELECT EXISTS (SELECT 1 FROM revoked_devices WHERE user_id=u.id AND device_id=?)
        FROM sessions s JOIN users u ON u.id=s.user_id
        WHERE s.token_hash=? AND u.id=? AND u.org_id=? AND u.status='active' AND NOT s.export_only AND NOT s.unproven
        AND u.role='user' AND s.created_at>=? AND s.expires_at>? AND s.hard_expires_at>?
        AND EXISTS(SELECT 1 FROM server_settings WHERE key=? AND value='multi')`
	if e.store.driver == "postgres" {
		query += " FOR UPDATE OF u,s"
	}
	var revoked bool
	err = tx.QueryRowContext(ctx, e.q(query), c.SignerDevice, c.SessionID, c.UserID, org, c.SignedInSince.UTC(), now, now, TenancySetting).Scan(&revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSignInAgain
	}
	if err != nil {
		return err
	}
	if revoked {
		return ErrDeviceRevoked
	}
	const slot = ` WHERE user_id=? AND slot_id='keyring' AND kind='keyring'`
	var current []byte
	err = tx.QueryRowContext(ctx, e.q(`SELECT wrapped FROM key_slots`+slot), c.UserID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if sha256.Sum256(current) != c.Replaces {
		return ErrKeyringMoved
	}
	// The same seeds sealed again have the same length.
	if len(c.Wrapped) != len(current) || !contentkey.IsEnvelope(c.Wrapped) || bytes.Equal(c.Wrapped, current) {
		return ErrInvalidParts
	}
	if _, err = tx.ExecContext(ctx, e.q(`UPDATE key_slots SET wrapped=?`+slot), c.Wrapped, c.UserID); err != nil {
		return err
	}
	return tx.Commit()
}

// EnrollWebAccount consumes the setup allowance and installs all signed artifacts
// in one transaction. Owner, role and session are read again under the write lock.
func (e *e2eeStore) EnrollWebAccount(ctx context.Context, org OrgID, userID, sessionID, serverSecret string, batch *contentkey.WebEnrollment, commitment contentkey.EnrollmentCommitment, maxCalendars int) error {
	if serverSecret == "" {
		return ErrEnrollmentProof
	}
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = e.store.lockKey(ctx, tx, orgLockKey(org)); err != nil {
		return err
	}
	if err = e.checkOrgActive(ctx, tx, org); err != nil {
		return err
	}
	var occupied bool
	err = tx.QueryRowContext(ctx, e.q(`SELECT EXISTS (SELECT 1 FROM key_slots WHERE user_id=?
        UNION ALL SELECT 1 FROM account_chain_records WHERE user_id=?
        UNION ALL SELECT 1 FROM account_keys WHERE user_id=?
        UNION ALL SELECT 1 FROM calendars WHERE owner_kind='user' AND owner_id=?)`), userID, userID, userID, userID).Scan(&occupied)
	if err != nil {
		return err
	}
	if occupied {
		return ErrChainConflict
	}

	var nonce, pk, code string
	now := time.Now().UTC()
	err = tx.QueryRowContext(ctx, e.q(`DELETE FROM calendar_initial_key_setup WHERE session_id=? AND expires_ms>?
        RETURNING cap_nonce,public_key,code`), sessionID, now.UnixMilli()).Scan(&nonce, &pk, &code)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrEnrollmentProof
	}
	if err != nil {
		return err
	}
	var subject, email string
	query := `SELECT u.sso_subject,u.email FROM sessions s JOIN users u ON u.id=s.user_id
        WHERE s.token_hash=? AND u.id=? AND u.org_id=? AND u.status='active' AND NOT s.export_only
        AND u.role='user' AND s.expires_at>? AND s.hard_expires_at>?
        AND EXISTS(SELECT 1 FROM server_settings WHERE key=? AND value='multi')`
	if e.store.driver == "postgres" {
		query += " FOR UPDATE OF u,s"
	}
	err = tx.QueryRowContext(ctx, e.q(query), sessionID, userID, org, now, now, TenancySetting).Scan(&subject, &email)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrEnrollmentProof
	}
	if err != nil {
		return err
	}
	if email == "" {
		return ErrNoAddress
	}
	capability, err := EnrollmentCapability(serverSecret, nonce, string(org), subject, sessionID, pk, code)
	if err != nil {
		return err
	}
	defer clear(capability)
	if len(commitment.Proof) == 0 || len(commitment.Signature) == 0 {
		return ErrEnrollmentProof
	}
	if !batch.VerifyCommitment(commitment, capability, string(org), subject, code, pk) {
		return ErrEnrollmentProof
	}

	keys, err := batch.Verify(string(org), userID, email)
	if err != nil || !RandomCalendarID(keys.CalendarID) || !RandomCalendarID(keys.TaskListID) {
		return ErrInvalidParts
	}
	slot := E2EEKeySlot{UserID: userID, SlotID: "keyring", Kind: "keyring", Wrapped: batch.Wrapped, Params: base64.RawURLEncoding.EncodeToString(batch.InboxWrap), PublicKey: keys.Slot, AccountWrap: batch.AccountWrap, AccountWrapRecord: batch.AccountWrapRecord, AccountKeyVersion: 1}
	if _, err = e.upsertSlotTx(ctx, tx, org, slot, now); err != nil {
		return err
	}
	if err = e.upsertAccountKeyTx(ctx, tx, org, &E2EEKeyVersion{ScopeID: userID, Version: 1, PublicKey: keys.Account}, now); err != nil {
		return err
	}
	for _, row := range []struct {
		kind           string
		record, sealed []byte
	}{
		{"device", batch.Device, nil}, {"slot", batch.Descriptor, nil}, {"bundle", batch.Bundle, nil}, {"pins", batch.Pins, batch.PinsSealed},
	} {
		if _, err = e.insertChainRecordTx(ctx, tx, org, row.kind, userID, row.record, row.sealed, 1, usesMore, now); err != nil {
			return err
		}
	}
	for _, row := range []struct {
		id, component string
		data          *contentkey.WebEnrollmentCalendar
	}{
		{keys.CalendarID, "VEVENT", batch.Calendar}, {keys.TaskListID, "VTODO", batch.Tasks},
	} {
		cal := Calendar{ID: row.id, Slug: row.id, OwnerKind: "user", OwnerID: userID, OrgID: org, Components: []string{row.component}}
		if err = e.createSealedCalendarTx(ctx, tx, org, &cal, row.data.Metadata, row.data.Create, row.data.WrapRecord, row.data.WrappedSeed, maxCalendars); err != nil {
			return err
		}
	}
	return tx.Commit()
}
