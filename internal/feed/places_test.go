package feed

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// A party never holds more than its share, however many links it has, and a free place goes to who holds the
// fewest, then to who waited longest.
func TestPlacesAreShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlaces(maxPlaces, maxPerParty)
		var got []string
		ask := func(name string) {
			party, _, _ := strings.Cut(name, "-")
			go func() {
				if p.take(t.Context(), party) == nil {
					got = append(got, name)
				}
			}()
			synctest.Wait()
		}
		want := func(names ...string) {
			t.Helper()
			synctest.Wait()
			if !slices.Equal(got, names) {
				t.Fatalf("places went to %v, want %v", got, names)
			}
		}
		for i := range 5 {
			ask(fmt.Sprintf("a-%d", i))
		}
		want("a-0", "a-1")
		ask("b-0")
		ask("c-0")
		want("a-0", "a-1", "b-0", "c-0")
		ask("b-1")
		ask("d-0")
		p.give("a") // a, b and c hold one each, d none
		want("a-0", "a-1", "b-0", "c-0", "d-0")
		p.give("d") // a waited longest
		want("a-0", "a-1", "b-0", "c-0", "d-0", "a-2")
		p.give("c")
		want("a-0", "a-1", "b-0", "c-0", "d-0", "a-2", "b-1")
		for _, party := range []string{"a", "a", "b", "b", "a", "a"} {
			p.give(party)
			synctest.Wait()
		}
		if p.taken != 0 || len(p.held) != 0 || len(p.waiting) != 0 {
			t.Errorf("left over: %d taken, %v held, %d waiting", p.taken, p.held, len(p.waiting))
		}
	})
}

// Whoever keeps coming takes turns with the others for a single place, so nobody waits longer than the one
// before them and theirs: here one party brings twice what the place can take, and another one now and then.
func TestTheOnlyPlaceIsSharedInTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlaces(1, 1)
		const store = 2 * time.Second
		var wg sync.WaitGroup
		var mu sync.Mutex
		served, busy := map[string]int{}, map[string]int{}
		var longest time.Duration
		ask := func(party string) {
			wg.Go(func() {
				start := time.Now()
				err := p.take(t.Context(), party)
				mu.Lock()
				if err != nil {
					busy[party]++
					mu.Unlock()
					return
				}
				served[party]++
				if party == "b" {
					longest = max(longest, time.Since(start))
				}
				mu.Unlock()
				time.Sleep(store)
				p.give(party)
			})
		}
		wg.Go(func() {
			for range 120 {
				ask("a")
				time.Sleep(store / 2)
			}
		})
		time.Sleep(30*time.Second + time.Millisecond) // a's links fill the queue
		for range 10 {
			ask("b")
			time.Sleep(7 * time.Second)
		}
		wg.Wait()
		if served["b"] != 10 || longest > 2*store {
			t.Errorf("b got the place %d times of 10, after %v at most; want each time, within %v", served["b"], longest, 2*store)
		}
		if busy["a"] == 0 {
			t.Error("a's links all got the place: the test shows nothing")
		}
		if len(p.last) != 0 {
			t.Errorf("%v remembered with nobody there", p.last)
		}
	})
}

// A party that has nothing waiting and holds nothing isn't new when it comes back while others wait: it doesn't
// get ahead of one served longer ago.
func TestLeavingGivesNoNewTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlaces(1, 1)
		var got []string
		ask := func(ctx context.Context, party string) {
			go func() {
				if p.take(ctx, party) == nil {
					got = append(got, party)
				}
			}()
			synctest.Wait()
		}
		give := func(party string) {
			p.give(party)
			synctest.Wait()
		}
		ask(t.Context(), "b")
		ask(t.Context(), "a")
		give("b")
		ask(t.Context(), "b")
		ask(t.Context(), "c")
		left, leave := context.WithCancel(t.Context())
		ask(left, "a")
		give("a") // c was never served
		leave()
		synctest.Wait()
		ask(t.Context(), "a")
		give("c")
		if want := []string{"b", "a", "c", "b"}; !slices.Equal(got, want) {
			t.Errorf("the place went to %v, want %v", got, want)
		}
		give("b")
		give("a")
		if len(p.last) != 0 {
			t.Errorf("%v remembered with nobody there", p.last)
		}
	})
}

