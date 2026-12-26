package kypost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Busnes-app/ky-primitives/hybridsig"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/itip"
)

// Guests outside Krotri (KyPost's docs/calendar-sealed-send-v2.md, multi-tenant servers only): mail the
// organizer's browser sealed to KyPost, who is on Krotri, and what became of a mail.

const (
	// SealedVersion is the contract's version. A KyPost that speaks another one refuses the body.
	SealedVersion  = 2
	RecipientsPath = "/api/calendar/recipients"
	StatesPath     = "/api/calendar/itip/states"
	// EventRecipients and EventStates carry a fresh event ID each time: they change nothing.
	EventRecipients = "kycalendar.recipients"
	EventStates     = "kycalendar.itip.states"
	MaxRecipients   = 25
	MaxStates       = 100
)

// Outcomes of a sealed send. After each of them the payload is KyPost's, and deleted here.
const (
	OutcomeSent      = "sent"      // the next mail server took it: known to the end
	OutcomeQueued    = "queued"    // KyPost keeps trying; States tells what became of it
	OutcomeDuplicate = "duplicate" // KyPost has it already, whatever became of it since
)

// SealedRequest hands KyPost one recipient's mail, sealed to its sending key. Every field but Sealed
// is bound into the payload by the client: KyPost refuses it (bad_seal) if any differs. KyCalendar
// can't open Sealed and never re-seals it.
type SealedRequest struct {
	User
	Version       int    `json:"version"`
	Cell          string `json:"cell"`
	SenderAccount string `json:"sender_account"`
	From          string `json:"from"`
	Recipient     string `json:"recipient"`
	Class         string `json:"class"` // what the organizer's browser showed for the recipient
	Method        string `json:"method"`
	MessageID     string `json:"message_id"`
	KeyVersion    uint64 `json:"key_version"`
	Expires       int64  `json:"expires"`
	Sealed        []byte `json:"sealed"`
}

// RecipientsRequest asks who of Recipients (1 to MaxRecipients, small letters) is on Krotri.
type RecipientsRequest struct {
	User
	Recipients []string `json:"recipients"`
}

// Recipients answers RecipientsRequest in its order. Left is how many new outside guests the person
// can still invite now. It is a hint for the page; the send decides.
type Recipients struct {
	Recipients []Recipient `json:"recipients"`
	Left       int         `json:"left"`
}

// Recipient's Class is "outside", "krotri" or "krotri_no_key" (on Krotri, and can't be reached yet).
type Recipient struct {
	Address string `json:"address"`
	Class   string `json:"class"`
}

// StatesRequest asks what became of the user's own messages (1 to MaxStates).
type StatesRequest struct {
	User
	MessageIDs []string `json:"message_ids"`
}

// States answers StatesRequest. Missed is how many arriving calendar messages KyPost couldn't hand
// over in the last 30 days.
type States struct {
	States []State `json:"states"`
	Missed int     `json:"missed"`
}

// State is where one message is: "waiting", or for good "handed_over", "failed" with Code, "expired"
// or "unknown".
type State struct {
	MessageID string `json:"message_id"`
	State     string `json:"state"`
	Code      string `json:"code,omitempty"`
}

// SealedInbound is a calendar message that arrived by mail for a member of a multi-tenant server
// (4b): the readable skeleton KyPost cut, and the whole object sealed to the account's inbox key.
type SealedInbound struct {
	User
	Version         int    `json:"version"`
	From            string `json:"from"`
	Method          string `json:"method"`
	Proof           string `json:"proof"` // contentkey.ProofSender and the others
	Skeleton        string `json:"skeleton"`
	InboxKeyVersion uint64 `json:"inbox_key_version"`
	InboxKeyHash    string `json:"inbox_key_hash"`
	Sealed          []byte `json:"sealed"`
	// Signed is nil for a part KyPost didn't sign. The server checks its form and hands on what the
	// account's client needs: only that can judge it, by the keys its build pins (contentkey.VerifyArrival).
	Signed *SignedArrival `json:"signed,omitempty"`
}

// SignedArrival is KyPost's signature over a part and its arrival (contentkey.KyPostArrival).
type SignedArrival struct {
	KeyVersion uint64 `json:"key_version"`
	Mailbox    string `json:"mailbox"`
	ArrivedAt  uint64 `json:"arrived_at"` // Unix seconds
	Signature  []byte `json:"signature"`
}

func plainAddress(s string) bool {
	a, ok := itip.ParseAddress("mailto:" + s)
	return ok && a.Email() == s
}

