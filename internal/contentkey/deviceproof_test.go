package contentkey

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

func TestDeviceProofCoversTheRequest(t *testing.T) {
	key, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	base := DeviceRequest{Org: "org", Account: "acct", Device: "web", Binding: "session", Method: "PUT", Path: "/a", Query: "q=1",
		IfMatch: "m", IfNoneMatch: "*", Body: sha256.Sum256([]byte("body")), TS: 7, Nonce: "nonce"}
	sig, err := key.Sign(DeviceProofLabel, base.Message())
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Public().Verify(DeviceProofLabel, base.Message(), sig); err != nil {
		t.Fatalf("a good proof: %v", err)
	}
	for name, change := range map[string]func(*DeviceRequest){
		"org":           func(r *DeviceRequest) { r.Org = "" },
		"account":       func(r *DeviceRequest) { r.Account = "" },
		"device":        func(r *DeviceRequest) { r.Device = "" },
		"binding":       func(r *DeviceRequest) { r.Binding = "" },
		"method":        func(r *DeviceRequest) { r.Method = "DELETE" },
		"path":          func(r *DeviceRequest) { r.Path = "/b" },
		"query":         func(r *DeviceRequest) { r.Query = "" },
		"If-Match":      func(r *DeviceRequest) { r.IfMatch = "" },
		"If-None-Match": func(r *DeviceRequest) { r.IfNoneMatch = "" },
		"body":          func(r *DeviceRequest) { r.Body = sha256.Sum256(nil) },
		"time":          func(r *DeviceRequest) { r.TS++ },
		"nonce":         func(r *DeviceRequest) { r.Nonce = "" },
		// The same bytes split between two fields at another place.
		"field boundary": func(r *DeviceRequest) { r.Path, r.Query = "/aq", "=1" },
	} {
		changed := base
		change(&changed)
		if key.Public().Verify(DeviceProofLabel, changed.Message(), sig) == nil {
			t.Errorf("another %s passes", name)
		}
	}
}

// The signed bytes are fixed: the page in a browser may be older than the server.
func TestDeviceProofBytesAreFixed(t *testing.T) {
	r := DeviceRequest{Org: "org", Account: "acct", Device: "web", Binding: "session", Method: "PUT", Path: "/a", Query: "q=1",
		IfMatch: "m", IfNoneMatch: "*", TS: 7, Nonce: "nonce"}
	h := sha256.Sum256(append([]byte(DeviceProofLabel+"\x00"), r.Message()...))
	if got := hex.EncodeToString(h[:]); got != "c3c3f56f9b248686119a5cd146a42fd210bae3230cb44c14a568006fc78a05d7" {
		t.Errorf("proof bytes changed: %s", got)
	}
}
