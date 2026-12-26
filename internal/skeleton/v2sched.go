package skeleton

import (
	"bytes"
	"errors"
	"slices"
	"strconv"
	"time"
)

// A copy's scheduling state (E2EE spec EE8), held in its base header: RFC 5546's ordering, kept
// on the event copy. Nothing else is synced for it.

// Pair is a message's (SEQUENCE, DTSTAMP), the order RFC 5546 gives it.
type Pair struct {
	Sequence uint64
	DTStamp  time.Time // UTC, whole seconds
}

const dtstampLayout = "20060102T150405Z"

// After reports whether p is higher than q; every pair is higher than none (nil).
func (p Pair) After(q *Pair) bool {
	if q == nil {
		return true
	}
	if p.Sequence != q.Sequence {
		return p.Sequence > q.Sequence
	}
	return p.DTStamp.After(q.DTStamp)
}

// NextDTStamp is a sender's DTSTAMP: the later of now and one second past the pair its copy last
// sent, so a device with a slow clock still moves the event (EE8).
func NextDTStamp(now time.Time, lastSent *Pair) time.Time {
	now = now.UTC().Truncate(time.Second)
	if lastSent != nil && !now.After(lastSent.DTStamp) {
		return lastSent.DTStamp.Add(time.Second)
	}
	return now
}

// Message is the last message a copy applied: bind(SEQUENCE, DTSTAMP, message ID, method,
// skeleton hash), with bind(…, key, marked) as two more only where there is one of them.
type Message struct {
	Pair
	MessageID, Method string
	SkeletonHash      []byte
	// Key is the version of the key with which Krotri Mail signed the arrival of an unsigned message that was
	// filed on its word. 0: none.
	Key uint64
	// Marked is what an unsigned CANCEL crossed out on the copy, for taking that back. Empty: nothing, or it was
	// taken back.
	Marked []Mark
}

// Mark is one event of a copy that was marked as cancelled.
type Mark struct {
	RecurrenceID string // "" for the event itself or the whole series
	Status       string // the STATUS it had, "" for none
	Added        bool   // the series had no entry for this date before
}

// ReplyState is one attendee's last signed and unsigned reply pair on the organizer's copy.
type ReplyState struct {
	Address          string // normalized as for account lookup
	Signed, Unsigned *Pair
}

// Awaiting is a skeleton-only message awaiting completion (EE23): it says what is pending and
// authorises nothing.
type Awaiting struct {
	Recipient, MessageID string
	SkeletonHash         []byte
}

// DateAnswer is what a guest's copy notes about its own answer to one date of a series, where the answers alone
// don't tell whether the next answer to the series is for that date too.
type DateAnswer uint64

const (
	// WithSeries is an answer that came from the one to the series, which was asked again since: the next answer
	// to the series is for this date too.
	WithSeries DateAnswer = 1
	// Alone is an answer to this date itself that the organizer wasn't told: it stays when the series is answered.
	Alone DateAnswer = 2
)

// InstanceState is one RECURRENCE-ID's state ("" for the whole series).
type InstanceState struct {
	RecurrenceID     string
	Signed, Unsigned *Message // the last signed message applied and, apart from it, the last unsigned
	Sent             *Pair    // the last message this account sent
	Replies          []ReplyState
	Awaiting         []Awaiting
	Answered         DateAnswer // of a date on a guest's copy, 0 for no note
	// On the organizer's copy of a hosted event with guests (EncodeGuests): the version since which
	// time and place are what they are, and each guest.
	Moved  uint64
	Guests []GuestState
}

// State is a copy's scheduling state, one entry per RECURRENCE-ID.
type State []InstanceState

// Clone is a copy of s that shares nothing a method of InstanceState writes to, so planning or
// receiving against it never changes the caller's state (a retry plans from the same one).
func (s State) Clone() State {
	if s == nil {
		return nil
	}
	out := make(State, len(s))
	for i, in := range s {
		in.Replies = slices.Clone(in.Replies)
		in.Awaiting = slices.Clone(in.Awaiting)
		in.Guests = slices.Clone(in.Guests)
		for j, g := range in.Guests {
			in.Guests[j] = g.clone()
		}
		out[i] = in
	}
	return out
}

// ErrState is a malformed scheduling state.
var ErrState = errors.New("skeleton: malformed scheduling state")

func encPair(p *Pair) []byte {
	if p == nil {
		return nil
	}
	return bindB(strconv.AppendUint(nil, p.Sequence, 10), []byte(p.DTStamp.UTC().Format(dtstampLayout)))
}

func decPair(b []byte) (*Pair, error) {
	if len(b) == 0 {
		return nil, nil
	}
	f, err := unbindN(b, 2)
	if err != nil {
		return nil, ErrState
	}
	return pairOf(f[0], f[1])
}

