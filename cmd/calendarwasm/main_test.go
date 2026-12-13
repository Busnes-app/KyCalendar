//go:build js && wasm

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"syscall/js"
	"testing"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

func wasmBytes(t *testing.T, value js.Value) []byte {
	t.Helper()
	if !value.InstanceOf(js.Global().Get("Uint8Array")) {
		t.Fatal("expected bytes from Wasm")
	}
	out := make([]byte, value.Length())
	js.CopyBytesToGo(out, value)
	return out
}

func TestBrowserHandoffAdapter(t *testing.T) {
	gen := operation(0, generate)
	defer gen.Release()
	key := gen.Invoke()
	public, err := xwing.ParsePublicKey(wasmBytes(t, key.Get("publicKey")))
	if err != nil {
		t.Fatal(err)
	}
	info, aad, secret := []byte("handoff info"), []byte("bound coordinates"), []byte("fixture")
	ct, err := xwing.Seal(public, info, aad, secret)
	if err != nil {
		t.Fatal(err)
	}
	open := operation(4, openHandoff)
	defer open.Release()
	if !bytes.Equal(wasmBytes(t, open.Invoke(key.Get("seed"), copyOut(info), copyOut(aad), copyOut(ct))), secret) {
		t.Fatal("handoff did not open")
	}
	if open.Invoke(key.Get("seed"), copyOut(info), copyOut(nil), copyOut(ct)).Get("error").Type() != js.TypeString {
		t.Fatal("accepted wrong coordinates")
	}
	if open.Invoke(js.Null()).Get("error").Type() != js.TypeString {
		t.Fatal("accepted invalid arguments")
	}
}

func TestPersonalBaseBridge(t *testing.T) {
	seed := bytes.Repeat([]byte{7}, 32)
	scope := []byte(`{"org":"a","calendar":"personal","uid":"object-1","version":1,"sequence":"1"}`)
	plaintext := []byte("fixture calendar base")
	cipher, err := sealBase([][]byte{seed, scope, plaintext})
	if err != nil {
		t.Fatal(err)
	}
	wire := wasmBytes(t, cipher.(js.Value))
	if bytes.Contains(wire, plaintext) {
		t.Fatal("plaintext in sealed base")
	}
	plain, err := openBase([][]byte{seed, scope, wire})
	if err != nil || !bytes.Equal(wasmBytes(t, plain.(js.Value)), plaintext) {
		t.Fatal("wrong base after opening")
	}
	if _, err := openBase([][]byte{seed, bytes.Replace(scope, []byte("object-1"), []byte("object-2"), 1), wire}); err == nil {
		t.Fatal("opened base of another object")
	}
}

func TestKeyringEnrollmentAndReload(t *testing.T) {
	scope := []byte(`{"org":"org-a","account":"local-member","email":"member@example.test","subject":"member","code":"spent","pk":"recipient","calendarID":"personal","taskListID":"tasks"}`)
	payload := make([]byte, 129)
	rand.Read(payload)
	payload[0] = 1
	identity := make([]byte, 64)
	rand.Read(identity)
	capability := make([]byte, 32)
	rand.Read(capability)
	wrapped := append([]byte{1, 0, 0, 0, 1}, bytes.Repeat([]byte{9}, 64)...)
	result, err := enrollmentRequest([][]byte{scope, payload, identity, wrapped, capability})
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Batch contentkey.WebEnrollment `json:"batch"`
		contentkey.EnrollmentCommitment
	}
	if err := json.Unmarshal(wasmBytes(t, result.(js.Value)), &request); err != nil {
		t.Fatal(err)
	}
	clear(identity)
	batch := &request.Batch
	if !batch.VerifyCommitment(request.EnrollmentCommitment, capability, "org-a", "member", "spent", "recipient") {
		t.Fatal("server rejected browser commitment")
	}
	if _, err := batch.Verify("org-a", "local-member", "member@example.test"); err != nil {
		t.Fatal(err)
	}
	snapshot := accountSnapshot{Org: "org-a", Account: "local-member", Bundles: [][]byte{batch.Bundle}, Devices: [][]byte{batch.Device}, Slots: [][]byte{batch.Descriptor}, Pins: []pinSnapshot{{Record: batch.Pins, Sealed: batch.PinsSealed, AccountKeyVersion: 1}}, AccountWrap: batch.AccountWrap, AccountWrapRecord: batch.AccountWrapRecord, InboxWrap: batch.InboxWrap}
	open := func(p []byte) error {
		body, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		_, err = unlockAccount([][]byte{body, p})
		return err
	}
	if err := open(payload); err != nil {
		t.Fatal(err)
	}
	metadata := func(id string, c *contentkey.WebEnrollmentCalendar) (any, error) {
		t.Helper()
		wire, err := json.Marshal(map[string]any{"id": id, "chain": [][]byte{c.Create}, "wrapRecord": c.WrapRecord, "wrappedSeed": c.WrappedSeed, "metadata": c.Metadata})
		if err != nil {
			t.Fatal(err)
		}
		return personalMetadata([][]byte{wire})
	}
	for id, c := range map[string]*contentkey.WebEnrollmentCalendar{"personal": batch.Calendar, "tasks": batch.Tasks} {
		name, err := metadata(id, c)
		if err != nil || (name != "Calendar" && name != "Tasks") {
			t.Fatalf("open collection %s: %v", id, err)
		}
	}
	if _, err := metadata("tasks", batch.Calendar); err == nil {
		t.Fatal("accepted another collection's metadata")
	}
	accountSeed := activeAccount.accountSeed
	if len(accountSeed) != 32 || bytes.Equal(accountSeed, payload[1:33]) {
		t.Fatal("account and slot seeds must be independent")
	}
	wipeAccount()
	if !bytes.Equal(accountSeed, make([]byte, 32)) || activeAccount.accountSeed != nil {
		t.Fatal("account survived wipe")
	}
	// Neither a different device nor a substituted account wrap unlocks the snapshot.
	wrong := bytes.Clone(payload)
	wrong[65] ^= 1
	if open(wrong) == nil {
		t.Fatal("accepted different device signer")
	}
	snapshot.Pins[0].Sealed[0] ^= 1
	if open(payload) == nil || activeAccount.account != "" {
		t.Fatal("unlocked with damaged pin payload")
	}
	snapshot.Pins[0].Sealed[0] ^= 1
	snapshot.AccountWrap[0] ^= 1
	if open(payload) == nil {
		t.Fatal("accepted changed account wrap")
	}
	if activeAccount.org != "" {
		t.Fatal("failed unlock retained keys")
	}
}
