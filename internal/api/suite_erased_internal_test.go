package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// erasedWorld is a multi-tenant server with org-a and org-b, and KyIdentity's list of erased people.
type erasedWorld struct {
	*testing.T
	s     *Server
	idp   *signingIdP
	bound string

	mu    sync.Mutex
	list  []erasedSubject
	size  int      // of a page; 0: everything
	down  bool     // KyIdentity answers 503
	asked []string // the since of every read

	during func() // what happens while KyIdentity is asked
}

func newErasedWorld(t *testing.T) *erasedWorld {
	t.Helper()
	w := &erasedWorld{T: t}
	w.s, w.idp = multiTenantSignIn(t, "org-staff", map[string]string{"org-a": "active", "org-b": "active"})
	var err error
	if w.bound, err = sso.Bound(t.Context(), w.s.store.Settings()); err != nil {
		t.Fatal(err)
	}
	w.idp.suite = func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/suite/erased" {
			http.NotFound(rw, r)
			return
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		w.asked = append(w.asked, r.URL.Query().Get("since"))
		if w.during != nil {
			w.during()
		}
		if w.down {
			rw.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		out := struct {
			Subjects []erasedSubject `json:"subjects"`
			Next     string          `json:"next,omitempty"`
		}{Subjects: []erasedSubject{}}
		for _, e := range w.list {
			if e.Revision <= since {
				continue
			}
			if out.Subjects = append(out.Subjects, e); len(out.Subjects) == w.size {
				out.Next = strconv.FormatInt(e.Revision, 10)
				break
			}
		}
		_ = json.NewEncoder(rw).Encode(out)
	}
	return w
}

// lists replaces KyIdentity's list: "org/person:revision ...".
func (w *erasedWorld) lists(entries string) {
	w.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.list, w.asked = nil, nil
	for _, f := range strings.Fields(entries) {
		who, rev, _ := strings.Cut(f, ":")
		org, sub, _ := strings.Cut(who, "/")
		n, err := strconv.ParseInt(rev, 10, 64)
		if err != nil {
			w.Fatal(err)
		}
		w.list = append(w.list, erasedSubject{Sub: sub, OrgID: org, Revision: n})
	}
}

func (w *erasedWorld) people(who ...string) {
	w.Helper()
	for _, f := range who {
		org, sub, _ := strings.Cut(f, "/")
		if err := w.s.store.Users().CreateUser(w.Context(), &store.User{ID: "usr_" + sub, Username: sub, Role: "user", Status: "active",
			SSOProvider: "kysignon", SSOSubject: sub, SSOIssuer: w.bound, OrgID: store.OrgID(org)}); err != nil {
			w.Fatal(err)
		}
	}
}

// here fails unless exactly want of these people have an account.
func (w *erasedWorld) here(when, all, want string) {
	w.Helper()
	var got []string
	for _, sub := range strings.Fields(all) {
		u, err := w.s.directoryAccount(w.Context(), w.bound, sub)
		if err != nil {
			w.Fatal(err)
		}
		if u != nil {
			if u.Status != "active" {
				w.Errorf("%s: %s is %s", when, sub, u.Status)
			}
			got = append(got, sub)
		}
	}
	if strings.Join(got, " ") != want {
		w.Fatalf("%s: %v have an account, want %s", when, got, want)
	}
}

// run is one run of the job; it returns the reads it made.
func (w *erasedWorld) run() string {
	w.Helper()
	w.mu.Lock()
	w.asked = nil
	w.mu.Unlock()
	w.s.SyncErased(w.Context())
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.asked, " ")
}

// stored reads a setting into v; none leaves it as it is.
func (w *erasedWorld) stored(key string, v any) {
	w.Helper()
	got, err := w.s.store.Settings().GetSettings(w.Context(), key)
	if err != nil {
		w.Fatal(err)
	}
	if raw := got[key]; raw != "" {
		if err := json.Unmarshal([]byte(raw), v); err != nil {
			w.Fatal(err)
		}
	}
}

func (w *erasedWorld) position() (p erasedPosition) {
	w.Helper()
	w.stored(store.ErasedPositionSetting, &p)
	return p
}

func (w *erasedWorld) retry() (r erasedRetry) {
	w.Helper()
	w.stored(store.ErasedRetrySetting, &r)
	return r
}

func (w *erasedWorld) setRetry(r erasedRetry) {
	w.Helper()
	if err := w.s.saveErased(w.Context(), store.ErasedRetrySetting, r); err != nil {
		w.Fatal(err)
	}
}

