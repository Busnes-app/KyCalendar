package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/emersion/go-ical"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/itip"
	"github.com/Busnes-app/kycalendar/internal/kymessages"
	"github.com/Busnes-app/kycalendar/internal/scheduling"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// Video meetings: the store marks a meeting due in every write of its event (store
// video_meetings.go); SyncMeetings brings KyMessages up to date, one meeting at a time, so a
// close always follows the PUTs before it and nothing a user saves waits on KyMessages.
const (
	meetingBatch   = 20
	meetingBackoff = time.Minute
	meetingMaxWait = time.Hour
)

// meetingNow is the worker's clock; tests move it past a backoff.
var meetingNow = time.Now

var errPeopleUnavailable = errors.New("suite people lookup unavailable")

// resolvePeople turns attendee emails into organisation people (suite contract A3, Resolve);
// unmatched addresses are absent. A variable so tests can stand in for KyIdentity.
var resolvePeople = func(ctx context.Context, dir *suitedir.Client, sub string, emails []string) ([]person, error) {
	found, err := dir.Resolve(ctx, sub, emails)
	people := make([]person, 0, len(found))
	for _, p := range found {
		people = append(people, person{Sub: p.Sub, Name: p.Name, Email: p.Email})
	}
	return people, err
}

// newMeetingID is a fresh opaque room ID, never derived from the event: 32 base64url characters.
func newMeetingID() string { return crypto.RandomBase64URL(24) }

// meetingsFor reports whether u can have video meetings: KyMessages is linked and u signed in
// through the live KyIdentity provider, so it has a subject KyMessages knows.
func (s *Server) meetingsFor(u *store.User) bool {
	p := s.signin.Load()
	return s.kymessages.Peer() != nil && u.Role == "user" && u.SSOSubject != "" && p != nil &&
		p.Kind == sso.KindKyIdentity && u.SSOIssuer == p.Binding && slices.Contains(sso.AccountProviders(p.Kind), u.SSOProvider)
}

// SyncMeetings sends due meetings to KyMessages until none is due. cmd/server calls it from
// the meetings job. It reports whether anything was due or the pass failed.
func (s *Server) SyncMeetings(ctx context.Context) (busy bool) {
	if err := s.store.Calendars().RefreshMeetings(ctx, meetingNow()); err != nil {
		log.Printf("[KYMESSAGES] refreshing guest windows failed: %s", store.Cause(err))
		busy = true
	}
	for ctx.Err() == nil {
		due, err := s.store.Calendars().DueMeetings(ctx, meetingNow(), meetingBatch)
		if err != nil {
			log.Printf("[KYMESSAGES] listing due meetings failed: %s", store.Cause(err))
			return true
		}
		for _, m := range due {
			if err := s.syncMeeting(ctx, m); err != nil {
				log.Printf("[KYMESSAGES] meeting %s: recording the result failed: %s", m.ID, store.Cause(err))
				return true
			}
		}
		if len(due) > 0 {
			busy = true
		}
		if len(due) < meetingBatch {
			return busy
		}
	}
	return busy
}

