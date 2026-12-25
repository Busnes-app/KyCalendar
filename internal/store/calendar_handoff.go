package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"errors"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/kycalendar/internal/crypto"
)

type CalendarHandoff struct {
	keyringhandoff.Binding
	Delivered bool `json:"delivered"`
	// ExportOnly: the session only reads for an export. Its key is for opening what is there, so
	// Delivered, which allows a first setup, is never set with it.
	ExportOnly bool `json:"export_only,omitempty"`
}

func (s *sessionStore) insertCalendarHandoff(ctx context.Context, tx *sql.Tx, sessionID string, b *CalendarHandoff) error {
	_, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO calendar_handoff
(session_id, org_id, subject, issuer, redirect_uri, code, nonce, public_key, expected, delivered, expires_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`), sessionID, b.OrgID, b.UserID, b.Issuer, b.RedirectURI, b.Code, b.Nonce, b.KeyringPK, b.HandoffExpected, b.Delivered, time.Now().Add(keyringhandoff.BindingTTL).UnixMilli())
	return err
}

// ClaimCalendarHandoff atomically consumes the callback and records a nonce only for
// the first setup of a delivered account. It never persists the derived capability.
func (s *sessionStore) ClaimCalendarHandoff(ctx context.Context, org OrgID, userID, sessionID string, now time.Time) (*CalendarHandoff, string, error) {
	tx, err := s.store.beginTx(ctx)
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()
	var b CalendarHandoff
	b.ClientID = "kycalendar"
	err = tx.QueryRowContext(ctx, s.store.rebind(`DELETE FROM calendar_handoff
WHERE session_id = ? AND org_id = ? AND expires_ms > ?
AND EXISTS (SELECT 1 FROM sessions sess JOIN users u ON sess.user_id=u.id
WHERE sess.token_hash=? AND u.org_id=? AND u.id=? AND u.sso_subject=calendar_handoff.subject AND u.status='active'
AND sess.expires_at > ? AND sess.hard_expires_at > ?)
RETURNING org_id, subject, issuer, redirect_uri, code, nonce, public_key, expected, delivered,
(SELECT export_only FROM sessions WHERE token_hash = calendar_handoff.session_id)`),
		sessionID, org, now.UnixMilli(), sessionID, org, userID, now.UTC(), now.UTC()).Scan(&b.OrgID, &b.UserID, &b.Issuer, &b.RedirectURI, &b.Code, &b.Nonce, &b.KeyringPK, &b.HandoffExpected, &b.Delivered, &b.ExportOnly)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	var capNonce string
	if b.HandoffExpected && b.Delivered && !b.ExportOnly {
		capNonce = crypto.RandomHex(32)
		res, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO calendar_initial_key_setup
(session_id, public_key, code, cap_nonce, expires_ms)
SELECT ?, ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM account_keys WHERE user_id=?)
AND NOT EXISTS (SELECT 1 FROM account_chain_records WHERE user_id=?)
AND NOT EXISTS (SELECT 1 FROM key_slots WHERE user_id=?)
AND NOT EXISTS (SELECT 1 FROM calendars WHERE owner_kind='user' AND owner_id=?)`), sessionID, b.KeyringPK, b.Code, capNonce, now.Add(keyringhandoff.BindingTTL).UnixMilli(), userID, userID, userID, userID)
		if err != nil {
			return nil, "", err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, "", err
		}
		if n == 0 {
			capNonce = ""
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	return &b, capNonce, nil
}

// EnrollmentCapability derives the one-time capability from a session-bound allowance.
func EnrollmentCapability(secret, nonce, org, subject, session, pk, code string) ([]byte, error) {
	input, err := keyringhandoff.MarshalTranscript("kycalendar/initial-setup-cap/v1", nonce, org, subject, session, pk, code)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(input)
	return mac.Sum(nil), nil
}
