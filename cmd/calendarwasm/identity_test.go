//go:build js && wasm

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"syscall/js"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// keyringPayload is a version-2 keyring plaintext for identity: four fresh seeds and the
// identity's fingerprint, as the page builds it.
func keyringPayload(t *testing.T, identity []byte) []byte {
	t.Helper()
	p := make([]byte, clientcore.PayloadLen)
	p[0] = 2
	rand.Read(p[1:129])
	fp, err := enrollmentIdentity([][]byte{identity})
	if err != nil {
		t.Fatal(err)
	}
	copy(p[129:], wasmBytes(t, fp.(js.Value)))
	return p
}

// Whoever can write the stored records can mint a new identity and sign bundle, device and slot
// chains that reuse this browser's public slot and device keys, plus an account wrap to the slot
// key. Unlock must refuse: the keyring payload pins the enrolled identity.
func TestUnlockRefusesASubstitutedIdentity(t *testing.T) {
	defer wipeAccount()
	identity := make([]byte, 64)
	rand.Read(identity)
	payload := keyringPayload(t, identity)
	slot, device, signer, err := clientcore.BrowserKeys(payload)
	if err != nil {
		t.Fatal(err)
	}
	enroll := func(id *hybridsig.PrivateKey) *contentkey.WebEnrollment {
		b, err := contentkey.BuildWebEnrollment(contentkey.WebEnrollmentInput{Org: "org-a", Account: "member", Email: "member@example.test",
			CalendarID: "personal", TaskListID: "tasks",
			Device:     contentkey.Device{ID: webDeviceID, Kind: contentkey.ClientWebKeyring, XWing: device.PublicKey(), Signing: signer.Public().Bytes()},
			SlotPublic: slot.PublicKey(), Wrapped: []byte{1}}, id)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	unlock := func(b *contentkey.WebEnrollment) error {
		body, _ := json.Marshal(accountSnapshot{Org: "org-a", Account: "member", Bundles: [][]byte{b.Bundle}, Devices: [][]byte{b.Device},
			Slots: [][]byte{b.Descriptor}, Pins: []pinSnapshot{{Record: b.Pins, Sealed: b.PinsSealed, AccountKeyVersion: 1}},
			AccountWrap: b.AccountWrap, AccountWrapRecord: b.AccountWrapRecord, InboxWrap: b.InboxWrap})
		_, err := unlockAccount([][]byte{body, bytes.Clone(payload)})
		return err
	}
	enrolled, err := hybridsig.FromSeeds(identity[:32], identity[32:])
	if err != nil {
		t.Fatal(err)
	}
	if err := unlock(enroll(enrolled)); err != nil {
		t.Fatalf("the enrolled identity does not unlock: %v", err)
	}
	other, _ := hybridsig.Generate()
	if err := unlock(enroll(other)); err == nil || activeAccount.Account != "" {
		t.Fatal("unlocked records signed by a substituted identity")
	}
	// Enrollment refuses a payload whose fingerprint isn't the identity it signs with.
	wrong := bytes.Clone(payload)
	wrong[clientcore.PayloadLen-1] ^= 1
	scope := []byte(`{"org":"org-a","account":"member","email":"member@example.test","subject":"m","code":"c","pk":"p","calendarID":"personal","taskListID":"tasks"}`)
	if _, err := enrollmentRequest([][]byte{scope, wrong, identity, []byte{1}, make([]byte, 32)}); err == nil {
		t.Fatal("enrolled with a payload pinning another identity")
	}
}
