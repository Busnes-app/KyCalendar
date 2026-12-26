package skeleton

import (
	"slices"
	"strconv"
)

// What the organizer's copy remembers about each guest, held in its base header after the
// scheduling state. An event without guests has none, and keeps the older three-field header; a
// client that knows only that one refuses the base instead of dropping what it can't read.

// GuestVersion is one version of the event sent to a guest.
type GuestVersion struct {
	Sequence uint64
	// Since is the version from which time and place are what this one says: an answer to it, or to
	// anything after it, is an answer to this version too.
	Since     uint64
	MessageID string
	Arrived   bool // known to have arrived
	TimesOnly bool // sent without title and text: the guest had no key
	Cancel    bool // a CANCEL: the guest isn't invited any more
}

// Who gave a GuestAnswer, when it isn't the guest with a signature their organizer could check.
const (
	AnswerUnconfirmed = "unconfirmed" // no valid signature
	AnswerMail        = "mail"        // by ordinary mail
	AnswerOrganizer   = "organizer"   // set by the organizer
)

// GuestAnswer is one answer and the version it is about.
type GuestAnswer struct {
	PartStat string
	Sequence uint64
	Named    bool   // false: the answer named no version, and Sequence is 0
	By       string // "" for the guest's own signed answer
	// Key is the version of the key with which Krotri Mail signed the arrival of an AnswerMail that was filed on
	// its word. 0: none.
	Key uint64
}

// How a guest was told last. Whoever wasn't told by ordinary mail gets one only when the organizer says so.
const (
	ToldInside  = "inside"  // in their own calendar, as a member of the same organization
	ToldKrotri  = "krotri"  // in their own calendar, in another organization
	ToldOutside = "outside" // by ordinary mail
)

// GuestState is one guest on the organizer's copy.
type GuestState struct {
	Address  string // normalized as for account lookup
	Removed  bool   // no longer invited
	Versions []GuestVersion
	Answer   *GuestAnswer // what counts for the version the guest has
	Earlier  *GuestAnswer // the last one that doesn't
	Told     string       // ToldInside, ToldKrotri or ToldOutside; "" for never
	// Invited is the version that invited them: while the newest one's Since is the same, they were never told
	// another time or place (Unmoved), and no answer from before it counts (AnsweredOn). For a colleague 0 also
	// stands for not known: older clients didn't keep it.
	Invited uint64
}

// maxGuestVersions bounds the versions kept per guest; the oldest go first.
const maxGuestVersions = 8

// Newest is the last version sent to the guest, nil when they were told nothing.
func (g *GuestState) Newest() *GuestVersion {
	if len(g.Versions) == 0 {
		return nil
	}
	return &g.Versions[len(g.Versions)-1]
}

// Unmoved reports whether time and place are what they were when the guest was invited.
func (g *GuestState) Unmoved() bool {
	n := g.Newest()
	return n != nil && !n.Cancel && g.Told != ToldInside && n.Since == g.Invited
}

// Sent records v, sent now. The same version sent again replaces the one before.
func (g *GuestState) Sent(v GuestVersion) {
	if n := g.Newest(); n == nil || n.Cancel {
		g.Invited = v.Sequence
	}
	if n := g.Newest(); n != nil && n.Sequence == v.Sequence {
		v.Arrived = n.Arrived && n.TimesOnly == v.TimesOnly
		*n = v
		return
	}
	g.Versions = append(g.Versions, v)
	if n := len(g.Versions) - maxGuestVersions; n > 0 {
		g.Versions = slices.Delete(g.Versions, 0, n)
	}
}

// arrived records that version i reached the guest: older ones no longer matter, and an answer to
// a time it changed becomes an earlier one.
func (g *GuestState) arrived(i int) {
	g.Versions[i].Arrived = true
	if a := g.Answer; a != nil && a.Sequence < g.Versions[i].Since {
		g.Earlier, g.Answer = a, nil
	}
	g.Versions = slices.Delete(g.Versions, 0, i)
}

// Settle records what became of messages: the ones that arrived and the ones that never will.
func (g *GuestState) Settle(delivered, failed []string) {
	g.Versions = slices.DeleteFunc(g.Versions, func(v GuestVersion) bool {
		return !v.Arrived && slices.Contains(failed, v.MessageID)
	})
	for i := len(g.Versions) - 1; i >= 0; i-- {
		if slices.Contains(delivered, g.Versions[i].MessageID) {
			g.arrived(i)
			return
		}
	}
}