// A place that is never free for a moment, as on a busy server, doesn't make it remember everybody it served.
func TestABusyPlaceForgetsWhoIsLongGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlaces(1, 1)
		const store = 2 * time.Second
		party := func(i int) string { return fmt.Sprintf("p-%d", i) }
		if err := p.take(t.Context(), party(0)); err != nil {
			t.Fatal(err)
		}
		most := 0
		for i := range 1000 {
			go func() {
				if err := p.take(t.Context(), party(i+1)); err != nil {
					t.Error(err)
				}
			}()
			time.Sleep(store)
			p.give(party(i))
			synctest.Wait()
			if p.taken != 1 {
				t.Fatalf("after %d: %d places taken, want the next one there", i, p.taken)
			}
			most = max(most, len(p.last))
		}
		if want := int(placeWait/store) + 2; most > want {
			t.Errorf("%d remembered, want those of the last %v, %d at most", most, placeWait, want)
		}
	})
}

// Nobody is forgotten before a party served earlier: here a was served after x and is long gone, but x still
// held its place. When both come back, neither is new, and x is next although a came first.
func TestForgettingGivesNoNewTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlaces(2, 1)
		var got []string
		ask := func(party string) {
			go func() {
				if p.take(t.Context(), party) == nil {
					got = append(got, party)
				}
			}()
			synctest.Wait()
		}
		give := func(party string) {
			p.give(party)
			synctest.Wait()
		}
		ask("x")
		ask("a")
		give("a")
		ask("y")
		time.Sleep(placeWait + time.Second)
		give("y") // a could be forgotten here, but for x
		ask("z")
		give("x")
		ask("w")
		ask("a")
		ask("x")
		give("z")
		if want := []string{"x", "a", "y", "z", "w", "x"}; !slices.Equal(got, want) {
			t.Errorf("the places went to %v, want %v", got, want)
		}
		give("w")
		give("x")
		give("a")
		if len(p.last) != 0 {
			t.Errorf("%v remembered with nobody there", p.last)
		}
	})
}

// Who gets no place in time is told so, and doesn't keep a turn.
func TestAWaitForAPlaceEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPlaces(maxPlaces, maxPerParty)
		for range maxPerParty {
			if err := p.take(t.Context(), "a"); err != nil {
				t.Fatal(err)
			}
		}
		start := time.Now()
		if err := p.take(t.Context(), "a"); !errors.Is(err, ErrBusy) || time.Since(start) != placeWait {
			t.Errorf("%v after %v, want ErrBusy after %v", err, time.Since(start), placeWait)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := p.take(ctx, "a"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a caller who left: %v", err)
		}
		if len(p.waiting) != 0 {
			t.Errorf("%d still wait", len(p.waiting))
		}
	})
}

// due is a store that holds only due subscriptions, in their order.
type due struct {
	store.Store
	store.CalendarStore
	mu       sync.Mutex
	subs     []*store.Subscription
	claimed  map[string]bool
	checked  map[string]*store.Subscription
	released map[string]int
	paused   func(id string) (bool, error)
}

func (d *due) Calendars() store.CalendarStore { return d }

func (d *due) DueSubscriptions(_ context.Context, _ time.Time, limit int) ([]*store.Subscription, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []*store.Subscription
	for _, s := range d.subs {
		if !d.claimed[s.CalendarID] && d.checked[s.CalendarID] == nil && len(out) < limit {
			c := *s
			out = append(out, &c)
		}
	}
	return out, nil
}

func (d *due) ClaimDueSubscription(_ context.Context, id string, _ time.Time) (store.Claim, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.claimed[id] || d.checked[id] != nil {
		return "", nil
	}
	d.claimed[id] = true
	return "of-" + store.Claim(id), nil
}

