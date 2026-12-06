package contentkey

import (
	"bytes"
	"encoding/hex"
	"slices"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"
)

func v2cal(t *testing.T, id string, version uint32) *CalendarKey {
	t.Helper()
	c, err := CalendarKeyFromSeed(id, version, bytes.Repeat([]byte{0x22}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A v2 part moved across orgs, calendars or objects fails to open (P1).
func TestV2PartsAreOrgBound(t *testing.T) {
	c := v2cal(t, "cal_1", 2)
	p, err := c.SealV2(tOrg, PartV2{Kind: PartBase, Seq: 7, Provenance: "client"}, "uid-1", []byte("BEGIN:VEVENT"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.OpenV2(tOrg, p, "uid-1", nil); err != nil || string(got) != "BEGIN:VEVENT" {
		t.Fatalf("open: %v", err)
	}
	if _, err := c.OpenV2("org_other", p, "uid-1", nil); err == nil {
		t.Fatal("a part opens in another org")
	}
	if _, err := v2cal(t, "cal_2", 2).OpenV2(tOrg, p, "uid-1", nil); err == nil {
		t.Fatal("a part opens in another calendar")
	}
	if _, err := c.OpenV2(tOrg, p, "uid-2", nil); err == nil {
		t.Fatal("a part opens in another object")
	}
	for name, m := range map[string]func(*PartV2){
		"seq": func(p *PartV2) { p.Seq++ }, "keep-alarms": func(p *PartV2) { p.KeepAlarms = true },
		"provenance": func(p *PartV2) { p.Provenance = "mail" }, "version": func(p *PartV2) { p.KeyVersion = 3 },
	} {
		q := p
		m(&q)
		if _, err := c.OpenV2(tOrg, q, "uid-1", nil); err == nil {
			t.Errorf("a part with another %s opens", name)
		}
	}
	// A v1 part under the same key and IDs doesn't open as v2, nor the reverse.
	v1, _ := c.Seal(Part{Kind: PartBase, Seq: 7}, "uid-1", []byte("x"))
	if _, err := c.OpenV2(tOrg, PartV2{Kind: PartBase, Seq: 7, Ref: RefCalendar, KeyVersion: 2, Provenance: "client", Sealed: v1.Sealed}, "uid-1", nil); err == nil {
		t.Fatal("a v1 part opens as v2")
	}

	w, _ := NewWorkerKey()
	wp, err := w.SealV2(tOrg, PartV2{Kind: PartBase, Seq: 8, Provenance: "feed"}, "cal_1", 2, "uid-1", []byte("feed"))
	if err != nil {
		t.Fatal(err)
	}
	wrap, err := w.WrapForV2(tOrg, "cal_1", 2, c.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	wk := func(string) ([]byte, error) { return wrap, nil }
	if got, err := c.OpenV2(tOrg, wp, "uid-1", wk); err != nil || string(got) != "feed" {
		t.Fatalf("worker part: %v", err)
	}
	if _, err := c.OpenV2("org_other", wp, "uid-1", wk); err == nil {
		t.Fatal("a worker part opens in another org")
	}
	if _, err := c.OpenWorkerKeyV2("org_other", w.ID, wrap); err == nil {
		t.Fatal("a worker key wrap opens in another org")
	}
}

// A part under a worker or inbox key is untrusted whatever its label (P1).
func TestV2PartTrustComesFromTheKey(t *testing.T) {
	for _, prov := range Provenances {
		if !(PartV2{Ref: RefWorker, Provenance: prov}).Untrusted() || !(PartV2{Ref: RefInbox, Provenance: prov}).Untrusted() {
			t.Fatalf("a %s-labelled worker or inbox part is trusted", prov)
		}
	}
	if (PartV2{Ref: RefCalendar, Provenance: "mail"}).Untrusted() {
		t.Fatal("a calendar-key part's trust isn't left to its trust map")
	}
	c := v2cal(t, "cal_1", 2)
	if _, err := c.SealV2(tOrg, PartV2{Kind: PartBase, Seq: 1, Provenance: "server"}, "uid-1", nil); err == nil {
		t.Fatal("an unknown provenance seals")
	}
}

func testEnvelope() Envelope {
	return Envelope{Org: tOrg, SenderAccount: tAccount, SenderBundleHash: hb(hashOf("B")), RecipientAccount: "usr_bob",
		Method: "REQUEST", UID: "uid-1", RecurrenceID: "20261207T090000Z", Sequence: 3, DTStamp: "20261206T100000Z",
		Provenance: "client", SkeletonHash: SkeletonHash([]byte("skeleton")), MessageID: "msg-1"}
}

// Envelope AAD (P1): every bound field, RECURRENCE-ID included, fails to open when changed;
// the AAD has no ciphertext hash, and changing the ciphertext fails the signature.
func TestV2EnvelopeAAD(t *testing.T) {
	inbox, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x51}, 32))
	rec, ct, err := SealEnvelope(testEnvelope(), 1, inbox.PublicKey(), []byte("content"))
	if err != nil {
		t.Fatal(err)
	}
	rec = signed(t, rec, devRef(tAccount, "d1"), devKey(t, "d1"))
	if got, err := OpenEnvelope(inbox, rec, ct); err != nil || string(got) != "content" {
		t.Fatalf("open: %v", err)
	}
	if !bytes.Equal(envelopeOf(rec).AAD(), bindB(append([][]byte{s(tOrg)}, rec.Fields[:14]...)...)) || len(rec.Fields) != 15 {
		t.Fatal("the AAD isn't org_id and the 14 bound fields, without the ciphertext hash")
	}
	for i := range 14 {
		m := rec
		m.Fields = slices.Clone(rec.Fields)
		m.Fields[i] = append(slices.Clone(m.Fields[i]), '1')
		if i == 1 || i == 4 || i == 11 { // hashes keep their length
			m.Fields[i] = slices.Clone(rec.Fields[i])
			m.Fields[i][0] ^= 1
		}
		if _, err := OpenEnvelope(inbox, m, ct); err == nil {
			t.Errorf("changing envelope field %s still opens", recordRules[TypeEnvelope].fields[i].name)
		}
	}
	m := rec
	m.Scope = "org_other"
	if _, err := OpenEnvelope(inbox, m, ct); err == nil {
		t.Error("another org still opens")
	}
	bad := slices.Clone(ct)
	bad[len(bad)-1] ^= 1
	if _, err := OpenEnvelope(inbox, rec, bad); err == nil {
		t.Fatal("a changed ciphertext opens")
	}
	// Changing the ciphertext and its hash together breaks the signature.
	m = rec
	m.Fields = slices.Clone(rec.Fields)
	m.Fields[14] = sum(bad)
	if m.Verify(func(SignerRef) (*hybridsig.PublicKey, error) { return devKey(t, "d1").Public(), nil }) == nil {
		t.Fatal("a re-hashed ciphertext keeps the signature")
	}
	if _, err := OpenEnvelope(inbox, m, ct); err == nil {
		t.Fatal("a ciphertext opens under a record naming another ciphertext hash")
	}
	other, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x52}, 32))
	if _, err := OpenEnvelope(other, rec, ct); err == nil {
		t.Fatal("another inbox key opens")
	}
	t.Run("skeleton hash is over the bytes as sent", func(t *testing.T) {
		skel := "BEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:uid-1\r\nSEQUENCE:3\r\nDTSTAMP:20261206T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		if hex.EncodeToString(SkeletonHash([]byte(skel))) != "f4f91100e6b36ebf41842b083c8485e766a30d4269924a60686636c4f5166306" {
			t.Fatal("skeleton hash vector")
		}
	})
	t.Run("skeleton-only envelope", func(t *testing.T) {
		r, err := testEnvelope().Record(nil)
		if err != nil || len(r.Field("recipient inbox key version")) != 0 || len(r.Field("recipient inbox key fingerprint")) != 0 {
			t.Fatalf("skeleton-only envelope: %v", err)
		}
		if p := InboxPart(rec, ct, 9); !p.Untrusted() || p.KeyVersion != 1 {
			t.Fatal("an inbox part isn't an untrusted inbox-key reference")
		}
	})
}

