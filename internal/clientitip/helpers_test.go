package clientitip

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

const marker = "MARKER-7f3a Quarterly layoffs"

// event is an organizer's object: one VEVENT with a marker SUMMARY and DESCRIPTION.
func event(organizer, uid string, seq int, desc string, attendees ...string) []byte {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\n")
	fmt.Fprintf(&b, "UID:%s\r\nDTSTAMP:20261201T080000Z\r\nDTSTART:20261210T090000Z\r\nDTEND:20261210T100000Z\r\n", uid)
	fmt.Fprintf(&b, "SEQUENCE:%d\r\nSUMMARY:%s\r\nDESCRIPTION:%s\r\nORGANIZER;CN=Org:mailto:%s\r\n", seq, marker, desc, organizer)
	for _, a := range attendees {
		fmt.Fprintf(&b, "ATTENDEE;CN=Guest;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:%s\r\n", a)
	}
	b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	return []byte(b.String())
}

func inbound(m Message) Inbound {
	return Inbound{Record: m.Record, Sealed: m.Sealed, Skeleton: m.Skeleton}
}

func only(t *testing.T, p *Plan, to string) Message {
	t.Helper()
	var out []Message
	for _, m := range p.Messages {
		if m.To.Address == "mailto:"+to {
			out = append(out, m)
		}
	}
	if len(out) != 1 {
		t.Fatalf("want one message to %s, got %d (plan: %d messages, refused %v)", to, len(out), len(p.Messages), p.Refused)
	}
	return out[0]
}

func to(p *Plan, addr string) []Message {
	var out []Message
	for _, m := range p.Messages {
		if m.To.Address == "mailto:"+addr {
			out = append(out, m)
		}
	}
	return out
}

func mustPlan(t *testing.T, e *Env, ed Edit) *Plan {
	t.Helper()
	p, err := e.PlanEdit(ed)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// noMarker fails if the marker title is anywhere in a planned message's stored fields.
func noMarker(t *testing.T, ms ...Message) {
	t.Helper()
	for _, m := range ms {
		for _, b := range [][]byte{m.Skeleton, m.Record, m.Sealed, []byte(m.MessageID)} {
			if bytes.Contains(b, []byte("MARKER-7f3a")) || bytes.Contains(b, []byte("layoffs")) {
				t.Fatalf("message to %s carries the marker", m.To.Address)
			}
		}
	}
}

// resign replaces a record's signature (or strips it with key nil).
func resign(t *testing.T, rec []byte, ref contentkey.SignerRef, key *hybridsig.PrivateKey) []byte {
	t.Helper()
	r, err := contentkey.DecodeRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	r.Sigs = nil
	if key != nil {
		if err := r.Sign(ref, key); err != nil {
			t.Fatal(err)
		}
	}
	return r.Encode()
}

func devRef(p *person) contentkey.SignerRef {
	return contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: p.id, Version: p.dev.DeviceID}
}

// addPhone adds a second verified device to p through the SAS-gated device link, and updates
// p's verified chains in place so every directory holding p sees it.
func (p *person) addPhone(t *testing.T) *contentkey.VerifiedDevice {
	t.Helper()
	x, _ := contentkey.NewKeyPair()
	sk, _ := hybridsig.Generate()
	p1, err := p.dev.LinkParty()
	if err != nil {
		t.Fatal(err)
	}
	p2 := contentkey.LinkParty{Role: contentkey.LinkNew, DeviceID: "phone-" + p.id, XWingKey: x.PublicKey(),
		SigningKey: sk.Public().Bytes(), ClientKind: "android"}
	l1, c1, _ := contentkey.NewLink(p1)
	l2, c2, _ := contentkey.NewLink(p2)
	rev1, _ := l1.PeerCommitted(c2)
	rev2, _ := l2.PeerCommitted(c1)
	sas1, _ := l1.PeerRevealed(tOrg, p.id, rev2)
	sas2, _ := l2.PeerRevealed(tOrg, p.id, rev1)
	var slots []contentkey.Record
	for _, s := range p.res.Slots {
		slots = append(slots, s.Descriptor)
	}
	sc := contentkey.VerifySlotChain(tOrg, p.id, p.acct.Bundles.Identities, p.acct.Devices, slots)
	add, err := contentkey.AddDevice(contentkey.AddDeviceIn{Existing: p.dev, Link: l1, Peer: rev2, ConfirmedSAS: sas1,
		NewSlotID: "slot-phone-" + p.id, Bundles: p.acct.Bundles, Devices: p.acct.Devices, Slots: sc})
	if err != nil {
		t.Fatal(err)
	}
	bc := contentkey.VerifyBundles(tOrg, p.id, []contentkey.Record{p.res.Bundle, add.Bundle})
	dc := contentkey.VerifyDeviceChain(tOrg, p.id, bc.Identities, []contentkey.Record{*p.res.DeviceRecord, add.DeviceRecord})
	phone, _, err := contentkey.AcceptDeviceAdd(tOrg, p.id, p.email, "phone-"+p.id, "android", x, sk, l2, rev1, sas2, add.TransferSealed, bc)
	if err != nil {
		t.Fatal(err)
	}
	*p.acct = contentkey.Account{Bundles: bc, Devices: dc}
	return phone
}

func instance(s skeleton.State, rid string) skeleton.InstanceState {
	for _, in := range s {
		if in.RecurrenceID == rid {
			return in
		}
	}
	return skeleton.InstanceState{}
}
