package kypost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
)

var secret = []byte("0123456789abcdef0123456789abcdef")

func TestSendIsSignedAndClassified(t *testing.T) {
	var got SendRequest
	status, reply := http.StatusOK, `{}`
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h := syncauth.FromRequest(r)
		if _, err := syncauth.Verify(secret, h, body, syncauth.Options{}); err != nil || h.EventType != EventSend || h.EventID != "msg-1" || r.URL.Path != SendPath {
			http.Error(w, "bad", http.StatusUnauthorized)
			return
		}
		_ = json.Unmarshal(body, &got)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Secret: secret, HTTP: srv.Client()}
	req := SendRequest{User: User{Sub: "s", Issuer: "https://id"}, From: "alice@example.com", Recipients: []string{"carol@example.net"}, Method: "REQUEST", ICS: "BEGIN:VCALENDAR"}
	if err := c.Send(context.Background(), "msg-1", req); err != nil || got.From != "alice@example.com" || got.Sub != "s" {
		t.Fatalf("send: %v %+v", err, got)
	}
	for _, c2 := range []struct {
		status int
		reply  string
		want   error
		code   string
	}{
		{409, `{"code":"not_attendee"}`, Refused{}, "not_attendee"},
		{403, `{"code":"Bad Code\r\nX: y"}`, Refused{}, "status_403"},
		{422, `not json`, Refused{}, "status_422"},
		{429, ``, ErrRetry, ""},
		{503, ``, ErrRetry, ""},
	} {
		status, reply = c2.status, c2.reply
		err := c.Send(context.Background(), "msg-1", req)
		var refused Refused
		switch {
		case c2.want == ErrRetry && !errors.Is(err, ErrRetry):
			t.Errorf("%d: %v, want a retry", c2.status, err)
		case c2.code != "" && (!errors.As(err, &refused) || refused.Code != c2.code):
			t.Errorf("%d: %v, want refused %q", c2.status, err, c2.code)
		}
	}
	dead := &Client{BaseURL: "https://127.0.0.1:1", Secret: secret, HTTP: &http.Client{Timeout: time.Second}}
	if err := dead.Send(context.Background(), "m", req); !errors.Is(err, ErrRetry) {
		t.Errorf("network failure: %v", err)
	}
}

