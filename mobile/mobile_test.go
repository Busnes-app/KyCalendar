package mobile

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

func sealTo(t *testing.T, public, info, aad, msg []byte) []byte {
	t.Helper()
	pub, err := xwing.ParsePublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := xwing.Seal(pub, info, aad, msg)
	if err != nil {
		t.Fatal(err)
	}
	return ct
}

func TestGeneratedSeedIsTakenOnce(t *testing.T) {
	g, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	inner := g.seed
	seed, err := g.TakeSeed()
	if err != nil || len(seed) != 32 {
		t.Fatalf("seed %d %v", len(seed), err)
	}
	if !bytes.Equal(inner, make([]byte, len(inner))) {
		t.Fatal("Go kept the seed after it was taken")
	}
	if _, err := g.TakeSeed(); err == nil {
		t.Fatal("seed taken twice")
	}
	h, err := NewKeyHandle(seed)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	pk, err := h.PublicKey()
	if err != nil || !bytes.Equal(pk, g.PublicKey()) {
		t.Fatal("handle public key differs from the generated one")
	}
}

func TestKeyHandleOpensAndCloses(t *testing.T) {
	g, _ := GenerateKey()
	seed, _ := g.TakeSeed()
	h, err := NewKeyHandle(seed)
	if err != nil {
		t.Fatal(err)
	}
	clear(seed) // Kotlin zeroes its copy; the handle must own its own.
	info, aad, secret := []byte("handoff info"), []byte("bound"), []byte("fixture")
	ct := sealTo(t, g.PublicKey(), info, aad, secret)
	got, err := h.OpenHandoff(info, aad, ct)
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("open %q %v", got, err)
	}
	inner := h.seed
	h.Close()
	if !bytes.Equal(inner, make([]byte, len(inner))) {
		t.Fatal("Close left the seed in Go's buffer")
	}
	if _, err := h.OpenHandoff(info, aad, ct); err == nil {
		t.Fatal("a closed handle still opens")
	}
	if _, err := h.PublicKey(); err == nil {
		t.Fatal("a closed handle still has a key")
	}
}

// Kotlin sees one generic error, whatever failed, so nothing about keys or inputs reaches logs.
func TestErrorsAreGenericAndInputsBounded(t *testing.T) {
	g, _ := GenerateKey()
	seed, _ := g.TakeSeed()
	h, _ := NewKeyHandle(seed)
	defer h.Close()
	ct := sealTo(t, g.PublicKey(), []byte("info"), []byte("aad"), []byte("x"))
	cases := map[string]error{}
	_, cases["wrong aad"] = h.OpenHandoff([]byte("info"), []byte("other"), ct)
	// Would open without the bound: the oversized aad is the one it was sealed with.
	big := make([]byte, clientcore.MaxInput+1)
	_, cases["oversized"] = h.OpenHandoff([]byte("info"), big, sealTo(t, g.PublicKey(), []byte("info"), big, []byte("x")))
	_, cases["bad seed"] = NewKeyHandle([]byte{1, 2, 3})
	_, cases["bad object"] = SplitObject([]byte("not a calendar"))
	_, cases["bad identity"] = IdentitySafetyNumber("org", "acct", 1, []byte("short"))
	idSeed := bytes.Repeat([]byte{9}, 64)
	id, _ := hybridsig.FromSeeds(idSeed[:32], idSeed[32:])
	if _, err := IdentitySafetyNumber("org", "acct", 1, id.Public().Bytes()); err != nil {
		t.Fatalf("valid identity refused: %v", err)
	}
	_, cases["bad skeleton"] = ExpandSkeleton([]byte("nope"), 0, 3_600_000, "UTC", "")
	_, cases["unknown zone"] = ExpandSkeleton([]byte(timedEvent), 0, 3_600_000, "Mars/Olympus", "")
	_, cases["oversized zone"] = ExpandSkeleton([]byte(timedEvent), 0, 3_600_000, strings.Repeat("A", maxName+1), "")
	_, cases["oversized skeleton"] = ExpandSkeleton(big, 0, 3_600_000, "UTC", "")
	_, cases["bad address"] = ExpandSkeleton([]byte(timedEvent), 0, 3_600_000, "UTC", "nobody")
	_, cases["reversed range"] = ExpandSkeleton([]byte(timedEvent), 3_600_000, 0, "UTC", "")
	_, cases["version 0"] = IdentitySafetyNumber("org", "acct", 0, id.Public().Bytes())
	_, cases["negative version"] = IdentitySafetyNumber("org", "acct", -1, id.Public().Bytes())
	for name, err := range cases {
		if err != errFailed {
			t.Errorf("%s: got %v, want the generic error", name, err)
		}
	}
}

func TestClosingAnUntakenKeyClearsTheSeed(t *testing.T) {
	g, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	inner := g.seed
	g.Close()
	if !bytes.Equal(inner, make([]byte, len(inner))) {
		t.Fatal("Close left an untaken seed in Go's buffer")
	}
	if _, err := g.TakeSeed(); err != errFailed {
		t.Fatalf("took a seed after Close: %v", err)
	}
}

