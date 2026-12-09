package contentkey

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/xwing"
)

// EE10, owner 9 Dec: the committed pin file is well-formed and pins no key, so this repository
// ships no production KyPost key; a release drops its own file in with no code change.
func TestV2KyPostPinFile(t *testing.T) {
	p, err := ParseKyPostPins(kypostPinFile)
	if err != nil {
		t.Fatalf("committed kypost-pins.json: %v", err)
	}
	if len(p.cells) != 0 || len(ReleaseKyPostPins().cells) != 0 {
		t.Fatal("the committed pin file pins a cell")
	}
	now := time.Unix(2_000_000_000, 0)
	at := uint64(now.Unix())
	rel := identityKey(t, 30)
	file := func(cells map[string]any) []byte {
		b, _ := json.Marshal(map[string]any{"format": KyPostPinFormat, "cells": cells})
		return b
	}
	cur := kypostRecord(t, tCell, 4, at-100, at+100, "release-1", 30)
	next := kypostRecord(t, tCell, 5, at-10, at+10_000, "release-1", 30)
	good := file(map[string]any{tCell: map[string]any{"release_keys": map[string][]byte{"release-1": rel}, "sending_keys": [][]byte{cur, next}}})
	p, err = ParseKyPostPins(good)
	if err != nil {
		t.Fatal(err)
	}
	// The current and the next key overlap: the newest valid one comes first, and a client one
	// release behind (the next key not yet valid) still sends with the current one.
	if ks := p.SendingKeys(tCell, now); len(ks) != 2 || ks[0].Version != 5 {
		t.Fatalf("current and next: %+v", ks)
	}
	if ks := p.SendingKeys(tCell, now.Add(-50*time.Second)); len(ks) != 1 || ks[0].Version != 4 {
		t.Fatalf("before the next key's not-before: %+v", ks)
	}
	if ks := p.SendingKeys(tCell, now.Add(time.Hour)); len(ks) != 1 || ks[0].Version != 5 {
		t.Fatalf("after the current key's not-after: %+v", ks)
	}
	if ks := p.SendingKeys("eu-central-1", now); len(ks) != 0 {
		t.Fatal("another cell's keys")
	}
	for name, b := range map[string][]byte{
		"another format":    bytes.Replace(good, []byte(KyPostPinFormat), []byte("kycalendar-kypost-pins/2"), 1),
		"an unknown field":  bytes.Replace(good, []byte(`"cells"`), []byte(`"server":1,"cells"`), 1),
		"a bad release key": file(map[string]any{tCell: map[string]any{"release_keys": map[string][]byte{"release-1": []byte("x")}}}),
		"no release key":    file(map[string]any{tCell: map[string]any{"sending_keys": [][]byte{cur}}}),
		"an empty cell":     file(map[string]any{"": map[string]any{"release_keys": map[string][]byte{"release-1": rel}}}),
		"trailing data":     append(bytes.Clone(good), []byte(`{}`)...),
		"not json":          []byte("kypost"),
	} {
		if _, err := ParseKyPostPins(b); !errors.Is(err, ErrKyPostPins) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A sending key in the file signed by a previous sending key is never used.
	sendSigned := file(map[string]any{tCell: map[string]any{"release_keys": map[string][]byte{"release-1": rel},
		"sending_keys": [][]byte{kypostRecord(t, tCell, 6, at-10, at+10, "kypost-key-4", 41)}}})
	if p, err := ParseKyPostPins(sendSigned); err != nil || len(p.SendingKeys(tCell, now)) != 0 {
		t.Fatalf("a key signed by a sending key: %v", err)
	}
}

// EE10: external mail sealed to KyPost binds the cell, org, sender, recipient, method, message ID
// and key version; changing any of them fails to open.
func TestV2KyPostMailAAD(t *testing.T) {
	kp, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x61}, 32))
	m := KyPostMail{Cell: tCell, Org: tOrg, SenderAccount: "alice", Sender: "alice@acme.example", Recipient: "pat@partner.example",
		Method: "REQUEST", MessageID: "msg-1"}
	key := KyPostKey{Version: 7, PublicKey: kp.PublicKey(), NotAfter: 1}
	got, ct, err := SealKyPostMail(m, key, []byte("BEGIN:VCALENDAR"))
	if err != nil || got.KeyVersion != 7 {
		t.Fatalf("seal: %v", err)
	}
	if !bytes.Equal(got.AAD(), bindB(s(tCell), s(tOrg), s("alice"), s("alice@acme.example"), s("pat@partner.example"), s("REQUEST"), s("msg-1"), u(7))) {
		t.Fatal("AAD layout")
	}
	open := func(m KyPostMail) error {
		_, err := xwing.Open(kp.priv, s2b(infoV2KyPostMail), m.AAD(), ct)
		return err
	}
	if open(got) != nil {
		t.Fatal("KyPost can't open")
	}
	for name, f := range map[string]func(*KyPostMail){
		"cell": func(m *KyPostMail) { m.Cell = "x" }, "org": func(m *KyPostMail) { m.Org = "x" },
		"sender account": func(m *KyPostMail) { m.SenderAccount = "x" }, "sender": func(m *KyPostMail) { m.Sender = "x" },
		"recipient": func(m *KyPostMail) { m.Recipient = "x" }, "method": func(m *KyPostMail) { m.Method = "CANCEL" },
		"message ID": func(m *KyPostMail) { m.MessageID = "x" }, "key version": func(m *KyPostMail) { m.KeyVersion = 8 },
	} {
		c := got
		f(&c)
		if open(c) == nil {
			t.Errorf("changing %s still opens", name)
		}
	}
	for name, bad := range map[string]KyPostMail{"no sender": {Cell: tCell, Org: tOrg, Recipient: "p", Method: "REQUEST", MessageID: "m"},
		"no message ID": {Cell: tCell, Org: tOrg, SenderAccount: "a", Sender: "a", Recipient: "p", Method: "REQUEST"}} {
		if _, _, err := SealKyPostMail(bad, key, nil); err == nil {
			t.Errorf("%s: sealed", name)
		}
	}
}
