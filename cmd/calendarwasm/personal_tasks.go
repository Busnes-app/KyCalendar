//go:build js && wasm

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/tasks"
	"github.com/emersion/go-ical"
)

// Task writes from the web Tasks page run the Tasks API's own rules (tasks.Body, tasks.New,
// tasks.Apply) on the opened object and seal the result like an event edit. Subtasks need the
// parent checks the server makes across a list, so a hosted body never names a parent.

func taskBody(raw []byte) (tasks.Patch, error) {
	var b tasks.Body
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&b) != nil || d.Decode(&json.RawMessage{}) != io.EOF || b.Parent != nil {
		return tasks.Patch{}, errInput
	}
	return b.Patch()
}

// newPersonalTask builds a task under the caller's draft UID: in[2] is a tasks.Body with a title.
func newPersonalTask(in [][]byte) (any, error) {
	key, item, err := personalInputs(in)
	if err != nil || item.Component != ical.CompToDo || len(item.Sealed) != 0 || item.Skeleton != "" || len(item.UID) > 255 || strings.ContainsAny(item.UID, "\r\n") {
		return nil, errInput
	}
	p, err := taskBody(in[2])
	if err != nil || p.Title == nil {
		return nil, errInput
	}
	cal, err := tasks.New(item.UID, p, "", "", time.Now())
	if err != nil {
		return nil, errInput
	}
	var raw bytes.Buffer
	if err := ical.NewEncoder(&raw).Encode(cal); err != nil {
		return nil, err
	}
	defer clear(raw.Bytes())
	return sealEvent(key, item.UID, 1, raw.Bytes(), nil)
}

// editPersonalTask: in[2] is {"body": tasks.Body, "zone": the viewer's IANA zone}, the zone a
// repeating task moves on from and that date-times are written in when the body names none.
func editPersonalTask(in [][]byte) (any, error) {
	var req struct {
		Body json.RawMessage `json:"body"`
		Zone string          `json:"zone"`
	}
	if json.Unmarshal(in[2], &req) != nil || req.Zone == "Local" {
		return nil, errInput
	}
	viewer, err := time.LoadLocation(req.Zone)
	if err != nil {
		return nil, errInput
	}
	p, err := taskBody(req.Body)
	if err != nil {
		return nil, errInput
	}
	if p.Zone == nil {
		p.Zone = viewer
	}
	return editOpened(in, ical.CompToDo, func(raw []byte) ([]byte, error) {
		if calendar.LongParams(raw) {
			return nil, errInput
		}
		cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
		if err != nil {
			return nil, err
		}
		if _, err := tasks.Apply(cal, p, time.Now(), viewer); err != nil {
			return nil, err
		}
		var out bytes.Buffer
		if err := ical.NewEncoder(&out).Encode(cal); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	})
}

func formatMoment(m *tasks.Moment) string {
	if m == nil {
		return ""
	}
	if m.AllDay {
		return m.T.Format(time.DateOnly)
	}
	return m.T.UTC().Format(time.RFC3339)
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// taskView is the Tasks page's task, as the Tasks API answers it (times in UTC).
func taskView(raw []byte) map[string]any {
	cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
	if err != nil {
		return nil
	}
	t, err := tasks.Read(cal, time.UTC)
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
