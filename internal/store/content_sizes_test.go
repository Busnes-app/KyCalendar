package store_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Sizes are derived from what is stored, never tallied (E4): these pin that every write leaves
// plain_size, alarm_bytes and content_sizes equal to a recomputation.

// checkSizes fails unless name's stored sizes equal both recomputations and plain_size is never
// less than the merged object (equal unless a room link's bound is in it).
func checkSizes(t *testing.T, f contentFixture, name, when string) {
	t.Helper()
	c, err := store.SizesForTest(f.unlocked(), f.st, f.cal.ID, name)
	if err != nil {
		t.Fatalf("%s: %v", when, err)
	}
	if c.Stored != c.Derived {
		t.Fatalf("%s: stored %+v, derived from the row %+v", when, c.Stored, c.Derived)
	}
	if c.Stored != c.Fresh {
		t.Fatalf("%s: stored %+v, derived from the opened parts %+v", when, c.Stored, c.Fresh)
	}
	merged := int64(len(c.Merged))
	if c.Stored.Plain < merged || (c.Stored.Plain != merged && !roomPatch(t, f, name)) {
		t.Fatalf("%s: plain_size %d, merged object %d bytes", when, c.Stored.Plain, merged)
	}
}

// roomPatch reports whether a room link patch after the newest base is in the merge: its size
// is a bound (skeleton.Adds), not exact.
func roomPatch(t *testing.T, f contentFixture, name string) bool {
	var newest uint64
	parts := partsOf(t, f.st, f.cal.ID, name)
	for _, p := range parts {
		if p.Kind == contentkey.PartBase && p.Seq > newest {
			newest = p.Seq
		}
	}
	for _, p := range parts {
		if p.Kind == contentkey.PartPatch && p.Seq > newest && p.Label == "conference" {
			return true
		}
	}
	return false
}

var sizeRIDs = []string{"20261202T090000Z", "20261203T090000Z", "20261205T090000Z"}

// organizerBody is an organizer's object for the property test: a series with content of random
// length, overrides of some RECURRENCE-IDs with their own, and alarms skeletons (the copy's).
func organizerBody(r *rand.Rand, alarms int) string {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nX-WR-CALNAME:" + strings.Repeat("n", r.IntN(40)) + "\r\n")
	event := func(rid string) {
		b.WriteString("BEGIN:VEVENT\r\nUID:prop\r\nDTSTAMP:20261127T000000Z\r\n")
		if rid == "" {
			b.WriteString("DTSTART:20261201T090000Z\r\nRRULE:FREQ=DAILY;COUNT=10\r\n")
		} else {
			b.WriteString("RECURRENCE-ID:" + rid + "\r\nDTSTART:" + rid + "\r\n")
		}
		b.WriteString(fold("SUMMARY:" + strings.Repeat("s", 1+r.IntN(300))))
		b.WriteString(fold("DESCRIPTION:" + strings.Repeat("d", r.IntN(3000))))
		if r.IntN(2) == 0 {
			b.WriteString(fold("LOCATION:" + strings.Repeat("l", 1+r.IntN(200))))
		}
		b.WriteString("ORGANIZER:mailto:org@example.com\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:me@example.com\r\n")
		if rid == "" {
			for range alarms {
				b.WriteString(skeletonAlarm)
			}
		}
		b.WriteString("END:VEVENT\r\n")
	}
	event("")
	for _, rid := range sizeRIDs {
		if r.IntN(3) == 0 {
			event(rid)
		}
	}
	b.WriteString("END:VCALENDAR\r\n")
	return b.String()
}

// copyBody is the attendee's own copy: the organizer's object with alarms holding content.
func copyBody(r *rand.Rand) string {
	body := organizerBody(r, 0)
	var alarms strings.Builder
	for range 1 + r.IntN(2) {
		alarms.WriteString("BEGIN:VALARM\r\nACTION:DISPLAY\r\nTRIGGER:-PT15M\r\n" + fold("DESCRIPTION:"+strings.Repeat("a", 1+r.IntN(5000))) + "END:VALARM\r\n")
	}
	return strings.Replace(body, "END:VEVENT\r\n", alarms.String()+"END:VEVENT\r\n", 1)
}