// syncMeeting makes one attempt for m and records it; only a store failure is returned.
func (s *Server) syncMeeting(ctx context.Context, m *store.VideoMeeting) error {
	owner, err := s.store.Users().GetUserByID(ctx, m.UserID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	var orgID string
	if owner != nil {
		if orgID, err = store.PeerOrg(ctx, s.store, owner); err != nil {
			return err
		}
	}
	if m.State == "closing" {
		return s.closeMeeting(ctx, m, orgID)
	}
	if owner == nil {
		return s.refuseMeeting(ctx, m, "no_account")
	}
	if owner.Status == store.AccountPaused {
		return nil // paused since DueMeetings read the row: it waits
	}
	if owner.Status != "active" || owner.Role != "user" {
		return s.closeMeeting(ctx, m, orgID)
	}
	if owner.SSOSubject == "" {
		return s.refuseMeeting(ctx, m, "no_account")
	}
	c, o, cal, err := s.meetingEvent(ctx, m)
	if err != nil {
		return err
	}
	if cal == nil || !s.drivesMeeting(ctx, owner, cal) {
		return s.closeMeeting(ctx, m, orgID)
	}
	// The creator must still be able to edit the event: access revoked on a shared calendar
	// ends the room, so nothing of the event reaches them any more.
	grants, err := s.store.Calendars().UserGrants(ctx, owner.ID)
	if err != nil {
		return err
	}
	if !access.CanEditEvents(c, access.Resolve(owner, c, grants)) {
		return s.closeMeeting(ctx, m, orgID)
	}
	who, err := s.kymUser(ctx, owner)
	if err != nil {
		return err
	}
	// A sealed event's cal is its skeleton, which never carries SUMMARY (EE3, refused by the
	// store): its room is "Meeting" unless the organizer's client names it in KyMessages (EE15).
	master, _ := calendar.Master(cal)
	title, _ := master.Props.Text(ical.PropSummary)
	req := kymessages.PutRequest{User: who, Title: kymessages.Title(title), MemberSubs: []string{}}
	stored, err := s.store.Calendars().MeetingGuests(ctx, m.ID)
	if err != nil {
		return err
	}
	guests, resolved := stored, true
	if emails := meetingEmails(cal, owner.Email); len(emails) > 0 {
		subs, outside, err := s.meetingMembers(ctx, owner, emails)
		if err != nil {
			resolved = false
		} else {
			req.MemberSubs, guests = subs, guestKeys(stored, outside)
		}
	} else {
		guests = nil
	}
	for _, g := range guests {
		req.Guests = append(req.Guests, kymessages.Guest{Key: g.Key})
	}
	if len(guests) > 0 {
		req.Windows = meetingWindows(cal, meetingNow())
	}
	body, _ := json.Marshal(req)
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	url := m.MemberURL
	// A failed lookup never shrinks a room that exists: a PUT removes members it does not list.
	// A new room is still created, organizer first, so the event gets its link. Guests that
	// KyMessages refused last time are offered again on every change and daily refresh.
	if url == "" || resolved && (digest != m.Synced || len(guests) > 0 && m.GuestsError != "") {
		res, guestsErr, err := s.putMeeting(ctx, m, req)
		if err != nil {
			refused := kymessages.Refused{}
			closed := errors.As(err, &refused) && refused.Code == "closed"
			if closed && len(o.Sealed) > 0 {
				// A sealed event's dead link goes before the meeting closes: a write the store
				// refused keeps the meeting open and due, and the next pass removes it.
				if werr := s.writeMeetingLink(ctx, owner, c, o, cal, ""); werr != nil {
					return s.store.Calendars().RetryMeeting(ctx, m.ID, meetingNow().Add(meetingWait(m.Attempts)), "link_unwritten")
				}
			}
			if err := s.meetingFailed(ctx, m, err, "put"); err != nil {
				return err
			}
			if closed && len(o.Sealed) == 0 {
				_ = s.writeMeetingLink(ctx, owner, c, o, cal, "") // a closed room's Join leads nowhere
			}
			return nil
		}
		url = res.MemberURL
		skipped := len(res.SkippedSubs) > 0
		if skipped {
			// Offered again on the daily refresh while an occurrence is to come (saveGuests).
			log.Printf("[KYMESSAGES] meeting %s: %d members have no KyMessages account yet", m.ID, len(res.SkippedSubs))
		}
		s.auditMeeting(ctx, m, "meeting.put", "")
		if resolved {
			retry := skipped && len(meetingWindows(cal, meetingNow())) > 0
			missing, err := s.saveGuests(ctx, m, cal, guests, res.GuestURLs, guestsErr, retry)
			if err != nil {
				return err
			}
			if missing {
				// A guest without a link got a fresh key: send it again soon. Their invitation
				// waits meanwhile (guestLink).
				if err := s.store.Calendars().SyncedMeeting(ctx, m.ID, m.DoneRev, "", url); err != nil {
					return err
				}
				_ = s.writeMeetingLink(ctx, owner, c, o, cal, url) // due again anyway
				return s.store.Calendars().RetryMeeting(ctx, m.ID, meetingNow().Add(meetingWait(m.Attempts)), "guest_link_missing")
			}
		}
	}
	if !resolved {
		// Keep the link, stay due: the people lookup is retried with backoff.
		if err := s.store.Calendars().SyncedMeeting(ctx, m.ID, m.DoneRev, m.Synced, url); err != nil {
			return err
		}
		_ = s.writeMeetingLink(ctx, owner, c, o, cal, url) // due again anyway
		return s.store.Calendars().RetryMeeting(ctx, m.ID, meetingNow().Add(meetingWait(m.Attempts)), "people_unavailable")
	}
	if len(o.Sealed) > 0 {
		// A sealed event's link is written before the meeting counts as synced: a write the
		// store refused (a rotation, a conflicting edit) stays due, its room unchanged, and is
		// tried again with backoff.
		if err := s.writeMeetingLink(ctx, owner, c, o, cal, url); err != nil {
			if err := s.store.Calendars().SyncedMeeting(ctx, m.ID, m.DoneRev, digest, url); err != nil {
				return err
			}
			return s.store.Calendars().RetryMeeting(ctx, m.ID, meetingNow().Add(meetingWait(m.Attempts)), "link_unwritten")
		}
		return s.store.Calendars().SyncedMeeting(ctx, m.ID, m.Rev, digest, url)
	}
	if err := s.store.Calendars().SyncedMeeting(ctx, m.ID, m.Rev, digest, url); err != nil {
		return err
	}
	_ = s.writeMeetingLink(ctx, owner, c, o, cal, url) // plaintext: logged, never an error
	return nil
}

// putMeeting PUTs req; a KyMessages that takes no guests (guests_off, or guests_unsupported
// from one that predates them) gets the same PUT without guests and windows, and its code is
// returned as guestsErr.
func (s *Server) putMeeting(ctx context.Context, m *store.VideoMeeting, req kymessages.PutRequest) (kymessages.PutResult, string, error) {
	res, err := s.kymessages.Put(ctx, m.ID, "evt_"+crypto.RandomHex(16), req)
	var refused kymessages.Refused
	if len(req.Guests) == 0 || !errors.As(err, &refused) || refused.Code != kymessages.CodeGuestsOff && refused.Code != kymessages.CodeGuestsUnsupported {
		return res, "", err
	}
	s.auditMeeting(ctx, m, "meeting.refused", "op=put code="+refused.Code)
	req.Guests, req.Windows = nil, nil
	res, err = s.kymessages.Put(ctx, m.ID, "evt_"+crypto.RandomHex(16), req)
	return res, refused.Code, err
}

// guestKeys gives each address outside the organisation its stored key and link, or a fresh
// key: opaque, random, never derived from the address.
func guestKeys(stored []store.MeetingGuest, outside []string) []store.MeetingGuest {
	var out []store.MeetingGuest
	for _, e := range outside {
		i := slices.IndexFunc(stored, func(g store.MeetingGuest) bool { return g.Email == e })
		if i >= 0 {
			out = append(out, stored[i])
		} else {
			out = append(out, store.MeetingGuest{Email: e, Key: newMeetingID()})
		}
	}
	return out
}

// saveGuests stores what KyMessages answered for guests: each new link sealed. A guest whose
// key got no link and who has none stored gets a fresh key (missing), since KyMessages only
// returns a link for a key new in that call. Refused guests keep their addresses (the editor
// names them) with fresh keys and no link. Guests are offered again daily, and so is the
// whole PUT when retry (members skipped).
func (s *Server) saveGuests(ctx context.Context, m *store.VideoMeeting, cal *ical.Calendar, guests []store.MeetingGuest, links map[string]string, guestsErr string, retry bool) (missing bool, err error) {
	for i := range guests {
		g := &guests[i]
		switch link, ok := links[g.Key]; {
		case guestsErr != "":
			g.Key, g.SealedURL = newMeetingID(), ""
		case ok:
			if g.SealedURL, err = crypto.EncryptAESGCM([]byte(link), crypto.DeriveKey(s.config.Security.EncryptionKey, guestURLLabel)); err != nil {
				return false, err
			}
		case g.SealedURL == "":
			g.Key, missing = newMeetingID(), true
		}
	}
	var refresh *time.Time
	if retry || len(guests) > 0 && (guestsErr != "" || calendar.Recurring(cal)) {
		at := meetingNow().Add(24 * time.Hour)
		refresh = &at
	}
	return missing, s.store.Calendars().SetMeetingGuests(ctx, m.ID, guests, guestsErr, refresh)
}

// guestURLLabel derives the key that seals guest links at rest.
const guestURLLabel = "kycalendar:guest-url"

// guestWait is how long an invitation to someone outside the instance waits for its meeting's
// guest link; past it the invitation leaves without one.
const guestWait = 10 * time.Minute

// guestLink is the scheduler's GuestLink: email's own guest link on sender's meeting for uid.
// It waits while KyMessages has not answered the meeting's latest change, for guestWait at most.
func (s *Server) guestLink(ctx context.Context, sender *store.User, uid, email string, queued time.Time) (string, bool, error) {
	sealed, pending, err := s.store.Calendars().GuestLink(ctx, sender.ID, uid, strings.ToLower(email))
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "", false, nil
	case err != nil:
		return "", false, err
	case sealed == "":
		return "", pending && s.kymessages.Peer() != nil && time.Since(queued) < guestWait, nil
	}
	link, err := crypto.DecryptAESGCM(sealed, crypto.DeriveKey(s.config.Security.EncryptionKey, guestURLLabel))
	if err != nil || !kymessages.ValidURL(string(link)) {
		log.Printf("[KYMESSAGES] a guest link of %s does not open", sender.ID)
		return "", false, nil
	}
	return string(link), false, nil
}

