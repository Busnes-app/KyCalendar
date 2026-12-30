//go:build js && wasm

package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// The page gets proofs only for sealed object and metadata writes, its inbox and its outside calendars, each signed for the whole request and
// the session binding.
func TestWriteProof(t *testing.T) {
	itemSetup(t)
	binding := strings.Repeat("ab", 32)
	sign := func(r contentkey.DeviceRequest, body string) (string, error) {
		req, _ := json.Marshal(map[string]string{"Method": r.Method, "Path": r.Path, "Query": r.Query, "IfMatch": r.IfMatch,
			"IfNoneMatch": r.IfNoneMatch, "Binding": binding})
		out, err := writeProof([][]byte{req, []byte(body)})
		if err != nil {
			return "", err
		}
		return out.(string), nil
	}
	dev, err := activeAccount.device()
	if err != nil {
		t.Fatal(err)
	}
	const calendar = "/api/e2ee/v1/calendars/c1"
	for _, c := range []struct {
		r    contentkey.DeviceRequest
		body string
	}{
		{contentkey.DeviceRequest{Method: "PUT", Path: calendar + "/objects/a b.ics", IfNoneMatch: "*"}, `{"sealed":"x"}`},
		{contentkey.DeviceRequest{Method: "DELETE", Path: calendar + "/objects/a.ics", Query: "expect_parts_version=3", IfMatch: `"e1"`}, ""},
		{contentkey.DeviceRequest{Method: "PUT", Path: calendar + "/metadata"}, "{}"},
		{contentkey.DeviceRequest{Method: "PUT", Path: calendar + "/objects/a.ics/guests", IfMatch: `"e1"`}, "{}"},
		{contentkey.DeviceRequest{Method: "DELETE", Path: "/api/e2ee/v1/accounts/me/inbox/inb_1"}, ""},
		{contentkey.DeviceRequest{Method: "PUT", Path: "/api/e2ee/v1/accounts/me/keyring"}, `{"replaces":"x"}`},
		{contentkey.DeviceRequest{Method: "POST", Path: "/api/subscriptions"}, `{"calendar_id":"c1","url":"https://feeds.example/a.ics"}`},
		{contentkey.DeviceRequest{Method: "PATCH", Path: "/api/subscriptions/c1"}, `{"url":"https://feeds.example/b.ics"}`},
		{contentkey.DeviceRequest{Method: "DELETE", Path: "/api/subscriptions/c1"}, ""},
		{contentkey.DeviceRequest{Method: "POST", Path: "/api/calendars/c1/refresh"}, ""},
	} {
		hdr, err := sign(c.r, c.body)
		if err != nil {
			t.Fatal(c, err)
		}
		raw, _ := base64.RawURLEncoding.DecodeString(hdr)
		var p struct {
			DeviceID string `json:"device_id"`
			TS       int64  `json:"ts"`
			Nonce    string `json:"nonce"`
			Sig      []byte `json:"sig"`
		}
		if json.Unmarshal(raw, &p) != nil || p.DeviceID != webDeviceID {
			t.Fatalf("%v: proof %s", c, raw)
		}
		want := c.r
		want.Org, want.Account, want.Device, want.Binding = activeAccount.Org, activeAccount.Account, webDeviceID, binding
		want.Body, want.TS, want.Nonce = sha256.Sum256([]byte(c.body)), p.TS, p.Nonce
		if err := dev.DeviceSign.Public().Verify(contentkey.DeviceProofLabel, want.Message(), p.Sig); err != nil {
			t.Errorf("%v: %v", c, err)
		}
	}
	for _, c := range [][3]string{
		{"POST", calendar + "/objects/a.ics"},
		{"DELETE", calendar + "/metadata"},
		{"PUT", "/api/e2ee/v1/accounts/me/slots/keyring"},
		{"POST", "/api/e2ee/v1/accounts/me/reset"},
		{"POST", "/api/e2ee/v1/outbox"},
		{"DELETE", "/api/e2ee/v1/accounts/me/inbox"},
		{"DELETE", "/api/e2ee/v1/accounts/me/inbox/inb_1/x"},
		{"PUT", "/api/e2ee/v1/accounts/me/inbox/inb_1"},
		{"DELETE", "/api/e2ee/v1/accounts/me/inbox/inb_1", "expect_parts_version=3"},
		{"POST", "/api/subscriptions/c1"},
		{"PUT", "/api/subscriptions/c1"},
		{"DELETE", "/api/subscriptions"},
		{"DELETE", "/api/subscriptions/c1/x"},
		{"DELETE", "/api/subscriptions/c1", "expect_parts_version=3"},
		{"POST", "/api/subscriptions", "x=1"},
		{"DELETE", "/api/calendars/c1/refresh"},
		{"POST", "/api/calendars/c1/import"},
		{"POST", "/api/calendars/c1/x/refresh"},
		{"PUT", calendar + "/objects/a/b.ics"},
		{"DELETE", calendar + "/objects/a.ics/guests"},
		{"PUT", calendar + "/objects/a.ics?x=1"},
		{"PUT", calendar + "/objects/a.ics", "expect_parts_version=3"},
		{"DELETE", calendar + "/objects/a.ics", "expect_parts_version=3&x=1"},
		{"DELETE", calendar + "/objects/a.ics", "x=1"},
	} {
		if _, err := sign(contentkey.DeviceRequest{Method: c[0], Path: c[1], Query: c[2]}, ""); err == nil {
			t.Errorf("signed %v", c)
		}
	}
}
