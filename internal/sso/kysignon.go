package sso

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// KySignOnClient applies KyIdentity's directory messages on a single-tenant install that was set up by
// hand. The API checks the signature and reads the body; sign-in is Provider's.
type KySignOnClient struct {
	store store.Store
	// BeforeDelete runs after deactivation and before DeleteUser (e.g. closing video meetings).
	BeforeDelete func(ctx context.Context, userID string) error
}

func NewKySignOnClient(st store.Store) *KySignOnClient {
	return &KySignOnClient{store: st}
}

// DirectoryEvent is one checked directory message about one person.
type DirectoryEvent struct {
	Type    string // "user.created", "user.updated", "user.deactivated", "user.deleted", "user.erased", "user.mfa_reset"
	Subject string
	Active  bool // read for created and updated only
	Paused  bool // not Active only because this app is switched off
	// A message without a Username carries no profile.
	Username, Email, DisplayName string
	Order                        store.DirectoryOrder
	At                           time.Time // when it happened at KyIdentity, zero if it doesn't say
}

// ApplyDirectory applies ev. Only accounts bound to KyIdentity are its directory's: under any other
// binding a stale secret would create rows another provider's login could adopt, so ev is ignored.
func (k *KySignOnClient) ApplyDirectory(ctx context.Context, ev DirectoryEvent) error {
	bound, err := Bound(ctx, k.store.Settings())
	if err != nil {
		return err
	}
	if kind, _, _ := strings.Cut(bound, " "); kind != KindKyIdentity {
		log.Printf("[SSO] directory webhook %q ignored: sign-in is not bound to KyIdentity", ev.Type)
		return nil
	}

	err = k.apply(ctx, bound, ev)
	if errors.Is(err, store.ErrSubjectExists) { // a first sign-in made the account meanwhile: apply it to that
		err = k.apply(ctx, bound, ev)
	}
	if errors.Is(err, store.ErrBindingChanged) { // the message was for the old one: sending it again helps nobody
		log.Printf("[SSO] directory webhook %q ignored: the sign-in binding changed meanwhile", ev.Type)
		return nil
	}
	return err
}

func (k *KySignOnClient) apply(ctx context.Context, bound string, ev DirectoryEvent) error {
	// It only takes access away, or lifts a pause of its own: it never sets an inactive row active, so neither
	// a stale secret nor a write racing BindSignIn can restore a row the binding disabled. Every write is
	// column-scoped; the whole-row UpdateUser is never called here.
	users := k.store.Users()
	// A row of another binding (or none) is not this directory's: whatever the event, it is left
	// alone, and a create for its sub makes no second row.
	existing, err := k.findUser(ctx, ev.Subject)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	unknown := err != nil
	if !unknown && existing.SSOIssuer != bound {
		log.Printf("[SSO] directory webhook %q for user %s ignored: the account belongs to another sign-in binding", ev.Type, existing.ID)
		return nil
	}
	account := users.BoundTo(bound) // it may be another binding's by the time of the write
	deleted := ev.Type == "user.deleted" || ev.Type == "user.erased"
	removal := deleted || ev.Type == "user.deactivated" || (ev.Type != "user.mfa_reset" && !ev.Active)
	ev.Order.Final = true
	switch {
	case ev.Type == "user.mfa_reset":
		if unknown {
			return nil
		}
		return ignoreMissing(account.EndSSOSignIns(ctx, existing.ID, ev.At))
	case unknown && removal: // a first sign-in may be under way
		return users.EndUnknownSubject(ctx, bound, ev.Subject, store.DefaultOrg, deleted, ev.Order)
	case unknown:
		err := users.CreateDirectoryUser(ctx, &store.User{
			ID:          fmt.Sprintf("usr_%s", crypto.RandomHex(12)),
			Username:    ev.Username,
			Email:       ev.Email,
			DisplayName: ev.DisplayName,
			Role:        "user",
			Status:      "active",
			SSOProvider: "kysignon",
			SSOSubject:  ev.Subject,
			SSOIssuer:   bound,
		}, &ev.Order)
		if errors.Is(err, store.ErrSubjectEnded) { // deleted: no later event makes an account
			return nil
		}
		return err
	case ev.Type == "user.erased" || deleted && existing.SSOProvider != "scim":
		// Deleting a user deletes their personal calendars. For a SCIM-owned user that is SCIM's decision,
		// so user.deleted only takes their access away; user.erased asks for their data to go, whoever owns them.
		// From RevokeErasedSSOUser on no sign-in under way makes the account anew, and none is reattached to
		// another binding: the rest of the deletion needs no second look.
		if err := account.RevokeErasedSSOUser(ctx, existing.ID); err != nil {
			return ignoreMissing(err)
		}
		if k.BeforeDelete != nil {
			if err := k.BeforeDelete(ctx, existing.ID); err != nil {
				return err
			}
		}
		return users.DeleteUser(ctx, existing.ID)
	case removal && ev.Paused:
		err = account.PauseSSOUser(ctx, existing.ID, ev.Order)
	case removal:
		err = account.EndSSOUser(ctx, existing.ID, ev.Order)
	default:
		// The admin grant comes from the `roles` claim at login and SCIM `roles`, never from
		// this webhook. It cannot see app roles, so an admin re-proves the role at the next
		// sign-in: their grants end here, before the profile write.
		if existing.Role == "admin" {
			err = account.RevokeSSOUser(ctx, existing.ID, false)
		}
		if err == nil {
			err = account.ResumeSSOUser(ctx, existing.ID, ev.Order)
		}
	}
	// ErrNotFound: something newer was applied, or the account goes with its deletion's next delivery.
	// SCIM owns a SCIM-provisioned user's profile.
	if err != nil || ev.Username == "" || existing.SSOProvider == "scim" {
		return ignoreMissing(err)
	}
	return ignoreMissing(account.UpdateKySignOnProfile(ctx, existing.ID, ev.DisplayName, ev.Email, ev.Order.Revision))
}

func ignoreMissing(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// findUser resolves a directory ID to the local user. KyIdentity's SCIM externalId is the same
// ID, so a SCIM-provisioned user is found too.
func (k *KySignOnClient) findUser(ctx context.Context, id string) (*store.User, error) {
	u, err := k.store.Users().GetUserBySSO(ctx, "kysignon", id)
	if errors.Is(err, store.ErrNotFound) {
		return k.store.Users().GetUserBySSO(ctx, "scim", id)
	}
	return u, err
}
