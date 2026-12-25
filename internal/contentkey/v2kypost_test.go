package contentkey

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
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

// EE10: external mail sealed to KyPost binds the cell, org, sender, recipient, method, message ID,
// key version and expiry (KyPost's docs/calendar-sealed-send-v2.md, section 2); changing any of
// them fails to open, and a payload outside the contract's shape is never sealed.
func TestV2KyPostMailAAD(t *testing.T) {
	kp, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x61}, 32))
	const id = "q0Zx9Lm2Hc7TbWkP4rVn8A"
	m := KyPostMail{Cell: tCell, Org: tOrg, SenderAccount: "alice", Sender: "alice@acme.example", Recipient: "pat@partner.example",
		Class: ClassOutside, Method: "REQUEST", MessageID: id, Expires: 1797000000}
	key := KyPostKey{Version: 7, PublicKey: kp.PublicKey(), NotAfter: 1}
	got, ct, err := SealKyPostMail(m, key, []byte("BEGIN:VCALENDAR"), true)
	if err != nil || got.KeyVersion != 7 {
		t.Fatalf("seal: %v", err)
	}
	if !bytes.Equal(got.AAD(), bindB(s("2"), s(tCell), s(tOrg), s("alice"), s("alice@acme.example"), s("pat@partner.example"), s("outside"), s("REQUEST"),
		s(id), u(7), u(1797000000))) {
		t.Fatal("AAD layout")
	}
	open := func(m KyPostMail) error {
		pt, err := xwing.Open(kp.priv, s2b(infoKyPostMail), m.AAD(), ct)
		if err == nil && !bytes.Equal(pt, bindB(s("BEGIN:VCALENDAR"), s("changed"))) {
			t.Errorf("plaintext %q", pt)
		}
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
		"expires": func(m *KyPostMail) { m.Expires++ }, "class": func(m *KyPostMail) { m.Class = ClassKrotri },
	} {
		c := got
		f(&c)
		if open(c) == nil {
			t.Errorf("changing %s still opens", name)
		}
	}
	for name, f := range map[string]func(*KyPostMail){
		"no sender account": func(m *KyPostMail) { m.SenderAccount = "" },
		"mailto sender":     func(m *KyPostMail) { m.Sender = "mailto:alice@acme.example" },
		"upper recipient":   func(m *KyPostMail) { m.Recipient = "Pat@partner.example" },
		"no expiry":         func(m *KyPostMail) { m.Expires = 0 },
		"short message ID":  func(m *KyPostMail) { m.MessageID = "msg-1" },
		"padded message ID": func(m *KyPostMail) { m.MessageID = id + "==" },
		"long message ID":   func(m *KyPostMail) { m.MessageID = strings.Repeat("A", 65) },
		"method":            func(m *KyPostMail) { m.Method = "COUNTER" },
		"no class":          func(m *KyPostMail) { m.Class = "" },
		"guest elsewhere":   func(m *KyPostMail) { m.Class = ClassKrotri },
	} {
		c := m
		f(&c)
		if _, _, err := SealKyPostMail(c, key, nil, false); err == nil {
			t.Errorf("%s: sealed", name)
		}
	}
	if _, _, err := SealKyPostMail(m, key, make([]byte, MaxKyPostObject+1), false); err == nil {
		t.Error("sealed an object KyPost refuses")
	}
	if _, ct, err := SealKyPostMail(m, key, make([]byte, MaxKyPostObject), true); err != nil || len(ct) > MaxKyPostSealed {
		t.Errorf("the largest object: %d bytes, %v", len(ct), err)
	}
	m.Method = "CANCEL"
	if _, _, err := SealKyPostMail(m, key, nil, true); err == nil {
		t.Error("a cancellation sealed as a change")
	}
}

