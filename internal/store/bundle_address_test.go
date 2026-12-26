package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// In multi-tenant mode a key bundle names the address its account has, however it is stored: appended to the
// account's chain or with an identity reset. A refused one leaves nothing behind. Elsewhere the client's word stands.
func TestBundleNamesTheAccountsAddress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	key := mustHybridKey(t)
	const org = store.DefaultOrg
	for _, mode := range []string{"single", "multi"} {
		st := newTestStore(t)
		if err := st.Settings().SetSetting(ctx, store.TenancySetting, mode); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, c := range []struct {
			name, has, bundle string
			refused           bool // in multi-tenant mode
		}{
			{"the same", "ann@%s.example", "ann@%s.example", false},
			{"another case", "Ann@%s.example", "ann@%s.example", false},
			{"another address", "ann@%s.example", "ben@%s.example", true},
			{"none yet", "", "ann@%s.example", true},
		} {
			for _, path := range []string{"append", "reset"} {
				n++
				id := string(rune('a' + n))
				u := &store.User{ID: "usr_" + id, Username: id, Email: strings.ReplaceAll(c.has, "%s", id), Role: "user", Status: "active", OrgID: org}
				if err := st.Users().CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
				rec, raw := mustSignRec(t, contentkey.TypeBundle, string(org),
					contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, key,
					[]byte(u.ID), []byte(strings.ReplaceAll(c.bundle, "%s", id)), []byte("1"), emptyV2List(t), []byte("1"), key.Public().Bytes(),
					[]byte("1"), mustKemPub(t, 43), []byte("1"), mustKemPub(t, 44), nil, nil, emptyV2List(t))
				var err error
				if path == "append" {
					err = st.E2EE().AppendChainRecord(ctx, org, store.AppendChainRequest{ChainKind: "bundle", ScopeID: u.ID, ActorUserID: u.ID, Record: raw})
				} else {
					err = st.E2EE().CommitIdentityReset(ctx, org, u.ID, store.IdentityResetRequest{BundleRecord: raw})
				}
				var want error
				stored := 1
				if mode == "multi" && c.refused {
					want, stored = store.ErrAddressChanged, 0
				}
				if !errors.Is(err, want) {
					t.Errorf("%s, %s, %s: %v, want %v", mode, c.name, path, err, want)
				}
				recs, err := st.E2EE().ListChainRecords(ctx, org, "bundle", u.ID, 0, 10)
				if h := rec.Hash(); err != nil || len(recs) != stored || stored == 1 && string(recs[0].Hash) != string(h[:]) {
					t.Errorf("%s, %s, %s: %d stored (%v), want %d", mode, c.name, path, len(recs), err, stored)
				}
			}
		}
	}
}
