package api

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/calexport"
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

// GET /api/export on a self-hosted server: a zip of the caller's calendars. One that fails before
// the download starts is an error, never an empty zip.
func TestExportHoldsTheCallersCalendars(t *testing.T) {
	s, _ := davInternalServer(t)
	ctx := t.Context()
	u := &store.User{ID: "alice", Username: "alice", Email: "alice@example.test", Role: "user", Status: "active"}
	if err := s.store.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := s.store.Calendars().CreateCalendar(ctx, &store.Calendar{ID: "cal-a", OwnerKind: "user", OwnerID: u.ID, Slug: "work", Name: "Work"}, 0); err != nil {
		t.Fatal(err)
	}
	ics := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:t\r\nBEGIN:VEVENT\r\nUID:e1\r\nDTSTAMP:20261101T000000Z\r\nDTSTART:20261110T090000Z\r\nSUMMARY:Board review\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	if _, err := s.store.Calendars().PutObjectPlanned(ctx, &store.CalendarObject{CalendarID: "cal-a", Name: "e1.ics", Component: "VEVENT", UID: "e1", ETag: "1", Data: ics, WriterID: u.ID}, "", true, store.OwnerLimits{}, nil); err != nil {
		t.Fatal(err)
	}
	export := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.handleExport(w, withSessionUser(httptest.NewRequest("GET", "/api/export", nil), u, &store.Session{UserID: u.ID}))
		return w
	}
	got := export()
	if got.Code != 200 || got.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("export: %d %q", got.Code, got.Header().Get("Content-Type"))
	}
	zr, err := zip.NewReader(bytes.NewReader(got.Body.Bytes()), int64(got.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		files[f.Name] = string(b)
	}
	if !strings.Contains(files["calendars/cal-a.ics"], "SUMMARY:Board review") || !strings.Contains(files["manifest.json"], `"name": "Work"`) {
		t.Fatalf("export holds %v", files)
	}
	defer func() { calendarICS = storedCalendarICS }()
	calendarICS = func(context.Context, store.Store, string) ([]byte, int, []calexport.Object, error) {
		return nil, 0, nil, errors.New("database unavailable")
	}
	if got := export(); got.Code != 503 || got.Header().Get("Content-Disposition") != "" {
		t.Fatalf("export whose first calendar fails: %d %q", got.Code, got.Header().Get("Content-Disposition"))
	}
}