// UnmarshalJSON takes the contract's body and nothing else: an unknown field, another version or a
// value it doesn't name is an error.
func (in *SealedInbound) UnmarshalJSON(b []byte) error {
	type plain SealedInbound
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode((*plain)(in)); err != nil {
		return err
	}
	switch s := in.Signed; {
	case !plainAddress(in.From), in.Version != SealedVersion, in.InboxKeyVersion == 0, len(in.InboxKeyHash) != 64,
		len(in.Skeleton) == 0, len(in.Sealed) == 0,
		in.Method != itip.MethodRequest && in.Method != itip.MethodCancel && in.Method != itip.MethodReply,
		in.Proof != contentkey.ProofSender && in.Proof != contentkey.ProofSenderPartly && in.Proof != contentkey.ProofProvider,
		s != nil && (s.KeyVersion == 0 || !plainAddress(s.Mailbox) || s.ArrivedAt == 0 || len(s.Signature) != hybridsig.SignatureBytes):
		return errors.New("kypost: not a sealed inbound body of this version")
	}
	return nil
}

// Later is an answer after which the same body is sent again; Code is KyPost's reason. It is an ErrRetry.
type Later struct{ Code string }

func (l Later) Error() string { return "kypost: later: " + l.Code }
func (l Later) Unwrap() error { return ErrRetry }

// sealedFinal are the refusals that end a payload, with the status each has (the contract's closed
// table, 3b). Anything else is tried again until the payload expires.
var sealedFinal = map[string]int{
	"bad_body": 400, "external_send_blocked": 403, "expired": 410,
	"now_outside": 409, "encryption_required": 409, "krotri_no_key": 409, "encryption_failed": 409, "bad_from": 409,
	"bad_recipient": 409, "sending_off": 409, "no_invitation": 409, "too_many_open": 409, "too_many_changes": 409, "address_limit": 409,
	"bad_seal": 422, "bad_ics": 422, "too_many_recipients": 422, "suppressed": 422, "send_safety": 422,
}

// sealedAgain are the known answers after which the payload waits. Any other is "unknown_answer".
var sealedAgain = map[string]int{
	"bad_signature": 401, "send_paused": 403, "kycalendar_off": 404, "sealed_off": 404, "no_user": 404, "no_mailbox": 409,
	"rate_limited": 429, "invite_limit": 429, "unavailable": 503, "smtp_failed": 503, "directory_unavailable": 503,
}

// SendSealed hands KyPost a sealed payload under SealedEventPrefix plus its message ID, and returns
// what KyPost made of it. A Refused is for good; everything else is an ErrRetry.
func (c *Client) SendSealed(ctx context.Context, req SealedRequest) (string, error) {
	req.Version = SealedVersion
	status, reply, err := c.call(ctx, EventSealed, SealedPath, SealedEventPrefix+req.MessageID, req)
	if err != nil {
		return "", err
	}
	var out struct{ Outcome, Code string }
	_ = json.Unmarshal(reply, &out)
	switch {
	case status == http.StatusAccepted && (out.Outcome == OutcomeSent || out.Outcome == OutcomeQueued),
		status == http.StatusOK && out.Outcome == OutcomeDuplicate:
		return out.Outcome, nil
	case out.Code != "" && sealedFinal[out.Code] == status:
		return "", Refused{Code: out.Code, Status: status}
	case out.Code != "" && sealedAgain[out.Code] == status:
		return "", Later{out.Code}
	case status >= 500:
		return "", Later{"unavailable"}
	}
	return "", Later{"unknown_answer"}
}

// AskRecipients asks under event id, a fresh one each time.
func (c *Client) AskRecipients(ctx context.Context, id string, req RecipientsRequest) (Recipients, error) {
	var out Recipients
	err := c.ask(ctx, EventRecipients, RecipientsPath, id, req, &out)
	if err == nil && len(out.Recipients) != len(req.Recipients) {
		err = Later{"unknown_answer"}
	}
	for i := 0; err == nil && i < len(out.Recipients); i++ {
		if out.Recipients[i].Address != req.Recipients[i] {
			err = Later{"unknown_answer"}
		}
	}
	return out, err
}

// AskStates asks under event id, a fresh one each time.
func (c *Client) AskStates(ctx context.Context, id string, req StatesRequest) (States, error) {
	var out States
	err := c.ask(ctx, EventStates, StatesPath, id, req, &out)
	for i := range out.States {
		if s := &out.States[i]; s.State == "failed" && !validCode(s.Code) {
			s.Code = "uncertain"
		}
	}
	return out, err
}

// ask reads a 200 into out; every other answer is classified like a plain send's, with its code.
func (c *Client) ask(ctx context.Context, event, path, id string, req, out any) error {
	status, reply, err := c.call(ctx, event, path, id, req)
	if err != nil {
		return err
	}
	if status == http.StatusOK {
		if json.Unmarshal(reply, out) != nil {
			return Later{"unknown_answer"}
		}
		return nil
	}
	refused := refusal(status, reply)
	if status == http.StatusTooManyRequests || status >= 500 {
		return Later{refused.Code}
	}
	return refused
}

// badSignature reports whether KyPost refused err's request for its signature.
func badSignature(err error) bool {
	var refused Refused
	var later Later
	return errors.As(err, &refused) && (refused.Code == "bad_signature" || refused.Code == "status_401") ||
		errors.As(err, &later) && later.Code == "bad_signature"
}