// meetingWindows are the occurrences guests may join from now to 90 days ahead, each from ten
// minutes before it starts to its end, in UTC, at most kymessages.MaxWindows.
func meetingWindows(cal *ical.Calendar, now time.Time) []kymessages.Window {
	insts, _ := calendar.Expand(cal, now.Add(-24*time.Hour), now.AddDate(0, 0, 90), time.UTC, maxEventInstances)
	out := []kymessages.Window{}
	for _, in := range insts {
		if st, _ := in.Event.Props.Text(ical.PropStatus); strings.EqualFold(st, "CANCELLED") || !in.End.After(now) {
			continue
		}
		start := in.Start.Add(-10 * time.Minute).UTC()
		end := in.End
		if limit := now.AddDate(0, 0, 90); end.After(limit) {
			end = limit
		}
		out = append(out, kymessages.Window{Start: start.Format(time.RFC3339), End: end.UTC().Format(time.RFC3339)})
		if len(out) == kymessages.MaxWindows {
			break
		}
	}
	return out
}

// meetingEvent loads m's event; cal is nil when it is gone.
func (s *Server) meetingEvent(ctx context.Context, m *store.VideoMeeting) (*store.Calendar, *store.CalendarObject, *ical.Calendar, error) {
	c, err := s.store.Calendars().GetCalendarByID(ctx, m.CalendarID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, nil, nil
	} else if err != nil {
		return nil, nil, nil, err
	}
	o, err := s.store.Calendars().GetObject(ctx, m.CalendarID, m.Name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, nil, nil
	} else if err != nil {
		return nil, nil, nil, err
	}
	cal, err := ical.NewDecoder(bytes.NewReader(o.Data)).Decode()
	if err != nil || o.Component != ical.CompEvent {
		return nil, nil, nil, nil
	}
	return c, o, cal, nil
}

