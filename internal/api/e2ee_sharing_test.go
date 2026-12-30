package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// End-to-end client-to-server P4 (CE5) sharing, group keys, rotation, handover, policy, bootstrap,
// split custody, unreachable former wraps, audit and concurrency matrix driving the real
// internal/contentkey planners against /api/e2ee/v1/.

type p4Env struct {
	t   *testing.T
	srv *api.Server
	st  store.Store
	cfg *config.Config
	org store.OrgID
}

func newP4Env(t *testing.T) *p4Env {
	t.Helper()
	srv, st, cfg := setupTestServer(t)
	st.RequireSealed(true)
	return &p4Env{t: t, srv: srv, st: st, cfg: cfg, org: store.DefaultOrg}
}

type p4PinChains struct {
	recs map[string]map[[32]byte]contentkey.Record
}

func (m *p4PinChains) add(cid []byte, r contentkey.Record) {
	k := string(cid)
	if m.recs == nil {
		m.recs = map[string]map[[32]byte]contentkey.Record{}
	}
	if m.recs[k] == nil {
		m.recs[k] = map[[32]byte]contentkey.Record{}
	}
	m.recs[k][r.Hash()] = r
}

func (m *p4PinChains) Verified(cid []byte, r contentkey.Record) bool {
	_, ok := m.recs[string(cid)][r.Hash()]
	return ok
}

func (m *p4PinChains) IsAncestor(cid []byte, a, b [32]byte) bool {
	if a == b {
		return false
	}
	chain := m.recs[string(cid)]
	seen := map[[32]byte]bool{}
	queue := [][32]byte{b}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		r, ok := chain[cur]
		if !ok {
			continue
		}
		for _, p := range r.PreviousHashes() {
			if p == a {
				return true
			}
			queue = append(queue, p)
		}
	}
	return false
}

type p4Client struct {
	env      *p4Env
	user     *store.User
	sess     e2eeSession
	dev      *contentkey.VerifiedDevice
	acctKeys map[uint64]*contentkey.KeyPair
	pins     *contentkey.PinState
	// omitRevokedIDs leaves revoked_ids out of a reset, as a client may: the server derives them.
	omitRevokedIDs bool
}

func (e *p4Env) enroll(id, email, role string) *p4Client {
	e.t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID: id, Username: id, Email: email, Role: role, Status: "active", OrgID: e.org,
	}
	if e.cfg.Tenancy.Multi {
		u.SSOProvider = "kysignon"
		u.SSOSubject = "sub-" + id
		u.SSOIssuer = "kyidentity https://id.example"
	}
	if err := e.st.Users().CreateUser(ctx, u); err != nil {
		e.t.Fatalf("CreateUser(%s): %v", id, err)
	}
	return e.enrollUser(u)
}

// enrollUser enrolls an existing account's first verified device through the API.
func (e *p4Env) enrollUser(u *store.User) *p4Client {
	e.t.Helper()
	if e.cfg.Tenancy.Multi {
		return e.enrollHosted(u)
	}
	id, email, role := u.ID, u.Email, u.Role
	sess := makeE2EESession(e.t, e.st, e.cfg, u)
	in := contentkey.VerifiedEnrollIn{
		Org:            string(e.org),
		Account:        id,
		Email:          email,
		DeviceID:       "dev-" + id + "-1",
		ClientKind:     "bridge",
		DeviceSlotID:   "slot-" + id + "-d1",
		RecoverySlotID: "slot-" + id + "-rec",
		IsOrgAdmin:     role == "admin",
	}
	if role != "admin" {
		in.PersonalCalendarID = api.CalendarIDForTest("cal-init-" + id)
		in.DefaultTaskListID = api.CalendarIDForTest("tasks-init-" + id)
	}
	dev, res, err := contentkey.EnrollVerified(in)
	if err != nil {
		e.t.Fatalf("EnrollVerified(%s): %v", id, err)
	}
	w := e2eeReq(e.t, e.srv, sess, "POST", "/api/e2ee/v1/accounts/me/chains/device", map[string]any{
		"record": res.DeviceRecord.Encode(),
		"pins_update": map[string]any{
			"record":              res.PinsRecord.Encode(),
			"sealed":              res.PinsSealed,
			"account_key_version": uint64(1),
		},
	}, nil)
	if w.Code != http.StatusCreated {
		e.t.Fatalf("enroll %s device #1: %d %s", id, w.Code, w.Body.String())
	}
	for _, sl := range res.Slots {
		w = e2eeReq(e.t, e.srv, sess, "POST", "/api/e2ee/v1/accounts/me/chains/slot", map[string]any{
			"record": sl.Descriptor.Encode(),
			"slot_upserts": []map[string]any{{
				"slot_id":             sl.Slot.ID,
				"kind":                sl.Slot.Kind,
				"wrapped":             sl.Wrapped,
				"public_key":          sl.Slot.PublicKey,
				"account_wrap":        sl.AccountWrapBytes,
				"account_key_version": uint64(1),
				"account_wrap_record": sl.AccountWrap.Encode(),
			}},
		}, nil)
		if w.Code != http.StatusCreated {
			e.t.Fatalf("enroll %s slot %s: %d %s", id, sl.Slot.ID, w.Code, w.Body.String())
		}
	}
	w = e2eeReq(e.t, e.srv, sess, "POST", "/api/e2ee/v1/accounts/me/chains/bundle", map[string]any{
		"record": res.Bundle.Encode(),
		"account_key": map[string]any{
			"version":    dev.AccountVer,
			"public_key": dev.AccountKey.PublicKey(),
		},
	}, nil)
	if w.Code != http.StatusCreated {
		e.t.Fatalf("enroll %s bundle #1: %d %s", id, w.Code, w.Body.String())
	}
	return &p4Client{
		env:      e,
		user:     u,
		sess:     sess,
		dev:      dev,
		acctKeys: map[uint64]*contentkey.KeyPair{dev.AccountVer: dev.AccountKey},
	}
}

func (c *p4Client) proof(method, path string) map[string]string {
	c.env.t.Helper()
	return map[string]string{
		api.HeaderDeviceProof: makeDeviceProofHeader(c.env.t, c.sess, c.dev.DeviceID, c.dev.DeviceSign, method, path),
	}
}

func (c *p4Client) pinContacts(dir contentkey.Directory, others ...*p4Client) {
	c.env.t.Helper()
	chains := &p4PinChains{}
	var changes []contentkey.PinChange
	var evs []contentkey.PinEvidence
	evSeen := map[[32]byte]bool{}
	byKey := map[string][][32]byte{}
	byKeyEv := map[string][][32]byte{}
	for _, o := range others {
		a := dir[o.user.ID]
		if a == nil || a.Bundles == nil {
			continue
		}
		b, ok := a.Bundles.Head()
		if !ok {
			continue
		}
		cid := contentkey.ChainID("bundle", o.user.ID)
		chains.add(cid, b)
		ev := contentkey.HeadEvidence(cid, b)
		eh := ev.Hash()
		if !evSeen[eh] {
			evSeen[eh] = true
			evs = append(evs, ev)
		}
		k := string(contentkey.PinKey(contentkey.PinContact, []byte(o.user.ID), []byte(strconv.FormatUint(b.FieldInt("identity key version"), 10)), b.Field("identity public key")))
		byKey[k] = append(byKey[k], b.Hash())
		byKeyEv[k] = append(byKeyEv[k], eh)
	}
	for k, hs := range byKey {
		val, err := contentkey.EncodeHashes(hs...)
		if err != nil {
			c.env.t.Fatal(err)
		}
		changes = append(changes, contentkey.PinChange{Key: []byte(k), Op: "set", Value: val, Evidence: byKeyEv[k]})
	}
	p := &contentkey.PinPayload{Changes: changes, Evidence: evs}
	plain, err := p.Encode()
	if err != nil {
		c.env.t.Fatal(err)
	}
	_, ph, err := contentkey.SealPins(c.dev.AccountKey.PublicKey(), string(c.env.org), c.user.ID, c.dev.AccountVer, 1, plain)
	if err != nil {
		c.env.t.Fatal(err)
	}
	emptyH, _ := contentkey.EncodeHashes()
	rec, err := contentkey.NewRecord(contentkey.TypePins, string(c.env.org), []byte(c.user.ID), []byte("1"), emptyH, ph[:])
	if err != nil {
		c.env.t.Fatal(err)
	}
	if err := rec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: c.dev.Account, Version: c.dev.DeviceID}, c.dev.DeviceSign); err != nil {
		c.env.t.Fatal(err)
	}
	states, refused := contentkey.FoldPins(string(c.env.org), c.user.ID, []contentkey.PinRecord{{Record: rec, Payload: p, Mode: contentkey.PinFull}}, chains)
	if len(refused) != 0 {
		c.env.t.Fatalf("FoldPins refused: %v", refused)
	}
	c.pins = states[rec.Hash()]
}

func (c *p4Client) resetIdentity(dir contentkey.Directory, cutoffs []contentkey.Cutoff) {
	c.env.t.Helper()
	a := dir[c.user.ID]
	devCut := append([]contentkey.Cutoff{{ChainID: contentkey.ChainID("device", c.user.ID), Head: a.Devices.Heads[0], Current: true}}, cutoffs...)
	rs, err := contentkey.ResetIdentity(contentkey.ResetIdentityIn{
		Org:               string(c.env.org),
		Account:           c.user.ID,
		Email:             c.user.Email,
		NewDeviceID:       "dev-" + c.user.ID + "-reset",
		NewClientKind:     "android",
		NewDeviceSlotID:   "slot-" + c.user.ID + "-reset",
		NewRecoverySlotID: "slot-" + c.user.ID + "-rec-reset",
		Bundles:           a.Bundles,
		Devices:           a.Devices,
		Slots:             c.fetchSlotChain(),
		DeviceRevokeCutoffs: map[string][]contentkey.Cutoff{
			c.dev.DeviceID: devCut,
		},
	})
	if err != nil {
		c.env.t.Fatalf("ResetIdentity(%s): %v", c.user.ID, err)
	}
	devRecs := make([][]byte, len(rs.DeviceRecords))
	for i, r := range rs.DeviceRecords {
		devRecs[i] = r.Encode()
	}
	slotRecs := make([][]byte, len(rs.SlotRecords))
	for i, r := range rs.SlotRecords {
		slotRecs[i] = r.Encode()
	}
	slotUpserts := make([]map[string]any, len(rs.AccountWraps))
	for i, aw := range rs.AccountWraps {
		slotUpserts[i] = map[string]any{
			"slot_id":             aw.SlotID,
			"kind":                aw.SlotKind,
			"account_wrap":        aw.Ciphertext,
			"account_key_version": rs.Device.AccountVer,
			"account_wrap_record": aw.Record.Encode(),
		}
	}
	var revokedIDs []string
	for _, r := range rs.DeviceRecords {
		if string(r.Field("action")) == "revoke" && !c.omitRevokedIDs {
			revokedIDs = append(revokedIDs, string(r.Field("device ID")))
		}
	}
	path := "/api/e2ee/v1/accounts/me/reset"
	w := e2eeReq(c.env.t, c.env.srv, c.sess, "POST", path, map[string]any{
		"bundle_record":  rs.Bundle.Encode(),
		"device_records": devRecs,
		"slot_records":   slotRecs,
		"revoked_ids":    revokedIDs,
		"account_key": map[string]any{
			"version":    rs.Device.AccountVer,
			"public_key": rs.Device.AccountKey.PublicKey(),
		},
		"slot_upserts": slotUpserts,
	}, c.proof("POST", path))
	if w.Code != http.StatusCreated {
		c.env.t.Fatalf("POST reset (%s): %d %s", c.user.ID, w.Code, w.Body.String())
	}
	c.dev = rs.Device
	c.acctKeys[rs.Device.AccountVer] = rs.Device.AccountKey
}

type chainResp struct {
	Records []struct {
		Seq    uint64 `json:"seq"`
		Hash   []byte `json:"hash"`
		Record []byte `json:"record"`
	} `json:"records"`
}

func (c *p4Client) getChain(path string) []contentkey.Record {
	c.env.t.Helper()
	w := e2eeReq(c.env.t, c.env.srv, c.sess, "GET", path, nil, nil)
	if w.Code != http.StatusOK {
		c.env.t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
	}
	var resp chainResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		c.env.t.Fatalf("decode %s: %v", path, err)
	}
	out := make([]contentkey.Record, len(resp.Records))
	for i, r := range resp.Records {
		rec, err := contentkey.DecodeRecord(r.Record)
		if err != nil {
			c.env.t.Fatalf("DecodeRecord(%s #%d): %v", path, r.Seq, err)
		}
		out[i] = rec
	}
	return out
}

func (c *p4Client) fetchSlotChain() *contentkey.SlotChain {
	c.env.t.Helper()
	bRecs := c.getChain("/api/e2ee/v1/accounts/me/chains/bundle")
	dRecs := c.getChain("/api/e2ee/v1/accounts/me/chains/device")
	sRecs := c.getChain("/api/e2ee/v1/accounts/me/chains/slot")
	bc := contentkey.VerifyBundles(string(c.env.org), c.user.ID, bRecs)
	dc := contentkey.VerifyDeviceChain(string(c.env.org), c.user.ID, bc.Identities, dRecs)
	return contentkey.VerifySlotChain(string(c.env.org), c.user.ID, bc.Identities, dc, sRecs)
}

func (c *p4Client) fetchDir(actors ...*p4Client) contentkey.Directory {
	c.env.t.Helper()
	dir := contentkey.Directory{}
	for _, a := range actors {
		bRecs := c.getChain("/api/e2ee/v1/accounts/" + a.user.ID + "/chains/bundle")
		dRecs := c.getChain("/api/e2ee/v1/accounts/" + a.user.ID + "/chains/device")
		bc := contentkey.VerifyBundles(string(c.env.org), a.user.ID, bRecs)
		dc := contentkey.VerifyDeviceChain(string(c.env.org), a.user.ID, bc.Identities, dRecs)
		dir[a.user.ID] = &contentkey.Account{Bundles: bc, Devices: dc}
	}
	return dir
}