func (d *due) ReleaseSubscription(_ context.Context, id string, _ store.Claim) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.claimed[id] = false
	d.released[id]++
	return nil
}

func (d *due) GetSubscription(_ context.Context, id string) (*store.Subscription, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.subs {
		if s.CalendarID == id {
			c := *s
			return &c, nil
		}
	}
	return nil, store.ErrNotFound
}

func (d *due) SubscriptionPaused(_ context.Context, id string) (bool, error) {
	if d.paused == nil {
		return false, nil
	}
	return d.paused(id)
}

func (d *due) RecordSubscriptionCheck(ctx context.Context, s *store.Subscription) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.claimed[s.CalendarID] && s.Claim != "of-"+store.Claim(s.CalendarID) {
		return store.ErrClaimLost
	}
	d.checked[s.CalendarID], d.claimed[s.CalendarID] = s, false
	return nil
}

func (d *due) count(prefix string) (n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id := range d.checked {
		if strings.HasPrefix(id, prefix) {
			n++
		}
	}
	return n
}

// feeds is a hosted refresher over a server whose /slow links answer only once open is closed, and whose other
// links have nothing new. slow counts the requests to /slow links that wait now, and the most at once.
type feeds struct {
	r         *Refresher
	d         *due
	url       string
	open      chan struct{}
	mu        sync.Mutex
	slow, top int
	hits      int
}

func newFeeds(t *testing.T) *feeds {
	f := &feeds{open: make(chan struct{}), d: &due{claimed: map[string]bool{}, checked: map[string]*store.Subscription{}, released: map[string]int{}}}
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits++
		f.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/slow") {
			f.wait(1)
			select {
			case <-f.open:
			case <-r.Context().Done():
			}
			f.wait(-1)
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	t.Cleanup(ts.Close)
	f.url = ts.URL
	f.r = &Refresher{Store: f.d, Key: make([]byte, 32), Client: tlsClient(ts, allowAll), Sealed: true}
	old := loading
	loading = newPlaces(maxPlaces, maxPerParty)
	t.Cleanup(func() { loading = old })
	return f
}

func (f *feeds) wait(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.slow += n
	f.top = max(f.top, f.slow)
}

func (f *feeds) add(t *testing.T, org store.OrgID, id, path string) {
	t.Helper()
	sealed, err := Seal(f.r.Key, f.url+path)
	if err != nil {
		t.Fatal(err)
	}
	f.d.subs = append(f.d.subs, &store.Subscription{CalendarID: id, OrgID: org, OwnerID: "u-" + id, URLSealed: sealed})
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within 5 s: %s", what)
		}
	}
}

// An organisation whose links don't answer keeps its share of the places and no more: the links of the others
// go on, those of the refresh loop and those loaded by hand.
func TestSlowLinksOfOneOrgDelayNobodyElse(t *testing.T) {
	f := newFeeds(t)
	for i := range 30 { // more than one batch, all due before the others
		f.add(t, "slow", fmt.Sprintf("s-%d", i), "/slow")
	}
	for i := range 10 {
		f.add(t, "quick", fmt.Sprintf("q-%d", i), "/quick")
	}
	// As the store lists them: the organisations in turn.
	slices.SortStableFunc(f.d.subs, func(a, b *store.Subscription) int { return turn(a) - turn(b) })
	done := make(chan struct{})
	go func() { defer close(done); f.r.RunDue(t.Context()) }()
	eventually(t, "the other organisation's links are checked", func() bool { return f.d.count("q-") == 10 })
	if n := f.d.count("s-"); n != 0 {
		t.Fatalf("%d slow links were done already: the test shows nothing", n)
	}
	byHand := func(org store.OrgID, path string) error {
		_, _, err := f.r.Load(t.Context(), func() error { return nil }, org, "u", "c", "h", f.url+path, "", "")
		return err
	}
	start := time.Now()
	if err := byHand("quick", "/quick"); err != nil || time.Since(start) > time.Second {
		t.Errorf("a link by hand of the other organisation: %v after %v", err, time.Since(start))
	}
	// Links by hand count too.
	defer func(d time.Duration) { placeWait = d }(placeWait)
	placeWait = 50 * time.Millisecond
	if err := byHand("slow", "/quick"); !errors.Is(err, ErrBusy) {
		t.Errorf("a third place for the slow organisation: %v, want ErrBusy", err)
	}
	close(f.open)
	<-done
	if n := f.d.count("s-"); n != 30 || f.top != maxPerParty {
		t.Errorf("%d slow links checked, %d at once; want 30, %d at once", n, f.top, maxPerParty)
	}
}

