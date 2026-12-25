package calexport

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestMergeICSStreamMatchesMergeICSAndBalancesMemory(t *testing.T) {
	tzA := "BEGIN:VTIMEZONE\r\nTZID:Custom\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0000\r\nTZOFFSETTO:+0000\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n"
	tzB := "BEGIN:VTIMEZONE\r\nTZID:Custom\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0200\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n"

	ev1 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n" + tzA +
		"BEGIN:VEVENT\r\nUID:u1\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Custom:20261210T090000\r\nSUMMARY:One\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	ev2 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n" + tzA +
		"BEGIN:VEVENT\r\nUID:u2\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Custom:20261211T090000\r\nSUMMARY:Two\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	ev3 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n" + tzB +
		"BEGIN:VEVENT\r\nUID:u3\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Custom:20261212T090000\r\nSUMMARY:Three\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	bad := "NOT AN ICALENDAR"

	cases := []struct {
		name string
		objs []Object
	}{
		{name: "empty", objs: nil},
		{name: "all unmerged", objs: []Object{{Name: "bad.ics", Data: []byte(bad)}}},
		{
			name: "dedup and rename timezones plus unmerged",
			objs: []Object{
				{Name: "1.ics", Data: []byte(ev1)},
				{Name: "2.ics", Data: []byte(ev2)},
				{Name: "3.ics", Data: []byte(ev3)},
				{Name: "bad.ics", Data: []byte(bad)},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantBody, wantItems, wantUnmerged, err := MergeICS(tc.objs)
			if err != nil {
				t.Fatalf("MergeICS: %v", err)
			}
			var gotBuf bytes.Buffer
			var live, peak int64
			gotItems, gotUnmerged, err := MergeICSStream(tc.objs, &gotBuf, MemoryHooks{
				Reserve: func(n int64) error {
					live += n
					if live > peak {
						peak = live
					}
					return nil
				},
				Release: func(n int64) {
					live -= n
					if live < 0 {
						t.Fatalf("negative live memory %d", live)
					}
				},
			})
			if err != nil {
				t.Fatalf("MergeICSStream: %v", err)
			}
			if live != 0 {
				t.Fatalf("unreleased working-set memory after merge: %d", live)
			}
			if len(tc.objs) > 0 && peak == 0 {
				t.Fatalf("expected non-zero peak working-set reservation")
			}
			if !bytes.Equal(gotBuf.Bytes(), wantBody) {
				t.Fatalf("stream output differs from MergeICS:\ngot:\n%s\nwant:\n%s", gotBuf.String(), string(wantBody))
			}
			if gotItems != wantItems {
				t.Fatalf("items=%d, want %d", gotItems, wantItems)
			}
			if len(gotUnmerged) != len(wantUnmerged) {
				t.Fatalf("unmerged=%v, want %d", gotUnmerged, len(wantUnmerged))
			}
			for i := range wantUnmerged {
				if gotUnmerged[i] != wantUnmerged[i].Name {
					t.Fatalf("unmerged[%d]=%q, want %q", i, gotUnmerged[i], wantUnmerged[i].Name)
				}
			}
		})
	}

	t.Run("reserve failure releases all prior reservations", func(t *testing.T) {
		limitErr := errors.New("limit reached")
		var live int64
		var buf bytes.Buffer
		objs := []Object{
			{Name: "1.ics", Data: []byte(ev1)},
			{Name: "3.ics", Data: []byte(ev3)},
		}
		_, _, err := MergeICSStream(objs, &buf, MemoryHooks{
			Reserve: func(n int64) error {
				if live+n > 2000 {
					return limitErr
				}
				live += n
				return nil
			},
			Release: func(n int64) {
				live -= n
			},
		})
		if !errors.Is(err, limitErr) {
			t.Fatalf("expected limitErr, got %v", err)
		}
		if live != 0 {
			t.Fatalf("leaked %d reserved bytes after reserve error", live)
		}
	})
}