// drivesMeeting: only the organizer's live copy drives a room. An event cancelled, or one whose
// organizer is now somebody else, closes it.
func (s *Server) drivesMeeting(ctx context.Context, owner *store.User, cal *ical.Calendar) bool {
	master, err := calendar.Master(cal)
	if err != nil || master == nil {
		return false
	}
	if st, _ := master.Props.Text(ical.PropStatus); strings.EqualFold(st, "CANCELLED") {
		return false
	}
	org, ok := itip.Organizer(cal)
	if !ok {
		return true
	}
	self, ok, err := scheduling.Address(ctx, s.store, owner)
	return err == nil && ok && org == self
}

// meetingEmails are the attendees of every VEVENT but the organizer, each once, at most
// kymessages.MaxMembers.
func meetingEmails(cal *ical.Calendar, self string) []string {
	var out []string
	for _, ev := range cal.Children {
		if ev.Name != ical.CompEvent {
			continue
		}
		for _, a := range itip.AttendeesOf(ev) {
			e := a.Address.Email()
			if !strings.EqualFold(e, self) && !slices.Contains(out, e) && len(out) < kymessages.MaxMembers {
				out = append(out, e)
			}
		}
	}
	return out
}

// meetingMembers splits attendee emails into organisation members' subjects and the addresses
// outside the organisation (lower-cased, at most kymessages.MaxGuests).
func (s *Server) meetingMembers(ctx context.Context, owner *store.User, emails []string) (subs, outside []string, err error) {
	people, err := s.resolveAs(ctx, owner, emails)
	if err != nil {
		return nil, nil, err
	}
	subs = []string{}
	for _, p := range people {
		if p.Sub != owner.SSOSubject {
			subs = append(subs, p.Sub)
		}
	}
	for _, e := range emails {
		if !slices.ContainsFunc(people, func(p person) bool { return strings.EqualFold(p.Email, e) }) && len(outside) < kymessages.MaxGuests {
			outside = append(outside, strings.ToLower(e))
		}
	}
	return subs[:min(len(subs), kymessages.MaxMembers)], outside, nil
}