func pairOf(seq, stamp []byte) (*Pair, error) {
	n, err := strconv.ParseUint(string(seq), 10, 64)
	if err != nil || strconv.FormatUint(n, 10) != string(seq) {
		return nil, ErrState
	}
	t, err := time.Parse(dtstampLayout, string(stamp))
	if err != nil || t.Format(dtstampLayout) != string(stamp) {
		return nil, ErrState
	}
	return &Pair{n, t}, nil
}

func encMessage(m *Message) []byte {
	if m == nil {
		return nil
	}
	f := [][]byte{encUint(m.Sequence), []byte(m.DTStamp.UTC().Format(dtstampLayout)), []byte(m.MessageID), []byte(m.Method), m.SkeletonHash}
	if m.Key != 0 || len(m.Marked) > 0 {
		var ms [][]byte
		for _, k := range m.Marked {
			ms = append(ms, bindB([]byte(k.RecurrenceID), []byte(k.Status), encFlag(k.Added)))
		}
		f = append(f, encUint(m.Key), bindB(ms...))
	}
	return bindB(f...)
}

func decMessage(b []byte) (*Message, error) {
	if len(b) == 0 {
		return nil, nil
	}
	f, err := unbindN(b, -1)
	if err != nil || len(f) != 5 && len(f) != 7 {
		return nil, ErrState
	}
	p, err := pairOf(f[0], f[1])
	if err != nil || len(f[2]) == 0 || len(f[3]) == 0 || len(f[4]) != 32 {
		return nil, ErrState
	}
	m := &Message{Pair: *p, MessageID: string(f[2]), Method: string(f[3]), SkeletonHash: f[4]}
	if len(f) == 5 {
		return m, nil
	}
	if m.Key, err = decUint(f[5]); err != nil {
		return nil, err
	}
	ms, err := unbindN(f[6], -1)
	if err != nil || m.Key == 0 && len(ms) == 0 {
		return nil, ErrState
	}
	seen := map[string]bool{}
	for _, e := range ms {
		t, err := unbindN(e, 3)
		if err != nil || seen[string(t[0])] {
			return nil, ErrState
		}
		seen[string(t[0])] = true
		k := Mark{RecurrenceID: string(t[0]), Status: string(t[1])}
		if k.Added, err = decFlag(t[2]); err != nil {
			return nil, err
		}
		m.Marked = append(m.Marked, k)
	}
	return m, nil
}

// EncodeState is the sorted list of bind(RECURRENCE-ID, signed, unsigned, sent, replies,
// awaiting), each absent message or pair zero bytes and each empty list bind("0") (EE8), and a
// date's Answered as one more only where there is one. The guests are EncodeGuests'.
func EncodeState(s State) ([]byte, error) {
	var el [][]byte
	for _, in := range s {
		var rs, aw [][]byte
		for _, r := range in.Replies {
			rs = append(rs, bindB([]byte(r.Address), encPair(r.Signed), encPair(r.Unsigned)))
		}
		for _, a := range in.Awaiting {
			aw = append(aw, bindB([]byte(a.Recipient), []byte(a.MessageID), a.SkeletonHash))
		}
		rl, err := sortedList(rs)
		if err != nil {
			return nil, ErrState
		}
		al, err := sortedList(aw)
		if err != nil {
			return nil, ErrState
		}
		f := [][]byte{[]byte(in.RecurrenceID), encMessage(in.Signed), encMessage(in.Unsigned), encPair(in.Sent), rl, al}
		if in.Answered != 0 {
			if in.RecurrenceID == "" || in.Answered > Alone {
				return nil, ErrState
			}
			f = append(f, encUint(uint64(in.Answered)))
		}
		el = append(el, bindB(f...))
	}
	b, err := sortedList(el)
	if err != nil {
		return nil, ErrState
	}
	return b, nil
}

