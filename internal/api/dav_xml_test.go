package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// CalDAV request XML is bounded before the fork decodes it: size, nesting, element count and
// the distinct resources one multiget names (H8).
func TestCalDAVRequestXMLLimits(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	token := davUser(t, st, "alice", "user")
	send := func(method, path, body string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/xml; charset=utf-8")
		req.Header.Set("Depth", "1")
		req.SetBasicAuth("alice", token)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w.Code
	}
	home, cal := "/dav/usr_alice/calendars/", "/dav/usr_alice/calendars/default/"
	nested := func(n int) string {
		return `<d:propfind xmlns:d="DAV:"><d:prop>` + strings.Repeat("<x>", n) + strings.Repeat("</x>", n) + `</d:prop></d:propfind>`
	}
	multigetWith := func(n int, repeat bool, inner string) string {
		var b strings.Builder
		b.WriteString(`<c:calendar-multiget xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><d:getetag/></d:prop>`)
		for i := range n {
			if repeat {
				i = 0
			}
			fmt.Fprintf(&b, "<d:href>%se%d.ics%s</d:href>", cal, i, inner)
		}
		return b.String() + `</c:calendar-multiget>`
	}
	multiget := func(n int, repeat bool) string { return multigetWith(n, repeat, "") }
	wide := `<d:propfind xmlns:d="DAV:"><d:prop>` + strings.Repeat("<d:getetag/>", 4100) + `</d:prop></d:propfind>`
	for name, c := range map[string]struct {
		method, path, body string
		want               int
	}{
		"propfind":              {"PROPFIND", home, nested(0), http.StatusMultiStatus},
		"depth 32":              {"PROPFIND", home, nested(30), http.StatusMultiStatus},
		"depth 33":              {"PROPFIND", home, nested(31), http.StatusBadRequest},
		"4100 elements":         {"PROPFIND", home, wide, http.StatusBadRequest},
		"over 128 KiB":          {"PROPFIND", home, nested(40000), http.StatusRequestEntityTooLarge},
		"multiget 200":          {"REPORT", cal, multiget(200, false), http.StatusMultiStatus},
		"multiget 201":          {"REPORT", cal, multiget(201, false), http.StatusBadRequest},
		"multiget one href 600": {"REPORT", cal, multiget(600, true), http.StatusMultiStatus},
		// Markup inside an href does not hide it: the decoder still reads its text.
		"multiget 201 with markup": {"REPORT", cal, multigetWith(201, false, "<d:x/>"), http.StatusBadRequest},
	} {
		if got := send(c.method, c.path, c.body); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}
