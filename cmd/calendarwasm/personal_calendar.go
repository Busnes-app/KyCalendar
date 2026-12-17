//go:build js && wasm

package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// feedMarker is the sealed description of a collection its holder made for a subscription. Feed
// parts open only there: the server's subscribed flag alone does not let them in.
const feedMarker = "kycalendar:outside-calendar"

// feedCollection reports whether meta, the collection's sealed metadata, carries feedMarker.
func feedCollection(key *contentkey.CalendarKey, meta []byte) bool {
	_, description, err := key.OpenCalendarMeta(activeAccount.org, meta)
	return err == nil && description == feedMarker
}

func createPersonalCalendar(in [][]byte) (any, error) {
	var req struct {
		ID, Name, Component, Binding string
		Feed                         bool
	}
	a := &activeAccount
	if a.account == "" || json.Unmarshal(in[0], &req) != nil || req.ID == "" || len(req.ID) > 64 || strings.TrimSpace(req.Name) == "" ||
		(req.Component != "VEVENT" && req.Component != "VTODO") {
		return nil, errInput
	}
	if binding, err := hex.DecodeString(req.Binding); err != nil || len(binding) != 32 {
		return nil, errInput
	}
	account, err := contentkey.KeyPairFromSeed(a.accountSeed)
	if err != nil {
		return nil, err
	}
	signer, err := hybridsig.FromSeeds(a.signerSeeds[:32], a.signerSeeds[32:])
	if err != nil {
		return nil, err
	}
	dev := &contentkey.VerifiedDevice{Org: a.org, Account: a.account, AccountVer: a.accountVersion, AccountKey: account, ClientKind: contentkey.ClientWebKeyring, DeviceID: webDeviceID, DeviceSign: signer}
	plan, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{Dev: dev, Owner: a.account, CalendarID: req.ID, Dir: a.directory})
	if err != nil || len(plan.Wraps) != 1 || plan.Wraps[0].TargetID != a.account || plan.Wraps[0].TargetKind != "account" {
		return nil, errInput
	}
	description := ""
	if req.Feed {
		description = feedMarker
	}
	meta, err := plan.CalendarKey.SealCalendarMeta(a.org, req.Name, description)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"id": req.ID, "components": []string{req.Component}, "sealed_metadata": meta, "chain_record": plan.Record.Encode(),
		"wrap_record": plan.Wraps[0].Record.Encode(), "wrapped_seed": plan.Wraps[0].Ciphertext})
	if err != nil {
		return nil, err
	}

	// This binding can sign only the personal collection create operation.
	var n [16]byte
	rand.Read(n[:])
	nonce, ts := base64.RawURLEncoding.EncodeToString(n[:]), time.Now().Unix()
	msg := contentkey.DeviceProofMessage(a.org, a.account, webDeviceID, "POST", "/api/e2ee/v1/calendars", req.Binding, ts, nonce)
	sig, err := signer.Sign(contentkey.DeviceProofLabel, msg)
	if err != nil {
		return nil, err
	}
	proof, err := json.Marshal(map[string]any{"device_id": webDeviceID, "ts": ts, "nonce": nonce, "sig": sig})
	if err != nil {
		return nil, err
	}
	return map[string]any{"body": string(body), "proof": base64.RawURLEncoding.EncodeToString(proof)}, nil
}