// KyPost's contract, section 4b: an inbound invitation KyPost sealed to the inbox key opens only
// with that key and only under the fields KyPost bound.
func TestV2KyPostInbound(t *testing.T) {
	inbox, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x62}, 32))
	other, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x63}, 32))
	in := KyPostInbound{Cell: tCell, Org: tOrg, Account: "bob", From: "pat@partner.example", Method: "REPLY",
		EventID: "kypost-inbound-1", InboxKeyVersion: 4, InboxKeyHash: KyPostKeyHash(inbox.PublicKey()), Proof: ProofSender}
	if !bytes.Equal(in.AAD(), bindB(s("2"), s(tCell), s(tOrg), s("bob"), s("pat@partner.example"), s("REPLY"), s("kypost-inbound-1"), u(4), s(in.InboxKeyHash), s("sender"))) {
		t.Fatal("AAD layout")
	}
	ct, err := SealKyPostInbound(inbox.PublicKey(), in, []byte("BEGIN:VCALENDAR"))
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := OpenKyPostInbound(inbox, in, ct); err != nil || string(pt) != "BEGIN:VCALENDAR" {
		t.Fatalf("open: %v", err)
	}
	if _, err := OpenKyPostInbound(other, in, ct); err == nil {
		t.Fatal("opens with another key")
	}
	for name, f := range map[string]func(*KyPostInbound){
		"cell": func(m *KyPostInbound) { m.Cell = "x" }, "org": func(m *KyPostInbound) { m.Org = "x" },
		"account": func(m *KyPostInbound) { m.Account = "x" }, "from": func(m *KyPostInbound) { m.From = "x" },
		"event ID": func(m *KyPostInbound) { m.EventID = "x" }, "version": func(m *KyPostInbound) { m.InboxKeyVersion = 5 },
		"method": func(m *KyPostInbound) { m.Method = "REQUEST" }, "key hash": func(m *KyPostInbound) { m.InboxKeyHash = "x" },
		"proof": func(m *KyPostInbound) { m.Proof = ProofProvider },
	} {
		c := in
		f(&c)
		if _, err := OpenKyPostInbound(inbox, c, ct); err == nil {
			t.Errorf("changing %s still opens", name)
		}
	}
}

// The payload and the hand-over in the examples shared with KyPost open with this package's own fields,
// info and layout, so what one side seals the other opens.
func TestV2KyPostSharedExamples(t *testing.T) {
	raw, err := os.ReadFile("../clientitip/testdata/calendar-sealed-send-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Payload struct {
			Seed []byte
			Body struct {
				Cell, From, Recipient, Class, Method string
				Org                                  string `json:"org_id"`
				Account                              string `json:"sender_account"`
				MessageID                            string `json:"message_id"`
				KeyVersion                           uint64 `json:"key_version"`
				Expires                              uint64
				Sealed                               []byte
			}
		}
		Inbound struct {
			Seed     []byte
			InboxKey struct {
				Cell, Account string
				Key           []byte `json:"inbox_key"`
			} `json:"inbox_key"`
			EventID string `json:"event_id"`
			Body    struct {
				Org                 string `json:"org_id"`
				From, Method, Proof string
				Version             uint64 `json:"inbox_key_version"`
				Hash                string `json:"inbox_key_hash"`
				Sealed              []byte
			}
		}
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	p, b := file.Payload, file.Payload.Body
	kp, err := KeyPairFromSeed(p.Seed)
	if err != nil {
		t.Fatal(err)
	}
	m := KyPostMail{Cell: b.Cell, Org: b.Org, SenderAccount: b.Account, Sender: b.From, Recipient: b.Recipient, Class: b.Class,
		Method: b.Method, MessageID: b.MessageID, KeyVersion: b.KeyVersion, Expires: b.Expires}
	if pt, err := xwing.Open(kp.priv, s2b(infoKyPostMail), m.AAD(), b.Sealed); err != nil || !bytes.Contains(pt, []byte("BEGIN:VCALENDAR")) {
		t.Fatalf("the payload: %v", err)
	}
	in, ib := file.Inbound, file.Inbound.Body
	if kp, err = KeyPairFromSeed(in.Seed); err != nil {
		t.Fatal(err)
	}
	f := KyPostInbound{Cell: in.InboxKey.Cell, Org: ib.Org, Account: in.InboxKey.Account, From: ib.From, Method: ib.Method, EventID: in.EventID,
		InboxKeyVersion: ib.Version, InboxKeyHash: KyPostKeyHash(in.InboxKey.Key), Proof: ib.Proof}
	if f.InboxKeyHash != ib.Hash || !bytes.Equal(kp.PublicKey(), in.InboxKey.Key) {
		t.Fatal("the inbox key's hash")
	}
	if ics, err := OpenKyPostInbound(kp, f, ib.Sealed); err != nil || !bytes.HasPrefix(ics, []byte("BEGIN:VCALENDAR")) {
		t.Fatalf("the hand-over: %v", err)
	}
}
