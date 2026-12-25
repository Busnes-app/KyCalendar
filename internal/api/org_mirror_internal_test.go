package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// orgList answers /api/suite/orgs with orgs (JSON objects, in revision order) and records each
// request's since. A request that already has revision gets none.
type orgList struct {
	mu       sync.Mutex
	status   int
	orgs     string
	revision string
	since    []string
}

func (l *orgList) serve(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.since = append(l.since, r.URL.Query().Get("since"))
	if l.status != 0 {
		w.WriteHeader(l.status)
		return
	}
	orgs := l.orgs
	if l.revision != "" && l.revision == r.URL.Query().Get("since") {
		orgs = ""
	}
	fmt.Fprintf(w, `{"orgs":[%s]}`, orgs)
}

func (l *orgList) set(status int, orgs string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.status, l.orgs = status, orgs
}

func (l *orgList) requests() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.since...)
}

func serves(t *testing.T, s *Server, org store.OrgID) bool {
	t.Helper()
	ok, err := s.store.OrgServes(context.Background(), org)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// A new customer's first sign-in lands before the 60 s poll: the unknown org polls once and the
// sign-in waits for it. An org still unknown after the poll is refused, and asking again at once
// does not poll again.
func TestFirstSignInOfANewOrgWaitsForThePoll(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	list := &orgList{orgs: `{"id":"org-new","status":"active","revision":1,"enabled":true,"quotas":{}}`}
	idp.suite = list.serve

	if code := loginWithOrg(t, s, idp, "alice", "org-new"); code != http.StatusFound && code != http.StatusSeeOther {
		t.Fatalf("first sign-in of a new org: %d", code)
	}
	if u, err := s.store.Users().GetUserBySSO(context.Background(), "kysignon", "alice"); err != nil || store.OrgOf(u) != "org-new" {
		t.Fatalf("account: %+v %v", u, err)
	}
	for range 2 {
		if code := loginWithOrg(t, s, idp, "bob", "org-unlisted"); code != http.StatusForbidden {
			t.Fatalf("unlisted org: %d", code)
		}
	}
	if got := list.requests(); fmt.Sprint(got) != "[0 1]" {
		t.Fatalf("polls (since) %v, want one per unknown org", got)
	}
}

// The poll writes KyIdentity's status, so a suspension stops an org serving and a resume brings
// it back; a failed poll changes nothing; each poll starts after the last one's revision.
func TestOrgPollFollowsKyIdentity(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	list := &orgList{}
	idp.suite = list.serve
	ctx := context.Background()
	org := func(status string, rev int) string {
		return fmt.Sprintf(`{"id":"org-a","status":%q,"revision":%d,"enabled":true,"quotas":{}}`, status, rev)
	}

	list.set(0, org("active", 4))
	s.SyncOrgs(ctx)
	if !serves(t, s, "org-a") {
		t.Fatal("an active org does not serve")
	}
	list.set(0, org("suspended", 7))
	s.SyncOrgs(ctx)
	if serves(t, s, "org-a") {
		t.Fatal("a suspended org serves")
	}
	list.set(http.StatusInternalServerError, "")
	s.SyncOrgs(ctx)
	list.set(0, "")
	s.SyncOrgs(ctx)
	if serves(t, s, "org-a") {
		t.Fatal("a failed or empty poll changed the org")
	}
	// An entry without a quotas object fails the whole poll in suitedir, so nothing invalid lands.
	for _, bad := range []string{`{"id":"org-a","status":"active","revision":8,"enabled":true}`, `{"id":"org-a","status":"active","revision":8,"enabled":true,"quotas":null}`} {
		list.set(0, bad)
		s.SyncOrgs(ctx)
	}
	if serves(t, s, "org-a") {
		t.Fatal("an entry without a quotas object was applied")
	}
	list.set(0, org("active", 9))
	s.SyncOrgs(ctx)
	if !serves(t, s, "org-a") {
		t.Fatal("a resumed org does not serve")
	}
	if got := list.requests(); fmt.Sprint(got) != "[0 4 7 7 7 7 7]" {
		t.Fatalf("polls (since) %v", got)
	}
}

// A sign-in that stops waiting does not cancel the poll it started: the org it named is
// mirrored once that poll answers.
func TestAPollOutlivesTheSignInThatStartedIt(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	defer func(w time.Duration) { orgAskWait = w }(orgAskWait)
	orgAskWait = time.Millisecond
	release, answered := make(chan struct{}), 0
	var mu sync.Mutex
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		answered++
		first := answered == 1
		mu.Unlock()
		if !first {
			w.WriteHeader(http.StatusInternalServerError) // only the first poll can mirror the org
			return
		}
		<-release
		fmt.Fprint(w, `{"orgs":[{"id":"org-new","status":"active","revision":1,"enabled":true,"quotas":{}}]}`)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.awaitOrg(ctx, "org-new")
	cancel() // as a request's context ends with its handler
	if serves(t, s, "org-new") {
		t.Fatal("served before the poll answered")
	}
	close(release)
	s.SyncOrgs(context.Background()) // joins the poll in flight, or runs after it
	if !serves(t, s, "org-new") {
		t.Fatal("the poll was cancelled with the sign-in that stopped waiting")
	}
}

// A single-tenant install has no org list to poll.
func TestSingleTenantNeverPollsOrgs(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", nil)
	if err := s.store.Settings().SetSetting(context.Background(), store.TenancySetting, "single"); err != nil {
		t.Fatal(err)
	}
	list := &orgList{}
	idp.suite = list.serve
	s.SyncOrgs(context.Background())
	if got := list.requests(); len(got) != 0 {
		t.Fatalf("single-tenant polled: %v", got)
	}
}

// A stop ends a poll stuck on KyIdentity: the worker job returns with its context, and
// StopDetached cancels the shared poll so WaitDetached (before the store closes) returns.
func TestAStopEndsAHungPoll(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	reached := make(chan struct{})
	var once sync.Once
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(reached) })
		<-r.Context().Done() // hangs until the poll is cancelled
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := make(chan struct{})
	go func() { s.SyncOrgs(ctx); close(job) }()
	<-reached
	c := s.detached.signal()
	c.L.Lock()
	inFlight := s.detached.n
	c.L.Unlock()
	if inFlight != 1 {
		t.Fatalf("%d detached tasks during a poll, want 1: the store could close under it", inFlight)
	}
	cancel()
	select {
	case <-job:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker job ignored its cancelled context")
	}
	s.StopDetached()
	waited := make(chan struct{})
	go func() { s.WaitDetached(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop waited on a hung poll")
	}
}

