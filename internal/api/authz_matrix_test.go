package api_test

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/apppass"
	"github.com/Busnes-app/kycalendar/internal/davbackend"
	"github.com/Busnes-app/kycalendar/internal/resource"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// The authorization matrix: every registered route and every CalDAV operation against every
// kind of caller. TestEveryRouteIsInTheMatrix fails when a route has no row.

type actor string

const (
	anon        actor = "anonymous"
	owner       actor = "owner"
	reader      actor = "reader"
	editor      actor = "editor"
	manager     actor = "manager"
	nonmember   actor = "nonmember"
	admin       actor = "admin"
	deactivated actor = "deactivated"
)

var actors = []actor{anon, owner, reader, editor, manager, nonmember, admin, deactivated}

// allow means authorization let the request through and the handler did not fail: any status
// but 401, 403, 404 or 5xx.
const allow = 0

type expect map[actor]int

var (
	adminOnly    = expect{anon: 401, deactivated: 401, admin: allow, owner: 403, reader: 403, editor: 403, manager: 403, nonmember: 403}
	everyday     = expect{anon: 401, deactivated: 401, admin: 403, owner: allow, reader: allow, editor: allow, manager: allow, nonmember: allow}
	anySession   = expect{anon: 401, deactivated: 401, admin: allow, owner: allow, reader: allow, editor: allow, manager: allow, nonmember: allow}
	grantManager = expect{anon: 401, deactivated: 401, admin: allow, manager: allow, reader: 403, editor: 403, owner: 404, nonmember: 404}
	groupManage  = expect{anon: 401, deactivated: 401, admin: 403, manager: allow, reader: 403, editor: 403, owner: 404, nonmember: 404}
	groupWrite   = expect{anon: 401, deactivated: 401, admin: 403, editor: allow, manager: allow, reader: 403, owner: 404, nonmember: 404}
	groupRead    = expect{anon: 401, deactivated: 401, admin: 403, reader: allow, editor: allow, manager: allow, owner: 404, nonmember: 404}
	// deviceRequired rejects every signed-in caller without X-Ky-Device-Proof (403).
	deviceRequired = expect{anon: 401, deactivated: 401, admin: 403, owner: 403, reader: 403, editor: 403, manager: 403, nonmember: 403}
	// everyday404 is an authenticated everyday route whose target is missing.
	everyday404 = expect{anon: 401, deactivated: 401, admin: 403, owner: 404, reader: 404, editor: 404, manager: 404, nonmember: 404}
	ownerOnly   = expect{anon: 401, deactivated: 401, admin: 403, owner: allow, reader: 404, editor: 404, manager: 404, nonmember: 404}
	// SCIM takes only its bearer token: a session cookie is never enough.
	scimOnly = expect{anon: 401, deactivated: 401, admin: 401, owner: 401, reader: 401, editor: 401, manager: 401, nonmember: 401}
	// KyPost's routes take only its signature, and are absent (404) until KyPost is configured,
	// which no matrix world is; TestKyPostRoutes covers them configured.
	kypostOnly = expect{anon: 404, deactivated: 404, admin: 404, owner: 404, reader: 404, editor: 404, manager: 404, nonmember: 404}
	// multiOnly is a multi-tenant-only route: absent (404) in this single-tenant world.
	multiOnly = kypostOnly
	// MCP takes only a bearer MCP token, likewise.
	mcpOnly = scimOnly
)

// public routes authenticate (or not) by design; they have no authorization to test here.
// Each has its own tests: login and password limits, SSO, settings tiering, the SPA.
// Session-tiered public routes (/api/auth/me, /api/settings) are pinned by TestSessionTieredPublicRoutes.
var public = expect(nil)

// davPatterns are covered by davRows, operation by operation.
var davPatterns = map[string]bool{"/dav/": true, "/.well-known/caldav": true}

