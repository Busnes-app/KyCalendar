package contentkey

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
	"time"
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