// A sign-in that joins a poll begun before its org existed polls once more, so the new org's
// first sign-in still succeeds.
func TestASignInJoiningAnOlderPollPollsAgain(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	reached, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	polls := 0
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		polls++
		first := polls == 1
		mu.Unlock()
		if first { // the worker's poll, begun before org-new existed
			close(reached)
			<-release
			fmt.Fprint(w, `{"orgs":[]}`)
			return
		}
		fmt.Fprint(w, `{"orgs":[{"id":"org-new","status":"active","revision":1,"enabled":true,"quotas":{}}]}`)
	}
	worker := make(chan struct{})
	go func() { s.SyncOrgs(context.Background()); close(worker) }()
	<-reached
	signedIn := make(chan struct{})
	go func() { s.awaitOrg(context.Background(), "org-new"); close(signedIn) }()
	time.Sleep(100 * time.Millisecond) // let the sign-in join the running poll; a shorter wait only weakens the test
	close(release)
	<-worker
	<-signedIn
	if !serves(t, s, "org-new") {
		t.Fatal("a sign-in that joined an older poll was refused")
	}
}

// Two people of a brand-new org signing in together both get in: the second, held off from
// starting a poll of its own, waits for the first one's, and the worker's job shares it too.
func TestTwoSignInsOfANewOrgBothWait(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var polls atomic.Int32
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		polls.Add(1)
		once.Do(func() { close(reached) })
		<-release
		fmt.Fprint(w, `{"orgs":[{"id":"org-new","status":"active","revision":1,"enabled":true,"quotas":{}}]}`)
	}
	first := make(chan struct{})
	go func() { s.awaitOrg(context.Background(), "org-new"); close(first) }()
	<-reached
	second := make(chan bool)
	go func() {
		s.awaitOrg(context.Background(), "org-new")
		ok, _ := s.store.OrgServes(context.Background(), "org-new")
		second <- ok
	}()
	worker := make(chan struct{})
	go func() { s.SyncOrgs(context.Background()); close(worker) }()
	time.Sleep(100 * time.Millisecond) // a second sign-in that does not wait answers within this
	close(release)
	<-first
	<-worker
	if !<-second {
		t.Fatal("the second sign-in did not wait for the poll in flight")
	}
	if n := polls.Load(); n != 1 {
		t.Fatalf("%d polls, want the worker and both sign-ins to share one", n)
	}
}

