package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/store"
)

func readAll(r *http.Response) string {
	b, _ := io.ReadAll(r.Body)
	return string(b)
}

func doJSON(t *testing.T, srv *api.Server, method, path string, cookie *http.Cookie, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	addCSRF(req, cookie)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// taskFull carries rich VTODO properties (folded text, escaped commas, categories, link, parent,
// alarm, RRULE, X- properties) used by task API tests.
const taskFull = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:+//IDN tasks.org//android-140102//EN\r\n" +
	"BEGIN:VTODO\r\nDTSTAMP:20261016T080000Z\r\nUID:task-full\r\nCREATED:20261016T080000Z\r\nLAST-MODIFIED:20261016T080000Z\r\n" +
	"SUMMARY:Renew the domain\\, then tell Lain\r\n" +
	"DESCRIPTION:Notes that run long enough to be folded by the client across mo\r\n re than one line\\nsecond line\r\n" +
	"URL:https://registrar.example/renew?d=example.com\r\n" +
	"DTSTART;TZID=Europe/Berlin:20261007T090000\r\nDUE;TZID=Europe/Berlin:20261009T170000\r\n" +
	"PRIORITY:1\r\nSTATUS:NEEDS-ACTION\r\nPERCENT-COMPLETE:0\r\n" +
	"CATEGORIES:home,admin\r\nCATEGORIES:shared\r\n" +
	"RELATED-TO;RELTYPE=PARENT:task-parent\r\n" +
	"RRULE:FREQ=WEEKLY;COUNT=4\r\n" +
	"X-APPLE-SORT-ORDER:42\r\nX-TASKS-ORG;X-P=1:kept\r\n" +
	"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:Reminder\r\nTRIGGER;RELATED=END:-PT1H\r\nEND:VALARM\r\n" +
	"END:VTODO\r\n" +
	"BEGIN:VTIMEZONE\r\nTZID:Europe/Berlin\r\nBEGIN:STANDARD\r\nDTSTART:19701025T030000\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nRRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU\r\nEND:STANDARD\r\n" +
	"BEGIN:DAYLIGHT\r\nDTSTART:19700329T020000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0200\r\nRRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU\r\nEND:DAYLIGHT\r\nEND:VTIMEZONE\r\n" +
	"END:VCALENDAR\r\n"

const taskUndated = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VTODO\r\nUID:task-someday\r\nDTSTAMP:20261016T080000Z\r\nSUMMARY:Someday\r\nCATEGORIES:ideas\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"

const taskDue = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VTODO\r\nUID:task-due\r\nDTSTAMP:20261016T080000Z\r\nSUMMARY:Pay\r\nDUE:20261020T150000Z\r\nPRIORITY:5\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"

func todoICS(uid string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VTODO\r\nUID:" + uid +
		"\r\nDTSTAMP:20261001T000000Z\r\nSUMMARY:t\r\nSTATUS:NEEDS-ACTION\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
}

const evA = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:evt-a\r\nDTSTAMP:20261001T000000Z\r\nDTSTART:20261007T090000Z\r\nDTEND:20261007T100000Z\r\nSUMMARY:A\r\nX-KEEP;P=1:value\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// groupCalendar stores a group calendar the way the admin route creates one.
func groupCalendar(t *testing.T, st store.Store, name string) *store.Calendar {
	t.Helper()
	id := "cal_" + uuid.NewString()
	c := &store.Calendar{ID: id, OwnerKind: "group", OwnerID: id, Slug: "group", Name: name}
	if err := st.Calendars().CreateCalendar(context.Background(), c, 0); err != nil {
		t.Fatal(err)
	}
	return c
}

// grantRole gives userID the role on cal through a group of its own.
func grantRole(t *testing.T, st store.Store, cal *store.Calendar, role, userID string) {
	t.Helper()
	ctx := context.Background()
	g := &store.Group{ID: "grp_" + role + "_" + cal.ID, DisplayName: role + " " + cal.ID}
	if err := st.Groups().CreateGroup(ctx, g); err != nil {
		t.Fatal(err)
	}
	if err := st.Org(store.DefaultOrg).AddGroupMember(ctx, g.ID, userID); err != nil {
		t.Fatal(err)
	}
	if err := st.Org(store.DefaultOrg).SetGrant(ctx, store.CalendarGrant{CalendarID: cal.ID, GroupID: g.ID, Role: role}); err != nil {
		t.Fatal(err)
	}
}

func eventICS(uid string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTAMP:20261001T000000Z\r\nDTSTART:20261007T090000Z\r\nDTEND:20261007T100000Z\r\nSUMMARY:e\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

// schedUser creates an active everyday user with an email (their calendar user address) and
// ensures their default personal calendar exists.
func schedUser(t *testing.T, st store.Store, name string) *store.User {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID: "usr_" + name, Username: name, Email: name + "@example.com",
		Role: "user", Status: "active", SSOProvider: "local",
	}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := scheduling.EnsureDefault(ctx, st, u.ID, 0); err != nil {
		t.Fatal(err)
	}
	return u
}

func meeting(uid, organizer string, extra ...string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261001T000000Z\r\n" +
		"DTSTART:20261110T090000Z\r\nDTEND:20261110T100000Z\r\nSUMMARY:Planning\r\nORGANIZER:mailto:" + organizer + "@example.com\r\n" +
		strings.Join(extra, "\r\n") + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

func writeStatus(err error, existed bool) int {
	switch {
	case err == nil:
		if existed {
			return http.StatusNoContent
		}
		return http.StatusCreated
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrPreconditionFailed):
		return http.StatusPreconditionFailed
	case errors.Is(err, store.ErrQuotaExceeded):
		return http.StatusInsufficientStorage
	case errors.Is(err, store.ErrPlaintextRefused):
		return http.StatusForbidden
	case errors.Is(err, scheduling.ErrTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, scheduling.ErrInvalidResource), errors.Is(err, calendar.ErrInvalidData), errors.Is(err, calendar.ErrUnsupportedComponent):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func stripETagQuotes(s string) string {
	return strings.Trim(strings.TrimSpace(s), `"`)
}

// putICS writes an iCalendar object into calendar c as user u through the server's scheduling
// write path and returns an HTTP-like status code and quoted ETag.
func putICS(t *testing.T, srv *api.Server, st store.Store, u *store.User, c *store.Calendar, name, body, ifMatch string) (int, string) {
	t.Helper()
	ctx := context.Background()
	_, getErr := st.Calendars().GetObject(ctx, c.ID, name)
	existed := getErr == nil
	o, err := api.WriteObjectForTest(ctx, srv, u, c, name, []byte(body), stripETagQuotes(ifMatch), false)
	if err != nil {
		return writeStatus(err, existed), ""
	}
	return writeStatus(nil, existed), `"` + o.ETag + `"`
}

// delICS deletes an iCalendar object from calendar c as user u through the server's scheduling
// delete path and returns an HTTP-like status code.
func delICS(t *testing.T, srv *api.Server, u *store.User, c *store.Calendar, name, ifMatch string) int {
	t.Helper()
	err := api.DeleteObjectForTest(context.Background(), srv, u, c, name, stripETagQuotes(ifMatch))
	if err != nil {
		return writeStatus(err, true)
	}
	return http.StatusNoContent
}

// defaultCal returns user's default calendar, creating it if absent.
func defaultCal(t *testing.T, st store.Store, userID string) *store.Calendar {
	t.Helper()
	ctx := context.Background()
	if err := scheduling.EnsureDefault(ctx, st, userID, 0); err != nil {
		t.Fatal(err)
	}
	c, err := st.Calendars().GetCalendarBySlug(ctx, "user", userID, "default")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type schedWorld struct {
	t     *testing.T
	srv   *api.Server
	st    store.Store
	users map[string]*store.User
}

func newSchedWorld(t *testing.T, on bool) *schedWorld {
	srv, st, _ := setupTestServerWith(t, func(c *config.Config) {
		if on {
			c.Calendar.Scheduling = config.SchedulingOn
		}
	})
	w := &schedWorld{t: t, srv: srv, st: st, users: map[string]*store.User{}}
	for _, n := range []string{"alice", "bob", "mallory"} {
		w.users[n] = schedUser(t, st, n)
	}
	return w
}

func (w *schedWorld) user(name string) *store.User {
	w.t.Helper()
	if u, ok := w.users[name]; ok {
		return u
	}
	u, err := w.st.Users().GetUserByID(context.Background(), "usr_"+name)
	if err != nil {
		w.t.Fatal(err)
	}
	return u
}

func (w *schedWorld) put(user, path, body, ifMatch string) (int, string) {
	w.t.Helper()
	u := w.user(user)
	c := defaultCal(w.t, w.st, u.ID)
	return putICS(w.t, w.srv, w.st, u, c, path, body, ifMatch)
}

func (w *schedWorld) del(user, path, ifMatch string) int {
	w.t.Helper()
	u := w.user(user)
	c := defaultCal(w.t, w.st, u.ID)
	return delICS(w.t, w.srv, u, c, path, ifMatch)
}

func (w *schedWorld) get(user, path string) (int, string, string) {
	w.t.Helper()
	c := defaultCal(w.t, w.st, "usr_"+user)
	o, err := w.st.Calendars().GetObject(context.Background(), c.ID, path)
	if errors.Is(err, store.ErrNotFound) {
		return http.StatusNotFound, "", ""
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return http.StatusOK, string(o.Data), `"` + o.ETag + `"`
}

func (w *schedWorld) copyOf(user, uid string) (string, *store.CalendarObject) {
	w.t.Helper()
	c, err := w.st.Calendars().GetCalendarBySlug(context.Background(), "user", "usr_"+user, "default")
	if err != nil {
		return "", nil
	}
	o, err := w.st.Calendars().GetObjectByUID(context.Background(), c.ID, uid)
	if err != nil {
		return "", nil
	}
	return string(o.Data), o
}

func (w *schedWorld) deliver() {
	w.t.Helper()
	w.srv.DeliverScheduled(context.Background())
	if due, err := w.st.Calendars().DueOutbox(context.Background(), time.Now().Add(48*time.Hour), 100); err != nil || len(due) != 0 {
		w.t.Fatalf("messages still pending after delivery: %d %v", len(due), err)
	}
}

// mcpWorld is alice (everyday, editor on a group calendar) with her personal calendar.
type mcpWorld struct {
	srv      *api.Server
	st       store.Store
	alice    *http.Cookie
	personal string
	group    *store.Calendar
}

func newMCPWorld(t *testing.T) *mcpWorld {
	t.Helper()
	srv, st, _ := setupTestServer(t)
	w := &mcpWorld{srv: srv, st: st, alice: loginAs(t, srv, st, "alice", "user")}
	ctx := context.Background()
	if err := scheduling.EnsureDefault(ctx, st, "usr_alice", 0); err != nil {
		t.Fatal(err)
	}
	cals, err := st.Calendars().ListCalendarsByOwner(ctx, "user", "usr_alice")
	if err != nil || len(cals) != 1 {
		t.Fatalf("personal calendars: %v %d", err, len(cals))
	}
	w.personal = cals[0].ID
	w.group = groupCalendar(t, st, "Rooms")
	grantRole(t, st, w.group, "editor", "usr_alice")
	return w
}