// DecodeState reads EncodeState's bytes strictly. Two entries for one RECURRENCE-ID, or two
// replies of one attendee, are refused.
func DecodeState(b []byte) (State, error) {
	el, err := decSorted(b)
	if err != nil {
		return nil, ErrState
	}
	var s State
	rids := map[string]bool{}
	for _, e := range el {
		f, err := unbindN(e, -1)
		if err != nil || len(f) != 6 && len(f) != 7 || rids[string(f[0])] {
			return nil, ErrState
		}
		rids[string(f[0])] = true
		in := InstanceState{RecurrenceID: string(f[0])}
		if len(f) == 7 {
			n, err := decUint(f[6])
			if in.Answered = DateAnswer(n); err != nil || n == 0 || in.Answered > Alone || in.RecurrenceID == "" {
				return nil, ErrState
			}
		}
		if in.Signed, err = decMessage(f[1]); err != nil {
			return nil, err
		}
		if in.Unsigned, err = decMessage(f[2]); err != nil {
			return nil, err
		}
		if in.Sent, err = decPair(f[3]); err != nil {
			return nil, err
		}
		rl, err := decSorted(f[4])
		if err != nil {
			return nil, ErrState
		}
		addrs := map[string]bool{}
		for _, r := range rl {
			t, err := unbindN(r, 3)
			if err != nil || len(t[0]) == 0 || addrs[string(t[0])] {
				return nil, ErrState
			}
			addrs[string(t[0])] = true
			rs := ReplyState{Address: string(t[0])}
			if rs.Signed, err = decPair(t[1]); err != nil {
				return nil, err
			}
			if rs.Unsigned, err = decPair(t[2]); err != nil {
				return nil, err
			}
			in.Replies = append(in.Replies, rs)
		}
		al, err := decSorted(f[5])
		if err != nil {
			return nil, ErrState
		}
		for _, a := range al {
			t, err := unbindN(a, 3)
			if err != nil || len(t[0]) == 0 || len(t[1]) == 0 || len(t[2]) != 32 {
				return nil, ErrState
			}
			in.Awaiting = append(in.Awaiting, Awaiting{string(t[0]), string(t[1]), t[2]})
		}
		s = append(s, in)
	}
	return s, nil
}

// Instance is the state for rid, added empty if the copy has none.
func (s *State) Instance(rid string) *InstanceState {
	for i := range *s {
		if (*s)[i].RecurrenceID == rid {
			return &(*s)[i]
		}
	}
	*s = append(*s, InstanceState{RecurrenceID: rid})
	return &(*s)[len(*s)-1]
}

// Outcome is what a copy does with an authorised organizer message (EE8).
type Outcome int

const (
	Ignore     Outcome = iota // not higher than the pair it is ordered against
	Apply                     // applies: it moves the event
	ShowBeside                // unsigned beside a signed state: shown, never changes what a signed message set
)

// ApplyMessage orders an organizer's message whose signer the caller has already authorised
// (signed) or that carries no valid signature. A signed message applies only if its pair is
// higher than the copy's signed pair. An unsigned one never changes what a signed message set:
// one that isn't higher than the signed pair is an old message, whoever took its signature off, and a
// higher one is only shown; with no signed pair (an external organizer's) it applies by the
// same rule against the unsigned pair. The state is updated for whatever applied or was shown.
func (in *InstanceState) ApplyMessage(m Message, signed bool) Outcome {
	if signed {
		if !m.Pair.After(pairPtr(in.Signed)) {
			return Ignore
		}
		mc := m
		in.Signed = &mc
		return Apply
	}
	if !m.Pair.After(pairPtr(in.Unsigned)) || (in.Signed != nil && !m.Pair.After(&in.Signed.Pair)) {
		return Ignore
	}
	mc := m
	in.Unsigned = &mc
	if in.Signed != nil {
		return ShowBeside
	}
	return Apply
}

// Completes reports whether an envelope completing message id, with pair, method and skeleton
// hash, names the signed skeleton-only message the copy holds: the one exception to ordering.
// Who may sign a completion is the caller's check (EE8); an unsigned message is never completed.
func (in *InstanceState) Completes(id string, p Pair, method string, skeletonHash []byte) bool {
	s := in.Signed
	return s != nil && s.MessageID == id && s.Sequence == p.Sequence && s.DTStamp.Equal(p.DTStamp) &&
		s.Method == method && bytes.Equal(s.SkeletonHash, skeletonHash)
}

// ApplyReply orders an attendee's reply on the organizer's copy, per attendee: one attendee's
// reply never orders another's. A signed reply applies only above that attendee's signed pair;
// an unsigned one changes only the unsigned pair, and is shown beside a signed one: one that isn't
// higher than the signed pair is an old reply, whoever took its signature off.
func (in *InstanceState) ApplyReply(address string, p Pair, signed bool) Outcome {
	address = NormalizeAddress(address)
	i := slices.IndexFunc(in.Replies, func(r ReplyState) bool { return r.Address == address })
	if i < 0 {
		in.Replies = append(in.Replies, ReplyState{Address: address})
		i = len(in.Replies) - 1
	}
	r := &in.Replies[i]
	pc := p
	if signed {
		if !p.After(r.Signed) {
			return Ignore
		}
		r.Signed = &pc
		return Apply
	}
	if !p.After(r.Unsigned) || (r.Signed != nil && !p.After(r.Signed)) {
		return Ignore
	}
	r.Unsigned = &pc
	if r.Signed != nil {
		return ShowBeside
	}
	return Apply
}

func pairPtr(m *Message) *Pair {
	if m == nil {
		return nil
	}
	return &m.Pair
}
