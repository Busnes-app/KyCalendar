//go:build js && wasm

package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"

	"github.com/Busnes-app/kycalendar/internal/calpart"
	"github.com/Busnes-app/kycalendar/internal/clientitip"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

const testCell, pat = "eu-central-1", "pat@partner.example"

// arrivals is the test key KyPost signs what arrives with, its version 9 in the pins.
var arrivals = func() *hybridsig.PrivateKey {
	a, b := sha256.Sum256([]byte("test-only kypost arrival key A")), sha256.Sum256([]byte("test-only kypost arrival key B"))
	k, err := hybridsig.FromSeeds(a[:], b[:])
	if err != nil {
		panic(err)
	}
	return k
}()

// pinKyPost pins test keys for testCell, and returns what opens mail sealed to it.
func pinKyPost(t *testing.T) func(wireMessage, contentkey.KyPostMail) (ics, record string) {
	t.Helper()
	a, b := sha256.Sum256([]byte("test-only kypost release key A")), sha256.Sum256([]byte("test-only kypost release key B"))
	rel, err := hybridsig.FromSeeds(a[:], b[:])
	if err != nil {
		t.Fatal(err)
	}
	key, err := contentkey.NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	at := func(d time.Duration) []byte { return []byte(fmt.Sprint(time.Now().Add(d).Unix())) }
	record := func(typ, version string, public []byte) []string {
		rec, err := contentkey.NewRecord(typ, testCell, []byte(version), public, at(-time.Hour), at(24*time.Hour*30))
		if err != nil {
			t.Fatal(err)
		}
		if err := rec.Sign(contentkey.SignerRef{Kind: contentkey.SignerKyPostRelease, ID: "test-release-1"}, rel); err != nil {
			t.Fatal(err)
		}
		return []string{base64.StdEncoding.EncodeToString(rec.Encode())}
	}
	pins, err := contentkey.ParseKyPostPins(mustJSON(t, map[string]any{"format": contentkey.KyPostPinFormat, "cells": map[string]any{testCell: map[string]any{
		"release_keys": map[string]string{"test-release-1": base64.StdEncoding.EncodeToString(rel.Public().Bytes())},
		"sending_keys": record(contentkey.TypeKyPostKey, "7", key.PublicKey()),
		"arrival_keys": record(contentkey.TypeKyPostArrivalKey, "9", arrivals.Public().Bytes())}}}))
	if err != nil {
		t.Fatal(err)
	}
	before := releasePins
	releasePins = func() *contentkey.KyPostPins { return pins }
	t.Cleanup(func() { releasePins = before })
	return func(m wireMessage, f contentkey.KyPostMail) (string, string) {
		t.Helper()
		f.Cell, f.KeyVersion, f.Class, f.Expires, f.Method, f.MessageID = m.KyPost.Cell, m.KyPost.KeyVersion, m.KyPost.Class, m.KyPost.Expires, m.Method, m.MessageID
		priv, err := xwing.FromSeed(key.Seed())
		if err != nil {
			t.Fatal(err)
		}
		body, err := xwing.Open(priv, []byte("kycalendar/e2ee/v3/kypost-mail"), f.AAD(), m.Sealed)
		if err != nil {
			t.Fatalf("KyPost can't open it: %v", err)
		}
		n := binary.BigEndian.Uint32(body)
		return string(body[4 : 4+n]), string(body[8+n:])
	}
}