// Answered files a, an answer that came in, and reports whether it counts for the newest version:
// the rest is about an earlier time, or can't be trusted, and is only kept to be shown.
func (g *GuestState) Answered(a GuestAnswer) bool {
	if has := g.heard(a); has == nil || a.Sequence < has.Since {
		g.Earlier = &a
		return false
	}
	g.Answer = &a
	return a.Sequence >= g.Newest().Since
}

// heard takes what a proves about the versions, and returns the one g has: nil when a is no answer to anything g
// was sent since they were invited, or can't be trusted.
func (g *GuestState) heard(a GuestAnswer) *GuestVersion {
	if a.Named && (a.By == "" || a.By == AnswerMail) { // it proves which version arrived
		if i := slices.IndexFunc(g.Versions, func(v GuestVersion) bool { return v.Sequence == a.Sequence }); i >= 0 {
			g.arrived(i)
		}
	}
	n := g.Newest()
	// Before a cancellation it was an answer to an invitation that is over, also when a new one followed.
	over := slices.ContainsFunc(g.Versions, func(v GuestVersion) bool { return v.Cancel && v.Sequence > a.Sequence })
	if n == nil || !a.Named || a.By == AnswerUnconfirmed || g.Removed || over || a.Sequence > n.Sequence {
		return nil
	}
	has := n
	for i := range g.Versions {
		if g.Versions[i].Arrived {
			has = &g.Versions[i] // at most one: arrived drops the older ones
		}
	}
	return has
}

// A single date of a series has an entry of its own only for what differs from the series: Moved, the version
// since which its time and place are what they are, and the guests' answers to that date alone. What each guest
// was sent, and when, stays with the series: every message carries all of it.

// Since is the first version of which an answer to date rid, "" for the series, counts from the guest at address.
// A date that was changed on its own says itself since when it is what it is (Moved), and a change of the series
// makes no difference to it; any other date goes with the series. An answer from before the guest was invited, or
// invited again, never counts: where that version isn't known (Invited is 0), one from before the last change of
// the series doesn't either.
func (s *State) Since(rid, address string) uint64 {
	series := s.Instance("")
	g := series.Guest(address)
	since, invited := series.Moved, g.Invited
	if n := g.Newest(); n != nil {
		since = max(since, n.Since)
	}
	if rid == "" {
		return since
	}
	moved := s.Instance(rid).Moved
	if moved > 0 && invited > 0 {
		since = invited
	}
	return max(since, moved)
}

// AnsweredOn is Answered for an answer to date rid alone, by a guest of the series. It counts if it is about a
// version since which that date is what it is (Since), also for who hasn't got a later one yet.
func (s *State) AnsweredOn(rid, address string, a GuestAnswer) bool {
	g := s.Instance("").Guest(address)
	heard := g.heard(a) != nil
	told, since := g.Told, s.Since(rid, address) // g may be a stale pointer from here on
	d := s.Instance(rid).Guest(address)
	d.Told = told
	if !heard || a.Sequence < since {
		d.Earlier = &a
		return false
	}
	d.Answer = &a
	return true
}

// DateMoved records that date rid is at another time or place from version seq on: whoever answered for it is
// asked again.
func (s *State) DateMoved(rid string, seq uint64) {
	in := s.Instance(rid)
	in.Moved = seq
	for i := range in.Guests {
		if g := &in.Guests[i]; g.Answer != nil {
			g.Earlier, g.Answer = g.Answer, nil
		}
	}
}

// DateGone forgets date rid, which the series doesn't have any more.
func (s *State) DateGone(rid string) {
	*s = slices.DeleteFunc(*s, func(in InstanceState) bool { return rid != "" && in.RecurrenceID == rid })
}

// Uninvited forgets the answers address gave to single dates: a new invitation asks for all of them.
func (s State) Uninvited(address string) {
	for i := range s {
		if s[i].RecurrenceID != "" {
			s[i].Guests = slices.DeleteFunc(s[i].Guests, func(g GuestState) bool { return g.Address == NormalizeAddress(address) })
		}
	}
}

