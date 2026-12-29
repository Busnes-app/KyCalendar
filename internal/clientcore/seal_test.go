package clientcore

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
)

var sealNow = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

const (
	standup = `{"title":"MARKER standup","location":"MARKER room","description":"MARKER notes","start":"2026-12-14T09:00:00Z",` +
		`"end":"2026-12-14T09:15:00Z","all_day":false,"zone":"Europe/London","repeat":{"freq":"daily"}}`
	moved = `{"fields":{"title":"MARKER moved","location":"","description":"","start":"2026-12-14T10:00:00Z",` +
		`"end":"2026-12-14T10:15:00Z","all_day":false,"zone":"Europe/London","repeat":{"freq":"custom"}},"scope":"all"}`
	chore = `{"title":"MARKER chore","notes":"MARKER notes","due":"2026-12-20"}`
)

// stored is what the server hands back for a sealed entry.
func stored(uid, component string, e *SealedEntry) PersonalItem {
	return PersonalItem{UID: uid, Component: component, Skeleton: string(e.Skeleton), Sealed: e.Sealed}
}

// onePart checks that e is one holder base with seq, under the newest key of c, and says nothing in the clear.
func onePart(t *testing.T, c *Collection, e *SealedEntry, seq uint64) {
	t.Helper()
	parts := must(contentkey.DecodePartsV2(e.Sealed))(t)
	if len(parts) != 1 || parts[0].Kind != base || parts[0].Seq != seq || parts[0].Provenance != "client" {
		t.Fatalf("parts: %+v, want one base with seq %d", parts, seq)
	}
	only := Collection{Org: c.Org, Key: c.Key, keys: CalendarKeys{uint64(c.Key.Version()): c.Key}, Owner: c.Owner, Role: c.Role, Chain: c.Chain, self: c.self}
	uid := must(ical.NewDecoder(bytes.NewReader(e.Skeleton)).Decode())(t).Children
	id, comp := "", ""
	for _, k := range uid {
		if k.Name == ical.CompEvent || k.Name == ical.CompToDo {
			id, comp = k.Props.Get(ical.PropUID).Value, k.Name
		}
	}
	if _, err := only.OpenItem(stored(id, comp, e)); err != nil {
		t.Errorf("not under the newest key: %v", err)
	}
	if bytes.Contains(e.Skeleton, []byte("MARKER")) || bytes.Contains(e.Sealed, []byte("MARKER")) {
		t.Errorf("content in the clear: %s", e.Skeleton)
	}
}