// When the poll reports an org deleted, the purge job removes its accounts and keeps the
// tombstone, so a later sign-in naming it is still refused.
func TestADeletedOrgIsPurgedAfterThePoll(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	list := &orgList{orgs: `{"id":"org-a","status":"active","revision":1,"enabled":true,"quotas":{}}`}
	idp.suite = list.serve
	ctx := context.Background()
	if code := loginWithOrg(t, s, idp, "alice", "org-a"); code != http.StatusFound && code != http.StatusSeeOther {
		t.Fatalf("sign-in: %d", code)
	}
	list.set(0, `{"id":"org-a","status":"deleted","revision":2,"enabled":false,"quotas":{}}`)
	s.SyncOrgs(ctx)
	s.PurgeDeletedOrgs(ctx)
	if _, err := s.store.Users().GetUserBySSO(ctx, "kysignon", "alice"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("alice after the purge: %v", err)
	}
	if code := loginWithOrg(t, s, idp, "alice", "org-a"); code != http.StatusForbidden {
		t.Fatalf("sign-in naming a purged org: %d", code)
	}
	if _, err := s.store.Users().GetUserBySSO(ctx, "kysignon", "alice"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a sign-in recreated a purged org's account: %v", err)
	}
}

// A listing longer than suitedir's page bound comes back cut short; the poll keeps listing until
// it reaches the end, so every org is mirrored and fresh. With KyIdentity unreachable past
// store.OrgFresh nothing serves, and the next complete answer, even an empty one, restores it.
func TestOrgPollReachesTheEndAndAgesOut(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	const total = 150 // past suitedir's 100-page bound at one org a page
	var mu sync.Mutex
	down := false
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		n, _ := strconv.Atoi(cmp.Or(r.URL.Query().Get("cursor"), r.URL.Query().Get("since")))
		if n >= total {
			fmt.Fprint(w, `{"orgs":[]}`)
			return
		}
		next := strconv.Itoa(n + 1)
		if n+1 == total {
			next = ""
		}
		fmt.Fprintf(w, `{"orgs":[{"id":"org-%d","status":"active","revision":%d,"enabled":true,"quotas":{}}],"next":%q}`, n+1, n+1, next)
	}
	ctx := context.Background()
	s.SyncOrgs(ctx)
	for _, id := range []store.OrgID{"org-1", "org-100", "org-150"} {
		if !serves(t, s, id) {
			t.Fatalf("%s is not mirrored after the poll", id)
		}
	}

	if _, err := rawSQL(t, s).Exec(fmt.Sprintf(`UPDATE orgs SET seen_at = seen_at - %d`, int(store.OrgFresh.Seconds())+1)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	down = true
	mu.Unlock()
	s.SyncOrgs(ctx)
	if serves(t, s, "org-1") || !serves(t, s, "org-staff") {
		t.Fatal("past OrgFresh with KyIdentity down, a customer org serves or the staff org does not")
	}
	mu.Lock()
	down = false
	mu.Unlock()
	s.SyncOrgs(ctx) // from the cursor at 150: an empty, complete answer
	if !serves(t, s, "org-1") {
		t.Fatal("an empty complete poll did not restore a fresh answer")
	}
}

