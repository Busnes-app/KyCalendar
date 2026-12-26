package kypost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/Busnes-app/ky-primitives/syncauth"
)

type sealedExamples struct {
	Payload  struct{ Body json.RawMessage }
	Inbound  struct{ Body json.RawMessage }
	Arrivals struct {
		Signed  map[string]struct{ Signed json.RawMessage }
		Refused []struct {
			Name   string
			Signed json.RawMessage
		}
	}
	Answers struct {
		Final, Again []struct {
			Status        int
			Outcome, Code string
			Body          *string
		}
	}
}

func readExamples(t *testing.T) (out sealedExamples) {
	t.Helper()
	raw, err := os.ReadFile("../clientitip/testdata/calendar-sealed-send-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Answers.Final) == 0 || len(out.Answers.Again) == 0 {
		t.Fatal(len(out.Answers.Final), len(out.Answers.Again), err)
	}
	return out
}

func asMap(t *testing.T, raw []byte) (out map[string]any) {
	t.Helper()
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// kypostAnswering is a client of a KyPost that checks the signature and answers as next says.
func kypostAnswering(t *testing.T, next func(event, id, path string, body []byte) (int, string)) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h := syncauth.FromRequest(r)
		if _, err := syncauth.Verify(secret, h, body, syncauth.Options{}); err != nil {
			http.Error(w, "bad", http.StatusUnauthorized)
			return
		}
		status, reply := next(h.EventType, h.EventID, r.URL.Path, body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, Secret: secret, HTTP: srv.Client()}
}

// The body is the shared example's, under its message ID's event ID, and every answer of the
// contract's closed tables is final or tried again as it says there.
func TestSendSealedSharedExamples(t *testing.T) {
	x := readExamples(t)
	var req SealedRequest
	if err := json.Unmarshal(x.Payload.Body, &req); err != nil {
		t.Fatal(err)
	}
	req.Version = 0 // the client's to set
	status, reply := 0, ""
	c := kypostAnswering(t, func(event, id, path string, body []byte) (int, string) {
		if event != EventSealed || path != SealedPath || id != SealedEventPrefix+req.MessageID {
			t.Errorf("%s %s under %s", event, path, id)
		}
		got, want := asMap(t, body), asMap(t, x.Payload.Body)
		for k := range want {
			if got[k] != want[k] {
				t.Errorf("%s = %v, want %v", k, got[k], want[k])
			}
		}
		if len(got) != len(want) {
			t.Errorf("body has %d fields, want %d", len(got), len(want))
		}
		return status, reply
	})
	send := func(st int, outcome, code string, body *string) (string, error) {
		b, _ := json.Marshal(map[string]string{"outcome": outcome, "code": code})
		if status, reply = st, string(b); body != nil {
			reply = *body
		}
		return c.SendSealed(context.Background(), req)
	}
	for _, a := range x.Answers.Final {
		got, err := send(a.Status, a.Outcome, a.Code, a.Body)
		var refused Refused
		if a.Outcome != "" {
			if err != nil || got != a.Outcome {
				t.Errorf("%d %s: %q, %v", a.Status, a.Outcome, got, err)
			}
		} else if !errors.As(err, &refused) || refused.Code != a.Code || errors.Is(err, ErrRetry) {
			t.Errorf("%d %s: %v, want final", a.Status, a.Code, err)
		}
	}
	for _, a := range x.Answers.Again {
		if a.Status == 0 {
			continue // no answer at all: below
		}
		_, err := send(a.Status, a.Outcome, a.Code, a.Body)
		var later Later
		if !errors.Is(err, ErrRetry) || !errors.As(err, &later) || later.Code == "" {
			t.Errorf("%d %s: %v, want again", a.Status, a.Code, err)
		}
	}
	// A known code under another status, or a success this version doesn't know, ends nothing.
	for _, a := range [][3]any{{http.StatusOK, "sent", ""}, {http.StatusAccepted, "duplicate", ""}, {http.StatusOK, "", ""},
		{http.StatusConflict, "", "bad_seal"}, {http.StatusUnprocessableEntity, "", "something_new"}} {
		_, err := send(a[0].(int), a[1].(string), a[2].(string), nil)
		var later Later
		if !errors.As(err, &later) || later.Code != "unknown_answer" {
			t.Errorf("%v: %v, want unknown_answer", a, err)
		}
	}
	c.BaseURL = "https://127.0.0.1:1"
	if _, err := c.SendSealed(context.Background(), req); !errors.Is(err, ErrRetry) {
		t.Errorf("no connection: %v", err)
	}
}