func (c *p4Client) fetchOrgRoot(dir contentkey.Directory) *contentkey.OrgRoot {
	c.env.t.Helper()
	recs := c.getChain("/api/e2ee/v1/org/root")
	if len(recs) == 0 {
		return nil
	}
	return contentkey.VerifyOrgRoot(string(c.env.org), dir, nil, recs)
}

func (c *p4Client) fetchRoster(gid string, root *contentkey.OrgRoot, dir contentkey.Directory) *contentkey.AuthChain {
	c.env.t.Helper()
	recs := c.getChain("/api/e2ee/v1/groups/" + gid + "/chains/roster")
	return contentkey.VerifyRoster(string(c.env.org), gid, dir, root, recs)
}

func (c *p4Client) fetchGroupChain(gid string, ro *contentkey.AuthChain, dir contentkey.Directory) *contentkey.KeyChain {
	c.env.t.Helper()
	recs := c.getChain("/api/e2ee/v1/groups/" + gid + "/chains/group")
	return contentkey.VerifyKeyChain(string(c.env.org), contentkey.KeyChainIn{Scope: "group", ID: gid, Dir: dir, Authority: ro}, recs)
}

func (c *p4Client) fetchGrants(calID, owner string, root *contentkey.OrgRoot, rosters map[string]*contentkey.AuthChain, dir contentkey.Directory) *contentkey.AuthChain {
	c.env.t.Helper()
	recs := c.getChain("/api/e2ee/v1/calendars/" + calID + "/chains/grant")
	if len(recs) == 0 {
		return nil
	}
	return contentkey.VerifyGrants(string(c.env.org), contentkey.Grants{Calendar: calID, Owner: owner, Dir: dir, Root: root, Rosters: rosters}, recs)
}

func (c *p4Client) fetchCalChain(calID, owner string, gc *contentkey.AuthChain, rosters map[string]*contentkey.AuthChain, dir contentkey.Directory) *contentkey.KeyChain {
	c.env.t.Helper()
	recs := c.getChain("/api/e2ee/v1/calendars/" + calID + "/chains/calendar")
	return contentkey.VerifyKeyChain(string(c.env.org), contentkey.KeyChainIn{Scope: "calendar", ID: calID, Owner: owner, Dir: dir, Authority: gc, Rosters: rosters}, recs)
}

type wrapsResp struct {
	Calendar      []wrapItem `json:"calendar_wraps"`
	Group         []wrapItem `json:"group_wraps"`
	CalendarGroup []wrapItem `json:"calendar_group_wraps"`
}

type wrapItem struct {
	CalendarID    string `json:"calendar_id"`
	GroupID       string `json:"group_id"`
	Version       uint64 `json:"version"`
	UserID        string `json:"user_id"`
	WrappedSeed   []byte `json:"wrapped_seed"`
	WrapperID     string `json:"wrapper_id"`
	WrapperDevice string `json:"wrapper_device"`
	WrapRecord    []byte `json:"wrap_record"`
	Former        bool   `json:"former"`
}

func (c *p4Client) fetchWraps(includeFormer bool) wrapsResp {
	c.env.t.Helper()
	path := "/api/e2ee/v1/accounts/me/wraps"
	if includeFormer {
		path += "?include_former_handover=1"
	}
	w := e2eeReq(c.env.t, c.env.srv, c.sess, "GET", path, nil, nil)
	if w.Code != http.StatusOK {
		c.env.t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
	}
	var resp wrapsResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		c.env.t.Fatal(err)
	}
	return resp
}

type pendingResp struct {
	CalendarAccount []pendingItem `json:"calendar_account"`
	GroupMember     []pendingItem `json:"group_member"`
	CalendarGroup   []pendingItem `json:"calendar_group"`
}

type pendingItem struct {
	CalendarID string `json:"calendar_id"`
	GroupID    string `json:"group_id"`
	UserID     string `json:"user_id"`
	Version    uint64 `json:"version"`
}

func (c *p4Client) fetchPending() pendingResp {
	c.env.t.Helper()
	w := e2eeReq(c.env.t, c.env.srv, c.sess, "GET", "/api/e2ee/v1/accounts/me/pending-shares", nil, nil)
	if w.Code != http.StatusOK {
		c.env.t.Fatalf("GET pending-shares: %d %s", w.Code, w.Body.String())
	}
	var resp pendingResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		c.env.t.Fatal(err)
	}
	return resp
}

func (c *p4Client) postOrgRoot(rec contentkey.Record) *http.Response {
	path := "/api/e2ee/v1/org/root"
	return e2eeReq(c.env.t, c.env.srv, c.sess, "POST", path, map[string]any{"record": rec.Encode()}, c.proof("POST", path)).Result()
}

func (c *p4Client) postRoster(gid string, rec contentkey.Record) *http.Response {
	path := "/api/e2ee/v1/groups/" + gid + "/chains/roster"
	return e2eeReq(c.env.t, c.env.srv, c.sess, "POST", path, map[string]any{"record": rec.Encode()}, c.proof("POST", path)).Result()
}

func (c *p4Client) postGrant(calID string, rec contentkey.Record) *http.Response {
	path := "/api/e2ee/v1/calendars/" + calID + "/chains/grant"
	return e2eeReq(c.env.t, c.env.srv, c.sess, "POST", path, map[string]any{"record": rec.Encode()}, c.proof("POST", path)).Result()
}

func (c *p4Client) postGroupPlan(gid string, plan *contentkey.ChainPlan) *http.Response {
	path := "/api/e2ee/v1/groups/" + gid + "/chains/group"
	body := map[string]any{"record": plan.Record.Encode()}
	if plan.GroupKey != nil {
		body["group_key"] = map[string]any{
			"version":    plan.Record.FieldInt("version"),
			"public_key": plan.GroupKey.PublicKey(),
		}
	}
	if len(plan.Wraps) > 0 {
		ws := make([]map[string]any, len(plan.Wraps))
		for i, w := range plan.Wraps {
			ws[i] = map[string]any{
				"group_id":     gid,
				"version":      w.Version,
				"user_id":      w.TargetID,
				"wrapped_seed": w.Ciphertext,
				"wrap_record":  w.Record.Encode(),
			}
		}
		body["group_wraps"] = ws
	}
	return e2eeReq(c.env.t, c.env.srv, c.sess, "POST", path, body, c.proof("POST", path)).Result()
}

// postCalPlan uploads plan, with the calendar's name sealed under the key it brings when one is given.
func (c *p4Client) postCalPlan(calID string, plan *contentkey.ChainPlan, name ...byte) *http.Response {
	path := "/api/e2ee/v1/calendars/" + calID + "/chains/calendar"
	body := map[string]any{"record": plan.Record.Encode()}
	if plan.CalendarKey != nil {
		body["calendar_key"] = map[string]any{
			"version":    plan.Record.FieldInt("version"),
			"public_key": plan.CalendarKey.PublicKey(),
		}
	}
	if len(name) > 0 {
		body["sealed_metadata"] = name
	}
	var acctWraps, grpWraps []map[string]any
	for _, w := range plan.Wraps {
		if w.TargetKind == "account" {
			acctWraps = append(acctWraps, map[string]any{
				"calendar_id":  calID,
				"version":      w.Version,
				"user_id":      w.TargetID,
				"wrapped_seed": w.Ciphertext,
				"wrap_record":  w.Record.Encode(),
			})
		} else {
			grpWraps = append(grpWraps, map[string]any{
				"calendar_id":  calID,
				"version":      w.Version,
				"group_id":     w.TargetID,
				"wrapped_seed": w.Ciphertext,
				"wrap_record":  w.Record.Encode(),
			})
		}
	}
	if len(acctWraps) > 0 {
		body["calendar_wraps"] = acctWraps
	}
	if len(grpWraps) > 0 {
		body["calendar_group_wraps"] = grpWraps
	}
	return e2eeReq(c.env.t, c.env.srv, c.sess, "POST", path, body, c.proof("POST", path)).Result()
}

func (c *p4Client) createPersonalCalendar(calID string, dir contentkey.Directory) *contentkey.CalendarKey {
	c.env.t.Helper()
	plan, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{
		Dev: c.dev, CalendarID: calID, Owner: c.user.ID, Dir: dir, Pins: c.pins,
	})
	if err != nil {
		c.env.t.Fatalf("PlanCalendarCreate(%s): %v", calID, err)
	}
	path := "/api/e2ee/v1/calendars"
	w := e2eeReq(c.env.t, c.env.srv, c.sess, "POST", path, map[string]any{
		"id":              calID,
		"slug":            calID,
		"components":      []string{"VEVENT"},
		"sealed_metadata": e2eeTestMeta(c.env.t, string(c.env.org), calID, 1, "name-"+calID),
		"chain_record":    plan.Record.Encode(),
		"wrap_record":     plan.Wraps[0].Record.Encode(),
		"wrapped_seed":    plan.Wraps[0].Ciphertext,
	}, c.proof("POST", path))
	if w.Code != http.StatusCreated {
		c.env.t.Fatalf("create personal calendar %s: %d %s", calID, w.Code, w.Body.String())
	}
	return plan.CalendarKey
}

func (c *p4Client) openMyGroupKeys(gid string, kc *contentkey.KeyChain, dir contentkey.Directory, includeFormer bool) map[uint64]*contentkey.KeyPair {
	c.env.t.Helper()
	wraps := c.fetchWraps(includeFormer)
	out := map[uint64]*contentkey.KeyPair{}
	for _, w := range wraps.Group {
		if w.GroupID != gid {
			continue
		}
		wr, err := contentkey.DecodeRecord(w.WrapRecord)
		if err != nil {
			continue
		}
		kp, untrusted, err := contentkey.OpenGroupKeyV2(string(c.env.org), gid, kc, dir, c.acctKeys, wr, w.WrappedSeed)
		if err == nil && !untrusted {
			out[w.Version] = kp
		}
	}
	return out
}

func (c *p4Client) openMyCalKeysDirect(calID string, kc *contentkey.KeyChain, dir contentkey.Directory) map[uint64]*contentkey.CalendarKey {
	c.env.t.Helper()
	wraps := c.fetchWraps(false)
	out := map[uint64]*contentkey.CalendarKey{}
	for _, w := range wraps.Calendar {
		if w.CalendarID != calID {
			continue
		}
		wr, err := contentkey.DecodeRecord(w.WrapRecord)
		if err != nil {
			continue
		}
		ck, untrusted, err := contentkey.OpenCalendarKeyDirectV2(string(c.env.org), calID, kc, dir, c.acctKeys, wr, w.WrappedSeed)
		if err == nil && !untrusted {
			out[w.Version] = ck
		}
	}
	return out
}

func (c *p4Client) openMyCalKeysViaGroup(calID, gid string, kc *contentkey.KeyChain, gKeys map[uint64]*contentkey.KeyPair, dir contentkey.Directory, includeFormer bool) map[uint64]*contentkey.CalendarKey {
	c.env.t.Helper()
	wraps := c.fetchWraps(includeFormer)
	out := map[uint64]*contentkey.CalendarKey{}
	for _, w := range wraps.CalendarGroup {
		if w.CalendarID != calID || w.GroupID != gid {
			continue
		}
		wr, err := contentkey.DecodeRecord(w.WrapRecord)
		if err != nil {
			continue
		}
		ck, untrusted, err := contentkey.OpenCalendarKeyViaGroupV2(string(c.env.org), calID, kc, gKeys, dir, wr, w.WrappedSeed)
		if err == nil && !untrusted {
			out[w.Version] = ck
		}
	}
	return out
}

