package clientcore

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/tasks"
	"github.com/emersion/go-ical"
)

// PersonalItem is one object's encrypted state as the server serves it (JSON). A client passes
// only signed collection records and this; the key is resolved against the live account.
type PersonalItem struct {
	UID, Component, Skeleton string
	Sealed                   []byte
	// Feed is set by the client only for a subscribed collection: there alone a feed's base,
	// sealed by the server's refresh under a worker key wrapped to the collection (EE15), is
	// opened, as read-only content of source "feed". WorkerKeys are the wraps the server served.
	Feed       bool        `json:"feed"`
	WorkerKeys []WorkerKey `json:"worker_keys"`
	// Zone is the viewer's IANA zone, in which a time without a zone is read, as ExpandSkeleton
	// lays it out. Without one that is UTC.
	Zone string `json:"zone"`
}

// viewer is Zone, or UTC when it names none.
func (item PersonalItem) viewer() *time.Location {
	if loc, err := time.LoadLocation(item.Zone); err == nil && item.Zone != "Local" {
		return loc
	}
	return time.UTC
}

// MaxWorkerKeys bounds the wraps served with one item, as the web page does before it calls in
// (web/src/personalItems.ts).
const MaxWorkerKeys = 16

// MaxObjectInput bounds one object as the server serves it. That can be much larger than the write
// it came from: the server's JSON spells a "<" as six bytes. The skeleton and its UID are each at
// most calendar.MaxObjectSize before that, the sealed parts came in a write of at most 2 MiB
// (internal/api e2eeMaxBody), and the rest is worker-key wraps and short fields.
const MaxObjectInput = 6*2*calendar.MaxObjectSize + 2<<20 + 256<<10

// maxCollections bounds the cached collection keys.
const maxCollections = 32

// WorkerKey is one served wrap of a worker key to the collection key.
type WorkerKey struct {
	ID         string `json:"id"`
	KeyVersion uint64 `json:"key_version"`
	Wrapped    []byte `json:"wrapped"`
}

// feedSource is the trust of a subscribed calendar's content: never the holder's.
const feedSource = skeleton.Source("feed")

// workerWrap finds worker key id's wrap for key version v among those served with the item.
func (item PersonalItem) workerWrap(v uint64) func(id string) ([]byte, error) {
	return func(id string) ([]byte, error) {
		for _, w := range item.WorkerKeys {
			if w.ID == id && w.KeyVersion == v {
				return w.Wrapped, nil
			}
		}
		return nil, contentkey.ErrOpen
	}
}

// ItemInputs opens the collection and item a read or edit names (JSON CollectionSnapshot and
// PersonalItem). The collection is cached by the exact snapshot bytes; use it before the next
// call on the account, which may wipe it.
func (a *UnlockedAccount) ItemInputs(snapshot, raw []byte) (*Collection, PersonalItem, error) {
	var row CollectionSnapshot
	if json.Unmarshal(snapshot, &row) != nil {
		return nil, PersonalItem{}, errInput
	}
	item, err := ParseItem(raw)
	if err != nil {
		return nil, item, err
	}
	h := sha256.Sum256(snapshot)
	c := a.Collections[h]
	if c == nil || a.Account == "" {
		if c, err = a.OpenCollection(row); err != nil {
			return nil, item, err
		}
		if len(a.Collections) >= maxCollections {
			a.dropCollections()
		}
		if a.Collections == nil {
			a.Collections = map[[32]byte]*Collection{}
		}
		a.Collections[h] = c
	}
	return c, item, nil
}

// ParseItem decodes one served item (JSON PersonalItem).
func ParseItem(raw []byte) (PersonalItem, error) {
	var item PersonalItem
	if json.Unmarshal(raw, &item) != nil || item.UID == "" || len(item.WorkerKeys) > MaxWorkerKeys ||
		(item.Component != ical.CompEvent && item.Component != ical.CompToDo) {
		return item, errInput
	}
	return item, nil
}

