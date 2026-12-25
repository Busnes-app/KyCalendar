package calpart

import (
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
	cut := 0
	for _, x := range file.Skeletons {
		if len(x.Skeleton) == 0 || len(x.Parts[0].Lines) == 0 {
			continue
		}
		cut++
		o, code := Parse([]byte(strings.Join(x.Parts[0].Lines, "\r\n")+"\r\n"), x.Parts[0].Method)
		if code != None {
			t.Errorf("%s: %s", x.Name, code)
			continue
		}
		got, code := o.Skeleton()
		if want := strings.Join(x.Skeleton, "\r\n") + "\r\n"; code != None || string(got) != want {
			t.Errorf("%s: %q\n%s\nwant\n%s", x.Name, code, got, want)
		}
		// A skeleton is its own skeleton: so a server tells one from anything that says more.
		if sk, code := ReadSkeleton(got, o.Method); code != None || sk.UID != o.UID || sk.Organizer != o.Organizer {
			t.Errorf("%s: its own skeleton isn't taken: %q", x.Name, code)
		}
		for name, line := range map[string]string{"title": "SUMMARY:Lunch", "answer": "ATTENDEE;X-A=1:mailto:a@example.com"} {
			if _, code := ReadSkeleton([]byte(strings.Replace(string(got), "END:VEVENT", line+"\r\nEND:VEVENT", 1)), o.Method); code == None {
				t.Errorf("%s: a skeleton with a %s is taken", x.Name, name)
			}
		}
	}
	if cut < 5 {
		t.Fatalf("%d examples", cut)
	}
}