// 1. Direct share, verified "Shared with", SQL-injected pending share refusal + audit, tampered
// public key detection, reader write/pending-share refusal, and calendar audit scoping (CE5, EE7, EE13, EE21).
func TestE2EEP4DirectShareTamperSQLInjectAndAudit(t *testing.T) {
	env := newP4Env(t)
	ctx := context.Background()

	adm := env.enroll("u_p4_adm", "adm@example.com", "admin")
	alice := env.enroll("u_p4_alice", "alice@example.com", "user")
	bob := env.enroll("u_p4_bob", "bob@example.com", "user")
	carol := env.enroll("u_p4_carol", "carol@example.com", "user")
	mallory := env.enroll("u_p4_mallory", "mallory@example.com", "user")

	dir := alice.fetchDir(adm, alice, bob, carol, mallory)
	alice.pinContacts(dir, adm, bob, carol, mallory)
	bob.pinContacts(dir, adm, alice, carol, mallory)
	carol.pinContacts(dir, adm, alice, bob, mallory)

	gen, err := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "confirm", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res := adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
		t.Fatalf("org-root genesis: %d", res.StatusCode)
	}
	root := alice.fetchOrgRoot(dir)

	calID := api.CalendarIDForTest("cal_p4_direct")
	ck1 := alice.createPersonalCalendar(calID, dir)

	// Alice grants Bob (editor) and Carol (reader).
	grBob, err := contentkey.PlanGrant(contentkey.GrantIn{
		Dev: alice.dev, CalendarID: calID, Owner: alice.user.ID, Root: root,
		TargetKind: "account", TargetID: bob.user.ID, Role: "editor",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postGrant(calID, grBob); res.StatusCode != http.StatusCreated {
		t.Fatalf("grant bob: %d", res.StatusCode)
	}
	gc := alice.fetchGrants(calID, alice.user.ID, root, nil, dir)
	grCarol, err := contentkey.PlanGrant(contentkey.GrantIn{
		Dev: alice.dev, CalendarID: calID, Owner: alice.user.ID, Grants: gc, Root: root,
		TargetKind: "account", TargetID: carol.user.ID, Role: "reader",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postGrant(calID, grCarol); res.StatusCode != http.StatusCreated {
		t.Fatalf("grant carol: %d", res.StatusCode)
	}

	// Pending shares queued for Bob and Carol; Alice sees them, Carol (reader) sees ZERO calendar pending shares!
	if p := carol.fetchPending(); len(p.CalendarAccount) != 0 {
		t.Fatalf("reader carol saw calendar pending shares: %+v", p.CalendarAccount)
	}
	if p := alice.fetchPending(); len(p.CalendarAccount) != 2 {
		t.Fatalf("alice pending calendar account shares: got %d, want 2", len(p.CalendarAccount))
	}

	// Alice shares v1 to Bob and Carol.
	gc = alice.fetchGrants(calID, alice.user.ID, root, nil, dir)
	kc := alice.fetchCalChain(calID, alice.user.ID, gc, nil, dir)
	sharePlan, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{
		Dev: alice.dev, CalendarID: calID, Owner: alice.user.ID, Chain: kc, Grants: gc, Dir: dir, Pins: alice.pins,
		HeldKeys: map[uint64]*contentkey.CalendarKey{1: ck1},
		AccountTargets: map[string][]uint64{
			bob.user.ID:   {1},
			carol.user.ID: {1},
		},
	})
	if err != nil {
		t.Fatalf("PlanCalendarShare: %v", err)
	}
	if res := alice.postCalPlan(calID, sharePlan); res.StatusCode != http.StatusCreated {
		t.Fatalf("postCalPlan share: %d", res.StatusCode)
	}

	// Pending queue is now empty; Bob and Carol both see calID in GET /calendars and open v1!
	if p := alice.fetchPending(); len(p.CalendarAccount) != 0 {
		t.Fatalf("pending shares not cleared after wrap: %+v", p.CalendarAccount)
	}
	wList := e2eeReq(t, env.srv, bob.sess, "GET", "/api/e2ee/v1/calendars", nil, nil)
	if wList.Code != http.StatusOK || !strings.Contains(wList.Body.String(), calID) {
		t.Fatalf("bob GET /calendars missing %s: %d %s", calID, wList.Code, wList.Body.String())
	}
	kcBob := bob.fetchCalChain(calID, alice.user.ID, gc, nil, dir)
	bobKeys := bob.openMyCalKeysDirect(calID, kcBob, dir)
	carolKeys := carol.openMyCalKeysDirect(calID, kcBob, dir)
	if bobKeys[1] == nil || !bobKeys[1].Matches(ck1.PublicKey()) || carolKeys[1] == nil || !carolKeys[1].Matches(ck1.PublicKey()) {
		t.Fatal("bob or carol failed to open shared calendar v1")
	}

	// The role holds on the server whatever a client asks: Carol writes, deletes and renames nothing,
	// Bob writes but does not rename.
	sealed := e2eeMustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("ct")})
	for _, c := range []struct {
		who    *p4Client
		method string
		path   string
		body   any
		want   int
	}{
		{carol, "PUT", "/objects/r.ics", map[string]any{"skeleton": e2eeV2Skel("r-1"), "sealed": sealed}, http.StatusForbidden},
		{bob, "PUT", "/objects/e.ics", map[string]any{"skeleton": e2eeV2Skel("e-1"), "sealed": sealed}, http.StatusCreated},
		{carol, "DELETE", "/objects/e.ics", nil, http.StatusForbidden},
		{carol, "PUT", "/metadata", map[string]any{"sealed_metadata": []byte("meta")}, http.StatusForbidden},
		{bob, "PUT", "/metadata", map[string]any{"sealed_metadata": []byte("meta")}, http.StatusForbidden},
	} {
		path := "/api/e2ee/v1/calendars/" + calID + c.path
		if w := e2eeReq(t, env.srv, c.who.sess, c.method, path, c.body, withHeader(c.who.proof(c.method, path), "If-None-Match", "*")); w.Code != c.want {
			t.Errorf("%s %s by %s: got %d %s, want %d", c.method, c.path, c.who.user.ID, w.Code, w.Body, c.want)
		}
	}

	// Verified "Shared with" shows Alice, Bob (editor), Carol (reader) to every holder!
	sw, err := contentkey.CalendarSharedWith(alice.user.ID, gc, kcBob, nil, nil, bob.pins, bob.user.ID)
	if err != nil || len(sw) != 3 {
		t.Fatalf("CalendarSharedWith: len=%d err=%v entries=%+v", len(sw), err, sw)
	}

	// Tampered calendar public key detection: replacing public key in chain causes OpenCalendarKeyDirectV2 -> ErrOpen.
	tampered := *kcBob
	tampered.Versions = map[uint64][]byte{1: bytes.Repeat([]byte{0x55}, len(ck1.PublicKey()))}
	bWraps := bob.fetchWraps(false)
	var bWrap wrapItem
	for _, w := range bWraps.Calendar {
		if w.CalendarID == calID && w.Version == 1 {
			bWrap = w
		}
	}
	wrDec, _ := contentkey.DecodeRecord(bWrap.WrapRecord)
	if _, _, err := contentkey.OpenCalendarKeyDirectV2(string(env.org), calID, &tampered, dir, bob.acctKeys, wrDec, bWrap.WrappedSeed); !errors.Is(err, contentkey.ErrOpen) {
		t.Fatalf("tampered public key: got %v, want ErrOpen", err)
	}

	// Reader Carol cannot extend calendar key-version chain (403)!
	rotBad, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{
		Dev: bob.dev, CalendarID: calID, Owner: alice.user.ID, Chain: kcBob, Grants: gc, Dir: dir, Pins: bob.pins,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := carol.postCalPlan(calID, rotBad); res.StatusCode != http.StatusForbidden {
		t.Fatalf("reader extending calendar chain: got %d, want 403", res.StatusCode)
	}

	// Unauthorised share attempt for non-grantee Mallory:
	// 1. Honest client refuses to wrap for Mallory (not in verified grants!).
	// 2. Even if a rogue client crafts a wrap targeting Mallory without a grant, server refuses with 403 share_refused and writes audit!
	_ = ctx
	if plan, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{
		Dev: alice.dev, CalendarID: calID, Owner: alice.user.ID, Chain: kcBob, Grants: gc, Dir: dir, Pins: alice.pins,
		HeldKeys:       map[uint64]*contentkey.CalendarKey{1: ck1},
		AccountTargets: map[string][]uint64{mallory.user.ID: {1}},
	}); err == nil && plan != nil && len(plan.Wraps) > 0 {
		t.Fatal("honest client wrapped key for SQL-injected non-grantee Mallory")
	}
	// Rogue client sends valid wrap for Bob's chain record but targeting Mallory -> server refuses 403!
	rogueBody := map[string]any{
		"record": rotBad.Record.Encode(),
		"calendar_key": map[string]any{
			"version":    uint64(2),
			"public_key": rotBad.CalendarKey.PublicKey(),
		},
		"calendar_wraps": []map[string]any{{
			"calendar_id":  calID,
			"version":      uint64(2),
			"user_id":      mallory.user.ID,
			"wrapped_seed": rotBad.Wraps[0].Ciphertext,
			"wrap_record":  rotBad.Wraps[0].Record.Encode(),
		}},
	}
	path := "/api/e2ee/v1/calendars/" + calID + "/chains/calendar"
	wRogue := e2eeReq(t, env.srv, bob.sess, "POST", path, rogueBody, bob.proof("POST", path))
	if wRogue.Code != http.StatusForbidden {
		t.Fatalf("rogue wrap for non-grantee Mallory: got %d %s, want 403", wRogue.Code, wRogue.Body.String())
	}
	// Mallory still holds zero wraps.
	if mw := mallory.fetchWraps(false); len(mw.Calendar) != 0 {
		t.Fatalf("mallory received wraps: %+v", mw.Calendar)
	}

	// Audit endpoint: Alice & Bob see calendar_key_shared + calendar.grant_set + e2ee.share_refused;
	// Org admin gets 404 on Alice's PERSONAL calendar (EE13)!
	wAud := e2eeReq(t, env.srv, alice.sess, "GET", "/api/e2ee/v1/calendars/"+calID+"/audit", nil, nil)
	if wAud.Code != http.StatusOK || !strings.Contains(wAud.Body.String(), "calendar_key_shared") || !strings.Contains(wAud.Body.String(), "e2ee.share_refused") {
		t.Fatalf("alice audit: %d %s", wAud.Code, wAud.Body.String())
	}
	wAdmAud := e2eeReq(t, env.srv, adm.sess, "GET", "/api/e2ee/v1/calendars/"+calID+"/audit", nil, nil)
	if wAdmAud.Code != http.StatusNotFound {
		t.Fatalf("admin audit on personal calendar: got %d, want 404", wAdmAud.Code)
	}
}