// What a kept calendar seals opens at a sign-in, and the other way round, over every edit there is. An
// entry under an older key moves to the newest with its next edit.
func TestSealingFromEitherSide(t *testing.T) {
	p := newPerson(t)
	early := must(p.unlock().OpenCollection(p.calendar))(t)
	old := stored("old", ical.CompEvent, must(early.SealNewEvent("old", []byte(standup), sealNow))(t))
	p.calendar = p.rotated(p.calendar, nil)
	k := p.restart(p.keep(nil, p.calendar, p.tasks))
	a := p.unlock()
	type side struct{ calendar, tasks *Collection }
	fresh := side{must(a.OpenCollection(p.calendar))(t), must(a.OpenCollection(p.tasks))(t)}
	kept := side{p.opens(k, p.calendar), p.opens(k, p.tasks)}

	for name, c := range map[string]struct{ writes, reads side }{
		"kept, read fresh": {kept, fresh}, "fresh, read kept": {fresh, kept},
	} {
		t.Run(name, func(t *testing.T) {
			w, r := c.writes, c.reads
			read := func(in *Collection, it PersonalItem) map[string]any {
				t.Helper()
				v := must(in.ReadItem(it))(t)
				if v["editable"] != true || v["origin"] != nil {
					t.Errorf("editable %v, origin %v", v["editable"], v["origin"])
				}
				return v
			}
			e := must(w.calendar.SealNewEvent("e-1", []byte(standup), sealNow))(t)
			onePart(t, w.calendar, e, 1)
			event := stored("e-1", ical.CompEvent, e)
			if v := read(r.calendar, event); v["title"] != "MARKER standup" || v["location"] != "MARKER room" || v["series_start"] != "2026-12-14T09:00:00Z" {
				t.Errorf("new event: %v", v)
			}
			// The two sides take turns.
			e = must(r.calendar.SealEditEvent(event, []byte(moved), sealNow))(t)
			onePart(t, r.calendar, e, 2)
			event = stored("e-1", ical.CompEvent, e)
			if v := read(w.calendar, event); v["title"] != "MARKER moved" || v["series_start"] != "2026-12-14T10:00:00Z" {
				t.Errorf("edited event: %v", v)
			}
			e = must(w.calendar.SealDeleteOccurrence(event, "20261215T100000Z", sealNow))(t)
			onePart(t, w.calendar, e, 3)
			if !bytes.Contains(e.Skeleton, []byte("EXDATE")) {
				t.Errorf("the occurrence is still there: %s", e.Skeleton)
			}
			read(r.calendar, stored("e-1", ical.CompEvent, e))

			e = must(w.calendar.SealEditEvent(old, []byte(moved), sealNow))(t)
			onePart(t, w.calendar, e, 2)

			e = must(w.tasks.SealNewTask("t-1", []byte(chore), sealNow))(t)
			onePart(t, w.tasks, e, 1)
			task := stored("t-1", ical.CompToDo, e)
			if v := read(r.tasks, task); v["title"] != "MARKER chore" || v["task"].(map[string]any)["due"] != "2026-12-20" {
				t.Errorf("new task: %v", v)
			}
			e = must(r.tasks.SealEditTask(task, []byte(`{"status":"COMPLETED"}`), "Europe/London", sealNow))(t)
			onePart(t, r.tasks, e, 2)
			before, after := read(w.tasks, task), read(w.tasks, stored("t-1", ical.CompToDo, e))
			if after["title"] != "MARKER chore" || after["task"].(map[string]any)["completed_at"] == "" ||
				reflect.DeepEqual(before["task"], after["task"]) {
				t.Errorf("edited task: %v", after)
			}
		})
	}
}

// An entry that holds a single date of somebody's series goes whole with that date; one that never repeats has no date to take.
func TestSealDeleteOccurrenceOfTheLast(t *testing.T) {
	s := newSealed(t)
	raw := strings.Replace(visit, "SUMMARY", "RECURRENCE-ID:20261214T090000Z\r\nSUMMARY", 1)
	alone := stored("visit", ical.CompEvent, must(s.c.SealBase("visit", 1, []byte(raw), skeleton.Holder, nil, nil))(t))
	if e, err := s.c.SealDeleteOccurrence(alone, "20261214T090000Z", sealNow); err != ErrDeleteWhole || e != nil {
		t.Errorf("the only date: %v", err)
	}
	once := stored("visit", ical.CompEvent, must(s.c.SealBase("visit", 1, []byte(visit), skeleton.Holder, nil, nil))(t))
	if e, err := s.c.SealDeleteOccurrence(once, "20261214T090000Z", sealNow); err != RefusedInvalid || e != nil {
		t.Errorf("an event that doesn't repeat: %v", err)
	}
}

// The word to delete an entry whole is a write too.
func TestSealDeleteWholeNeedsAWritableCalendar(t *testing.T) {
	s := newSealed(t)
	raw := strings.Replace(visit, "SUMMARY", "RECURRENCE-ID:20261214T090000Z\r\nSUMMARY", 1)
	alone := stored("visit", ical.CompEvent, must(s.c.SealBase("visit", 1, []byte(raw), skeleton.Holder, nil, nil))(t))
	reader, due := *s.c, *s.c
	reader.Role, due.Due = "reader", true
	for want, c := range map[error]*Collection{RefusedReadOnly: &reader, RefusedDue: &due, ErrDeleteWhole: s.c} {
		if e, err := c.SealDeleteOccurrence(alone, "20261214T090000Z", sealNow); err != want || e != nil {
			t.Errorf("%v, want %v", err, want)
		}
	}
}

