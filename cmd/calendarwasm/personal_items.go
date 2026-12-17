//go:build js && wasm

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
)

// The browser passes only signed collection records and encrypted object state.
// Resolve the key against the live account for every operation.
type personalItem struct {
	UID, Component, Skeleton string
	Sealed                   []byte
	// Feed is set by the browser only for a subscribed collection: there alone a feed's base,
	// sealed by the server's refresh under a worker key wrapped to the collection (EE15), is
	// opened, as read-only content of source "feed". WorkerKeys are the wraps the server served.
	Feed       bool            `json:"feed"`
	WorkerKeys []workerKeyWire `json:"worker_keys"`
}

type workerKeyWire struct {
	ID         string `json:"id"`
	KeyVersion uint64 `json:"key_version"`
	Wrapped    []byte `json:"wrapped"`
}

// feedSource is the trust of a subscribed calendar's content: never the holder's.
const feedSource = skeleton.Source("feed")

// workerWrap finds worker key id's wrap for key version v among those served with the item.
func (item personalItem) workerWrap(v uint64) func(id string) ([]byte, error) {
	return func(id string) ([]byte, error) {
		for _, w := range item.WorkerKeys {
			if w.ID == id && w.KeyVersion == v {
				return w.Wrapped, nil
			}
		}
		return nil, contentkey.ErrOpen
	}
}

type itemDraft struct {
	Title, Notes, Start, End string
}

// escapedLen is a text value's size as an edit patch carries it: iCalendar-escaped, where
// comma, semicolon, backslash and newline each take two bytes.
func escapedLen(text string) int {
	p := ical.NewProp(ical.PropDescription)
	p.SetText(text)
	return len(p.Value)
}

func personalInputs(in [][]byte) (*contentkey.CalendarKey, personalItem, error) {
	var snapshot personalSnapshot
	var item personalItem
	if json.Unmarshal(in[0], &snapshot) != nil || json.Unmarshal(in[1], &item) != nil || item.UID == "" ||
		(item.Component != ical.CompEvent && item.Component != ical.CompToDo) {
		return nil, item, errInput
	}
	a := &activeAccount
	h := sha256.Sum256(in[0])
	key := a.collectionKeys[h]
	if key == nil || a.account == "" {
		var err error
		if key, err = snapshot.key(); err != nil {
			return nil, item, err
		}
		if a.collectionKeys == nil || len(a.collectionKeys) >= 32 {
			a.collectionKeys = map[[32]byte]*contentkey.CalendarKey{}
		}
		a.collectionKeys[h] = key
	}
	// The browser marks a subscribed collection's items; the holder's sealed marker must agree.
	item.Feed = item.Feed && feedCollection(key, snapshot.Metadata)
	return key, item, nil
}

func master(raw []byte, item personalItem) (*ical.Component, error) {
	cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
	if err != nil {
		return nil, err
	}
	for _, c := range cal.Children {
		id, _ := c.Props.Text(ical.PropUID)
		if c.Name == item.Component && id == item.UID && c.Props.Get(ical.PropRecurrenceID) == nil {
			return c, nil
		}
	}
	return nil, errInput
}

type openedItem struct {
	layers  []skeleton.LayerV2
	merged  skeleton.Merged
	master  *ical.Component
	lastSeq uint64
}

func (o *openedItem) clear() {
	for _, layer := range o.layers {
		clear(layer.Plaintext)
	}
	clear(o.merged.ICal)
}

// holderOnly reports whether every item came from the holder's own writes: only those are
// edited here, so an invitation's organizer-sourced items never change trust silently.
func (o *openedItem) holderOnly() bool {
	for _, src := range o.merged.Trust {
		if src != skeleton.Holder {
			return false
		}
	}
	return true
}