// cancel is a CANCEL's delivery to a retained copy: the status, and no alarms.
func cancel(cal *ical.Calendar) {
	for _, c := range cal.Children {
		p := ical.NewProp(ical.PropStatus)
		p.Value = "CANCELLED"
		c.Props.Set(p)
		kept := c.Children[:0]
		for _, k := range c.Children {
			if k.Name != ical.CompAlarm {
				kept = append(kept, k)
			}
		}
		c.Children = kept
	}
}

func addAlarm(cal *ical.Calendar) {
	a := ical.NewComponent(ical.CompAlarm)
	for name, v := range map[string]string{"ACTION": "DISPLAY", "TRIGGER": "-PT5M"} {
		p := ical.NewProp(name)
		p.Value = v
		a.Props.Set(p)
	}
	cal.Children[0].Children = append(cal.Children[0].Children, a)
}

// Random sequences of everything that writes a sealed row (worker updates with and without the
// copy's alarms, readable changes that add and drop overrides and alarms, cancellations, room
// locations and links, the owner's own saves, and the folds unlocked reads make) never leave
// stored sizes that differ from a recomputation, or a plain_size below the merged object.
func TestStoredSizesAlwaysDerive(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	for seed := range uint64(4) {
		r := rand.New(rand.NewPCG(seed, 2026))
		f := newContentFixture(t, st, fmt.Sprintf("usr_sz%d", seed), true)
		if _, err := f.put(t, f.unlocked(), "prop.ics", copyBody(r)); err != nil {
			t.Fatal(err)
		}
		checkSizes(t, f, "prop.ics", "the copy")
		for step := range 120 {
			var err error
			var what string
			switch k := r.IntN(10); k {
			case 0:
				what = "a worker override"
				err = f.workerEdit(t, "prop.ics", addOverride(sizeRIDs[r.IntN(len(sizeRIDs))]), nil)
			case 1:
				what = "a dropped override"
				err = f.workerEdit(t, "prop.ics", dropOverride(sizeRIDs[r.IntN(len(sizeRIDs))]), nil)
			case 2:
				what = "a cancellation"
				err = f.workerEdit(t, "prop.ics", cancel, nil)
			case 3:
				what = "an alarm skeleton"
				err = f.workerEdit(t, "prop.ics", addAlarm, nil)
			case 4:
				rid := ""
				if r.IntN(2) == 0 {
					rid = sizeRIDs[r.IntN(len(sizeRIDs))]
				}
				wc := setLocation(rid, strings.Repeat("r", r.IntN(1500)))
				if r.IntN(4) == 0 {
					wc.Patch[0].Values = nil // removes it
				}
				what = "a room location on " + rid
				err = f.workerEdit(t, "prop.ics", func(*ical.Calendar) {}, wc)
			case 5:
				url := ""
				if r.IntN(3) > 0 {
					url = "https://messages.example.com/r/" + strings.Repeat("u", r.IntN(200))
				}
				what = "a room link"
				err = f.workerEdit(t, "prop.ics", func(cal *ical.Calendar) { calendar.SetConference(cal, url) },
					&store.WorkerContent{Patch: []skeleton.Op{{Op: "conference", URL: url}}})
			case 6, 7:
				what = fmt.Sprintf("an organizer update (keep alarms %v)", k == 6)
				err = f.workerPut(t, "prop.ics", organizerBody(r, r.IntN(3)), &store.WorkerContent{Base: true, KeepAlarms: k == 6})
			case 8:
				what = "an unlocked read"
				f.read(t, "prop.ics")
			case 9:
				what = "the owner's save"
				o := f.read(t, "prop.ics")
				_, err = f.put(t, f.unlocked(), "prop.ics", strings.Replace(string(o.Data), "SUMMARY:", "SUMMARY:e", 1))
			}
			if err != nil {
				t.Fatalf("seed %d step %d, %s: %v", seed, step, what, err)
			}
			checkSizes(t, f, "prop.ics", fmt.Sprintf("seed %d step %d, after %s", seed, step, what))
		}
	}
}

