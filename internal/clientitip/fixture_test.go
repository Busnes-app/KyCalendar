package clientitip

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

const (
	tOrg  = "org_acme"
	tCell = "eu-central-1"
)

var tNow = time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)

// person is one enrolled account with a verified device.
type person struct {
	id, email string
	dev       *contentkey.VerifiedDevice
	res       *contentkey.EnrollResult
	acct      *contentkey.Account
	calChain  *contentkey.KeyChain // the personal calendar's chain, verified with id as owner
}

func enroll(t testing.TB, id, email string, org string, admin bool) *person {
	t.Helper()
	in := contentkey.VerifiedEnrollIn{Org: org, Account: id, Email: email, DeviceID: "dev-" + id, ClientKind: "bridge",
		DeviceSlotID: "slot-dev-" + id, RecoverySlotID: "slot-rec-" + id}
	if admin {
		in.IsOrgAdmin, in.FirstOrgAdmin, in.OrgRootPolicy = true, true, "confirm"
	} else {
		in.PersonalCalendarID, in.DefaultTaskListID = "cal-"+id, "tasks-"+id
	}
	dev, res, err := contentkey.EnrollVerified(in)
	if err != nil {
		t.Fatalf("enroll %s: %v", id, err)
	}
	bc := contentkey.VerifyBundles(org, id, []contentkey.Record{res.Bundle})
	dc := contentkey.VerifyDeviceChain(org, id, bc.Identities, []contentkey.Record{*res.DeviceRecord})
	if len(bc.Heads) != 1 || len(dc.Heads) != 1 {
		t.Fatalf("enroll %s: chains don't verify", id)
	}
	p := &person{id: id, email: email, dev: dev, res: res, acct: &contentkey.Account{Bundles: bc, Devices: dc}}
	return p
}

func directory(ps ...*person) contentkey.Directory {
	d := contentkey.Directory{}
	for _, p := range ps {
		d[p.id] = p.acct
	}
	return d
}

// verifyCalendar verifies p's personal calendar chain (after the directory is complete).
func (p *person) verifyCalendar(t testing.TB, dir contentkey.Directory) *contentkey.KeyChain {
	t.Helper()
	grants := contentkey.VerifyGrants(tOrg, contentkey.Grants{Calendar: "cal-" + p.id, Owner: p.id, Dir: dir}, nil)
	kc := contentkey.VerifyKeyChain(tOrg, contentkey.KeyChainIn{Scope: "calendar", ID: "cal-" + p.id, Owner: p.id, Dir: dir,
		Authority: grants}, []contentkey.Record{p.res.PersonalCalendar.CreateRecord})
	if len(kc.Heads) != 1 {
		t.Fatalf("%s's calendar chain: %v", p.id, kc.Refused)
	}
	return kc
}

// memChains is the reader's verified chain store for FoldPins.
type memChains map[string]map[[32]byte]bool

func (m memChains) Verified(chainID []byte, rec contentkey.Record) bool {
	return m[string(chainID)][rec.Hash()]
}
func (m memChains) IsAncestor([]byte, [32]byte, [32]byte) bool { return false }

// pins builds owner's pin store: contact pins for each contact's bundle, plus extra changes.
func pins(t testing.TB, owner *person, contacts []*person, extra ...contentkey.PinChange) *contentkey.PinState {
	t.Helper()
	chains := memChains{}
	var changes []contentkey.PinChange
	var evs []contentkey.PinEvidence
	for _, c := range contacts {
		b, _ := c.acct.Bundles.Head()
		cid := contentkey.ChainID("bundle", c.id)
		if chains[string(cid)] == nil {
			chains[string(cid)] = map[[32]byte]bool{}
		}
		chains[string(cid)][b.Hash()] = true
		ev := contentkey.HeadEvidence(cid, b)
		evs = append(evs, ev)
		heads, err := contentkey.EncodeHashes(b.Hash())
		if err != nil {
			t.Fatal(err)
		}
		changes = append(changes, contentkey.PinChange{Op: "set", Value: heads, Evidence: [][32]byte{ev.Hash()},
			Key: contentkey.PinKey(contentkey.PinContact, []byte(c.id), []byte(itoa(b.FieldInt("identity key version"))),
				b.Field("identity public key"))})
	}
	changes = append(changes, extra...)
	sortChanges(changes)
	p := &contentkey.PinPayload{Changes: changes, Evidence: evs}
	plain, err := p.Encode()
	if err != nil {
		t.Fatal(err)
	}
	_, ph, err := contentkey.SealPins(owner.dev.AccountKey.PublicKey(), tOrg, owner.id, owner.dev.AccountVer, 1, plain)
	if err != nil {
		t.Fatal(err)
	}
	empty, _ := contentkey.EncodeHashes()
	rec, err := contentkey.NewRecord(contentkey.TypePins, tOrg, []byte(owner.id), []byte("1"), empty, ph[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: owner.id, Version: owner.dev.DeviceID}, owner.dev.DeviceSign); err != nil {
		t.Fatal(err)
	}
	states, refused := contentkey.FoldPins(tOrg, owner.id, []contentkey.PinRecord{{Record: rec, Payload: p, Mode: contentkey.PinFull}}, chains)
	if len(refused) != 0 {
		t.Fatalf("pins refused: %v", refused)
	}
	return states[rec.Hash()]
}