type world struct {
	srv     *api.Server
	st      store.Store
	cookies map[actor]*http.Cookie
	tokens  map[actor]string
	passIDs map[actor]string
	mcpIDs  map[actor]string // an MCP token each, for the scope row (the delete row revokes passIDs)
	group   *store.Calendar  // reader, editor and manager each hold their role on it
	tasks   *store.Calendar  // a group task list; reader, editor and manager hold their role on it
	doomed  *store.Calendar  // the group calendar the admin row deletes
	spare   *store.Calendar  // a personal calendar of the owner, deleted by the owner row
	sub     *store.Calendar  // a subscribed calendar of the owner; its link never opens, so no row fetches
	// bookingType is the owner's booking type the edit rows change; doomedType the one deleted.
	bookingType, doomedType string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	srv, st, _ := setupTestServer(t)
	ctx := context.Background()
	w := &world{srv: srv, st: st, cookies: map[actor]*http.Cookie{}, tokens: map[actor]string{}, passIDs: map[actor]string{}, mcpIDs: map[actor]string{}}
	for _, a := range actors[1:] {
		role := "user"
		if a == admin {
			role = "admin"
		}
		w.cookies[a] = loginAs(t, srv, st, string(a), role)
		id, token, hash, err := apppass.Generate()
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AppPasswords().Create(ctx, store.Seed, &store.AppPassword{Scope: store.ScopeDAV, ID: id, UserID: "usr_" + string(a), Label: "matrix", Hash: hash}, 0); err != nil {
			t.Fatal(err)
		}
		w.tokens[a], w.passIDs[a] = token, id
		w.mcpIDs[a], _ = seedToken(t, st, "usr_"+string(a), store.ScopeMCPRead)
	}
	w.group = groupCalendar(t, st, "Team")
	w.doomed = groupCalendar(t, st, "Doomed")
	w.tasks = &store.Calendar{ID: "cal_matrix_tasks", OwnerKind: "group", OwnerID: "cal_matrix_tasks", Slug: "group", Name: "Team tasks", Components: []string{"VTODO"}}
	if err := st.Calendars().CreateCalendar(ctx, w.tasks, 0); err != nil {
		t.Fatal(err)
	}
	for _, a := range []actor{reader, editor, manager} {
		grantRole(t, st, w.group, string(a), "usr_"+string(a))
		grantRole(t, st, w.tasks, string(a), "usr_"+string(a))
	}
	for _, uid := range []string{"seed-task", "doomed-task", "image-task"} {
		data := todoICS(uid)
		if uid == "image-task" {
			data = strings.Replace(data, "END:VTODO", "ATTACH;ENCODING=BASE64;VALUE=BINARY;FMTTYPE=image/png:iVBORw0KGgoAAAANSUhEUg==\r\nEND:VTODO", 1)
		}
		o := &store.CalendarObject{CalendarID: w.tasks.ID, Name: uid + ".ics", Component: "VTODO", UID: uid, Data: []byte(data)}
		if _, err := st.Calendars().PutObject(ctx, o, "", false, store.OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"goal_matrix", "goal_doomed"} {
		if err := st.TaskGoals().CreateGoal(ctx, &store.TaskGoal{ID: id, UserID: "usr_owner", Title: id, Period: "quarter", Starts: "2026-10-01", Ends: "2026-12-31", CreatedAt: time.Now()}, 50); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"view_matrix", "view_doomed"} {
		if err := st.Tasks().CreateView(ctx, &store.TaskView{ID: id, UserID: "usr_owner", Name: id, Query: "{}", CreatedAt: time.Now()}, 50); err != nil {
			t.Fatal(err)
		}
	}
	// Local accounts the People rows change; no row signs in as one. victim takes the reset and
	// the profile edit, which succeed in any order; each role or status row owns its own.
	for _, u := range []*store.User{
		{ID: "usr_victim", Username: "victim", Role: "user", Status: "active", SSOProvider: "local"},
		{ID: "usr_promotee", Username: "promotee", Role: "user", Status: "active", SSOProvider: "local"},
		{ID: "usr_disablee", Username: "disablee", Role: "user", Status: "active", SSOProvider: "local"},
		{ID: "usr_enablee", Username: "enablee", Role: "user", Status: "inactive", SSOProvider: "local"},
		// The reattach row's SSO account: no sign-in is live, so an admin's call is a 409 and
		// changes nothing, whatever order the rows run in.
		{ID: "usr_reattachee", Username: "reattachee", Role: "user", Status: "inactive", SSOProvider: "scim", SSOSubject: "matrix-sub"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	// grp_extra takes grants; grp_matrix takes members and a rename, so no row's membership
	// change can grant a caller access another row expects refused; grp_doomed is deleted.
	for _, g := range []*store.Group{{ID: "grp_extra", DisplayName: "Extra"}, {ID: "grp_matrix", DisplayName: "Matrix"}, {ID: "grp_doomed", DisplayName: "Doomed"}} {
		if err := st.Groups().CreateGroup(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	put := func(name, uid string) {
		o := &store.CalendarObject{CalendarID: w.group.ID, Name: name, Component: "VEVENT", UID: uid, Data: []byte(eventICS(uid))}
		if _, err := st.Calendars().PutObject(ctx, o, "", false, store.OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	put("seed.ics", "seed-uid")
	for _, a := range actors[1:] {
		put(string(a)+"-del.ics", string(a)+"-del")
	}
	// Only the status changes: the session and app password stay, so this proves the status
	// check rather than the revocation (which the SCIM and webhook tests pin).
	u, err := st.Users().GetUserByID(ctx, "usr_deactivated")
	if err != nil {
		t.Fatal(err)
	}
	u.Status = "inactive"
	if err := st.Users().UpdateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	// The spare would otherwise count as the owner's only calendar and suppress the lazily created default.
	if err := davbackend.EnsureDefault(ctx, st, "usr_owner", 0); err != nil {
		t.Fatal(err)
	}
	w.spare = &store.Calendar{ID: "cal_spare_owner", OwnerKind: "user", OwnerID: "usr_owner", Slug: "spare", Name: "Spare"}
	if err := st.Calendars().CreateCalendar(ctx, w.spare, 0); err != nil {
		t.Fatal(err)
	}
	w.sub = &store.Calendar{ID: "cal_sub_owner", OwnerKind: "user", OwnerID: "usr_owner", Slug: "sub", Name: "Work"}
	if err := st.Calendars().CreateSubscribedCalendar(ctx, w.sub, &store.Subscription{URLSealed: "unopenable", URLHost: "matrix.invalid", NextCheckAt: time.Now().Add(time.Hour)}, 0, 0); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"bt_matrix", "bt_doomed"} {
		if err := st.Bookings().CreateType(ctx, &store.BookingType{ID: id, UserID: "usr_owner", Slug: id + strings.Repeat("0", 32-len(id)),
			Title: "Matrix", DurationMin: 30, Zone: "UTC", Windows: `[{"day":1,"start":"09:00","end":"17:00"}]`, NoticeMin: 240, HorizonDays: 30, CalendarID: w.spare.ID}, 20); err != nil {
			t.Fatal(err)
		}
	}
	w.bookingType, w.doomedType = "bt_matrix", "bt_doomed"
	if err := st.Resources().CreateResource(ctx, &resource.Resource{ID: matrixResource, Kind: resource.Room, Name: "Matrix room",
		Audience: resource.Everyone, Approval: resource.Auto, MaxMinutes: 60, HorizonDays: 30, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	return w
}

// matrixResource is the room the resource rows read and write.
const matrixResource = "0123456789abcdef0123456789abcdef"

type apiRow struct {
	method, path, body string
	pathFor            func(a actor) string // overrides path when the target differs per caller
	want               expect
}

// apiRows has exactly one row per registered pattern, keyed by that pattern.
func apiRows(w *world) map[string]apiRow {
	g := "/api/calendars/" + w.group.ID + "/grants"
	return map[string]apiRow{
		"GET /healthz":                              {want: public},
		"GET /livez":                                {want: public},
		"GET /metrics":                              {method: "GET", path: "/metrics", want: adminOnly},
		"GET /readyz":                               {want: public},
		"GET /api/installer/network":                {want: public},
		"POST /api/installer/directory":             {want: public},
		"/api/auth/pow-challenge":                   {want: public},
		"/api/auth/login":                           {want: public},
		"POST /api/auth/signin-route":               {want: public},
		"/api/auth/logout":                          {want: public},
		"/api/auth/me":                              {want: public},
		"/api/sso/kysignon/login":                   {want: public},
		"/api/sso/kysignon/callback":                {want: public},
		"/api/sso/kysignon/sync":                    {want: public},
		"POST /api/sso/kysignon/backchannel-logout": {want: public},
		"/saml/metadata":                            {want: public},
		"/api/settings":                             {want: public},
		"/":                                         {want: public},
		"/api/":                                     {want: public},
		"/api/auth/change-password":                 {method: "POST", path: "/api/auth/change-password", body: "{}", want: anySession},
		"POST /api/backup/drill":                    {method: "POST", path: "/api/backup/drill", want: adminOnly},
		"POST /api/backup/export-capsule":           {method: "POST", path: "/api/backup/export-capsule", want: adminOnly},
		"POST /api/backup/pair-remote":              {method: "POST", path: "/api/backup/pair-remote", body: "{}", want: adminOnly},
		"POST /api/backup/deposit":                  {method: "POST", path: "/api/backup/deposit", want: adminOnly},
		"DELETE /api/backup/pairing":                {method: "DELETE", path: "/api/backup/pairing", want: adminOnly},
		"POST /api/backup/pin-key":                  {method: "POST", path: "/api/backup/pin-key", body: "{}", want: adminOnly},
		"PUT /api/backup/schedule":                  {method: "PUT", path: "/api/backup/schedule", body: "{}", want: adminOnly},
		"GET /api/backup/status":                    {method: "GET", path: "/api/backup/status", want: adminOnly},
		"/api/settings/theme":                       {method: "POST", path: "/api/settings/theme", body: "{}", want: adminOnly},
		"GET /api/settings/rate-limit-networks":     {method: "GET", path: "/api/settings/rate-limit-networks", want: adminOnly},
		"PUT /api/settings/rate-limit-networks":     {method: "PUT", path: "/api/settings/rate-limit-networks", body: `{"networks":""}`, want: adminOnly},
		"/scim/v2":                                  {method: "GET", path: "/scim/v2", want: scimOnly},
		"/scim/v2/":                                 {method: "GET", path: "/scim/v2/Users", want: scimOnly},
		"GET /api/app-passwords":                    {method: "GET", path: "/api/app-passwords", want: everyday},
		// The rest of /api/encryption is absent (404) while content encryption is off, as in every
		// matrix world; TestEncryptedAccountOverCalDAVAndWeb covers it on.
		"GET /api/encryption":                 {method: "GET", path: "/api/encryption", want: everyday},
		"POST /api/encryption/recovery-code":  {method: "POST", path: "/api/encryption/recovery-code", want: everyday404},
		"POST /api/encryption/setup":          {method: "POST", path: "/api/encryption/setup", body: `{}`, want: everyday404},
		"POST /api/encryption/unlock":         {method: "POST", path: "/api/encryption/unlock", body: `{}`, want: everyday404},
		"POST /api/encryption/end-transition": {method: "POST", path: "/api/encryption/end-transition", want: everyday404},
		"POST /api/app-passwords":             {method: "POST", path: "/api/app-passwords", body: `{"label":"matrix-new","scope":"dav"}`, want: everyday},
		// Each caller deletes its own app password; the anonymous caller names a placeholder so
		// the path still matches the pattern instead of falling through to the SPA.
		"DELETE /api/app-passwords/{id}": {method: "DELETE", pathFor: func(a actor) string { return "/api/app-passwords/" + cmp.Or(w.passIDs[a], "none") }, want: everyday},
		"PATCH /api/app-passwords/{id}":  {method: "PATCH", pathFor: func(a actor) string { return "/api/app-passwords/" + cmp.Or(w.mcpIDs[a], "none") }, body: `{"scope":"mcp:write-own"}`, want: everyday},
		// A session cookie never authenticates /mcp; bearer callers are TestMCPAuthorizationMatrix.
		"/mcp":                                           {method: "POST", path: "/mcp", body: `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, want: mcpOnly},
		"GET /agent/skills/kycalendar/SKILL.md":          {want: public},
		"GET /api/admin/calendars":                       {method: "GET", path: "/api/admin/calendars", want: adminOnly},
		"POST /api/admin/calendars":                      {method: "POST", path: "/api/admin/calendars", body: `{"name":"Matrix"}`, want: adminOnly},
		"DELETE /api/admin/calendars/{id}":               {method: "DELETE", path: "/api/admin/calendars/" + w.doomed.ID, want: adminOnly},
		"GET /api/admin/groups":                          {method: "GET", path: "/api/admin/groups", want: adminOnly},
		"POST /api/admin/groups":                         {method: "POST", path: "/api/admin/groups", body: `{"display_name":"Matrix new"}`, want: adminOnly},
		"GET /api/admin/groups/{id}":                     {method: "GET", path: "/api/admin/groups/grp_matrix", want: adminOnly},
		"PATCH /api/admin/groups/{id}":                   {method: "PATCH", path: "/api/admin/groups/grp_matrix", body: `{"display_name":"Matrix"}`, want: adminOnly},
		"DELETE /api/admin/groups/{id}":                  {method: "DELETE", path: "/api/admin/groups/grp_doomed", want: adminOnly},
		"PUT /api/admin/groups/{id}/members/{userId}":    {method: "PUT", path: "/api/admin/groups/grp_matrix/members/usr_nonmember", want: adminOnly},
		"DELETE /api/admin/groups/{id}/members/{userId}": {method: "DELETE", path: "/api/admin/groups/grp_matrix/members/usr_nonmember", want: adminOnly},
		"GET /api/admin/users":                           {method: "GET", path: "/api/admin/users?q=owner", want: adminOnly},
		"POST /api/admin/users":                          {method: "POST", path: "/api/admin/users", body: `{"username":"matrix-new","role":"user"}`, want: adminOnly},
		"POST /api/admin/users/{id}/reset-password":      {method: "POST", path: "/api/admin/users/usr_victim/reset-password", want: adminOnly},
		"PATCH /api/admin/users/{id}":                    {method: "PATCH", path: "/api/admin/users/usr_victim", body: `{"display_name":"Victim"}`, want: adminOnly},
		"POST /api/admin/users/{id}/role":                {method: "POST", path: "/api/admin/users/usr_promotee/role", body: `{"role":"admin"}`, want: adminOnly},
		"POST /api/admin/users/{id}/disable":             {method: "POST", path: "/api/admin/users/usr_disablee/disable", want: adminOnly},
		"POST /api/admin/users/{id}/enable":              {method: "POST", path: "/api/admin/users/usr_enablee/enable", want: adminOnly},
		"POST /api/admin/users/{id}/reattach":            {method: "POST", path: "/api/admin/users/usr_reattachee/reattach", body: `{"binding":"kyidentity https://matrix.example"}`, want: adminOnly},
		"GET /api/admin/audit":                           {method: "GET", path: "/api/admin/audit", want: adminOnly},
		"GET /api/admin/scim":                            {method: "GET", path: "/api/admin/scim", want: adminOnly},
		// Multi-tenant only (tenancy PR 5); this single-tenant world answers 404 to everyone.
		"GET /api/admin/orgs":                       {method: "GET", path: "/api/admin/orgs", want: multiOnly},
		"GET /api/calendars/{id}/grants":            {method: "GET", path: g, want: grantManager},
		"PUT /api/calendars/{id}/grants/{group}":    {method: "PUT", path: g + "/grp_extra", body: `{"role":"reader"}`, want: grantManager},
		"DELETE /api/calendars/{id}/grants/{group}": {method: "DELETE", path: g + "/grp_extra", want: grantManager},
		"GET /api/calendars":                        {method: "GET", path: "/api/calendars", want: everyday},
		"GET /api/export":                           {method: "GET", path: "/api/export", want: everyday},
		"POST /api/calendars":                       {method: "POST", path: "/api/calendars", body: `{"name":"Matrix"}`, want: everyday},
		"PATCH /api/calendars/{id}":                 {method: "PATCH", path: "/api/calendars/" + w.group.ID, body: `{"name":"Team"}`, want: groupManage},
		"DELETE /api/calendars/{id}":                {method: "DELETE", path: "/api/calendars/" + w.spare.ID, want: ownerOnly},
		"GET /api/events":                           {method: "GET", path: "/api/events?start=2026-10-01T00:00:00Z&end=2026-10-31T00:00:00Z", want: everyday},
		"GET /api/admin/signin":                     {method: "GET", path: "/api/admin/signin", want: adminOnly},
		"GET /api/admin/kypost":                     {method: "GET", path: "/api/admin/kypost", want: adminOnly},
		"GET /api/admin/kymessages":                 {method: "GET", path: "/api/admin/kymessages", want: adminOnly},
		"GET /api/suite/apps":                       {method: "GET", path: "/api/suite/apps", want: anySession},
		// http:// is refused before any request, so the admin cell is a 422 without the network.
		"POST /api/admin/signin/test": {method: "POST", path: "/api/admin/signin/test", body: `{"provider":"oidc","display_name":"M","issuer":"http://idp.invalid","client_id":"m"}`, want: adminOnly},
		// none touches no account and leaves sign-in closed, as every other row expects.
		"PUT /api/admin/signin": {method: "PUT", path: "/api/admin/signin", body: `{"provider":"none"}`, want: adminOnly},
		"POST /api/calendars/{id}/events": {method: "POST", path: "/api/calendars/" + w.group.ID + "/events",
			body: `{"title":"M","start":"2026-10-07T09:00:00Z","end":"2026-10-07T10:00:00Z","zone":"UTC"}`, want: groupWrite},
		"PUT /api/events/{cal}/{uid}": {method: "PUT", path: "/api/events/" + w.group.ID + "/seed-uid",
			body: `{"title":"M","start":"2026-10-07T09:00:00Z","end":"2026-10-07T10:00:00Z","zone":"UTC"}`, want: groupWrite},
		"DELETE /api/events/{cal}/{uid}":    {method: "DELETE", path: "/api/events/" + w.group.ID + "/seed-uid?scope=all", want: groupWrite},
		"POST /api/events/{cal}/{uid}/rsvp": {method: "POST", path: "/api/events/" + w.group.ID + "/seed-uid/rsvp", body: `{"partstat":"ACCEPTED"}`, want: groupWrite},
		"GET /api/tasks":                    {method: "GET", path: "/api/tasks?tz=UTC", want: everyday},
		"GET /api/tasks/prefs":              {method: "GET", path: "/api/tasks/prefs", want: everyday},
		"PUT /api/tasks/prefs":              {method: "PUT", path: "/api/tasks/prefs", body: `{"kypost_flags":true}`, want: everyday},
		"POST /api/tasks/flag":              {method: "POST", path: "/api/tasks/flag", body: `{}`, want: kypostOnly},
		"POST /api/calendars/{id}/tasks":    {method: "POST", path: "/api/calendars/" + w.tasks.ID + "/tasks", body: `{"title":"M"}`, want: groupWrite},
		// No If-Match: authorization answers first, then 428 (let through).
		"PATCH /api/tasks/{cal}/{uid}":          {method: "PATCH", path: "/api/tasks/" + w.tasks.ID + "/seed-task", body: `{"status":"COMPLETED"}`, want: groupWrite},
		"DELETE /api/tasks/{cal}/{uid}":         {method: "DELETE", path: "/api/tasks/" + w.tasks.ID + "/doomed-task", want: groupWrite},
		"POST /api/tasks/inbox":                 {method: "POST", path: "/api/tasks/inbox", want: everyday},
		"GET /api/tasks/insights":               {method: "GET", path: "/api/tasks/insights?tz=UTC", want: everyday},
		"GET /api/tasks/goals":                  {method: "GET", path: "/api/tasks/goals", want: everyday},
		"POST /api/tasks/goals":                 {method: "POST", path: "/api/tasks/goals", body: `{"title":"M","period":"quarter","starts":"2026-10-01","ends":"2026-12-31"}`, want: everyday},
		"PUT /api/tasks/goals/{id}":             {method: "PUT", path: "/api/tasks/goals/goal_matrix", body: `{"title":"M","period":"quarter","starts":"2026-10-01","ends":"2026-12-31"}`, want: ownerOnly},
		"DELETE /api/tasks/goals/{id}":          {method: "DELETE", path: "/api/tasks/goals/goal_doomed", want: ownerOnly},
		"GET /api/tasks/goals/{id}/progress":    {method: "GET", path: "/api/tasks/goals/goal_matrix/progress?tz=UTC", want: ownerOnly},
		"GET /api/tasks/{cal}/{uid}/habit":      {method: "GET", path: "/api/tasks/" + w.tasks.ID + "/seed-task/habit?tz=UTC", want: expect{anon: 401, deactivated: 401, admin: 403, reader: allow, editor: allow, manager: allow, owner: 404, nonmember: 404}},
		"GET /api/tasks/stats":                  {method: "GET", path: "/api/tasks/stats?tz=UTC", want: everyday},
		"GET /api/tasks/areas":                  {method: "GET", path: "/api/tasks/areas", want: everyday},
		"PUT /api/tasks/areas":                  {method: "PUT", path: "/api/tasks/areas", body: `[]`, want: everyday},
		"GET /api/tasks/views":                  {method: "GET", path: "/api/tasks/views", want: everyday},
		"POST /api/tasks/views":                 {method: "POST", path: "/api/tasks/views", body: `{"name":"M","query":{}}`, want: everyday},
		"PUT /api/tasks/views/{id}":             {method: "PUT", path: "/api/tasks/views/view_matrix", body: `{"name":"M","query":{"q":"x"}}`, want: ownerOnly},
		"DELETE /api/tasks/views/{id}":          {method: "DELETE", path: "/api/tasks/views/view_doomed", want: ownerOnly},
		"GET /api/tasks/{cal}/{uid}/images/{n}": {method: "GET", path: "/api/tasks/" + w.tasks.ID + "/image-task/images/0", want: expect{anon: 401, deactivated: 401, admin: 403, reader: allow, editor: allow, manager: allow, owner: 404, nonmember: 404}},
		"GET /api/freebusy":                     {method: "GET", path: "/api/freebusy?users=owner@example.com&start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z", want: everyday},
		"GET /api/suite/people":                 {method: "GET", path: "/api/suite/people?q=al", want: everyday},
		"POST /api/suite/chat":                  {method: "POST", path: "/api/suite/chat", body: `{}`, want: everyday}, // 400 before any lookup
		"GET /api/admin/resources":              {method: "GET", path: "/api/admin/resources", want: adminOnly},
		"POST /api/admin/resources":             {method: "POST", path: "/api/admin/resources", body: `{}`, want: adminOnly}, // 400 before any write
		"PUT /api/admin/resources/{id}":         {method: "PUT", path: "/api/admin/resources/" + matrixResource, body: `{}`, want: adminOnly},
		"GET /api/resources":                    {method: "GET", path: "/api/resources", want: everyday},
		"GET /api/resources/{id}/busy":          {method: "GET", path: "/api/resources/" + matrixResource + "/busy?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z", want: everyday},
		"GET /api/resources/requests":           {method: "GET", path: "/api/resources/requests", want: everyday},
		// Nobody approves the matrix room: every everyday caller is answered as if it were missing.
		"POST /api/resources/requests/{id}": {method: "POST", path: "/api/resources/requests/rbk_none", body: `{"decision":"accept"}`, want: everyday404},
		"POST /api/presence":                {method: "POST", path: "/api/presence", body: `{}`, want: everyday}, // 400 before any lookup
		"GET /api/presence/me":              {method: "GET", path: "/api/presence/me", want: everyday},
		"PUT /api/presence/me":              {method: "PUT", path: "/api/presence/me", body: `{}`, want: everyday},
		"GET /api/admin/booking":            {method: "GET", path: "/api/admin/booking", want: adminOnly},
		"PUT /api/admin/booking":            {method: "PUT", path: "/api/admin/booking", body: `{"allowed":false}`, want: adminOnly},
		"GET /api/booking-types":            {method: "GET", path: "/api/booking-types", want: everyday},
		"POST /api/booking-types":           {method: "POST", path: "/api/booking-types", body: `{}`, want: everyday}, // 400 before any write
		// A booking type is its owner's alone: anyone else's request is answered as if it were missing.
		"PUT /api/booking-types/{id}":         {method: "PUT", path: "/api/booking-types/" + w.bookingType, body: `{}`, want: ownerOnly},
		"POST /api/booking-types/{id}/rotate": {method: "POST", path: "/api/booking-types/" + w.bookingType + "/rotate", want: ownerOnly},
		"DELETE /api/booking-types/{id}":      {method: "DELETE", path: "/api/booking-types/" + w.doomedType, want: ownerOnly},
		// Public by design: visitors have no account. TestBooking* pin their switch, CSRF and limits.
		"GET /api/book/{slug}":             {want: public},
		"POST /api/book/{slug}/hold":       {want: public},
		"POST /api/book/confirm/view":      {want: public},
		"POST /api/book/confirm":           {want: public},
		"POST /api/book/manage":            {want: public},
		"POST /api/book/manage/cancel":     {want: public},
		"POST /api/book/manage/reschedule": {want: public},
		"POST /api/itip/inbound":           {method: "POST", path: "/api/itip/inbound", body: `{}`, want: kypostOnly},
		"POST /api/itip/respond":           {method: "POST", path: "/api/itip/respond", body: `{}`, want: kypostOnly},
		"POST /api/kypost/out-of-office":   {method: "POST", path: "/api/kypost/out-of-office", body: `{}`, want: kypostOnly},
		// http:// links are refused before any fetch, so the allowed cells never reach the network.
		"POST /api/subscriptions":          {method: "POST", path: "/api/subscriptions", body: `{"url":"http://matrix.invalid/x.ics","name":"M"}`, want: everyday},
		"PATCH /api/subscriptions/{id}":    {method: "PATCH", path: "/api/subscriptions/" + w.sub.ID, body: `{"url":"http://matrix.invalid/x.ics"}`, want: ownerOnly},
		"POST /api/calendars/{id}/refresh": {method: "POST", path: "/api/calendars/" + w.sub.ID + "/refresh", want: ownerOnly},
		"POST /api/calendars/{id}/import": {method: "POST", path: "/api/calendars/" + w.group.ID + "/import?tz=UTC",
			body: "Subject,Start Date\nMatrix,10/07/2026\n", want: groupWrite},
		// Sealed E2EE v2 sync API (EE13).
		"GET /api/e2ee/v1/calendars":                           {method: "GET", path: "/api/e2ee/v1/calendars", want: everyday},
		"POST /api/e2ee/v1/calendars":                          {method: "POST", path: "/api/e2ee/v1/calendars", body: `{}`, want: everyday},
		"PUT /api/e2ee/v1/calendars/{id}/metadata":             {method: "PUT", path: "/api/e2ee/v1/calendars/" + w.group.ID + "/metadata", body: `{}`, want: groupManage},
		"GET /api/e2ee/v1/calendars/{id}/changes":              {method: "GET", path: "/api/e2ee/v1/calendars/" + w.group.ID + "/changes", want: groupRead},
		"GET /api/e2ee/v1/calendars/{id}/objects/{name}":       {method: "GET", path: "/api/e2ee/v1/calendars/" + w.group.ID + "/objects/seed.ics", want: groupRead},
		"PUT /api/e2ee/v1/calendars/{id}/objects/{name}":       {method: "PUT", path: "/api/e2ee/v1/calendars/" + w.group.ID + "/objects/e2ee-matrix.ics", body: `{}`, want: groupWrite},
		"DELETE /api/e2ee/v1/calendars/{id}/objects/{name}":    {method: "DELETE", path: "/api/e2ee/v1/calendars/" + w.group.ID + "/objects/e2ee-matrix.ics", want: groupWrite},
		"GET /api/e2ee/v1/accounts/me/inbox":                   {method: "GET", path: "/api/e2ee/v1/accounts/me/inbox", want: everyday},
		"DELETE /api/e2ee/v1/accounts/me/inbox/{id}":           {method: "DELETE", path: "/api/e2ee/v1/accounts/me/inbox/inb_none", want: everyday404},
		"POST /api/e2ee/v1/outbox":                             {method: "POST", path: "/api/e2ee/v1/outbox", body: `{}`, want: everyday},
		"GET /api/e2ee/v1/accounts/{userId}/chains/{kind}":     {method: "GET", path: "/api/e2ee/v1/accounts/usr_owner/chains/bundle", want: anySession},
		"POST /api/e2ee/v1/accounts/me/chains/{kind}":          {method: "POST", path: "/api/e2ee/v1/accounts/me/chains/bundle", body: `{}`, want: anySession},
		"POST /api/e2ee/v1/accounts/me/reset":                  {method: "POST", path: "/api/e2ee/v1/accounts/me/reset", body: `{}`, want: anySession},
		"GET /api/e2ee/v1/accounts/me/slots":                   {method: "GET", path: "/api/e2ee/v1/accounts/me/slots", want: anySession},
		"PUT /api/e2ee/v1/accounts/me/slots/{slotId}":          {method: "PUT", path: "/api/e2ee/v1/accounts/me/slots/slot-matrix", body: `{}`, want: anySession},
		"GET /api/e2ee/v1/accounts/me/previous-keys":           {method: "GET", path: "/api/e2ee/v1/accounts/me/previous-keys", want: anySession},
		"PUT /api/e2ee/v1/accounts/me/previous-keys/{version}": {method: "PUT", path: "/api/e2ee/v1/accounts/me/previous-keys/1", body: `{}`, want: deviceRequired},
		"GET /api/e2ee/v1/accounts/me/wraps":                   {method: "GET", path: "/api/e2ee/v1/accounts/me/wraps", want: everyday},
		"GET /api/e2ee/v1/accounts/me/pending-shares":          {method: "GET", path: "/api/e2ee/v1/accounts/me/pending-shares", want: everyday},
		"GET /api/e2ee/v1/org/root":                            {method: "GET", path: "/api/e2ee/v1/org/root", want: anySession},
		"POST /api/e2ee/v1/org/root":                           {method: "POST", path: "/api/e2ee/v1/org/root", body: `{}`, want: deviceRequired},
		"GET /api/e2ee/v1/org/admin-chains":                    {method: "GET", path: "/api/e2ee/v1/org/admin-chains", want: adminOnly},
		"GET /api/e2ee/v1/calendars/{id}/chains/{kind}":        {method: "GET", path: "/api/e2ee/v1/calendars/" + w.group.ID + "/chains/grant", want: expect{anon: 401, deactivated: 401, admin: allow, reader: allow, editor: allow, manager: allow, owner: 404, nonmember: 404}},
		"POST /api/e2ee/v1/calendars/{id}/chains/{kind}":       {method: "POST", path: "/api/e2ee/v1/calendars/" + w.group.ID + "/chains/grant", body: `{}`, want: deviceRequired},
		"GET /api/e2ee/v1/groups/{id}/chains/{kind}":           {method: "GET", path: "/api/e2ee/v1/groups/grp_extra/chains/group", want: expect{anon: 401, deactivated: 401, admin: allow, editor: allow, manager: allow, owner: 404, reader: 404, nonmember: 404}},
		"POST /api/e2ee/v1/groups/{id}/chains/{kind}":          {method: "POST", path: "/api/e2ee/v1/groups/grp_extra/chains/roster", body: `{}`, want: deviceRequired},
	}
}

func check(t *testing.T, got, want int) {
	t.Helper()
	if want == allow {
		if got == 401 || got == 403 || got == 404 || got >= 500 {
			t.Errorf("got %d, want it let through and handled", got)
		}
		return
	}
	if got != want {
		t.Errorf("got %d, want %d", got, want)
	}
}

func TestEveryRouteIsInTheMatrix(t *testing.T) {
	w := newWorld(t)
	rows := apiRows(w)
	routes := api.RoutesForTest(w.srv)
	for _, p := range routes {
		if _, ok := rows[p]; !ok && !davPatterns[p] {
			t.Errorf("route %q has no authorization matrix row", p)
		}
	}
	for p := range rows {
		if !slices.Contains(routes, p) {
			t.Errorf("matrix row %q matches no registered route", p)
		}
	}
	for p := range davPatterns {
		if !slices.Contains(routes, p) {
			t.Errorf("CalDAV pattern %q is not registered", p)
		}
	}
	for p, row := range rows {
		for _, a := range actors {
			if _, ok := row.want[a]; row.want != nil && !ok {
				t.Errorf("row %q has no expectation for %s", p, a)
			}
		}
	}
}

func TestAPIAuthorizationMatrix(t *testing.T) {
	w := newWorld(t)
	for pattern, row := range apiRows(w) {
		if row.want == nil {
			continue
		}
		for _, a := range actors {
			t.Run(pattern+"/"+string(a), func(t *testing.T) {
				path := row.path
				if row.pathFor != nil {
					path = row.pathFor(a)
				}
				check(t, call(t, w.srv, row.method, path, row.body, w.cookies[a]).Code, row.want[a])
			})
		}
	}
}

type davRow struct {
	name, method string
	path         func(me string) string // me is the caller's user ID
	body         string
	header       map[string]string
	want         expect
}

// davExpect fills in the callers every CalDAV row treats alike: no credentials 401, a
// deactivated user 401, an administrator 403.
func davExpect(e expect) expect {
	e[anon], e[deactivated], e[admin] = 401, 401, 403
	return e
}

func TestCalDAVAuthorizationMatrix(t *testing.T) {
	// Each row gets its own world: DAV counts failed logins per IP (10 per 15 minutes), and the
	// anonymous and deactivated callers fail on every row, so a shared server would answer 429.
	// It also keeps one row's writes from leaking into the next.
	var w *world // the current row's world; path funcs read it when called
	name := func(me string) string { return strings.TrimPrefix(me, "usr_") }
	xmlCT := map[string]string{"Content-Type": "application/xml"}
	depth0 := map[string]string{"Content-Type": "application/xml", "Depth": "0"}
	depth1 := map[string]string{"Content-Type": "application/xml", "Depth": "1"}
	newICS := map[string]string{"Content-Type": "text/calendar", "If-None-Match": "*"}
	propfind := `<d:propfind xmlns:d="DAV:"><d:prop><d:displayname/></d:prop></d:propfind>`
	patch := `<d:propertyupdate xmlns:d="DAV:"><d:set><d:prop><d:displayname>Renamed</d:displayname></d:prop></d:set></d:propertyupdate>`
	sync := `<d:sync-collection xmlns:d="DAV:"><d:sync-token></d:sync-token><d:sync-level>1</d:sync-level><d:prop><d:getetag/></d:prop></d:sync-collection>`
	freeBusy := `<c:free-busy-query xmlns:c="urn:ietf:params:xml:ns:caldav"><c:time-range start="20261001T000000Z" end="20261101T000000Z"/></c:free-busy-query>`
	mk := `<c:mkcalendar xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:set><d:prop><d:displayname>x</d:displayname></d:prop></d:set></c:mkcalendar>`
	group := func(me string) string { return "/dav/" + me + "/calendars/_" + w.group.ID + "/" }

	rows := []davRow{
		{"discover", "PROPFIND", func(string) string { return "/.well-known/caldav" }, propfind, depth0,
			davExpect(expect{owner: allow, reader: allow, editor: allow, manager: allow, nonmember: allow})},
		{"home", "PROPFIND", func(me string) string { return "/dav/" + me + "/calendars/" }, propfind, depth1,
			davExpect(expect{owner: 207, reader: 207, editor: 207, manager: 207, nonmember: 207})},
		{"group calendar", "PROPFIND", group, propfind, depth0,
			davExpect(expect{reader: 207, editor: 207, manager: 207, owner: 404, nonmember: 404})},
		{"group sync", "REPORT", group, sync, depth1,
			davExpect(expect{reader: 207, editor: 207, manager: 207, owner: 404, nonmember: 404})},
		{"group free-busy", "REPORT", group, freeBusy, depth1,
			davExpect(expect{reader: 200, editor: 200, manager: 200, owner: 404, nonmember: 404})},
		{"group get", "GET", func(me string) string { return group(me) + "seed.ics" }, "", nil,
			davExpect(expect{reader: 200, editor: 200, manager: 200, owner: 404, nonmember: 404})},
		{"group put", "PUT", func(me string) string { return group(me) + name(me) + "-new.ics" }, "", newICS,
			davExpect(expect{editor: 201, manager: 201, reader: 403, owner: 404, nonmember: 404})},
		{"group delete", "DELETE", func(me string) string { return group(me) + name(me) + "-del.ics" }, "", nil,
			davExpect(expect{editor: 204, manager: 204, reader: 403, owner: 404, nonmember: 404})},
		{"group proppatch", "PROPPATCH", group, patch, xmlCT,
			davExpect(expect{manager: 207, reader: 403, editor: 403, owner: 404, nonmember: 404})},
		{"group collection delete", "DELETE", group, "", nil,
			davExpect(expect{reader: 403, editor: 403, manager: 403, owner: 404, nonmember: 404})},
		{"mkcalendar at a group segment", "MKCALENDAR", func(me string) string { return "/dav/" + me + "/calendars/_cal_" + uuid.NewString() + "/" }, mk, xmlCT,
			davExpect(expect{owner: 403, reader: 403, editor: 403, manager: 403, nonmember: 403})},
		{"owner's calendar", "PROPFIND", func(string) string { return "/dav/usr_owner/calendars/default/" }, propfind, depth0,
			davExpect(expect{owner: 207, reader: 403, editor: 403, manager: 403, nonmember: 403})},
		{"owner's calendar free-busy", "REPORT", func(string) string { return "/dav/usr_owner/calendars/default/" }, freeBusy, depth1,
			davExpect(expect{owner: 200, reader: 403, editor: 403, manager: 403, nonmember: 403})},
		{"owner's calendar put", "PUT", func(me string) string { return "/dav/usr_owner/calendars/default/" + name(me) + "-p.ics" }, "", newICS,
			davExpect(expect{owner: 201, reader: 403, editor: 403, manager: 403, nonmember: 403})},
	}
	for _, row := range rows {
		w = newWorld(t)
		ts := httptest.NewServer(w.srv)
		t.Cleanup(ts.Close)
		for _, a := range actors {
			t.Run(row.name+"/"+string(a), func(t *testing.T) {
				me := "usr_" + string(a)
				body := row.body
				if row.method == "PUT" {
					body = eventICS(row.name + "-" + string(a))
				}
				user, pass := "", ""
				if a != anon {
					user, pass = string(a), w.tokens[a]
				}
				r := rawDAV(t, ts, row.method, row.path(me), user, pass, body, row.header)
				check(t, r.StatusCode, row.want[a])
			})
		}
	}
}

func TestSessionTieredPublicRoutes(t *testing.T) {
	w := newWorld(t)
	for _, a := range actors {
		t.Run("me/"+string(a), func(t *testing.T) {
			rec := call(t, w.srv, "GET", "/api/auth/me", "", w.cookies[a])
			var got struct {
				Authenticated bool `json:"authenticated"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if want := a != anon && a != deactivated; got.Authenticated != want {
				t.Errorf("authenticated = %v, want %v", got.Authenticated, want)
			}
		})
		t.Run("settings/"+string(a), func(t *testing.T) {
			rec := call(t, w.srv, "GET", "/api/settings", "", w.cookies[a])
			if rec.Code != 200 {
				t.Fatalf("got %d, want 200", rec.Code)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if _, has := got["extra_settings"]; has != (a == admin) {
				t.Errorf("extra_settings present = %v, want %v", has, a == admin)
			}
		})
	}
}