// due ends the wait after a failure.
func (w *erasedWorld) due() {
	w.Helper()
	r := w.retry()
	r.At = 0
	w.setRetry(r)
}

// setPosition stores the position with a change.
func (w *erasedWorld) setPosition(change func(*erasedPosition)) {
	w.Helper()
	p := w.position()
	change(&p)
	if err := w.s.saveErased(w.Context(), store.ErasedPositionSetting, p); err != nil {
		w.Fatal(err)
	}
}

// failFor is a store in which the erasure of one account fails.
type failFor struct {
	store.Store
	id string
}

type failForUsers struct {
	store.UserStore
	id string
}

func (f failFor) Users() store.UserStore { return failForUsers{f.Store.Users(), f.id} }

func (f failForUsers) DeleteUser(ctx context.Context, id string) error {
	if id == f.id {
		return errors.New("not now")
	}
	return f.UserStore.DeleteUser(ctx, id)
}

// A message that never came is made up for: the person goes, and a sign-in under way brings nobody back. An
// account of another organisation than the entry's loses its access for good and keeps its data. Everybody else
// stays.
func TestALostErasureIsMadeUpFor(t *testing.T) {
	w := newErasedWorld(t)
	w.people("org-a/ann", "org-a/ben", "org-b/cleo", "org-b/dora")
	w.lists("org-a/early:3")
	w.run()
	w.here("nobody of these is erased", "ann ben cleo dora", "ann ben cleo dora")

	w.lists("org-a/early:3 org-a/ann:5 org-a/cleo:6 org-b/nobody:7") // cleo is org-b's
	if got := w.run(); got != "2" {
		t.Errorf("asked since %q, want 2: the entry of the position and what follows", got)
	}
	w.here("ann's message was lost", "ann ben dora", "ben dora")
	revoked := func(update int64) { // each is newer than the last
		t.Helper()
		users := w.s.store.Users()
		// An update that arrives now doesn't activate it.
		if err := users.ResumeSSOUser(t.Context(), "usr_cleo", store.DirectoryOrder{Revision: update, Signed: time.Now().Add(time.Duration(update) * time.Second)}); err != nil {
			t.Fatal(err)
		}
		if u, err := users.GetUserByID(t.Context(), "usr_cleo"); err != nil || u.Status != "inactive" || u.Username != "removed:usr_cleo" {
			t.Fatalf("cleo, erased under another organisation: %+v %v, want the account without its access", u, err)
		}
	}
	revoked(1)
	for _, sub := range []string{"ann", "nobody"} {
		err := w.s.store.Users().CreateUser(t.Context(), &store.User{ID: "usr_again", Username: "again", Role: "user", Status: "active",
			SSOProvider: "kysignon", SSOSubject: sub, SSOIssuer: w.bound, OrgID: "org-b"})
		if sub == "nobody" && !errors.Is(err, store.ErrSubjectEnded) {
			t.Errorf("%s, a sign-in under way: %v", sub, err)
		}
	}
	if got := w.run(); got != "6" || w.position().Revision != 7 {
		t.Errorf("then asked since %q from position %d, want 6 and 7", got, w.position().Revision)
	}
	w.setPosition(func(p *erasedPosition) { p.Began = 1 })
	if got := w.run(); got != "0" || w.position().Revision != 7 {
		t.Errorf("the daily pass asked since %q, position %d", got, w.position().Revision)
	}
	revoked(5)
}

// The whole list is read, page by page, and the position is the last one that is done.
func TestTheErasedListIsReadToItsEnd(t *testing.T) {
	w := newErasedWorld(t)
	w.size = 2
	w.people("org-a/ann", "org-b/ben", "org-a/cleo", "org-b/dora")
	w.lists("org-a/ann:1 org-b/ben:4 org-a/cleo:5 org-a/x:6 org-a/y:9")
	if got := w.run(); got != "0 4 6" || w.position().Revision != 9 {
		t.Errorf("asked since %q, position %d", got, w.position().Revision)
	}
	w.here("after the list", "ann ben cleo dora", "dora")
}