// Close must wait for an operation that holds the handle, and that operation must finish with
// the seed it started with.
func TestCloseWaitsForARunningOperation(t *testing.T) {
	g, _ := GenerateKey()
	seed, _ := g.TakeSeed()
	h, err := NewKeyHandle(seed)
	if err != nil {
		t.Fatal(err)
	}
	ct := sealTo(t, g.PublicKey(), []byte("info"), []byte("aad"), []byte("x"))
	entered, release := make(chan struct{}), make(chan struct{})
	defer func(f func()) { lockedHook = f }(lockedHook)
	lockedHook = func() { close(entered); <-release }
	opened := make(chan []byte, 1)
	go func() {
		got, _ := h.OpenHandoff([]byte("info"), []byte("aad"), ct)
		opened <- got
	}()
	<-entered
	lockedHook = func() {}
	closed := make(chan struct{})
	go func() { h.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned while an operation held the handle")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if got := <-opened; string(got) != "x" {
		t.Fatalf("the running operation lost its seed: %q", got)
	}
	<-closed
	if _, err := h.OpenHandoff([]byte("info"), []byte("aad"), ct); err != errFailed {
		t.Fatal("opened after Close")
	}
}

func TestSplitObjectAndClose(t *testing.T) {
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:obj-1\r\nDTSTAMP:20261215T090000Z\r\nDTSTART:20261216T100000Z\r\nSUMMARY:MARKER\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	s, err := SplitObject([]byte(ics))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(s.Skeleton(), []byte("MARKER")) || !bytes.Contains(s.Base(), []byte("MARKER")) {
		t.Fatal("content in the skeleton, or missing from the base")
	}
	inner := s.base
	s.Close()
	if !bytes.Equal(inner, make([]byte, len(inner))) || s.Base() != nil {
		t.Fatal("Close left the plaintext base")
	}
}

func TestSafetyNumberMatchesTheCore(t *testing.T) {
	seed := make([]byte, 64)
	rand.Read(seed)
	id, err := hybridsig.FromSeeds(seed[:32], seed[32:])
	if err != nil {
		t.Fatal(err)
	}
	pub := id.Public().Bytes()
	got, err := IdentitySafetyNumber("org-a", "member", 2, pub)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := contentkey.IdentitySafetyNumber("org-a", "member", 2, pub)
	g := n.Groups()
	if got != strings.Join(g[:], " ") || !regexp.MustCompile(`^(\d{5} ){5}\d{5}$`).MatchString(got) {
		t.Fatalf("safety number %q", got)
	}
}

