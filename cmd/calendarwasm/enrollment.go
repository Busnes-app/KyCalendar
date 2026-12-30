//go:build js && wasm

package main

import (
	"bytes"
	"encoding/json"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

type enrollmentContext struct {
	Org, Account, Email, Subject, Code, PK string
	CalendarID, TaskListID                 string
}

// enrollmentIdentity is the fingerprint of the enrollment identity (always version 1), which the
// page puts into the keyring payload before sealing it.
func enrollmentIdentity(in [][]byte) (any, error) {
	if len(in[0]) != 64 {
		return nil, errInput
	}
	identity, err := hybridsig.FromSeeds(in[0][:32], in[0][32:])
	if err != nil {
		return nil, err
	}
	return copyOut(clientcore.IdentityFingerprint(1, identity.Public().Bytes())), nil
}

func enrollmentRequest(in [][]byte) (any, error) {
	var ctx enrollmentContext
	if json.Unmarshal(in[0], &ctx) != nil || len(in[2]) != 64 {
		return nil, errInput
	}
	slot, device, signer, err := clientcore.BrowserKeys(in[1])
	if err != nil {
		return nil, err
	}
	identity, err := hybridsig.FromSeeds(in[2][:32], in[2][32:])
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(clientcore.PinnedIdentity(in[1]), clientcore.IdentityFingerprint(1, identity.Public().Bytes())) {
		return nil, errInput
	}
	batch, err := contentkey.BuildWebEnrollment(contentkey.WebEnrollmentInput{
		Org: ctx.Org, Account: ctx.Account, Email: ctx.Email, CalendarID: ctx.CalendarID, TaskListID: ctx.TaskListID,
		Device:     contentkey.Device{ID: webDeviceID, Kind: contentkey.ClientWebKeyring, XWing: device.PublicKey(), Signing: signer.Public().Bytes()},
		SlotPublic: slot.PublicKey(), Wrapped: in[3],
	}, identity)
	if err != nil {
		return nil, err
	}
	proof, err := batch.SignCommitment(identity, in[4], ctx.Org, ctx.Subject, ctx.Code, ctx.PK)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(struct {
		Batch *contentkey.WebEnrollment `json:"batch"`
		contentkey.EnrollmentCommitment
	}{batch, proof})
	if err != nil {
		return nil, err
	}
	return copyOut(body), nil
}

// The served and sealed forms are the client core's; the page builds them as JSON.
type (
	accountSnapshot  = clientcore.AccountSnapshot
	pinSnapshot      = clientcore.PinSnapshot
	personalSnapshot = clientcore.CollectionSnapshot
	contactChains    = clientcore.ContactChains
	personalItem     = clientcore.PersonalItem
	workerKeyWire    = clientcore.WorkerKey
)

// webDeviceID is the hosted account's signing device.
const webDeviceID = clientcore.WebDeviceID

// unlockedAccount is the page's one open account: the client core's read state, and the signing
// seeds the browser's writes need. Wiping the session clears both synchronously.
type unlockedAccount struct {
	clientcore.UnlockedAccount
	signerSeeds []byte
}

var activeAccount unlockedAccount

func wipeAccount() {
	clear(activeAccount.signerSeeds)
	activeAccount.Wipe()
	activeAccount = unlockedAccount{}
	clear(importChecked)
	exporting = nil
}

func unlockAccount(in [][]byte) (any, error) {
	wipeAccount()
	account, err := clientcore.Unlock(in[0], in[1])
	if err != nil {
		return nil, err
	}
	activeAccount = unlockedAccount{UnlockedAccount: *account, signerSeeds: bytes.Clone(in[1][65:129])}
	head, _ := account.Directory[account.Account].Bundles.Head()
	return map[string]any{"safetyNumber": account.SafetyNumber, "defaultCalendarID": account.DefaultCalendarID,
		"email": string(head.Field("email"))}, nil
}

func personalMetadata(in [][]byte) (any, error) {
	var row personalSnapshot
	if json.Unmarshal(in[0], &row) != nil {
		return nil, errInput
	}
	collection, err := activeAccount.OpenCollection(row.ForName())
	if err != nil {
		return nil, err
	}
	defer collection.Wipe()
	if collection.Owner != activeAccount.Account {
		return nil, errInput // never listed as the user's own (sharedMetadata)
	}
	name, err := collection.Name()
	if err != nil {
		return nil, err
	}
	return withGrant(collection, map[string]any{"name": name, "due": collection.Due, "unfinished": collection.Due || collection.Waiting, "version": float64(collection.Key.Version())}), nil
}

// sharedMetadata opens a calendar somebody else shares with this account: its name, and the
// owner's address as this account accepted it, and whether the owner's signed grant lets it write.
func sharedMetadata(in [][]byte) (any, error) {
	var row personalSnapshot
	if json.Unmarshal(in[0], &row) != nil {
		return nil, errInput
	}
	collection, err := activeAccount.OpenCollection(row.ForName())
	if err != nil {
		return nil, err
	}
	defer collection.Wipe()
	if collection.Owner == activeAccount.Account {
		return nil, errInput
	}
	name, err := collection.Name()
	if err != nil {
		return nil, err
	}
	return withGrant(collection, map[string]any{"name": name, "owner": clientcore.PinnedAddress(activeAccount.Pins, collection.Owner), "writable": collection.Writable(),
		"due": collection.Due && collection.Role != "reader", "version": float64(collection.Key.Version())}), nil
}

// grantHead answers the newest verified grant record of a served calendar that didn't open, else null.
func grantHead(in [][]byte) (any, error) {
	var row personalSnapshot
	if json.Unmarshal(in[0], &row) != nil {
		return nil, errInput
	}
	mark, err := activeAccount.ServedHead(row)
	if err != nil || mark == nil {
		return nil, err
	}
	return grantMark(mark), nil
}

// withGrant adds the calendar's newest grant record to what the page is told of it, if it has one.
func withGrant(c *clientcore.Collection, out map[string]any) map[string]any {
	if c.Granted != nil {
		out["grant"] = grantMark(c.Granted)
	}
	return out
}
