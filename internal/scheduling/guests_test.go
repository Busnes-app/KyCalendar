package scheduling_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
)

const (
	anna = itip.Address("mailto:anna@example.com")
	ben  = itip.Address("mailto:ben@example.com")
	cleo = itip.Address("mailto:cleo@example.com")
)

// weekly is Anna's series on Thursdays with Ben and Cleo. Each of dates is "day PARTSTAT …": a change of that
// day with Ben's answer, and more lines.
func weekly(t *testing.T, seq, answer string, dates ...string) *ical.Calendar {
	t.Helper()
	event := func(answer, times string) string {
		return "BEGIN:VEVENT\nUID:w\nDTSTAMP:20261201T000000Z\nSEQUENCE:" + seq + "\n" + times + "\nORGANIZER:mailto:anna@example.com\n" +
			"ATTENDEE;PARTSTAT=" + answer + ":mailto:ben@example.com\nATTENDEE:mailto:cleo@example.com\nEND:VEVENT\n"
	}
	ics := "BEGIN:VCALENDAR\nVERSION:2.0\nPRODID:x\n" + event(answer, "DTSTART:20261203T090000Z\nDTEND:20261203T100000Z\nRRULE:FREQ=WEEKLY")
	for _, d := range dates {
		day, rest, _ := strings.Cut(d, " ")
		ps, start, _ := strings.Cut(rest, " ")
		if start == "" {
			start = "T090000Z"
		}
		ics += event(ps, "RECURRENCE-ID:202612"+day+"T090000Z\nDTSTART:202612"+day+start+"\nDURATION:PT1H")
	}
	return decode(t, strings.ReplaceAll(ics+"END:VCALENDAR\n", "\n", "\r\n"))
}

func reply(t *testing.T, day, answer string) scheduling.GuestMessage {
	t.Helper()
	if day != "" {
		day = "RECURRENCE-ID:202612" + day + "T090000Z\n"
	}
	return scheduling.GuestMessage{To: anna, Method: itip.MethodReply, Calendar: decode(t, strings.ReplaceAll("BEGIN:VCALENDAR\nVERSION:2.0\nPRODID:x\nMETHOD:REPLY\n"+
		"BEGIN:VEVENT\nUID:w\nDTSTAMP:20261201T000000Z\n"+day+"ORGANIZER:mailto:anna@example.com\nATTENDEE;PARTSTAT="+answer+":mailto:ben@example.com\nEND:VEVENT\nEND:VCALENDAR\n", "\n", "\r\n"))}
}