// master is the item's own component. An event may be only changed occurrences without their
// series (somebody was invited to those alone): then it is the first of them.
func master(raw []byte, item PersonalItem) (*ical.Component, error) {
	cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
	if err != nil {
		return nil, err
	}
	var occurrence *ical.Component
	for _, c := range cal.Children {
		id, _ := c.Props.Text(ical.PropUID)
		if c.Name != item.Component || id != item.UID {
			continue
		}
		if c.Props.Get(ical.PropRecurrenceID) == nil {
			return c, nil
		}
		if occurrence == nil && c.Name == ical.CompEvent {
			occurrence = c
		}
	}
	if occurrence == nil {
		return nil, errInput
	}
	return occurrence, nil
}

// OpenedItem is an item's opened layers and their merge. Clear it once used.
type OpenedItem struct {
	Layers  []skeleton.LayerV2
	Merged  skeleton.Merged
	Master  *ical.Component // see master: maybe a changed occurrence without its series
	LastSeq uint64
}

// Clear zeroes the opened plaintext.
func (o *OpenedItem) Clear() {
	for _, layer := range o.Layers {
		clear(layer.Plaintext)
	}
	clear(o.Merged.ICal)
}

// HolderOnly reports whether every item came from the holder's own writes: only those are
// edited here, so an invitation's organizer-sourced items never change trust silently.
func (o *OpenedItem) HolderOnly() bool {
	for _, src := range o.Merged.Trust {
		if src != skeleton.Holder {
			return false
		}
	}
	return true
}

// OpenItem opens every part of an item with the collection's key and merges them.
func (c *Collection) OpenItem(item PersonalItem) (*OpenedItem, error) {
	// The client marks a subscribed collection's items; the holder's sealed marker must agree.
	item.Feed = item.Feed && c.Feed()
	parts, err := contentkey.DecodePartsV2(item.Sealed)
	if err != nil || len(parts) == 0 {
		return nil, errInput
	}
	o := &OpenedItem{}
	seen := make(map[uint64]bool, len(parts))
	ok := false
	defer func() {
		if !ok {
			o.Clear()
		}
	}()
	for _, p := range parts {
		// A feed object is exactly one worker-sealed base, and only in a subscribed collection.
		feed := p.Ref == contentkey.RefWorker && item.Feed && len(parts) == 1 && p.Kind == contentkey.PartBase && p.Provenance == "feed"
		if (p.Ref != contentkey.RefCalendar || p.Provenance != "client") && !feed || p.Seq == 0 || seen[p.Seq] {
			return nil, errInput
		}
		seen[p.Seq] = true
		o.LastSeq = max(o.LastSeq, p.Seq)
		plain, err := c.Key.OpenV2(c.Org, p, item.UID, item.workerWrap(p.KeyVersion))
		if err != nil {
			return nil, err
		}
		layer := skeleton.LayerV2{Layer: skeleton.Layer{Base: p.Kind == contentkey.PartBase, KeepAlarms: p.KeepAlarms, Seq: p.Seq, Plaintext: plain}}
		if feed {
			layer.Source = feedSource
		}
		if p.Kind == contentkey.PartPatch {
			layer.Source = skeleton.Holder
			ops, err := skeleton.DecodePatchV2(plain)
			if err != nil || skeleton.Label(ops) != p.Label {
				clear(plain)
				return nil, errInput
			}
		}
		o.Layers = append(o.Layers, layer)
	}
	m, err := skeleton.MergeV2([]byte(item.Skeleton), o.Layers, nil)
	if err != nil || len(m.Flags) != 0 {
		clear(m.ICal)
		return nil, errInput
	}
	// Times come from the readable skeleton: show them only where the sealed base agrees.
	if !sameTimes(item.Skeleton, o.Layers) {
		clear(m.ICal)
		return nil, errInput
	}
	top, err := master(m.ICal, item)
	if err != nil {
		clear(m.ICal)
		return nil, err
	}
	o.Merged, o.Master = m, top
	ok = true
	return o, nil
}

// sameTimes checks the skeleton against the newest base among layers.
func sameTimes(skel string, layers []skeleton.LayerV2) bool {
	var newest *skeleton.LayerV2
	for i := range layers {
		if layers[i].Base && (newest == nil || layers[i].Seq > newest.Seq) {
			newest = &layers[i]
		}
	}
	if newest == nil {
		return false
	}
	b, err := skeleton.DecodeBase(newest.Plaintext)
	if err != nil {
		return false
	}
	// b.ICal shares the layer's plaintext, which the caller clears.
	return skeleton.SameTimesV2([]byte(skel), b.ICal)
}

