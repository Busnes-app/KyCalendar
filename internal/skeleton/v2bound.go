package skeleton

import (
	"errors"
	"math"
	"slices"

	"github.com/emersion/go-ical"
)

// Server-side format v2 object size bound (E2EE spec EE16, council F11).
//
// In hosted mode the server cannot decrypt or merge sealed parts, so it bounds what a client
// merge can produce from what it stores: the skeleton, plus the newest base's sealed length (and
// any retained alarm-source base beside a keep-alarms base), plus the sealed lengths of parts
// written after the newest base multiplied by (1 + overrides added to the skeleton since that
// base was written). Overrides already present when the base was written count once inside the
// base's length, so a long-lived recurring event whose overrides were folded into its base stays
// writable under MaxObjectSize (F11). A client-declared plaintext size is never used.

// PartBoundV2 is one v2 part's server-readable metadata for BoundV2.
type PartBoundV2 struct {
	Base       bool
	KeepAlarms bool
	Seq        uint64
	SealedLen  int64
}

// ParseAndValidateV2 decodes skel once, validates it against EE3's v2 readable allowlist, and
// returns the decoded calendar alongside the sorted unique non-empty RECURRENCE-ID values of its
// top-level VEVENT and VTODO components.
func ParseAndValidateV2(skel []byte) (*ical.Calendar, []string, error) {
	cal, err := decode(skel)
	if err != nil {
		return nil, nil, err
	}
	if err := validateV2(cal.Component, ""); err != nil {
		return nil, nil, err
	}
	return cal, overridesOf(cal), nil
}

// OverridesV2 validates skel against EE3's v2 readable allowlist and returns the sorted unique
// non-empty RECURRENCE-ID values of its top-level VEVENT and VTODO components.
func OverridesV2(skel []byte) ([]string, error) {
	_, overrides, err := ParseAndValidateV2(skel)
	return overrides, err
}

func overridesOf(cal *ical.Calendar) []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent && c.Name != ical.CompToDo {
			continue
		}
		if rid := recurrenceID(c); rid != "" && !seen[rid] {
			seen[rid] = true
			out = append(out, rid)
		}
	}
	slices.Sort(out)
	return out
}

func addChecked(a, b int64) (int64, error) {
	if b < 0 || a < 0 || a > math.MaxInt64-b {
		return 0, ErrTooLarge
	}
	return a + b, nil
}

func mulChecked(a, b int64) (int64, error) {
	if a < 0 || b < 0 {
		return 0, ErrTooLarge
	}
	if a == 0 || b == 0 {
		return 0, nil
	}
	if a > math.MaxInt64/b {
		return 0, ErrTooLarge
	}
	return a * b, nil
}

// BoundV2 computes the EE16 server-side upper bound on a v2 object's merged size from its
// validated skeleton, the override RECURRENCE-IDs already present when the newest base was
// written (baseOverrides), and its stored parts.
func BoundV2(skel []byte, baseOverrides []string, parts []PartBoundV2) (int64, error) {
	_, curOverrides, err := ParseAndValidateV2(skel)
	if err != nil {
		return 0, err
	}
	return BoundV2Parsed(int64(len(skel)), curOverrides, baseOverrides, parts)
}

// BoundV2Parsed computes the EE16 server-side upper bound using an already-validated skeleton
// length and override list from ParseAndValidateV2 without re-decoding the iCalendar payload.
func BoundV2Parsed(skelLen int64, curOverrides, baseOverrides []string, parts []PartBoundV2) (int64, error) {
	if len(parts) == 0 {
		return 0, errors.New("skeleton: no parts")
	}
	ps := slices.Clone(parts)
	slices.SortFunc(ps, func(a, b PartBoundV2) int { return cmpSeq(a.Seq, b.Seq) })
	newest, alarms := -1, -1
	for i, p := range ps {
		if i > 0 && ps[i-1].Seq == p.Seq {
			return 0, errors.New("skeleton: duplicate part sequence")
		}
		if p.SealedLen <= 0 {
			return 0, errors.New("skeleton: empty part")
		}
		if p.Base {
			newest = i
			if !p.KeepAlarms {
				alarms = i
			}
		}
	}
	if newest < 0 {
		return 0, errors.New("skeleton: no base")
	}
	if alarms < 0 {
		alarms = newest
	}

	known := make(map[string]bool, len(baseOverrides))
	for _, rid := range baseOverrides {
		known[rid] = true
	}
	var added int64
	for _, rid := range curOverrides {
		if !known[rid] {
			added++
		}
	}

	total, err := addChecked(skelLen, ps[newest].SealedLen)
	if err != nil {
		return 0, err
	}
	if alarms != newest {
		total, err = addChecked(total, ps[alarms].SealedLen)
		if err != nil {
			return 0, err
		}
	}
	var later int64
	for _, p := range ps[newest+1:] {
		later, err = addChecked(later, p.SealedLen)
		if err != nil {
			return 0, err
		}
	}
	if later > 0 {
		mult, err := addChecked(1, added)
		if err != nil {
			return 0, err
		}
		scaled, err := mulChecked(later, mult)
		if err != nil {
			return 0, err
		}
		total, err = addChecked(total, scaled)
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}
