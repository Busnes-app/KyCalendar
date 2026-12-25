package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// The store keeps room for records that take access away, past every other limit. So the server takes one
// only if it does: it names a device or slot that is there, and stands on its chain as a client judges it.
func TestRemovalsNameWhatIsThere(t *testing.T) {
	env := newP4Env(t)
	c := env.enroll("usr_rem", "rem@example.com", "user")
	org, me := string(env.org), c.user.ID
	devPath, slotPath := "/api/e2ee/v1/accounts/me/chains/device", "/api/e2ee/v1/accounts/me/chains/slot"
	signer := contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: me, Version: c.dev.DeviceID}
	seq := func(n int) []byte { return []byte(strconv.Itoa(n)) }
	head := func(path string) (int, []byte, [32]byte) {
		recs := c.getChain(path)
		h := recs[len(recs)-1].Hash()
		return len(recs) + 1, e2eeBindList(h[:]), h
	}
	revoke := func(id string) *httptest.ResponseRecorder {
		n, prev, h := head(devPath)
		cut, err := contentkey.EncodeCutoffs(contentkey.Cutoff{ChainID: contentkey.ChainID("device", me), Head: h, Current: true})
		if err != nil {
			t.Fatal(err)
		}
		_, raw := e2eeSignRec(t, contentkey.TypeDevice, org, signer, c.dev.DeviceSign,
			[]byte(me), seq(n), prev, []byte("revoke"), []byte(id), nil, nil, nil, cut, e2eeEmptyList(t))
		return e2eeReq(t, env.srv, c.sess, "POST", devPath, map[string]any{"record": raw}, c.proof("POST", devPath))
	}
	remove := func(id string, key *hybridsig.PrivateKey) *httptest.ResponseRecorder {
		n, prev, _ := head(slotPath)
		_, raw := e2eeSignRec(t, contentkey.TypeSlot, org, signer, key,
			[]byte(me), []byte(id), nil, nil, seq(n), prev, []byte("remove"), e2eeEmptyList(t))
		return e2eeReq(t, env.srv, c.sess, "POST", slotPath, map[string]any{"record": raw}, c.proof("POST", slotPath))
	}
	refused := func(what string, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "chain_conflict") {
			t.Errorf("%s: %d %s, want 409 chain_conflict", what, w.Code, w.Body)
		}
	}
	ok := func(what string, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", what, w.Code, w.Body)
		}
	}

	refused("a device that never was", revoke("dev-ghost"))
	if marked, err := env.st.E2EE().IsDeviceRevoked(t.Context(), env.org, me, "dev-ghost"); err != nil || marked {
		t.Errorf("a refused revoke left a mark: %v %v", marked, err)
	}
	n, prev, _ := head(devPath)
	_, add := e2eeSignRec(t, contentkey.TypeDevice, org, signer, c.dev.DeviceSign,
		[]byte(me), seq(n), prev, []byte("add"), []byte("dev-2"), e2eeKemPub(t, 20), e2eeHybridKey(t).Public().Bytes(), []byte("ios"), e2eeEmptyList(t), e2eeEmptyList(t))
	ok("a second device", e2eeReq(t, env.srv, c.sess, "POST", devPath, map[string]any{"record": add}, c.proof("POST", devPath)))
	ok("revoking it", revoke("dev-2"))
	refused("revoking it again", revoke("dev-2"))

	rec := "slot-" + me + "-rec"
	refused("a slot that never was", remove("slot-ghost", c.dev.DeviceSign))
	refused("a removal somebody else signed", remove(rec, e2eeHybridKey(t)))
	ok("removing a slot", remove(rec, c.dev.DeviceSign))
	refused("removing it again", remove(rec, c.dev.DeviceSign))

	// A new identity brings such records too, here for somebody whose bundle names both chains' ends. The new
	// bundle names the last record of each, so it is signed anew.
	c = env.enroll("usr_new", "new@example.com", "user")
	me = c.user.ID
	dir := c.fetchDir(c)[me]
	_, _, h := head(devPath)
	rs, err := contentkey.ResetIdentity(contentkey.ResetIdentityIn{
		Org: org, Account: me, Email: c.user.Email, NewDeviceID: "dev-reset", NewClientKind: "android",
		NewDeviceSlotID: "slot-reset", NewRecoverySlotID: "slot-reset-rec", Bundles: dir.Bundles, Devices: dir.Devices, Slots: c.fetchSlotChain(),
		DeviceRevokeCutoffs: map[string][]contentkey.Cutoff{c.dev.DeviceID: {{ChainID: contentkey.ChainID("device", me), Head: h, Current: true}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	newID := contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: me, Version: fmt.Sprint(rs.Device.IdentityVer)}
	reset := func(devices, slots []contentkey.Record) *httptest.ResponseRecorder {
		t.Helper()
		b := rs.Bundle
		fields := slices.Clone(b.Fields)
		for i, f := range fields {
			for was, now := range map[*contentkey.Record]contentkey.Record{&rs.DeviceRecords[len(rs.DeviceRecords)-1]: devices[len(devices)-1], &rs.SlotRecords[len(rs.SlotRecords)-1]: slots[len(slots)-1]} {
				if old, next := was.Hash(), now.Hash(); string(f) == string(old[:]) {
					fields[i] = next[:]
				}
			}
		}
		_, bundle := e2eeSignRec(t, b.Type, b.Scope, newID, rs.Device.IdentitySign, fields...)
		raws := func(rs []contentkey.Record) (out [][]byte) {
			for _, r := range rs {
				out = append(out, r.Encode())
			}
			return out
		}
		const path = "/api/e2ee/v1/accounts/me/reset"
		return e2eeReq(t, env.srv, c.sess, "POST", path, map[string]any{"bundle_record": bundle, "device_records": raws(devices), "slot_records": raws(slots)}, c.proof("POST", path))
	}
	after := func(rs []contentkey.Record, field string) ([]byte, []byte) {
		last := rs[len(rs)-1]
		h := last.Hash()
		return seq(int(last.FieldInt(field)) + 1), e2eeBindList(h[:])
	}
	dn, dprev := after(rs.DeviceRecords, "device sequence")
	cut, err := contentkey.EncodeCutoffs(contentkey.Cutoff{ChainID: contentkey.ChainID("device", me), Head: h, Current: true})
	if err != nil {
		t.Fatal(err)
	}
	ghost, _ := e2eeSignRec(t, contentkey.TypeDevice, org, newID, rs.Device.IdentitySign,
		[]byte(me), dn, dprev, []byte("revoke"), []byte("dev-ghost"), nil, nil, nil, cut, e2eeEmptyList(t))
	refused("a new identity that revokes a device that never was", reset(append(slices.Clone(rs.DeviceRecords), ghost), rs.SlotRecords))
	sn, sprev := after(rs.SlotRecords, "descriptor sequence")
	ghost, _ = e2eeSignRec(t, contentkey.TypeSlot, org, newID, rs.Device.IdentitySign,
		[]byte(me), []byte("slot-ghost"), nil, nil, sn, sprev, []byte("remove"), e2eeEmptyList(t))
	refused("a new identity that removes a slot that never was", reset(rs.DeviceRecords, append(slices.Clone(rs.SlotRecords), ghost)))
	ok("a new identity", reset(rs.DeviceRecords, rs.SlotRecords))
}

// Whoever reaches a limit on key material is told which one, not that their storage is full.
func TestKeyLimitIsNamed(t *testing.T) {
	env := newP4Env(t)
	c := env.enroll("usr_lim", "lim@example.com", "user")
	put := func(id string) *httptest.ResponseRecorder {
		path := "/api/e2ee/v1/accounts/me/slots/" + id
		return e2eeReq(t, env.srv, c.sess, "PUT", path, map[string]any{"kind": "passkey", "wrapped": []byte("w"), "public_key": e2eeKemPub(t, 12)}, c.proof("PUT", path))
	}
	for i := range 62 { // enrollment made two
		if err := env.st.E2EE().UpsertAccountKeySlot(t.Context(), env.org, store.E2EEKeySlot{UserID: c.user.ID, SlotID: "s" + strconv.Itoa(i), Kind: "passkey"}); err != nil {
			t.Fatal(err)
		}
	}
	const text = "The limit on key changes is reached, so no person and no device can be added here."
	if w := put("another"); w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), text) || !strings.Contains(w.Body.String(), `"code":"quota"`) {
		t.Errorf("a 65th slot: %d %s, want 507 with %q", w.Code, w.Body, text)
	}
	if w := put("s1"); w.Code != http.StatusOK {
		t.Errorf("one of the 64 again: %d %s", w.Code, w.Body)
	}
}
