//go:build js && wasm

package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// The page gets proofs only for sealed object and metadata writes, each signed for its method,
// path and session binding.
func TestWriteProof(t *testing.T) {
	itemSetup(t)
	binding := strings.Repeat("ab", 32)
	sign := func(method, path string) (string, error) {
		req, _ := json.Marshal(map[string]string{"Method": method, "Path": path, "Binding": binding})
		out, err := writeProof([][]byte{req})
		if err != nil {
			return "", err
		}
		return out.(string), nil
	}
	dev, err := activeAccount.device()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{
		{"PUT", "/api/e2ee/v1/calendars/c1/objects/a b.ics"},
		{"DELETE", "/api/e2ee/v1/calendars/c1/objects/a.ics"},
		{"PUT", "/api/e2ee/v1/calendars/c1/metadata"},
		{"PUT", "/api/e2ee/v1/calendars/c1/objects/a.ics/guests"},
	} {
		hdr, err := sign(c[0], c[1])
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
		msg := contentkey.DeviceProofMessage(activeAccount.Org, activeAccount.Account, webDeviceID, c[0], c[1], binding, p.TS, p.Nonce)
		if err := dev.DeviceSign.Public().Verify(contentkey.DeviceProofLabel, msg, p.Sig); err != nil {
			t.Errorf("%v: %v", c, err)
		}
	}
	for _, c := range [][2]string{
		{"POST", "/api/e2ee/v1/calendars/c1/objects/a.ics"},
		{"DELETE", "/api/e2ee/v1/calendars/c1/metadata"},
		{"PUT", "/api/e2ee/v1/accounts/me/slots/keyring"},
		{"POST", "/api/e2ee/v1/accounts/me/reset"},
		{"PUT", "/api/e2ee/v1/calendars/c1/objects/a/b.ics"},
		{"DELETE", "/api/e2ee/v1/calendars/c1/objects/a.ics/guests"},
		{"PUT", "/api/e2ee/v1/calendars/c1/objects/a.ics?x=1"},
	} {
		if _, err := sign(c[0], c[1]); err == nil {
			t.Errorf("signed %v", c)
		}
	}
}