func openPersonalItem(key *contentkey.CalendarKey, item personalItem) (*openedItem, error) {
	parts, err := contentkey.DecodePartsV2(item.Sealed)
	if err != nil || len(parts) == 0 {
		return nil, errInput
	}
	o := &openedItem{}
	seen := make(map[uint64]bool, len(parts))
	ok := false
	defer func() {
		if !ok {
			o.clear()
		}
	}()
	for _, p := range parts {
		// A feed object is exactly one worker-sealed base, and only in a subscribed collection.
		feed := p.Ref == contentkey.RefWorker && item.Feed && len(parts) == 1 && p.Kind == contentkey.PartBase && p.Provenance == "feed"
		if (p.Ref != contentkey.RefCalendar || p.Provenance != "client") && !feed || p.Seq == 0 || seen[p.Seq] {
			return nil, errInput
		}
		seen[p.Seq] = true
		o.lastSeq = max(o.lastSeq, p.Seq)
		plain, err := key.OpenV2(activeAccount.org, p, item.UID, item.workerWrap(p.KeyVersion))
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
		o.layers = append(o.layers, layer)
	}
	m, err := skeleton.MergeV2([]byte(item.Skeleton), o.layers, nil)
	if err != nil || len(m.Flags) != 0 {
		clear(m.ICal)
		return nil, errInput
	}
	// Times come from the readable skeleton: show them only where the sealed base agrees.
	if !sameTimes(item.Skeleton, o.layers) {
		clear(m.ICal)
		return nil, errInput
	}
	top, err := master(m.ICal, item)
	if err != nil {
		clear(m.ICal)
		return nil, err
	}
	o.merged, o.master = m, top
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

func overrideTexts(raw []byte, uid string) map[string]any {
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
		out[key] = map[string]any{"title": title, "notes": notes, "location": location}
	}
	return out
}

func readPersonalItem(in [][]byte) (any, error) {
	key, item, err := personalInputs(in)
	if err != nil {
		return nil, err
	}
	opened, err := openPersonalItem(key, item)
	if err != nil {
		return nil, err
	}
	defer opened.clear()
	c := opened.master
	title, _ := c.Props.Text(ical.PropSummary)
	notes, _ := c.Props.Text(ical.PropDescription)
	date := ""
	prop := ical.PropDateTimeStart
	if item.Component == ical.CompToDo {
		prop = ical.PropDue
	}
	if p := c.Props.Get(prop); p != nil {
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
	if key, _ := c.Props.Text(importKeyProp); key != "" {
		view["import_key"] = key
	}
	if item.Component == ical.CompToDo {
		// What the Tasks page needs, read by the Tasks API's own rules.
		view["task"] = taskView(opened.merged.ICal)
		view["editable"] = opened.holderOnly()
	}
	if item.Component == ical.CompEvent {
		// What the event form needs: the series' own times, rule and zone.
		view["location"], _ = c.Props.Text(ical.PropLocation)
		view["editable"] = opened.holderOnly()
		repeat := calendar.RepeatOf(c)
		days := []any{}
		for _, d := range repeat.Weekdays {
			days = append(days, weekdayCodes[d])
		}
		view["repeat"] = map[string]any{"freq": repeat.Freq, "weekdays": days}
		if p := c.Props.Get(ical.PropDateTimeStart); p != nil {
			view["zone"] = p.Params.Get(ical.ParamTimezoneID)
		}
		// Each changed occurrence's own text, by occurrence key (calendar.OccurrenceKey), so the
		// form shows and keeps it rather than the series' text.
		if overrides := overrideTexts(opened.merged.ICal, item.UID); len(overrides) > 0 {
			view["overrides"] = overrides
		}
		if start, end, allDay, err := calendar.SeriesTimes(c, time.UTC); err == nil {
			layout := time.RFC3339
			if allDay {
				layout = time.DateOnly
			}
			view["series_start"], view["series_end"], view["all_day"] = start.Format(layout), end.Format(layout), allDay
		}
	}
	return view, nil
}

var weekdayCodes = []string{"SU", "MO", "TU", "WE", "TH", "FR", "SA"}

func newPersonalItem(item personalItem, draft itemDraft) (string, []byte, error) {
	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropVersion, "2.0")
	cal.Props.SetText(ical.PropProductID, "-//KyCalendar//Calendar//EN")
	c := ical.NewComponent(item.Component)
	c.Props.SetText(ical.PropUID, item.UID)
	c.Props.SetDateTime(ical.PropDateTimeStamp, time.Now().UTC())
	c.Props.SetText(ical.PropSummary, draft.Title)
	c.Props.SetText(ical.PropDescription, draft.Notes)
	if item.Component == ical.CompEvent {
		start, err := time.Parse(time.RFC3339, draft.Start)
		end, endErr := time.Parse(time.RFC3339, draft.End)
		if err != nil || endErr != nil || !end.After(start) {
			return "", nil, errInput
		}
		c.Props.SetDateTime(ical.PropDateTimeStart, start.UTC())
		c.Props.SetDateTime(ical.PropDateTimeEnd, end.UTC())
	} else if draft.Start != "" {
		due, err := time.Parse(time.DateOnly, draft.Start)
		if err != nil {
			return "", nil, err
		}
		c.Props.SetDate(ical.PropDue, due)
	}
	cal.Children = append(cal.Children, c)
	var b bytes.Buffer
	if err := ical.NewEncoder(&b).Encode(cal); err != nil {
		return "", nil, err
	}
	sk, base, err := skeleton.SplitV2(b.Bytes(), skeleton.Holder)
	if err != nil {
		return "", nil, err
	}
	plain, err := skeleton.EncodeBase(base, 0)
	return string(sk), plain, err
}

