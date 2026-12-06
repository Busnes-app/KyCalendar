package contentkey

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"testing"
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
}
