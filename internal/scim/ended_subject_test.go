package scim_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/scim"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// SCIM says how somebody is now, so its creation takes a disabling back that came before the account, but
// never a deletion.
func TestSCIMCreateAfterARemoval(t *testing.T) {
	h, st, token := scimWithStore(t)
	for _, tc := range []struct {
		subject, active string
		final           bool
		want            int
	}{{"off", "true", false, http.StatusCreated}, {"still-off", "false", false, http.StatusCreated}, {"gone", "true", true, http.StatusForbidden}, {"gone", "false", true, http.StatusForbidden}} {
		scope, err := scim.Scope(t.Context(), st.Settings())
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Users().EndUnknownSubject(t.Context(), scope.Issuer, tc.subject, store.DefaultOrg, tc.final, store.DirectoryOrder{Revision: 1}); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/scim/v2/Users", strings.NewReader(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"userName":"`+tc.subject+`","externalId":"`+tc.subject+`","active":`+tc.active+`}`))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/scim+json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s active=%s: %d %s", tc.subject, tc.active, w.Code, w.Body)
		}
	}
}