func writePersonalItem(in [][]byte) (any, error) {
	key, item, err := personalInputs(in)
	if err != nil {
		return nil, err
	}
	var draft itemDraft
	if json.Unmarshal(in[2], &draft) != nil || strings.TrimSpace(draft.Title) == "" || strings.ContainsAny(draft.Title+draft.Notes, "\r\x00") ||
		// An edit travels as a patch, whose values are bounded; refuse at create too so every item stays editable.
		escapedLen(draft.Title) > skeleton.MaxPatchValue || escapedLen(draft.Notes) > skeleton.MaxPatchValue {
		return nil, errInput
	}
	var plain []byte
	part := contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}
	if len(item.Sealed) == 0 && item.Skeleton == "" {
		item.Skeleton, plain, err = newPersonalItem(item, draft)
	} else {
		opened, err := openPersonalItem(key, item)
		if err != nil {
			return nil, err
		}
		defer opened.clear()
		var ops []skeleton.Op
		for _, v := range []struct{ name, text string }{{ical.PropSummary, draft.Title}, {ical.PropDescription, draft.Notes}} {
			prop := ical.NewProp(v.name)
			prop.SetText(v.text)
			ops = append(ops, skeleton.Op{Op: "set", Component: item.Component, Property: v.name, Values: []skeleton.PropValue{{Value: prop.Value}}})
		}
		part.Seq = opened.lastSeq + 1
		if part.Seq == 0 {
			return nil, errInput
		}
		patch, err := skeleton.EncodePatchV2(ops)
		if err != nil {
			return nil, err
		}
		defer clear(patch)
		layers := append(opened.layers, skeleton.LayerV2{Layer: skeleton.Layer{Seq: part.Seq, Plaintext: patch}, Source: skeleton.Holder})
		sk, folded, merged, err := skeleton.FoldV2([]byte(item.Skeleton), layers, nil, 0)
		if err != nil || len(merged.Flags) != 0 {
			return nil, errInput
		}
		clear(merged.ICal)
		item.Skeleton, plain = string(sk), folded
	}
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	part, err = key.SealV2(activeAccount.org, part, item.UID, plain)
	if err != nil {
		return nil, err
	}
	wire, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	if err != nil {
		return nil, err
	}
	return map[string]any{"skeleton": item.Skeleton, "sealed": copyOut(wire)}, nil
}
