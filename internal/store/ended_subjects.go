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

// subjectEnd is what is kept of the directory's last word about somebody without an account; the zero value
// is nothing.
type subjectEnd struct {
	org              OrgID
	state            int
	revision, signed int64
}

// revivedBy is the end after an activation at at, by the rules of ResumeSSOUser: unchanged if at is older,
// ErrOutOfOrder if at is after the end by its revision or by the second it was signed in, but not by both.
// Nothing changes a final one.
func (e subjectEnd) revivedBy(at DirectoryOrder) (subjectEnd, error) {
	if e.state == subjectFinal {
		return e, nil
	}
	higher, later := at.Revision > e.revision, at.signed() > e.signed
	if at.Replay { // its ID was answered before
		later = later && higher
	}
	if later && at.Revision >= e.revision {
		e.state, e.revision, e.signed = subjectActive, at.Revision, at.signed()
		return e, nil
	}
	if e.state == subjectEnded && (higher || later) {
		return e, ErrOutOfOrder
	}
	return e, nil
}

// EndUnknownSubject keeps that the directory removed somebody who has no account here, so that a first
// sign-in under way makes none (createUser). final is a deletion or an erasure. ErrSubjectExists: they have
// an account by now, and nothing was written. An end older than the activation in force changes nothing, as
// in EndSSOUser. An org that is deleted here gets no row: nobody signs in to it, and its purge may be over.
// The org is the first one named, whatever a later end says.
func (u *userStore) EndUnknownSubject(ctx context.Context, issuer, subject string, org OrgID, final bool, at DirectoryOrder) error {
	if at.Final {
		if err := u.store.pruneSubjectFences(ctx); err != nil {
			return err
		}
	}
	tx, err := u.store.lockedTx(ctx, "user-names") // createUser holds it too
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := u.refuseSubject(ctx, tx, "kysignon", issuer, subject); err != nil {
		return err
	}
	if gone, err := u.subjectOrgGone(ctx, tx, issuer, subject, org); err != nil {
		return err
	} else if gone {
		return tx.Commit()
	}
	kept, err := u.subjectEnd(ctx, tx, issuer, subject)
	if err != nil {
		return err
	}
	next := subjectEnded
	switch {
	case kept.state == subjectFinal && kept.org != "":
		return nil
	case final || kept.state == subjectFinal:
		next = subjectFinal
	case kept.state == subjectActive && at.Revision > 0 && kept.revision > at.Revision && kept.signed >= at.signed():
		return nil
	case kept.state == subjectActive:
		kept.revision = 0 // the end counts, whatever its number
	}
	if _, err := tx.ExecContext(ctx, u.store.rebind(`INSERT INTO sso_ended_subjects (issuer, subject, org_id, state, revision, signed) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (issuer, subject) DO UPDATE SET `+keepSubjectOrg+`, state = excluded.state, revision = excluded.revision, signed = excluded.signed`),
		issuer, subject, org, next, max(kept.revision, at.Revision), max(kept.signed, at.signed())); err != nil {
		return err
	}
	if at.Final { // SCIM may take the end back and make the account while a sign-in is under way
		if err := u.fenceRemoved(ctx, tx, issuer, subject, at); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// subjectOrgGone says that org is deleted here, and forgets what was kept of the subject before its org was
// known: the purge finds that row by its org alone.
func (u *userStore) subjectOrgGone(ctx context.Context, tx *sql.Tx, issuer, subject string, org OrgID) (bool, error) {
	q := `SELECT status FROM orgs WHERE id = ?`
	if u.store.driver == "postgres" {
		q += ` FOR SHARE` // purgeRest updates the row first
	}
	var status string
	if err := tx.QueryRowContext(ctx, u.store.rebind(q), org).Scan(&status); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if status != "deleted" {
		return false, nil
	}
	_, err := tx.ExecContext(ctx, u.store.rebind(`DELETE FROM sso_ended_subjects WHERE issuer = ? AND subject = ? AND org_id IN ('', ?)`), issuer, subject, org)
	return true, err
}

const keepSubjectOrg = `org_id = CASE WHEN sso_ended_subjects.org_id = '' THEN excluded.org_id ELSE sso_ended_subjects.org_id END`

// ReviveUnknownSubject takes an end back that isn't final (revivedBy), if org is the one it is kept for. One
// about somebody who was never removed changes nothing. ErrSubjectExists as for EndUnknownSubject.
func (u *userStore) ReviveUnknownSubject(ctx context.Context, issuer, subject string, org OrgID, at DirectoryOrder) error {
	tx, err := u.store.lockedTx(ctx, "user-names")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := u.refuseSubject(ctx, tx, "kysignon", issuer, subject); err != nil {
		return err
	}
	kept, err := u.subjectEnd(ctx, tx, issuer, subject)
	if err != nil || org == "" || kept.org != "" && kept.org != org {
		return err
	}
	if gone, err := u.subjectOrgGone(ctx, tx, issuer, subject, org); err != nil {
		return err
	} else if gone {
		return tx.Commit()
	}
	now, err := kept.revivedBy(at)
	if err != nil {
		return err
	}
	now.org = org // from here on the purge of the org finds it
	if now == kept {
		return nil
	}
	if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE sso_ended_subjects SET org_id = ?, state = ?, revision = ?, signed = ? WHERE issuer = ? AND subject = ? AND (state <> ? OR state = ?)`),
		now.org, now.state, now.revision, now.signed, issuer, subject, subjectFinal, now.state); err != nil {
		return err
	}
	return tx.Commit()
}

// forgetSubjectEnd deletes what was kept of somebody who gets an account now. ErrSubjectEnded: an erasure
// made it final meanwhile.
func (u *userStore) forgetSubjectEnd(ctx context.Context, tx *sql.Tx, issuer, subject string) error {
	res, err := tx.ExecContext(ctx, u.store.rebind(`DELETE FROM sso_ended_subjects WHERE issuer = ? AND subject = ? AND state <> ?`), issuer, subject, subjectFinal)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	if kept, err := u.subjectEnd(ctx, tx, issuer, subject); err != nil || kept.state != subjectFinal {
		return err
	}
	return ErrSubjectEnded
}

// newAccount is on whose word createUser makes an account: a sign-in's or an administrator's, or the
// directory's, which takes an end back that isn't final. With at it does so in order; SCIM, which says how
// somebody is now, has none.
type newAccount struct {
	directory bool
	at        *DirectoryOrder
}

// admit is what will be kept of user's subject once the account is made; ErrSubjectEnded if it may not be.
func (n newAccount) admit(kept subjectEnd, user *User) (subjectEnd, error) {
	switch {
	case kept.state == subjectFinal, kept.state == subjectEnded && user.Status == "active" && !n.directory:
		return kept, ErrSubjectEnded
	case user.Status != "active" || !n.directory:
		return kept, nil
	case n.at == nil:
		kept.state = subjectActive
		return kept, nil
	}
	now, err := kept.revivedBy(*n.at)
	if err == nil && now.state == subjectEnded {
		err = ErrOutOfOrder
	}
	return now, err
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

// subjectEnd reads what is kept about a subject.
func (u *userStore) subjectEnd(ctx context.Context, tx *sql.Tx, issuer, subject string) (kept subjectEnd, err error) {
	err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT org_id, state, revision, signed FROM sso_ended_subjects WHERE issuer = ? AND subject = ?`), issuer, subject).Scan(&kept.org, &kept.state, &kept.revision, &kept.signed)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return kept, err
}