// mailed puts a message into g's inbox as KyPost and the server do.
func (g *guest) mailed(object, method, from, proof string) {
	g.t.Helper()
	o, code := calpart.Parse(g.t.Context(), []byte(object), method)
	if code != calpart.None {
		g.t.Fatalf("%s: %s", code, object)
	}
	sk, code := o.Skeleton(g.t.Context())
	if code != calpart.None {
		g.t.Fatal(code)
	}
	rec, err := contentkey.DecodeRecord(g.m.batch.Bundle)
	if err != nil {
		g.t.Fatal(err)
	}
	head, _ := contentkey.VerifyBundles("org-a", g.m.id, []contentkey.Record{rec}).Head()
	key := head.Field("inbox public key")
	g.n++
	in := inboxItem{ID: fmt.Sprintf("%s-%d", g.m.id, g.n), Method: method, Skeleton: string(sk), MailFrom: from, Proof: proof, MessageID: fmt.Sprintf("kypost-inbound-%d", g.n),
		InboxKeyVersion: head.FieldInt("inbox key version"), InboxKeyHash: contentkey.KyPostKeyHash(key), CreatedAt: time.Now()}
	if in.Sealed, err = contentkey.SealKyPostInbound(key, contentkey.KyPostInbound{Cell: testCell, Org: "org-a", Account: g.m.id, From: from, Method: method, EventID: in.MessageID,
		InboxKeyVersion: in.InboxKeyVersion, InboxKeyHash: in.InboxKeyHash, Proof: proof}, []byte(object)); err != nil {
		g.t.Fatal(err)
	}
	g.inbox = append(g.inbox, in)
}

// signed has KyPost sign g's newest message.
func (g *guest) signed() {
	g.t.Helper()
	in := &g.inbox[len(g.inbox)-1]
	at := uint64(in.CreatedAt.Unix())
	sig, err := contentkey.SignKyPostArrival(arrivals, contentkey.KyPostArrival{KyPostInbound: contentkey.KyPostInbound{Cell: testCell, Org: "org-a", Account: g.m.id, From: in.MailFrom,
		Method: in.Method, EventID: in.MessageID, InboxKeyVersion: in.InboxKeyVersion, InboxKeyHash: in.InboxKeyHash, Proof: in.Proof}, KeyVersion: 9, Mailbox: g.m.id + "@example.test", ArrivedAt: at}, in.Sealed)
	if err != nil {
		g.t.Fatal(err)
	}
	if err := json.Unmarshal(mustJSON(g.t, map[string]any{"signed": map[string]any{"key_version": 9, "mailbox": g.m.id + "@example.test", "arrived_at": at, "signature": sig}}), in); err != nil {
		g.t.Fatal(err)
	}
}

func (g *guest) guestAt(address string) map[string]any {
	g.t.Helper()
	for _, v := range g.meeting()["guests"].([]any) {
		if m := v.(map[string]any); m["address"] == address {
			return m
		}
	}
	g.t.Fatalf("no guest %s", address)
	return nil
}

