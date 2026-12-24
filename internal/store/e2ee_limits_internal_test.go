package store

import (
	"errors"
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
		for seq := uint64(1); e.chainRoom(typ, false, seq) == nil; seq++ {
			last = seq
		}
		if last >= loadable || last < loadable*9/10 {
			t.Errorf("%s: the last record is number %d of %d a client loads", typ, last, loadable)
		}
		err := e.chainRoom(typ, false, last+1)
		if !errors.Is(err, ErrQuotaExceeded) || !strings.Contains(QuotaDetails(err).Message(), "limit on key changes") {
			t.Errorf("%s: %v, %q", typ, err, QuotaDetails(err).Message())
		}
		if e.chainRoom(typ, true, last*3/4+1) == nil || e.chainRoom(typ, true, last*3/4) != nil {
			t.Errorf("%s: access is not given up to three quarters of %d", typ, last)
		}
	}
}