func sortChanges(cs []contentkey.PinChange) {
	for i := 1; i < len(cs); i++ {
		for j := i; j > 0 && bytes.Compare(cs[j].Key, cs[j-1].Key) < 0; j-- {
			cs[j], cs[j-1] = cs[j-1], cs[j]
		}
	}
}

func itoa(n uint64) string { return strconv.FormatUint(n, 10) }

func setPin(ns string, value string, fields ...string) contentkey.PinChange {
	fs := make([][]byte, len(fields))
	for i, f := range fields {
		fs[i] = []byte(f)
	}
	return contentkey.PinChange{Key: contentkey.PinKey(ns, fs...), Op: "set", Value: []byte(value)}
}

// org is a fixture org: an admin with an org root, members, and their verified state.
type org struct {
	admin *person
	root  *contentkey.OrgRoot
	dir   contentkey.Directory
	recs  []contentkey.Record
}

func newOrg(t testing.TB, members ...*person) *org {
	t.Helper()
	adm := enroll(t, "admin", "admin@acme.example", tOrg, true)
	o := &org{admin: adm, dir: directory(append(members, adm)...)}
	o.recs = []contentkey.Record{*adm.res.OrgRootGenesis}
	o.root = contentkey.VerifyOrgRoot(tOrg, o.dir, nil, o.recs)
	if len(o.root.Heads) != 1 {
		t.Fatalf("org root: %v", o.root.Refused)
	}
	return o
}

// setDomains signs a `domains` record with the admin's device.
func (o *org) setDomains(t testing.TB, domains ...string) {
	t.Helper()
	r, err := contentkey.PlanOrgRootDomains(o.admin.dev, o.root, domains)
	if err != nil {
		t.Fatal(err)
	}
	o.recs = append(o.recs, r)
	o.root = contentkey.VerifyOrgRoot(tOrg, o.dir, nil, o.recs)
	if _, bad := o.root.Refused[r.Hash()]; bad {
		t.Fatalf("domains record refused: %v", o.root.Refused[r.Hash()])
	}
}

func (o *org) env(p *person, ps *contentkey.PinState) *Env {
	return &Env{Org: tOrg, Cell: tCell, Account: p.id, Address: "mailto:" + p.email, Device: p.dev, Dir: o.dir, Pins: ps,
		Root: o.root, PlatformDomains: []string{"krotrimail.com"}, KyPost: &contentkey.KyPostPins{}, Now: func() time.Time { return tNow }}
}

// testKyPost is a test release: a test release-signing key and current and next sending keys
// with overlapping not-after. Never a production key.
type testKyPost struct {
	pins            *contentkey.KyPostPins
	current, next   *contentkey.KeyPair
	releasePublic   []byte
	currentV, nextV uint64
	signs           *hybridsig.PrivateKey // arrivals, as version 7
}

func newTestKyPost(t testing.TB, cell string, now time.Time) *testKyPost {
	t.Helper()
	a, b := sha256.Sum256([]byte("test-only kypost release key A")), sha256.Sum256([]byte("test-only kypost release key B"))
	rel, err := hybridsig.FromSeeds(a[:], b[:])
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := contentkey.NewKeyPair()
	nxt, _ := contentkey.NewKeyPair()
	at := uint64(now.Unix())
	signs, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	record := func(typ string, v uint64, public []byte, nb, na uint64) []byte {
		r, err := contentkey.NewRecord(typ, cell, []byte(itoa(v)), public, u64(nb), u64(na))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Sign(contentkey.SignerRef{Kind: contentkey.SignerKyPostRelease, ID: "test-release-1"}, rel); err != nil {
			t.Fatal(err)
		}
		return r.Encode()
	}
	rec := func(v uint64, k *contentkey.KeyPair, nb, na uint64) []byte {
		return record(contentkey.TypeKyPostKey, v, k.PublicKey(), nb, na)
	}
	file := map[string]any{"format": contentkey.KyPostPinFormat, "cells": map[string]any{cell: map[string]any{
		"release_keys": map[string]string{"test-release-1": base64.StdEncoding.EncodeToString(rel.Public().Bytes())},
		"sending_keys": []string{base64.StdEncoding.EncodeToString(rec(1, cur, at-3600, at+3600)),
			base64.StdEncoding.EncodeToString(rec(2, nxt, at-60, at+30*86400))},
		"arrival_keys": []string{base64.StdEncoding.EncodeToString(record(contentkey.TypeKyPostArrivalKey, 7, signs.Public().Bytes(), at-3600, at+30*86400))},
	}}}
	js, _ := json.Marshal(file)
	p, err := contentkey.ParseKyPostPins(js)
	if err != nil {
		t.Fatal(err)
	}
	return &testKyPost{pins: p, current: cur, next: nxt, releasePublic: rel.Public().Bytes(), currentV: 1, nextV: 2, signs: signs}
}

func u64(n uint64) []byte { return []byte(itoa(n)) }