func signed(t *testing.T, event, id string, body []byte) *http.Request {
	t.Helper()
	h, err := syncauth.Sign(secret, time.Now(), event, id, body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/itip/inbound", bytes.NewReader(body))
	h.Apply(r)
	return r
}

func TestVerify(t *testing.T) {
	replay := syncauth.NewMemoryReplay(syncauth.DefaultWindow, 10)
	body := []byte(`{"sub":"s"}`)
	if got, replayed, err := Verify(signed(t, EventInbound, "e1", body), secret, EventInbound, replay); err != nil || replayed || string(got) != string(body) {
		t.Fatalf("valid: %q %v %v", got, replayed, err)
	}
	if _, replayed, err := Verify(signed(t, EventInbound, "e1", body), secret, EventInbound, replay); err != nil || !replayed {
		t.Errorf("replay: %v %v", replayed, err)
	}
	if _, _, err := Verify(signed(t, EventRespond, "e2", body), secret, EventInbound, replay); err == nil {
		t.Error("another route's event type accepted")
	}
	if _, _, err := Verify(signed(t, EventInbound, "e3", body), []byte("ffffffffffffffffffffffffffffffff"), EventInbound, replay); err == nil {
		t.Error("another secret accepted")
	}
	unsigned := httptest.NewRequest("POST", "/", strings.NewReader(`{}`))
	if _, _, err := Verify(unsigned, secret, EventInbound, replay); err == nil {
		t.Error("an unsigned request accepted")
	}
	huge := bytes.Repeat([]byte("a"), maxInbound+1)
	if _, _, err := Verify(signed(t, EventInbound, "e4", huge), secret, EventInbound, replay); !errors.Is(err, syncauth.ErrBodyTooLarge) {
		t.Errorf("oversize: %v", err)
	}
}

// A single-tenant body is byte for byte what it was before the org (tenancy spec D10); a
// multi-tenant one adds org_id.
func TestUserNamesTheOrgOnlyWhenSet(t *testing.T) {
	for _, c := range []struct {
		v    any
		want string
	}{
		{SendRequest{User: User{Sub: "s", Issuer: "i"}, From: "a@x", Recipients: []string{"b@y"}, Method: "REQUEST", ICS: "C"},
			`{"sub":"s","issuer":"i","from":"a@x","recipients":["b@y"],"method":"REQUEST","ics":"C"}`},
		{TaskStateRequest{User: User{Sub: "s", Issuer: "i"}, Ref: "r", Done: true}, `{"sub":"s","issuer":"i","ref":"r","done":true}`},
		{TaskStateRequest{User: User{Sub: "s", Issuer: "i", OrgID: "o"}, Ref: "r"}, `{"sub":"s","issuer":"i","org_id":"o","ref":"r","done":false}`},
	} {
		if got, _ := json.Marshal(c.v); string(got) != c.want {
			t.Errorf("got %s, want %s", got, c.want)
		}
	}
}

// KyPost's contract, section 3: the sealed payload goes to SealedPath under its message ID's
// event ID with every bound field as the client set it; 2xx (sent or duplicate) is delivered,
// 429 and 5xx retry, any other answer is a refusal (the payload is then deleted).
func TestSendSealedIsSignedAndClassified(t *testing.T) {
	var got map[string]any
	status := http.StatusAccepted
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h := syncauth.FromRequest(r)
		if _, err := syncauth.Verify(secret, h, body, syncauth.Options{}); err != nil || h.EventType != EventSealed ||
			h.EventID != "kycal-sealed-q0Zx9Lm2Hc7TbWkP4rVn8A" || r.URL.Path != SealedPath {
			http.Error(w, "bad", http.StatusUnauthorized)
			return
		}
		got = nil
		_ = json.Unmarshal(body, &got)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"x","code":"bad_recipient"}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Secret: secret, HTTP: srv.Client()}
	req := SealedRequest{User: User{Sub: "s", Issuer: "https://id", OrgID: "org-a"}, Cell: "us-east-1", SenderAccount: "usr_a",
		From: "a@x.example", Recipient: "p@y.example", Method: "REQUEST", MessageID: "q0Zx9Lm2Hc7TbWkP4rVn8A", KeyVersion: 3,
		Expires: 1797000000, Sealed: []byte{1, 2, 3}}
	if err := c.SendSealed(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"sub": "s", "issuer": "https://id", "org_id": "org-a", "cell": "us-east-1", "sender_account": "usr_a",
		"from": "a@x.example", "recipient": "p@y.example", "method": "REQUEST", "message_id": "q0Zx9Lm2Hc7TbWkP4rVn8A",
		"key_version": float64(3), "expires": float64(1797000000), "sealed": "AQID"}
	if len(got) != len(want) {
		t.Fatalf("body %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	for st, wantErr := range map[int]func(error) bool{
		http.StatusOK:                  func(err error) bool { return err == nil },
		http.StatusTooManyRequests:     func(err error) bool { return errors.Is(err, ErrRetry) },
		http.StatusServiceUnavailable:  func(err error) bool { return errors.Is(err, ErrRetry) },
		http.StatusConflict:            func(err error) bool { var r Refused; return errors.As(err, &r) && r.Code == "bad_recipient" },
		http.StatusGone:                func(err error) bool { var r Refused; return errors.As(err, &r) },
		http.StatusUnprocessableEntity: func(err error) bool { var r Refused; return errors.As(err, &r) },
	} {
		status = st
		if err := c.SendSealed(context.Background(), req); !wantErr(err) {
			t.Errorf("status %d: %v", st, err)
		}
	}
}

// KyPost's contract §3: only 410 and refusals about the payload delete it; everything else,
// including a code on neither list, is retried until its expiry.
func TestSealedFinal(t *testing.T) {
	for _, r := range []Refused{{Code: "bad_recipient", Status: 409}, {Code: "duplicate", Status: 409}, {Code: "x", Status: 410},
		{Code: "external_send_blocked", Status: 403}, {Code: "send_safety", Status: 422}} {
		if !SealedFinal(r) {
			t.Errorf("%+v is retried", r)
		}
	}
	for _, r := range []Refused{{Code: "send_paused", Status: 403}, {Code: "bad_signature", Status: 401}, {Code: "no_user", Status: 404},
		{Code: "kycalendar_off", Status: 404}, {Code: "sealed_off", Status: 404}, {Code: "something_new", Status: 422}} {
		if SealedFinal(r) {
			t.Errorf("%+v deletes the payload", r)
		}
	}
}