// An object within the limit can pass it as a base, which adds a header: that is too large as well.
func TestSealingTooLarge(t *testing.T) {
	s := newSealed(t)
	of := func(size int) []byte {
		raw := strings.Replace(visit, "SUMMARY:Visit\r\n", "SUMMARY:Visit\r\nDESCRIPTION:\r\n", 1)
		return []byte(strings.Replace(raw, "DESCRIPTION:", "DESCRIPTION:"+strings.Repeat("x", size-len(raw)), 1))
	}
	if _, err := s.c.SealBase("visit", 1, of(calendar.MaxObjectSize*9/10), skeleton.Holder, nil, nil); err != nil {
		t.Error("control:", err)
	}
	for _, size := range []int{calendar.MaxObjectSize - 1, calendar.MaxObjectSize} {
		if e, err := s.c.SealBase("visit", 1, of(size), skeleton.Holder, nil, nil); err != RefusedTooLarge || e != nil {
			t.Errorf("%d bytes: %v", size, err)
		}
	}
	long, _ := json.Marshal(strings.Repeat("x", calendar.MaxObjectSize))
	if e, err := s.c.SealNewEvent("n", []byte(strings.Replace(standup, `"MARKER notes"`, string(long), 1)), sealNow); err == nil || e != nil {
		t.Errorf("a new event: %v", err)
	}
}

// An edit keeps what the entry remembers about its messages and guests.
func TestSealEditKeepsState(t *testing.T) {
	s := newSealed(t)
	item := s.item(s.holder(contentkey.PartV2{Kind: base, Seq: 1}, s.base))
	before := must(s.c.OpenItem(item))(t)
	if len(before.Merged.State) == 0 {
		t.Fatal("the entry has no state to keep")
	}
	one := strings.Replace(moved, `"custom"`, `""`, 1)
	e := must(s.c.SealEditEvent(item, []byte(one), sealNow))(t)
	after := must(s.c.OpenItem(stored("visit", ical.CompEvent, e)))(t)
	if !bytes.Equal(before.Merged.State, after.Merged.State) || !bytes.Equal(before.Merged.Guests, after.Merged.Guests) {
		t.Errorf("state %q, guests %q", after.Merged.State, after.Merged.Guests)
	}
}

// every calls each sealing call that should succeed on a writable c, and reports what each answers.
func every(t *testing.T, c *Collection, event, task PersonalItem) map[string]error {
	t.Helper()
	out := map[string]error{}
	add := func(name string, e *SealedEntry, err error) {
		if (e == nil) != (err != nil) {
			t.Errorf("%s: neither an entry nor an error", name)
		}
		out[name] = err
	}
	e, err := c.SealNewEvent("new", []byte(standup), sealNow)
	add("new event", e, err)
	e, err = c.SealNewTask("new", []byte(chore), sealNow)
	add("new task", e, err)
	e, err = c.SealEditEvent(event, []byte(moved), sealNow)
	add("edit event", e, err)
	e, err = c.SealDeleteOccurrence(event, "20261215T090000Z", sealNow)
	add("delete occurrence", e, err)
	e, err = c.SealEditTask(task, []byte(`{"status":"COMPLETED"}`), "UTC", sealNow)
	add("edit task", e, err)
	return out
}

func answers(t *testing.T, name string, got map[string]error, want error) {
	t.Helper()
	for call, err := range got {
		if err != want {
			t.Errorf("%s, %s: %v, want %v", name, call, err, want)
		}
	}
}