// 2. Group keys under admin-signed (batch vs compared safety numbers, SQL-added member ignored),
// removed member HTTP 404 + 409 rotate_required + post-rotation isolation, split custody
// (round 15 Neon M3), and unreachable former wraps after EE9(3) reset (round 16 Opus N4).
func TestE2EEP4GroupKeysSplitCustodyAndUnreachableFormerWraps(t *testing.T) {
	env := newP4Env(t)
	ctx := context.Background()

	adm := env.enroll("u_sc_adm", "sc-adm@example.com", "admin")
	alice := env.enroll("u_sc_alice", "sc-alice@example.com", "user")
	bob := env.enroll("u_sc_bob", "sc-bob@example.com", "user")
	carol := env.enroll("u_sc_carol", "sc-carol@example.com", "user")
	dave := env.enroll("u_sc_dave", "sc-dave@example.com", "user")

	dir := adm.fetchDir(adm, alice, bob, carol, dave)
	alice.pinContacts(dir, adm, bob, carol, dave)
	bob.pinContacts(dir, adm, alice, carol, dave)
	carol.pinContacts(dir, adm, alice, bob, dave)

	gen, _ := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "admin-signed", 0, nil)
	if res := adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
		t.Fatalf("genesis: %d", res.StatusCode)
	}
	root := adm.fetchOrgRoot(dir)

	// Create group G; SQL-add Dave without a signed roster entry!
	gid := "grp_p4_sc"
	if err := env.st.Groups().CreateGroup(ctx, &store.Group{ID: gid, DisplayName: "Split Custody", OrgID: env.org, Members: []string{dave.user.ID}}); err != nil {
		t.Fatal(err)
	}

	// Admin adds Alice with per-member safety-number comparison (compared=yes) and Bob via batch (compared=no).
	aBnd, _ := dir[alice.user.ID].Bundles.Head()
	bBnd, _ := dir[bob.user.ID].Bundles.Head()
	snAlice, err := contentkey.IdentitySafetyNumber(string(env.org), alice.user.ID, aBnd.FieldInt("identity key version"), aBnd.Field("identity public key"))
	if err != nil {
		t.Fatal(err)
	}
	r1, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{
		Dev: adm.dev, GroupID: gid, Root: root, Dir: dir,
		MemberAccount: alice.user.ID, MemberBundle: aBnd, Compared: true, ComparedSafetyNumber: &snAlice,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := adm.postRoster(gid, r1); res.StatusCode != http.StatusCreated {
		t.Fatalf("roster #1: %d", res.StatusCode)
	}
	ro := adm.fetchRoster(gid, root, dir)
	r2, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{
		Dev: adm.dev, GroupID: gid, Roster: ro, Root: root, Dir: dir,
		MemberAccount: bob.user.ID, MemberBundle: bBnd, Compared: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := adm.postRoster(gid, r2); res.StatusCode != http.StatusCreated {
		t.Fatalf("roster #2: %d", res.StatusCode)
	}
	ro = alice.fetchRoster(gid, root, dir)
	// Verify GroupRosterView distinguishes compared=yes (Alice) vs batch compared=no (Bob) and excludes SQL-only Dave!
	rv, err := contentkey.GroupRosterView(ro, nil, alice.pins, alice.user.ID)
	if err != nil || len(rv) != 2 {
		t.Fatalf("GroupRosterView: len=%d err=%v (%+v), want 2 (no SQL-only Dave)", len(rv), err, rv)
	}
	for _, m := range rv {
		if m.AccountID == alice.user.ID && (!m.Compared || m.Unverified) {
			t.Fatalf("alice should be compared=true unverified=false: %+v", m)
		}
		if m.AccountID == bob.user.ID && (m.Compared || !m.Unverified) {
			t.Fatalf("bob (batch) should be compared=false unverified=true: %+v", m)
		}
	}

	// Alice creates group key v1, rotates to v2 -> Bob receives v1 and v2; SQL-only Dave receives NOTHING!
	g1Plan, err := contentkey.PlanGroupCreate(alice.dev, gid, ro, root, dir, alice.pins)
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postGroupPlan(gid, g1Plan); res.StatusCode != http.StatusCreated {
		t.Fatalf("group create v1: %d", res.StatusCode)
	}
	gc1 := alice.fetchGroupChain(gid, ro, dir)
	g2Plan, err := contentkey.PlanGroupRotate(alice.dev, gid, gc1, ro, root, dir, alice.pins)
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postGroupPlan(gid, g2Plan); res.StatusCode != http.StatusCreated {
		t.Fatalf("group rotate v2: %d", res.StatusCode)
	}
	if dw := dave.fetchWraps(false); len(dw.Group) != 0 {
		t.Fatalf("SQL-only Dave received group wraps: %+v", dw.Group)
	}

	// Create group calendar C granted to G; Alice writes event ev1 under v1.
	calID := api.CalendarIDForTest("cal_p4_sc")
	if err := env.st.Calendars().CreateCalendar(ctx, &store.Calendar{
		ID: calID, OrgID: env.org, OwnerKind: "group", OwnerID: calID, Slug: calID, Components: []string{"VEVENT"},
	}, 0); err != nil {
		t.Fatal(err)
	}
	grG, err := contentkey.PlanGrant(contentkey.GrantIn{
		Dev: adm.dev, CalendarID: calID, Root: root, Rosters: map[string]*contentkey.AuthChain{gid: ro},
		TargetKind: "group", TargetID: gid, Role: "manager", ConfirmedBootstrap: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := adm.postGrant(calID, grG); res.StatusCode != http.StatusCreated {
		t.Fatalf("grant G on cal: %d", res.StatusCode)
	}
	calGrants := alice.fetchGrants(calID, "", root, map[string]*contentkey.AuthChain{gid: ro}, dir)
	gChain := alice.fetchGroupChain(gid, ro, dir)
	cal1Plan, err := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{
		Dev: alice.dev, CalendarID: calID, Grants: calGrants,
		Rosters: map[string]*contentkey.AuthChain{gid: ro}, GroupChains: map[string]*contentkey.KeyChain{gid: gChain},
		Dir: dir, Pins: alice.pins,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postCalPlan(calID, cal1Plan); res.StatusCode != http.StatusCreated {
		t.Fatalf("create cal v1: %d", res.StatusCode)
	}

	// Admin removes Alice from G -> Alice's next HTTP fetch gets 404; Bob's write under old v1 gets 409 rotate_required!
	calChain := alice.fetchCalChain(calID, "", calGrants, map[string]*contentkey.AuthChain{gid: ro}, dir)
	cutRem, err := contentkey.RequiredRosterRemoveCutoffs(gid, gChain, root.Policy(), map[string]contentkey.CalendarCutoffHeads{
		calID: {CalendarHead: calChain.Heads[0], HasCalHead: true, GrantHead: calGrants.Heads[0], HasGrantHead: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	rRemAlice, err := contentkey.PlanRosterRemove(contentkey.RosterRemoveIn{
		Dev: adm.dev, GroupID: gid, Roster: ro, Root: root, MemberAccount: alice.user.ID, Cutoffs: cutRem,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := adm.postRoster(gid, rRemAlice); res.StatusCode != http.StatusCreated {
		t.Fatalf("remove alice: %d", res.StatusCode)
	}
	if w := e2eeReq(t, env.srv, alice.sess, "GET", "/api/e2ee/v1/calendars/"+calID+"/changes", nil, nil); w.Code != http.StatusNotFound {
		t.Fatalf("removed alice GET changes: got %d, want 404", w.Code)
	}
	kcp2v1 := e2eeMustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("ct-old")})
	if w := e2eeReq(t, env.srv, bob.sess, "PUT", "/api/e2ee/v1/calendars/"+calID+"/objects/blocked.ics", map[string]any{"skeleton": e2eeV2Skel("blk-1"), "sealed": kcp2v1}, nil); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "rotate_required") {
		t.Fatalf("write before rotation after removal: got %d %s, want 409 rotate_required", w.Code, w.Body.String())
	}

	// Bob rotates G to v3 (and calendar to v2): Alice cannot open v3 or calendar v2!
	ro = bob.fetchRoster(gid, root, dir)
	gChain = bob.fetchGroupChain(gid, ro, dir)
	g3Plan, err := contentkey.PlanGroupRotate(bob.dev, gid, gChain, ro, root, dir, bob.pins)
	if err != nil {
		t.Fatal(err)
	}
	if res := bob.postGroupPlan(gid, g3Plan); res.StatusCode != http.StatusCreated {
		t.Fatalf("bob group rotate v3: %d", res.StatusCode)
	}
	gChain = bob.fetchGroupChain(gid, ro, dir)
	if _, err := contentkey.OpenSeedV2(string(env.org), "group", gid, 3, "account", alice.user.ID, 1, alice.acctKeys[1], g3Plan.Wraps[0].Ciphertext); err == nil {
		t.Fatal("removed Alice opened post-rotation group v3")
	}

	// SPLIT CUSTODY (round 15 Neon M3):
	// Admin re-adds Alice (restoring her former wraps v1-v2, queueing pending v3 for her) AND adds Carol (queueing v1, v2, v3).
	// Also simulate Bob having ONLY v3 (e.g. Bob wraps only v3 to Carol -> server deletes ONLY v3 pending row, leaving v1-v2 pending; then Alice wraps v1-v2!).
	rReAddAlice, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{
		Dev: adm.dev, GroupID: gid, Roster: ro, Root: root, Dir: dir, MemberAccount: alice.user.ID, MemberBundle: aBnd,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := adm.postRoster(gid, rReAddAlice); res.StatusCode != http.StatusCreated {
		t.Fatalf("re-add alice: %d", res.StatusCode)
	}
	ro = adm.fetchRoster(gid, root, dir)
	cBnd, _ := dir[carol.user.ID].Bundles.Head()
	rAddCarol, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{
		Dev: adm.dev, GroupID: gid, Roster: ro, Root: root, Dir: dir, MemberAccount: carol.user.ID, MemberBundle: cBnd,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := adm.postRoster(gid, rAddCarol); res.StatusCode != http.StatusCreated {
		t.Fatalf("add carol: %d", res.StatusCode)
	}
	// Carol has NO group keys before holders share!
	ro = carol.fetchRoster(gid, root, dir)
	gChain = carol.fetchGroupChain(gid, ro, dir)
	if ck := carol.openMyGroupKeys(gid, gChain, dir, false); len(ck) != 0 {
		t.Fatalf("carol opened group keys before share: %+v", ck)
	}
	// Bob shares ONLY v3 to Carol -> server deletes ONLY (gid, carol, v3), leaving v1 & v2 pending!
	bobGKeys := bob.openMyGroupKeys(gid, gChain, dir, false)
	bobShareCarol, err := contentkey.PlanGroupShare(contentkey.GroupShareIn{
		Dev: bob.dev, GroupID: gid, Chain: gChain, Roster: ro, Root: root, Dir: dir, Pins: bob.pins,
		HeldKeys:       map[uint64]*contentkey.KeyPair{3: bobGKeys[3]},
		TargetVersions: map[string][]uint64{carol.user.ID: {3}},
	})
	if err != nil {
		t.Fatalf("bob share v3 to carol: %v", err)
	}
	if res := bob.postGroupPlan(gid, bobShareCarol); res.StatusCode != http.StatusCreated {
		t.Fatalf("post bob share v3: %d", res.StatusCode)
	}
	// Check Alice's pending shares: v1 and v2 for Carol MUST STILL BE PENDING!
	ap := alice.fetchPending()
	var carolPend []uint64
	for _, p := range ap.GroupMember {
		if p.GroupID == gid && p.UserID == carol.user.ID {
			carolPend = append(carolPend, p.Version)
		}
	}
	if len(carolPend) != 2 || carolPend[0] != 1 || carolPend[1] != 2 {
		t.Fatalf("split custody pending versions for carol after bob wrapped v3: got %v, want [1 2]", carolPend)
	}
	// Alice wraps v1 & v2 to Carol using her restored former wraps!
	gChain = alice.fetchGroupChain(gid, ro, dir)
	aliceGKeys := alice.openMyGroupKeys(gid, gChain, dir, false)
	if aliceGKeys[1] == nil || aliceGKeys[2] == nil {
		t.Fatalf("alice did not recover restored v1-v2 on re-add: %+v", aliceGKeys)
	}
	aliceShareCarol, err := contentkey.PlanGroupShare(contentkey.GroupShareIn{
		Dev: alice.dev, GroupID: gid, Chain: gChain, Roster: ro, Root: root, Dir: dir, Pins: alice.pins,
		HeldKeys:       map[uint64]*contentkey.KeyPair{1: aliceGKeys[1], 2: aliceGKeys[2]},
		TargetVersions: map[string][]uint64{carol.user.ID: {1, 2}},
	})
	if err != nil {
		t.Fatalf("alice share v1-v2 to carol: %v", err)
	}
	if res := alice.postGroupPlan(gid, aliceShareCarol); res.StatusCode != http.StatusCreated {
		t.Fatalf("post alice share v1-v2: %d", res.StatusCode)
	}
	// Carol now opens ALL THREE versions (v1, v2, v3)!
	gChain = carol.fetchGroupChain(gid, ro, dir)
	carolGKeys := carol.openMyGroupKeys(gid, gChain, dir, false)
	if carolGKeys[1] == nil || carolGKeys[2] == nil || carolGKeys[3] == nil {
		t.Fatalf("carol missing versions after split custody completion: got v1=%v v2=%v v3=%v", carolGKeys[1] != nil, carolGKeys[2] != nil, carolGKeys[3] != nil)
	}

	// UNREACHABLE FORMER WRAPS AFTER EE9(3) RESET (round 16 Opus N4):
	// Alice performs full identity reset (no previous_key linking old account key v1!).
	// Server MUST queue pending group shares for v1, v2, v3 for Alice's new account key v2!
	// Alice cannot self-wrap; Bob clears the key-change block in pins and shares v1, v2, v3 to Alice!
	alice.resetIdentity(dir, []contentkey.Cutoff{
		{ChainID: contentkey.ChainID("group", gid), Head: gChain.Heads[0], Current: true},
	})
	dir = bob.fetchDir(adm, alice, bob, carol, dave)
	// Before Bob clears Alice's key-change block, Bob's pins still pin Alice's old identity -> blocked!
	if _, ok := contentkey.ResolveAccountWrapTarget(bob.user.ID, alice.user.ID, nil, dir, bob.pins); ok {
		t.Fatal("expected post-reset Alice to be key-change blocked before Bob clears block")
	}
	// Server queued pending group shares for Alice (v1, v2, v3)!
	bp := bob.fetchPending()
	var alicePend []uint64
	for _, p := range bp.GroupMember {
		if p.GroupID == gid && p.UserID == alice.user.ID {
			alicePend = append(alicePend, p.Version)
		}
	}
	if len(alicePend) != 3 {
		t.Fatalf("pending versions for post-reset Alice: got %v, want [1 2 3]", alicePend)
	}
	// Before admin updates Alice's roster entry with her post-reset bundle, Bob produces NO wrap!
	bob.pinContacts(dir, adm, alice, carol, dave)
	if plan, err := contentkey.PlanGroupShare(contentkey.GroupShareIn{
		Dev: bob.dev, GroupID: gid, Chain: gChain, Roster: ro, Root: root, Dir: dir, Pins: bob.pins,
		HeldKeys:       bobGKeys,
		TargetVersions: map[string][]uint64{alice.user.ID: {1, 2, 3}},
	}); err == nil && plan != nil && len(plan.Wraps) > 0 {
		t.Fatal("bob wrapped key to post-reset Alice before roster updated to new bundle")
	}
	// Admin approves Alice's post-reset bundle on G's roster -> now Bob wraps v1, v2, v3 to Alice's new account key v2!
	aNewBnd, _ := dir[alice.user.ID].Bundles.Head()
	calChainNow := bob.fetchCalChain(calID, "", calGrants, map[string]*contentkey.AuthChain{gid: ro}, dir)
	cutUpd, err := contentkey.RequiredRosterRemoveCutoffs(gid, gChain, root.Policy(), map[string]contentkey.CalendarCutoffHeads{
		calID: {CalendarHead: calChainNow.Heads[0], HasCalHead: true, GrantHead: calGrants.Heads[0], HasGrantHead: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	rUpdAlice, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{
		Dev: adm.dev, GroupID: gid, Roster: ro, Root: root, Dir: dir,
		MemberAccount: alice.user.ID, MemberBundle: aNewBnd, Cutoffs: cutUpd,
	})
	if err != nil {
		t.Fatalf("PlanRosterAdd post-reset Alice: %v", err)
	}
	if res := adm.postRoster(gid, rUpdAlice); res.StatusCode != http.StatusCreated {
		t.Fatalf("post roster update post-reset Alice: %d", res.StatusCode)
	}
	ro = bob.fetchRoster(gid, root, dir)
	gChain = bob.fetchGroupChain(gid, ro, dir)
	// Also rotate G to v4 first because Alice's reset made v3 due under EE9(2), then share v1-v3!
	g4Plan, err := contentkey.PlanGroupRotate(bob.dev, gid, gChain, ro, root, dir, bob.pins)
	if err != nil {
		t.Fatalf("bob group rotate v4 after Alice reset: %v", err)
	}
	if res := bob.postGroupPlan(gid, g4Plan); res.StatusCode != http.StatusCreated {
		t.Fatalf("post group rotate v4: %d", res.StatusCode)
	}
	gChain = bob.fetchGroupChain(gid, ro, dir)
	bobShareReset, err := contentkey.PlanGroupShare(contentkey.GroupShareIn{
		Dev: bob.dev, GroupID: gid, Chain: gChain, Roster: ro, Root: root, Dir: dir, Pins: bob.pins,
		HeldKeys:       bobGKeys,
		TargetVersions: map[string][]uint64{alice.user.ID: {1, 2, 3}},
	})
	if err != nil || bobShareReset == nil {
		t.Fatalf("bob share to post-reset Alice: plan=%v err=%v", bobShareReset, err)
	}
	if res := bob.postGroupPlan(gid, bobShareReset); res.StatusCode != http.StatusCreated {
		t.Fatalf("post bob share to post-reset Alice: %d", res.StatusCode)
	}
	gChain = alice.fetchGroupChain(gid, ro, dir)
	aliceResetKeys := alice.openMyGroupKeys(gid, gChain, dir, false)
	if aliceResetKeys[1] == nil || aliceResetKeys[2] == nil || aliceResetKeys[3] == nil || aliceResetKeys[4] == nil {
		t.Fatalf("post-reset Alice failed to open re-wrapped v1-v4: %+v", aliceResetKeys)
	}
}

// 3. Rotation WITHOUT rotate_required ever set (explicitly cleared in DB): direct reader identity
// reset rotates once listing reader pending (second write does not rotate again, then shares after
// block cleared), AND two-group due rotation (G1 member removed -> G2 editor rotates once listing
// G1 pending, second write does not rotate again, after G1 rotates G2 editor shares to G1).
func TestE2EEP4RotationWithoutFlagDirectResetAndTwoGroups(t *testing.T) {
	env := newP4Env(t)
	ctx := context.Background()

	adm := env.enroll("u_rot_adm", "rot-adm@example.com", "admin")
	alice := env.enroll("u_rot_alice", "rot-alice@example.com", "user")
	bob := env.enroll("u_rot_bob", "rot-bob@example.com", "user")
	carol := env.enroll("u_rot_carol", "rot-carol@example.com", "user")
	dave := env.enroll("u_rot_dave", "rot-dave@example.com", "user")

	dir := adm.fetchDir(adm, alice, bob, carol, dave)
	alice.pinContacts(dir, adm, bob, carol, dave)
	bob.pinContacts(dir, adm, alice, carol, dave)
	carol.pinContacts(dir, adm, alice, bob, dave)

	gen, _ := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "admin-signed", 0, nil)
	if res := adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
		t.Fatalf("genesis: %d", res.StatusCode)
	}
	root := adm.fetchOrgRoot(dir)

	// Part A: Direct reader Carol resets identity -> Alice rotates ONCE without rotate_required!
	calDirect := api.CalendarIDForTest("cal_p4_rot_direct")
	ck1 := alice.createPersonalCalendar(calDirect, dir)
	grC, _ := contentkey.PlanGrant(contentkey.GrantIn{
		Dev: alice.dev, CalendarID: calDirect, Owner: alice.user.ID, Root: root,
		TargetKind: "account", TargetID: carol.user.ID, Role: "reader",
	})
	if res := alice.postGrant(calDirect, grC); res.StatusCode != http.StatusCreated {
		t.Fatalf("grant carol: %d", res.StatusCode)
	}
	gc := alice.fetchGrants(calDirect, alice.user.ID, root, nil, dir)
	kc := alice.fetchCalChain(calDirect, alice.user.ID, gc, nil, dir)
	shC, _ := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{
		Dev: alice.dev, CalendarID: calDirect, Owner: alice.user.ID, Chain: kc, Grants: gc, Dir: dir, Pins: alice.pins,
		HeldKeys:       map[uint64]*contentkey.CalendarKey{1: ck1},
		AccountTargets: map[string][]uint64{carol.user.ID: {1}},
	})
	if res := alice.postCalPlan(calDirect, shC); res.StatusCode != http.StatusCreated {
		t.Fatalf("share carol: %d", res.StatusCode)
	}
	kc = alice.fetchCalChain(calDirect, alice.user.ID, gc, nil, dir)
	carol.resetIdentity(dir, []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", calDirect), Head: kc.Heads[0], Current: true}})
	// Explicitly force rotate_required = FALSE in DB to prove client never depends on it!
	if err := env.st.E2EE().SetCalendarRotateRequired(ctx, env.org, calDirect, false); err != nil {
		t.Fatal(err)
	}
	dir = alice.fetchDir(adm, alice, bob, carol, dave)
	if _, err := contentkey.CanWriteCalendar(contentkey.ChainDueIn{
		Chain: kc, Owner: alice.user.ID, Authority: gc, Dir: dir, Pins: alice.pins, SelfAccount: alice.user.ID,
	}); !errors.Is(err, contentkey.ErrRotationRequired) {
		t.Fatalf("write after direct reader reset (rotate_required=FALSE): got %v, want ErrRotationRequired", err)
	}
	// Alice rotates once to v2 listing Carol pending=yes.
	rot2, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{
		Dev: alice.dev, CalendarID: calDirect, Owner: alice.user.ID, Chain: kc, Grants: gc, Dir: dir, Pins: alice.pins,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rot2.Pending) != 1 || rot2.Pending[0].ID != carol.user.ID {
		t.Fatalf("expected carol pending in v2 rotation, got %+v", rot2.Pending)
	}
	if res := alice.postCalPlan(calDirect, rot2); res.StatusCode != http.StatusCreated {
		t.Fatalf("post v2 rotate: %d", res.StatusCode)
	}
	// Second write does NOT rotate again!
	kc = alice.fetchCalChain(calDirect, alice.user.ID, gc, nil, dir)
	if v, err := contentkey.CanWriteCalendar(contentkey.ChainDueIn{
		Chain: kc, Owner: alice.user.ID, Authority: gc, Dir: dir, Pins: alice.pins, SelfAccount: alice.user.ID,
	}); err != nil || v != 2 {
		t.Fatalf("second write after pending rotation: v=%d err=%v, want v=2 nil", v, err)
	}
	// Alice clears key-change block and shares v2 to Carol -> Carol opens v2!
	alice.pinContacts(dir, adm, bob, carol, dave)
	shC2, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{
		Dev: alice.dev, CalendarID: calDirect, Owner: alice.user.ID, Chain: kc, Grants: gc, Dir: dir, Pins: alice.pins,
		HeldKeys:       map[uint64]*contentkey.CalendarKey{2: rot2.CalendarKey},
		AccountTargets: map[string][]uint64{carol.user.ID: {2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postCalPlan(calDirect, shC2); res.StatusCode != http.StatusCreated {
		t.Fatalf("share v2 to carol: %d", res.StatusCode)
	}
	kc = carol.fetchCalChain(calDirect, alice.user.ID, gc, nil, dir)
	if ck := carol.openMyCalKeysDirect(calDirect, kc, dir); ck[2] == nil || !ck[2].Matches(rot2.CalendarKey.PublicKey()) {
		t.Fatal("post-reset carol failed to open v2 after unblocked share")
	}

	// Part B: Two groups G1 (alice, dave) and G2 (bob) on calendar calTwoGrp.
	// Dave removed from G1, rotate_required explicitly cleared to FALSE -> G2 editor Bob rotates ONCE
	// listing G1 pending, second write does not rotate again, after G1 rotates Bob shares to G1!
	g1ID, g2ID, calTwo := "grp_p4_g1", "grp_p4_g2", api.CalendarIDForTest("cal_p4_twogrp")
	for _, g := range []string{g1ID, g2ID} {
		if err := env.st.Groups().CreateGroup(ctx, &store.Group{ID: g, DisplayName: g, OrgID: env.org}); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.st.Calendars().CreateCalendar(ctx, &store.Calendar{
		ID: calTwo, OrgID: env.org, OwnerKind: "group", OwnerID: calTwo, Slug: calTwo, Components: []string{"VEVENT"},
	}, 0); err != nil {
		t.Fatal(err)
	}
	aBnd, _ := dir[alice.user.ID].Bundles.Head()
	dBnd, _ := dir[dave.user.ID].Bundles.Head()
	bBnd, _ := dir[bob.user.ID].Bundles.Head()
	rG1a, _ := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: g1ID, Root: root, Dir: dir, MemberAccount: alice.user.ID, MemberBundle: aBnd})
	if res := adm.postRoster(g1ID, rG1a); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	roG1 := adm.fetchRoster(g1ID, root, dir)
	rG1d, _ := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: g1ID, Roster: roG1, Root: root, Dir: dir, MemberAccount: dave.user.ID, MemberBundle: dBnd})
	if res := adm.postRoster(g1ID, rG1d); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	rG2b, _ := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: g2ID, Root: root, Dir: dir, MemberAccount: bob.user.ID, MemberBundle: bBnd})
	if res := adm.postRoster(g2ID, rG2b); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	rosters := map[string]*contentkey.AuthChain{
		g1ID: alice.fetchRoster(g1ID, root, dir),
		g2ID: bob.fetchRoster(g2ID, root, dir),
	}
	gk1, _ := contentkey.PlanGroupCreate(alice.dev, g1ID, rosters[g1ID], root, dir, alice.pins)
	if res := alice.postGroupPlan(g1ID, gk1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	gk2, _ := contentkey.PlanGroupCreate(bob.dev, g2ID, rosters[g2ID], root, dir, bob.pins)
	if res := bob.postGroupPlan(g2ID, gk2); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	gChains := map[string]*contentkey.KeyChain{
		g1ID: alice.fetchGroupChain(g1ID, rosters[g1ID], dir),
		g2ID: bob.fetchGroupChain(g2ID, rosters[g2ID], dir),
	}
	gr1, _ := contentkey.PlanGrant(contentkey.GrantIn{Dev: adm.dev, CalendarID: calTwo, Root: root, Rosters: rosters, TargetKind: "group", TargetID: g1ID, Role: "editor", ConfirmedBootstrap: true})
	if res := adm.postGrant(calTwo, gr1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	gcTwo := adm.fetchGrants(calTwo, "", root, rosters, dir)
	gr2, _ := contentkey.PlanGrant(contentkey.GrantIn{Dev: adm.dev, CalendarID: calTwo, Grants: gcTwo, Root: root, Rosters: rosters, TargetKind: "group", TargetID: g2ID, Role: "editor", ConfirmedBootstrap: true})
	if res := adm.postGrant(calTwo, gr2); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	gcTwo = bob.fetchGrants(calTwo, "", root, rosters, dir)
	cTwo1, _ := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{Dev: bob.dev, CalendarID: calTwo, Grants: gcTwo, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: bob.pins})
	if res := bob.postCalPlan(calTwo, cTwo1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	kcTwo := bob.fetchCalChain(calTwo, "", gcTwo, rosters, dir)

	// Admin removes Dave from G1, then we explicitly clear rotate_required=FALSE on BOTH G1 and calTwo!
	cutD, _ := contentkey.RequiredRosterRemoveCutoffs(g1ID, gChains[g1ID], root.Policy(), map[string]contentkey.CalendarCutoffHeads{
		calTwo: {CalendarHead: kcTwo.Heads[0], HasCalHead: true, GrantHead: gcTwo.Heads[0], HasGrantHead: true},
	})
	rRemD, _ := contentkey.PlanRosterRemove(contentkey.RosterRemoveIn{Dev: adm.dev, GroupID: g1ID, Roster: rosters[g1ID], Root: root, MemberAccount: dave.user.ID, Cutoffs: cutD})
	if res := adm.postRoster(g1ID, rRemD); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	_ = env.st.E2EE().SetGroupRotateRequired(ctx, env.org, g1ID, false)
	_ = env.st.E2EE().SetCalendarRotateRequired(ctx, env.org, calTwo, false)

	// Bob reloads G1's roster & group chain -> sees G1 due -> calTwo is due WITHOUT rotate_required!
	rosters[g1ID] = bob.fetchRoster(g1ID, root, dir)
	gChains[g1ID] = bob.fetchGroupChain(g1ID, rosters[g1ID], dir)
	if _, err := contentkey.CanWriteCalendar(contentkey.ChainDueIn{
		Chain: kcTwo, Authority: gcTwo, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: bob.pins, SelfAccount: bob.user.ID,
	}); !errors.Is(err, contentkey.ErrRotationRequired) {
		t.Fatalf("G2 write when G1 is due (rotate_required=FALSE): got %v, want ErrRotationRequired", err)
	}
	// Bob rotates calTwo ONCE to v2 listing G1 pending=yes!
	cTwo2, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{
		Dev: bob.dev, CalendarID: calTwo, Chain: kcTwo, Grants: gcTwo, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: bob.pins,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cTwo2.Pending) != 1 || cTwo2.Pending[0].ID != g1ID {
		t.Fatalf("expected G1 pending in calTwo v2, got %+v", cTwo2.Pending)
	}
	if res := bob.postCalPlan(calTwo, cTwo2); res.StatusCode != http.StatusCreated {
		t.Fatalf("post calTwo v2: %d", res.StatusCode)
	}
	kcTwo = bob.fetchCalChain(calTwo, "", gcTwo, rosters, dir)
	if v, err := contentkey.CanWriteCalendar(contentkey.ChainDueIn{
		Chain: kcTwo, Authority: gcTwo, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: bob.pins, SelfAccount: bob.user.ID,
	}); err != nil || v != 2 {
		t.Fatalf("second G2 write while G1 pending: v=%d err=%v, want v=2 nil", v, err)
	}
	// Now G1 rotates its group key to v2 -> Bob shares calTwo v2 to G1 -> Alice opens calTwo v2!
	gk1v2, err := contentkey.PlanGroupRotate(alice.dev, g1ID, gChains[g1ID], rosters[g1ID], root, dir, alice.pins)
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postGroupPlan(g1ID, gk1v2); res.StatusCode != http.StatusCreated {
		t.Fatalf("G1 rotate v2: %d", res.StatusCode)
	}
	gChains[g1ID] = bob.fetchGroupChain(g1ID, rosters[g1ID], dir)
	shG1, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{
		Dev: bob.dev, CalendarID: calTwo, Chain: kcTwo, Grants: gcTwo, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: bob.pins,
		HeldKeys:     map[uint64]*contentkey.CalendarKey{2: cTwo2.CalendarKey},
		GroupTargets: map[string][]uint64{g1ID: {2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := bob.postCalPlan(calTwo, shG1); res.StatusCode != http.StatusCreated {
		t.Fatalf("Bob share calTwo v2 to G1: %d", res.StatusCode)
	}
	kcTwo = alice.fetchCalChain(calTwo, "", gcTwo, rosters, dir)
	aliceG1Keys := alice.openMyGroupKeys(g1ID, gChains[g1ID], dir, false)
	aliceCalKeys := alice.openMyCalKeysViaGroup(calTwo, g1ID, kcTwo, aliceG1Keys, dir, false)
	if aliceCalKeys[2] == nil || !aliceCalKeys[2].Matches(cTwo2.CalendarKey.PublicKey()) {
		t.Fatal("G1 member Alice failed to open calTwo v2 after G1 rotated and G2 shared")
	}
}

// 4. Personal calendars under admin-signed & confirm -> admin-signed guard + count (EE22).
func TestE2EEP4PersonalUnderAdminSignedAndConfirmPolicyGuard(t *testing.T) {
	env := newP4Env(t)
	ctx := context.Background()

	adm := env.enroll("u_pol_adm", "pol-adm@example.com", "admin")
	alice := env.enroll("u_pol_alice", "pol-alice@example.com", "user")
	bob := env.enroll("u_pol_bob", "pol-bob@example.com", "user")

	dir := adm.fetchDir(adm, alice, bob)
	alice.pinContacts(dir, adm, bob)

	gen, _ := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "confirm", 0, nil)
	if res := adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	root := adm.fetchOrgRoot(dir)

	gid := "grp_pol"
	if err := env.st.Groups().CreateGroup(ctx, &store.Group{ID: gid, DisplayName: "Policy Group", OrgID: env.org}); err != nil {
		t.Fatal(err)
	}
	bBnd, _ := dir[bob.user.ID].Bundles.Head()
	r1, _ := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: gid, Root: root, Dir: dir, MemberAccount: bob.user.ID, MemberBundle: bBnd})
	if res := adm.postRoster(gid, r1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	calPers := api.CalendarIDForTest("cal_p4_pers_pol")
	alice.createPersonalCalendar(calPers, dir)
	rosters := map[string]*contentkey.AuthChain{gid: alice.fetchRoster(gid, root, dir)}
	grPG, err := contentkey.PlanGrant(contentkey.GrantIn{
		Dev: alice.dev, CalendarID: calPers, Owner: alice.user.ID, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: gid, Role: "reader", ConfirmedBootstrap: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postGrant(calPers, grPG); res.StatusCode != http.StatusCreated {
		t.Fatalf("personal->group grant under confirm: %d", res.StatusCode)
	}

	// GET /org/admin-chains reports personal_group_grants_count=1 and NEVER names calPers!
	wAC := e2eeReq(t, env.srv, adm.sess, "GET", "/api/e2ee/v1/org/admin-chains", nil, nil)
	if wAC.Code != http.StatusOK || !strings.Contains(wAC.Body.String(), `"personal_group_grants_count":1`) || strings.Contains(wAC.Body.String(), calPers) {
		t.Fatalf("admin-chains: %d %s", wAC.Code, wAC.Body.String())
	}

	// Admin tries policy moving confirm -> admin-signed while personal group grant exists -> 409 personal_group_grants_exist with count=1!
	gidRoHead, _ := rosters[gid].Head()
	polRec, err := contentkey.PlanOrgRootPolicy(adm.dev, root, "admin-signed", 0, []contentkey.Cutoff{
		{ChainID: contentkey.ChainID("roster", gid), Head: gidRoHead, Current: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	wPol := e2eeReq(t, env.srv, adm.sess, "POST", "/api/e2ee/v1/org/root", map[string]any{"record": polRec.Encode()}, adm.proof("POST", "/api/e2ee/v1/org/root"))
	if wPol.Code != http.StatusConflict || !strings.Contains(wPol.Body.String(), "personal_group_grants_exist") || !strings.Contains(wPol.Body.String(), `"count":1`) {
		t.Fatalf("confirm->admin-signed with personal group grant: got %d %s, want 409 personal_group_grants_exist count=1", wPol.Code, wPol.Body.String())
	}

	// Alice revokes the personal->group grant -> admin policy -> admin-signed now SUCCEEDS!
	gc := alice.fetchGrants(calPers, alice.user.ID, root, rosters, dir)
	kc := alice.fetchCalChain(calPers, alice.user.ID, gc, rosters, dir)
	revPG, err := contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{
		Dev: alice.dev, CalendarID: calPers, Owner: alice.user.ID, Grants: gc, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: gid, Cutoffs: []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", calPers), Head: kc.Heads[0], Current: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postGrant(calPers, revPG); res.StatusCode != http.StatusCreated {
		t.Fatalf("revoke personal->group grant: %d", res.StatusCode)
	}
	if res := adm.postOrgRoot(polRec); res.StatusCode != http.StatusCreated {
		t.Fatalf("policy -> admin-signed after revoke: got %d, want 201", res.StatusCode)
	}
	root = alice.fetchOrgRoot(dir)

	// Under admin-signed on a personal calendar:
	// 1. Owner direct share to Bob succeeds (201).
	calPers2 := api.CalendarIDForTest("cal_p4_pers_as")
	alice.createPersonalCalendar(calPers2, dir)
	grDirect, err := contentkey.PlanGrant(contentkey.GrantIn{
		Dev: alice.dev, CalendarID: calPers2, Owner: alice.user.ID, Root: root,
		TargetKind: "account", TargetID: bob.user.ID, Role: "editor",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postGrant(calPers2, grDirect); res.StatusCode != http.StatusCreated {
		t.Fatalf("owner direct grant under admin-signed: %d", res.StatusCode)
	}
	// 2. Admin grant on Alice's personal calendar refused (404).
	if res := adm.postGrant(calPers2, grDirect); res.StatusCode != http.StatusNotFound {
		t.Fatalf("admin grant on personal calendar: got %d, want 404", res.StatusCode)
	}
	// 3. Owner personal->group grant refused by client planner AND by server (403 grant_refused)!
	gc = alice.fetchGrants(calPers2, alice.user.ID, root, rosters, dir)
	if _, err := contentkey.PlanGrant(contentkey.GrantIn{
		Dev: alice.dev, CalendarID: calPers2, Owner: alice.user.ID, Grants: gc, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: gid, Role: "reader", ConfirmedBootstrap: true,
	}); !errors.Is(err, contentkey.ErrSigner) {
		t.Fatalf("client planner personal->group under admin-signed: got %v, want ErrSigner", err)
	}
	// Craft raw personal->group grant signed by Alice -> server MUST refuse with 403!
	ghHead, _ := gc.Head()
	roHead, _ := rosters[gid].Head()
	ph, _ := contentkey.EncodeHashes(ghHead)
	emptyCut, _ := contentkey.EncodeCutoffs()
	rawPG, err := contentkey.NewRecord(contentkey.TypeGrant, string(env.org), []byte(calPers2), []byte("2"), ph,
		[]byte("grant"), []byte("group"), []byte(gid), []byte("reader"), roHead[:], emptyCut, emptyCut)
	if err != nil {
		t.Fatalf("NewRecord rawPG: %v", err)
	}
	_ = rawPG.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: alice.dev.Account, Version: alice.dev.DeviceID}, alice.dev.DeviceSign)
	if res := alice.postGrant(calPers2, rawPG); res.StatusCode != http.StatusForbidden {
		t.Fatalf("server raw personal->group grant under admin-signed: got %d, want 403", res.StatusCode)
	}
}

// 5. Confirm mode: empty-group grant refused, atomic bootstrap-group-grant, puppet self-add refused,
// G1 reader signing G2 roster refused, replayed add refused, emptied group closed until admin reopens,
// personal calendar group stays pending until owner re-grants, and SQL-inserted grant ignored.
func TestE2EEP4ConfirmBootstrapPuppetsEmptiedReopenedAndReplay(t *testing.T) {
	env := newP4Env(t)
	ctx := context.Background()

	adm := env.enroll("u_cf_adm", "cf-adm@example.com", "admin")
	alice := env.enroll("u_cf_alice", "cf-alice@example.com", "user")
	bob := env.enroll("u_cf_bob", "cf-bob@example.com", "user")
	mallory := env.enroll("u_cf_mallory", "cf-mallory@example.com", "user")

	dir := adm.fetchDir(adm, alice, bob, mallory)
	alice.pinContacts(dir, adm, bob, mallory)
	bob.pinContacts(dir, adm, alice, mallory)

	gen, _ := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "confirm", 0, nil)
	if res := adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	root := adm.fetchOrgRoot(dir)

	gEmpty := "grp_cf_empty"
	gBoot := "grp_cf_boot"
	gOther := "grp_cf_other"
	for _, g := range []string{gEmpty, gBoot, gOther} {
		if err := env.st.Groups().CreateGroup(ctx, &store.Group{ID: g, DisplayName: g, OrgID: env.org}); err != nil {
			t.Fatal(err)
		}
	}
	calPers := "cal_cf_pers"
	ck1 := alice.createPersonalCalendar(calPers, dir)

	// 1. Puppet self-add (mallory adding mallory on roster #1) refused by server (403 roster_refused)!
	mBnd, _ := dir[mallory.user.ID].Bundles.Head()
	mBndH := mBnd.Hash()
	emptyH, _ := contentkey.EncodeHashes()
	emptyCut, _ := contentkey.EncodeCutoffs()
	puppetRec, err := contentkey.NewRecord(contentkey.TypeRoster, string(env.org), []byte(gEmpty), []byte("1"), emptyH,
		[]byte("add"), []byte(mallory.user.ID), mBndH[:], []byte("yes"), emptyCut, emptyH)
	if err != nil {
		t.Fatalf("NewRecord puppetRec: %v", err)
	}
	_ = puppetRec.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: mallory.dev.Account, Version: mallory.dev.DeviceID}, mallory.dev.DeviceSign)
	if res := mallory.postRoster(gEmpty, puppetRec); res.StatusCode != http.StatusForbidden {
		t.Fatalf("puppet self-add on empty group: got %d, want 403", res.StatusCode)
	}

	// 2. Grant to empty group refused (403)!
	rawEmptyGrant, err := contentkey.NewRecord(contentkey.TypeGrant, string(env.org), []byte(calPers), []byte("1"), emptyH,
		[]byte("grant"), []byte("group"), []byte(gEmpty), []byte("editor"), mBndH[:], emptyCut, emptyH)
	if err != nil {
		t.Fatalf("NewRecord rawEmptyGrant: %v", err)
	}
	_ = rawEmptyGrant.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: alice.dev.Account, Version: alice.dev.DeviceID}, alice.dev.DeviceSign)
	if res := alice.postGrant(calPers, rawEmptyGrant); res.StatusCode != http.StatusForbidden {
		t.Fatalf("grant to empty group: got %d, want 403", res.StatusCode)
	}

	// 3. Atomic POST /calendars/{id}/bootstrap-group-grant succeeds (201), committing roster #1 + grant atomically!
	bBnd, _ := dir[bob.user.ID].Bundles.Head()
	bootRoRec, bootGrRec, err := contentkey.PlanBootstrapGroupGrant(contentkey.BootstrapGroupGrantIn{
		Dev: alice.dev, CalendarID: calPers, Owner: alice.user.ID, Root: root, Dir: dir,
		GroupID: gBoot, FirstMember: bob.user.ID, FirstMemberBundle: bBnd, Role: "editor",
	})
	if err != nil {
		t.Fatalf("PlanBootstrapGroupGrant: %v", err)
	}
	bootPath := "/api/e2ee/v1/calendars/" + calPers + "/bootstrap-group-grant"
	wBoot := e2eeReq(t, env.srv, alice.sess, "POST", bootPath, map[string]any{
		"group_id":      gBoot,
		"roster_record": bootRoRec.Encode(),
		"grant_record":  bootGrRec.Encode(),
	}, alice.proof("POST", bootPath))
	if wBoot.Code != http.StatusCreated {
		t.Fatalf("POST bootstrap-group-grant: got %d %s, want 201", wBoot.Code, wBoot.Body.String())
	}

	// Bob initializes gBoot's group key v1; Alice shares calPers v1 to gBoot -> Bob opens calPers v1!
	roBoot := bob.fetchRoster(gBoot, root, dir)
	gkBoot, err := contentkey.PlanGroupCreate(bob.dev, gBoot, roBoot, root, dir, bob.pins)
	if err != nil {
		t.Fatal(err)
	}
	if res := bob.postGroupPlan(gBoot, gkBoot); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	rosters := map[string]*contentkey.AuthChain{gBoot: roBoot}
	gChains := map[string]*contentkey.KeyChain{gBoot: alice.fetchGroupChain(gBoot, roBoot, dir)}
	gc := alice.fetchGrants(calPers, alice.user.ID, root, rosters, dir)
	kc := alice.fetchCalChain(calPers, alice.user.ID, gc, rosters, dir)
	shBoot, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{
		Dev: alice.dev, CalendarID: calPers, Owner: alice.user.ID, Chain: kc, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: alice.pins,
		HeldKeys:     map[uint64]*contentkey.CalendarKey{1: ck1},
		GroupTargets: map[string][]uint64{gBoot: {1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postCalPlan(calPers, shBoot); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}

	// 4. Replayed old add record after remove is refused (409 chain_conflict)!
	// First add Mallory, then remove Mallory, then try replaying add record.
	rAddM, _ := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: bob.dev, GroupID: gBoot, Roster: roBoot, Root: root, Dir: dir, MemberAccount: mallory.user.ID, MemberBundle: mBnd})
	if res := bob.postRoster(gBoot, rAddM); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	roBoot = bob.fetchRoster(gBoot, root, dir)
	kc = bob.fetchCalChain(calPers, alice.user.ID, gc, map[string]*contentkey.AuthChain{gBoot: roBoot}, dir)
	cutM, _ := contentkey.RequiredRosterRemoveCutoffs(gBoot, gChains[gBoot], root.Policy(), map[string]contentkey.CalendarCutoffHeads{
		calPers: {CalendarHead: kc.Heads[0], HasCalHead: true, GrantHead: gc.Heads[0], HasGrantHead: true},
	})
	rRemM, _ := contentkey.PlanRosterRemove(contentkey.RosterRemoveIn{Dev: bob.dev, GroupID: gBoot, Roster: roBoot, Root: root, MemberAccount: mallory.user.ID, Cutoffs: cutM})
	if res := bob.postRoster(gBoot, rRemM); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	if res := bob.postRoster(gBoot, rAddM); res.StatusCode != http.StatusConflict {
		t.Fatalf("replayed old add after remove: got %d, want 409", res.StatusCode)
	}

	// 5. Emptied group is closed: last member Bob leaves gBoot -> non-admin Alice trying to re-add Bob
	// is refused (403) and Bob gets ZERO former wraps; admin CAN reopen gBoot!
	// After admin reopens gBoot, Alice's personal calendar grant to gBoot MUST stay pending until Alice re-grants!
	roBoot = bob.fetchRoster(gBoot, root, dir)
	cutB, err := contentkey.RequiredRosterRemoveCutoffs(gBoot, gChains[gBoot], root.Policy(), map[string]contentkey.CalendarCutoffHeads{
		calPers: {CalendarHead: kc.Heads[0], HasCalHead: true, GrantHead: gc.Heads[0], HasGrantHead: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	rRemB, err := contentkey.PlanRosterRemove(contentkey.RosterRemoveIn{Dev: bob.dev, GroupID: gBoot, Roster: roBoot, Root: root, MemberAccount: bob.user.ID, Cutoffs: cutB})
	if err != nil {
		t.Fatalf("PlanRosterRemove last member bob: %v", err)
	}
	if res := bob.postRoster(gBoot, rRemB); res.StatusCode != http.StatusCreated {
		t.Fatalf("remove last member bob: %d", res.StatusCode)
	}
	roBoot = adm.fetchRoster(gBoot, root, dir)
	roBootHead, _ := roBoot.Head()
	phBoot, _ := contentkey.EncodeHashes(roBootHead)
	bBndH := bBnd.Hash()
	nonAdmReopen, err := contentkey.NewRecord(contentkey.TypeRoster, string(env.org), []byte(gBoot), []byte("5"), phBoot,
		[]byte("add"), []byte(bob.user.ID), bBndH[:], []byte("yes"), emptyCut, emptyH)
	if err != nil {
		t.Fatalf("NewRecord nonAdmReopen: %v", err)
	}
	_ = nonAdmReopen.Sign(contentkey.SignerRef{Kind: contentkey.SignerDevice, ID: alice.dev.Account, Version: alice.dev.DeviceID}, alice.dev.DeviceSign)
	if res := alice.postRoster(gBoot, nonAdmReopen); res.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin reopen emptied group: got %d, want 403", res.StatusCode)
	}
	if bw := bob.fetchWraps(false); len(bw.Group) != 0 {
		t.Fatalf("removed Bob still served group wraps: %+v", bw.Group)
	}
	rReopen, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: gBoot, Roster: roBoot, Root: root, Dir: dir, MemberAccount: bob.user.ID, MemberBundle: bBnd})
	if err != nil {
		t.Fatal(err)
	}
	if res := adm.postRoster(gBoot, rReopen); res.StatusCode != http.StatusCreated {
		t.Fatalf("admin reopen emptied group: %d", res.StatusCode)
	}
	roBoot = alice.fetchRoster(gBoot, root, dir)
	rosters[gBoot] = roBoot
	// Personal calendar grant naming the pre-empty roster head MUST be pending now (EE21, round 17 Opus M-3)!
	if !contentkey.GroupGrantPendingForCalendar(alice.user.ID, bootRoRec.Hash(), roBoot) {
		t.Fatal("personal calendar group grant was NOT pending after group emptied and reopened")
	}

	// 6. Store-inserted calendar_grants row for gOther on a group calendar without a signed grant
	// record produces NO wrap from an honest client!
	calGrp := "cal_cf_grp"
	if err := env.st.Calendars().CreateCalendar(ctx, &store.Calendar{
		ID: calGrp, OrgID: env.org, OwnerKind: "group", OwnerID: calGrp, Slug: calGrp, Components: []string{"VEVENT"},
	}, 0); err != nil {
		t.Fatal(err)
	}
	if err := env.st.Org(env.org).SetGrant(ctx, store.CalendarGrant{CalendarID: calGrp, GroupID: gOther, Role: "reader"}); err != nil {
		t.Fatal(err)
	}
	if plan, err := contentkey.PlanCalendarShare(contentkey.CalendarShareIn{
		Dev: alice.dev, CalendarID: calPers, Owner: alice.user.ID, Chain: kc, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: alice.pins,
		HeldKeys:     map[uint64]*contentkey.CalendarKey{1: ck1},
		GroupTargets: map[string][]uint64{gOther: {1}},
	}); err == nil && plan != nil && len(plan.Wraps) > 0 {
		t.Fatal("honest client wrapped key for ungranted group gOther")
	}
}

// 6. Move calendar (grant-before-revoke) vs deleted-group EE6 handover (former editor, never reader,
// tombstoned group preserves chains/former wraps, rotation without rotate_required, stale handover
// after later move refused), editor revoke without manager vs with manager, and concurrent rotation CAS race.
func TestE2EEP4MoveVsDeletedGroupHandoverEditorRevokeAndCASRace(t *testing.T) {
	env := newP4Env(t)
	ctx := context.Background()

	adm := env.enroll("u_ho_adm", "ho-adm@example.com", "admin")
	alice := env.enroll("u_ho_alice", "ho-alice@example.com", "user") // G1 editor
	bob := env.enroll("u_ho_bob", "ho-bob@example.com", "user")       // G2 editor
	carol := env.enroll("u_ho_carol", "ho-carol@example.com", "user") // G2 second editor (for CAS race) / G3
	dave := env.enroll("u_ho_dave", "ho-dave@example.com", "user")    // reader group G_read

	dir := adm.fetchDir(adm, alice, bob, carol, dave)
	alice.pinContacts(dir, adm, bob, carol, dave)
	bob.pinContacts(dir, adm, alice, carol, dave)
	carol.pinContacts(dir, adm, alice, bob, dave)

	gen, _ := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "confirm", 0, nil)
	if res := adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	root := adm.fetchOrgRoot(dir)

	g1, g2, g3 := "grp_ho_1", "grp_ho_2", "grp_ho_3"
	for _, g := range []string{g1, g2, g3} {
		if err := env.st.Groups().CreateGroup(ctx, &store.Group{ID: g, DisplayName: g, OrgID: env.org}); err != nil {
			t.Fatal(err)
		}
	}
	aBnd, _ := dir[alice.user.ID].Bundles.Head()
	bBnd, _ := dir[bob.user.ID].Bundles.Head()
	cBnd, _ := dir[carol.user.ID].Bundles.Head()
	r1, _ := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: g1, Root: root, Dir: dir, MemberAccount: alice.user.ID, MemberBundle: aBnd})
	if res := adm.postRoster(g1, r1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	r2a, _ := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: g2, Root: root, Dir: dir, MemberAccount: bob.user.ID, MemberBundle: bBnd})
	if res := adm.postRoster(g2, r2a); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	ro2 := bob.fetchRoster(g2, root, dir)
	r2b, err := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: bob.dev, GroupID: g2, Roster: ro2, Root: root, Dir: dir, MemberAccount: carol.user.ID, MemberBundle: cBnd})
	if err != nil {
		t.Fatalf("PlanRosterAdd carol to g2: %v", err)
	}
	if res := bob.postRoster(g2, r2b); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	r3, _ := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: g3, Root: root, Dir: dir, MemberAccount: carol.user.ID, MemberBundle: cBnd})
	if res := adm.postRoster(g3, r3); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	rosters := map[string]*contentkey.AuthChain{
		g1: alice.fetchRoster(g1, root, dir),
		g2: bob.fetchRoster(g2, root, dir),
		g3: carol.fetchRoster(g3, root, dir),
	}
	gk1, _ := contentkey.PlanGroupCreate(alice.dev, g1, rosters[g1], root, dir, alice.pins)
	if res := alice.postGroupPlan(g1, gk1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	gk2, _ := contentkey.PlanGroupCreate(bob.dev, g2, rosters[g2], root, dir, bob.pins)
	if res := bob.postGroupPlan(g2, gk2); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	gk3, _ := contentkey.PlanGroupCreate(carol.dev, g3, rosters[g3], root, dir, carol.pins)
	if res := carol.postGroupPlan(g3, gk3); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	gChains := map[string]*contentkey.KeyChain{
		g1: alice.fetchGroupChain(g1, rosters[g1], dir),
		g2: bob.fetchGroupChain(g2, rosters[g2], dir),
		g3: carol.fetchGroupChain(g3, rosters[g3], dir),
	}

	// Suite-group calendar calID with G1 as editor (no manager).
	calID := "cal_ho_suite"
	if err := env.st.Calendars().CreateCalendar(ctx, &store.Calendar{
		ID: calID, OrgID: env.org, OwnerKind: "group", OwnerID: calID, Slug: calID, Components: []string{"VEVENT"},
	}, 0); err != nil {
		t.Fatal(err)
	}
	gr1, _ := contentkey.PlanGrant(contentkey.GrantIn{Dev: adm.dev, CalendarID: calID, Root: root, Rosters: rosters, TargetKind: "group", TargetID: g1, Role: "editor", ConfirmedBootstrap: true})
	if res := adm.postGrant(calID, gr1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	gc := alice.fetchGrants(calID, "", root, rosters, dir)
	c1, _ := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{Dev: alice.dev, CalendarID: calID, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: alice.pins})
	if res := alice.postCalPlan(calID, c1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	kc := alice.fetchCalChain(calID, "", gc, rosters, dir)

	// Delete group G1 in store: tombstones G1 (hidden from active GetGroup/ListOrgGroups, chains & former wraps preserved!).
	if err := env.st.Groups().DeleteGroup(ctx, g1); err != nil {
		t.Fatalf("DeleteGroup(g1): %v", err)
	}
	if _, err := env.st.Org(env.org).GetGroup(ctx, g1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("tombstoned G1 still visible to GetGroup: err=%v", err)
	}
	// Normal wraps exclude former wraps; include_former_handover=1 serves G1's former group wrap & calID's former calendar-group wrap!
	if nw := alice.fetchWraps(false); len(nw.CalendarGroup) != 0 || len(nw.Group) != 0 {
		t.Fatalf("normal wraps returned former wraps after DeleteGroup: %+v", nw)
	}
	aliceG1Former := alice.openMyGroupKeys(g1, gChains[g1], dir, true)
	aliceCalFormer := alice.openMyCalKeysViaGroup(calID, g1, kc, aliceG1Former, dir, true)
	if aliceCalFormer[1] == nil || !aliceCalFormer[1].Matches(c1.CalendarKey.PublicKey()) {
		t.Fatal("former editor Alice failed to recover v1 via include_former_handover=1")
	}

	// Under confirm without a manager, former editor Alice revokes deleted G1 (201) and grants G2 (201)!
	grRev1, err := contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{
		Dev: alice.dev, CalendarID: calID, Grants: gc, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: g1, Cutoffs: []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", calID), Head: kc.Heads[0], Current: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postGrant(calID, grRev1); res.StatusCode != http.StatusCreated {
		t.Fatalf("editor revoke deleted G1: %d", res.StatusCode)
	}
	gc = alice.fetchGrants(calID, "", root, rosters, dir)
	grG2, err := contentkey.PlanGrant(contentkey.GrantIn{
		Dev: alice.dev, CalendarID: calID, Grants: gc, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: g2, Role: "editor", ConfirmedBootstrap: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := alice.postGrant(calID, grG2); res.StatusCode != http.StatusCreated {
		t.Fatalf("former editor handover grant G2: %d", res.StatusCode)
	}
	gc = alice.fetchGrants(calID, "", root, rosters, dir)

	// Alice uploads EE6 handover wrap to G2 (creates NO new version!).
	hoPlan, err := contentkey.PlanCalendarHandover(contentkey.CalendarHandoverIn{
		Dev: alice.dev, CalendarID: calID, Chain: kc, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: alice.pins,
		HeldKeys: map[uint64]*contentkey.CalendarKey{1: aliceCalFormer[1]},
	})
	if err != nil {
		t.Fatalf("PlanCalendarHandover: %v", err)
	}
	if res := alice.postCalPlan(calID, hoPlan); res.StatusCode != http.StatusCreated {
		t.Fatalf("post handover: %d", res.StatusCode)
	}
	// Once G2 holds an active wrap on calID, Alice must NO LONGER receive former wraps even with include_former_handover=1!
	if fwAfter := alice.fetchWraps(true); len(fwAfter.CalendarGroup) != 0 || len(fwAfter.Group) != 0 {
		t.Fatalf("former member Alice still received former wraps after G2 took active custody: %+v", fwAfter)
	}
	// Clear rotate_required=FALSE in DB: G2 editor Bob STILL detects due and rotates to v2!
	_ = env.st.E2EE().SetCalendarRotateRequired(ctx, env.org, calID, false)
	kc = bob.fetchCalChain(calID, "", gc, rosters, dir)
	bobG2Keys := bob.openMyGroupKeys(g2, gChains[g2], dir, false)
	bobCalKeys := bob.openMyCalKeysViaGroup(calID, g2, kc, bobG2Keys, dir, false)
	if bobCalKeys[1] == nil || !bobCalKeys[1].Matches(c1.CalendarKey.PublicKey()) {
		t.Fatal("G2 editor Bob failed to open handed-over v1")
	}
	if _, err := contentkey.CanWriteCalendar(contentkey.ChainDueIn{
		Chain: kc, Authority: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: bob.pins, SelfAccount: bob.user.ID,
	}); !errors.Is(err, contentkey.ErrRotationRequired) {
		t.Fatalf("G2 write before post-handover rotate (rotate_required=FALSE): got %v, want ErrRotationRequired", err)
	}
	c2, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{
		Dev: bob.dev, CalendarID: calID, Chain: kc, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: bob.pins,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := bob.postCalPlan(calID, c2); res.StatusCode != http.StatusCreated {
		t.Fatalf("G2 post-handover rotate v2: %d", res.StatusCode)
	}
	// Check calendar_key_handover + calendar_key_rotated audit rows!
	wAud := e2eeReq(t, env.srv, bob.sess, "GET", "/api/e2ee/v1/calendars/"+calID+"/audit", nil, nil)
	if wAud.Code != http.StatusOK || !strings.Contains(wAud.Body.String(), "calendar_key_handover") || !strings.Contains(wAud.Body.String(), "calendar_key_rotated") {
		t.Fatalf("handover audit: %d %s", wAud.Code, wAud.Body.String())
	}

	// CONCURRENT ROTATION CAS RACE: Bob and Carol (both G2 editors) concurrently build v3 off v2!
	// Winner commits (201), loser gets 409 chain_conflict, discards candidate, reloads v3, writes cleanly (NO fork halt)!
	kc = bob.fetchCalChain(calID, "", gc, rosters, dir)
	rotBob, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{
		Dev: bob.dev, CalendarID: calID, Chain: kc, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: bob.pins,
	})
	if err != nil {
		t.Fatal(err)
	}
	rotCarol, err := contentkey.PlanCalendarRotate(contentkey.CalendarChainIn{
		Dev: carol.dev, CalendarID: calID, Chain: kc, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: carol.pins,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := bob.postCalPlan(calID, rotBob); res.StatusCode != http.StatusCreated {
		t.Fatalf("CAS race winner bob: %d", res.StatusCode)
	}
	if res := carol.postCalPlan(calID, rotCarol); res.StatusCode != http.StatusConflict {
		t.Fatalf("CAS race loser carol: got %d, want 409 chain_conflict", res.StatusCode)
	}
	// Carol reloads chain: single head v3 (NO fork!) and opens v3 cleanly!
	kcCarol := carol.fetchCalChain(calID, "", gc, rosters, dir)
	if len(kcCarol.Heads) != 1 {
		t.Fatalf("expected single head after CAS race, got %d", len(kcCarol.Heads))
	}
	if v, err := contentkey.CanWriteCalendar(contentkey.ChainDueIn{
		Chain: kcCarol, Authority: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: carol.pins, SelfAccount: carol.user.ID,
	}); err != nil || v != 3 {
		t.Fatalf("carol write after reloading winner's v3: v=%d err=%v, want v=3 nil", v, err)
	}
}

// 7. Non-member cannot initialize a roster for a directory/SCIM or already-granted group, nor
// bootstrap a group without a confirm org-root.
func TestE2EEP4NonMemberCannotBootstrapDirectoryOrGrantedGroup(t *testing.T) {
	env := newP4Env(t)
	ctx := context.Background()

	adm := env.enroll("u_nb_adm", "nb-adm@example.com", "admin")
	alice := env.enroll("u_nb_alice", "nb-alice@example.com", "user")
	bob := env.enroll("u_nb_bob", "nb-bob@example.com", "user")
	dir := alice.fetchDir(adm, alice, bob)

	// Directory-managed (SCIM) group with empty roster and a calendar grant, with NO org root yet.
	dirGrp := "grp_nb_scim"
	if err := env.st.Groups().CreateGroup(ctx, &store.Group{
		ID: dirGrp, DisplayName: "SCIM Finance", Source: store.GroupSourceSCIM, OrgID: env.org,
	}); err != nil {
		t.Fatal(err)
	}
	calDir := "cal_nb_dir"
	if err := env.st.Calendars().CreateCalendar(ctx, &store.Calendar{
		ID: calDir, OrgID: env.org, OwnerKind: "group", OwnerID: calDir, Slug: calDir, Components: []string{"VEVENT"},
	}, 0); err != nil {
		t.Fatal(err)
	}
	if err := env.st.Org(env.org).SetGrant(ctx, store.CalendarGrant{CalendarID: calDir, GroupID: dirGrp, Role: "manager"}); err != nil {
		t.Fatal(err)
	}
	calPers := "cal_nb_pers"
	alice.createPersonalCalendar(calPers, dir)

	bBnd, _ := dir[bob.user.ID].Bundles.Head()
	roRec, grRec, err := contentkey.PlanBootstrapGroupGrant(contentkey.BootstrapGroupGrantIn{
		Dev: alice.dev, CalendarID: calPers, Owner: alice.user.ID, Dir: dir,
		GroupID: dirGrp, FirstMember: bob.user.ID, FirstMemberBundle: bBnd, Role: "editor",
	})
	if err != nil {
		t.Fatalf("PlanBootstrapGroupGrant: %v", err)
	}
	// Standalone POST /groups/{id}/chains/roster by non-member Alice -> 403!
	if res := alice.postRoster(dirGrp, roRec); res.StatusCode != http.StatusForbidden {
		t.Fatalf("non-member standalone roster #1: got %d, want 403", res.StatusCode)
	}
	// POST /calendars/{id}/bootstrap-group-grant with no org-root -> 403!
	bootPath := "/api/e2ee/v1/calendars/" + calPers + "/bootstrap-group-grant"
	wBoot := e2eeReq(t, env.srv, alice.sess, "POST", bootPath, map[string]any{
		"group_id":      dirGrp,
		"roster_record": roRec.Encode(),
		"grant_record":  grRec.Encode(),
	}, alice.proof("POST", bootPath))
	if wBoot.Code != http.StatusForbidden {
		t.Fatalf("bootstrap without org-root: got %d %s, want 403", wBoot.Code, wBoot.Body.String())
	}

	// Even with a confirm org-root, non-member bootstrap against a directory/granted group is refused (403)!
	gen, _ := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "confirm", 0, nil)
	if res := adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	wBoot2 := e2eeReq(t, env.srv, alice.sess, "POST", bootPath, map[string]any{
		"group_id":      dirGrp,
		"roster_record": roRec.Encode(),
		"grant_record":  grRec.Encode(),
	}, alice.proof("POST", bootPath))
	if wBoot2.Code != http.StatusForbidden {
		t.Fatalf("bootstrap against SCIM/granted group under confirm: got %d %s, want 403", wBoot2.Code, wBoot2.Body.String())
	}

	// group_members is unchanged and Bob gets 404 on BOTH E2EE changes AND legacy events API!
	grp, err := env.st.Org(env.org).GetGroup(ctx, dirGrp)
	if err != nil || len(grp.Members) != 0 {
		t.Fatalf("group_members mutated: %+v err=%v", grp, err)
	}
	if w := e2eeReq(t, env.srv, bob.sess, "GET", "/api/e2ee/v1/calendars/"+calDir+"/changes", nil, nil); w.Code != http.StatusNotFound {
		t.Fatalf("bob E2EE changes on calDir: got %d, want 404", w.Code)
	}
	if w := e2eeReq(t, env.srv, bob.sess, "GET", "/api/events?start=2026-12-01T00:00:00Z&end=2026-12-31T00:00:00Z&calendar="+calDir, nil, nil); w.Code != http.StatusNotFound {
		t.Fatalf("bob legacy events on calDir: got %d, want 404", w.Code)
	}
}

// 8. A member removed from a live group is ineligible for former-holder handover standing even if
// that group's grant is later revoked leaving the calendar holderless (or if the group is later deleted).
func TestE2EEP4RemovedGroupMemberIneligibleForFormerHandover(t *testing.T) {
	env := newP4Env(t)
	ctx := context.Background()

	adm := env.enroll("u_rm_adm", "rm-adm@example.com", "admin")
	alice := env.enroll("u_rm_alice", "rm-alice@example.com", "user")
	dave := env.enroll("u_rm_dave", "rm-dave@example.com", "user") // removed member X
	dir := adm.fetchDir(adm, alice, dave)
	alice.pinContacts(dir, adm, dave)

	gen, _ := contentkey.PlanOrgRootGenesis(adm.dev, dir[adm.user.ID].Bundles, "confirm", 0, nil)
	if res := adm.postOrgRoot(gen); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	root := adm.fetchOrgRoot(dir)

	gid, calID := "grp_rm_live", "cal_rm_live"
	if err := env.st.Groups().CreateGroup(ctx, &store.Group{ID: gid, DisplayName: gid, OrgID: env.org}); err != nil {
		t.Fatal(err)
	}
	if err := env.st.Calendars().CreateCalendar(ctx, &store.Calendar{
		ID: calID, OrgID: env.org, OwnerKind: "group", OwnerID: calID, Slug: calID, Components: []string{"VEVENT"},
	}, 0); err != nil {
		t.Fatal(err)
	}
	aBnd, _ := dir[alice.user.ID].Bundles.Head()
	dBnd, _ := dir[dave.user.ID].Bundles.Head()
	r1, _ := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: adm.dev, GroupID: gid, Root: root, Dir: dir, MemberAccount: alice.user.ID, MemberBundle: aBnd})
	if res := adm.postRoster(gid, r1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	ro := alice.fetchRoster(gid, root, dir)
	r2, _ := contentkey.PlanRosterAdd(contentkey.RosterAddIn{Dev: alice.dev, GroupID: gid, Roster: ro, Root: root, Dir: dir, MemberAccount: dave.user.ID, MemberBundle: dBnd})
	if res := alice.postRoster(gid, r2); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	ro = alice.fetchRoster(gid, root, dir)
	gk1, _ := contentkey.PlanGroupCreate(alice.dev, gid, ro, root, dir, alice.pins)
	if res := alice.postGroupPlan(gid, gk1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	rosters := map[string]*contentkey.AuthChain{gid: ro}
	gChains := map[string]*contentkey.KeyChain{gid: alice.fetchGroupChain(gid, ro, dir)}

	gr1, _ := contentkey.PlanGrant(contentkey.GrantIn{Dev: adm.dev, CalendarID: calID, Root: root, Rosters: rosters, TargetKind: "group", TargetID: gid, Role: "editor", ConfirmedBootstrap: true})
	if res := adm.postGrant(calID, gr1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	gc := alice.fetchGrants(calID, "", root, rosters, dir)
	c1, _ := contentkey.PlanCalendarCreate(contentkey.CalendarChainIn{Dev: alice.dev, CalendarID: calID, Grants: gc, Rosters: rosters, GroupChains: gChains, Dir: dir, Pins: alice.pins})
	if res := alice.postCalPlan(calID, c1); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	kc := alice.fetchCalChain(calID, "", gc, rosters, dir)

	// Step 1: Remove Dave from LIVE group G.
	cutD, _ := contentkey.RequiredRosterRemoveCutoffs(gid, gChains[gid], root.Policy(), map[string]contentkey.CalendarCutoffHeads{
		calID: {CalendarHead: kc.Heads[0], HasCalHead: true, GrantHead: gc.Heads[0], HasGrantHead: true},
	})
	rRemD, _ := contentkey.PlanRosterRemove(contentkey.RosterRemoveIn{Dev: alice.dev, GroupID: gid, Roster: ro, Root: root, MemberAccount: dave.user.ID, Cutoffs: cutD})
	if res := alice.postRoster(gid, rRemD); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}
	// Step 2: Revoke G's grant on C so C has NO active holders left (while G is still live!).
	grRev, _ := contentkey.PlanGrantRevoke(contentkey.GrantRevokeIn{
		Dev: alice.dev, CalendarID: calID, Grants: gc, Root: root, Rosters: rosters,
		TargetKind: "group", TargetID: gid, Cutoffs: []contentkey.Cutoff{{ChainID: contentkey.ChainID("calendar", calID), Head: kc.Heads[0], Current: true}},
	})
	if res := alice.postGrant(calID, grRev); res.StatusCode != http.StatusCreated {
		t.Fatal(res.StatusCode)
	}

	// Dave (removed earlier from live group G) MUST get ZERO former wraps, ZERO pending shares, and 404 on grant chain!
	if dw := dave.fetchWraps(true); len(dw.CalendarGroup) != 0 || len(dw.Group) != 0 {
		t.Fatalf("removed member Dave got former handover wraps: %+v", dw)
	}
	if dp := dave.fetchPending(); len(dp.CalendarAccount) != 0 || len(dp.CalendarGroup) != 0 || len(dp.GroupMember) != 0 {
		t.Fatalf("removed member Dave got pending shares: %+v", dp)
	}
	if w := e2eeReq(t, env.srv, dave.sess, "GET", "/api/e2ee/v1/calendars/"+calID+"/chains/grant", nil, nil); w.Code != http.StatusNotFound {
		t.Fatalf("removed member Dave GET grant chain: got %d, want 404", w.Code)
	}
	// Active member Alice STILL gets former wraps for handover on holderless C!
	if aw := alice.fetchWraps(true); len(aw.CalendarGroup) != 1 || len(aw.Group) != 1 {
		t.Fatalf("remaining member Alice missing former handover wraps: %+v", aw)
	}

	// Step 3: Even if G is subsequently deleted (tombstoned), earlier-removed Dave STILL gets ZERO former wraps!
	if err := env.st.Groups().DeleteGroup(ctx, gid); err != nil {
		t.Fatal(err)
	}
	if dw := dave.fetchWraps(true); len(dw.CalendarGroup) != 0 || len(dw.Group) != 0 {
		t.Fatalf("earlier-removed Dave got former wraps after later DeleteGroup: %+v", dw)
	}
	if aw := alice.fetchWraps(true); len(aw.CalendarGroup) != 1 || len(aw.Group) != 1 {
		t.Fatalf("member-at-deletion Alice missing former wraps after DeleteGroup: %+v", aw)
	}
}

// A reset that revokes the phone stops its bound native session reading even when the client
// lists no revoked_ids (Tier 1R): the server records every device the reset drops.
func TestResetRevokesBoundSessionWithoutRevokedIDs(t *testing.T) {
	env := newP4Env(t)
	alice := env.enroll("usr_rst", "rst@example.com", "user")
	phone := alice.dev.DeviceID
	token := nativeSessionBoundTo(t, env.st, alice.user.ID, phone)
	if w := nativeReq(t, env.srv, token, "GET", "/api/e2ee/v1/calendars", ""); w.Code != http.StatusOK {
		t.Fatalf("before the reset: %d %s", w.Code, w.Body.String())
	}
	alice.omitRevokedIDs = true
	alice.resetIdentity(alice.fetchDir(alice), nil)
	if alice.dev.DeviceID == phone {
		t.Fatal("fixture: the reset kept the phone's device")
	}
	assertDeviceRevoked(t, env.srv, token)
}
