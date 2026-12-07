package scheduling

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// FreeBusyType classifies a busy period.
type FreeBusyType string

const (
	FreeBusy          FreeBusyType = "BUSY"
	FreeBusyTentative FreeBusyType = "BUSY-TENTATIVE"
)

// FreeBusyPeriod is one busy span in [Start, End).
type FreeBusyPeriod struct {
	Start, End time.Time
	Type       FreeBusyType
}

// Free/busy expansion bounds per request.
const (
	MaxFreeBusyPeople    = 50
	MaxFreeBusyRange     = 62 * 24 * time.Hour
	maxFreeBusyInstances = 5000
	maxFreeBusyTime      = 2 * time.Second
)

// ErrFreeBusyTooBig is returned when a free/busy request exceeds expansion bounds.
var ErrFreeBusyTooBig = errors.New("scheduling: free-busy range too large: ask for a shorter one")

// PersonalBusy is u's busy times in [start, end) from their personal, non-subscribed event
// calendars, bounded by maxFreeBusyInstances and maxFreeBusyTime (ErrFreeBusyTooBig past it).
func PersonalBusy(ctx context.Context, st store.Store, u *store.User, start, end, begun time.Time) ([]FreeBusyPeriod, error) {
	own, err := st.Calendars().ListCalendarsByOwner(ctx, ownerUser, u.ID)
	if err != nil {
		return nil, err
	}
	var cals []*store.Calendar
	for _, c := range own {
		if !c.Subscribed && c.Holds(ical.CompEvent) {
			cals = append(cals, c)
		}
	}
	return busyIn(ctx, st, cals, start, end, begun)
}

// busyIn is the busy periods of cals' events in [start, end), ordered by start then end: at
// most maxFreeBusyInstances in all and maxFreeBusyTime from begun, else ErrFreeBusyTooBig.
func busyIn(ctx context.Context, st store.Store, cals []*store.Calendar, start, end, begun time.Time) ([]FreeBusyPeriod, error) {
	var out []FreeBusyPeriod
	for _, c := range cals {
		objs, err := st.Calendars().ListObjectsInRange(ctx, c.ID, ical.CompEvent, start.Unix(), end.Unix())
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			if time.Since(begun) > maxFreeBusyTime {
				return nil, ErrFreeBusyTooBig
			}
			cal, err := ical.NewDecoder(bytes.NewReader(o.Data)).Decode()
			if err != nil {
				return nil, fmt.Errorf("stored object %s/%s does not parse: %w", c.ID, o.Name, err)
			}
			busy, err := calendar.BusyTimes(cal, start, end, time.UTC, maxFreeBusyInstances-len(out))
			if errors.Is(err, calendar.ErrTooManyInstances) {
				return nil, ErrFreeBusyTooBig
			}
			if err != nil {
				return nil, err
			}
			for _, bt := range busy {
				typ := FreeBusy
				if bt.Tentative {
					typ = FreeBusyTentative
				}
				out = append(out, FreeBusyPeriod{Start: bt.Start, End: bt.End, Type: typ})
			}
		}
	}
	slices.SortFunc(out, func(a, b FreeBusyPeriod) int {
		return cmp.Or(a.Start.Compare(b.Start), a.End.Compare(b.End), cmp.Compare(a.Type, b.Type))
	})
	return out, nil
}