func TestSealingNeedsAWritableCalendar(t *testing.T) {
	p := newPerson(t)
	created := lastOf(t, p.calendar.Chain).Hash()
	// Both entries in one calendar: the sealing calls don't ask which kind a collection holds.
	first := must(p.unlock().OpenCollection(p.calendar))(t)
	event := stored("e", ical.CompEvent, must(first.SealNewEvent("e", []byte(standup), sealNow))(t))
	task := stored("t", ical.CompToDo, must(first.SealNewTask("t", []byte(chore), sealNow))(t))
	k := p.keep(nil, p.calendar)
	answers(t, "control", every(t, p.opens(p.restart(k), p.calendar), event, task), nil)

	reader := *first
	reader.Role = "reader"
	answers(t, "a reader", every(t, &reader, event, task), RefusedReadOnly)

	// A newest key in doubt since the sign-in.
	keys := must(decodeKeys(bytes.Clone(k.Keys)))(t)
	keys["personal-alice"][1] = keptKey{keys["personal-alice"][1].seed, true}
	c := p.opens(p.restart(&Kept{Keys: must(keys.encode())(t), Floor: k.Floor}), p.calendar)
	if c.Writable() {
		t.Error("a doubted calendar is writable")
	}
	answers(t, "doubted", every(t, c, event, task), RefusedDue)

	// Once shared it doesn't open from kept keys at all.
	if c, err := p.restart(k).OpenCollection(p.shared(p.calendar)); err != RefusedShared || c != nil {
		t.Errorf("a shared calendar: %v", err)
	}

	// The account's key was replaced: the calendar's is due, at a sign-in as after a restart.
	q := *p
	q.bundle(func(r contentkey.Record) {
		r.Fields[6], r.Fields[7] = []byte("2"), must(contentkey.NewKeyPair())(t).PublicKey()
	})
	answers(t, "a replaced account key", every(t, q.opens(q.restart(k), q.calendar), event, task), RefusedDue)

	// A device that made the newest key was revoked.
	tablet := p.tablet()
	p.calendar = p.rotated(p.calendar, tablet)
	k = p.keep(k.Floor, p.calendar)
	answers(t, "control with a tablet", every(t, p.opens(p.restart(k), p.calendar), event, task), nil)
	p.loseTablet(created)
	for name, c := range map[string]*Collection{"kept": p.opens(p.restart(k), p.calendar), "fresh": must(p.unlock().OpenCollection(p.calendar))(t)} {
		answers(t, "a revoked tablet, "+name, every(t, c, event, task), RefusedDue)
	}
}

// What somebody else wrote, or what came late under a replaced key, is never sealed again as the holder's.
func TestSealingOnlyTheHoldersEntries(t *testing.T) {
	s := newSealed(t)
	label, link := s.patch(skeleton.Op{Op: "conference", URL: "https://meet.example/x"})
	own := s.holder(contentkey.PartV2{Kind: base, Seq: 1}, s.base)
	late := s.item(own)
	late.Late = []int{0}
	one := []byte(strings.Replace(moved, `"custom"`, `""`, 1))
	for name, item := range map[string]PersonalItem{
		"a booking":            s.item(s.worker(contentkey.PartV2{Kind: base, Seq: 1, Provenance: "booking"}, s.base)),
		"an event with a room": s.item(own, s.worker(contentkey.PartV2{Kind: patch, Seq: 2, Provenance: "meeting", Label: label}, link)),
		"a late part":          late,
	} {
		if e, err := s.c.SealEditEvent(item, one, sealNow); err != RefusedNotYours || e != nil {
			t.Errorf("%s, edit: %v", name, err)
		}
		if e, err := s.c.SealDeleteOccurrence(item, "20261214T090000Z", sealNow); err != RefusedNotYours || e != nil {
			t.Errorf("%s, delete: %v", name, err)
		}
	}
	if _, err := s.c.SealEditEvent(s.item(own), one, sealNow); err != nil {
		t.Error("control:", err)
	}
	if e, err := s.c.SealEditEvent(s.item(s.holder(contentkey.PartV2{Kind: base, Seq: math.MaxUint64}, s.base)), one, sealNow); err == nil || e != nil {
		t.Error("sealed past the last seq")
	}
}

