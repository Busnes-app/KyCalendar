package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"slices"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

var (
	// ErrPhoneWriterScope is a write outside what a phone writer may do.
	ErrPhoneWriterScope = errors.New("store: outside a phone writer's scope")
	// ErrPhoneWriterInactive: the session has no phone writer, or the web device that vouched for it has
	// ended. The person signs in again to get a new one; nothing on the phone is to be erased for it.
	ErrPhoneWriterInactive = errors.New("store: no active phone writer")
	// ErrPhoneWriterTaken: the session has a writer with another key already.
	ErrPhoneWriterTaken = errors.New("store: the session has another phone writer")
	// ErrPhoneWriterMoved: the account's bundle or device chain changed since the proof was checked. Trying
	// again checks it against the new one.
	ErrPhoneWriterMoved = errors.New("store: the account's devices changed during the write")
)

// PhoneWriter is the key a native session's phone signs its writes with.
type PhoneWriter struct {
	PublicKey    []byte // an uncompressed P-256 point
	SignerDevice string // the web-keyring device that vouched for it
}

// PhoneWriteAuth names whose proof was verified, and against which state of the account's devices. The
// store reads both again in the write's own transaction.
type PhoneWriteAuth struct {
	SessionID, UserID, SignerDevice string
	Verified                        AccountAuthState // only its chain heads are read
}

func (e *e2eeStore) PhoneWriterOf(ctx context.Context, sessionID string) (*PhoneWriter, error) {
	var key string
	var w PhoneWriter
	err := e.store.db.QueryRowContext(ctx, e.q(`SELECT public_key, signer_device FROM native_phone_writers WHERE session_id = ?`), sessionID).Scan(&key, &w.SignerDevice)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPhoneWriterInactive
	}
	if err != nil {
		return nil, err
	}
	w.PublicKey, err = base64.StdEncoding.DecodeString(key)
	return &w, err
}

// RegisterPhoneWriter gives by's native session its one writer key. The same key again is no error.
func (e *e2eeStore) RegisterPhoneWriter(ctx context.Context, org OrgID, by PhoneWriteAuth, publicKey []byte) error {
	tx, err := e.store.beginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := e.store.lockKeyShared(ctx, tx, orgLockKey(org)); err != nil {
		return err
	}
	var live bool
	if err := tx.QueryRowContext(ctx, e.q(`SELECT EXISTS (SELECT 1 FROM sessions s JOIN users u ON u.id = s.user_id
WHERE s.token_hash = ? AND s.native AND u.id = ? AND u.org_id = ?)`), by.SessionID, by.UserID, org).Scan(&live); err != nil {
		return err
	}
	if !live {
		return ErrPhoneWriterInactive
	}
	if err := checkPhoneSigner(ctx, tx, e.q, by); err != nil {
		return err
	}
	key := base64.StdEncoding.EncodeToString(publicKey)
	if _, err := tx.ExecContext(ctx, e.q(`INSERT INTO native_phone_writers (session_id, public_key, signer_device, created_ms)
VALUES (?, ?, ?, ?) ON CONFLICT (session_id) DO NOTHING`), by.SessionID, key, by.SignerDevice, time.Now().UnixMilli()); err != nil {
		return err
	}
	var stored string
	if err := tx.QueryRowContext(ctx, e.q(`SELECT public_key FROM native_phone_writers WHERE session_id = ?`), by.SessionID).Scan(&stored); err != nil {
		return err
	}
	if stored != key {
		return ErrPhoneWriterTaken
	}
	return tx.Commit()
}

func (e *e2eeStore) PutPhoneObject(ctx context.Context, org OrgID, by PhoneWriteAuth, o *CalendarObject, ifMatch string, ifNoneMatch bool, expectPartsVersion *int64, lim OwnerLimits) (bool, error) {
	if o.Meeting != nil || o.FoldInboxID != "" || !ownParts(o.Sealed) {
		return false, ErrPhoneWriterScope
	}
	o.RefuseGuests = true
	return e.putSealedObject(ctx, org, o, ifMatch, ifNoneMatch, lim, putOpts{expectPartsVersion: expectPartsVersion, phone: &by})
}

func (e *e2eeStore) DeletePhoneObject(ctx context.Context, org OrgID, by PhoneWriteAuth, calendarID, name, ifMatch string, expectPartsVersion *int64) error {
	return e.deleteSealedObject(ctx, org, calendarID, name, ifMatch, putOpts{expectPartsVersion: expectPartsVersion, phone: &by})
}

// ownParts reports whether every part of sealed is one a client sealed under the calendar's own key: no
// booking's, meeting's, mail's or feed's part.
func ownParts(sealed []byte) bool {
	parts, err := contentkey.DecodePartsV2(sealed)
	return err == nil && len(parts) > 0 && !slices.ContainsFunc(parts, func(p contentkey.PartV2) bool {
		return p.Ref != contentkey.RefCalendar || p.Provenance != "client"
	})
}

