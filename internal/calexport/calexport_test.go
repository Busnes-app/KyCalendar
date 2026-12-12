package calexport

import (
	"bytes"
	"errors"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/store"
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
		objs []*store.CalendarObject
	}{
		{name: "empty", objs: nil},
		{name: "all unmerged", objs: []*store.CalendarObject{{Name: "bad.ics", Data: []byte(bad)}}},
		{
			name: "dedup and rename timezones plus unmerged",
			objs: []*store.CalendarObject{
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
		objs := []*store.CalendarObject{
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
