package contentkey

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"flag"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

var updateV2 = flag.Bool("update-v2", false, "rewrite testdata/v2-records.json")

const v2VectorsPath = "testdata/v2-records.json"

// v2Vector is one stored signed record: its wire bytes and hash. ML-DSA is hedged, so
// -update-v2 writes new signatures; every later run must decode, verify and hash the stored
// bytes, which keeps the format stable for clients outside the server.
type v2Vector struct {
	Type    string `json:"type"`
	Encoded string `json:"encoded"`
	Hash    string `json:"hash"`
}

// The signing keys are sampleRecords' fixed seeds (v2fixture_test.go).
func TestV2VectorsStillVerify(t *testing.T) {
	recs, keys := sampleRecords(t)
	if *updateV2 {
		var vs []v2Vector
		for _, r := range recs {
			h := r.Hash()
			vs = append(vs, v2Vector{r.Type, hex.EncodeToString(r.Encode()), hex.EncodeToString(h[:])})
		}
		b, _ := json.MarshalIndent(vs, "", " ")
		if err := os.WriteFile(v2VectorsPath, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(v2VectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var vs []v2Vector
	if err := json.Unmarshal(b, &vs); err != nil {
		t.Fatal(err)
	}
	if len(vs) != len(recordRules) {
		t.Fatalf("%d stored vectors for %d record types", len(vs), len(recordRules))
	}
	for _, v := range vs {
		enc, _ := hex.DecodeString(v.Encoded)
		r, err := DecodeRecord(enc)
		if err != nil || r.Type != v.Type {
			t.Fatalf("%s: stored record doesn't decode: %v", v.Type, err)
		}
		if err := r.Verify(keys); err != nil {
			t.Fatalf("%s: stored record doesn't verify: %v", v.Type, err)
		}
		h := r.Hash()
		if hex.EncodeToString(h[:]) != v.Hash {
			t.Fatalf("%s: stored hash changed", v.Type)
		}
	}
}

// FuzzDecodeRecord checks the decoder never panics on served bytes.
func FuzzDecodeRecord(f *testing.F) {
	recs, _ := sampleRecords(f)
	for _, r := range recs {
		f.Add(r.Encode())
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if r, err := DecodeRecord(b); err == nil {
			_ = r.Hash()
		}
	})
}

// v2PartVectors are sealed v2 parts and envelopes under fixed keys (calendar seed 0x22 at
// version 2, inbox seed 0x51); HPKE and AES-GCM are randomized, so later runs must open the
// stored bytes.
type v2PartVectors struct {
	CalendarPart string `json:"calendar_part"`
	WorkerID     string `json:"worker_key_id"`
	WorkerWrap   string `json:"worker_key_wrap"`
	WorkerPart   string `json:"worker_part"`
	Envelope     string `json:"envelope_record"`
	EnvelopeCT   string `json:"envelope_ciphertext"`
	Comment      string `json:"comment_ciphertext"`
	PartListV2   string `json:"part_list_v2"`
}

const v2PartVectorsPath = "testdata/v2-parts.json"

func TestV2PartVectorsStillOpen(t *testing.T) {
	cal := v2cal(t, "cal_vector", 2)
	inbox, _ := KeyPairFromSeed(bytes.Repeat([]byte{0x51}, 32))
	commentAAD := CommentAAD(tOrg, "usr_bob", tAccount, "uid-1", "", 3, "20261206T110000Z")
	if *updateV2 {
		var v v2PartVectors
		p, err := cal.SealV2(tOrg, PartV2{Kind: PartBase, Seq: 1, Provenance: "client"}, "uid-1", []byte("base"))
		if err != nil {
			t.Fatal(err)
		}
		v.CalendarPart = hex.EncodeToString(p.Sealed)
		w, _ := NewWorkerKey()
		wrap, _ := w.WrapForV2(tOrg, "cal_vector", 2, cal.PublicKey())
		wp, _ := w.SealV2(tOrg, PartV2{Kind: PartPatch, Seq: 2, Provenance: "feed", Label: "set SUMMARY"}, "cal_vector", 2, "uid-1", []byte("patch"))
		v.WorkerID, v.WorkerWrap, v.WorkerPart = w.ID, hex.EncodeToString(wrap), hex.EncodeToString(wp.Sealed)
		rec, ct, _ := SealEnvelope(testEnvelope(), 1, inbox.PublicKey(), []byte("content"))
		v.Envelope, v.EnvelopeCT = hex.EncodeToString(rec.Encode()), hex.EncodeToString(ct)
		cct, _, _ := SealComment(inbox.PublicKey(), commentAAD, []byte("comment"))
		v.Comment = hex.EncodeToString(cct)
		pl, err := EncodePartsV2([]PartV2{
			{Kind: PartBase, Seq: 1, Ref: RefCalendar, KeyVersion: 2, Provenance: "client", Sealed: p.Sealed},
			{Kind: PartPatch, Seq: 2, Ref: RefWorker, KeyVersion: 2, WorkerKey: w.ID, Provenance: "feed", Label: "set SUMMARY", Sealed: wp.Sealed},
			InboxPart(rec, ct, 3),
		})
		if err != nil {
			t.Fatal(err)
		}
		v.PartListV2 = hex.EncodeToString(pl)
		b, _ := json.MarshalIndent(v, "", " ")
		if err := os.WriteFile(v2PartVectorsPath, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(v2PartVectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var v v2PartVectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	dh := func(x string) []byte { y, _ := hex.DecodeString(x); return y }
	if got, err := cal.OpenV2(tOrg, PartV2{Kind: PartBase, Seq: 1, Ref: RefCalendar, KeyVersion: 2, Provenance: "client", Sealed: dh(v.CalendarPart)}, "uid-1", nil); err != nil || string(got) != "base" {
		t.Fatalf("calendar part: %v", err)
	}
	wp := PartV2{Kind: PartPatch, Seq: 2, Ref: RefWorker, KeyVersion: 2, WorkerKey: v.WorkerID, Provenance: "feed", Label: "set SUMMARY", Sealed: dh(v.WorkerPart)}
	if got, err := cal.OpenV2(tOrg, wp, "uid-1", func(string) ([]byte, error) { return dh(v.WorkerWrap), nil }); err != nil || string(got) != "patch" {
		t.Fatalf("worker part: %v", err)
	}
	rec, err := DecodeRecord(dh(v.Envelope))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OpenEnvelope(inbox, rec, dh(v.EnvelopeCT)); err != nil || string(got) != "content" {
		t.Fatalf("envelope: %v", err)
	}
	if got, err := openWithInfo(inbox, infoV2Comment, commentAAD, dh(v.Comment)); err != nil || string(got) != "comment" {
		t.Fatalf("comment: %v", err)
	}
	wantList := []PartV2{
		{Kind: PartBase, Seq: 1, Ref: RefCalendar, KeyVersion: 2, Provenance: "client", Sealed: dh(v.CalendarPart)},
		wp,
		InboxPart(rec, dh(v.EnvelopeCT), 3),
	}
	encList, err := EncodePartsV2(wantList)
	if err != nil {
		t.Fatalf("encode KCP2 vector: %v", err)
	}
	if hex.EncodeToString(encList) != v.PartListV2 {
		t.Fatalf("stored KCP2 part list vector drifted")
	}
	decList, err := DecodePartsV2(dh(v.PartListV2))
	if err != nil || len(decList) != 3 {
		t.Fatalf("decode KCP2 vector: %v (len %d)", err, len(decList))
	}
	if got, err := cal.OpenV2(tOrg, decList[0], "uid-1", nil); err != nil || string(got) != "base" {
		t.Fatalf("KCP2[0]: %v", err)
	}
	if got, err := cal.OpenV2(tOrg, decList[1], "uid-1", func(string) ([]byte, error) { return dh(v.WorkerWrap), nil }); err != nil || string(got) != "patch" {
		t.Fatalf("KCP2[1]: %v", err)
	}
	if got, err := OpenEnvelope(inbox, rec, decList[2].Sealed); err != nil || string(got) != "content" {
		t.Fatalf("KCP2[2]: %v", err)
	}
}

const v2ActionVectorsPath = "testdata/v2-actions.json"

// v2ActionVector is the canonical record of one row of Signed records' action-field table; a
// chain record's row is its reason.
type v2ActionVector struct {
	Type    string `json:"type"`
	Action  string `json:"action"`
	Encoded string `json:"encoded"`
	Hash    string `json:"hash"`
}

// canonicalRow is canonical(typ, action) as a record signed by device d1 of the record's
// account (tAccount where the type names none). A group grant also names its roster head, which
// its type rule requires.
func canonicalRow(t *testing.T, typ, action string) Record {
	t.Helper()
	rule := recordRules[typ]
	var base [][]byte
	if typ != TypeChain {
		base = canonical(t, typ, action)
	}
	if typ == TypeGrant && action == "grant" {
		base[slices.IndexFunc(rule.fields, func(fd field) bool { return fd.name == "target kind" })] = s("group")
		base[slices.IndexFunc(rule.fields, func(fd field) bool { return fd.name == "group roster head hash" })] = hb(hashOf("r"))
	}
	if typ == TypeChain {
		// A chain record's row is its reason; only a resolve has several parents.
		parents, seq := emptyList, u(1)
		if action == "resolve" {
			parents, seq = prev(hashOf("p"), hashOf("q")), u(3)
		}
		base = [][]byte{s("group"), s("grp_1"), seq, u(1), parents, s(action), kemPub(t, 2),
			mustList(tuple(s("account"), s(tAccount), hb(hashOf("B")), s("no"))), emptyList, nil, hb(hashOf("r"))}
	}
	r := mustRecord(t, typ, tOrg, base...)
	acct := tAccount
	if rule.account != "" {
		acct = string(r.Field(rule.account))
	}
	return signed(t, r, devRef(acct, "d1"), devKey(t, "d1"))
}

// The stored canonical record of every action row, and of every chain reason (resolve
// included), still decodes to the same body, verifies
// and keeps its hash, so the action-field table can't drift for clients outside the server.
func TestV2ActionVectorsStillVerify(t *testing.T) {
	var rows [][2]string
	for _, typ := range slices.Sorted(maps.Keys(recordRules)) {
		for _, action := range slices.Sorted(maps.Keys(recordRules[typ].actions)) {
			rows = append(rows, [2]string{typ, action})
		}
	}
	for _, reason := range enumReason {
		rows = append(rows, [2]string{TypeChain, reason})
	}
	if *updateV2 {
		var vs []v2ActionVector
		for _, row := range rows {
			r := canonicalRow(t, row[0], row[1])
			h := r.Hash()
			vs = append(vs, v2ActionVector{row[0], row[1], hex.EncodeToString(r.Encode()), hex.EncodeToString(h[:])})
		}
		b, _ := json.MarshalIndent(vs, "", " ")
		if err := os.WriteFile(v2ActionVectorsPath, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(v2ActionVectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var vs []v2ActionVector
	if err := json.Unmarshal(b, &vs); err != nil {
		t.Fatal(err)
	}
	if len(vs) != len(rows) {
		t.Fatalf("%d stored action vectors for %d rows", len(vs), len(rows))
	}
	d1 := devKey(t, "d1").Public()
	for i, v := range vs {
		if v.Type != rows[i][0] || v.Action != rows[i][1] {
			t.Fatalf("vector %d is %s %s, want %v", i, v.Type, v.Action, rows[i])
		}
		enc, _ := hex.DecodeString(v.Encoded)
		r, err := DecodeRecord(enc)
		if err != nil || r.Type != v.Type {
			t.Fatalf("%s %s: stored record doesn't decode: %v", v.Type, v.Action, err)
		}
		if err := r.Verify(func(SignerRef) (*hybridsig.PublicKey, error) { return d1, nil }); err != nil {
			t.Fatalf("%s %s: stored record doesn't verify: %v", v.Type, v.Action, err)
		}
		if !bytes.Equal(r.Body(), canonicalRow(t, v.Type, v.Action).Body()) {
			t.Errorf("%s %s: the canonical body changed", v.Type, v.Action)
		}
		if h := r.Hash(); hex.EncodeToString(h[:]) != v.Hash {
			t.Errorf("%s %s: stored hash changed", v.Type, v.Action)
		}
	}
}
