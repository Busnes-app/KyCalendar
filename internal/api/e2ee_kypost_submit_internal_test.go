package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

type failingLookups struct{ store.Store }
type failingLookupUsers struct{ store.UserStore }

func (f failingLookups) Users() store.UserStore { return failingLookupUsers{f.Store.Users()} }
func (failingLookupUsers) CalendarUser(context.Context, store.OrgID, string) (*store.User, error) {
	return nil, errors.New("database timeout")
}

// EE23: an org address is never external mail. A recipient lookup that fails (rather than finding
// no account) refuses the KyPost submit for a retry; it never queues the message as external. An
// envelope's lookup failure is retryable too, never a permanent unknown_recipient.
func TestKyPostSubmitFailsClosedOnALookupError(t *testing.T) {
	s, _ := davInternalServer(t)
	now := time.Now()
	submit := func() (*httptest.ResponseRecorder, bool, *store.OutboxMessage) {
		req := &e2eeOutboxRequest{Recipient: "mailto:colleague@example.com", Method: "REQUEST", UID: "uid-1", MessageID: "m-1",
			Sealed: []byte("sealed"), KyPost: &e2eeKyPostFields{Cell: "us-east-1", KeyVersion: 1, Class: contentkey.ClassOutside, Expires: now.Add(time.Hour).Unix()}}
		msg := &store.OutboxMessage{}
		rec := httptest.NewRecorder()
		to, err := mailMessage(req, msg, now)
		if err == nil {
			err = s.outsideOrg(context.Background(), "org-a", to)
		}
		if err != nil {
			s.writeOutboxError(rec, err)
		}
		return rec, err == nil, msg
	}
	if _, ok, msg := submit(); !ok || msg.Kind != store.OutboxKyPost {
		t.Fatalf("an address with no account is refused: %+v", msg)
	}
	s.store = failingLookups{s.store}
	rec, ok, _ := submit()
	if ok || rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("a failed lookup let the message out: %v, %d %s", ok, rec.Code, rec.Body.String())
	}
}

func TestOutboxRecordLookupErrorIsRetryable(t *testing.T) {
	s, _ := davInternalServer(t)
	rec, err := contentkey.Envelope{Org: "org-a", SenderAccount: "usr_a", RecipientAccount: "usr_b", Method: "REQUEST", UID: "uid-1", Sequence: 1,
		DTStamp: "20261209T090000Z", Provenance: "client", SkeletonHash: contentkey.SkeletonHash([]byte("x")), MessageID: "m-1"}.Record(nil)
	if err != nil {
		t.Fatal(err)
	}
	req := &e2eeOutboxRequest{Recipient: "mailto:colleague@example.com", Method: "REQUEST", UID: "uid-1", MessageID: "m-1",
		EnvelopeRecord: rec.Encode()}
	caller := &store.User{ID: "usr_a", Email: "a@example.com"}
	var oe *e2eeOutboxError
	if _, _, err := s.checkOutboxRecord(context.Background(), "org-a", caller, req, []byte("x")); !errors.As(err, &oe) || oe.code != "unknown_recipient" {
		t.Fatalf("an address with no account: %v", err)
	}
	s.store = failingLookups{s.store}
	if _, _, err := s.checkOutboxRecord(context.Background(), "org-a", caller, req, []byte("x")); err == nil || errors.As(err, &oe) {
		t.Fatalf("a failed lookup reads as a refusal: %v", err)
	}
}