// Alice invites somebody outside, and their answers come back by mail.
func TestAnswersByMailInTheModule(t *testing.T) {
	defer wipeAccount()
	open := pinKyPost(t)
	w := newTown(t, "alice")
	alice := w.people["alice"]
	r := guestRequest{Fields: lunchAt(9, "SECRET lunch"), Guests: []string{pat}, Outside: []string{pat}, Cell: testCell}
	var seen struct{ Mail []clientitip.MailPreview }
	if err := json.Unmarshal(mustJSON(t, alice.try(saveGuests, r)), &seen); err != nil || len(seen.Mail) != 1 {
		t.Fatalf("the mail to look at: %v", err)
	}
	r.Approved = seen.Mail
	elsewhere := r
	if elsewhere.Cell = "us-east-2"; alice.try(saveGuests, elsewhere)["problem"] != "mail_off" {
		t.Fatal("mail to a cell without a pinned key")
	}
	sent := alice.do(saveGuests, r, 0)
	if len(sent.Messages) != 1 {
		t.Fatalf("messages: %+v", sent.Messages)
	}
	ics, _ := open(sent.Messages[0], contentkey.KyPostMail{Org: "org-a", SenderAccount: "alice", Sender: "alice@example.test", Recipient: pat})
	if !strings.Contains(ics, "SECRET lunch") || !strings.Contains(ics, "ATTENDEE;PARTSTAT=NEEDS-ACTION") {
		t.Fatalf("the mail:\n%s", ics)
	}
	reply := func(partstat, proof string) {
		alice.mailed("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nMETHOD:REPLY\r\nBEGIN:VEVENT\r\nUID:"+lunch+"\r\nDTSTAMP:"+time.Now().UTC().Format("20060102T150405Z")+
			"\r\nSEQUENCE:0\r\nORGANIZER:mailto:alice@example.test\r\nATTENDEE;PARTSTAT="+partstat+":mailto:"+pat+"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", "REPLY", pat, proof)
	}
	reply("ACCEPTED", contentkey.ProofSender)
	is(t, "an answer", alice.try(openInboxItem, alice.newest(guestRequest{Cell: testCell})),
		map[string]any{"kind": "answer", "trust": "mail", "mailFrom": pat, "guest": pat, "answer": "ACCEPTED", "outcome": "offered", "current": true})
	invited := alice.guestAt(pat)
	for _, r := range []guestRequest{{Auto: true}, {}} { // whatever is said about its sender
		r.Cell = testCell
		if out := alice.try(fileInboxItem, alice.newest(r)); out["ask"] != true || !reflect.DeepEqual(alice.guestAt(pat), invited) {
			t.Fatalf("filed without a decision: %v %v", out, alice.guestAt(pat))
		}
	}
	body := alice.do(fileInboxItem, alice.newest(guestRequest{Unconfirmed: true, Cell: testCell}), 0)
	if !body.GuestsUnchanged || len(body.Messages) != 0 || len(alice.inbox) != 0 {
		t.Fatalf("filed: %+v", body)
	}
	if g := alice.guestAt(pat); g["answer"] != "ACCEPTED" || g["answer_by"] != skeleton.AnswerOrganizer || g["told"] != skeleton.ToldOutside {
		t.Fatalf("the guest: %v", g)
	}
	time.Sleep(1100 * time.Millisecond) // DTSTAMP has whole seconds
	reply("DECLINED", contentkey.ProofProvider)
	alice.do(fileInboxItem, alice.newest(guestRequest{Unconfirmed: true, Cell: testCell}), 0)
	if g := alice.guestAt(pat); g["answer"] != "DECLINED" || g["answer_by"] != skeleton.AnswerOrganizer || g["earlier"] != "ACCEPTED" {
		t.Fatalf("accepted by hand: %v", g)
	}
	if body := alice.do(setGuestAnswer, guestRequest{To: []string{pat}, Answer: "TENTATIVE"}, 0); !body.GuestsUnchanged {
		t.Fatalf("set by hand: %+v", body)
	}
	if g := alice.guestAt(pat); g["answer"] != "TENTATIVE" {
		t.Fatalf("set by hand: %v", g)
	}
	time.Sleep(2100 * time.Millisecond) // later than what she set
	reply("ACCEPTED", contentkey.ProofSender)
	alice.signed()
	if body := alice.do(fileInboxItem, alice.newest(guestRequest{Auto: true, Cell: testCell}), 0); !body.GuestsUnchanged || len(body.Messages) != 0 {
		t.Fatalf("a signed answer: %+v", body)
	}
	if g := alice.guestAt(pat); g["answer"] != "ACCEPTED" || g["answer_by"] != skeleton.AnswerMail {
		t.Fatalf("filed by itself: %v", g)
	}
	// An answer to somebody else, passed on by a guest who knows the UID.
	alice.mailed("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REPLY\r\nBEGIN:VEVENT\r\nUID:"+lunch+"\r\nDTSTAMP:20301201T090000Z\r\nORGANIZER:mailto:zoe@example.org\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:"+
		pat+"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", "REPLY", pat, contentkey.ProofSender)
	if out := alice.try(fileInboxItem, alice.newest(guestRequest{Unconfirmed: true, Cell: testCell})); out["beside"] != true {
		t.Fatalf("somebody else's answer: %v", out)
	}
}