// Whoever can't be erased yet holds the position and nobody else, and is tried again, later each time.
func TestAnErasureThatFailsHoldsThePosition(t *testing.T) {
	w := newErasedWorld(t)
	w.people("org-a/ann", "org-a/ben", "org-b/cleo")
	w.lists("org-a/ann:1 org-a/ben:2 org-b/cleo:3")
	real := w.s.store
	w.s.store = failFor{real, "usr_ben"}
	w.run()
	if u, err := real.Users().GetUserByID(t.Context(), "usr_ben"); err != nil || u.Status != "inactive" {
		t.Fatalf("ben: %+v %v, want an account without access", u, err)
	}
	w.here("ben waits", "ann cleo", "")
	if got := w.position().Revision; got != 1 {
		t.Fatalf("the position is %d, want 1: before ben", got)
	}
	var waits []time.Duration
	for range 7 {
		w.due()
		w.run()
		r := w.retry()
		waits = append(waits, time.Duration(r.Wait)*time.Second)
		if ahead := time.Until(time.Unix(r.At, 0)); ahead <= 0 || ahead > erasedWaitMax {
			t.Fatalf("the next run is %v ahead", ahead)
		}
		if got := w.run(); got != "" {
			t.Fatalf("asked since %q again at once", got)
		}
	}
	if fmt.Sprint(waits) != "[2m0s 4m0s 8m0s 16m0s 30m0s 30m0s 30m0s]" {
		t.Errorf("waits %v", waits)
	}
	w.s.store = real
	w.due()
	w.run()
	w.here("ben can go", "ann ben cleo", "")
	if got := w.position().Revision; got != 3 || w.retry() != (erasedRetry{}) {
		t.Errorf("position %d, retry %+v", got, w.retry())
	}
}

// KyIdentity's failures are not asked about every minute, and lose nothing.
func TestErasedWaitsWhileKyIdentityIsDown(t *testing.T) {
	w := newErasedWorld(t)
	w.people("org-a/ann")
	w.lists("org-a/x:1")
	w.run()
	w.lists("org-a/x:1 org-a/ann:2")
	w.down = true
	if first, second := w.run(), w.run(); first != "0" || second != "" {
		t.Errorf("asked since %q, then %q", first, second)
	}
	if got := w.position().Revision; got != 1 {
		t.Errorf("position %d after a failed read", got)
	}
	// Whichever server is elected next keeps to the same wait, and lengthens it.
	mine := w.s
	other := NewServer(mine.config, mine.store)
	t.Cleanup(other.Close)
	other.signin.Store(mine.signin.Load())
	w.s = other
	if got := w.run(); got != "" {
		t.Errorf("the next elected server asked since %q at once", got)
	}
	w.due()
	if got := w.run(); got != "0" || w.retry().Wait != 240 {
		t.Errorf("when the wait is over it asked since %q, then waits %d s, want 0 and 240", got, w.retry().Wait)
	}
	// A run that ends with the election counts as failed too.
	w.due()
	over, cancel := context.WithCancel(t.Context())
	w.during = cancel
	w.s.SyncErased(over)
	w.during = nil
	w.s = mine
	if got := w.run(); got != "" || w.retry().Wait != 480 {
		t.Errorf("after a run cut short: asked since %q, waits %d s, want nothing and 480", got, w.retry().Wait)
	}
	// A time further ahead than any wait is from a clock that was wrong.
	w.setRetry(erasedRetry{Wait: 120, At: time.Now().Add(erasedWaitMax + time.Hour).Unix()})
	w.down = false
	w.run()
	w.here("KyIdentity is back", "ann", "")
}

// After a restore of KyIdentity the list starts again, with higher numbers or with lower ones: nobody on it is
// passed over, and nobody who isn't on it goes.
func TestAnErasedListThatStartsAgain(t *testing.T) {
	for _, tc := range []struct{ name, list, asked string }{
		{"higher", "org-a/x:1001 org-b/cleo:1002 org-a/ann:1003", "8 0"},
		{"lower", "org-a/x:1 org-b/cleo:2 org-a/ann:3", "8 0"},
		{"lower, then past the position", "org-a/x:1 org-b/cleo:2 org-a/ann:3 org-a/z:12", "8 0"},
		{"another person at the position", "org-a/x:1 org-b/cleo:2 org-a/ann:9 org-a/z:12", "8 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newErasedWorld(t)
			w.people("org-a/ann", "org-a/ben", "org-b/cleo")
			w.lists("org-a/x:4 org-a/y:9")
			w.run()
			if got := w.position().Revision; got != 9 {
				t.Fatalf("position %d", got)
			}
			w.lists(tc.list)
			if got := w.run(); got != tc.asked {
				t.Errorf("asked since %q, want %q", got, tc.asked)
			}
			w.here("the new list", "ann ben cleo", "ben")
			if got, want := w.position().Revision, w.list[len(w.list)-1].Revision; got != want {
				t.Errorf("position %d, want %d", got, want)
			}
		})
	}
	t.Run("empty", func(t *testing.T) {
		w := newErasedWorld(t)
		w.people("org-a/ann")
		w.lists("org-a/y:9")
		w.run()
		w.lists("")
		w.run()
		w.here("an empty list", "ann", "ann")
		w.lists("org-a/ann:1")
		w.run()
		w.here("its first entry", "ann", "")
	})
}

