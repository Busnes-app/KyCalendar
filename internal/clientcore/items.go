package clientcore

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/Busnes-app/kycalendar/internal/booking"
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
	// opened, as read-only content of source "feed". WorkerKeys are the wraps the server served,
	// for a feed's base, a booking or a meeting's link (workerSource).
	Feed       bool        `json:"feed"`
	WorkerKeys []WorkerKey `json:"worker_keys"`
	// Zone is the viewer's IANA zone, in which a time without a zone is read, as ExpandSkeleton
	// lays it out. Without one that is UTC.
	Zone string `json:"zone"`
	// Late are the parts LateParts found in Sealed. They read, and never as the holder's.
	Late []int `json:"late"`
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

// The trust of content that no holder sealed, and of content under a key version nobody with the
// authority vouches for (doubtedSource): never the holder's.
const (
	feedSource    = skeleton.Source("feed")
	bookingSource = skeleton.Source("booking")
	meetingSource = skeleton.Source("meeting")
	doubtedSource = skeleton.Source("mail") // as OpenedItem.Source: nobody who can be named
)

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
	item, err := ParseItem(raw)
	if err != nil {
		return nil, item, err
	}
	h := sha256.Sum256(snapshot)
	c := a.Collections[h]
	if c == nil || a.Account == "" {
		var row CollectionSnapshot
		if json.Unmarshal(snapshot, &row) != nil {
			return nil, item, errInput
		}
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
	Origin  Origin
}

// Origin says where an item, or a part of it, came from when that isn't its holder. A client shows
// it with the item and in an export's page: what is written there is nobody's word here.
type Origin struct {
	// Booked: a visitor of the member's booking page wrote it.
	Booked bool
	// Room: the server added the link of a meeting's room.
	Room bool
	// Ended: written or changed with a key that people whose access had ended may have. Not by whom.
	Ended bool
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

// workerSource is where the content of part p came from if p is one of the parts somebody without
// the calendar's key may write (EE15), and "" if it isn't. Anybody with the calendar's public key
// could have sealed it, the server included, so it reads as that source and never as the holder's.
//   - In a subscribed collection: the feed's base, alone.
//   - Elsewhere: a booking page's base, the item's first part, and the link of a meeting's room,
//     one patch of that one operation. Nothing under the calendar's key may stand beside a
//     booking's base: a base the server puts there never hides the holder's, nor takes a
//     change of the holder's for its own.
func workerSource(p contentkey.PartV2, parts []contentkey.PartV2, item PersonalItem) skeleton.Source {
	if p.Ref != contentkey.RefWorker {
		return ""
	}
	bases, holders := 0, false
	for _, q := range parts {
		if q.Kind == contentkey.PartBase {
			bases++
		}
		holders = holders || q.Ref == contentkey.RefCalendar
	}
	switch {
	case item.Feed:
		if p.Kind == contentkey.PartBase && p.Provenance == "feed" && len(parts) == 1 {
			return feedSource
		}
	case item.Component != ical.CompEvent:
	case p.Kind == contentkey.PartBase && p.Provenance == "booking" && p.Seq == 1 && !p.KeepAlarms && bases == 1 && !holders:
		return bookingSource
	case p.Kind == contentkey.PartPatch && p.Provenance == "meeting" && p.Label == skeleton.Label(meetingLink):
		return meetingSource
	}
	return ""
}

// meetingLink is the only operation the server adds to an event: the link of its room.
var meetingLink = []skeleton.Op{{Op: "conference"}}

// roomLink admits the link of a meeting's room: absolute https, with a host and without
// credentials, in visible characters only. Anybody with the calendar's public key can seal
// one, and it is shown and exported as a line of the event's own text.
func roomLink(link string) bool {
	if strings.ContainsFunc(link, func(r rune) bool { return r == ' ' || !unicode.IsPrint(r) }) {
		return false
	}
	u, err := url.Parse(link)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

// oneHand reports whether the item's parts can be one holder's: in the order they were added the key
// version never goes down, and none that is not the holder's word (doubted) stands beside one that is.
// Otherwise somebody whose access ended could add to an entry, or change it, in the holder's name.
// Parts under worker keys are nobody's word anyway, and only keep the order.
func oneHand(parts []contentkey.PartV2, doubted func(place int) bool) bool {
	order := make([]int, len(parts))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(parts[a].Seq, parts[b].Seq) })
	version, words := uint64(0), map[bool]bool{}
	for _, i := range order {
		if parts[i].KeyVersion < version {
			return false
		}
		version = parts[i].KeyVersion
		if parts[i].Ref == contentkey.RefCalendar {
			words[doubted(i)] = true
		}
	}
	return len(words) < 2
}

