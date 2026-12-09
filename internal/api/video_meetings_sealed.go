package api

import (
	"bytes"
	"context"
	"log"
	"strings"

	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// roomProp is the room link's readable marker on a sealed event (EE3, EE15): the meetings sync
// compares it without opening anything.
const roomProp = "X-KY-ROOM"

// writeSealedMeetingLink puts url into a sealed event as EE15 describes: a conference patch, a
// part with provenance meeting under a fresh worker key wrapped to the calendar's newest key
// version, and the X-KY-ROOM marker on the skeleton. The event's own parts are kept as they are;
// an older room-link part is replaced. "" removes the room-link part and the marker and adds
// nothing.
func (s *Server) writeSealedMeetingLink(ctx context.Context, owner *store.User, c *store.Calendar, o *store.CalendarObject, cal *ical.Calendar, url string) {
	fail := func(what string, err error) {
		log.Printf("[KYMESSAGES] meeting %s: writing the link into its sealed event failed: %s: %v", o.Name, what, err)
	}
	if master, _ := calendar.Master(cal); master == nil || roomOf(master) == url {
		return
	}
	org, version, pub, err := s.store.Calendars().SubscriptionSealTarget(ctx, c.ID)
	if err != nil || org != store.OrgOf(owner) || version == 0 || version > 1<<31 {
		fail("seal target", err)
		return
	}
	parts, err := contentkey.DecodePartsV2(o.Sealed)
	if err != nil {
		fail("parts", err)
		return
	}
	ops := []skeleton.Op{{Op: "conference", URL: url}}
	label := skeleton.Label(ops)
	var kept []contentkey.PartV2
	var seq uint64
	for _, p := range parts {
		seq = max(seq, p.Seq)
		if p.Kind == contentkey.PartPatch && p.Provenance == "meeting" && p.Label == label {
			continue // the newer room link replaces it, or the link is gone
		}
		kept = append(kept, p)
	}
	var worker *store.WorkerWrap
	if url != "" {
		patch, err := skeleton.EncodePatchV2(ops)
		if err != nil {
			fail("patch", err)
			return
		}
		wk, err := contentkey.NewWorkerKey()
		if err != nil {
			fail("worker key", err)
			return
		}
		wrap, err := wk.WrapForV2(string(org), c.ID, uint32(version), pub)
		if err != nil {
			fail("wrap", err)
			return
		}
		part, err := wk.SealV2(string(org), contentkey.PartV2{Kind: contentkey.PartPatch, Seq: seq + 1, Provenance: "meeting", Label: label},
			c.ID, uint32(version), o.UID, patch)
		if err != nil {
			fail("seal", err)
			return
		}
		kept = append(kept, part)
		worker = &store.WorkerWrap{ID: wk.ID, Version: version, Wrapped: wrap}
	}
	sealed, err := contentkey.EncodePartsV2(kept)
	if err != nil {
		fail("encode", err)
		return
	}
	for _, ev := range cal.Children {
		if ev.Name == ical.CompEvent {
			ev.Props.Del(roomProp)
			if url != "" {
				p := ical.NewProp(roomProp)
				p.Value = url
				ev.Props.Set(p)
			}
		}
	}
	var raw bytes.Buffer
	if err := ical.NewEncoder(&raw).Encode(cal); err != nil {
		fail("skeleton", err)
		return
	}
	no := *o
	no.Data, no.Sealed, no.WriterID, no.Meeting, no.WorkerKey = raw.Bytes(), sealed, owner.ID, nil, worker
	if _, err := s.store.E2EE().PutSealedObject(ctx, org, &no, o.ETag, false, nil, s.objectLimits()); err != nil {
		fail("write", err)
	}
}

// roomOf is the X-KY-ROOM marker of a sealed event's component.
func roomOf(ev *ical.Component) string {
	p := ev.Props.Get(roomProp)
	if p == nil {
		return ""
	}
	return strings.TrimSpace(p.Value)
}