// Dates are the single dates s has an entry for.
func (s State) Dates() []string {
	var out []string
	for _, in := range s {
		if in.RecurrenceID != "" {
			out = append(out, in.RecurrenceID)
		}
	}
	return out
}

// AnswerOn is what counts of the guest at address for date rid: their answer to that date, else to the series
// unless the date was moved after it, nil for none. earlier is their last one to that date that doesn't count,
// and apart reports whether all this is something else than for the series.
func (s State) AnswerOn(rid, address string) (counts, earlier *GuestAnswer, apart bool) {
	address = NormalizeAddress(address)
	var series, date *GuestState
	var moved uint64
	for i := range s {
		for j := range s[i].Guests {
			if g := &s[i].Guests[j]; g.Address == address && s[i].RecurrenceID == "" {
				series = g
			} else if g.Address == address && s[i].RecurrenceID == rid {
				date = g
			}
		}
		if s[i].RecurrenceID == rid {
			moved = s[i].Moved
		}
	}
	if date != nil {
		if earlier = date.Earlier; date.Answer != nil {
			return date.Answer, earlier, true
		}
	}
	if series != nil && series.Answer != nil && series.Answer.Sequence >= moved {
		return series.Answer, earlier, earlier != nil
	}
	return nil, earlier, earlier != nil || series != nil && series.Answer != nil
}

// Guest is the guest at address on in, added if new.
func (in *InstanceState) Guest(address string) *GuestState {
	address = NormalizeAddress(address)
	i := slices.IndexFunc(in.Guests, func(g GuestState) bool { return g.Address == address })
	if i < 0 {
		in.Guests = append(in.Guests, GuestState{Address: address})
		i = len(in.Guests) - 1
	}
	return &in.Guests[i]
}

func (g GuestState) clone() GuestState {
	g.Versions = slices.Clone(g.Versions)
	return g // an answer is replaced, never written to
}

func encUint(n uint64) []byte { return strconv.AppendUint(nil, n, 10) }

func decUint(b []byte) (uint64, error) {
	n, err := strconv.ParseUint(string(b), 10, 64)
	if err != nil || strconv.FormatUint(n, 10) != string(b) {
		return 0, ErrState
	}
	return n, nil
}

func encFlag(on bool) []byte {
	if on {
		return []byte("1")
	}
	return nil
}

func decFlag(b []byte) (bool, error) {
	if len(b) != 0 && string(b) != "1" {
		return false, ErrState
	}
	return len(b) != 0, nil
}

func encAnswer(a *GuestAnswer) []byte {
	if a == nil {
		return nil
	}
	var seq []byte
	if a.Named {
		seq = encUint(a.Sequence)
	}
	f := [][]byte{[]byte(a.PartStat), seq, []byte(a.By)}
	if a.Key != 0 {
		f = append(f, encUint(a.Key))
	}
	return bindB(f...)
}

func decAnswer(b []byte) (*GuestAnswer, error) {
	if len(b) == 0 {
		return nil, nil
	}
	f, err := unbindN(b, -1)
	if err != nil || len(f) != 3 && len(f) != 4 {
		return nil, ErrState
	}
	a := &GuestAnswer{PartStat: string(f[0]), By: string(f[2])}
	if len(f) == 4 {
		if a.Key, err = decUint(f[3]); err != nil || a.Key == 0 || a.By != AnswerMail {
			return nil, ErrState
		}
	}
	switch a.PartStat {
	case "ACCEPTED", "TENTATIVE", "DECLINED":
	default:
		return nil, ErrState
	}
	switch a.By {
	case "", AnswerUnconfirmed, AnswerMail, AnswerOrganizer:
	default:
		return nil, ErrState
	}
	if len(f[1]) > 0 {
		if a.Sequence, err = decUint(f[1]); err != nil {
			return nil, err
		}
		a.Named = true
	}
	return a, nil
}

