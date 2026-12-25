package api_test

import (
	"encoding/base64"
	"encoding/json"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

type signedWebEnrollment struct {
	Batch *contentkey.WebEnrollment `json:"batch"`
	contentkey.EnrollmentCommitment
}

type preparedWebEnrollment struct {
	session      e2eeSession
	body         signedWebEnrollment
	slot, device *contentkey.KeyPair
	signer       *hybridsig.PrivateKey
	deviceID     string
}

// Prepare the same delivered handoff and signed commitment as a newly signed-in browser. ids are the
// calendar's and the task list's, unless they are the usual ones.
func (e *p4Env) prepareWebEnrollment(u *store.User, ids ...string) preparedWebEnrollment {
	t := e.t
	t.Helper()
	recipient, err := xwing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	pk := base64.RawURLEncoding.EncodeToString(recipient.Public().Bytes())
	binding := keyringhandoff.Binding{ClientID: "kycalendar", OrgID: string(e.org), UserID: u.SSOSubject, Issuer: "https://id.example", RedirectURI: "https://cal.example/api/sso/kysignon/callback", KeyringPK: pk, Code: "spent", Nonce: "nonce", HandoffExpected: true}
	sess := makeHandoffSession(t, e.st, e.cfg, u, &store.CalendarHandoff{Binding: binding, Delivered: true})
	claim := e2eeReq(t, e.srv, sess, "POST", "/api/auth/sso/keyring-binding", nil, nil)
	var reply struct {
		Cap string `json:"enrollment_cap_sealed"`
	}
	if err := json.Unmarshal(claim.Body.Bytes(), &reply); err != nil || claim.Code != 200 || reply.Cap == "" {
		t.Fatalf("claim setup for %s: %d", u.ID, claim.Code)
	}
	packet, err := base64.RawURLEncoding.DecodeString(reply.Cap)
	if err != nil {
		t.Fatal(err)
	}
	const label = "kycalendar/initial-setup-cap/v1"
	aad, err := keyringhandoff.MarshalTranscript(label, string(e.org), u.SSOSubject, binding.Code, pk)
	if err != nil {
		t.Fatal(err)
	}
	cap, err := xwing.Open(recipient, append([]byte(label+"\x00"), aad...), aad, packet)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(cap)
	identity, sign := e2eeHybridKey(t), e2eeHybridKey(t)
	slot, err := contentkey.NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	device, err := contentkey.NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	in := contentkey.WebEnrollmentInput{Org: string(e.org), Account: u.ID, Email: u.Email, Device: contentkey.Device{ID: "web-" + u.ID, Kind: contentkey.ClientWebKeyring, XWing: device.PublicKey(), Signing: sign.Public().Bytes()}, SlotPublic: slot.PublicKey(), Wrapped: append([]byte{1, 0, 0, 0, 1}, make([]byte, 64)...)}
	in.CalendarID = api.CalendarIDForTest("cal-init-" + u.ID)
	in.TaskListID = api.CalendarIDForTest("tasks-init-" + u.ID)
	if len(ids) == 2 {
		in.CalendarID, in.TaskListID = ids[0], ids[1]
	}
	batch, err := contentkey.BuildWebEnrollment(in, identity)
	if err != nil {
		t.Fatal(err)
	}
	c, err := batch.SignCommitment(identity, cap, string(e.org), u.SSOSubject, binding.Code, pk)
	if err != nil {
		t.Fatal(err)
	}
	return preparedWebEnrollment{
		session: sess, body: signedWebEnrollment{batch, c},
		slot: slot, device: device, signer: sign, deviceID: in.Device.ID,
	}
}

func (e *p4Env) enrollHosted(u *store.User) *p4Client {
	t := e.t
	t.Helper()
	prepared := e.prepareWebEnrollment(u)
	sess := prepared.session
	enrolled := e2eeReq(t, e.srv, sess, "POST", "/api/e2ee/v1/accounts/me/enroll", prepared.body, nil)
	if enrolled.Code != 201 {
		t.Fatalf("enroll %s: %d %s", u.ID, enrolled.Code, enrolled.Body.String())
	}
	live := e2eeReq(t, e.srv, sess, "GET", "/api/auth/session", nil, nil)
	var session struct {
		Binding string `json:"proof_binding"`
	}
	if err := json.Unmarshal(live.Body.Bytes(), &session); err != nil || live.Code != 200 || session.Binding == "" {
		t.Fatal("missing browser proof binding")
	}
	sess.tokenHash = session.Binding // The fixture uses this field only for signing proofs.
	client := &p4Client{env: e, user: u, sess: sess}
	ac := client.fetchDir(client)[u.ID]
	slots, err := e.st.E2EE().ListAccountKeySlots(t.Context(), e.org, u.ID)
	if err != nil || len(slots) != 1 {
		t.Fatal("missing committed slot")
	}
	aw, err := contentkey.DecodeRecord(slots[0].AccountWrapRecord)
	if err != nil {
		t.Fatal(err)
	}
	account, err := contentkey.OpenAccountFromSlotV2(string(e.org), u.ID, prepared.slot, contentkey.SlotKeyring, "keyring", aw, slots[0].AccountWrap, true, ac)
	if err != nil {
		t.Fatal(err)
	}
	inbox, err := contentkey.OpenInboxKeyV2(string(e.org), u.ID, 1, 1, account, prepared.body.Batch.InboxWrap, ac)
	if err != nil {
		t.Fatal(err)
	}
	client.dev = &contentkey.VerifiedDevice{Org: string(e.org), Account: u.ID, Email: u.Email, DeviceID: prepared.deviceID, ClientKind: contentkey.ClientWebKeyring, DeviceXWing: prepared.device, DeviceSign: prepared.signer, AccountVer: 1, AccountKey: account, InboxVer: 1, InboxKey: inbox}
	client.acctKeys = map[uint64]*contentkey.KeyPair{1: account}
	return client
}