// resolveAs asks KyIdentity, as u, which of emails belong to organisation people.
func (s *Server) resolveAs(ctx context.Context, u *store.User, emails []string) ([]person, error) {
	p := s.signin.Load()
	if p == nil || p.Kind != sso.KindKyIdentity {
		return nil, errPeopleUnavailable
	}
	dir, err := p.SuiteDirectory()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return resolvePeople(ctx, dir, u.SSOSubject, emails)
}

// writeMeetingLink puts url into the organizer's event through the scheduled write path, so
// invitations sent from now on carry it. A conflicting edit makes the meeting due again anyway.
func (s *Server) writeMeetingLink(ctx context.Context, owner *store.User, c *store.Calendar, o *store.CalendarObject, cal *ical.Calendar, url string) error {
	if len(o.Sealed) > 0 {
		return s.writeSealedMeetingLink(ctx, owner, c, o, cal, url)
	}
	if master, _ := calendar.Master(cal); master != nil && calendar.Conference(master) == url {
		return nil
	}
	calendar.SetConference(cal, url)
	if _, apiErr := s.saveEvent(ctx, owner, c, o.Name, cal, o.ETag, false); apiErr != nil && apiErr != errEventChanged {
		log.Printf("[KYMESSAGES] meeting %s: writing the link into its event failed: %s", o.Name, apiErr.msg)
	}
	return nil
}

func (s *Server) closeMeeting(ctx context.Context, m *store.VideoMeeting, orgID string) error {
	if err := s.kymessages.Close(ctx, m.ID, "evt_"+crypto.RandomHex(16), orgID); err != nil {
		return s.meetingFailed(ctx, m, err, "close")
	}
	s.auditMeeting(ctx, m, "meeting.close", "")
	return s.store.Calendars().ClosedMeeting(ctx, m.ID)
}

