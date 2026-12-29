//go:build js && wasm

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/csvimport"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/tasks"
	"github.com/emersion/go-ical"
	"golang.org/x/text/encoding/charmap"
)

// A hosted import reads the file in the browser and writes each item through the sealed create
// path, so nothing in the file reaches the server unsealed. Every item gets a random UID and
// object name: the readable skeleton carries the UID, and one derived from the file would say
// something about its content. A row's Key, which stays in the browser, finds items already in
// the calendar: a CSV row by everything it holds, an .ics item by a digest of its source form
// (source UID and content), which is kept only inside the sealed object (clientcore.ImportKeyProp). A CSV
// follows the self-hosted import's rules (csvimport, the same skip reasons); an .ics is split by
// UID with the CalDAV write checks. Both stop at csvimport.MaxRows items, as the server's import
// and feeds do.

var (
	errNotCalendar = errors.New("not_calendar")
	errTooMany     = errors.New("too_many_rows")
	errTooLarge    = errors.New("too_large")
	errTooComplex  = errors.New("too_complex")
)

// importWork bounds the recurrence steps one .ics import spends checking its items, kept or not
// (calendar.InspectWithin), and importDeadline the time it takes: each item has its own bound,
// but a file holds thousands. Past either the file is refused.
var (
	importWork     = 2_000_000
	importDeadline = 10 * time.Second
)

// importChecked holds the SHA-256 of each object an .ics import accepted, so sealing takes only
// bytes whose recurrence this module checked within that import's budget, and never checks them
// again. It keeps at most maxImportChecked; an import that would pass that starts it afresh.
var importChecked = map[[32]byte]struct{}{}

const maxImportChecked = 4 * csvimport.MaxRows

// maxImportOutput bounds every byte one .ics import encodes, kept or not: a time zone is copied
// into each object that names it, so a small file can ask for far more.
const maxImportOutput = 16 << 20

type importSkip struct {
	Row    int    `json:"row"`
	Reason string `json:"reason"`
}

// importRow is one item to create: a CSV row's event fields, or an .ics object's bytes.
type importRow struct {
	Row       int                   `json:"row"`
	UID       string                `json:"uid"`
	Name      string                `json:"name"`
	Component string                `json:"component"`
	Key       string                `json:"key,omitempty"`
	Fields    *calendar.EventFields `json:"fields,omitempty"`
	ICS       string                `json:"ics,omitempty"`
}