// Somebody outside invites alice. Nothing is filed before she decides, and her answer goes back by mail.
func TestInvitationByMailInTheModule(t *testing.T) {
	defer wipeAccount()
	open := pinKyPost(t)
	w := newTown(t, "alice")
	alice := w.people["alice"]
	mail := func(method, start, proof string, seq int) {
		alice.mailed(fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nMETHOD:%s\r\nBEGIN:VEVENT\r\nUID:%s\r\nDTSTAMP:20261201T09000%dZ\r\nSEQUENCE:%d\r\nDTSTART:%s\r\nDTEND:20301210T120000Z\r\nSUMMARY:SECRET demo\r\nORGANIZER:mailto:%s\r\nATTENDEE:mailto:alice@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
			method, lunch, seq, seq, start, pat), method, pat, proof)
	}
	in := func(r guestRequest) guestRequest { r.Cell = testCell; return alice.newest(r) }
	mail("CANCEL", "20301210T090000Z", contentkey.ProofSender, 1)
	out := alice.try(openInboxItem, in(guestRequest{}))
	if ev, _ := out["event"].(map[string]any); out["outcome"] != "cancel" || ev == nil || strings.Contains(string(mustJSON(t, out)), "SECRET") {
		t.Fatalf("a cancellation of an event nobody has here: %v", out)
	}
	alice.inbox = nil
	mail("REQUEST", "20301210T090000Z", contentkey.ProofSender, 0)
	is(t, "the invitation", alice.try(openInboxItem, in(guestRequest{})), map[string]any{"kind": "invitation", "trust": "mail", "mailFrom": pat, "organizer": pat, "outcome": "new", "answerable": true})
	if out := alice.try(fileInboxItem, in(guestRequest{Auto: true})); out["ask"] != true {
		t.Fatalf("filed by itself: %v", out)
	}
	body := alice.do(fileInboxItem, in(guestRequest{Unconfirmed: true, Answer: "ACCEPTED", Outside: []string{pat}}), 0)
	if len(body.Messages) != 1 {
		t.Fatalf("the answer: %+v", body)
	}
	ics, _ := open(body.Messages[0], contentkey.KyPostMail{Org: "org-a", SenderAccount: "alice", Sender: "alice@example.test", Recipient: pat})
	if !strings.Contains(ics, "METHOD:REPLY") || !strings.Contains(ics, "PARTSTAT=ACCEPTED") {
		t.Fatalf("the answer:\n%s", ics)
	}
	is(t, "the filed event", alice.meeting(), map[string]any{"by_mail": true, "answerable": true, "mine": false})
	asks := func(what, outcome string) {
		t.Helper()
		is(t, what, alice.try(openInboxItem, in(guestRequest{})), map[string]any{"outcome": outcome})
		before := string(mustJSON(t, alice.view()))
		for _, r := range []guestRequest{{Auto: true}, {}} {
			if out := alice.try(fileInboxItem, in(r)); out["ask"] != true || string(mustJSON(t, alice.view())) != before {
				t.Fatalf("%s, filed without a decision: %v", what, out)
			}
		}
	}
	mail("REQUEST", "20301210T100000Z", contentkey.ProofSender, 1)
	asks("a change", "update")
	alice.do(fileInboxItem, in(guestRequest{Unconfirmed: true}), 0)
	if s := string(mustJSON(t, alice.view())); !strings.Contains(s, "T10:00") || strings.Contains(s, "T09:00") {
		t.Fatalf("the change: %v", s)
	}
	mail("CANCEL", "20301210T100000Z", contentkey.ProofSender, 2)
	asks("a cancellation", "cancel")
	alice.do(fileInboxItem, in(guestRequest{Unconfirmed: true}), 0)
	if alice.meeting()["ended"] != true {
		t.Fatal("the cancellation left the event as it was")
	}
}

// KyPost keeps no record of an invitation that nobody proved, so it would refuse the answer: none is sent.
func TestInvitationNobodyProved(t *testing.T) {
	defer wipeAccount()
	pinKyPost(t)
	alice := newTown(t, "alice").people["alice"]
	alice.mailed("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:"+lunch+"\r\nDTSTAMP:20261201T090000Z\r\nDTSTART:20301210T090000Z\r\nDTEND:20301210T100000Z\r\nSUMMARY:SECRET\r\nORGANIZER:mailto:"+
		pat+"\r\nATTENDEE:mailto:alice@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", "REQUEST", pat, contentkey.ProofProvider)
	r := guestRequest{Unconfirmed: true, Answer: "ACCEPTED", Outside: []string{pat}, Cell: testCell}
	if out := alice.try(fileInboxItem, alice.newest(r)); out["problem"] != "no_record" {
		t.Fatalf("an answer KyPost would refuse: %v", out)
	}
	alice.do(fileInboxItem, alice.newest(guestRequest{Unconfirmed: true, Cell: testCell}), 0)
	is(t, "the filed event", alice.meeting(), map[string]any{"by_mail": true, "answerable": false})
	if out := alice.try(answerGuests, r); out["problem"] != "no_record" {
		t.Fatalf("an answer KyPost would refuse, later: %v", out)
	}
	r.Quiet = true
	alice.do(answerGuests, r, 0)
	is(t, "for themselves", alice.meeting(), map[string]any{"answer": "ACCEPTED"})
}