// closeUserMeetings marks any open video meetings of userID closing and sends KyMessages DELETE
// for every unclosed meeting before the account is deleted (deleting the user cascades
// video_meetings away). DELETE is authorized by the paired-service signature and meeting
// ownership (plus org_id in multi-tenant mode) without organizer sub/issuer so it succeeds even
// when KyMessages has already deactivated the organizer. Every failure except KyMessages
// answering "closed" (including "no_user") returns an error so deletion retries rather than
// dropping an open room.
func (s *Server) closeUserMeetings(ctx context.Context, userID string) error {
	if err := s.store.Calendars().CloseUserMeetings(ctx, userID); err != nil {
		return err
	}
	meetings, err := s.store.Calendars().UnclosedMeetings(ctx, userID)
	if err != nil || len(meetings) == 0 {
		return err
	}
	owner, err := s.store.Users().GetUserByID(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	orgID, err := store.PeerOrg(ctx, s.store, owner)
	if err != nil {
		return err
	}
	for _, m := range meetings {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.kymessages.Close(ctx, m.ID, "evt_"+crypto.RandomHex(16), orgID); err != nil {
			var refused kymessages.Refused
			if errors.As(err, &refused) && refused.Code == "closed" {
				s.auditMeeting(ctx, m, "meeting.refused", "op=close code=closed")
				if cerr := s.store.Calendars().ClosedMeeting(ctx, m.ID); cerr != nil {
					return cerr
				}
				continue
			}
			_ = s.meetingFailed(ctx, m, err, "close")
			return err
		}
		s.auditMeeting(ctx, m, "meeting.close", "")
		if err := s.store.Calendars().ClosedMeeting(ctx, m.ID); err != nil {
			return err
		}
	}
	return nil
}

// closeOrgMeetings durably marks every open video meeting of a deleted org as closing and sends
// KyMessages DELETE (with org_id and no organizer identity) for each due unclosed meeting,
// recording retry/backoff in the database on any failure so progress and backoff survive
// restarts. Returns an error wrapping store.ErrUnclosedMeetings while any meeting of the org
// remains unclosed (including meetings awaiting backoff), blocking org purge until every DELETE
// succeeds or KyMessages confirms the room is already closed.
func closeOrgMeetings(ctx context.Context, st store.Store, km *kymessages.Link, staff, org store.OrgID) error {
	if err := st.Calendars().CloseOrgMeetings(ctx, staff, org); err != nil {
		return err
	}
	meetings, err := st.Calendars().UnclosedOrgMeetings(ctx, org)
	if err != nil || len(meetings) == 0 {
		return err
	}
	now := meetingNow().UTC()
	var pending int
	for _, m := range meetings {
		if err := ctx.Err(); err != nil {
			return err
		}
		if (m.Attempts > 0 || m.LastError != "") && m.NextAttempt.After(now) {
			pending++
			continue
		}
		var closeErr error
		if km == nil {
			closeErr = kymessages.ErrNotConnected
		} else {
			closeErr = km.Close(ctx, m.ID, "evt_"+crypto.RandomHex(16), string(org))
		}
		if closeErr == nil {
			auditMeetingWith(ctx, st, m, "meeting.close", "")
			if err := st.Calendars().ClosedMeeting(ctx, m.ID); err != nil {
				return err
			}
			continue
		}
		var refused kymessages.Refused
		if errors.As(closeErr, &refused) && refused.Code == "closed" {
			auditMeetingWith(ctx, st, m, "meeting.refused", "op=close code=closed")
			if err := st.Calendars().ClosedMeeting(ctx, m.ID); err != nil {
				return err
			}
			continue
		}
		pending++
		next := now.Add(meetingWait(m.Attempts))
		code := "unavailable"
		switch {
		case errors.As(closeErr, &refused):
			auditMeetingWith(ctx, st, m, "meeting.refused", "op=close code="+refused.Code)
			code = refused.Code
		case errors.Is(closeErr, kymessages.ErrNotConnected):
			code = "not_connected"
		}
		if err := st.Calendars().RetryMeeting(ctx, m.ID, next, code); err != nil {
			return err
		}
		if errors.Is(closeErr, kymessages.ErrNotConnected) || errors.Is(closeErr, kymessages.ErrRetry) {
			if err := st.Calendars().DeferOrgMeetings(ctx, org, now, next, code); err != nil {
				return err
			}
			return fmt.Errorf("%w: %v", store.ErrUnclosedMeetings, closeErr)
		}
	}
	if pending > 0 {
		return fmt.Errorf("%w (%d remaining)", store.ErrUnclosedMeetings, pending)
	}
	return nil
}

// meetingFailed records err: a retry with backoff, or (for PUT only) a refusal that stays until
// the event changes. Close failures other than "closed" always back off with RetryMeeting so
// the durable worker never abandons closing a room. "closed" means KyMessages closed the room:
// so is the meeting.
func (s *Server) meetingFailed(ctx context.Context, m *store.VideoMeeting, err error, op string) error {
	var refused kymessages.Refused
	switch {
	case errors.As(err, &refused) && refused.Code == "closed":
		s.auditMeeting(ctx, m, "meeting.refused", "op="+op+" code=closed")
		return s.store.Calendars().ClosedMeeting(ctx, m.ID)
	case errors.As(err, &refused):
		s.auditMeeting(ctx, m, "meeting.refused", "op="+op+" code="+refused.Code)
		if op == "close" {
			log.Printf("[KYMESSAGES] meeting %s close refused (retrying): %s", m.ID, refused.Code)
			return s.store.Calendars().RetryMeeting(ctx, m.ID, meetingNow().Add(meetingWait(m.Attempts)), refused.Code)
		}
		return s.refuseMeeting(ctx, m, refused.Code)
	}
	code := "unavailable"
	if errors.Is(err, kymessages.ErrNotConnected) {
		code = "not_connected"
	}
	return s.store.Calendars().RetryMeeting(ctx, m.ID, meetingNow().Add(meetingWait(m.Attempts)), code)
}

func (s *Server) refuseMeeting(ctx context.Context, m *store.VideoMeeting, code string) error {
	log.Printf("[KYMESSAGES] meeting %s refused: %s", m.ID, code)
	return s.store.Calendars().FailedMeeting(ctx, m.ID, m.Rev, code)
}

func meetingWait(attempts int) time.Duration {
	return min(meetingBackoff<<min(attempts, 10), meetingMaxWait)
}

// auditMeeting records an outcome with IDs only: never a title, an address or the link.
func (s *Server) auditMeeting(ctx context.Context, m *store.VideoMeeting, action, details string) {
	auditMeetingWith(ctx, s.store, m, action, details)
}

func auditMeetingWith(ctx context.Context, st store.Store, m *store.VideoMeeting, action, details string) {
	_ = st.Audit().LogAudit(ctx, &store.AuditRecord{UserID: m.UserID, Action: action, Resource: "meeting:" + m.ID, Details: details})
}

var (
	errMeetingsOff         = &apiError{status: http.StatusUnprocessableEntity, msg: "Video meetings need KyMessages and a KyIdentity sign-in", code: "meetings_off"}
	errNotMeetingOrganizer = &apiError{status: http.StatusForbidden, msg: "Only the organizer can change the video meeting", code: "not_organizer"}
)

// meetingSwitch checks a web edit's video meeting switch for event o (nil: a new one) and
// takes a room link that is ending out of cal. nil, nil: no change.
func (s *Server) meetingSwitch(ctx context.Context, c *store.Calendar, o *store.CalendarObject, cal *ical.Calendar, want *bool) (*store.MeetingSwitch, *apiError) {
	if want == nil {
		return nil, nil
	}
	u := sessionUser(ctx)
	if org, ok := itip.Organizer(cal); ok {
		self, ok, err := scheduling.Address(ctx, s.store, u)
		if err != nil {
			return nil, &apiError{status: http.StatusInternalServerError, msg: "Failed to look up your address"}
		}
		if !ok || org != self {
			return nil, errNotMeetingOrganizer
		}
	}
	var open bool
	if o != nil {
		_, err := s.store.Calendars().OpenMeeting(ctx, c.ID, o.Name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, &apiError{status: http.StatusInternalServerError, msg: "Failed to load the event"}
		}
		open = err == nil
	}
	switch {
	case !*want:
		calendar.SetConference(cal, "")
		if !open {
			return nil, nil
		}
		return &store.MeetingSwitch{}, nil
	case open:
		return nil, nil
	case !s.meetingsFor(u):
		return nil, errMeetingsOff
	}
	calendar.SetConference(cal, "") // a closed room's link never carries over
	return &store.MeetingSwitch{Open: true, NewID: newMeetingID()}, nil
}
