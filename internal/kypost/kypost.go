// Package kypost is the one definition of what KyCalendar and KyPost send each other about
// invitations, and KyCalendar's client for it. Every request is signed with
// ky-primitives/syncauth (scheme v1) under one shared secret; event types differ per direction,
// so a request cannot be reflected back at its sender.
package kypost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
)

// Event types, one per route and direction.
const (
	EventSend    = "kycalendar.itip.send" // KyCalendar to KyPost: mail this message as the user
	EventInbound = "kypost.itip.inbound"  // KyPost to KyCalendar: this arrived in the user's mailbox
	EventRespond = "kypost.itip.respond"  // KyPost to KyCalendar: the user answered an invitation
	EventOOO     = "kypost.ooo.set"       // KyPost to KyCalendar: the user's out-of-office period
	// EventTaskFlag: KyPost to KyCalendar, the user flagged or unflagged a message.
	EventTaskFlag = "kypost.task.flag"
	// EventTaskState: KyCalendar to KyPost, a flagged message's task was completed, reopened or deleted.
	EventTaskState = "kycalendar.task.state"
	TaskStatePath  = "/api/calendar/tasks/state"
	SendPath       = "/api/calendar/itip/send"
	// EventSealed: KyCalendar to KyPost, iMIP the organizer's client sealed to KyPost's sending
	// key (KyPost's docs/calendar-sealed-send-v2.md, section 3). The event ID is SealedEventPrefix
	// plus the client's message ID, the same on every retry.
	EventSealed       = "kycalendar.itip.sealed"
	SealedPath        = "/api/calendar/itip/sealed"
	SealedEventPrefix = "kycal-sealed-"
	// EventEnrolled: KyCalendar to KyPost, an account's first inbox key was accepted (section 4d).
	EventEnrolled = "kycalendar.account.enrolled"
	EnrolledPath  = "/api/calendar/enrolled"
	// EventInboxKey: KyPost to KyCalendar, which inbox key to seal a mailed invitation to (4a).
	EventInboxKey = "kypost.calendar.inbox_key"
	maxReply      = 64 << 10
	maxInbound    = 2 << 20 // a calendar object plus its JSON envelope
)

// User names who a request speaks for: their KyIdentity subject and issuer URL, and in
// multi-tenant mode their org (tenancy spec D10).
type User struct {
	Sub    string `json:"sub"`
	Issuer string `json:"issuer"`
	OrgID  string `json:"org_id,omitempty"`
}

// SendRequest asks KyPost to mail one iTIP message from the user's mailbox. KyPost builds the
// message itself and refuses a sender address or recipient the object does not justify.
type SendRequest struct {
	User
	From       string   `json:"from"`       // the organizer's (or replying attendee's) email
	Recipients []string `json:"recipients"` // emails
	Method     string   `json:"method"`     // REQUEST, CANCEL or REPLY
	ICS        string   `json:"ics"`
}

// EnrolledRequest tells KyPost an account can now receive sealed invitations (section 4d).
type EnrolledRequest struct {
	User
}

// InboundRequest is an iTIP message that arrived in the user's mailbox. KyPost forwards only
// mail whose DKIM signature is aligned with its From domain and covers From.
//
// For self-hosted servers: a multi-tenant one takes SealedInbound alone.
type InboundRequest struct {
	User
	From        string `json:"from"`
	DKIMAligned bool   `json:"dkim_aligned"`
	ICS         string `json:"ics,omitempty"`
}

// RespondRequest is the user's answer from a KyPost RSVP card. ICS, the invitation as mailed, is
// required: the answer is bound to its organizer. RecurrenceID, for one occurrence, is the
// RECURRENCE-ID value as ICS writes it (its TZID applies), or a value in the series' own zone;
// a UTC instant (…Z) also works.
type RespondRequest struct {
	User
	UID          string `json:"uid"`
	RecurrenceID string `json:"recurrence_id,omitempty"`
	Partstat     string `json:"partstat"`
	ICS          string `json:"ics"`
}

// OutOfOfficeRequest is the user's whole out-of-office state for KyCalendar; KyPost is its only
// source. Away false (or a request without dates) removes the event and the automatic answers.
// Revision only grows: an older one than KyCalendar holds is ignored.
type OutOfOfficeRequest struct {
	User
	Revision      int64  `json:"revision"`
	Away          bool   `json:"away"`
	Start         string `json:"start,omitempty"` // RFC 3339
	End           string `json:"end,omitempty"`   // RFC 3339
	AllDay        bool   `json:"all_day,omitempty"`
	TimeZone      string `json:"time_zone,omitempty"`
	Tentative     bool   `json:"tentative,omitempty"`
	CommentLocal  string `json:"comment_local,omitempty"`
	CommentRemote string `json:"comment_remote,omitempty"`
}

