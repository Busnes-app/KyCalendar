package contentkey

import (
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