func TestMergeICSStreamTimezoneVariantDedupAndCap(t *testing.T) {
	makeObj := func(name, tzid, tzname string) Object {
		ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n" +
			"BEGIN:VTIMEZONE\r\nTZID:" + tzid + "\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0000\r\nTZOFFSETTO:+0000\r\nTZNAME:" + tzname + "\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
			"BEGIN:VEVENT\r\nUID:" + name + "\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=" + tzid + ":20261210T090000\r\nSUMMARY:" + name + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		return Object{Name: name, Data: []byte(ics)}
	}

	// Pre-existing literal "Custom (2)" must not collide with a renamed "Custom" variant, and
	// reusing that renamed variant in a later object must resolve in O(1) without re-emitting it.
	objs := []Object{
		makeObj("1.ics", "Custom (2)", "LITERAL"),
		makeObj("2.ics", "Custom", "BASE"),
		makeObj("3.ics", "Custom", "ALT"),
		makeObj("4.ics", "Custom", "ALT"),
	}
	var buf bytes.Buffer
	var live int64
	items, unmerged, err := MergeICSStream(objs, &buf, MemoryHooks{
		Reserve: func(n int64) error { live += n; return nil },
		Release: func(n int64) { live -= n },
	})
	if err != nil || items != 4 || len(unmerged) != 0 || live != 0 {
		t.Fatalf("MergeICSStream collision/dedup: items=%d unmerged=%v live=%d err=%v", items, unmerged, live, err)
	}
	ics := buf.String()
	if got := strings.Count(ics, "BEGIN:VTIMEZONE"); got != 3 {
		t.Fatalf("expected 3 VTIMEZONE blocks, got %d:\n%s", got, ics)
	}
	if !strings.Contains(ics, "TZID:Custom (3)") {
		t.Fatalf("expected renamed variant to skip occupied Custom (2) and use Custom (3):\n%s", ics)
	}
	wantBody, _, _, err := MergeICS(objs)
	if err != nil {
		t.Fatalf("MergeICS: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), wantBody) {
		t.Fatalf("MergeICSStream output differed from MergeICS")
	}

	// Exceeding MaxTimezones returns ErrTooManyTimezones and releases all reserved memory.
	var many []Object
	for i := 0; i < 6; i++ {
		many = append(many, makeObj(fmt.Sprintf("m%d.ics", i), "Shared", fmt.Sprintf("V%d", i)))
	}
	buf.Reset()
	live = 0
	_, _, err = MergeICSStream(many, &buf, MemoryHooks{
		Reserve:      func(n int64) error { live += n; return nil },
		Release:      func(n int64) { live -= n },
		MaxTimezones: 5,
	})
	if !errors.Is(err, ErrTooManyTimezones) {
		t.Fatalf("expected ErrTooManyTimezones, got %v", err)
	}
	if live != 0 {
		t.Fatalf("leaked %d reserved bytes after ErrTooManyTimezones", live)
	}

	// Past the limit the merge counts every distinct definition left, repeats once, each charged
	// to the hooks, and names how many the calendar holds.
	many = append(many, makeObj("m6.ics", "Shared", "V7"), makeObj("m7.ics", "Shared", "V7"), makeObj("m8.ics", "Shared", "V0"))
	beyond := 0
	_, _, err = MergeICSStream(many, io.Discard, MemoryHooks{
		Reserve: func(n int64) error {
			if n == beyondEntryBytes {
				beyond++
			}
			live += n
			return nil
		},
		Release:      func(n int64) { live -= n },
		MaxTimezones: 2,
	})
	var tz *TooManyTimezonesError
	if !errors.As(err, &tz) || tz.Limit != 2 || tz.Needed != 7 || beyond != 5 || live != 0 {
		t.Fatalf("counting past the limit: %v (%+v), %d charged, %d live", err, tz, beyond, live)
	}
	// The count stays inside the memory budget: a budget spent while counting ends the merge
	// with the budget's error, everything released.
	spent := errors.New("budget spent")
	_, _, err = MergeICSStream(many, io.Discard, MemoryHooks{
		Reserve: func(n int64) error {
			if n == beyondEntryBytes {
				return spent
			}
			live += n
			return nil
		},
		Release:      func(n int64) { live -= n },
		MaxTimezones: 2,
	})
	if !errors.Is(err, spent) || live != 0 {
		t.Fatalf("budget spent while counting: %v, %d live", err, live)
	}
}

// An object the merger refuses changes nothing: a zone it would have brought is not taken as
// written, so a later object still carries its own.
func TestMergerRefusesWithoutATrace(t *testing.T) {
	zone := func(id string) string {
		return "BEGIN:VTIMEZONE\r\nTZID:" + id + "\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n"
	}
	event := func(uid, tzid string, zones ...string) []byte {
		return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n" + strings.Join(zones, "") + "BEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=" + tzid + ":20261210T090000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	}
	m := NewMerger(2)
	var b bytes.Buffer
	if err := m.Add(event("one", "A", zone("A")), &b); err != nil {
		t.Fatal(err)
	}
	before := b.String()
	if err := m.Add(event("two", "B", zone("B"), zone("C")), &b); !errors.Is(err, ErrTooManyTimezones) {
		t.Fatalf("over the limit: %v", err)
	}
	if err := m.Add([]byte("NOT AN ICALENDAR"), &b); err == nil {
		t.Fatal("an unreadable object was merged")
	}
	// This one parses but can't be written back: an event needs a UID.
	if err := m.Add(bytes.Replace(event("four", "B", zone("B")), []byte("UID:four\r\n"), nil, 1), &b); err == nil {
		t.Fatal("an object that can't be written back was merged")
	}
	if b.String() != before {
		t.Fatal("a refused object left bytes in the file")
	}
	if err := m.Add(event("three", "B", zone("B")), &b); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if strings.Count(out, "TZID:B\r\n") != 1 || strings.Contains(out, "UID:two") || strings.Count(out, "BEGIN:VCALENDAR") != 1 {
		t.Fatalf("merged file:\n%s", out)
	}
}

// An object that defines one zone twice brings one definition, also where the file has room for
// exactly one more: in the browser's file (a Merger) and in the server's whole calendar (MergeICS).
func TestAZoneDefinedTwiceCountsOnce(t *testing.T) {
	zone := func(id, offset string) string {
		return "BEGIN:VTIMEZONE\r\nTZID:" + id + "\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:" + offset + "\r\nTZOFFSETTO:" + offset + "\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n"
	}
	object := func(uid, tzid string, zones ...string) Object {
		return Object{Name: uid, Data: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n" + strings.Join(zones, "") + "BEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=" + tzid + ":20261210T090000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")}
	}
	// The last object's zone needs a name of its own: "Z0" is taken by another definition.
	twice := object("last", "Z0", zone("Z0", "+0200"), zone("Z0", "+0200"))
	check := func(t *testing.T, out string, zones int) {
		t.Helper()
		if n := strings.Count(out, "BEGIN:VTIMEZONE"); n != zones {
			t.Errorf("%d time zones, want %d", n, zones)
		}
		if strings.Count(out, "TZID:Z0 (2)\r\n") != 1 || !strings.Contains(out, "DTSTART;TZID=Z0 (2):20261210T090000") {
			t.Errorf("the last object lost its zone:\n%s", out[max(0, len(out)-600):])
		}
	}
	t.Run("browser", func(t *testing.T) {
		m := NewMerger(2)
		var b bytes.Buffer
		for _, o := range []Object{object("first", "Z0", zone("Z0", "+0100")), twice} {
			if err := m.Add(o.Data, &b); err != nil {
				t.Fatalf("%s: %v", o.Name, err)
			}
		}
		if err := m.Add(object("over", "Z1", zone("Z1", "+0100"), zone("Z1", "+0100")).Data, &b); !errors.Is(err, ErrTooManyTimezones) {
			t.Errorf("past the limit: %v", err)
		}
		if err := m.Close(&b); err != nil {
			t.Fatal(err)
		}
		check(t, b.String(), 2)
	})
	t.Run("server", func(t *testing.T) {
		var objs []Object
		for i := range DefaultMaxTimezones - 1 {
			id := fmt.Sprintf("Z%d", i)
			objs = append(objs, object(fmt.Sprintf("o%d", i), id, zone(id, "+0100")))
		}
		objs = append(objs, twice)
		body, items, unmerged, err := MergeICS(objs)
		if err != nil || items != len(objs) || len(unmerged) != 0 {
			t.Fatalf("%d of %d objects, %d apart: %v", items, len(objs), len(unmerged), err)
		}
		check(t, string(body), DefaultMaxTimezones)
		var stream bytes.Buffer
		if _, _, err := MergeICSStream(objs, &stream, MemoryHooks{}); err != nil || !bytes.Equal(stream.Bytes(), body) {
			t.Errorf("the archive's merge differs: %v", err)
		}
	})
}

// failAfter fails every write once n bytes went through.
type failAfter struct{ n int }

func (f *failAfter) Write(p []byte) (int, error) {
	if f.n -= len(p); f.n < 0 {
		return 0, errors.New("disk full")
	}
	return len(p), nil
}

// A write that failed may have left part of an object in the file, so nothing follows it, not even
// on a writer that works, and every later call says so.
func TestMergerIsFinishedByAFailedWrite(t *testing.T) {
	event := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:one\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261210T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	header := len(icsHeader)
	for name, n := range map[string]int{"header": 0, "object": header + 10} {
		m := NewMerger(1)
		first := m.Add(event, &failAfter{n})
		if !errors.Is(first, ErrWrite) || !strings.Contains(first.Error(), "disk full") {
			t.Fatalf("%s: %v", name, first)
		}
		var b bytes.Buffer
		if err := m.Add(event, &b); err != first {
			t.Errorf("%s: the next object: %v", name, err)
		}
		if err := m.Close(&b); err != first || b.Len() != 0 {
			t.Errorf("%s: the end: %v, %d bytes", name, err, b.Len())
		}
	}
	m := NewMerger(1)
	if err := m.Close(&failAfter{}); !errors.Is(err, ErrWrite) {
		t.Errorf("a failed end: %v", err)
	}
}

// A file of its own has no line that only some programs see: a CR ends one for them, and no other
// byte changes.
func TestAloneKeepsNoLooseCR(t *testing.T) {
	for in, want := range map[string]string{
		"":                                   "",
		"A:1\r\nB:2\r\n":                     "A:1\r\nB:2\r\n",
		"A:1\rURL:x\r\nB:2\n":                "A:1URL:x\r\nB:2\n",
		"\rA:1\r\r\nB:\r":                    "A:1\r\nB:",
		"SUMMARY:\u00fc\\n two\r\n fold\r\n": "SUMMARY:\u00fc\\n two\r\n fold\r\n",
	} {
		if got := string(Alone([]byte(in))); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