// TaskFlagRequest is a message the user flagged (or unflagged) in KyPost. It never carries the
// body, the sender or the Message-ID: Ref is KyPost's opaque message reference and URL its own
// link to the message.
type TaskFlagRequest struct {
	User
	Ref     string `json:"ref"`
	Subject string `json:"subject"`
	URL     string `json:"url"`
	Due     string `json:"due,omitempty"` // YYYY-MM-DD in the user's zone; absent: no date
	Flagged bool   `json:"flagged"`
}

// TaskStateRequest tells KyPost the task for message Ref is done (clear the flag) or open again.
type TaskStateRequest struct {
	User
	Ref  string `json:"ref"`
	Done bool   `json:"done"`
}

// ErrRetry is a failure worth retrying: the network, 429 or a 5xx.
var ErrRetry = errors.New("kypost: try again later")

// Refused is KyPost refusing a message for good; Code is its reason.
type Refused struct {
	Code   string
	Status int // the HTTP status, 0 when the refusal was made locally
}

func (r Refused) Error() string { return "kypost refused: " + r.Code }

// Client sends to one KyPost.
type Client struct {
	BaseURL string // https://host, no trailing slash
	Secret  []byte
	HTTP    *http.Client
	Now     func() time.Time
}

// Send delivers req under event id (stable across retries of one message, so KyPost's replay
// guard turns a retry into an acknowledgement).
func (c *Client) Send(ctx context.Context, id string, req SendRequest) error {
	return c.post(ctx, EventSend, SendPath, id, req)
}

// SendEnrolled tells KyPost an account enrolled, under event id (stable across retries).
func (c *Client) SendEnrolled(ctx context.Context, id string, req EnrolledRequest) error {
	return c.post(ctx, EventEnrolled, EnrolledPath, id, req)
}

// SendTaskState tells KyPost a flagged message's task changed, under event id.
func (c *Client) SendTaskState(ctx context.Context, id string, req TaskStateRequest) error {
	return c.post(ctx, EventTaskState, TaskStatePath, id, req)
}

func (c *Client) post(ctx context.Context, event, path, id string, req any) error {
	status, reply, err := c.call(ctx, event, path, id, req)
	switch {
	case err != nil:
		return err
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusTooManyRequests || status >= 500:
		return fmt.Errorf("%w: status %d", ErrRetry, status)
	}
	return refusal(status, reply)
}

// refusal is an answer's code, or its status when it has none that can be kept.
func refusal(status int, reply []byte) Refused {
	var out struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(reply, &out)
	if !validCode(out.Code) {
		out.Code = fmt.Sprintf("status_%d", status)
	}
	return Refused{Code: out.Code, Status: status}
}

// call signs and sends one request, and returns the answer's status and the start of its body. An
// answer that never came is ErrRetry.
func (c *Client) call(ctx context.Context, event, path, id string, req any) (status int, reply []byte, err error) {
	body, err := json.Marshal(req)
	if err != nil {
		return 0, nil, err
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	h, err := syncauth.Sign(c.Secret, now(), event, id, body)
	if err != nil {
		return 0, nil, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	h.Apply(hr)
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %v", ErrRetry, err)
	}
	defer resp.Body.Close()
	reply, _ = io.ReadAll(io.LimitReader(resp.Body, maxReply))
	return resp.StatusCode, reply, nil
}

// validCode admits a short lowercase reason code; anything else from the peer is dropped.
func validCode(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// Verify checks a request from KyPost against want (an event type), the secret and replay, and
// returns its body. Replayed reports a valid signature on an event already accepted: the
// sender retried after a lost response, and the caller acknowledges it without acting again, unless
// acting twice is harmless.
func Verify(r *http.Request, secret []byte, want string, replay syncauth.Replay) (body []byte, replayed bool, err error) {
	body, err = io.ReadAll(io.LimitReader(r.Body, maxInbound+1))
	if err != nil {
		return nil, false, err
	}
	if len(body) > maxInbound {
		return nil, false, syncauth.ErrBodyTooLarge
	}
	h := syncauth.FromRequest(r)
	if h.EventType != want {
		return nil, false, syncauth.ErrBadSignature
	}
	if _, err := syncauth.Verify(secret, h, body, syncauth.Options{Replay: replay}); err != nil {
		if errors.Is(err, syncauth.ErrReplay) {
			return body, true, nil
		}
		return nil, false, err
	}
	return body, false, nil
}
