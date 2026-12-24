package sso

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// KySignOnClient receives KyIdentity's signed directory webhooks. Sign-in is Provider's.
type KySignOnClient struct {
	config config.SSOConfig
	store  store.Store
	// BeforeDelete runs after deactivation and before DeleteUser (e.g. closing video meetings).
	BeforeDelete func(ctx context.Context, userID string) error
}

func NewKySignOnClient(cfg config.SSOConfig, st store.Store) *KySignOnClient {
	return &KySignOnClient{config: cfg, store: st}
}

// KySignOnSyncPayload defines the schema received during automatic directory replication webhooks.
type KySignOnSyncPayload struct {
	Event       string `json:"event"` // "user.created", "user.updated", "user.deactivated", "user.deleted"
	ID          string `json:"id"`
	Username    string `json:"username"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Status      string `json:"status"`
	Timestamp   int64  `json:"timestamp"`
}

// ErrWebhookRefused is a delivery HandleSyncWebhook did not accept: its signature or body.
// Any other error is this server's, so the delivery may be sent again.
var ErrWebhookRefused = errors.New("webhook refused")

// ErrWebhookCredential is a configured secret no delivery can be checked with.
var ErrWebhookCredential = errors.New("webhook credential unusable")

// HandleSyncWebhook processes inbound HMAC-SHA256 signed user updates from KySignOn server.
func (k *KySignOnClient) HandleSyncWebhook(ctx context.Context, body []byte, signature string) error {
	if len(k.config.KySignOnHMACSecret) < crypto.MinHMACKeyBytes {
		return fmt.Errorf("%w: webhook HMAC secret must contain at least %d bytes", ErrWebhookCredential, crypto.MinHMACKeyBytes)
	}

	if !crypto.VerifyHMACSHA256(body, k.config.KySignOnHMACSecret, signature) {
		return fmt.Errorf("%w: invalid webhook signature", ErrWebhookRefused)
	}

	var payload KySignOnSyncPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("%w: invalid json payload: %w", ErrWebhookRefused, err)
	}
	if payload.Timestamp == 0 || time.Since(time.Unix(payload.Timestamp, 0)).Abs() > 5*time.Minute {
		return fmt.Errorf("%w: webhook timestamp is missing or expired", ErrWebhookRefused)
	}
	if payload.ID == "" {
		return fmt.Errorf("%w: webhook user id is missing", ErrWebhookRefused)
	}
	// Only accounts bound to KyIdentity are its directory's: under any other binding a stale
	// secret would create or re-activate rows another provider's login could adopt.
	bound, err := Bound(ctx, k.store.Settings())
	if err != nil {
		return err
	}
	if kind, _, _ := strings.Cut(bound, " "); kind != KindKyIdentity {
		log.Printf("[SSO] directory webhook %q ignored: sign-in is not bound to KyIdentity", payload.Event)
		return nil
	}

	err = k.applySync(ctx, bound, payload)
	if errors.Is(err, store.ErrSubjectExists) { // a first sign-in made the account meanwhile: apply it to that
		err = k.applySync(ctx, bound, payload)
	}
	return err
}

func (k *KySignOnClient) applySync(ctx context.Context, bound string, payload KySignOnSyncPayload) error {
	// The webhook only takes access away: it never sets an existing row active, so neither a stale
	// secret nor a write racing BindSignIn can restore a row the binding disabled. Every write is
	// column-scoped; the whole-row UpdateUser is never called here.
	users := k.store.Users()
	// A row of another binding (or none) is not this directory's: whatever the event, it is left
	// alone, and a create for its sub makes no second row.
	existing, err := k.findUser(ctx, payload.ID)
	if err == nil && existing.SSOIssuer != bound {
		log.Printf("[SSO] directory webhook %q for user %s ignored: the account belongs to another sign-in binding", payload.Event, existing.ID)
		return nil
	}
	order := store.DirectoryOrder{Revision: payload.Timestamp, Signed: time.Unix(payload.Timestamp, 0)}
	switch payload.Event {
	case "user.created", "user.updated":
		if errors.Is(err, store.ErrNotFound) {
			status := "active"
			if payload.Status != "" && payload.Status != "active" {
				status = "inactive"
			}
			err := users.CreateDirectoryUser(ctx, &store.User{
				ID:          fmt.Sprintf("usr_%s", crypto.RandomHex(12)),
				Username:    payload.Username,
				Email:       payload.Email,
				DisplayName: payload.DisplayName,
				Role:        "user",
				Status:      status,
				SSOProvider: "kysignon",
				SSOSubject:  payload.ID,
				SSOIssuer:   bound,
			}, &order)
			if errors.Is(err, store.ErrSubjectEnded) { // deleted: no later event makes an account
				return nil
			}
			return err
		}
		if err != nil {
			return err
		}
		// The admin grant comes from the `roles` claim at login and SCIM `roles`, never from
		// this webhook. It cannot see app roles, so an admin re-proves the role at the next
		// sign-in: their grants end here, before the profile write.
		deactivate := payload.Status != "" && payload.Status != "active"
		if deactivate || existing.Role == "admin" {
			if err := users.RevokeSSOUser(ctx, existing.ID, deactivate); err != nil {
				return err
			}
		}
		// SCIM owns a SCIM-provisioned user's profile.
		if existing.SSOProvider == "scim" {
			return nil
		}
		if err := users.UpdateKySignOnProfile(ctx, existing.ID, payload.DisplayName, payload.Email); !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return nil // deleted: the account goes with the deletion's next delivery

	case "user.deactivated", "user.deleted":
		if errors.Is(err, store.ErrNotFound) { // a first sign-in may be under way
			return users.EndUnknownSubject(ctx, bound, payload.ID, store.DefaultOrg, payload.Event == "user.deleted", order)
		}
		if err != nil {
			return err
		}
		// Deleting a user deletes their personal calendars; for a SCIM-owned user that is
		// SCIM's decision, so the webhook only takes their access away.
		if payload.Event == "user.deleted" && existing.SSOProvider != "scim" {
			if err := users.RevokeErasedSSOUser(ctx, existing.ID); err != nil { // no sign-in under way makes it anew
				return err
			}
			if k.BeforeDelete != nil {
				if err := k.BeforeDelete(ctx, existing.ID); err != nil {
					return err
				}
			}
			return users.DeleteUser(ctx, existing.ID)
		}
		return users.RevokeSSOUser(ctx, existing.ID, true)
	}

	return nil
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
