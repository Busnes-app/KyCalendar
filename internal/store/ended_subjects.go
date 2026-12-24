package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ErrSubjectEnded: the directory removed this person before they had an account here, so none is made.
var ErrSubjectEnded = errors.New("store: the directory removed this person")

// ErrSubjectExists: this person has an account by now, made meanwhile. The caller finds it and goes on with it.
var ErrSubjectExists = fmt.Errorf("store: the person has an account already: %w", ErrAlreadyExists)

// The states of a row in sso_ended_subjects, in the order an end may raise them.
const (
	subjectActive = iota // an activation took the end back; the row stays, so that a late copy of the end finds it
	subjectEnded
	subjectFinal // deleted or erased: nothing takes it back
)

// EndUnknownSubject keeps that the directory removed somebody who has no account here, so that a first
// sign-in under way makes none (createUser). final is a deletion or an erasure. ErrSubjectExists: they have
// an account by now, and nothing was written. An end older than the activation in force changes nothing, as
// in EndSSOUser. An org that is deleted here gets no row: nobody signs in to it, and its purge may be over.
func (u *userStore) EndUnknownSubject(ctx context.Context, issuer, subject string, org OrgID, final bool, at DirectoryOrder) error {
	tx, err := u.store.lockedTx(ctx, "user-names") // createUser holds it too
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := u.refuseSubject(ctx, tx, "kysignon", issuer, subject); err != nil {
		return err
	}
	q := `SELECT status FROM orgs WHERE id = ?`
	if u.store.driver == "postgres" {
		q += ` FOR SHARE` // purgeRest updates the row first
	}
	var status string
	if err := tx.QueryRowContext(ctx, u.store.rebind(q), org).Scan(&status); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if status == "deleted" {
		return nil
	}
	state, revision, signed, err := u.subjectEnd(ctx, tx, issuer, subject)
	if err != nil {
		return err
	}
	next := subjectEnded
	switch {
	case final || state == subjectFinal:
		next = subjectFinal
	case state == subjectActive && revision > at.Revision && signed >= at.signed():
		return nil
	case state == subjectActive:
		revision = 0 // the end counts, whatever its number
	}
	if _, err := tx.ExecContext(ctx, u.store.rebind(`INSERT INTO sso_ended_subjects (issuer, subject, org_id, state, revision, signed) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (issuer, subject) DO UPDATE SET org_id = excluded.org_id, state = excluded.state, revision = excluded.revision, signed = excluded.signed`),
		issuer, subject, org, next, max(revision, at.Revision), max(signed, at.signed())); err != nil {
		return err
	}
	return tx.Commit()
}

// ReviveUnknownSubject takes an end back that isn't final, by the rules of ResumeSSOUser: ErrOutOfOrder if
// at is after the end by its revision or by the second it was signed in, but not by both. An older one, and
// one about somebody who was never removed, changes nothing. ErrSubjectExists as for EndUnknownSubject.
func (u *userStore) ReviveUnknownSubject(ctx context.Context, issuer, subject string, at DirectoryOrder) error {
	tx, err := u.store.lockedTx(ctx, "user-names")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := u.refuseSubject(ctx, tx, "kysignon", issuer, subject); err != nil {
		return err
	}
	state, revision, signed, err := u.subjectEnd(ctx, tx, issuer, subject)
	if err != nil || state == subjectFinal {
		return err
	}
	higher, later := at.Revision > revision, at.signed() > signed
	if at.Replay { // its ID was answered before
		later = later && higher
	}
	if !later || at.Revision < revision {
		if state == subjectEnded && (higher || later) {
			return ErrOutOfOrder
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE sso_ended_subjects SET state = ?, revision = ?, signed = ? WHERE issuer = ? AND subject = ?`),
		subjectActive, at.Revision, at.signed(), issuer, subject); err != nil {
		return err
	}
	return tx.Commit()
}

// refuseSubject is ErrSubjectExists when the person has an account. The caller holds the user-names lock, as
// everything that makes an account does, so one person never gets two. A generic OIDC account is never the
// person SCIM or KyIdentity means by the same ID (sso.AccountProviders).
func (u *userStore) refuseSubject(ctx context.Context, tx *sql.Tx, provider, issuer, subject string) error {
	var accounts int
	if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT COUNT(*) FROM users WHERE sso_provider <> 'local' AND (sso_provider = 'oidc') = (? = 'oidc') AND sso_issuer = ? AND sso_subject = ?`), provider, issuer, subject).Scan(&accounts); err != nil {
		return err
	}
	if accounts > 0 {
		return ErrSubjectExists
	}
	return nil
}

// subjectEnd is what is kept of the directory's last word about a subject; all zero for nothing.
func (u *userStore) subjectEnd(ctx context.Context, tx *sql.Tx, issuer, subject string) (state int, revision, signed int64, err error) {
	err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT state, revision, signed FROM sso_ended_subjects WHERE issuer = ? AND subject = ?`), issuer, subject).Scan(&state, &revision, &signed)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return state, revision, signed, err
}
