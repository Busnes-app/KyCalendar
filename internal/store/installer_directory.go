package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Busnes-app/ky-primitives/applysetup"
	"strconv"
	"time"
)

// ErrDirectoryRefused is an event ApplyInstallerDirectory can never apply as sent. Any other error is
// this server's, so the event may be sent again.
var ErrDirectoryRefused = errors.New("directory event refused")

func refuseDirectory(why string) error { return fmt.Errorf("%w: %s", ErrDirectoryRefused, why) }

// ErrDirectoryState is this server's own record for the event, its configuration, an identity's
// binding or account or the last event applied, missing, unreadable or changed here. The event is
// not at fault: once the record is repaired it applies as sent.
var ErrDirectoryState = errors.New("retained directory state unreadable")

func directoryState(why string) error { return fmt.Errorf("%w: %s", ErrDirectoryState, why) }

// ApplyInstallerDirectory receives authenticated, narrowed directory desired state.
// An inactive user.* update whose reason is ReasonOrgNotActive pauses an active account and revokes
// nothing. It updates only an owned subject and preserves role, local credentials and calendar content.
// A user.mfa_reset with at, KyIdentity's time of it, spares newer sign-ins (EndSSOSignIns).
// Taking access away needs that subject alone; giving it also needs the role setup assigned.
func (s *SQLStore) ApplyInstallerDirectory(ctx context.Context, issuer, subject, event, version, digest string, active, administrator bool, reason string, at time.Time) error {
	revision, err := strconv.ParseUint(version, 10, 64)
	if err != nil || revision == 0 || strconv.FormatUint(revision, 10) != version {
		return refuseDirectory("invalid directory revision")
	}
	rawConfig, e := s.Settings().GetSetting(ctx, InstallerConfigKey)
	var config applysetup.Common
	if e != nil && !errors.Is(e, ErrNotFound) {
		return e
	}
	if e != nil || applysetup.DecodeRaw([]byte(rawConfig), &config) != nil || config.SSO == nil || config.SSO.IssuerURL != issuer {
		return directoryState("configuration")
	}
	managed, _, err := s.InstallerIdentity(ctx, issuer, subject)
	if err != nil && !errors.Is(err, ErrNotFound) { // an account that is gone is settled below
		return err
	}
	if !managed {
		return directoryState("configuration")
	}
	hash := sha256.Sum256([]byte(issuer + "\x00" + subject))
	key := "installer.user." + hex.EncodeToString(hash[:])
	value, err := s.Settings().GetSetting(ctx, key)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err != nil {
		// An account of this identity was assigned once: its record is lost, not the event wrong.
		var accounts int
		if err := s.db.QueryRowContext(ctx, s.rebind("SELECT COUNT(*) FROM users WHERE sso_provider=? AND sso_subject=? AND sso_issuer=?"), "kysignon", subject, "kyidentity "+issuer).Scan(&accounts); err != nil {
			return err
		}
		if accounts > 0 {
			return directoryState("identity binding")
		}
		return refuseDirectory("directory identity is not assigned")
	}
	var owned installerIdentity
	if json.Unmarshal([]byte(value), &owned) != nil || owned.Issuer != issuer || owned.Subject != subject {
		return directoryState("identity binding")
	}
	status, pause := "inactive", false
	switch event {
	case "user.created", "user.updated", "user.mfa_reset":
		if active && (owned.Role != "admin" || administrator) {
			status = "active"
		}
		pause = !active && reason == ReasonOrgNotActive
	case "user.deactivated", "user.deleted":
	default:
		return refuseDirectory("unsupported directory event")
	}
	tx, err := s.lockedTx(ctx, "local-admins")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stateKey := "installer.directory." + hex.EncodeToString(hash[:])
	var prior string
	err = tx.QueryRowContext(ctx, s.rebind("SELECT value FROM server_settings WHERE key=?"), stateKey).Scan(&prior)
	if err == nil {
		var prev struct {
			Revision uint64
			Digest   string
		}
		if json.Unmarshal([]byte(prior), &prev) != nil || prev.Revision == 0 || prev.Digest == "" {
			return directoryState("last event")
		}
		if prev.Revision > revision {
			return refuseDirectory("stale directory event")
		}
		if prev.Revision == revision {
			if prev.Digest != digest {
				return refuseDirectory("conflicting directory revision")
			}
			return nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	now := time.Now().UTC()
	set := "?"
	if pause {
		set = "CASE WHEN status='active' THEN ? ELSE status END" // access that ended stays ended
		status = AccountPaused
	}
	result, err := tx.ExecContext(ctx, s.rebind("UPDATE users SET status="+set+",updated_at=? WHERE id=? AND sso_provider=? AND sso_subject=? AND sso_issuer=? AND (? <> 'active' OR role=?)"), status, now, owned.UserID, "kysignon", subject, "kyidentity "+issuer, status, owned.Role)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 { // gone, or its sign-in, or the role to give access to, was changed here
		// A removal has nothing left to take from an account that is gone: it is recorded as applied.
		// One that is another sign-in's now, or this person's under another ID, isn't gone.
		var accounts int
		if err := tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(*) FROM users WHERE id=? OR sso_provider=? AND sso_subject=?"), owned.UserID, "kysignon", subject).Scan(&accounts); err != nil {
			return err
		}
		if status == "active" || accounts > 0 {
			return directoryState("assigned account")
		}
	}
	if status == "inactive" || event == "user.mfa_reset" {
		if status == "inactive" {
			at = time.Time{}
		}
		if err = s.revokeGrants(ctx, tx, owned.UserID, at); err != nil {
			return err
		}
	}
	if status == "inactive" {
		if err = s.calendars.closeMeetings(ctx, tx, `user_id = ?`, owned.UserID); err != nil {
			return err
		}
	}
	next, _ := json.Marshal(struct {
		Revision uint64
		Digest   string
	}{revision, digest})
	if _, err = tx.ExecContext(ctx, s.rebind("INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at"), stateKey, string(next), now); err != nil {
		return err
	}
	if err = s.insertAudit(ctx, tx, AuditRecord{UserID: owned.UserID, Action: "installer.directory_applied", Resource: subject, Details: version, CreatedAt: now}); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) InstallerUserAllowed(ctx context.Context, u *User) (bool, error) {
	if u.SSOProvider != "kysignon" {
		return true, nil
	}
	raw, err := s.Settings().GetSetting(ctx, InstallerConfigKey)
	if errors.Is(err, ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var cfg struct {
		SSO struct {
			IssuerURL string `json:"issuerUrl"`
		} `json:"sso"`
	}
	if json.Unmarshal([]byte(raw), &cfg) != nil {
		return false, errors.New("invalid owned issuer")
	}
	hash := sha256.Sum256([]byte(cfg.SSO.IssuerURL + "\x00" + u.SSOSubject))
	value, err := s.Settings().GetSetting(ctx, "installer.user."+hex.EncodeToString(hash[:]))
	if err != nil {
		return false, err
	}
	var owned installerIdentity
	if json.Unmarshal([]byte(value), &owned) != nil || owned.UserID != u.ID || owned.Role != u.Role {
		return false, errors.New("owned identity does not match session")
	}
	_, allowed, err := s.InstallerIdentity(ctx, cfg.SSO.IssuerURL, u.SSOSubject)
	return allowed, err
}
