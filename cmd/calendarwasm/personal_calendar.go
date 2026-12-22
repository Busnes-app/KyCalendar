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
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

func createPersonalCalendar(in [][]byte) (any, error) {
	var req struct {
		ID, Name, Component, Binding string
		Feed                         bool
	}
	a := &activeAccount
	if a.Account == "" || json.Unmarshal(in[0], &req) != nil || req.ID == "" || len(req.ID) > 64 || strings.TrimSpace(req.Name) == "" ||
		(req.Component != "VEVENT" && req.Component != "VTODO") {
		return nil, errInput
	}
	if binding, err := hex.DecodeString(req.Binding); err != nil || len(binding) != 32 {
		return nil, errInput
	}
	account, err := contentkey.KeyPairFromSeed(a.AccountSeed)
	if err != nil {
		return nil, err
	}
	signer, err := hybridsig.FromSeeds(a.signerSeeds[:32], a.signerSeeds[32:])
	if err != nil {
		return nil, err
	}
	dev := &contentkey.VerifiedDevice{Org: a.Org, Account: a.Account, AccountVer: a.AccountVersion, AccountKey: account, ClientKind: contentkey.ClientWebKeyring, DeviceID: webDeviceID, DeviceSign: signer}
	plan, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{Dev: dev, Owner: a.Account, CalendarID: req.ID, Dir: a.Directory})
	if err != nil || len(plan.Wraps) != 1 || plan.Wraps[0].TargetID != a.Account || plan.Wraps[0].TargetKind != "account" {
		return nil, errInput
	}
	description := ""
	if req.Feed {
		description = clientcore.FeedMarker
	}
	meta, err := plan.CalendarKey.SealCalendarMeta(a.Org, req.Name, description)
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
	msg := contentkey.DeviceProofMessage(a.Org, a.Account, webDeviceID, "POST", "/api/e2ee/v1/calendars", req.Binding, ts, nonce)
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
