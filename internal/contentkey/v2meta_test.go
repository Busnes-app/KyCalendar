package contentkey

import (
	"bytes"
	"strings"
	"testing"
)

// A calendar's sealed name and description open only for its key version, calendar and org, and
// the server's shape check accepts only one calendar-key base part (EE3, P6).
func TestV2CalendarMetaSealed(t *testing.T) {
	c := v2cal(t, "cal_meta", 2)
	sealed, err := c.SealCalendarMeta(tOrg, "MARKER-NAME", "MARKER-DESC")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("MARKER")) {
		t.Fatal("sealed metadata holds the plaintext")
	}
	if v, ok := CalendarMetaVersion(sealed); !ok || v != 2 {
		t.Fatalf("CalendarMetaVersion = %d, %v", v, ok)
	}
	if n, d, err := c.OpenCalendarMeta(tOrg, sealed); err != nil || n != "MARKER-NAME" || d != "MARKER-DESC" {
		t.Fatalf("open: %q %q %v", n, d, err)
	}
	if _, _, err := c.OpenCalendarMeta("org_other", sealed); err != ErrOpen {
		t.Fatal("metadata opens in another org")
	}
	if _, _, err := v2cal(t, "cal_other", 2).OpenCalendarMeta(tOrg, sealed); err != ErrOpen {
		t.Fatal("metadata opens for another calendar")
	}
	if _, _, err := v2cal(t, "cal_meta", 3).OpenCalendarMeta(tOrg, sealed); err != ErrOpen {
		t.Fatal("metadata opens under another version")
	}

	// Anything else fails the shape check: plaintext, an object part, a patch, a worker part.
	obj, _ := c.SealV2(tOrg, PartV2{Kind: PartBase, Seq: 1, Provenance: "client"}, "uid-1", []byte("x"))
	patch, _ := c.SealV2(tOrg, PartV2{Kind: PartPatch, Seq: 1, Provenance: "client", Label: "set SUMMARY VEVENT"}, "", []byte("x"))
	w, _ := NewWorkerKey()
	worker, _ := w.SealV2(tOrg, PartV2{Kind: PartBase, Seq: 1, Provenance: "feed"}, "cal_meta", 2, "", []byte("x"))
	two, _ := EncodePartsV2([]PartV2{obj, func() PartV2 { p := obj; p.Seq = 2; return p }()})
	for name, b := range map[string][]byte{
		"plaintext": []byte(`{"name":"MARKER"}`),
		"two parts": two,
		"patch":     must(EncodePartsV2([]PartV2{patch})),
		"worker":    must(EncodePartsV2([]PartV2{worker})),
		"too big":   append(append([]byte{}, sealed...), make([]byte, MaxCalendarMeta)...),
	} {
		if _, ok := CalendarMetaVersion(b); ok {
			t.Errorf("%s passes the shape check", name)
		}
	}
	if _, err := c.SealCalendarMeta(tOrg, strings.Repeat("n", MaxCalendarName+1), ""); err == nil {
		t.Error("an over-long name was sealed")
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}