func turn(s *store.Subscription) (n int) {
	_, _ = fmt.Sscanf(s.CalendarID[2:], "%d", &n)
	return n
}

// A link that doesn't answer gives its place back, and that is its failure.
func TestASlowLinkEnds(t *testing.T) {
	f := newFeeds(t)
	defer func(d time.Duration) { linkTime = d }(linkTime)
	linkTime = 100 * time.Millisecond
	f.add(t, "o", "c", "/slow")
	f.r.RunDue(t.Context())
	if s := f.d.checked["c"]; s == nil || s.Failures != 1 || s.Error != string(errSlow) {
		t.Errorf("recorded %+v, want one failure, %q", s, errSlow)
	}
}

// A server that stops, or no longer runs the jobs, ends the checks under way and starts no other. Their claims go.
func TestAStopEndsTheRun(t *testing.T) {
	f := newFeeds(t)
	for i := range 10 {
		f.add(t, store.OrgID(fmt.Sprintf("o-%d", i)), fmt.Sprintf("s-%d", i), "/slow")
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.r.RunDue(ctx) }()
	slow := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.slow }
	eventually(t, "all places are in use", func() bool { return slow() == maxPlaces })
	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the run goes on 5 s after the stop")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if f.hits != maxPlaces || len(f.d.checked) != 0 || len(f.d.released) != maxPlaces {
		t.Errorf("%d links loaded, %d recorded, %d claims released; want %d, none, %d", f.hits, len(f.d.checked), len(f.d.released), maxPlaces, maxPlaces)
	}
}

// A check that got no place says nothing about the link: it stays due, and another server may take it.
func TestABusyServerIsNoFailureOfTheLink(t *testing.T) {
	f := newFeeds(t)
	defer func(d time.Duration) { placeWait = d }(placeWait)
	placeWait = 20 * time.Millisecond
	for range maxPerParty {
		if err := loading.take(t.Context(), "o"); err != nil {
			t.Fatal(err)
		}
	}
	f.add(t, "o", "c", "/quick")
	f.r.RunDue(t.Context())
	if f.hits != 0 || f.d.checked["c"] != nil || f.d.released["c"] != 1 {
		t.Errorf("%d fetches, recorded %+v, released %d times; want none, nothing, once", f.hits, f.d.checked["c"], f.d.released["c"])
	}
	loading.give("o")
	f.r.RunDue(t.Context())
	if f.d.checked["c"] == nil {
		t.Error("with a place free it wasn't checked")
	}
}

// Links that stay due after their check are tried once in a run and don't hide the ones behind them.
func TestLinksThatStayDueHideNoOthers(t *testing.T) {
	f := newFeeds(t)
	asked := map[string]int{}
	f.d.paused = func(id string) (bool, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		asked[id]++
		if strings.HasPrefix(id, "x-") {
			return false, errors.New("unread")
		}
		return false, nil
	}
	for i := range 3 * batch {
		f.add(t, store.OrgID(fmt.Sprintf("o-%d", i)), fmt.Sprintf("x-%d", i), "/quick")
	}
	f.add(t, "last", "last", "/quick")
	f.r.RunDue(t.Context())
	if f.d.count("last") != 1 {
		t.Error("the last link wasn't checked")
	}
	for id, n := range asked {
		if n != 1 {
			t.Errorf("%s was tried %d times in one run", id, n)
		}
	}
}

