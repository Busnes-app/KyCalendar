package skeleton

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"testing"
)

var updateV2 = flag.Bool("update-v2", false, "rewrite testdata/v2-split.json")

const v2SplitPath = "testdata/v2-split.json"

// v2Split is one stored v2 split: an object, its skeleton and base container, and what they
// merge back to. Clients outside the server split and merge by these bytes (EE3, EE4(5), (6)).
type v2Split struct {
	Name     string `json:"name"`
	Source   Source `json:"source"`
	Object   string `json:"object"`
	Skeleton string `json:"skeleton"`
	Base     string `json:"base_container"`
	Merged   string `json:"merged"`
}

func v2SplitCases() []v2Split {
	return []v2Split{
		// CN, a private parameter, an alarm, X-KY-HABIT/REPEAT-FROM/REF in the base; X-KY-ROOM and
		// the scheduling parameters in the skeleton.
		{Name: "meeting", Source: Holder, Object: string(v2Meeting)},
		// Two attendees with one address in different cases, and a third: sidecars keyed by
		// normalized address and duplicate index.
		{Name: "duplicate attendees", Source: "mail", Object: string(ics("BEGIN:VEVENT", "UID:d1", "DTSTAMP:20261201T090000Z",
			"ORGANIZER:mailto:alice@example.com",
			"ATTENDEE;CN=First:mailto:dup@example.com",
			"ATTENDEE;CN=Second;PARTSTAT=TENTATIVE:mailto:DUP@example.com",
			"ATTENDEE;CN=Bob;RSVP=TRUE:mailto:bob@example.com",
			"END:VEVENT"))},
		// A recurring event with an override: trust and sidecars keyed by RECURRENCE-ID.
		{Name: "override", Source: Signed("usr_alice"), Object: string(ics(
			"BEGIN:VEVENT", "UID:r1", "DTSTAMP:20261201T090000Z", "DTSTART:20261207T100000Z", "RRULE:FREQ=WEEKLY",
			"SUMMARY:Weekly", "ORGANIZER;CN=Alice:mailto:alice@example.com", "ATTENDEE;CN=Bob:mailto:bob@example.com", "END:VEVENT",
			"BEGIN:VEVENT", "UID:r1", "DTSTAMP:20261201T090000Z", "RECURRENCE-ID:20261214T100000Z", "DTSTART:20261214T110000Z",
			"SUMMARY:Weekly, moved", "ORGANIZER;CN=Alice:mailto:alice@example.com", "ATTENDEE;CN=Bob B;PARTSTAT=DECLINED:mailto:bob@example.com", "END:VEVENT"))},
	}
}

func splitVector(t *testing.T, c v2Split) v2Split {
	t.Helper()
	sk, enc := split(t, []byte(c.Object), c.Source)
	m := merged(t, sk, nil, base(1, enc))
	if len(m.Flags) != 0 {
		t.Fatalf("%s: flags %v", c.Name, m.Flags)
	}
	c.Skeleton, c.Base, c.Merged = string(sk), hex.EncodeToString(enc), string(m.ICal)
	return c
}

// The stored v2 splits still split, decode and merge to the same bytes.
func TestV2SplitVectors(t *testing.T) {
	if *updateV2 {
		var vs []v2Split
		for _, c := range v2SplitCases() {
			vs = append(vs, splitVector(t, c))
		}
		b, _ := json.MarshalIndent(vs, "", " ")
		if err := os.WriteFile(v2SplitPath, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(v2SplitPath)
	if err != nil {
		t.Fatal(err)
	}
	var vs []v2Split
	if err := json.Unmarshal(b, &vs); err != nil {
		t.Fatal(err)
	}
	if len(vs) != len(v2SplitCases()) {
		t.Fatalf("%d stored splits", len(vs))
	}
	for _, v := range vs {
		if got := splitVector(t, v); got != v {
			t.Errorf("%s: the split changed:\n%+v\nstored\n%+v", v.Name, got, v)
		}
		if err := ValidateV2([]byte(v.Skeleton)); err != nil {
			t.Errorf("%s: stored skeleton refused: %v", v.Name, err)
		}
		enc, _ := hex.DecodeString(v.Base)
		d, err := DecodeBase(enc)
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		if again, _ := EncodeBase(d, 0); !bytes.Equal(again, enc) {
			t.Errorf("%s: the stored base doesn't re-encode to its bytes", v.Name)
		}
		if m := merged(t, []byte(v.Skeleton), nil, base(1, enc)); string(m.ICal) != v.Merged || len(m.Flags) != 0 {
			t.Errorf("%s: the stored parts merge to\n%s\nflags %v", v.Name, m.ICal, m.Flags)
		}
	}
}