// preCE3 makes name look like a row sealed before CE3 recorded sizes: content_sizes "{}" and
// alarm_bytes 0, as migration 43 left every sealed row.
func preCE3(t *testing.T, f contentFixture, name string) {
	t.Helper()
	db, q := store.DBForTest(f.st)
	if _, err := db.Exec(q(`UPDATE calendar_objects SET content_sizes = '{}', alarm_bytes = 0 WHERE calendar_id = ? AND name = ?`), f.cal.ID, name); err != nil {
		t.Fatal(err)
	}
}

type sizesRow struct {
	etag, sizes string
	sealed      []byte
	plain       int64
	alarms      int64
}

func sizesOf(t *testing.T, f contentFixture, name string) sizesRow {
	t.Helper()
	db, q := store.DBForTest(f.st)
	var r sizesRow
	if err := db.QueryRow(q(`SELECT etag, content_sizes, sealed, plain_size, alarm_bytes FROM calendar_objects WHERE calendar_id = ? AND name = ?`), f.cal.ID, name).
		Scan(&r.etag, &r.sizes, &r.sealed, &r.plain, &r.alarms); err != nil {
		t.Fatal(err)
	}
	return r
}

// A copy sealed before CE3 has no recorded sizes. An organizer's update that keeps its 600 KiB
// alarm and would pass MaxObjectSize with it is refused and changes nothing; its readable
// changes are counted conservatively, never below the merged object; and the next unlocked read,
// though the row has one base and nothing to fold, records its sizes (E4).
func TestUpgradedSealedRowBoundsKeptContent(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	f := newContentFixture(t, st, "usr_up", true)
	note := strings.Repeat("a", 600<<10)
	body := strings.Replace(attendeeCopy, "DESCRIPTION:private wake-up note\r\n", fold("DESCRIPTION:"+note), 1)
	if _, err := f.put(t, f.unlocked(), "mtg.ics", body); err != nil {
		t.Fatal(err)
	}
	preCE3(t, f, "mtg.ics")
	before := sizesOf(t, f, "mtg.ics")
	keep := &store.WorkerContent{Base: true, KeepAlarms: true}
	big := organizerUpdate("Merger with Acme", "", fold("X-PAD:"+strings.Repeat("b", 500<<10))+skeletonAlarm)
	if err := f.workerPut(t, "mtg.ics", big, keep); !errors.Is(err, store.ErrTooLarge) {
		t.Fatalf("an update that passes the limit with the kept alarm: %v", err)
	}
	if after := sizesOf(t, f, "mtg.ics"); after.etag != before.etag || after.sizes != before.sizes || after.plain != before.plain || string(after.sealed) != string(before.sealed) {
		t.Fatal("a refused update changed the row")
	}
	// A readable change on the unrecorded row: an override that shows the master's content.
	if err := f.workerEdit(t, "mtg.ics", func(cal *ical.Calendar) {
		cal.Children[0].Props.Set(&ical.Prop{Name: ical.PropRecurrenceRule, Value: "FREQ=DAILY;COUNT=3", Params: ical.Params{}})
		addOverride("20261202T090000Z")(cal)
	}, nil); err != nil {
		t.Fatal(err)
	}
	if r, o := sizesOf(t, f, "mtg.ics"), f.read(t, "mtg.ics"); r.plain < int64(len(o.Data)) {
		t.Fatalf("unrecorded row: plain_size %d below the merged object's %d bytes", r.plain, len(o.Data))
	}
	if r := sizesOf(t, f, "mtg.ics"); r.sizes == "{}" || len(partsOf(t, st, f.cal.ID, "mtg.ics")) != 1 {
		t.Fatalf("the unlocked read did not record the lone base's sizes: %s", r.sizes)
	}
	checkSizes(t, f, "mtg.ics", "after the read recorded it")
	if err := f.workerPut(t, "mtg.ics", big, keep); !errors.Is(err, store.ErrTooLarge) {
		t.Fatalf("once recorded, the same update: %v", err)
	}
	fits := organizerUpdate("Merger with Acme", "", fold("X-PAD:"+strings.Repeat("b", 300<<10))+skeletonAlarm)
	if err := f.workerPut(t, "mtg.ics", fits, keep); err != nil {
		t.Fatalf("once recorded, an update that fits: %v", err)
	}
	checkSizes(t, f, "mtg.ics", "after an update that fits")
}

