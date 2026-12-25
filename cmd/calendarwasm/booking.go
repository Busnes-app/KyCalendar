//go:build js && wasm

package main

import (
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/Busnes-app/kycalendar/internal/booking"
	"github.com/Busnes-app/kycalendar/internal/clientbooking"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// releasePins is the only source of KyPost keys: the release pins, never a server. Tests replace it.
var releasePins = contentkey.ReleaseKyPostPins

// sendingKeys are the keys of a cell. One with no pin has none, and hosted booking fails closed. Tests
// replace it with a test key.
var sendingKeys = func(cell string, now time.Time) []contentkey.KyPostKey {
	return releasePins().SendingKeys(cell, now)
}

var unavailable = map[string]any{"unavailable": true}

// bookingPrepare seals the visitor's name and note in the browser (EE14). It returns the hold
// body for the server and the manage link, which the visitor sees and which travels only inside
// sealed payloads: KyPost's mail and the host's event.
func bookingPrepare(in [][]byte) (any, error) {
	var req struct {
		Seal              booking.Seal
		Start             time.Time
		DurationMinutes   int
		Email, Name, Note string
	}
	if json.Unmarshal(in[0], &req) != nil || req.DurationMinutes <= 0 || req.DurationMinutes > 24*60 {
		return nil, errInput
	}
	now := time.Now()
	keys := sendingKeys(req.Seal.Cell, now)
	if len(keys) == 0 {
		return unavailable, nil
	}
	hold, sec, err := clientbooking.Prepare(req.Seal, keys[0], req.Start, time.Duration(req.DurationMinutes)*time.Minute, req.Email, req.Name, req.Note, now)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(hold)
	if err != nil {
		return nil, err
	}
	return map[string]any{"hold": string(body), "link": sec.Link}, nil
}

// bookingRemail opens the booker copy with the link's copy key and seals the mail payload again
// for a reschedule or cancel. Only the ciphertext goes back to the server.
func bookingRemail(in [][]byte) (any, error) {
	var req struct {
		Org, Cell, Link string
		Copy            []byte
	}
	if json.Unmarshal(in[0], &req) != nil {
		return nil, errInput
	}
	keys := sendingKeys(req.Cell, time.Now())
	if len(keys) == 0 {
		return unavailable, nil
	}
	mail, err := clientbooking.Remail(req.Org, req.Link, req.Copy, keys[0])
	if err != nil {
		return nil, err
	}
	// Base64 as the server's JSON expects; syscall/js can't pass a Go byte slice.
	return map[string]any{"mail": base64.StdEncoding.EncodeToString(mail), "mail_key_version": keys[0].Version}, nil
}
