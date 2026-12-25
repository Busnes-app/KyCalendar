package store

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// No chain may grow past what a client or the server loads: nobody could open it, or take access
// away on it, any more. pins and slots are read record by record, up to the API's maxChainLoad.
func TestHostedChainsStayLoadable(t *testing.T) {
	const maxChainLoad = 4096 // internal/api
	s := &SQLStore{keyLimits: hostedKeyLimits}
	s.requireSealed.Store(true)
	e := &e2eeStore{store: s}
	for typ, loadable := range map[string]uint64{
		contentkey.TypeBundle: contentkey.MaxChainRecords, contentkey.TypeDevice: contentkey.MaxChainRecords,
		contentkey.TypeGrant: contentkey.MaxChainRecords, contentkey.TypeRoster: contentkey.MaxChainRecords,
		contentkey.TypeOrgRoot: contentkey.MaxChainRecords, contentkey.TypeChain: contentkey.MaxChainRecords,
		contentkey.TypeSlot: maxChainLoad, contentkey.TypePins: maxChainLoad,
	} {
		last := uint64(0)
		for seq := uint64(1); e.chainRoom(typ, usesLess, seq) == nil; seq++ {
			last = seq
		}
		if last >= loadable || last < loadable*9/10 {
			t.Errorf("%s: the last record is number %d of %d a client loads", typ, last, loadable)
		}
		err := e.chainRoom(typ, usesSame, last+1)
		if !errors.Is(err, ErrQuotaExceeded) || !strings.Contains(QuotaDetails(err).Message(), "limit on key changes") {
			t.Errorf("%s: %v, %q", typ, err, QuotaDetails(err).Message())
		}
		if e.chainRoom(typ, usesMore, last*3/4+1) == nil || e.chainRoom(typ, usesMore, last*3/4) != nil {
			t.Errorf("%s: access is not given up to three quarters of %d", typ, last)
		}
		if e.chainRoom(typ, usesOther, last*3/8+1) == nil {
			t.Errorf("%s: somebody else's records leave the owner less than half", typ)
		}
	}
}

// A wrap may not be much larger than a real one: a chain record can bring one for everybody.
func TestWrapsAreBounded(t *testing.T) {
	if err := wrapSize(make([]byte, 1169), make([]byte, 3700)); err != nil {
		t.Error(err)
	}
	if wrapSize(make([]byte, maxWrappedSeed+1), nil) == nil || wrapSize(nil, make([]byte, maxWrapRecord+1)) == nil {
		t.Error("a wrap past its limit was accepted")
	}
}

// A record that takes access away may be as long as the chains it ends are many: their current heads were
// compared with the real ones. Nothing else in it is, so the rest is bounded.
func TestRemovalsAreBounded(t *testing.T) {
	revoke := func(n, idSize int, current bool) error {
		t.Helper()
		var cs []contentkey.Cutoff
		for i := range n {
			id := append(bytes.Repeat([]byte("c"), idSize), []byte(strconv.Itoa(i))...)
			cs = append(cs, contentkey.Cutoff{ChainID: contentkey.ChainID("calendar", string(id)), Current: current})
		}
		cutoffs, err := contentkey.EncodeCutoffs(cs...)
		if err != nil {
			t.Fatal(err)
		}
		none, err := contentkey.EncodeHashes()
		if err != nil {
			t.Fatal(err)
		}
		rec, err := contentkey.NewRecord(contentkey.TypeDevice, "org", []byte("u"), []byte("1"), none, []byte("revoke"), []byte("d"), nil, nil, nil, cutoffs, none)
		if err != nil {
			t.Fatal(err)
		}
		if useOf(rec) != usesLess {
			t.Fatal("not a removal")
		}
		return removalSize(rec.Encode(), rec, maxRemoval)
	}
	for _, c := range []struct {
		what      string
		n, idSize int
		current   bool
		ok        bool
	}{
		{"300 current heads", 300, 40, true, true},
		{"a few old heads", 20, 40, false, true},
		{"300 old heads", 300, 40, false, false},
		{"50 current heads with long IDs", 50, 1000, true, false},
	} {
		if err := revoke(c.n, c.idSize, c.current); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.what, err)
		}
	}
}
