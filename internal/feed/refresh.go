package feed

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Refresher mirrors subscriptions into their calendars.
type Refresher struct {
	Store  store.Store
	Key    []byte // the deployment encryption key; links are sealed under a key derived from it
	Client *http.Client
	Limits store.OwnerLimits
	// Sealed seals every fetched version to the calendar's newest key version before it is
	// stored (hosted mode, "Outside calendars"): no plaintext of a feed reaches the database.
	Sealed bool
}

// errSeal is a feed version that could not be sealed; it names nothing from the feed.
var errSeal = userError("the calendar could not be stored")

// Replace makes objs the whole content of sub's calendar, for the owner sub names, in one write: sealed to its
// newest key version when r.Sealed, else as they are. Entries stored with the same content under that version
// stay untouched. If a rotation or another write lands in between, everything is sealed again, once. With link,
// the same write stores sub's link and outcome and ends its claim. ErrBusy, with nothing written, if other writes
// took too long; store.ErrClaimLost, with nothing written, if somebody else claimed the subscription since.
func (r *Refresher) Replace(ctx context.Context, sub *store.Subscription, objs []*store.CalendarObject, link bool) error {
	size := 0
	for _, o := range objs {
		size += len(o.Data)
	}
	if size > largeFeed {
		stored, err := r.Store.Calendars().GetSubscription(ctx, sub.CalendarID)
		if err != nil {
			return err
		}
		party := r.party(stored.OrgID, sub.OwnerID)
		if err := storing.take(ctx, party); err != nil {
			return err
		}
		defer storing.give(party)
	}
	err := r.replace(ctx, sub, objs, link)
	if store.LockTimeout(err) {
		return ErrBusy
	}
	return err
}

func (r *Refresher) replace(ctx context.Context, sub *store.Subscription, objs []*store.CalendarObject, relink bool) error {
	ownerID, calendarID := sub.OwnerID, sub.CalendarID
	var link *store.Subscription
	if relink {
		link = sub
	}
	if !r.Sealed {
		return store.RetryStorageRefresh(ctx, func() error {
			return r.Store.Calendars().ReplaceSubscriptionObjects(ctx, ownerID, calendarID, objs, r.Limits, sub.Claim, link)
		})
	}
	for attempt := 0; ; attempt++ {
		stored, err := r.Store.Calendars().GetSubscription(ctx, calendarID)
		if err != nil {
			return err
		}
		_, version, _, err := r.Store.Calendars().SubscriptionSealTarget(ctx, calendarID)
		if err != nil {
			return err
		}
		// Sealing gives new ciphertext every time, which every client would fetch again.
		if link == nil && stored.FeedMark == r.mark(calendarID, version, objs) {
			return nil
		}
		changed := objs
		if attempt == 0 {
			marks, err := r.Store.Calendars().SubscriptionMarks(ctx, calendarID)
			if err != nil {
				return err
			}
			changed = slices.DeleteFunc(slices.Clone(objs), func(o *store.CalendarObject) bool {
				return marks[o.Name] == r.entryMark(calendarID, version, o)
			})
		}
		sealed, wrap, err := r.seal(ctx, calendarID, changed)
		if err != nil {
			return err
		}
		f := store.SealedFeed{Objects: sealed, Marks: make(map[string]string, len(objs)), Worker: wrap, Mark: r.mark(calendarID, wrap.Version, objs), Claim: sub.Claim, Link: link}
		for _, o := range objs {
			f.Marks[o.Name] = r.entryMark(calendarID, wrap.Version, o)
		}
		err = store.RetryStorageRefresh(ctx, func() error {
			return r.Store.Calendars().ReplaceSealedSubscription(ctx, ownerID, calendarID, f, r.Limits)
		})
		if (errors.Is(err, store.ErrRotateRequired) || errors.Is(err, store.ErrSubscriptionChanged)) && attempt == 0 {
			continue
		}
		return err
	}
}

// mark is a fingerprint of a feed's parsed content as it is sealed to a version of calendarID's key,
// keyed so that the database tells nothing about the content. Both labels change with what seal stores.
func (r *Refresher) mark(calendarID string, version uint64, objs []*store.CalendarObject) string {
	return r.fingerprint("feed-mark-v1", calendarID, version, objs)
}

// entryMark is mark for one entry of the feed.
func (r *Refresher) entryMark(calendarID string, version uint64, o *store.CalendarObject) string {
	return r.fingerprint("feed-entry-v1", calendarID, version, []*store.CalendarObject{o})
}