// Kotlin may close a handle on one thread while another still uses it. Run under -race: Close
// must wait for the operation, and nothing may read the seed while it is cleared.
func TestHandlesSurviveConcurrentClose(t *testing.T) {
	g, _ := GenerateKey()
	seed, _ := g.TakeSeed()
	h, err := NewKeyHandle(seed)
	if err != nil {
		t.Fatal(err)
	}
	ct := sealTo(t, g.PublicKey(), []byte("info"), []byte("aad"), []byte("x"))
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if got, err := h.OpenHandoff([]byte("info"), []byte("aad"), ct); err == nil && string(got) != "x" {
					t.Error("opened to the wrong plaintext")
				}
				_, _ = h.PublicKey()
			}
		}()
	}
	h.Close()
	wg.Wait()
	if _, err := h.OpenHandoff([]byte("info"), []byte("aad"), ct); err == nil {
		t.Fatal("opened after Close")
	}
	s, _ := SplitObject([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:a\r\nDTSTAMP:20261215T090000Z\r\nDTSTART:20261216T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
	k, _ := GenerateKey()
	wg.Add(2)
	go func() { defer wg.Done(); s.Close(); k.Close() }()
	go func() { defer wg.Done(); _ = s.Base(); _, _ = k.TakeSeed() }()
	wg.Wait()
}

// eventuallyCleared runs the garbage collector until buf is all zero or a second passes.
func eventuallyCleared(buf []byte) bool {
	for range 100 {
		runtime.GC()
		if bytes.Equal(buf, make([]byte, len(buf))) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// A handle Kotlin never closes still has its secret cleared once it is collected.
func TestForgottenHandlesAreClearedOnCollect(t *testing.T) {
	var keySeed, handleSeed, base []byte
	func() {
		g, _ := GenerateKey()
		keySeed = g.seed
		seed := bytes.Clone(g.seed)
		h, err := NewKeyHandle(seed)
		if err != nil {
			t.Fatal(err)
		}
		handleSeed = h.seed
		sp, err := SplitObject([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:a\r\nDTSTAMP:20261215T090000Z\r\nDTSTART:20261216T100000Z\r\nSUMMARY:MARKER\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		base = sp.base
	}()
	for name, buf := range map[string][]byte{"GeneratedKey": keySeed, "KeyHandle": handleSeed, "Split": base} {
		if !eventuallyCleared(buf) {
			t.Errorf("%s left its secret after collection", name)
		}
	}
}

func TestSafetyNumberCapsNames(t *testing.T) {
	seed := bytes.Repeat([]byte{9}, 64)
	id, _ := hybridsig.FromSeeds(seed[:32], seed[32:])
	ok := strings.Repeat("o", maxName)
	if _, err := IdentitySafetyNumber(ok, ok, 1, id.Public().Bytes()); err != nil {
		t.Fatalf("names at the cap refused: %v", err)
	}
	long := ok + "x"
	for _, names := range [][2]string{{long, "acct"}, {"org", long}} {
		if _, err := IdentitySafetyNumber(names[0], names[1], 1, id.Public().Bytes()); err != errFailed {
			t.Errorf("a %d-byte name passed", len(long))
		}
	}
}

// A panic inside an operation reaches Kotlin as the generic error, never a crashed process.
func TestPanicBecomesTheGenericError(t *testing.T) {
	out, err := run(nil, func() ([]byte, error) { panic("boom") })
	if err != errFailed || out != nil {
		t.Fatalf("panic returned %v, %v", out, err)
	}
}

const timedEvent = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:obj-1\r\nDTSTAMP:20261215T090000Z\r\nDTSTART:20261216T100000Z\r\nDTEND:20261216T103000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestExpandSkeletonReturnsOccurrences(t *testing.T) {
	from := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	raw, err := ExpandSkeleton([]byte(timedEvent), from.UnixMilli(), from.AddDate(0, 0, 1).UnixMilli(), "Europe/London", "")
	if err != nil {
		t.Fatal(err)
	}
	var got []clientcore.Occurrence
	if err := json.Unmarshal(raw, &got); err != nil || len(got) != 1 || got[0].StartMillis != time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("occurrences: %s %v", raw, err)
	}
	invited := strings.Replace(timedEvent, "END:VEVENT", "ORGANIZER:mailto:bob@example.test\r\nATTENDEE;PARTSTAT=DECLINED:mailto:alice@example.test\r\nEND:VEVENT", 1)
	raw, err = ExpandSkeleton([]byte(invited), from.UnixMilli(), from.AddDate(0, 0, 1).UnixMilli(), "Europe/London", "mailto:alice@example.test")
	if err != nil || !strings.Contains(string(raw), `"declined":true`) {
		t.Fatalf("a declined meeting: %s %v", raw, err)
	}
}

func TestEventEditsComeBackSplitForSealing(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC).UnixMilli()
	fields := `{"title":"MARKER standup","start":"2026-12-21T09:00:00Z","end":"2026-12-21T09:15:00Z","zone":"Europe/London","repeat":{"freq":"daily"}}`
	sp, err := NewEvent([]byte(fields), now)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sp.Skeleton()), "MARKER") || len(sp.Base()) == 0 {
		t.Fatalf("new event: skeleton %q", sp.Skeleton())
	}
	sp.Close()
	if sp.Base() != nil {
		t.Fatal("Close kept the plaintext")
	}

	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:inv\r\nDTSTAMP:20261201T000000Z\r\nRECURRENCE-ID:20261221T090000Z\r\nDTSTART:20261221T090000Z\r\nDTEND:20261221T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	whole, err := DeleteOccurrence([]byte(ics), "20261221T090000Z", now)
	if err != nil || whole != nil {
		t.Fatalf("the last occurrence: %v %v, want no handle and no error", whole, err)
	}

	cases := map[string]error{}
	_, cases["bad fields"] = NewEvent([]byte(`{"title":"x"}`), now)
	_, cases["bad edit"] = EditEvent([]byte(ics), []byte(`{"scope":"some"}`), now)
	_, cases["bad object"] = EditEvent([]byte("nope"), []byte(`{"fields":`+fields+`}`), now)
	_, cases["unknown occurrence"] = DeleteOccurrence([]byte(ics), "20300101T000000Z", now)
	for name, err := range cases {
		if err != errFailed {
			t.Errorf("%s: got %v, want the generic error", name, err)
		}
	}
}

func TestTaskEditsComeBackSplitForSealing(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC).UnixMilli()
	sp, err := NewTask([]byte(`{"title":"MARKER chores","due":"2026-12-21"}`), now)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sp.Skeleton()), "MARKER") || len(sp.Base()) == 0 {
		t.Fatalf("new task: skeleton %q", sp.Skeleton())
	}
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VTODO\r\nUID:t1\r\nDTSTAMP:20261201T000000Z\r\nSUMMARY:x\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
	if done, err := EditTask([]byte(ics), []byte(`{"status":"COMPLETED"}`), "UTC", now); err != nil || done == nil {
		t.Fatalf("complete: %v", err)
	}
	cases := map[string]error{}
	_, cases["bad fields"] = NewTask([]byte(`{"title":""}`), now)
	_, cases["bad zone"] = EditTask([]byte(ics), []byte(`{}`), "Local", now)
	_, cases["bad object"] = EditTask([]byte("nope"), []byte(`{}`), "UTC", now)
	for name, err := range cases {
		if err != errFailed {
			t.Errorf("%s: got %v, want the generic error", name, err)
		}
	}
}