func TestSealingRefusesBadInput(t *testing.T) {
	s := newSealed(t)
	event := stored("e", ical.CompEvent, must(s.c.SealNewEvent("e", []byte(standup), sealNow))(t))
	task := stored("t", ical.CompToDo, must(s.c.SealNewTask("t", []byte(chore), sealNow))(t))
	newEvent := func(uid, fields string) error { _, err := s.c.SealNewEvent(uid, []byte(fields), sealNow); return err }
	newTask := func(uid, fields string) error { _, err := s.c.SealNewTask(uid, []byte(fields), sealNow); return err }
	editEvent := func(it PersonalItem, edit string) error {
		_, err := s.c.SealEditEvent(it, []byte(edit), sealNow)
		return err
	}
	editTask := func(it PersonalItem, fields string) error {
		_, err := s.c.SealEditTask(it, []byte(fields), "UTC", sealNow)
		return err
	}
	_, noDate := s.c.SealDeleteOccurrence(event, "20270101T000000Z", sealNow)
	for name, err := range map[string]error{
		"no uid":                      newEvent("", standup),
		"a uid of two lines":          newEvent("a\r\nSUMMARY:MARKER", standup),
		"a uid that isn't text":       newEvent("\xec", standup),
		"a uid iCalendar escapes":     newTask("a;b", chore),
		"a uid too long":              newEvent(strings.Repeat("u", 256), standup),
		"a task without a uid":        newTask("", chore),
		"an unknown field":            newEvent("n", strings.Replace(standup, `"title"`, `"MARKER":1,"title"`, 1)),
		"something after the fields":  newEvent("n", standup+"}"),
		"an end before the start":     newEvent("n", strings.Replace(standup, "T09:15", "T08:15", 1)),
		"a custom rule on a new one":  newEvent("n", strings.Replace(standup, "daily", "custom", 1)),
		"an unknown scope":            editEvent(event, strings.Replace(moved, `"all"`, `"MARKER"`, 1)),
		"a task as an event":          editEvent(task, moved),
		"an event as a task":          editTask(event, `{"status":"COMPLETED"}`),
		"a task without a title":      newTask("n", `{"notes":"MARKER"}`),
		"a task with a parent":        newTask("n", `{"title":"x","parent":"p"}`),
		"a task given a parent":       editTask(task, `{"parent":"p"}`),
		"an unknown task field":       editTask(task, `{"MARKER":1}`),
		"an unknown status":           editTask(task, `{"status":"MARKER"}`),
		"a date the series hasn't on": noDate,
	} {
		if err != RefusedInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := newEvent(strings.Repeat("u", 255), standup); err != nil {
		t.Error("the longest uid:", err)
	}
	// Another entry's name on what the server sent: it doesn't open.
	other := event
	other.UID = "other"
	if err := editEvent(other, moved); err == nil {
		t.Error("an entry under another uid was sealed")
	}
}

// Whatever a client hands in, an entry comes out that opens as the holder's own, or nothing does.
func FuzzSealing(f *testing.F) {
	for _, s := range []string{standup, moved, chore, `{"status":"COMPLETED"}`, `{"title":"x","rrule":"FREQ=DAILY"}`, `{}`, `null`, "\x00"} {
		f.Add("uid", []byte(s), "20261215T090000Z", "Europe/London")
	}
	f.Fuzz(func(t *testing.T, uid string, raw []byte, date, zone string) {
		s := fuzzSealed(t)
		check := func(name, id, comp string, e *SealedEntry, err error) {
			if err != nil {
				if e != nil {
					t.Fatalf("%s: an entry and %v", name, err)
				}
				return
			}
			o, err := s.c.OpenItem(stored(id, comp, e))
			if err != nil || !o.HolderOnly() {
				t.Fatalf("%s: sealed what doesn't open: %v\n%s", name, err, e.Skeleton)
			}
		}
		e, err := s.c.SealNewEvent(uid, raw, sealNow)
		check("new event", uid, ical.CompEvent, e, err)
		e, err = s.c.SealNewTask(uid, raw, sealNow)
		check("new task", uid, ical.CompToDo, e, err)
		e, err = s.c.SealEditEvent(s.event, raw, sealNow)
		check("edit event", "e", ical.CompEvent, e, err)
		e, err = s.c.SealDeleteOccurrence(s.event, date, sealNow)
		check("delete occurrence", "e", ical.CompEvent, e, err)
		e, err = s.c.SealEditTask(s.task, raw, zone, sealNow)
		check("edit task", "t", ical.CompToDo, e, err)

		var item PersonalItem
		if json.Unmarshal(raw, &item) == nil {
			e, err = s.c.SealEditEvent(item, []byte(moved), sealNow)
			check("a served event", item.UID, ical.CompEvent, e, err)
		}
	})
}

type fuzzTarget struct {
	c           *Collection
	event, task PersonalItem
}

var fuzzed *fuzzTarget

// fuzzSealed is one calendar for every input: opening it takes longer than an input does.
func fuzzSealed(t *testing.T) *fuzzTarget {
	if fuzzed == nil {
		c := newSealed(t).c
		fuzzed = &fuzzTarget{c, stored("e", ical.CompEvent, must(c.SealNewEvent("e", []byte(standup), sealNow))(t)),
			stored("t", ical.CompToDo, must(c.SealNewTask("t", []byte(chore), sealNow))(t))}
	}
	return fuzzed
}