// checkPhoneSigner is ErrPhoneWriterInactive once by's web device is revoked, and ErrPhoneWriterMoved when
// the account's chains are no longer those the proof was verified against. The caller holds the org lock,
// which every chain append takes exclusively.
func checkPhoneSigner(ctx context.Context, tx *sql.Tx, q func(string) string, by PhoneWriteAuth) error {
	var revoked bool
	var bundle, device []byte
	if err := tx.QueryRowContext(ctx, q(`SELECT EXISTS (SELECT 1 FROM revoked_devices WHERE user_id = ? AND device_id = ?),
(SELECT hash FROM account_chain_records WHERE user_id = ? AND chain = 'bundle' ORDER BY seq DESC LIMIT 1),
(SELECT hash FROM account_chain_records WHERE user_id = ? AND chain = 'device' ORDER BY seq DESC LIMIT 1)`),
		by.UserID, by.SignerDevice, by.UserID, by.UserID).Scan(&revoked, &bundle, &device); err != nil {
		return err
	}
	switch {
	case revoked:
		return ErrPhoneWriterInactive
	case len(bundle) == 0 || len(device) == 0 || !bytes.Equal(bundle, by.Verified.BundleHash) || !bytes.Equal(device, by.Verified.DeviceHash):
		return ErrPhoneWriterMoved
	}
	return nil
}

// checkPhoneWriter holds a phone's write to a calendar of its own person that nobody else ever could read,
// under the org lock that a share, a stop of one and a device change take exclusively.
func (c *calendarStore) checkPhoneWriter(ctx context.Context, tx *sql.Tx, by PhoneWriteAuth, calendarID string) error {
	var registered bool
	if err := tx.QueryRowContext(ctx, c.q(`SELECT EXISTS (SELECT 1 FROM native_phone_writers w JOIN sessions s ON s.token_hash = w.session_id
WHERE w.session_id = ? AND s.native AND s.user_id = ? AND w.signer_device = ?)`), by.SessionID, by.UserID, by.SignerDevice).Scan(&registered); err != nil {
		return err
	}
	if !registered {
		return ErrPhoneWriterInactive
	}
	if err := checkPhoneSigner(ctx, tx, c.q, by); err != nil {
		return err
	}
	var own, others bool
	if err := tx.QueryRowContext(ctx, c.q(`SELECT owner_kind = 'user' AND owner_id = ?,
EXISTS (SELECT 1 FROM calendar_grants WHERE calendar_id = calendars.id)
OR EXISTS (SELECT 1 FROM calendar_account_grants WHERE calendar_id = calendars.id AND user_id <> calendars.owner_id)
OR EXISTS (SELECT 1 FROM calendar_key_holders WHERE calendar_id = calendars.id AND user_id <> calendars.owner_id)
OR EXISTS (SELECT 1 FROM calendar_group_key_holders WHERE calendar_id = calendars.id)
OR EXISTS (SELECT 1 FROM pending_calendar_account_shares WHERE calendar_id = calendars.id AND user_id <> calendars.owner_id)
OR EXISTS (SELECT 1 FROM pending_calendar_group_shares WHERE calendar_id = calendars.id)
OR EXISTS (SELECT 1 FROM calendar_chain_records WHERE calendar_id = calendars.id AND chain = 'grant')
OR EXISTS (SELECT 1 FROM calendar_subscriptions WHERE calendar_id = calendars.id)
OR EXISTS (SELECT 1 FROM suite_group_calendars WHERE calendar_id = calendars.id)
FROM calendars WHERE id = ?`), by.UserID, calendarID).Scan(&own, &others); err != nil {
		return err
	}
	if !own || others {
		return ErrPhoneWriterScope
	}
	return nil
}

// checkPhoneEntry refuses to replace or delete an entry that isn't the person's alone, by what is stored.
func (c *calendarStore) checkPhoneEntry(ctx context.Context, tx *sql.Tx, calendarID, name string, prev existingObjectRow) error {
	if !prev.exists {
		return nil
	}
	if sharedEvent(prev.data) || !ownParts(prev.sealed) || prev.invitationSender != "" || prev.invitationAttendee != "" || prev.invitationRecipient != "" {
		return ErrPhoneWriterScope
	}
	var used bool
	if err := tx.QueryRowContext(ctx, c.q(`SELECT EXISTS (SELECT 1 FROM video_meetings WHERE calendar_id = ? AND name = ?)
OR EXISTS (SELECT 1 FROM bookings WHERE calendar_id = ? AND object_name = ?)`), calendarID, name, calendarID, name).Scan(&used); err != nil {
		return err
	}
	if used {
		return ErrPhoneWriterScope
	}
	return nil
}