// After a restore no org answers until every person KyIdentity lists as erased is deleted again:
// a failed erased read leaves the restored orgs unserved, and an entry naming another org than
// the account's deletes nothing.
func TestRestoreDeletesErasedSubjectsBeforeServing(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-b": "active"})
	for sub, org := range map[string]string{"alice": "org-a", "bob": "org-a", "carol": "org-b"} {
		if code := loginWithOrg(t, s, idp, sub, org); code != http.StatusFound {
			t.Fatalf("sign-in of %s: %d", sub, code)
		}
	}
	var mu sync.Mutex
	erasedUp, erasedReads := false, 0
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/suite/erased":
			erasedReads++
			if !erasedUp {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"subjects":[{"sub":"alice","org_id":"org-a","revision":1},{"sub":"carol","org_id":"org-a","revision":2}]}`)
		case "/api/suite/orgs":
			fmt.Fprint(w, `{"orgs":[{"id":"org-a","status":"active","revision":1,"enabled":true,"quotas":{}},{"id":"org-b","status":"active","revision":2,"enabled":true,"quotas":{}}]}`)
		default:
			http.NotFound(w, r)
		}
	}
	ctx := context.Background()
	if err := s.store.ResetAfterRestore(ctx); err != nil {
		t.Fatal(err)
	}
	exists := func(sub string) bool {
		t.Helper()
		bound, err := sso.Bound(ctx, s.store.Settings())
		if err != nil {
			t.Fatal(err)
		}
		u, err := s.directoryAccount(ctx, bound, sub)
		if err != nil {
			t.Fatal(err)
		}
		return u != nil
	}

	s.SyncOrgs(ctx)
	if serves(t, s, "org-a") || !exists("alice") {
		t.Fatal("a restored org served, or an account went, before the erased list was read")
	}
	mu.Lock()
	erasedUp = true
	mu.Unlock()
	s.SyncOrgs(ctx)
	if exists("alice") || !exists("bob") || !exists("carol") {
		t.Fatalf("after the erased read: alice %t bob %t carol %t, want only alice gone", exists("alice"), exists("bob"), exists("carol"))
	}
	if !serves(t, s, "org-a") || !serves(t, s, "org-b") {
		t.Fatal("the restored orgs do not serve after the erased read")
	}
	s.SyncOrgs(ctx)
	if erasedReads != 2 {
		t.Fatalf("%d erased reads, want 2: one failed, one after the restore, none once done", erasedReads)
	}
}

// A poll's time is too short for a long list of the erased: the next poll goes on where the last one ended, a later
// restore starts over, and no org serves before the list is through.
func TestTheErasedListGoesOnWhereItStopped(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active"})
	var mu sync.Mutex
	var asked []string
	up := false
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/api/suite/erased" {
			fmt.Fprint(w, `{"orgs":[{"id":"org-a","status":"active","revision":1,"enabled":true,"quotas":{}}]}`)
			return
		}
		since := r.URL.Query().Get("since")
		asked = append(asked, since)
		switch {
		case since == "0":
			fmt.Fprint(w, `{"subjects":[{"sub":"ann","org_id":"org-a","revision":3},{"sub":"ben","org_id":"org-a","revision":7}],"next":"7"}`)
		case up:
			fmt.Fprint(w, `{"subjects":[{"sub":"cleo","org_id":"org-a","revision":9}]}`)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}
	for range 2 { // two restores
		mu.Lock()
		asked, up = nil, false
		mu.Unlock()
		if err := s.store.ResetAfterRestore(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.SyncOrgs(t.Context())
		s.SyncOrgs(t.Context())
		if serves(t, s, "org-a") {
			t.Fatal("serves with half the list")
		}
		mu.Lock()
		up = true
		mu.Unlock()
		s.SyncOrgs(t.Context())
		s.SyncOrgs(t.Context())
		if got := strings.Join(asked, " "); got != "0 7 7 7" || !serves(t, s, "org-a") {
			t.Fatalf("asked since %s, want 0 7 7 7; serves %t", got, serves(t, s, "org-a"))
		}
	}
}

// Erased since the backup, with no account in it: a sign-in under way makes none afterwards, and the account
// of one that is faster than the read goes too.
func TestARestoreKeepsTheErasedOut(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active"})
	idp.suite = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/suite/erased" {
			fmt.Fprint(w, `{"subjects":[{"sub":"ben","org_id":"org-a","revision":1},{"sub":"cleo","org_id":"org-a","revision":2}]}`)
			return
		}
		fmt.Fprint(w, `{"orgs":[{"id":"org-a","status":"active","revision":1,"enabled":true,"quotas":{}}]}`)
	}
	ctx := t.Context()
	bound, err := sso.Bound(ctx, s.store.Settings())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.ResetAfterRestore(ctx); err != nil {
		t.Fatal(err)
	}
	real := s.store
	person := func(sub string) *store.User {
		return &store.User{ID: "usr_" + sub, Username: sub, Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: sub, SSOIssuer: bound, OrgID: "org-a"}
	}
	reads := 0
	s.store = fasterSignIn{real, func() {
		if reads++; reads == 2 {
			if err := real.Users().CreateUser(ctx, person("cleo")); err != nil {
				t.Error(err)
			}
		}
	}}
	s.SyncOrgs(ctx)
	s.store = real
	if !serves(t, s, "org-a") {
		t.Fatal("the restored org doesn't serve")
	}
	for _, sub := range []string{"ben", "cleo"} {
		if u, err := s.directoryAccount(ctx, bound, sub); err != nil || u != nil {
			t.Errorf("%s: %+v %v", sub, u, err)
		}
		if err := s.store.Users().CreateUser(ctx, person(sub)); !errors.Is(err, store.ErrSubjectEnded) {
			t.Errorf("%s, a sign-in under way: %v", sub, err)
		}
	}
}

// A malformed erased answer fails the whole read: nothing is deleted and the restored orgs stay
// unserved.
func TestAMalformedErasedAnswerDeletesNothing(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active"})
	if code := loginWithOrg(t, s, idp, "alice", "org-a"); code != http.StatusFound {
		t.Fatalf("sign-in: %d", code)
	}
	ctx := context.Background()
	bound, err := sso.Bound(ctx, s.store.Settings())
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"subjects":[{"sub":"alice","org_id":"org-a","revision":2},{"sub":"x","org_id":"org-a","revision":1}]}`, // out of order
		`{"subjects":[{"sub":"alice","org_id":"","revision":1}]}`,
		`{"subjects":null}`,
		`{"subjects":[{"sub":"alice","org_id":"org-a","revision":1}],"next":"9"}`, // cursor not at the last entry
	} {
		idp.suite = func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/suite/erased" {
				fmt.Fprint(w, bad)
				return
			}
			fmt.Fprint(w, `{"orgs":[{"id":"org-a","status":"active","revision":1,"enabled":true,"quotas":{}}]}`)
		}
		if err := s.store.ResetAfterRestore(ctx); err != nil {
			t.Fatal(err)
		}
		s.SyncOrgs(ctx)
		if u, err := s.directoryAccount(ctx, bound, "alice"); err != nil || u == nil || serves(t, s, "org-a") {
			t.Fatalf("%s: account %v (%v), org-a serves %t", bad, u, err, serves(t, s, "org-a"))
		}
	}
}

// Cells (tenancy spec, C5): the poll mirrors each org's home_region, and with cells set only
// an org of a served cell serves; the staff org always does.
func TestOrgPollMirrorsTheCell(t *testing.T) {
	s, idp := multiTenantSignIn(t, "org-staff", map[string]string{"org-staff": "active"})
	list := &orgList{orgs: `{"id":"org-here","status":"active","revision":1,"enabled":true,"quotas":{},"home_region":"us-east-2"},
{"id":"org-there","status":"active","revision":2,"enabled":true,"quotas":{},"home_region":"us-east-1"}`}
	idp.suite = list.serve
	if err := s.store.ServeCells([]string{"us-east-2"}); err != nil {
		t.Fatal(err)
	}
	s.SyncOrgs(context.Background())
	for org, want := range map[store.OrgID]bool{"org-here": true, "org-there": false, "org-staff": true} {
		if got := serves(t, s, org); got != want {
			t.Errorf("%s serves %t, want %t", org, got, want)
		}
	}
	if code := loginWithOrg(t, s, idp, "alice", "org-there"); code != http.StatusForbidden {
		t.Fatalf("sign-in of another cell's org: %d", code)
	}
}
