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
	// key (KyPost's docs/calendar-sealed-send.md, section 3). The event ID is SealedEventPrefix
	// plus the client's message ID, the same on every retry.
	EventSealed       = "kycalendar.itip.sealed"
	SealedPath        = "/api/calendar/itip/sealed"
	SealedEventPrefix = "kycal-sealed-"
	// CodeSendPaused is KyPost's 403 for an account paused for review: the one refusal of a
	// sealed send that is retried, like a 429, until the payload's expiry.
	CodeSendPaused = "send_paused"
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

// SealedRequest hands KyPost one recipient's iMIP sealed to its sending key. Every field but
// Sealed is bound into the payload's AAD by the client: KyPost refuses it (bad_seal) if any
// differs. KyCalendar can't open Sealed and never re-seals it.
type SealedRequest struct {
	User
	Cell          string `json:"cell"`
	SenderAccount string `json:"sender_account"`
	From          string `json:"from"`
	Recipient     string `json:"recipient"`
	Method        string `json:"method"`
	MessageID     string `json:"message_id"`
	KeyVersion    uint64 `json:"key_version"`
	Expires       int64  `json:"expires"`
	Sealed        []byte `json:"sealed"`
}

// EnrolledRequest tells KyPost an account can now receive sealed invitations (section 4d).
type EnrolledRequest struct {
	User
}

// InboundRequest is an iTIP message that arrived in the user's mailbox. KyPost forwards only
// mail whose DKIM signature is aligned with its From domain and covers From.
//
// For an end-to-end encrypted KyCalendar KyPost sends no ICS: Skeleton is the readable cut,
// Sealed the whole object sealed to the account's inbox key InboxKeyVersion (its contract, 4b).
type InboundRequest struct {
	User
	From            string `json:"from"`
	DKIMAligned     bool   `json:"dkim_aligned"`
	ICS             string `json:"ics,omitempty"`
	Method          string `json:"method,omitempty"`
	Skeleton        string `json:"skeleton,omitempty"`
	InboxKeyVersion uint64 `json:"inbox_key_version,omitempty"`
	Sealed          []byte `json:"sealed,omitempty"`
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

// SendSealed hands KyPost a sealed payload under SealedEventPrefix plus its message ID. 2xx
// (sent, or a duplicate) is delivered; 429, 5xx and network errors are ErrRetry; every other
// answer is Refused, after which the payload is deleted, never retried.
func (c *Client) SendSealed(ctx context.Context, req SealedRequest) error {
	return c.post(ctx, EventSealed, SealedPath, SealedEventPrefix+req.MessageID, req)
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
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	h, err := syncauth.Sign(c.Secret, now(), event, id, body)
	if err != nil {
		return err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	hr.Header.Set("Content-Type", "application/json")
	h.Apply(hr)
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRetry, err)
	}
	defer resp.Body.Close()
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return fmt.Errorf("%w: status %d", ErrRetry, resp.StatusCode)
	}
	var out struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(reply, &out)
	if !validCode(out.Code) {
		out.Code = fmt.Sprintf("status_%d", resp.StatusCode)
	}
	return Refused{Code: out.Code, Status: resp.StatusCode}
}

// sealedFinalCodes are KyPost's refusals of a sealed send that concern the payload itself, after
// which it is deleted (contract §3): retrying the same body can't succeed.
var sealedFinalCodes = map[string]bool{
	"duplicate": true, "bad_body": true, "bad_from": true, "sending_off": true, "bad_seal": true, "bad_ics": true,
	"bad_recipient": true, "no_invitation": true, "external_send_blocked": true, "too_many_recipients": true,
	"suppressed": true, "send_safety": true,
}

// SealedFinal reports whether a refusal of a sealed send ends the payload: a 410, or one of the
// refusals about the payload itself. Every other refusal (401 bad_signature, 404 kycalendar_off,
// sealed_off or no_user, 403 send_paused, or a code on neither list) is retried with the same
// body until the payload's expiry: KyPost claims and sends nothing on those.
func SealedFinal(r Refused) bool { return r.Status == http.StatusGone || sealedFinalCodes[r.Code] }

// validCode admits a short lowercase reason code; anything else from the peer is dropped.
func validCode(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// Verify checks a request from KyPost against want (an event type), the secret and replay, and
// returns its body. Replayed reports a valid signature on an event already accepted: the
// sender retried after a lost response, and the caller acknowledges it without acting again.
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
			return nil, true, nil
		}
		return nil, false, err
	}
	return body, false, nil
}