func TestGuestWriteSingleDates(t *testing.T) {
	const none, yes, no = "NEEDS-ACTION", "ACCEPTED", "DECLINED"
	invited := func(day string) string { return day + " " + none }
	other := weekly(t, "1", yes, invited("10"))
	other.Children[1].Props.Del(ical.PropAttendee)
	alien := weekly(t, "1", yes, invited("10"))
	alien.Children[1].Props.Get(ical.PropOrganizer).Value = string(cleo)
	mark := weekly(t, "1", none)
	mark.Children[0].Props.Del(ical.PropAttendee)
	mark.Children[0].Props.SetText(ical.PropStatus, "CANCELLED")

	type w = scheduling.GuestWrite
	type ms = []scheduling.GuestMessage
	both := func(cal *ical.Calendar) ms {
		return ms{{To: ben, Method: itip.MethodRequest, Calendar: cal}, {To: cleo, Method: itip.MethodRequest, Calendar: cal}}
	}
	moved := weekly(t, "2", yes, "10 "+none+" T140000Z")
	for name, c := range map[string]struct {
		w    w
		code string
	}{
		// The organizer.
		"a date moved":                     {w{Self: anna, Prev: weekly(t, "1", yes), Next: moved, Messages: both(moved)}, ""},
		"a date moved, nobody told":        {w{Self: anna, Prev: weekly(t, "1", yes), Next: moved, Unchanged: true}, "guest_missing"},
		"a date moved, not in the message": {w{Self: anna, Prev: weekly(t, "1", yes), Next: moved, Messages: both(weekly(t, "2", yes))}, "bad_message"},
		"an answer to a date filed":        {w{Self: anna, Prev: moved, Next: weekly(t, "2", yes, "10 "+no+" T140000Z"), Unchanged: true}, ""},
		"another guest list for a date":    {w{Self: anna, Next: other}, "bad_guest"},
		"another organizer for a date":     {w{Self: anna, Next: alien}, "bad_guest"},
		"a date the series doesn't have":   {w{Self: anna, Next: weekly(t, "1", yes, invited("11"))}, "event_repeats"},
		// Ben.
		"no to one date":                     {w{Self: ben, Prev: weekly(t, "1", yes), Next: weekly(t, "1", yes, "10 "+no), Messages: ms{reply(t, "10", no)}}, ""},
		"no to one date, not told":           {w{Self: ben, Prev: weekly(t, "1", yes), Next: weekly(t, "1", yes, "10 "+no), NotTold: []itip.Address{anna}}, ""},
		"no to one date, not said":           {w{Self: ben, Prev: weekly(t, "1", yes), Next: weekly(t, "1", yes, "10 "+no)}, "guest_missing"},
		"no to one date, sent for another":   {w{Self: ben, Prev: weekly(t, "1", yes), Next: weekly(t, "1", yes, "10 "+no), Messages: ms{reply(t, "17", no)}}, "bad_message"},
		"no to two dates, one said":          {w{Self: ben, Prev: weekly(t, "1", yes), Next: weekly(t, "1", yes, "10 "+no, "17 "+no), Messages: ms{reply(t, "10", no)}}, "guest_missing"},
		"no to one date, sent as yes":        {w{Self: ben, Prev: weekly(t, "1", yes), Next: weekly(t, "1", yes, "10 "+no), Messages: ms{reply(t, "10", yes)}}, "bad_message"},
		"no to one date, sent as to all":     {w{Self: ben, Prev: weekly(t, "1", yes), Next: weekly(t, "1", yes, "10 "+no), Messages: ms{reply(t, "", yes)}}, "guest_missing"},
		"yes to all but a date":              {w{Self: ben, Prev: weekly(t, "1", none, "10 "+no), Next: weekly(t, "1", yes, "10 "+no), Messages: ms{reply(t, "", yes)}}, ""},
		"yes to all with a changed date":     {w{Self: ben, Prev: weekly(t, "1", none, invited("10")), Next: weekly(t, "1", yes, "10 "+yes), Messages: ms{reply(t, "", yes)}}, ""},
		"a new version filed":                {w{Self: ben, Prev: weekly(t, "1", yes, "17 "+no), Next: weekly(t, "2", yes, "10 "+none+" T140000Z", "17 "+no), Filed: itip.MethodRequest}, ""},
		"a new version filed as answered":    {w{Self: ben, Prev: weekly(t, "1", none), Next: weekly(t, "2", none, "10 "+yes+" T140000Z"), Filed: itip.MethodRequest}, "guest_missing"},
		"an invitation filed as answered":    {w{Self: ben, Next: weekly(t, "1", none, "10 "+yes), Filed: itip.MethodRequest}, "guest_missing"},
		"removed":                            {w{Self: ben, Prev: weekly(t, "1", yes), Next: mark, Messages: ms{reply(t, "", no)}}, ""},
		"removed, not said":                  {w{Self: ben, Prev: weekly(t, "1", yes), Next: mark}, "guest_missing"},
		"removed after no":                   {w{Self: ben, Prev: weekly(t, "1", no), Next: mark}, ""},
		"removed after no to all but a date": {w{Self: ben, Prev: weekly(t, "1", no, "10 "+yes), Next: mark}, "guest_missing"},
		"called off by the organizer":        {w{Self: ben, Prev: weekly(t, "1", yes, "10 "+no), Next: mark, Filed: itip.MethodCancel}, ""},
	} {
		_, err := c.w.Check()
		var r *scheduling.GuestRefusal
		if errors.As(err, &r); (err == nil) != (c.code == "") || (r != nil && r.Code != c.code) {
			t.Errorf("%s: %v, want %q", name, err, c.code)
		}
	}
	two := reply(t, "10", no)
	two.Calendar.Children = append(two.Calendar.Children, reply(t, "17", no).Calendar.Children...)
	if _, err := (w{Self: ben, Prev: weekly(t, "1", yes), Next: weekly(t, "1", yes, "10 "+no, "17 "+no), Messages: ms{two}}).Check(); err == nil {
		t.Error("one message with two answers")
	}
}