// A link another server claimed since the list is left to it.
func TestAClaimedLinkIsLeftAlone(t *testing.T) {
	f := newFeeds(t)
	f.add(t, "o", "c", "/quick")
	f.d.claimed["c"] = true
	f.r.checkDue(t.Context(), f.d.subs[0])
	if f.hits != 0 || f.d.released["c"] != 0 {
		t.Errorf("%d fetches, released %d times, want none", f.hits, f.d.released["c"])
	}
}

// A check works on the subscription as it is once claimed, not as it was when somebody read it: with the link
// it has now, and not at all for a former owner.
func TestACheckReadsTheLinkAgain(t *testing.T) {
	f := newFeeds(t)
	f.add(t, "o", "c", "/quick")
	read := *f.d.subs[0]
	read.URLSealed, read.ETag, read.Claim = "the link before", "its validator", "mine"
	if err := f.r.Check(t.Context(), &read, time.Now()); err != nil || f.hits != 1 {
		t.Errorf("%d fetches %v, want one", f.hits, err)
	}
	if got := f.d.checked["c"]; got == nil || got.Error != "" || got.ETag != "" || got.URLSealed != f.d.subs[0].URLSealed || got.Claim != "mine" {
		t.Errorf("recorded %+v, want the link of now under the same claim", got)
	}
	delete(f.d.checked, "c")
	read = *f.d.subs[0]
	read.OwnerID = "former"
	if err := f.r.Check(t.Context(), &read, time.Now()); !errors.Is(err, store.ErrNotFound) || f.hits != 1 || f.d.checked["c"] != nil || f.d.released["c"] != 1 {
		t.Errorf("for a former owner: %v, %d fetches, recorded %+v, released %d times", err, f.hits, f.d.checked["c"], f.d.released["c"])
	}
}

// large is a store that only counts the writes of outside calendars, and holds them until open is closed.
type large struct {
	store.Store
	store.CalendarStore
	mu        sync.Mutex
	now, most int
	small     int
	open      chan struct{}
}

func (l *large) Calendars() store.CalendarStore { return l }

func (l *large) GetSubscription(_ context.Context, id string) (*store.Subscription, error) {
	return &store.Subscription{CalendarID: id}, nil
}

func (l *large) ReplaceSubscriptionObjects(_ context.Context, _, id string, _ []*store.CalendarObject, _ store.OwnerLimits, _ store.Claim, _ *store.Subscription) error {
	l.mu.Lock()
	if id == "small" {
		l.small++
		l.mu.Unlock()
		return nil
	}
	l.now++
	l.most = max(l.most, l.now)
	l.mu.Unlock()
	<-l.open
	l.mu.Lock()
	defer l.mu.Unlock()
	l.now--
	return nil
}

// Large calendars are stored one at a time, whoever they are for; the others don't wait for them.
func TestLargeCalendarsAreStoredOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := storing
		storing = newPlaces(1, 1)
		defer func() { storing = old }()
		l := &large{open: make(chan struct{})}
		r := &Refresher{Store: l, Key: make([]byte, 32)}
		var wg sync.WaitGroup
		for _, owner := range []string{"a", "b", "c"} {
			wg.Go(func() {
				if err := r.Replace(t.Context(), &store.Subscription{OwnerID: owner, CalendarID: "of-" + owner}, []*store.CalendarObject{{Data: make([]byte, largeFeed)}, {Data: []byte("x")}}, false); err != nil {
					t.Error(err)
				}
			})
		}
		synctest.Wait()
		if err := r.Replace(t.Context(), &store.Subscription{OwnerID: "d", CalendarID: "small"}, []*store.CalendarObject{{Data: make([]byte, largeFeed)}}, false); err != nil || l.small != 1 {
			t.Errorf("a small one: %v, stored %d times", err, l.small)
		}
		close(l.open)
		wg.Wait()
		if l.most != 1 || storing.taken != 0 {
			t.Errorf("%d large ones at once, %d places left over; want 1 and none", l.most, storing.taken)
		}
	})
}