// COMMENT vectors (P1): its HPKE info, AAD and comment hash; a reply whose signed PARTSTAT
// differs from the skeleton is flagged.
func TestV2ReplyAndComment(t *testing.T) {
	org, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x51}, 32))
	aad := CommentAAD(tOrg, "usr_bob", tAccount, "uid-1", "", 3, "20261206T110000Z")
	ct, hash, err := SealComment(org.PublicKey(), aad, []byte("running late"))
	if err != nil {
		t.Fatal(err)
	}
	reply := mustRecord(t, TypeReply, tOrg, s("usr_bob"), hb(hashOf("B")), s(tAccount), u(1), s("uid-1"), nil, u(3),
		s("20261206T110000Z"), s("ACCEPTED"), hash)
	if got, err := OpenComment(org, reply, ct); err != nil || string(got) != "running late" {
		t.Fatalf("open comment: %v", err)
	}
	moved := mustRecord(t, TypeReply, tOrg, s("usr_bob"), hb(hashOf("B")), s(tAccount), u(1), s("uid-2"), nil, u(3),
		s("20261206T110000Z"), s("ACCEPTED"), hash)
	if _, err := OpenComment(org, moved, ct); err == nil {
		t.Fatal("a comment opens for another UID")
	}
	other := mustRecord(t, TypeReply, tOrg, s("usr_bob"), hb(hashOf("B")), s(tAccount), u(1), s("uid-1"), nil, u(3),
		s("20261206T110000Z"), s("ACCEPTED"), hb(hashOf("x")))
	if _, err := OpenComment(org, other, ct); err == nil {
		t.Fatal("a comment opens under another comment hash")
	}
	if _, err := openWithInfo(org, "kycalendar/e2ee/v2/envelope", aad, ct); err == nil {
		t.Fatal("a comment opens under the envelope info")
	}
	if !ReplyFlagged(reply, "DECLINED") || ReplyFlagged(reply, "ACCEPTED") {
		t.Fatal("PARTSTAT mismatch flag")
	}
}

func openWithInfo(k *KeyPair, info string, aad, ct []byte) ([]byte, error) {
	return xwing.Open(k.priv, []byte(info), aad, ct)
}
