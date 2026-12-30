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

// Replace makes objs the whole content of ownerID's calendarID in one write: sealed to its newest key version
// when r.Sealed (sealed again once if a rotation lands in between), else as they are.
func (r *Refresher) Replace(ctx context.Context, ownerID, calendarID string, objs []*store.CalendarObject) error {
	if !r.Sealed {
		return store.RetryStorageRefresh(ctx, func() error {
			return r.Store.Calendars().ReplaceSubscriptionObjects(ctx, ownerID, calendarID, objs, r.Limits, ChangeKey(r.Key))
		})
	}
	for attempt := 0; ; attempt++ {
		sub, err := r.Store.Calendars().GetSubscription(ctx, calendarID)
		if err != nil {
			return err
		}
		_, version, _, err := r.Store.Calendars().SubscriptionSealTarget(ctx, calendarID)
		if err != nil {
			return err
		}
		// Sealing gives new ciphertext every time, which every client would fetch again.
		if sub.FeedMark == r.mark(calendarID, version, objs) {
			return nil
		}
		sealed, wrap, err := r.seal(ctx, calendarID, objs)
		if err != nil {
			return err
		}
		err = store.RetryStorageRefresh(ctx, func() error {
			return r.Store.Calendars().ReplaceSealedSubscription(ctx, ownerID, calendarID, sealed, r.Limits, wrap, r.mark(calendarID, wrap.Version, objs))
		})
		if errors.Is(err, store.ErrRotateRequired) && attempt == 0 {
			continue
		}
		return err
	}
}

// mark is a fingerprint of a feed's parsed content as it is sealed to a version of calendarID's key,
// keyed so that the database tells nothing about the content. Its label changes with what seal stores.
func (r *Refresher) mark(calendarID string, version uint64, objs []*store.CalendarObject) string {
	h := hmac.New(sha256.New, ChangeKey(r.Key))
	field := func(b string) { fmt.Fprintf(h, "%d:%s", len(b), b) }
	field("feed-mark-v1")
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

// slots caps fetches and parses running at once across the whole server (routes and the refresh
// loop alike): each holds up to MaxBody of download and maxParsed of objects.
var slots = make(chan struct{}, 4)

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

// Check fetches sub's link once and mirrors it. The outcome is recorded on sub and in the
// store whether it succeeds or not; the error returned is the failure, recorded if it is the fetch's. If the
// owner isn't active, before the fetch or during it, it is store.ErrOwnerPaused; then, and when that
// can't be read, the stored subscription stays as it was, and due. So it does, with store.ErrNotFound, if the
// calendar has another owner by then: the next check is theirs.
func (r *Refresher) Check(ctx context.Context, sub *store.Subscription, now time.Time) error {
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
	if errors.Is(err, store.ErrOwnerPaused) {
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
	if rerr := r.Store.Calendars().RecordSubscriptionCheck(ctx, sub); rerr != nil {
		return rerr // the fetch's error is not on record: owner stopped meanwhile, or not stored
	}
	return err
}

// Load fetches link and parses it into calendarID's objects. objs is nil when the server
// answered 304 Not Modified. admit is asked last before the fetch, once its slot is free, and its
// error ends it.
func (r *Refresher) Load(ctx context.Context, admit func() error, calendarID, host, link, etag, lastModified string) (*Fetched, []*store.CalendarObject, error) {
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	if err := admit(); err != nil {
		return nil, nil, err
	}
	f, err := Fetch(ctx, r.Client, link, etag, lastModified)
	if err != nil || f.Body == nil {
		return f, nil, err
	}
	objs, skipped, err := Parse(ctx, calendarID, f.Body)
	if err != nil {
		return nil, nil, err
	}
	if skipped > 0 {
		log.Printf("[FEED] %s: skipped %d events that are not valid calendar objects", calendarID, skipped)
	}
	return f, objs, nil
}

func (r *Refresher) mirror(ctx context.Context, admit func() error, sub *store.Subscription, link string) error {
	f, objs, err := r.Load(ctx, admit, sub.CalendarID, sub.URLHost, link, sub.ETag, sub.LastModified)
	if err != nil {
		return err
	}
	if f.Body == nil {
		return nil
	}
	if err := r.Replace(ctx, sub.OwnerID, sub.CalendarID, objs); err != nil {
		return err
	}
	sub.ETag, sub.LastModified = f.ETag, f.LastModified
	return nil
}

// RunDue checks every subscription that is due, a batch at a time, one after another.
func (r *Refresher) RunDue(ctx context.Context, now time.Time) {
	subs, err := r.Store.Calendars().DueSubscriptions(ctx, now, 20)
	if err != nil {
		log.Printf("[FEED] listing due subscriptions failed: %s", store.Cause(err))
		return
	}
	for _, sub := range subs {
		if ctx.Err() != nil {
			return
		}
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		if err := r.Check(cctx, sub, now); err != nil && !errors.Is(err, store.ErrOwnerPaused) {
			log.Printf("[FEED] %s: %s", sub.CalendarID, Message(err))
		}
		cancel()
	}
}
