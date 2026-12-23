package api

import (
	"context"
	"errors"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/store"
)

type sealedListStore struct{ store.Store }

func (sealedListStore) Calendars() store.CalendarStore { return sealedList{} }

type sealedList struct{ store.CalendarStore }

func (sealedList) ListObjects(context.Context, string) ([]*store.CalendarObject, error) {
	event := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:a\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261210T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	return []*store.CalendarObject{{Name: "plain.ics", Data: event}, {Name: "sealed.ics", Data: event, Sealed: []byte{1}}}, nil
}

// The server's own export never passes a sealed event's readable part off as the event.
func TestExportRefusesSealedContent(t *testing.T) {
	body, items, unmerged, err := storedCalendarICS(context.Background(), sealedListStore{}, "c")
	if !errors.Is(err, errSealedExport) || body != nil || items != 0 || unmerged != nil {
		t.Fatalf("a sealed calendar: %q, %d items, %d unmerged, %v", body, items, len(unmerged), err)
	}
}
