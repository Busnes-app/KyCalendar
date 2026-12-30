package feed

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/Busnes-app/kycalendar/internal/store"
)

const (
	// maxPlaces caps fetches and parses running at once across the whole server (routes and the refresh
	// loop alike): each holds up to MaxBody of download and maxParsed of objects.
	maxPlaces = 4
	// maxPerParty is how many of them one party may hold, so that others always find one soon.
	maxPerParty = 2
	// largeFeed is the content above which a calendar is stored alone: sealing and storing the largest takes
	// about 100 MiB, so four at once would come close to a small server's memory.
	largeFeed = 4 << 20
)

var (
	// placeWait is how long a link waits for a place. linkTime is what it then has for its fetch and parse.
	placeWait = 20 * time.Second
	linkTime  = 15 * time.Second
)

// loading is the server's places for fetches and parses, storing the one for storing a large calendar.
var (
	loading = newPlaces(maxPlaces, maxPerParty)
	storing = newPlaces(1, 1)
)

func newPlaces(most, perParty int) *places {
	return &places{most: most, perParty: perParty, held: map[string]int{}, last: map[string]served{}}
}

// party is who shares the places with others: an org on a hosted server, a person on any other.
func (r *Refresher) party(org store.OrgID, owner string) string {
	if r.Sealed {
		return string(org)
	}
	return owner
}

// places hands out most places, perParty of them to one party at most. A free one goes to the party that
// holds the fewest; among equals to one not served yet, else to the one served longest ago; and then to who
// has waited longest. So a party that keeps coming takes turns with the others, also for a single place.
type places struct {
	most, perParty int
	mu             sync.Mutex
	held           map[string]int // by party
	taken          int
	turn           int
	last           map[string]served // by party
	waiting        []*waiter         // the longest first
}

// served is the turn a party was served last, and when it last gave a place back.
type served struct {
	turn  int
	ended time.Time
}

type waiter struct {
	party string
	ready chan struct{}
}

// take waits for a place for party. ErrBusy if there is none within placeWait.
func (p *places) take(ctx context.Context, party string) error {
	w := &waiter{party: party, ready: make(chan struct{})}
	p.mu.Lock()
	p.waiting = append(p.waiting, w)
	p.assign()
	p.mu.Unlock()
	late := time.NewTimer(placeWait)
	defer late.Stop()
	err := error(ErrBusy)
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-late.C:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.Index(p.waiting, w)
	if i < 0 {
		return nil // got one in the same moment
	}
	p.waiting = slices.Delete(p.waiting, i, i+1)
	return err
}

func (p *places) give(party string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.taken--
	if p.held[party]--; p.held[party] == 0 {
		delete(p.held, party)
	}
	p.last[party] = served{p.last[party].turn, time.Now()}
	p.assign()
	p.forget()
}

// forget drops who was served when, once it can't matter. p.mu is held. A party forgotten counts as one not
// served yet when it comes back, so whoever waited while it held a place must be gone: that is placeWait after
// it gave the last one back. And nobody is forgotten before those served earlier, or they would come behind it.
func (p *places) forget() {
	if p.taken == 0 && len(p.waiting) == 0 {
		p.turn = 0
		clear(p.last)
		return
	}
	first := p.turn + 1 // the earliest turn that still matters
	for party, s := range p.last {
		if p.held[party] > 0 || time.Since(s.ended) <= placeWait {
			first = min(first, s.turn)
		}
	}
	maps.DeleteFunc(p.last, func(_ string, s served) bool { return s.turn < first })
}

// assign gives the free places to those who wait. p.mu is held.
func (p *places) assign() {
	for p.taken < p.most {
		best, fewest := -1, p.perParty
		for i, w := range p.waiting {
			if n := p.held[w.party]; n < fewest || (best >= 0 && n == fewest && p.last[w.party].turn < p.last[p.waiting[best].party].turn) {
				best, fewest = i, n
			}
		}
		if best < 0 {
			return
		}
		w := p.waiting[best]
		p.waiting = slices.Delete(p.waiting, best, best+1)
		p.held[w.party]++
		p.taken++
		p.turn++
		p.last[w.party] = served{turn: p.turn}
		close(w.ready)
	}
}
