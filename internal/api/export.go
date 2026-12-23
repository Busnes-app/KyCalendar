package api

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calexport"
	"github.com/Busnes-app/kycalendar/internal/store"
)

var exportUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// errSealedExport is an export of sealed content with no credential to open it: a skeleton is not
// an export.
var errSealedExport = errors.New("export: the calendar holds sealed content, which this export cannot open")

// calendarICS is storedCalendarICS; a test replaces it to fail one calendar.
var calendarICS = storedCalendarICS

// storedCalendarICS merges every stored object of calendar calID (calexport.MergeICS). The server
// never opens sealed objects; it refuses rather than exporting a readable skeleton.
func storedCalendarICS(ctx context.Context, st store.Store, calID string) (body []byte, items int, unmerged []calexport.Object, err error) {
	stored, err := st.Calendars().ListObjects(ctx, calID)
	if err != nil {
		return nil, 0, nil, err
	}
	objs := make([]calexport.Object, 0, len(stored))
	for _, o := range stored {
		if o.Sealed != nil {
			return nil, 0, nil, errSealedExport
		}
		objs = append(objs, calexport.Object{Name: o.Name, Data: o.Data})
	}
	return calexport.MergeICS(objs)
}

// exportedCalendar is one manifest.json entry of a member's export.
type exportedCalendar struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	File     string   `json:"file"`
	Items    int      `json:"items"`
	Unmerged []string `json:"unmerged,omitempty"`
}

// handleExport is GET /api/export: a zip of the caller's own calendars, one .ics each, with
// every object that cannot be merged copied as stored beside it, and manifest.json (tenancy
// spec, Export). It is the one product route an export-only session reaches.
// exportWriteBudget is how long a member's download may stream: it is exempt from the request
// deadline, whose buffer would hold the whole zip and cut a large one off at 14 seconds.
const exportWriteBudget = 10 * time.Minute

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), exportWriteBudget)
	defer cancel()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(exportWriteBudget))
	user := sessionUser(ctx)
	cals, err := s.store.Calendars().ListCalendarsByOwner(ctx, "user", user.ID)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	// The download starts with its first file, so a failure before that is answered as an error,
	// never as an empty zip.
	var zw *zip.Writer
	put := func(name string, data []byte) error {
		if zw == nil {
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", `attachment; filename="kycalendar-export.zip"`)
			w.Header().Set("Cache-Control", "no-store")
			zw = zip.NewWriter(w)
		}
		f, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now().UTC()})
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		return err
	}
	manifest := []exportedCalendar{}
	used := map[string]bool{"manifest.json": true}
	unique := func(path string) string {
		p := path
		for n := 2; used[strings.ToLower(p)]; n++ {
			p = fmt.Sprintf("%s~%d", path, n)
		}
		used[strings.ToLower(p)] = true
		return p
	}
	// Once the first file is out, a failure can only cut the zip short, which a zip reader reports
	// as damaged; it is logged, never served as complete.
	fail := func(err error) {
		if zw == nil {
			s.writeUnavailable(w, err)
			return
		}
		log.Printf("export: user %s: %s", user.ID, store.Cause(err))
	}
	for _, c := range cals {
		body, items, unmerged, err := calendarICS(ctx, s.store, c.ID)
		if err != nil {
			fail(err)
			return
		}
		e := exportedCalendar{ID: c.ID, Name: c.Name, File: unique("calendars/" + exportUnsafe.ReplaceAllString(c.ID, "_") + ".ics"), Items: items}
		if err := put(e.File, body); err != nil {
			fail(err)
			return
		}
		for _, o := range unmerged {
			f := unique(strings.TrimSuffix(e.File, ".ics") + ".unmerged/" + exportUnsafe.ReplaceAllString(o.Name, "_"))
			if err := put(f, o.Data); err != nil {
				fail(err)
				return
			}
			e.Unmerged = append(e.Unmerged, f)
		}
		manifest = append(manifest, e)
	}
	m, err := json.MarshalIndent(struct {
		UserID     string             `json:"user_id"`
		ExportedAt time.Time          `json:"exported_at"`
		Calendars  []exportedCalendar `json:"calendars"`
	}{user.ID, time.Now().UTC(), manifest}, "", "  ")
	if err == nil {
		err = put("manifest.json", append(m, '\n'))
	}
	if err == nil {
		err = zw.Close()
	}
	if err != nil {
		fail(err)
		return
	}
	_ = s.store.Audit().LogAudit(ctx, &store.AuditRecord{UserID: user.ID, Action: "calendar.exported", Resource: "user:" + user.ID})
}
