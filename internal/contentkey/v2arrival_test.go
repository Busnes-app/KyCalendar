package contentkey

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

func arrivalRecord(t testing.TB, cell string, version, notBefore, notAfter uint64, signer string, k byte) []byte {
	t.Helper()
	r := mustRecord(t, TypeKyPostArrivalKey, cell, u(version), identityKey(t, byte(60+version)), u(notBefore), u(notAfter))
	return signed(t, r, SignerRef{SignerKyPostRelease, signer, ""}, sigKey(t, k)).Encode()
}

func arrivalPins(t testing.TB, arrivals, sending [][]byte) *KyPostPins {
	t.Helper()
	b, err := json.Marshal(KyPostPinFile{Format: KyPostPinFormat, Cells: map[string]KyPostPinCell{
		tCell: {ReleaseKeys: map[string][]byte{"release-1": identityKey(t, 30)}, SendingKeys: sending, ArrivalKeys: arrivals}}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParseKyPostPins(b)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A part's proof counts only when a pinned key that was valid at its arrival signed all of it.
func TestV2KyPostArrival(t *testing.T) {
	const begin, end = 2_000_000_000, 2_000_100_000
	grace := uint64(KyPostArrivalGrace / time.Second)
	at := func(n uint64) time.Time { return time.Unix(int64(n), 0) }
	pins := arrivalPins(t, [][]byte{arrivalRecord(t, tCell, 1, begin, end, "release-1", 30), arrivalRecord(t, tCell, 2, begin+50_000, end+50_000, "release-1", 30)}, nil)
	good := KyPostArrival{KyPostInbound: KyPostInbound{Cell: tCell, Org: tOrg, Account: "bob", From: "pat@partner.example", Method: "REPLY",
		EventID: "kypost-inbound-1", InboxKeyVersion: 4, InboxKeyHash: KyPostKeyHash([]byte("key")), Proof: ProofSender},
		KeyVersion: 1, Mailbox: "bob@example.org", ArrivedAt: begin + 60_000}
	sealed := []byte("sealed")
	if !bytes.Equal(good.Message(sealed), bindB(s("1"), u(1), s(tCell), s(tOrg), s("bob"), s("bob@example.org"), s("pat@partner.example"), s("REPLY"),
		s("kypost-inbound-1"), s("sender"), u(begin+60_000), u(4), s(good.InboxKeyHash), s(KyPostKeyHash(sealed)))) {
		t.Fatal("the signed message's layout")
	}
	sign := func(k byte, a KyPostArrival) []byte {
		sig, err := SignKyPostArrival(sigKey(t, k), a, sealed)
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
	sig := sign(61, good)
	with := func(f func(*KyPostArrival)) KyPostArrival { c := good; f(&c); return c }
	second := with(func(a *KyPostArrival) { a.KeyVersion = 2 })
	early := with(func(a *KyPostArrival) { a.ArrivedAt = begin - 1 })
	first := with(func(a *KyPostArrival) { a.ArrivedAt = begin })
	last := with(func(a *KyPostArrival) { a.ArrivedAt = end - 1 })
	late := with(func(a *KyPostArrival) { a.ArrivedAt = end })
	bent := slices.Clone(sig)
	bent[len(bent)-1] ^= 1
	for name, c := range map[string]struct {
		a    KyPostArrival
		sig  []byte
		now  uint64
		want bool
	}{
		"the current key":                     {good, sig, begin + 60_000, true},
		"the newer of two":                    {second, sign(62, second), begin + 60_000, true},
		"the key's first second":              {first, sign(61, first), begin, true},
		"the key's last second":               {last, sign(61, last), end, true},
		"just within the grace":               {good, sig, end + grace - 1, true},
		"the grace is over":                   {good, sig, end + grace, false},
		"before the key":                      {early, sign(61, early), begin, false},
		"after the key":                       {late, sign(61, late), end, false},
		"no signature":                        {good, nil, begin + 60_000, false},
		"one bit":                             {good, bent, begin + 60_000, false},
		"another key's signature":             {good, sign(62, good), begin + 60_000, false},
		"the signature under another version": {second, sig, begin + 60_000, false},
		"an unknown version":                  {with(func(a *KyPostArrival) { a.KeyVersion = 3 }), sig, begin + 60_000, false},
		"another cell":                        {with(func(a *KyPostArrival) { a.Cell = "eu-1" }), sig, begin + 60_000, false},
		"another organization":                {with(func(a *KyPostArrival) { a.Org = "x" }), sig, begin + 60_000, false},
		"another account":                     {with(func(a *KyPostArrival) { a.Account = "x" }), sig, begin + 60_000, false},
		"another mailbox":                     {with(func(a *KyPostArrival) { a.Mailbox = "ann@example.org" }), sig, begin + 60_000, false},
		"another sender":                      {with(func(a *KyPostArrival) { a.From = "x@partner.example" }), sig, begin + 60_000, false},
		"another method":                      {with(func(a *KyPostArrival) { a.Method = "CANCEL" }), sig, begin + 60_000, false},
		"another event ID":                    {with(func(a *KyPostArrival) { a.EventID = "kypost-inbound-2" }), sig, begin + 60_000, false},
		"another proof":                       {with(func(a *KyPostArrival) { a.Proof = ProofSenderPartly }), sig, begin + 60_000, false},
		"another arrival":                     {with(func(a *KyPostArrival) { a.ArrivedAt++ }), sig, begin + 60_000, false},
		"another inbox key version":           {with(func(a *KyPostArrival) { a.InboxKeyVersion++ }), sig, begin + 60_000, false},
		"another inbox key":                   {with(func(a *KyPostArrival) { a.InboxKeyHash = "x" }), sig, begin + 60_000, false},
	} {
		if got := pins.VerifyArrival(c.a, sealed, c.sig, at(c.now)); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if pins.VerifyArrival(good, []byte("others"), sig, at(begin+60_000)) {
		t.Error("another part's sealed bytes")
	}
	if (*KyPostPins)(nil).VerifyArrival(good, sealed, sig, at(begin+60_000)) || ReleaseKyPostPins().VerifyArrival(good, sealed, sig, at(begin+60_000)) {
		t.Error("a build without keys")
	}
	for name, arrivals := range map[string][][]byte{
		"signed by another release key":   {arrivalRecord(t, tCell, 1, begin, end, "release-1", 31)},
		"signed by an unknown one":        {arrivalRecord(t, tCell, 1, begin, end, "release-2", 30)},
		"another cell's record":           {arrivalRecord(t, "eu-1", 1, begin, end, "release-1", 30)},
		"one version twice":               {arrivalRecord(t, tCell, 1, begin, end, "release-1", 30), arrivalRecord(t, tCell, 1, begin, end+1, "release-1", 30)},
		"a sending key among the arrival": {kypostRecord(t, tCell, 1, begin, end, "release-1", 30)},
	} {
		if arrivalPins(t, arrivals, nil).VerifyArrival(good, sealed, sig, at(begin+60_000)) {
			t.Errorf("%s: counts", name)
		}
	}
	// Neither kind of key stands in for the other.
	mixed := arrivalPins(t, nil, [][]byte{arrivalRecord(t, tCell, 1, begin, end, "release-1", 30)})
	if len(mixed.SendingKeys(tCell, at(begin))) != 0 || mixed.VerifyArrival(good, sealed, sig, at(begin+60_000)) {
		t.Error("an arrival key among the sending keys")
	}
}

// The rows shared with KyPost: what it signs, with which key, and which arrivals count in a browser.
func TestV2KyPostArrivalSharedExamples(t *testing.T) {
	raw, err := os.ReadFile("../clientitip/testdata/calendar-sealed-send-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	// A part's fields as the hand-over names them; a row's "set" changes them after the signature.
	type part struct {
		Cell      string `json:"cell"`
		Account   string `json:"account"`
		EventID   string `json:"event_id"`
		Org       string `json:"org_id"`
		From      string `json:"from"`
		Method    string `json:"method"`
		Proof     string `json:"proof"`
		Version   uint64 `json:"inbox_key_version"`
		Hash      string `json:"inbox_key_hash"`
		Sealed    []byte `json:"sealed"`
		SealedBit bool   `json:"sealed_last_bit"`

		KeyVersion uint64 `json:"key_version"`
		Mailbox    string `json:"mailbox"`
		ArrivedAt  uint64 `json:"arrived_at"`
		Signature  []byte `json:"signature"`
		SigBit     bool   `json:"signature_last_bit"`
	}
	var file struct {
		Inbound struct {
			InboxKey json.RawMessage `json:"inbox_key"`
			EventID  string          `json:"event_id"`
			Body     json.RawMessage
		}
		Arrivals struct {
			Label  string
			Pins   json.RawMessage
			Secret struct {
				Cells map[string][]struct {
					Version   uint64
					MLDSA     []byte `json:"mldsa_seed"`
					Ed25519   []byte `json:"ed25519_seed"`
					NotBefore uint64 `json:"not_before"`
					NotAfter  uint64 `json:"not_after"`
				}
			} `json:"secret_file"`
			SignsWith []struct{ At, Version uint64 } `json:"signs_with"`
			Signed    map[string]struct {
				Proof, Message string
				Signed         json.RawMessage
			}
			Cases []struct {
				Name, Of string
				Set      json.RawMessage
				Now      int64
				Counts   bool
			}
		}
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	ar := file.Arrivals
	pins, err := ParseKyPostPins(ar.Pins)
	if err != nil {
		t.Fatal(err)
	}
	if ar.Label != labelKyPostArrival || len(ar.Cases) < 20 || len(ar.SignsWith) == 0 {
		t.Fatal("the examples are incomplete")
	}
	into := func(p *part, b json.RawMessage) {
		t.Helper()
		if len(b) == 0 {
			return
		}
		if err := json.Unmarshal(b, p); err != nil {
			t.Fatal(err)
		}
	}
	arrival := func(p part) KyPostArrival {
		return KyPostArrival{KyPostInbound: KyPostInbound{Cell: p.Cell, Org: p.Org, Account: p.Account, From: p.From, Method: p.Method, EventID: p.EventID,
			InboxKeyVersion: p.Version, InboxKeyHash: p.Hash, Proof: p.Proof}, KeyVersion: p.KeyVersion, Mailbox: p.Mailbox, ArrivedAt: p.ArrivedAt}
	}
	for _, c := range ar.Cases {
		of, ok := ar.Signed[c.Of]
		if !ok {
			t.Fatalf("%s: no %q", c.Name, c.Of)
		}
		var p part
		into(&p, file.Inbound.InboxKey)
		into(&p, file.Inbound.Body)
		into(&p, of.Signed)
		p.EventID, p.Proof = file.Inbound.EventID, of.Proof
		if hex.EncodeToString(arrival(p).Message(p.Sealed)) != of.Message {
			t.Errorf("%s: another message", c.Of)
		}
		into(&p, c.Set)
		var set map[string]json.RawMessage
		if err := json.Unmarshal(c.Set, &set); err != nil {
			t.Fatal(err)
		}
		if _, none := set["signed"]; none {
			p.KeyVersion, p.Mailbox, p.ArrivedAt, p.Signature = 0, "", 0, nil
		}
		if p.SealedBit {
			p.Sealed[len(p.Sealed)-1] ^= 1
		}
		if p.SigBit {
			p.Signature[len(p.Signature)-1] ^= 1
		}
		if got := pins.VerifyArrival(arrival(p), p.Sealed, p.Signature, time.Unix(c.Now, 0)); got != c.Counts {
			t.Errorf("%s: %v", c.Name, got)
		}
	}
	keys := pins.ArrivalKeys("us-east-2")
	for i, sec := range ar.Secret.Cells["us-east-2"] {
		priv, err := hybridsig.FromSeeds(sec.MLDSA, sec.Ed25519)
		if err != nil || keys[i].Version != sec.Version || keys[i].NotBefore != sec.NotBefore || keys[i].NotAfter != sec.NotAfter || !keys[i].Matches(priv) {
			t.Errorf("the secret of key %d is not its record's", sec.Version)
		}
	}
	for _, s := range ar.SignsWith {
		var v uint64
		if i := slices.IndexFunc(keys, func(k KyPostArrivalKey) bool { return k.NotBefore <= s.At && s.At < k.NotAfter }); i >= 0 {
			v = keys[i].Version
		}
		if v != s.Version {
			t.Errorf("at %d version %d signs, not %d", s.At, v, s.Version)
		}
	}
}