// A cancellation KyPost signed for crosses the event out, or one date, by itself, and one click takes that back.
func TestSignedCancellationInTheModule(t *testing.T) {
	defer wipeAccount()
	pinKyPost(t)
	alice := newTown(t, "alice").people["alice"]
	const date = "20301217T090000Z"
	mail := func(method, line string, seq int) {
		alice.mailed(fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nMETHOD:%s\r\nBEGIN:VEVENT\r\nUID:%s\r\nDTSTAMP:20261201T09000%dZ\r\nSEQUENCE:%d\r\n%s\r\nSUMMARY:SECRET demo\r\nORGANIZER:mailto:%s\r\nATTENDEE:mailto:alice@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
			method, lunch, seq, seq, line, pat), method, pat, contentkey.ProofSender)
		alice.signed()
	}
	const series = "DTSTART:20301210T090000Z\r\nDTEND:20301210T100000Z\r\nRRULE:FREQ=WEEKLY;COUNT=3"
	in := func(r guestRequest) guestRequest { r.Cell = testCell; return alice.newest(r) }
	own := func() map[string]any {
		all, _ := alice.view()["overrides"].(map[string]any)
		one, _ := all[date].(map[string]any)
		return one
	}

	mail("REQUEST", series, 0)
	if out := alice.try(fileInboxItem, in(guestRequest{Auto: true})); out["ask"] != true {
		t.Fatalf("an invitation filed by itself: %v", out)
	}
	alice.do(fileInboxItem, in(guestRequest{Unconfirmed: true}), 0)

	mail("CANCEL", "RECURRENCE-ID:20301217T090000Z\r\nDTSTART:20301217T090000Z", 1)
	is(t, "one date", alice.try(openInboxItem, in(guestRequest{})), map[string]any{"outcome": "cancel", "date": date})
	alice.do(fileInboxItem, in(guestRequest{Auto: true}), 0)
	if m := alice.meeting(); own()["cancelled"] != true || own()["title"] != "SECRET demo" || m["ended"] != false || m["undo"] != nil || !reflect.DeepEqual(m["undo_dates"], []any{date}) {
		t.Fatalf("one date crossed out: %v %v", own(), m)
	}
	if out := alice.try(answerGuests, guestRequest{Answer: "ACCEPTED", Quiet: true, Date: date, Cell: testCell}); out["problem"] != "event_ended" {
		t.Fatalf("an answer for it: %v", out)
	}
	if out := alice.try(answerGuests, guestRequest{Undo: true, Answer: "ACCEPTED", Cell: testCell}); out["body"] != nil {
		t.Fatalf("both at once: %v", out)
	}
	if body := alice.do(answerGuests, guestRequest{Undo: true, Date: date, Cell: testCell}, 0); len(body.Messages) != 0 {
		t.Fatalf("somebody was told: %+v", body)
	}
	if m := alice.meeting(); own() != nil || m["undo_dates"] != nil {
		t.Fatalf("taken back: %v %v", own(), m)
	}

	mail("CANCEL", series, 2)
	alice.do(fileInboxItem, in(guestRequest{Auto: true}), 0)
	is(t, "all of it", alice.meeting(), map[string]any{"ended": true, "undo": true, "mark": false})
	alice.do(answerGuests, guestRequest{Undo: true, Cell: testCell}, 0)
	is(t, "all of it, taken back", alice.meeting(), map[string]any{"ended": false, "undo": nil})
	mail("CANCEL", series, 2)
	if out := alice.try(fileInboxItem, in(guestRequest{Auto: true})); out["drop"] != true {
		t.Fatalf("the same once more: %v", out)
	}
}