// EncodeGuests is s's guests: the sorted list of bind(RECURRENCE-ID, moved, guests) over the
// instances that have any and the single dates that were moved, guests the sorted list of bind(address, removed, versions, answer,
// earlier), with told and invited as two more for who isn't a colleague and for a colleague whose Invited isn't 0,
// versions bind(bind(sequence, since, message ID, arrived, times only, cancel)…) in order, and an answer
// bind(PARTSTAT, sequence, by), with the key as one more where there is one. It is nil when there are none.
func EncodeGuests(s State) ([]byte, error) {
	var el [][]byte
	for _, in := range s {
		if len(in.Guests) == 0 && (in.RecurrenceID == "" || in.Moved == 0) {
			continue
		}
		var gs [][]byte
		for _, g := range in.Guests {
			var vs [][]byte
			for _, v := range g.Versions {
				vs = append(vs, bindB(encUint(v.Sequence), encUint(v.Since), []byte(v.MessageID), encFlag(v.Arrived), encFlag(v.TimesOnly), encFlag(v.Cancel)))
			}
			f := [][]byte{[]byte(g.Address), encFlag(g.Removed), bindB(vs...), encAnswer(g.Answer), encAnswer(g.Earlier)}
			if g.Told != "" && (g.Told != ToldInside || g.Invited != 0) {
				f = append(f, []byte(g.Told), encUint(g.Invited))
			}
			gs = append(gs, bindB(f...))
		}
		gl, err := sortedList(gs)
		if err != nil {
			return nil, ErrState
		}
		el = append(el, bindB([]byte(in.RecurrenceID), encUint(in.Moved), gl))
	}
	if len(el) == 0 {
		return nil, nil
	}
	b, err := sortedList(el)
	if err != nil {
		return nil, ErrState
	}
	return b, nil
}

// DecodeGuests reads EncodeGuests' bytes strictly into s, the state they were stored with.
func DecodeGuests(b []byte, s *State) error {
	if len(b) == 0 {
		return nil
	}
	el, err := decSorted(b)
	if err != nil || len(el) == 0 {
		return ErrState
	}
	rids := map[string]bool{}
	for _, e := range el {
		f, err := unbindN(e, 3)
		if err != nil || rids[string(f[0])] {
			return ErrState
		}
		rids[string(f[0])] = true
		in := s.Instance(string(f[0]))
		if in.Moved, err = decUint(f[1]); err != nil {
			return err
		}
		gl, err := decSorted(f[2])
		if err != nil || len(gl) == 0 && (in.RecurrenceID == "" || in.Moved == 0) {
			return ErrState
		}
		seen := map[string]bool{}
		for _, ge := range gl {
			g, err := decGuest(ge)
			if err != nil || seen[g.Address] {
				return ErrState
			}
			seen[g.Address] = true
			in.Guests = append(in.Guests, g)
		}
	}
	return nil
}

func decGuest(b []byte) (GuestState, error) {
	f, err := unbindN(b, -1)
	if err != nil || len(f) != 5 && len(f) != 7 || len(f[0]) == 0 {
		return GuestState{}, ErrState
	}
	g := GuestState{Address: string(f[0])}
	if len(f) == 7 {
		if g.Invited, err = decUint(f[6]); err != nil {
			return GuestState{}, err
		}
		if g.Told = string(f[5]); g.Told != ToldKrotri && g.Told != ToldOutside && (g.Told != ToldInside || g.Invited == 0) {
			return GuestState{}, ErrState
		}
	}
	if g.Removed, err = decFlag(f[1]); err != nil {
		return g, err
	}
	vs, err := unbindN(f[2], -1)
	if err != nil || len(vs) > maxGuestVersions {
		return g, ErrState
	}
	for i, ve := range vs {
		t, err := unbindN(ve, 6)
		if err != nil || len(t[2]) == 0 {
			return g, ErrState
		}
		v := GuestVersion{MessageID: string(t[2])}
		var errs [5]error
		v.Sequence, errs[0] = decUint(t[0])
		v.Since, errs[1] = decUint(t[1])
		v.Arrived, errs[2] = decFlag(t[3])
		v.TimesOnly, errs[3] = decFlag(t[4])
		v.Cancel, errs[4] = decFlag(t[5])
		for _, err := range errs {
			if err != nil {
				return g, err
			}
		}
		if v.Since > v.Sequence || (i > 0 && v.Sequence <= g.Versions[i-1].Sequence) {
			return g, ErrState
		}
		g.Versions = append(g.Versions, v)
	}
	if g.Answer, err = decAnswer(f[3]); err != nil {
		return g, err
	}
	g.Earlier, err = decAnswer(f[4])
	if g.Told == "" && (len(g.Versions) > 0 || g.Answer != nil || g.Earlier != nil) {
		g.Told = ToldInside // five fields: a colleague, once there is any trace of a message
	}
	return g, err
}