func (r *Refresher) fingerprint(label, calendarID string, version uint64, objs []*store.CalendarObject) string {
	h := hmac.New(sha256.New, ChangeKey(r.Key))
	field := func(b string) { fmt.Fprintf(h, "%d:%s", len(b), b) }
	field(label)
	field(calendarID)
	fmt.Fprintf(h, "%d:", version)
	for _, o := range slices.SortedFunc(slices.Values(objs), func(a, b *store.CalendarObject) int { return strings.Compare(a.Name, b.Name) }) {
		field(o.Name)
		field(o.UID)
		field(string(o.Data))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// seal splits each object into its readable skeleton (EE3) and a base sealed under one fresh
// worker key, wrapped to the calendar's newest key version, with provenance feed (EE4, EE15).
// objs keep their plaintext; the copies returned hold none.
func (r *Refresher) seal(ctx context.Context, calendarID string, objs []*store.CalendarObject) ([]*store.CalendarObject, store.WorkerWrap, error) {
	org, version, pub, err := r.Store.Calendars().SubscriptionSealTarget(ctx, calendarID)
	if err != nil {
		return nil, store.WorkerWrap{}, err
	}
	wk, err := contentkey.NewWorkerKey()
	if err != nil {
		return nil, store.WorkerWrap{}, errSeal
	}
	wrapped, err := wk.WrapForV2(string(org), calendarID, uint32(version), pub)
	if err != nil {
		return nil, store.WorkerWrap{}, errSeal
	}
	out := make([]*store.CalendarObject, len(objs))
	for i, o := range objs {
		skel, base, err := skeleton.SplitV2(o.Data, "feed")
		if err != nil {
			return nil, store.WorkerWrap{}, errSeal
		}
		plain, err := skeleton.EncodeBase(base, 0)
		if err != nil {
			return nil, store.WorkerWrap{}, errSeal
		}
		part, err := wk.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "feed"}, calendarID, uint32(version), o.UID, plain)
		clear(plain)
		if err != nil {
			return nil, store.WorkerWrap{}, errSeal
		}
		enc, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
		if err != nil {
			return nil, store.WorkerWrap{}, errSeal
		}
		c := *o
		c.Data, c.Sealed = skel, enc
		out[i] = &c
	}
	return out, store.WorkerWrap{ID: wk.ID, Version: version, Wrapped: wrapped}, nil
}

// backoff is the wait after the nth failure in a row.
func backoff(n int) time.Duration {
	switch n {
	case 1:
		return Interval
	case 2:
		return time.Hour
	}
	return 6 * time.Hour
}

// CheckTime is the most one check may take, its waits included. It is well below store.SubscriptionClaim,
// so that a claim never ends before its check.
const CheckTime = 90 * time.Second

// Release ends claim on calendarID, also when ctx has ended. If it fails, the claim ends by itself. Somebody
// else's later claim stays.
func (r *Refresher) Release(ctx context.Context, calendarID string, claim store.Claim) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = r.Store.Calendars().ReleaseSubscription(ctx, calendarID, claim)
}

// Check fetches sub's link once and mirrors it, for a caller who claimed sub with sub.Claim. The outcome, the
// link's failure included, is recorded on sub and in the store. An error means that nothing is on record: the
// stored subscription stays as it was, and due. It is store.ErrOwnerPaused if the owner isn't active, before the
// fetch or during it; store.ErrNotFound if the calendar has another owner by then: the next check is theirs;
// ErrBusy if no place was free or other writes took too long; store.ErrClaimLost if this check took so long that
// somebody else claimed the subscription; else the store's.
func (r *Refresher) Check(ctx context.Context, sub *store.Subscription, now time.Time) error {
	recorded := false
	defer func() {
		if !recorded {
			r.Release(ctx, sub.CalendarID, sub.Claim)
		}
	}()
	// sub was read before the claim: its link may have been changed since.
	fresh, err := r.Store.Calendars().GetSubscription(ctx, sub.CalendarID)
	if err != nil {
		return err
	}
	if fresh.OwnerID != sub.OwnerID {
		return store.ErrNotFound
	}
	fresh.Claim = sub.Claim
	*sub = *fresh
	var unread error // the owner's state
	admit := func() error {
		paused, err := r.Store.Calendars().SubscriptionPaused(ctx, sub.CalendarID)
		if err == nil && paused {
			return store.ErrOwnerPaused
		}
		unread = err
		return err
	}
	link, err := Open(r.Key, sub.URLSealed)
	if err == nil {
		err = r.mirror(ctx, admit, sub, link)
	}
	if unread != nil {
		return unread
	}
	if errors.Is(err, store.ErrOwnerPaused) || errors.Is(err, ErrBusy) {
		return err
	}
	sub.CheckedAt = &now
	if err != nil {
		sub.Failures++
		sub.Error = Message(err)
		sub.NextCheckAt = now.Add(backoff(sub.Failures))
	} else {
		sub.Failures, sub.Error, sub.RefreshedAt = 0, "", &now
		// Jitter spreads many subscriptions to one host over the interval.
		sub.NextCheckAt = now.Add(Interval + rand.N(2*time.Minute))
	}
	if err := r.Store.Calendars().RecordSubscriptionCheck(ctx, sub); err != nil {
		return err
	}
	recorded = true
	return nil
}