// overrideTexts is each changed occurrence's own text and, where they read, its own times
// and the end the series gave it (was_end). A time without a zone is read in viewer.
func overrideTexts(raw []byte, uid string, viewer *time.Location) map[string]any {
	cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
	if err != nil {
		return nil
	}
	out := map[string]any{}
	for _, c := range cal.Children {
		id, _ := c.Props.Text(ical.PropUID)
		key, ok := calendar.OccurrenceKey(cal, c.Props.Get(ical.PropRecurrenceID))
		if c.Name != ical.CompEvent || id != uid || !ok {
			continue
		}
		title, _ := c.Props.Text(ical.PropSummary)
		notes, _ := c.Props.Text(ical.PropDescription)
		location, _ := c.Props.Text(ical.PropLocation)
		own := map[string]any{"title": title, "notes": notes, "location": location}
		if start, end, allDay, err := calendar.SeriesTimes(c, viewer); err == nil {
			p := c.Props.Get(ical.PropDateTimeStart)
			zone := p.Params.Get(ical.ParamTimezoneID)
			own["start"], own["end"], own["all_day"], own["zone"] = viewTime(start, allDay), viewTime(end, allDay), allDay, zone
			own["floating"] = !allDay && zone == "" && !strings.HasSuffix(p.Value, "Z")
		}
		if end, ok := calendar.OriginalEnd(cal, key, viewer); ok {
			own["was_end"] = viewTime(end, len(key) == len("20060102"))
		}
		out[key] = own
	}
	return out
}

// ReadPersonalItem opens one item of a served collection and returns ReadItem's view.
func (a *UnlockedAccount) ReadPersonalItem(snapshot, raw []byte) (map[string]any, error) {
	c, item, err := a.ItemInputs(snapshot, raw)
	if err != nil {
		return nil, err
	}
	return c.ReadItem(item)
}

// ReadItem opens an item and returns what a client shows and its editor needs, as plain maps,
// slices and values both adapters can pass on.
func (c *Collection) ReadItem(item PersonalItem) (map[string]any, error) {
	opened, err := c.OpenItem(item)
	if err != nil {
		return nil, err
	}
	defer opened.Clear()
	top := opened.Master
	view := itemView(item, top, opened.Merged.ICal, opened.HolderOnly())
	if item.Component == ical.CompEvent {
		if m, err := c.meeting(opened); err != nil {
			return nil, err
		} else if m != nil {
			view["meeting"] = m
		}
	}
	return view, nil
}

// itemView is what a client shows of item's component top, one of object's.
func itemView(item PersonalItem, top *ical.Component, object []byte, editable bool) map[string]any {
	title, _ := top.Props.Text(ical.PropSummary)
	notes, _ := top.Props.Text(ical.PropDescription)
	date := ""
	prop := ical.PropDateTimeStart
	if item.Component == ical.CompToDo {
		prop = ical.PropDue
	}
	if p := top.Props.Get(prop); p != nil {
		date = p.Value
		if t, err := p.DateTime(time.UTC); err == nil {
			if len(p.Value) == 8 {
				date = t.Format(time.DateOnly)
			} else if strings.HasSuffix(p.Value, "Z") {
				date = t.UTC().Format(time.RFC3339)
			}
		}
	}
	view := map[string]any{"title": title, "notes": notes, "date": date}
	// An imported item's import key, sealed with it, finds it again when the same item is imported.
	if key, _ := top.Props.Text(ImportKeyProp); key != "" {
		view["import_key"] = key
	}
	if item.Component == ical.CompToDo {
		// What the Tasks page needs, read by the Tasks API's own rules.
		view["task"] = taskView(object, item.viewer())
		view["editable"] = editable
	}
	if item.Component == ical.CompEvent {
		// What the event form needs: the series' own times, rule and zone.
		view["location"], _ = top.Props.Text(ical.PropLocation)
		view["editable"] = editable
		repeat := calendar.RepeatOf(top)
		days := []any{}
		for _, d := range repeat.Weekdays {
			days = append(days, weekdayCodes[d])
		}
		view["repeat"] = map[string]any{"freq": repeat.Freq, "weekdays": days}
		if rule := top.Props.Get(ical.PropRecurrenceRule); rule != nil && len(top.Props[ical.PropAttendee]) > 0 {
			// Somebody who is asked about all dates at once is told which: the rule, and when the last one ends.
			view["rule"] = rule.Value
			if end, ok := calendar.LastEnd(top, item.viewer()); ok {
				view["last_end"] = viewTime(end, len(date) == len(time.DateOnly))
			}
		}
		if p := top.Props.Get(ical.PropDateTimeStart); p != nil {
			view["zone"] = p.Params.Get(ical.ParamTimezoneID)
		}
		// Each changed occurrence's own text and times, by occurrence key (calendar.OccurrenceKey), so the
		// form shows and keeps it rather than the series' text.
		if overrides := overrideTexts(object, item.UID, item.viewer()); len(overrides) > 0 {
			view["overrides"] = overrides
		}
		if start, end, allDay, err := calendar.SeriesTimes(top, item.viewer()); err == nil {
			view["series_start"], view["series_end"], view["all_day"] = viewTime(start, allDay), viewTime(end, allDay), allDay
		}
		// Only changed occurrences, without their series: each is edited and deleted for itself.
		view["alone"] = top.Props.Get(ical.PropRecurrenceID) != nil
	}
	return view
}

