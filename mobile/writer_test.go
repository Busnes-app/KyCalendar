package mobile

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

const at = int64(1796112000000)

func phoneKey(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, err := k.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return k, public
}

func signed(t *testing.T, k *ecdsa.PrivateKey, s *ToSign) (sig, out []byte) {
	t.Helper()
	d := sha256.Sum256(s.Message())
	sig, err := ecdsa.SignASN1(rand.Reader, k, d[:])
	if err != nil {
		t.Fatal(err)
	}
	if out, err = s.Signed(sig); err != nil {
		t.Fatal(err)
	}
	return sig, out
}

// The web's signer vouches for the phone's key at the sign-in, and only then: the payload is zeroed.
func TestWriterRegistration(t *testing.T) {
	f := loadWebAccount(t)
	_, _, signer, err := clientcore.BrowserKeys(f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	k, public := phoneKey(t)
	payload := bytes.Clone(f.Payload)
	a, err := UnlockAccountForWriting(asJSON(t, f.Account), payload, "binding", public, at)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if !bytes.Equal(payload, make([]byte, len(payload))) {
		t.Error("the payload is still in place")
	}
	s, err := a.WriterRegistration()
	if err != nil {
		t.Fatal(err)
	}
	sig, raw := signed(t, k, s)
	var body struct {
		PublicKey       []byte `json:"public_key"`
		SignerDevice    string `json:"signer_device"`
		TS              int64  `json:"ts"`
		Nonce           string `json:"nonce"`
		SignerSignature []byte `json:"signer_signature"`
		Signature       []byte `json:"signature"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	r := contentkey.PhoneWriterRegistration{Org: f.Account.Org, Account: f.Account.Account, SignerDevice: clientcore.WebDeviceID, Binding: "binding",
		PublicKey: public, TS: at / 1000, Nonce: body.Nonce}
	if body.SignerDevice != r.SignerDevice || body.TS != r.TS || !bytes.Equal(body.PublicKey, public) || !bytes.Equal(body.Signature, sig) {
		t.Errorf("body %s", raw)
	}
	if err := r.Verify(signer.Public(), body.SignerSignature, body.Signature); err != nil {
		t.Error(err)
	}
	a.Close()
	if s, err := a.WriterRegistration(); err != errFailed || s != nil {
		t.Errorf("after Close: %v", err)
	}
}

// Reading never depends on the phone's key.
func TestSignInWithoutAUsableKey(t *testing.T) {
	f := loadWebAccount(t)
	_, public := phoneKey(t)
	off := bytes.Clone(public)
	off[len(off)-1] ^= 1
	for name, c := range map[string]struct {
		binding string
		public  []byte
	}{"no key": {"binding", nil}, "no point": {"binding", off}, "no binding": {"", public}, "long binding": {strings.Repeat("b", maxName+1), public}} {
		a, err := UnlockAccountForWriting(asJSON(t, f.Account), bytes.Clone(f.Payload), c.binding, c.public, at)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if s, err := a.WriterRegistration(); err != errFailed || s != nil {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := a.OpenCalendar(asJSON(t, f.Tasks)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		a.Close()
	}
	payload := bytes.Clone(f.OtherPayload)
	if a, err := UnlockAccountForWriting(asJSON(t, f.Account), payload, "binding", public, at); err != errFailed || a != nil {
		t.Errorf("another account's payload: %v", err)
	}
	if !bytes.Equal(payload, make([]byte, len(payload))) {
		t.Error("the payload of a failed unlock is still in place")
	}
	a, _ := f.open(t)
	defer a.Close()
	if _, err := a.WriterRegistration(); err != errFailed {
		t.Errorf("after UnlockAccount: %v", err)
	}
}

func TestWriteToSign(t *testing.T) {
	k, _ := phoneKey(t)
	body := []byte(`{"skeleton":"x"}`)
	request := `{"org":"o","account":"a","binding":"b","method":"PUT","path":"/p","query":"q=1","if_match":"m","if_none_match":"n"}`
	s, err := WriteToSign([]byte(request), body, at)
	if err != nil {
		t.Fatal(err)
	}
	sig, header := signed(t, k, s)
	raw, err := base64.RawURLEncoding.DecodeString(string(header))
	var got struct {
		TS    int64  `json:"ts"`
		Nonce string `json:"nonce"`
		Sig   []byte `json:"sig"`
	}
	if err != nil || json.Unmarshal(raw, &got) != nil || got.TS != at/1000 || !bytes.Equal(got.Sig, sig) {
		t.Fatalf("header %s: %v", raw, err)
	}
	want := contentkey.PhoneWrite{Org: "o", Account: "a", Binding: "b", Method: "PUT", Path: "/p", Query: "q=1", IfMatch: "m", IfNoneMatch: "n",
		Body: sha256.Sum256(body), TS: got.TS, Nonce: got.Nonce}
	if !bytes.Equal(s.Message(), want.ToSign()) {
		t.Error("another message is signed than the request's")
	}
	if again, err := WriteToSign([]byte(request), body, at); err != nil || bytes.Equal(again.Message(), s.Message()) {
		t.Errorf("a second proof repeats the first: %v", err)
	}
	for _, bad := range []string{``, `{}`, request + `{}`, strings.Replace(request, `"query"`, `"other"`, 1), strings.Replace(request, `"o"`, `""`, 1),
		strings.Replace(request, `"a"`, `""`, 1), strings.Replace(request, `"b"`, `""`, 1), strings.Replace(request, `"PUT"`, `""`, 1),
		strings.Replace(request, `"/p"`, `""`, 1)} {
		if s, err := WriteToSign([]byte(bad), body, at); err != errFailed || s != nil {
			t.Errorf("%q: %v", bad, err)
		}
	}
	for what, s := range map[string]*ToSign{"nothing signed": s, "an empty handle": {}} {
		if out, err := s.Signed(nil); err != errFailed || out != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	if _, err := (&ToSign{}).Signed(sig); err != errFailed {
		t.Errorf("an empty handle: %v", err)
	}
}

const (
	newTask  = `{"title":"MARKER chore","due":"2026-12-20"}`
	newEvent = `{"title":"MARKER one","location":"","description":"","start":"2026-12-14T09:00:00Z","end":"2026-12-14T09:15:00Z","all_day":false,"zone":"Europe/London","repeat":{"freq":""}}`
)

// Only the member's own calendars that nobody else ever held are written, and every refusal is a fixed word.
func TestSealingRefusals(t *testing.T) {
	f := loadWebAccount(t)
	a, shared := f.open(t)
	defer a.Close()
	own, err := a.OpenCalendar(asJSON(t, f.Tasks))
	if err != nil {
		t.Fatal(err)
	}
	item := checked(t, f.Task)
	e, err := own.SealNewEvent("u", []byte(newEvent), at)
	if err != nil {
		t.Fatal(err)
	}
	meeting := checked(t, clientcore.PersonalItem{UID: "u", Component: "VEVENT", Sealed: e.Sealed(),
		Skeleton: strings.Replace(string(e.Skeleton()), "END:VEVENT", "ORGANIZER:mailto:alice@example.test\r\nATTENDEE:mailto:bob@example.test\r\nEND:VEVENT", 1)})
	calls := func(c *Calendar) map[string]error {
		out := map[string]error{}
		_, out["new event"] = c.SealNewEvent("u", []byte(newEvent), at)
		_, out["edit event"] = c.SealEditEvent(item, []byte(`{}`), at)
		_, out["delete occurrence"] = c.SealDeleteOccurrence(item, "20261214T090000Z", at)
		_, out["new task"] = c.SealNewTask("u", []byte(newTask), at)
		_, out["edit task"] = c.SealEditTask(item, []byte(newTask), "UTC", at)
		return out
	}
	if why := shared.WriteRefusal(); why != "shared" {
		t.Errorf("a shared calendar: %q", why)
	}
	for name, err := range calls(shared) {
		if err != clientcore.RefusedShared {
			t.Errorf("%s in a shared calendar: %v", name, err)
		}
	}
	if why := own.WriteRefusal(); why != "" {
		t.Errorf("their own calendar: %q", why)
	}
	for name, c := range map[string]struct {
		do   func() (*SealedEntry, error)
		want clientcore.Refusal
	}{
		"unknown field": {func() (*SealedEntry, error) { return own.SealNewTask("u", []byte(`{"titel":"x"}`), at) }, clientcore.RefusedInvalid},
		"a bad name":    {func() (*SealedEntry, error) { return own.SealNewTask("a b", []byte(newTask), at) }, clientcore.RefusedInvalid},
		"a task as an event": {func() (*SealedEntry, error) {
			return own.SealEditEvent(item, []byte(`{"fields":`+newEvent+`,"scope":"all"}`), at)
		}, clientcore.RefusedInvalid},
		"no item":                      {func() (*SealedEntry, error) { return own.SealEditTask([]byte(`{`), []byte(newTask), "UTC", at) }, clientcore.RefusedFailed},
		"another's item":               {func() (*SealedEntry, error) { return own.SealEditTask(checked(t, f.Event), []byte(newTask), "UTC", at) }, clientcore.RefusedInvalid},
		"never checked for late parts": {func() (*SealedEntry, error) { return own.SealEditTask(asJSON(t, f.Task), []byte(newTask), "UTC", at) }, clientcore.RefusedFailed},
		"a meeting, edited": {func() (*SealedEntry, error) {
			return own.SealEditEvent(meeting, []byte(`{"fields":`+newEvent+`,"scope":"all"}`), at)
		}, clientcore.RefusedNotYours},
		"a meeting, one date": {func() (*SealedEntry, error) { return own.SealDeleteOccurrence(meeting, "20261214T090000Z", at) }, clientcore.RefusedNotYours},
		"too much": {func() (*SealedEntry, error) {
			return own.SealEditTask(make([]byte, clientcore.MaxObjectInput+1), []byte(newTask), "UTC", at)
		}, clientcore.RefusedFailed},
	} {
		if e, err := c.do(); err != c.want || e != nil {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	own.Close()
	for _, c := range []*Calendar{own, {}} {
		if why := c.WriteRefusal(); why != "failed" {
			t.Errorf("a closed calendar: %q", why)
		}
		for name, err := range calls(c) {
			if err != clientcore.RefusedFailed {
				t.Errorf("%s in a closed calendar: %v", name, err)
			}
		}
	}
}

func TestSealedEntries(t *testing.T) {
	f := loadWebAccount(t)
	a, _ := f.open(t)
	defer a.Close()
	c, err := a.OpenCalendar(asJSON(t, f.Tasks))
	if err != nil {
		t.Fatal(err)
	}
	uid := NewUID()
	if len(uid) != 36 || uid == NewUID() {
		t.Fatalf("name %q", uid)
	}
	e, err := c.SealNewEvent(uid, []byte(newEvent), at)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(e.Skeleton(), []byte("MARKER")) || bytes.Contains(e.Sealed(), []byte("MARKER")) {
		t.Error("content in the clear")
	}
	item := asJSON(t, clientcore.PersonalItem{UID: uid, Component: "VEVENT", Skeleton: string(e.Skeleton()), Sealed: e.Sealed()})
	if out, err := c.OpenObject(item); err != nil || !bytes.Contains(out, []byte("MARKER one")) {
		t.Errorf("read back: %s %v", out, err)
	}

	first := map[string]any{"Sealed": e.Sealed()}
	if late, err := LateParts(asJSON(t, first)); err != nil || string(late) != "[]" {
		t.Errorf("late at a first reading: %s %v", late, err)
	}
	first["Newest"] = 99
	if late, err := LateParts(asJSON(t, first)); err != nil || string(late) != "[0]" {
		t.Errorf("late under a replaced key: %s %v", late, err)
	}
	if late, err := LateParts([]byte(`{"Sealed":"AAAA"}`)); err != errFailed || late != nil {
		t.Errorf("a check that can't be made: %s %v", late, err)
	}
	first["Late"] = []int{0}
	first["Before"] = e.Sealed()
	if late, err := LateParts(asJSON(t, first)); err != nil || string(late) != "[0]" {
		t.Errorf("late before, unchanged: %s %v", late, err)
	}
	first["Before"] = e.Sealed()[:len(e.Sealed())-1]
	if late, err := LateParts(asJSON(t, first)); err != errFailed || late != nil {
		t.Errorf("a damaged earlier reading: %s %v", late, err)
	}
}

// checked is item as an app hands it over at its first reading: with what LateParts says.
func checked(t *testing.T, item clientcore.PersonalItem) []byte {
	t.Helper()
	late, err := LateParts(asJSON(t, map[string]any{"Sealed": item.Sealed}))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(late, &item.Late); err != nil {
		t.Fatal(err)
	}
	return asJSON(t, item)
}

// The last occurrence is deleted with its entry: neither an entry nor an error.
func TestSealDeleteOfTheLastOccurrence(t *testing.T) {
	f := loadWebAccount(t)
	a, _ := f.open(t)
	defer a.Close()
	c, err := a.OpenCalendar(asJSON(t, f.Tasks))
	if err != nil {
		t.Fatal(err)
	}
	const once = "BEGIN:VCALENDAR\r\nPRODID:t\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nDTEND:20261214T100000Z\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261214T090000Z\r\nRECURRENCE-ID:20261214T090000Z\r\nSUMMARY:x\r\nUID:last\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	e, err := c.core.SealBase("last", 1, []byte(once), skeleton.Holder, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	item := checked(t, clientcore.PersonalItem{UID: "last", Component: "VEVENT", Skeleton: string(e.Skeleton), Sealed: e.Sealed})
	if e, err := c.SealDeleteOccurrence(item, "20261214T090000Z", at); err != nil || e != nil {
		t.Errorf("%v %v", e, err)
	}
}