// parseImport reads in[0], a CSV or an .ics file, in zone in[1]; in[2] is "dmy" or "mdy" (CSV
// only). It returns JSON {rows, skipped}, or {refused: not_calendar or too_many_rows}.
func parseImport(in [][]byte) (any, error) {
	data := in[0]
	zone, err := time.LoadLocation(string(in[1]))
	if err != nil || string(in[1]) == "" || string(in[1]) == "Local" {
		return nil, errInput
	}
	var rows []importRow
	var skips []importSkip
	if ics, ok := icsBody(data); ok {
		if !utf8.Valid(ics) {
			// Read as Windows-1252, as csvimport reads a CSV. The browser gets each object back
			// through JSON, which would replace invalid UTF-8, so only UTF-8 is ever checked.
			if ics, err = charmap.Windows1252.NewDecoder().Bytes(ics); err != nil {
				return nil, errInput
			}
		}
		rows, skips, err = parseICS(ics)
	} else {
		rows, skips, err = parseCSV(data, zone, string(in[2]) == "dmy")
	}
	var out any
	switch {
	case errors.Is(err, errNotCalendar) || errors.Is(err, errTooMany) || errors.Is(err, errTooLarge) || errors.Is(err, errTooComplex):
		out = map[string]string{"refused": err.Error()}
	case err != nil:
		return nil, err
	default:
		out = map[string]any{"rows": append([]importRow{}, rows...), "skipped": append([]importSkip{}, skips...)}
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// icsBody is data without a leading byte-order mark or blank space when it is an .ics file,
// as Windows exports often start; the parser reads the same bytes the check saw.
func icsBody(data []byte) ([]byte, bool) {
	data = bytes.TrimLeft(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), " \t\r\n")
	return data, bytes.HasPrefix(bytes.ToUpper(data), []byte("BEGIN:VCALENDAR"))
}

// parseCSV is the self-hosted import's reading of a CSV (internal/api handleImportCSV).
func parseCSV(data []byte, zone *time.Location, dayFirst bool) ([]importRow, []importSkip, error) {
	parsed, skipped, err := csvimport.Parse(data, zone, dayFirst)
	switch {
	case errors.Is(err, csvimport.ErrTooManyRows):
		return nil, nil, errTooMany
	case err != nil:
		return nil, nil, errNotCalendar
	}
	var skips []importSkip
	for _, s := range skipped {
		skips = append(skips, importSkip{Row: s.Line, Reason: s.Reason})
	}
	var rows []importRow
	for _, r := range parsed {
		if calendar.CheckText(r.Title, r.Location, r.Description) != nil {
			skips = append(skips, importSkip{Row: r.Line, Reason: "its text is too long or has control characters"})
			continue
		}
		if !calendar.YearsInRange(r.Start, r.End) {
			skips = append(skips, importSkip{Row: r.Line, Reason: "years must be 1900 to 9000"})
			continue
		}
		f := calendar.EventFields{Title: r.Title, Location: r.Location, Description: r.Description, AllDay: r.AllDay}
		if r.AllDay {
			f.Start, f.End = r.Start.Format(time.DateOnly), r.End.Format(time.DateOnly)
		} else {
			f.Start, f.End, f.Zone = r.Start.In(zone).Format(time.RFC3339), r.End.In(zone).Format(time.RFC3339), zone.String()
		}
		uid := "csv-" + rand.Text()
		rows = append(rows, importRow{Row: r.Line, UID: uid, Name: uid + ".ics", Component: ical.CompEvent, Key: importKey(f, r), Fields: &f})
	}
	return rows, skips, nil
}

// importKey is a row as readPersonalItem reads the event back (title, location, notes, all_day,
// series_start and series_end, times in UTC), so a row already imported is found among the
// opened items, and two rows differing in anything are both kept.
func importKey(f calendar.EventFields, r csvimport.Row) string {
	start, end := f.Start, f.End
	if !f.AllDay {
		start, end = r.Start.UTC().Format(time.RFC3339), r.End.UTC().Format(time.RFC3339)
	}
	return strings.Join([]string{"csv", f.Title, f.Location, f.Description, strconv.FormatBool(f.AllDay), start, end}, "\x00")
}

// parseICS splits an .ics file into one object per UID (master and overrides together) with the
// time zones they name. Attendees and the organizer are dropped: an imported meeting becomes the
// holder's own copy, which hosted calendars keep without scheduling. An object that fails the
// CalDAV write checks is skipped; rows count the file's events and tasks in order.
func parseICS(data []byte) (rows []importRow, skips []importSkip, err error) {
	defer func() {
		if recover() != nil { // go-ical panics on some malformed parameters
			rows, skips, err = nil, nil, errNotCalendar
		}
	}()
	if calendar.LongParams(data) {
		return nil, nil, errNotCalendar
	}
	src, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
	if err != nil || src.Name != ical.CompCalendar {
		return nil, nil, errNotCalendar
	}
	zones := map[string]*ical.Component{}
	byUID := map[string][]*ical.Component{}
	first := map[string]int{}
	var order []string
	n := 0
	for _, comp := range src.Children {
		switch comp.Name {
		case ical.CompTimezone:
			if id, _ := comp.Props.Text(ical.PropTimezoneID); id != "" {
				zones[id] = comp
			}
		case ical.CompEvent, ical.CompToDo:
			n++
			uid, _ := comp.Props.Text(ical.PropUID)
			if uid == "" || len(uid) > 255 || strings.ContainsAny(uid, "\r\n") {
				skips = append(skips, importSkip{Row: n, Reason: "it has no usable UID"})
				continue
			}
			if _, ok := byUID[uid]; !ok {
				order = append(order, uid)
				first[uid] = n
			}
			byUID[uid] = append(byUID[uid], comp)
		}
	}
	if len(order) > csvimport.MaxRows {
		return nil, nil, errTooMany
	}
	if len(order) == 0 && len(skips) == 0 {
		return nil, nil, errNotCalendar
	}
	budget, work, deadline := maxImportOutput, importWork, time.Now().Add(importDeadline)
	for _, uid := range order {
		id := "ics-" + rand.Text()
		limit := min(budget, calendar.MaxObjectSize)
		raw, key, component, reason, tried := icsObject(uid, id, byUID[uid], zones, limit, &work)
		budget -= min(tried, budget)
		if work <= 0 || time.Now().After(deadline) {
			return nil, nil, errTooComplex
		}
		if reason == "it is too large" && limit < calendar.MaxObjectSize {
			return nil, nil, errTooLarge // the import's budget ran out, not just this item's
		}
		if reason != "" {
			skips = append(skips, importSkip{Row: first[uid], Reason: reason})
			continue
		}
		rows = append(rows, importRow{Row: first[uid], UID: id, Name: id + ".ics", Component: component, Key: "ics\x00" + key, ICS: raw})
	}
	slices.SortStableFunc(skips, func(a, b importSkip) int { return a.Row - b.Row })
	if len(importChecked)+len(rows) > maxImportChecked {
		clear(importChecked)
	}
	for _, r := range rows {
		importChecked[sha256.Sum256([]byte(r.ICS))] = struct{}{}
	}
	return rows, skips, nil
}

// icsObject is the source item uid as a new object under id, encoding at most limit bytes and
// spending recurrence steps from work; tried is how many bytes the encoder offered. key is the
// SHA-256 of the item's source form (its own UID, and one fixed DTSTAMP, which a fresh export
// changes), so only the same item imported again matches it.
func icsObject(uid, id string, comps []*ical.Component, zones map[string]*ical.Component, limit int, work *int) (raw, key, component, reason string, tried int) {
	cal, source := ical.NewCalendar(), ical.NewCalendar()
	for _, c := range []*ical.Calendar{cal, source} {
		c.Props.SetText(ical.PropVersion, "2.0")
		c.Props.SetText(ical.PropProductID, "-//KyCalendar//Import//EN")
	}
	named := map[string]bool{}
	for _, c := range comps {
		for _, props := range c.Props {
			for _, p := range props {
				if id := p.Params.Get(ical.ParamTimezoneID); id != "" {
					named[id] = true
				}
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(named)) {
		if z, ok := zones[id]; ok {
			cal.Children = append(cal.Children, z)
			source.Children = append(source.Children, z)
		}
	}
	for _, c := range comps {
		props := maps.Clone(c.Props)
		delete(props, ical.PropOrganizer)
		delete(props, ical.PropAttendee)
		own := maps.Clone(props)
		if own.Get(ical.PropDateTimeStamp) != nil {
			own.SetText(ical.PropDateTimeStamp, "19700101T000000Z")
		}
		source.Children = append(source.Children, &ical.Component{Name: c.Name, Props: own, Children: c.Children})
		props.SetText(ical.PropUID, id)
		cal.Children = append(cal.Children, &ical.Component{Name: c.Name, Props: props, Children: c.Children})
	}
	component, _, err := calendar.ValidateObject(cal)
	if err != nil {
		return "", "", "", "it is not a valid calendar item", 0
	}
	if _, err := tasks.Master(cal); component == ical.CompToDo && err != nil {
		// One date of a repeating task, without that task: a task of its own. (An event stays what
		// it is: the calendar shows changed occurrences without their series.)
		if len(comps) > 1 {
			return "", "", "", "it holds single dates of a repeating task, but not the task", 0
		}
		cal.Children[len(cal.Children)-1].Props.Del(ical.PropRecurrenceID)
	}
	if _, err := calendar.InspectWithin(cal, work); err != nil {
		return "", "", "", "it is not a valid calendar item", 0
	}
	// The source form is about the size of the object: it is bounded by the same limit and,
	// being dropped at once, counts against the item's size only.
	buf := &capped{max: limit}
	if err := ical.NewEncoder(buf).Encode(source); err != nil {
		if errors.Is(err, errTooLarge) {
			return "", "", "", "it is too large", buf.tried
		}
		return "", "", "", "it is not a valid calendar item", buf.tried
	}
	sum := sha256.Sum256(buf.Bytes())
	key = hex.EncodeToString(sum[:])
	for _, c := range cal.Children {
		if c.Name != ical.CompTimezone {
			c.Props.SetText(clientcore.ImportKeyProp, key)
		}
	}
	buf = &capped{max: limit}
	if err := ical.NewEncoder(buf).Encode(cal); err != nil {
		if errors.Is(err, errTooLarge) {
			return "", "", "", "it is too large", buf.tried
		}
		return "", "", "", "it is not a valid calendar item", buf.tried
	}
	return buf.String(), key, component, "", buf.tried
}

// capped is an encoding buffer that refuses to grow past max and counts every byte offered.
type capped struct {
	bytes.Buffer
	max, tried int
}

func (c *capped) Write(p []byte) (int, error) {
	c.tried += len(p)
	if c.Len()+len(p) > c.max {
		return 0, errTooLarge
	}
	return c.Buffer.Write(p)
}

// sealImportedObject seals in[2], an object parseImport returned, as a new holder object: only
// bytes an import here checked (importChecked), and only as a single-UID event or task under
// item's UID and kind, within the object size.
func sealImportedObject(in [][]byte) (any, error) {
	collection, item, err := personalInputs(in)
	if err != nil || len(item.Sealed) != 0 || item.Skeleton != "" || len(in[2]) > calendar.MaxObjectSize || calendar.LongParams(in[2]) {
		return nil, errInput
	}
	if _, ok := importChecked[sha256.Sum256(in[2])]; !ok {
		return nil, errInput
	}
	cal, err := decodeImported(in[2])
	if err != nil {
		return nil, errInput
	}
	component, uid, err := calendar.ValidateObject(cal)
	if err != nil || component != item.Component || uid != item.UID || cal.Props.Get(ical.PropMethod) != nil {
		return nil, errInput
	}
	for _, c := range cal.Children {
		if c.Props.Get(ical.PropOrganizer) != nil || c.Props.Get(ical.PropAttendee) != nil {
			return nil, errInput
		}
	}
	return sealedEntry(collection.SealBase(item.UID, 1, in[2], skeleton.Holder, nil, nil))
}

func decodeImported(raw []byte) (cal *ical.Calendar, err error) {
	defer func() {
		if recover() != nil {
			cal, err = nil, errInput
		}
	}()
	return ical.NewDecoder(bytes.NewReader(raw)).Decode()
}