var weekdayCodes = []string{"SU", "MO", "TU", "WE", "TH", "FR", "SA"}

// viewTime is a view's form of a time: a date for a whole day, else the instant in UTC.
func viewTime(t time.Time, allDay bool) string {
	if allDay {
		return t.Format(time.DateOnly)
	}
	return t.UTC().Format(time.RFC3339)
}

func formatMoment(m *tasks.Moment) string {
	if m == nil {
		return ""
	}
	return viewTime(m.T, m.AllDay)
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// taskView is the Tasks page's task, as the Tasks API answers it for a viewer (times in UTC).
func taskView(raw []byte, viewer *time.Location) map[string]any {
	cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
	if err != nil {
		return nil
	}
	t, err := tasks.Read(cal, viewer)
	if err != nil {
		return nil
	}
	reminders := []any{}
	for _, r := range t.Reminders {
		if r.At.IsZero() {
			reminders = append(reminders, map[string]any{"before_min": int(r.Before / time.Minute)})
		} else {
			reminders = append(reminders, map[string]any{"at": formatTime(r.At)})
		}
	}
	tags := []any{}
	for _, tag := range t.Tags {
		tags = append(tags, tag)
	}
	return map[string]any{
		"status": t.Status, "completed_at": formatTime(t.CompletedAt), "percent": t.Percent, "priority": t.Priority,
		"due": formatMoment(t.Due), "start": formatMoment(t.Start), "duration_min": int(t.Duration / time.Minute),
		"estimate_min": int(t.Estimate / time.Minute), "tags": tags, "parent": t.Parent, "rrule": t.RRule,
		"repeat_from_completion": t.FromCompletion, "habit": t.Habit, "reminders": reminders,
		"created": formatTime(t.Created), "modified": formatTime(t.Modified),
	}
}

// ImportKeyProp holds an imported .ics item's import key inside its sealed content.
const ImportKeyProp = "X-KYCALENDAR-IMPORT-KEY"

// ExportItem opens an item and returns it as the plain iCalendar file an export holds: everything
// in it but the import key, which only this app reads. A mark (itip.Mark) is no event, and gives nothing.
// The caller clears it.
func (c *Collection) ExportItem(item PersonalItem) ([]byte, error) {
	opened, err := c.OpenItem(item)
	if err != nil {
		return nil, err
	}
	defer opened.Clear()
	if cal, err := decodeCalendar(opened.Merged.ICal); err != nil {
		return nil, err
	} else if itip.Mark(cal) {
		return nil, nil
	}
	if !bytes.Contains(opened.Merged.ICal, []byte(ImportKeyProp)) {
		return bytes.Clone(opened.Merged.ICal), nil
	}
	cal, err := decodeCalendar(opened.Merged.ICal)
	if err != nil {
		return nil, err
	}
	for _, comp := range cal.Children {
		comp.Props.Del(ImportKeyProp)
	}
	var b bytes.Buffer
	if err := ical.NewEncoder(&b).Encode(cal); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
