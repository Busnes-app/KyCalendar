package skeleton

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"
)

func guestState() State {
	return State{{RecurrenceID: "", Moved: 3, Guests: []GuestState{
		{Address: "mailto:ben@example.com", Versions: []GuestVersion{{Sequence: 2, MessageID: "m-1", Arrived: true}, {Sequence: 4, Since: 3, MessageID: "m-2", TimesOnly: true}},
			Answer: &GuestAnswer{PartStat: "ACCEPTED", Sequence: 2, Named: true}},
		{Address: "mailto:carol@example.com", Removed: true, Versions: []GuestVersion{{Sequence: 4, Since: 4, MessageID: "m-3", Cancel: true}},
			Earlier: &GuestAnswer{PartStat: "DECLINED", By: AnswerUnconfirmed}},
	}}}
}

// The bytes are pinned: every client of an account must read what another one wrote.
func TestGuestsEncoding(t *testing.T) {
	enc, err := EncodeGuests(guestState())
	if err != nil {
		t.Fatal(err)
	}
	const want = "00000001310000010b000000000000000133000000fe000000013200000083000000166d61696c746f3a62656e406578616d706c652e636f6d00000000000000440000001e00000001320000000130000000036d2d31000000013100000000000000000000001e00000001340000000133000000036d2d320000000000000001310000000000000015000000084143434550544544000000013200000000000000000000006e000000186d61696c746f3a6361726f6c406578616d706c652e636f6d0000000131000000220000001e00000001340000000134000000036d2d3300000000000000000000000131000000000000001f000000084445434c494e4544000000000000000b756e636f6e6669726d6564"
	if hex.EncodeToString(enc) != want {
		t.Fatalf("guest bytes changed:\n%x", enc)
	}
	var s State
	if err := DecodeGuests(enc, &s); err != nil {
		t.Fatal(err)
	}
	if again, _ := EncodeGuests(s); !bytes.Equal(again, enc) {
		t.Fatal("the guests don't round-trip byte for byte")
	}
	if told := s.Instance("").Guests[0].Told; told != ToldInside {
		t.Fatalf("whoever was told and has five fields is a colleague, not %q", told)
	}
	mailed := guestState()
	mailed[0].Guests[0].Told, mailed[0].Guests[0].Invited = ToldOutside, 2
	longer, err := EncodeGuests(mailed)
	if err != nil || len(longer) != len(enc)+4+len(ToldOutside)+4+1 {
		t.Fatalf("a guest by mail: %d bytes after %d, %v", len(longer), len(enc), err)
	}
	s = nil
	if err := DecodeGuests(longer, &s); err != nil || s.Instance("").Guests[0].Told != ToldOutside || s.Instance("").Guests[0].Invited != 2 {
		t.Fatalf("a guest by mail doesn't come back: %v", err)
	}
	// What later clients keep as well: a colleague's invitation, and the key that signed an answer's arrival. A
	// state without them keeps its bytes.
	kept := guestState()
	kept[0].Guests[0].Told, kept[0].Guests[0].Invited = ToldInside, 2
	kept[0].Guests[1].Earlier = &GuestAnswer{PartStat: "DECLINED", By: AnswerMail, Key: 7}
	b, err := EncodeGuests(kept)
	if err != nil {
		t.Fatal(err)
	}
	s = nil
	if err := DecodeGuests(b, &s); err != nil || s[0].Guests[0].Invited != 2 || s[0].Guests[0].Told != ToldInside ||
		*s[0].Guests[1].Earlier != *kept[0].Guests[1].Earlier {
		t.Fatalf("a colleague's invitation or an answer's key doesn't come back: %+v, %v", s, err)
	}
	if again, _ := EncodeGuests(s); !bytes.Equal(again, b) {
		t.Fatal("they don't round-trip byte for byte")
	}
	kept[0].Guests[0].Invited, kept[0].Guests[1].Earlier = 0, guestState()[0].Guests[1].Earlier
	if same, _ := EncodeGuests(kept); !bytes.Equal(same, enc) {
		t.Fatal("a colleague whose invitation isn't known has other bytes than before")
	}
	if none, err := EncodeGuests(State{{RecurrenceID: "", Moved: 1}, {RecurrenceID: "x"}}); none != nil || err != nil {
		t.Fatalf("no guests: %x, %v", none, err)
	}
	g := func(gs ...[]byte) []byte {
		l, _ := sortedList(gs)
		b, _ := sortedList([][]byte{bindB(nil, []byte("0"), l)})
		return b
	}
	v := func(seq, since, id string) []byte {
		return bindB([]byte(seq), []byte(since), []byte(id), nil, nil, nil)
	}
	guest := func(addr string, versions, answer []byte) []byte {
		return bindB([]byte(addr), nil, versions, answer, nil)
	}
	if err := DecodeGuests(g(guest("a", bindB(v("1", "0", "m")), nil)), &State{}); err != nil {
		t.Fatalf("a plain guest: %v", err)
	}
	for name, bad := range map[string][]byte{
		"an empty list":              emptyList,
		"an instance without guests": g(),
		"no address":                 g(guest("", nil, nil)),
		"a guest twice":              g(guest("a", nil, nil), guest("a", bindB(v("1", "0", "m")), nil)),
		"versions out of order":      g(guest("a", bindB(v("2", "0", "m"), v("1", "0", "n")), nil)),
		"changed after itself":       g(guest("a", bindB(v("1", "2", "m")), nil)),
		"no message ID":              g(guest("a", bindB(v("1", "0", "")), nil)),
		"a number with a zero":       g(guest("a", bindB(v("01", "0", "m")), nil)),
		"an unknown answer":          g(guest("a", nil, bindB([]byte("MAYBE"), nil, nil))),
		"told in an unknown way":     g(bindB([]byte("a"), nil, nil, nil, nil, []byte("fax"), []byte("1"))),
		"a colleague with a zero":    g(bindB([]byte("a"), nil, nil, nil, nil, []byte(ToldInside), []byte("0"))),
		"an answer's key of zero":    g(guest("a", nil, bindB([]byte("ACCEPTED"), nil, []byte(AnswerMail), []byte("0")))),
		"a key without mail":         g(guest("a", nil, bindB([]byte("ACCEPTED"), nil, []byte(AnswerUnconfirmed), []byte("1")))),
		"an answer of five":          g(guest("a", nil, bindB([]byte("ACCEPTED"), nil, []byte(AnswerMail), []byte("1"), nil))),
		"told without a version":     g(bindB([]byte("a"), nil, nil, nil, nil, []byte(ToldOutside))),
		"a version without a number": g(bindB([]byte("a"), nil, nil, nil, nil, []byte(ToldOutside), nil)),
		"an unknown source":          g(guest("a", nil, bindB([]byte("ACCEPTED"), nil, []byte("server")))),
		"nine versions": g(guest("a", bindB(v("1", "0", "m"), v("2", "0", "m"), v("3", "0", "m"), v("4", "0", "m"), v("5", "0", "m"),
			v("6", "0", "m"), v("7", "0", "m"), v("8", "0", "m"), v("9", "0", "m")), nil)),
	} {
		if err := DecodeGuests(bad, &State{}); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
}

// decodeBaseBefore is DecodeBase's header check from before there were guests.
func decodeBaseBefore(p []byte) error {
	n := uint32(p[4])<<24 | uint32(p[5])<<16 | uint32(p[6])<<8 | uint32(p[7])
	_, err := unbindN(p[8:8+n], 3)
	return err
}

// An event without guests keeps the bytes it always had. One with guests is refused whole by a client
// from before, which would otherwise show and save it without them.
func TestGuestsInABase(t *testing.T) {
	sk, b, err := SplitV2(v2Meeting, Holder)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := EncodeBase(b, 0)
	if err != nil || decodeBaseBefore(plain) != nil {
		t.Fatalf("a base without guests: %v", err)
	}
	b.Guests, _ = EncodeGuests(guestState())
	enc, err := EncodeBase(b, 0)
	if err != nil {
		t.Fatal(err)
	}
	if decodeBaseBefore(enc) == nil {
		t.Fatal("an older client opens a base with guests")
	}
	_, folded, _, err := FoldV2(sk, []LayerV2{base(1, enc)}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecodeBase(folded); err != nil || !bytes.Equal(got.Guests, b.Guests) {
		t.Fatalf("a fold lost the guests: %v", err)
	}
	// Under another source than a holder's it sets nothing and is flagged.
	m, err := MergeV2(sk, []LayerV2{{Layer: Layer{Base: true, Seq: 1, Plaintext: enc}, Source: "mail"}}, nil)
	if err != nil || m.Guests != nil || len(m.Flags) != 1 || m.Flags[0].Kind != "untrusted-state" {
		t.Fatalf("an untrusted base's guests: %x, %v, %v", m.Guests, m.Flags, err)
	}
	b.Guests = emptyList
	if enc, err = EncodeBase(b, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBase(enc); !errors.Is(err, ErrContainer) {
		t.Fatalf("an empty guest list in a base: %v", err)
	}
}

// Every row of the design's table of late answers.
func TestLateAnswers(t *testing.T) {
	// 1: invited. 2: title. 3: moved. 4: title.
	v := func(seq, since uint64, arrived bool) GuestVersion {
		return GuestVersion{Sequence: seq, Since: since, MessageID: "m" + string(rune('0'+seq)), Arrived: arrived}
	}
	signed := func(seq uint64) GuestAnswer { return GuestAnswer{PartStat: "ACCEPTED", Sequence: seq, Named: true} }
	for _, c := range []struct {
		name          string
		versions      []GuestVersion
		in            GuestAnswer
		counts, keeps bool // for the event as it is; for the version the guest has
	}{
		{"the version they have", []GuestVersion{v(2, 1, true)}, signed(2), true, true},
		{"the one on its way", []GuestVersion{v(2, 1, true), v(3, 3, false)}, signed(3), true, true},
		{"older, only the title since", []GuestVersion{v(2, 1, true)}, signed(1), true, true},
		{"older than a title on its way", []GuestVersion{v(1, 1, true), v(2, 1, false)}, signed(1), true, true},
		{"older, moved since", []GuestVersion{v(4, 3, true)}, signed(2), false, false},
		{"what they have, moved but not heard yet", []GuestVersion{v(2, 1, true), v(3, 3, false)}, signed(2), false, true},
		{"nothing known to have arrived", []GuestVersion{v(2, 1, false), v(3, 3, false)}, signed(2), false, true},
		{"a version never sent", []GuestVersion{v(2, 1, true)}, signed(5), false, false},
		{"told nothing", nil, signed(1), false, false},
		{"no version named", []GuestVersion{v(2, 1, true)}, GuestAnswer{PartStat: "ACCEPTED"}, false, false},
		{"not confirmed", []GuestVersion{v(2, 1, true)}, GuestAnswer{PartStat: "ACCEPTED", Sequence: 2, Named: true, By: AnswerUnconfirmed}, false, false},
	} {
		g := GuestState{Address: "mailto:ben@example.com", Versions: c.versions}
		counts := g.Answered(c.in)
		if counts != c.counts || (g.Answer != nil) != c.keeps || (g.Earlier != nil) == c.keeps {
			t.Errorf("%s: counts %v, answer %v, earlier %v", c.name, counts, g.Answer, g.Earlier)
		}
	}
	// The move arrives after all: the answer to the old time stops counting.
	g := GuestState{Versions: []GuestVersion{v(2, 1, true), v(3, 3, false)}}
	g.Answered(signed(2))
	g.Settle([]string{"m3"}, nil)
	if g.Answer != nil || g.Earlier == nil || len(g.Versions) != 1 || !g.Versions[0].Arrived {
		t.Fatalf("after the move arrived: %+v", g)
	}
	// The move never arrives: they have the old time, and their answer to it holds.
	g = GuestState{Versions: []GuestVersion{v(2, 1, true), v(3, 3, false)}}
	g.Answered(signed(2))
	g.Settle(nil, []string{"m2", "m3"})
	if g.Answer == nil || len(g.Versions) != 1 || g.Newest().Sequence != 2 {
		t.Fatalf("after the move failed: %+v", g)
	}
	// An unconfirmed answer proves nothing about what arrived.
	g = GuestState{Versions: []GuestVersion{v(2, 1, false)}}
	g.Answered(GuestAnswer{PartStat: "ACCEPTED", Sequence: 2, Named: true, By: AnswerUnconfirmed})
	if g.Versions[0].Arrived {
		t.Fatal("an unconfirmed answer settled a delivery")
	}
	for i := uint64(1); i <= 12; i++ {
		g.Sent(v(i+10, 1, false))
	}
	if len(g.Versions) != maxGuestVersions || g.Newest().Sequence != 22 {
		t.Fatalf("versions kept: %+v", g.Versions)
	}
}

// 1: invited. 2: date d moved. 3: the series moved, d with it.
func TestAnswersToSingleDates(t *testing.T) {
	const ben, d, other = "mailto:ben@example.com", "20261218T090000", "20261225T090000"
	yes := func(seq uint64) GuestAnswer { return GuestAnswer{PartStat: "ACCEPTED", Sequence: seq, Named: true} }
	no := func(seq uint64) GuestAnswer { return GuestAnswer{PartStat: "DECLINED", Sequence: seq, Named: true} }
	state := func(seqs ...uint64) *State {
		s := &State{{Moved: 1, Guests: []GuestState{{Address: ben, Told: ToldInside}}}}
		for _, seq := range seqs {
			s.Instance("").Guest(ben).Sent(GuestVersion{Sequence: seq, Since: 1, MessageID: "m" + string(rune('0'+seq))})
		}
		return s
	}
	check := func(s *State, rid, want, was string, apart bool) {
		t.Helper()
		enc, err := EncodeGuests(*s)
		var back State
		if err != nil || DecodeGuests(enc, &back) != nil {
			t.Fatalf("doesn't come back: %v", err)
		}
		for _, s := range []State{*s, back} {
			a, e, own := s.AnswerOn(rid, "mailto:Ben@example.com")
			got, had := "", ""
			if a != nil {
				got = a.PartStat
			}
			if e != nil {
				had = e.PartStat
			}
			if got != want || had != was || own != apart {
				t.Fatalf("%s: %q, before %q, apart %v", rid, got, had, own)
			}
		}
	}

	s := state(1)
	check(s, d, "", "", false)
	if !s.AnsweredOn(d, "mailto:Ben@example.com", no(1)) || !s.Instance("").Guests[0].Versions[0].Arrived {
		t.Fatal("an answer to one date counts, and proves what arrived")
	}
	if s.Instance("").Guests[0].Answer != nil {
		t.Fatal("it became one to the series")
	}
	if !s.Instance("").Guest(ben).Answered(yes(1)) {
		t.Fatal("the answer to the series doesn't count")
	}
	check(s, d, "DECLINED", "", true) // not overwritten
	check(s, other, "ACCEPTED", "", false)

	s.Instance("").Guest(ben).Sent(GuestVersion{Sequence: 2, Since: 1, MessageID: "m2"})
	s.DateMoved(d, 2)
	check(s, d, "", "DECLINED", true)
	check(s, other, "ACCEPTED", "", false)
	if s.AnsweredOn(d, ben, yes(1)) {
		t.Fatal("yes to the old time of a date that was moved")
	}
	check(s, d, "", "ACCEPTED", true)
	if !s.AnsweredOn(other, ben, no(1)) || !s.AnsweredOn(d, ben, no(2)) {
		t.Fatal("answers to what each date is now")
	}
	check(s, d, "DECLINED", "ACCEPTED", true)
	check(s, other, "DECLINED", "", true)
	for name, a := range map[string]GuestAnswer{"a version never sent": yes(7), "no version": {PartStat: "ACCEPTED"},
		"not confirmed": {PartStat: "ACCEPTED", Sequence: 2, Named: true, By: AnswerUnconfirmed}} {
		if s.AnsweredOn(d, ben, a) {
			t.Fatal(name, "counts")
		}
	}
	check(s, d, "DECLINED", "ACCEPTED", true)

	s.DateGone(d)
	s.DateGone("")
	if ds := s.Dates(); len(ds) != 1 || ds[0] != other || len(*s) != 2 {
		t.Fatalf("after %s went: %v", d, *s)
	}
	s.Uninvited(ben)
	check(s, other, "ACCEPTED", "", false)

	// The whole series moved, or the guest was asked anew, after an answer under way: no date has to say so itself.
	s = state(1, 2)
	s.Instance("").Moved = 2
	if s.AnsweredOn(d, ben, yes(1)) || !s.AnsweredOn(other, ben, yes(2)) {
		t.Fatal("yes to a date before the series moved")
	}
	s = state(1)
	s.Instance("").Guest(ben).Sent(GuestVersion{Sequence: 2, Since: 2, MessageID: "m2"})
	if s.AnsweredOn(d, ben, yes(1)) || !s.AnsweredOn(other, ben, yes(2)) {
		t.Fatal("yes to a date before a new invitation")
	}

	// Moved before anybody answered: kept, so an answer to the series from before isn't one to it.
	s = state(1, 2)
	s.DateMoved(d, 2)
	s.Instance("").Guest(ben).Answered(yes(1))
	check(s, d, "", "", true)
	check(s, other, "ACCEPTED", "", false)
	s.Instance("").Guest(ben).Answered(yes(2))
	check(s, d, "ACCEPTED", "", false)

	// Called off for him, and invited again: an answer from before is over.
	s = state(1)
	s.Instance("").Guest(ben).Sent(GuestVersion{Sequence: 2, Since: 2, MessageID: "m2", Cancel: true})
	s.Instance("").Guest(ben).Sent(GuestVersion{Sequence: 3, Since: 3, MessageID: "m3"})
	if s.AnsweredOn(d, ben, yes(1)) {
		t.Fatal("an answer to an invitation that is over")
	}

	// Date d was changed on its own at 2, then the series at 3: d is what it was, so an answer to 2 counts for it, also
	// when 3 arrived already. Any other date went with the series.
	for _, arrived := range []bool{false, true} {
		s = state(1, 2)
		s.DateMoved(d, 2)
		s.Instance("").Guest(ben).Sent(GuestVersion{Sequence: 3, Since: 3, MessageID: "m3"})
		s.Instance("").Moved = 3
		if arrived && !s.Instance("").Guest(ben).Answered(yes(3)) {
			t.Fatal("the answer to the series doesn't count")
		}
		if s.AnsweredOn(d, ben, no(1)) || !s.AnsweredOn(d, ben, no(2)) || s.AnsweredOn(other, ben, no(2)) || !s.AnsweredOn(other, ben, no(3)) {
			t.Fatalf("what each date is now, 3 arrived %v: %+v", arrived, *s)
		}
		check(s, d, "DECLINED", "DECLINED", true)
	}

	// Removed and invited again at 3: nothing from before counts, though d is what it was at 2.
	s = state(1, 2)
	s.DateMoved(d, 2)
	*s.Instance("").Guest(ben) = GuestState{Address: ben, Told: ToldInside}
	s.Instance("").Guest(ben).Sent(GuestVersion{Sequence: 3, Since: 3, MessageID: "m3"})
	if s.AnsweredOn(d, ben, yes(2)) || s.AnsweredOn(other, ben, yes(2)) || !s.AnsweredOn(d, ben, yes(3)) || !s.AnsweredOn(other, ben, yes(3)) {
		t.Fatalf("a guest invited again: %+v", *s)
	}

	// A state that doesn't say which version invited them: what came before the last change of the series doesn't
	// count for any date.
	s = state(1, 2)
	s.DateMoved(d, 2)
	s.Instance("").Guest(ben).Invited = 0
	s.Instance("").Guest(ben).Sent(GuestVersion{Sequence: 3, Since: 3, MessageID: "m3"})
	if s.AnsweredOn(d, ben, yes(2)) || !s.AnsweredOn(d, ben, yes(3)) {
		t.Fatalf("an invitation that isn't known: %+v", *s)
	}
	check(s, d, "ACCEPTED", "ACCEPTED", true)
}