// LateParts are the parts (by their place in Sealed) of the item in raw that are new under a key this client
// knew to be replaced: somebody who only has the old key could have made them, and the server takes none. raw is
// JSON: Sealed, the parts as served now; Before, as served at the last reading of the item (empty if it
// wasn't there), and Late, those of them that were late; Newest, the newest key version the client knew at
// its last reading of the calendar. A first reading has nothing to go by, and calls nothing late.
func LateParts(raw []byte) ([]int, error) {
	var in struct {
		Sealed, Before []byte
		Late           []int
		Newest         uint64
	}
	if json.Unmarshal(raw, &in) != nil {
		return nil, errInput
	}
	parts, err := contentkey.DecodePartsV2(in.Sealed)
	if err != nil {
		return nil, errInput
	}
	before, err := contentkey.DecodePartsV2(in.Before)
	if err != nil {
		before = nil
	}
	var late []int
	for i, p := range parts {
		was := slices.IndexFunc(before, func(q contentkey.PartV2) bool { return reflect.DeepEqual(p, q) })
		if was >= 0 && slices.Contains(in.Late, was) || was < 0 && p.Ref == contentkey.RefCalendar && p.KeyVersion < in.Newest {
			late = append(late, i)
		}
	}
	return late, nil
}

// OpenItem opens every part of an item with the key version it names and merges them.
func (c *Collection) OpenItem(item PersonalItem) (*OpenedItem, error) {
	// The client marks a subscribed collection's items; the holder's sealed marker must agree.
	item.Feed = item.Feed && c.Feed()
	parts, err := contentkey.DecodePartsV2(item.Sealed)
	if err != nil || len(parts) == 0 {
		return nil, errInput
	}
	doubted := func(i int) bool { return c.doubted[parts[i].KeyVersion] || slices.Contains(item.Late, i) }
	if !oneHand(parts, doubted) {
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
	for i, p := range parts {
		worker := workerSource(p, parts, item)
		if (p.Ref != contentkey.RefCalendar || p.Provenance != "client") && worker == "" || p.Seq == 0 || seen[p.Seq] {
			return nil, errInput
		}
		seen[p.Seq] = true
		o.LastSeq = max(o.LastSeq, p.Seq)
		key := c.keys[p.KeyVersion]
		if key == nil {
			return nil, contentkey.ErrOpen
		}
		plain, err := key.OpenV2(c.Org, p, item.UID, item.workerWrap(p.KeyVersion))
		if err != nil {
			return nil, err
		}
		layer := skeleton.LayerV2{Layer: skeleton.Layer{Base: p.Kind == contentkey.PartBase, KeepAlarms: p.KeepAlarms, Seq: p.Seq, Plaintext: plain}}
		if p.Kind == contentkey.PartPatch {
			layer.Source = skeleton.Holder
			ops, err := skeleton.DecodePatchV2(plain)
			if err != nil || skeleton.Label(ops) != p.Label || worker == meetingSource && !roomLink(ops[0].URL) {
				clear(plain)
				return nil, errInput
			}
		}
		if doubted(i) {
			layer.Source = doubtedSource
			o.Origin.Ended = o.Origin.Ended || worker == ""
		}
		if worker != "" {
			layer.Source = worker
			o.Origin.Booked = o.Origin.Booked || worker == bookingSource
			o.Origin.Room = o.Origin.Room || worker == meetingSource
		}
		o.Layers = append(o.Layers, layer)
	}
	m, err := skeleton.MergeV2([]byte(item.Skeleton), o.Layers, nil)
	// Scheduling notes in a base no holder vouches for are left out by the merge, and hide nothing else.
	if err != nil || slices.ContainsFunc(m.Flags, func(f skeleton.Flag) bool { return f.Kind != "untrusted-state" }) {
		clear(m.ICal)
		return nil, errInput
	}
	// Times come from the readable skeleton: show them only where the sealed base agrees. A booking
	// that was moved keeps its base: its times were never the holder's, and only the skeleton moves.
	if !o.Origin.Booked && !sameTimes(item.Skeleton, o.Layers) {
		clear(m.ICal)
		return nil, errInput
	}
	// Whoever sealed a booking, it holds what a booking page makes and nothing more.
	if o.Origin.Booked {
		if cal, err := decodeCalendar(m.ICal); err != nil || !booking.Plain(cal, o.Origin.Room) {
			clear(m.ICal)
			return nil, errInput
		}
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
// and the end the series gave it (was_end), and whether it is cancelled. A time without a zone is read in viewer, and the text
// goes through shown.
func overrideTexts(raw []byte, uid string, viewer *time.Location, shown func(string) string) map[string]any {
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
		own := map[string]any{"title": shown(title), "notes": shown(notes), "location": shown(location)}
		if start, end, allDay, err := calendar.SeriesTimes(c, viewer); err == nil {
			p := c.Props.Get(ical.PropDateTimeStart)
			zone := p.Params.Get(ical.ParamTimezoneID)
			own["start"], own["end"], own["all_day"], own["zone"] = viewTime(start, allDay), viewTime(end, allDay), allDay, zone
			own["floating"] = !allDay && zone == "" && !strings.HasSuffix(p.Value, "Z")
		}
		if p := c.Props.Get(ical.PropStatus); p != nil && strings.EqualFold(p.Value, "CANCELLED") {
			own["cancelled"] = true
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
	if from := opened.origin(); from != nil {
		view["origin"] = from
	}
	if item.Component == ical.CompEvent {
		if m, err := c.meeting(opened); err != nil {
			return nil, err
		} else if m != nil {
			view["meeting"] = m
		}
	}
	return view, nil
}

// origin is Origin as a view shows it, nil when everything is the holder's. A booking names its
// visitor: the address the server sent the confirmation to, and the name they gave, as long as a booking
// page takes one and without the curly quotes a client may set around it.
func (o *OpenedItem) origin() map[string]any {
	if o.Origin == (Origin{}) {
		return nil
	}
	from := map[string]any{"booked": o.Origin.Booked, "room": o.Origin.Room, "ended": o.Origin.Ended}
	if o.Origin.Booked {
		organizer := ""
		if p := o.Master.Props.Get(ical.PropOrganizer); p != nil {
			organizer = skeleton.NormalizeAddress(p.Value)
		}
		for _, p := range o.Master.Props[ical.PropAttendee] {
			if a := skeleton.NormalizeAddress(p.Value); a != organizer {
				name := []rune(strings.TrimSpace(strings.Map(func(r rune) rune {
					if strings.ContainsRune("“”„‟", r) {
						return -1
					}
					return r
				}, harmless(p.Params.Get(ical.ParamCommonName)))))
				from["name"], from["email"] = string(name[:min(len(name), booking.MaxName)]), harmless(strings.TrimPrefix(a, "mailto:"))
			}
		}
	}
	return from
}

// harmless is s without the characters that change the direction of the text around them: a
// stranger's words could otherwise make a line read as something else.
func harmless(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, s)
}

// itemView is what a client shows of item's component top, one of object's. Text that isn't the
// holder's is shown as harmless leaves it; the holder's own stays as it is, for the editor.
func itemView(item PersonalItem, top *ical.Component, object []byte, editable bool) map[string]any {
	shown := harmless
	if editable {
		shown = func(s string) string { return s }
	}
	text := func(name string) string {
		s, _ := top.Props.Text(name)
		return shown(s)
	}
	title, notes := text(ical.PropSummary), text(ical.PropDescription)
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
		view["task"] = taskView(object, item.viewer(), shown)
		view["editable"] = editable
	}
	if item.Component == ical.CompEvent {
		// What the event form needs: the series' own times, rule and zone.
		view["location"] = text(ical.PropLocation)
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
				_, _, allDay, err := calendar.SeriesTimes(top, item.viewer())
				view["last_end"] = viewTime(end, err == nil && allDay)
			}
		}
		if p := top.Props.Get(ical.PropDateTimeStart); p != nil {
			// A time in UTC has no zone of its own, whatever it is labelled, and one in a zone nobody knows is UTC.
			zone := p.Params.Get(ical.ParamTimezoneID)
			if strings.HasSuffix(p.Value, "Z") {
				zone = ""
			}
			view["zone"] = zone
			if _, ok := calendar.ResolveZone(zone); zone != "" && !ok {
				view["unknown_zone"] = true
			}
		}
		// Each changed occurrence's own text and times, by occurrence key (calendar.OccurrenceKey), so the
		// form shows and keeps it rather than the series' text.
		if overrides := overrideTexts(object, item.UID, item.viewer(), shown); len(overrides) > 0 {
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

// taskView is the Tasks page's task, as the Tasks API answers it for a viewer (times in
// UTC), its tags through shown.
func taskView(raw []byte, viewer *time.Location, shown func(string) string) map[string]any {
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
		tags = append(tags, shown(tag))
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
