package calpart

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// KyPost cuts the skeleton at its edge and the recipient's client cuts it again from the opened
// object: every example gives exactly the one named there. Examples KyPost doesn't take because of
// the mail around the object (two parts, a charset) say nothing about the cut and are left out.
func TestSkeletonSharedExamples(t *testing.T) {
	raw, err := os.ReadFile("../clientitip/testdata/calendar-sealed-send-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Skeletons []struct {
			Name, Code string
			Parts      []struct {
				Method, Charset string
				Lines           []string
				Base64          []byte
			}
			Skeleton []string
		}
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	cut, refused := 0, 0
	for _, x := range file.Skeletons {
		// Refused for the object itself, not for its sender or the mail around it.
		if x.Code != "" && len(x.Parts) == 1 && len(x.Parts[0].Lines) > 0 && x.Name != "an answer from another address than its ATTENDEE" {
			refused++
			o, code := Parse(t.Context(), []byte(strings.Join(x.Parts[0].Lines, "\r\n")+"\r\n"), x.Parts[0].Method)
			if code == None {
				_, code = o.Skeleton(t.Context())
			}
			if string(code) != x.Code {
				t.Errorf("%s: %q, want %q", x.Name, code, x.Code)
			}
		}
		if len(x.Skeleton) == 0 || len(x.Parts[0].Lines) == 0 {
			continue
		}
		cut++
		o, code := Parse(t.Context(), []byte(strings.Join(x.Parts[0].Lines, "\r\n")+"\r\n"), x.Parts[0].Method)
		if code != None {
			t.Errorf("%s: %s", x.Name, code)
			continue
		}
		got, code := o.Skeleton(t.Context())
		if want := strings.Join(x.Skeleton, "\r\n") + "\r\n"; code != None || string(got) != want {
			t.Errorf("%s: %q\n%s\nwant\n%s", x.Name, code, got, want)
		}
		// A skeleton is its own skeleton: so a server tells one from anything that says more.
		if sk, code := ReadSkeleton(t.Context(), got, o.Method); code != None || sk.UID != o.UID || sk.Organizer != o.Organizer {
			t.Errorf("%s: its own skeleton isn't taken: %q", x.Name, code)
		}
		for name, line := range map[string]string{"title": "SUMMARY:Lunch", "answer": "ATTENDEE;X-A=1:mailto:a@example.com"} {
			if _, code := ReadSkeleton(t.Context(), []byte(strings.Replace(string(got), "END:VEVENT", line+"\r\nEND:VEVENT", 1)), o.Method); code == None {
				t.Errorf("%s: a skeleton with a %s is taken", x.Name, name)
			}
		}
	}
	if cut < 5 || refused < 14 {
		t.Fatalf("%d examples, %d refused", cut, refused)
	}
}

// What two programs could read differently isn't cut, and a stopped request says so instead of refusing the mail.
func TestSkeletonReadsNothingTwoWays(t *testing.T) {
	const object = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VTIMEZONE\r\nTZID:A\\,B\r\nBEGIN:STANDARD\r\n" +
		"DTSTART:19700101T000000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20261209T090000Z\r\nDTSTART;TZID=\"A,B\":20261214T090000\r\nORGANIZER:mailto:pat@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	cut := func(ctx context.Context, edits ...string) (string, Code) {
		o, code := Parse(ctx, []byte(strings.NewReplacer(edits...).Replace(object)), "REQUEST")
		if code != None {
			return "", code
		}
		sk, code := o.Skeleton(ctx)
		return string(sk), code
	}
	if sk, code := cut(t.Context()); code != None || !strings.Contains(sk, "BEGIN:VTIMEZONE") {
		t.Errorf("the object as it is: %q\n%s", code, sk)
	}
	if sk, code := cut(t.Context(), `TZID="A,B"`, `TZID="A\,B"`); code != None || strings.Contains(sk, "BEGIN:VTIMEZONE") {
		t.Errorf("a parameter has no escapes, so it names another zone: %q\n%s", code, sk)
	}
	for name, edit := range map[string][]string{
		"a zone with two names":         {"TZID:A\\,B", "TZID:A\\,B\r\nTZID:C"},
		"a doubled parameter":           {"DTSTAMP:", "DTSTAMP;X-A=1;X-A=2:"},
		"one in the calendar's own":     {"VERSION:", "VERSION;X-A=1;X-A=2:"},
		"a control character in a zone": {"TZOFFSETTO:", "TZOFFSETTO;X-A=\x01:"},
	} {
		if _, code := cut(t.Context(), edit...); code != Unreadable {
			t.Errorf("%s: %q", name, code)
		}
	}
	long := strings.Repeat("a", 254-len("@example.com")) + "@example.com"
	if !BareAddress(long) || BareAddress("a"+long) || BareAddress("a..b@example.com") {
		t.Error("an address is at most 254 bytes and one that mail programs read as such")
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if _, code := cut(stopped); code != Busy {
		t.Errorf("stopped: %q", code)
	}
}
