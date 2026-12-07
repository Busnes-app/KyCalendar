package skeleton

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/calendar"
)

func recurringSkeleton(overrides int) []byte {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//KyCalendar//Test//EN\r\n")
	b.WriteString("BEGIN:VEVENT\r\nUID:rec-1\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:20261206T090000Z\r\nDTEND:20261206T100000Z\r\nRRULE:FREQ=DAILY;COUNT=365\r\nEND:VEVENT\r\n")
	for i := range overrides {
		day := 1 + (i % 28)
		month := 1 + (i / 28)
		fmt.Fprintf(&b, "BEGIN:VEVENT\r\nUID:rec-1\r\nRECURRENCE-ID:2027%02d%02dT090000Z\r\nDTSTAMP:20261206T090000Z\r\nDTSTART:2027%02d%02dT110000Z\r\nDTEND:2027%02d%02dT120000Z\r\nEND:VEVENT\r\n",
			month, day, month, day, month, day)
	}
	b.WriteString("END:VCALENDAR\r\n")
	return []byte(b.String())
}

// F11 (E2EE spec EE16, P3): a recurring object whose overrides were folded into its base counts
// them once inside the base's length and stays writable under MaxObjectSize.
func TestBoundV2FoldedOverridesStayWritable(t *testing.T) {
	skel := recurringSkeleton(80)
	baseOverrides, err := OverridesV2(skel)
	if err != nil {
		t.Fatalf("OverridesV2: %v", err)
	}
	if len(baseOverrides) != 80 {
		t.Fatalf("overrides %d, want 80", len(baseOverrides))
	}
	baseLen := int64(120 << 10) // 120 KiB folded base: 80 * 120 KiB would exceed 1 MiB under v1's unrecorded bound
	bound, err := BoundV2(skel, baseOverrides, []PartBoundV2{{Base: true, Seq: 1, SealedLen: baseLen}})
	if err != nil {
		t.Fatalf("BoundV2: %v", err)
	}
	want := int64(len(skel)) + baseLen
	if bound != want {
		t.Fatalf("bound %d, want %d", bound, want)
	}
	if bound > calendar.MaxObjectSize {
		t.Fatalf("folded recurring object exceeds MaxObjectSize: %d > %d", bound, calendar.MaxObjectSize)
	}

	// Adding 5 new overrides after the base multiplies only the later patches by (1 + 5).
	skelPlus := recurringSkeleton(85)
	patchLen := int64(4 << 10)
	bound2, err := BoundV2(skelPlus, baseOverrides, []PartBoundV2{
		{Base: true, Seq: 1, SealedLen: baseLen},
		{Base: false, Seq: 2, SealedLen: patchLen},
	})
	if err != nil {
		t.Fatalf("BoundV2 with patch: %v", err)
	}
	want2 := int64(len(skelPlus)) + baseLen + patchLen*(1+5)
	if bound2 != want2 {
		t.Fatalf("bound2 %d, want %d", bound2, want2)
	}

	// Many un-folded overrides with a large patch exceed MaxObjectSize.
	bigPatch := int64(200 << 10)
	boundOver, err := BoundV2(skelPlus, baseOverrides, []PartBoundV2{
		{Base: true, Seq: 1, SealedLen: baseLen},
		{Base: false, Seq: 2, SealedLen: bigPatch},
	})
	if err != nil {
		t.Fatalf("BoundV2 big patch: %v", err)
	}
	if boundOver <= calendar.MaxObjectSize {
		t.Fatalf("un-folded big patch should exceed MaxObjectSize, got %d", boundOver)
	}
}

func TestBoundV2KeepAlarmsAndRejections(t *testing.T) {
	skel := recurringSkeleton(2)
	ovs, err := OverridesV2(skel)
	if err != nil {
		t.Fatal(err)
	}
	// Retained alarm-source base beside a keep-alarms newest base counts both bases once.
	b, err := BoundV2(skel, ovs, []PartBoundV2{
		{Base: true, KeepAlarms: false, Seq: 1, SealedLen: 3000},
		{Base: true, KeepAlarms: true, Seq: 2, SealedLen: 5000},
		{Base: false, Seq: 3, SealedLen: 500},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(len(skel)) + 5000 + 3000 + 500; b != want {
		t.Fatalf("keep-alarms bound %d, want %d", b, want)
	}

	// Bad skeleton (carries SUMMARY) refused.
	badSkel := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:u1\r\nSUMMARY:Leak\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	if _, err := BoundV2(badSkel, nil, []PartBoundV2{{Base: true, Seq: 1, SealedLen: 100}}); err == nil {
		t.Fatal("BoundV2 accepted skeleton with SUMMARY")
	}
	// Missing base, empty parts, duplicate seq, zero length, overflow all refused.
	if _, err := BoundV2(skel, ovs, nil); err == nil {
		t.Fatal("empty parts accepted")
	}
	if _, err := BoundV2(skel, ovs, []PartBoundV2{{Base: false, Seq: 1, SealedLen: 100}}); err == nil {
		t.Fatal("patch-only without base accepted")
	}
	if _, err := BoundV2(skel, ovs, []PartBoundV2{{Base: true, Seq: 1, SealedLen: 100}, {Base: false, Seq: 1, SealedLen: 50}}); err == nil {
		t.Fatal("duplicate seq accepted")
	}
	if _, err := BoundV2(skel, ovs, []PartBoundV2{{Base: true, Seq: 1, SealedLen: 0}}); err == nil {
		t.Fatal("zero sealed length accepted")
	}
	if _, err := BoundV2(skel, nil, []PartBoundV2{{Base: true, Seq: 1, SealedLen: math.MaxInt64 - 1}, {Base: false, Seq: 2, SealedLen: 100}}); err == nil {
		t.Fatal("overflow accepted")
	}
}
