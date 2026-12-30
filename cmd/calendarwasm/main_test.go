//go:build js && wasm

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"syscall/js"
	"testing"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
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
	identity := make([]byte, 64)
	rand.Read(identity)
	payload := keyringPayload(t, identity)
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
		opened, err := metadata(id, c)
		if err != nil {
			t.Fatalf("open collection %s: %v", id, err)
		}
		if name := opened.(map[string]any)["name"]; name != "Calendar" && name != "Tasks" {
			t.Fatalf("open collection %s: %v", id, err)
		}
	}
	if _, err := metadata("tasks", batch.Calendar); err == nil {
		t.Fatal("accepted another collection's metadata")
	}
	for id, c := range map[string]*contentkey.WebEnrollmentCalendar{"personal": batch.Calendar, "tasks": batch.Tasks} {
		collection, _ := json.Marshal(personalSnapshot{ID: id, Chain: [][]byte{c.Create}, WrapRecord: c.WrapRecord, WrappedSeed: c.WrappedSeed})
		kind, draft := ical.CompEvent, itemDraft{Title: "Private title", Notes: "Private note", Start: "2026-12-20T12:00:00Z", End: "2026-12-20T12:45:00Z"}
		if id == "tasks" {
			kind, draft.Start = ical.CompToDo, "2026-12-20"
		}
		item := personalItem{UID: "item-1", Component: kind}
		i, _ := json.Marshal(item)
		d, _ := json.Marshal(draft)
		body, err := writePersonalItem([][]byte{collection, i, d})
		if err != nil {
			t.Fatal(err)
		}
		wire := body.(map[string]any)
		item.Skeleton = wire["skeleton"].(string)
		item.Sealed = wasmBytes(t, wire["sealed"].(js.Value))
		raw := []byte(item.Skeleton)
		cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
		if err != nil {
			t.Fatal(err)
		}
		component, uid, err := calendar.ValidateObject(cal)
		if err != nil || component != kind || uid != item.UID || skeleton.ValidateV2(raw) != nil || bytes.Contains(raw, []byte("Private")) || bytes.Contains(item.Sealed, []byte("Private")) {
			t.Fatal("invalid personal item wire")
		}
		i, _ = json.Marshal(item)
		v, err := readPersonalItem([][]byte{collection, i})
		if err != nil || v.(map[string]any)["title"] != draft.Title {
			t.Fatal("failed to open own item", err)
		}
		item.UID = "other-uid"
		i, _ = json.Marshal(item)
		if _, err := readPersonalItem([][]byte{collection, i}); err == nil {
			t.Fatal("opened item under another UID")
		}
		item.UID = uid
		item.Sealed[len(item.Sealed)-1] ^= 1
		i, _ = json.Marshal(item)
		if _, err := writePersonalItem([][]byte{collection, i, d}); err == nil {
			t.Fatal("overwrote an unauthenticated item")
		}
	}
	binding := strings.Repeat("a", 64)
	createInput, _ := json.Marshal(map[string]string{"id": "additional", "name": "Private collection", "component": "VTODO", "binding": binding})
	raw, err := createPersonalCalendar([][]byte{createInput})
	if err != nil {
		t.Fatal(err)
	}
	requestFields := raw.(map[string]any)
	var collection struct {
		Chain    []byte `json:"chain_record"`
		Wrap     []byte `json:"wrap_record"`
		Seed     []byte `json:"wrapped_seed"`
		Metadata []byte `json:"sealed_metadata"`
	}
	body := requestFields["body"].(string)
	if strings.Contains(body, "Private collection") || json.Unmarshal([]byte(body), &collection) != nil {
		t.Fatal("invalid sealed collection")
	}
	opened, err := metadata("additional", &contentkey.WebEnrollmentCalendar{Create: collection.Chain, WrapRecord: collection.Wrap, WrappedSeed: collection.Seed, Metadata: collection.Metadata})
	if err != nil || opened.(map[string]any)["name"] != "Private collection" {
		t.Fatal("could not open created collection", err)
	}
	// Only a collection made for a subscription carries the sealed feed marker.
	isFeed := func(id string, feed bool) bool {
		in, _ := json.Marshal(map[string]any{"id": id, "name": "Holidays", "component": "VEVENT", "binding": binding, "feed": feed})
		out, err := createPersonalCalendar([][]byte{in})
		if err != nil {
			t.Fatal(err)
		}
		var c struct {
			Chain    []byte `json:"chain_record"`
			Wrap     []byte `json:"wrap_record"`
			Seed     []byte `json:"wrapped_seed"`
			Metadata []byte `json:"sealed_metadata"`
		}
		json.Unmarshal([]byte(out.(map[string]any)["body"].(string)), &c)
		collection, err := activeAccount.OpenCollection(personalSnapshot{ID: id, Chain: [][]byte{c.Chain}, WrapRecord: c.Wrap, WrappedSeed: c.Seed, Metadata: c.Metadata})
		if err != nil {
			t.Fatal(err)
		}
		return collection.Feed()
	}
	if !isFeed("outside", true) || isFeed("inside", false) {
		t.Fatal("feed marker")
	}
	proofJSON, err := base64.RawURLEncoding.DecodeString(requestFields["proof"].(string))
	var proof struct {
		Device string `json:"device_id"`
		TS     int64
		Nonce  string
		Sig    []byte
	}
	if err != nil || json.Unmarshal(proofJSON, &proof) != nil || proof.Device != webDeviceID {
		t.Fatal("invalid create proof")
	}
	pub, ok := activeAccount.Directory["local-member"].Devices.DeviceKey(proof.Device)
	if !ok {
		t.Fatal("no signer")
	}
	check := func(binding, body string) error {
		signed := contentkey.DeviceRequest{Org: "org-a", Account: "local-member", Device: proof.Device, Binding: binding, Method: "POST",
			Path: "/api/e2ee/v1/calendars", Body: sha256.Sum256([]byte(body)), TS: proof.TS, Nonce: proof.Nonce}
		return pub.Verify(contentkey.DeviceProofLabel, signed.Message(), proof.Sig)
	}
	sent := requestFields["body"].(string)
	if check(binding, sent) != nil || check(strings.Repeat("b", 64), sent) == nil || check(binding, "{}") == nil {
		t.Fatal("collection create proof did not bind its session and body")
	}
	accountSeed := activeAccount.AccountSeed
	if len(accountSeed) != 32 || bytes.Equal(accountSeed, payload[1:33]) {
		t.Fatal("account and slot seeds must be independent")
	}
	wipeAccount()
	if !bytes.Equal(accountSeed, make([]byte, 32)) || activeAccount.AccountSeed != nil {
		t.Fatal("account survived wipe")
	}
	// Neither a different device nor a substituted account wrap unlocks the snapshot.
	wrong := bytes.Clone(payload)
	wrong[65] ^= 1
	if open(wrong) == nil {
		t.Fatal("accepted different device signer")
	}
	snapshot.Pins[0].Sealed[0] ^= 1
	if open(payload) == nil || activeAccount.Account != "" {
		t.Fatal("unlocked with damaged pin payload")
	}
	snapshot.Pins[0].Sealed[0] ^= 1
	snapshot.AccountWrap[0] ^= 1
	if open(payload) == nil {
		t.Fatal("accepted changed account wrap")
	}
	if activeAccount.Org != "" {
		t.Fatal("failed unlock retained keys")
	}
}

// A panic is an error of that one call: the module goes on.
func TestPanicIsAnError(t *testing.T) {
	bad := operation(0, func([][]byte) (any, error) { panic("x") })
	defer bad.Release()
	if out := bad.Invoke(); out.Get("error").String() != "Calendar operation failed" {
		t.Fatalf("after a panic: %v", out)
	}
	good := operation(0, func([][]byte) (any, error) { return "on", nil })
	defer good.Release()
	if out := good.Invoke().String(); out != "on" {
		t.Fatalf("the next call: %s", out)
	}
}
