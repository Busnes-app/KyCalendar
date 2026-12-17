package skeleton

import "github.com/emersion/go-ical"

// timePropsV2 are the readable properties that place an event or task in time.
var timePropsV2 = []string{ical.PropDateTimeStart, ical.PropDateTimeEnd, ical.PropDue, ical.PropDuration,
	ical.PropRecurrenceRule, ical.PropRecurrenceDates, ical.PropExceptionDates, ical.PropRecurrenceID}

// SameTimesV2 reports whether a skeleton places every item where the opened base does: the same
// events, tasks and zones, each with the same time properties and zone rules (EE3: a client
// flags times that differ from its own base). A holder's write always splits both from one
// object, and a patch never changes a readable property, so they differ only when the readable
// half was changed on its own.
func SameTimesV2(skel, base []byte) bool {
	s, err := decode(skel)
	if err != nil {
		return false
	}
	b, err := decode(base)
	if err != nil {
		return false
	}
	want := stripV2(b.Component, "")
	if len(s.Children) != len(want.Children) {
		return false
	}
	used := make([]bool, len(want.Children))
	for _, c := range s.Children {
		ok := false
		for i, w := range want.Children {
			if !used[i] && w.Name == c.Name && sameKey(c, w) && sameTimes(c, w) {
				used[i], ok = true, true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func sameKey(a, b *ical.Component) bool {
	ua, _ := a.Props.Text(ical.PropUID)
	ub, _ := b.Props.Text(ical.PropUID)
	ta, _ := a.Props.Text(ical.PropTimezoneID)
	tb, _ := b.Props.Text(ical.PropTimezoneID)
	return ua == ub && ta == tb && recurrenceID(a) == recurrenceID(b)
}

// sameTimes compares an event's or task's time properties, or a zone's readable form whole.
func sameTimes(a, b *ical.Component) bool {
	if a.Name == ical.CompTimezone {
		return sameWhole(a, b)
	}
	for _, name := range timePropsV2 {
		if !propsEqual(a.Props[name], b.Props[name]) {
			return false
		}
	}
	return true
}

func sameWhole(a, b *ical.Component) bool {
	if a.Name != b.Name || len(a.Props) != len(b.Props) || len(a.Children) != len(b.Children) {
		return false
	}
	for name, ps := range a.Props {
		if !propsEqual(ps, b.Props[name]) {
			return false
		}
	}
	for i := range a.Children {
		if !sameWhole(a.Children[i], b.Children[i]) {
			return false
		}
	}
	return true
}