// An entry can appear below the position, when an organisation gets Calendar back: once a day the list is read
// from its start.
func TestTheErasedListIsReadAgainDaily(t *testing.T) {
	w := newErasedWorld(t)
	w.people("org-b/cleo")
	w.lists("org-a/x:9")
	w.run()
	w.lists("org-b/cleo:5 org-a/x:9")
	for _, tc := range []struct {
		ago   time.Duration
		asked string
	}{{erasedAgain - time.Minute, "8"}, {erasedAgain, "0"}, {0, "8"}, {-time.Hour, "0"}} {
		if tc.ago != 0 {
			w.setPosition(func(p *erasedPosition) { p.Began = time.Now().Add(-tc.ago).Unix() })
		}
		if got := w.run(); got != tc.asked {
			t.Errorf("a pass from %v ago: asked since %q, want %q", tc.ago, got, tc.asked)
		}
		if tc.asked == "8" && tc.ago != 0 {
			w.here("not yet", "cleo", "cleo")
		}
	}
	w.here("after a day", "cleo", "")
}

// Several servers may read the list at once: everybody on it goes, nobody else, and no position passes anybody.
func TestServersReadTheErasedListTogether(t *testing.T) {
	w := newErasedWorld(t)
	w.size = 3
	var all, list []string
	for i := range 12 {
		org := []string{"org-a", "org-b"}[i%2]
		sub := fmt.Sprintf("p%02d", i)
		w.people(org + "/" + sub)
		all = append(all, sub)
		if i != 7 {
			list = append(list, fmt.Sprintf("%s/%s:%d", org, sub, i+1))
		}
	}
	w.lists(strings.Join(list, " "))
	servers := []*Server{w.s}
	for range 2 {
		other := NewServer(w.s.config, w.s.store)
		t.Cleanup(other.Close)
		other.signin.Store(w.s.signin.Load())
		servers = append(servers, other)
	}
	var wg sync.WaitGroup
	for _, s := range servers {
		wg.Go(func() {
			if err := s.syncErased(t.Context()); err != nil {
				t.Errorf("one of the servers: %v", err)
			}
		})
	}
	wg.Wait()
	w.here("three servers at once", strings.Join(all, " "), "p07")
	if got := w.position().Revision; got != 12 {
		t.Errorf("position %d, want 12", got)
	}
}

// Nothing is asked in a single-tenant install, without KyIdentity, while a restore's own pass is still to come,
// or while the accounts belong to another provider; a position in another provider's list doesn't count.
func TestWhenTheErasedListIsNotRead(t *testing.T) {
	w := newErasedWorld(t)
	w.people("org-a/ann")
	w.lists("org-a/ann:1")
	settings := w.s.store.Settings()
	set := func(key, value string) {
		t.Helper()
		if err := settings.SetSetting(t.Context(), key, value); err != nil {
			t.Fatal(err)
		}
	}
	none := func(when string) {
		t.Helper()
		if got := w.run(); got != "" {
			t.Errorf("%s: asked since %q", when, got)
		}
		w.here(when, "ann", "ann")
	}
	set(store.ErasedPendingSetting, "1")
	none("a restore's pass is to come")
	if err := settings.DeleteSetting(t.Context(), store.ErasedPendingSetting); err != nil {
		t.Fatal(err)
	}
	set(store.TenancySetting, "single")
	none("single-tenant")
	set(store.TenancySetting, "multi")
	live := w.s.signin.Load()
	w.s.signin.Store(nil)
	none("no provider")
	w.s.signin.Store(sso.NewProvider(sso.KindKyIdentity, "KyIdentity", "https://other.example.com", "kc", "", w.idp.Client()))
	none("another provider than the accounts'")
	w.s.signin.Store(live)
	w.setPosition(func(p *erasedPosition) {
		*p = erasedPosition{Issuer: "kysignon https://other.example.com", Began: time.Now().Unix()}.after(erasedSubject{Sub: "ann", OrgID: "org-a", Revision: 1})
	})
	if got := w.run(); got != "0" {
		t.Errorf("asked since %q with another provider's position", got)
	}
	w.here("our own list", "ann", "")
}