// Load fetches link and parses it into calendarID's objects. objs is nil when the server
// answered 304 Not Modified. It holds one of the server's places for the calendar's org and owner, or is
// ErrBusy if none was free in time. admit is asked last before the fetch, once the place is free, and its
// error ends it.
func (r *Refresher) Load(ctx context.Context, admit func() error, org store.OrgID, owner, calendarID, host, link, etag, lastModified string) (_ *Fetched, _ []*store.CalendarObject, err error) {
	party := r.party(org, owner)
	if err := loading.take(ctx, party); err != nil {
		return nil, nil, err
	}
	defer loading.give(party)
	if err := admit(); err != nil {
		return nil, nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, linkTime)
	defer cancel()
	defer func() {
		if err != nil && lctx.Err() != nil && ctx.Err() == nil {
			err = errSlow
		}
	}()
	f, err := Fetch(lctx, r.Client, link, etag, lastModified)
	if err != nil || f.Body == nil {
		return f, nil, err
	}
	objs, skipped, err := Parse(lctx, calendarID, f.Body)
	if err != nil {
		return nil, nil, err
	}
	if skipped > 0 {
		log.Printf("[FEED] %s: skipped %d events that are not valid calendar objects", calendarID, skipped)
	}
	return f, objs, nil
}

func (r *Refresher) mirror(ctx context.Context, admit func() error, sub *store.Subscription, link string) error {
	f, objs, err := r.Load(ctx, admit, sub.OrgID, sub.OwnerID, sub.CalendarID, sub.URLHost, link, sub.ETag, sub.LastModified)
	if err != nil {
		return err
	}
	if f.Body == nil {
		return nil
	}
	f.Body = nil // up to MaxBody; storing may have to wait
	if err := r.Replace(ctx, sub, objs, false); err != nil {
		return err
	}
	sub.ETag, sub.LastModified = f.ETag, f.LastModified
	return nil
}

// batch is how many due subscriptions RunDue reads at a time, besides those it tried: enough that every
// party with one is seen before the places are full.
const batch = 20

// RunDue checks every subscription that is due, up to maxPlaces side by side and maxPerParty of one party,
// until none is left. Each is checked once at most in a run: one that is still due then waits for the next.
func (r *Refresher) RunDue(ctx context.Context) {
	tried := map[string]bool{}
	running := map[string]int{} // checks by party
	n := 0
	done := make(chan string, maxPlaces)
	for {
		if ctx.Err() == nil {
			// Those tried and still due come back; they must not hide the others.
			subs, err := r.Store.Calendars().DueSubscriptions(ctx, time.Now(), batch+len(tried))
			if err != nil {
				log.Printf("[FEED] listing due subscriptions failed: %s", store.Cause(err))
			}
			for n < maxPlaces {
				sub := r.next(subs, tried, running)
				if sub == nil {
					break
				}
				party := r.party(sub.OrgID, sub.OwnerID)
				tried[sub.CalendarID] = true
				running[party]++
				n++
				own := *sub // the check writes to it, while next still reads subs
				go func() {
					r.checkDue(ctx, &own)
					done <- party
				}()
			}
		}
		if n == 0 {
			return
		}
		running[<-done]--
		n--
	}
}

// next is the subscription to check now: of the party with the fewest checks running, the first in subs.
// nil if none may start.
func (r *Refresher) next(subs []*store.Subscription, tried map[string]bool, running map[string]int) *store.Subscription {
	var best *store.Subscription
	fewest := maxPerParty
	for _, sub := range subs {
		if n := running[r.party(sub.OrgID, sub.OwnerID)]; !tried[sub.CalendarID] && n < fewest {
			best, fewest = sub, n
		}
	}
	return best
}

// checkDue checks sub unless another server does or did.
func (r *Refresher) checkDue(ctx context.Context, sub *store.Subscription) {
	ctx, cancel := context.WithTimeout(ctx, CheckTime)
	defer cancel()
	now := time.Now().UTC()
	claim, err := r.Store.Calendars().ClaimDueSubscription(ctx, sub.CalendarID, now)
	if err != nil {
		log.Printf("[FEED] claiming a due subscription failed: %s", store.Cause(err))
		return
	}
	if claim == "" {
		return
	}
	sub.Claim = claim
	switch err := r.Check(ctx, sub, now); {
	case errors.Is(err, store.ErrOwnerPaused):
	case errors.Is(err, ErrBusy):
		log.Printf("[FEED] %s: %s", sub.CalendarID, Message(err))
	case errors.Is(err, store.ErrClaimLost):
		log.Printf("[FEED] %s: the check took too long and another one took over", sub.CalendarID)
	case err != nil:
		log.Printf("[FEED] %s: the check is not on record: %s", sub.CalendarID, store.Cause(err))
	case sub.Error != "":
		log.Printf("[FEED] %s: %s", sub.CalendarID, sub.Error)
	}
}