// A message that arrived by mail is taken in exactly the contract's body.
func TestSealedInboundIsStrict(t *testing.T) {
	body := readExamples(t).Inbound.Body
	var in SealedInbound
	if err := json.Unmarshal(body, &in); err != nil || in.Sub == "" || in.OrgID == "" || len(in.Sealed) == 0 {
		t.Fatalf("the example: %+v, %v", in, err)
	}
	for name, change := range map[string]map[string]any{
		"no version": {"version": nil}, "version 1": {"version": 1}, "an unknown field": {"dkim_aligned": true}, "readable content": {"ics": "BEGIN:VCALENDAR"},
		"another proof": {"proof": "spf"}, "another method": {"method": "PUBLISH"}, "no skeleton": {"skeleton": ""}, "nothing sealed": {"sealed": ""},
		"no key version": {"inbox_key_version": 0}, "no key hash": {"inbox_key_hash": ""}, "a name in From": {"from": "Bob <bob@example.net>"}, "capitals in From": {"from": "Bob@example.net"},
	} {
		m := asMap(t, body)
		for k, v := range change {
			if v == nil {
				delete(m, k)
			} else {
				m[k] = v
			}
		}
		b, _ := json.Marshal(m)
		if err := json.Unmarshal(b, new(SealedInbound)); err == nil {
			t.Errorf("%s is taken", name)
		}
	}
}

// KyPost's signature over an arrival is taken whole or not at all, and the server doesn't judge it.
func TestSealedInboundWithASignature(t *testing.T) {
	ex := readExamples(t)
	take := func(signed json.RawMessage) (*SignedArrival, error) {
		m := asMap(t, ex.Inbound.Body)
		m["signed"] = signed
		b, _ := json.Marshal(m)
		var in SealedInbound
		err := json.Unmarshal(b, &in)
		return in.Signed, err
	}
	for name, s := range ex.Arrivals.Signed {
		got, err := take(s.Signed)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if again, _ := json.Marshal(got); !bytes.Equal(canonical(t, again), canonical(t, s.Signed)) {
			t.Errorf("%s: %s", name, again)
		}
	}
	if len(ex.Arrivals.Signed) == 0 || len(ex.Arrivals.Refused) == 0 {
		t.Fatal("no examples")
	}
	signature := asMap(t, ex.Arrivals.Signed["the older of two keys"].Signed)["signature"].(string)
	for _, r := range ex.Arrivals.Refused {
		if _, err := take(bytes.Replace(r.Signed, []byte(`"$"`), []byte(`"`+signature+`"`), 1)); err == nil {
			t.Errorf("%s is taken", r.Name)
		}
	}
	if got, err := take(json.RawMessage("null")); got != nil || err != nil {
		t.Errorf("null: %+v, %v", got, err)
	}
}

func canonical(t *testing.T, raw []byte) []byte {
	b, err := json.Marshal(asMap(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The two questions: their bodies, their answers, and what a refusal is.
func TestAskKyPost(t *testing.T) {
	who := User{Sub: "s", Issuer: "https://id", OrgID: "org-a"}
	status, reply, want := http.StatusOK, "", ""
	c := kypostAnswering(t, func(event, id, path string, body []byte) (int, string) {
		if id != "q-1" || (event != EventRecipients || path != RecipientsPath) && (event != EventStates || path != StatesPath) || !bytes.Equal(body, []byte(want)) {
			t.Errorf("%s %s %s: %s", event, id, path, body)
		}
		return status, reply
	})
	ask := RecipientsRequest{User: who, Recipients: []string{"bob@example.net", "cleo@example.org"}}
	want = `{"sub":"s","issuer":"https://id","org_id":"org-a","recipients":["bob@example.net","cleo@example.org"]}`
	reply = `{"recipients":[{"address":"bob@example.net","class":"outside"},{"address":"cleo@example.org","class":"krotri"}],"left":18}`
	if got, err := c.AskRecipients(context.Background(), "q-1", ask); err != nil || got.Left != 18 || got.Recipients[1].Class != "krotri" {
		t.Fatalf("%+v, %v", got, err)
	}
	for name, r := range map[string]string{"another order": `{"recipients":[{"address":"cleo@example.org"},{"address":"bob@example.net"}]}`,
		"one missing": `{"recipients":[{"address":"bob@example.net"}]}`, "no JSON": `<html>`} {
		reply = r
		if _, err := c.AskRecipients(context.Background(), "q-1", ask); !errors.Is(err, ErrRetry) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, a := range []struct {
		status int
		code   string
		again  bool
	}{{403, "external_send_blocked", false}, {404, "kycalendar_off", false}, {429, "key_lookup_limit", true}, {503, "directory_unavailable", true}} {
		status, reply = a.status, `{"code":"`+a.code+`"}`
		_, err := c.AskRecipients(context.Background(), "q-1", ask)
		var refused Refused
		var later Later
		if a.again && (!errors.As(err, &later) || later.Code != a.code) || !a.again && (!errors.As(err, &refused) || refused.Code != a.code) {
			t.Errorf("%d %s: %v", a.status, a.code, err)
		}
	}
	want = `{"sub":"s","issuer":"https://id","org_id":"org-a","message_ids":["m1","m2"]}`
	status, reply = http.StatusOK, `{"states":[{"message_id":"m1","state":"handed_over"},{"message_id":"m2","state":"failed","code":"<b>odd</b>"}],"missed":2}`
	got, err := c.AskStates(context.Background(), "q-1", StatesRequest{User: who, MessageIDs: []string{"m1", "m2"}})
	if err != nil || got.Missed != 2 || got.States[0].State != "handed_over" || got.States[1].Code != "uncertain" {
		t.Fatalf("%+v, %v", got, err)
	}
}