// A CANCEL delivered to a retained copy removes its alarms: their content leaves plain_size and
// alarm_bytes, though the sealed base still holds it, so a later update that keeps the copy's
// (now no) alarms is not refused for them (E4).
func TestCancelledCopyDropsItsAlarmsFromTheSize(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	f := newContentFixture(t, st, "usr_cx", true)
	note := strings.Repeat("a", 600<<10)
	body := strings.Replace(attendeeCopy, "DESCRIPTION:private wake-up note\r\n", fold("DESCRIPTION:"+note), 1)
	if _, err := f.put(t, f.unlocked(), "mtg.ics", body); err != nil {
		t.Fatal(err)
	}
	if err := f.workerEdit(t, "mtg.ics", cancel, nil); err != nil {
		t.Fatal(err)
	}
	if r := sizesOf(t, f, "mtg.ics"); r.plain >= int64(len(note)) || r.alarms != 0 {
		t.Fatalf("after the cancellation: plain_size %d, alarm_bytes %d", r.plain, r.alarms)
	}
	checkSizes(t, f, "mtg.ics", "after the cancellation") // reads without folding
	update := organizerUpdate("Merger with Acme", "", fold("X-PAD:"+strings.Repeat("b", 600<<10)))
	if err := f.workerPut(t, "mtg.ics", update, &store.WorkerContent{Base: true, KeepAlarms: true}); err != nil {
		t.Fatalf("an update with no alarms to keep: %v", err)
	}
	checkSizes(t, f, "mtg.ics", "after the update")
}

// A pre-CE3 copy whose alarm is one unfolded 700 KiB line grows when Merge re-folds it, so its
// sealed length alone does not bound what the merge serves. An update that fits beside the sealed
// length but not beside the re-folded alarm is refused, before and after the read that records
// the row's sizes, and the bound never counts less than the merged object.
func TestUnrecordedBoundCoversRefolding(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	f := newContentFixture(t, st, "usr_rf", true)
	note := strings.Repeat("a", 700<<10)
	body := strings.Replace(attendeeCopy, "DESCRIPTION:private wake-up note\r\n", "DESCRIPTION:"+note+"\r\n", 1)
	if _, err := f.put(t, f.unlocked(), "mtg.ics", body); err != nil {
		t.Fatal(err)
	}
	preCE3(t, f, "mtg.ics")
	sealed := len(partsOf(t, st, f.cal.ID, "mtg.ics")[0].Sealed)
	update := func(n int) string { return organizerUpdate("Merger with Acme", "", pad(n)+skeletonAlarm) }
	over := update(calendar.MaxObjectSize - sealed - len(update(0)) - 2000)
	before := sizesOf(t, f, "mtg.ics")
	keep := &store.WorkerContent{Base: true, KeepAlarms: true}
	if err := f.workerPut(t, "mtg.ics", over, keep); !errors.Is(err, store.ErrTooLarge) {
		t.Fatalf("an update the re-folded alarm takes past the limit: %v", err)
	}
	if after := sizesOf(t, f, "mtg.ics"); after.etag != before.etag || after.sizes != before.sizes {
		t.Fatal("a refused update changed the row")
	}
	if err := f.workerEdit(t, "mtg.ics", func(*ical.Calendar) {}, nil); err != nil { // bounded, readable only
		t.Fatal(err)
	}
	if r, o := sizesOf(t, f, "mtg.ics"), f.read(t, "mtg.ics"); r.plain < int64(len(o.Data)) {
		t.Fatalf("unrecorded row: plain_size %d below the merged object's %d bytes", r.plain, len(o.Data))
	}
	checkSizes(t, f, "mtg.ics", "after the read recorded it")
	if err := f.workerPut(t, "mtg.ics", over, keep); !errors.Is(err, store.ErrTooLarge) {
		t.Fatalf("once recorded, the same update: %v", err)
	}
}
