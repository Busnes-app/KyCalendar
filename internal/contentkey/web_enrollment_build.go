package contentkey

import "github.com/Busnes-app/ky-primitives/hybridsig"

// WebEnrollmentInput contains the browser-generated public keys and encrypted
// keyring envelope. The independent slot seed and device secrets stay with the
// caller. Signing-only accounts omit both personal collection IDs.
type WebEnrollmentInput struct {
	Org, Account, Email    string
	Device                 Device
	SlotPublic, Wrapped    []byte
	CalendarID, TaskListID string
	ExistingOrgRoot        *Record
}

// BuildWebEnrollment signs each genesis artifact with the caller's ephemeral
// enrollment identity. It returns only material that may be sent to Calendar.
func BuildWebEnrollment(in WebEnrollmentInput, identity *hybridsig.PrivateKey) (*WebEnrollment, error) {
	if identity == nil || in.Org == "" || in.Account == "" || in.Email == "" || in.Device.Kind != ClientWebKeyring || (in.CalendarID == "") != (in.TaskListID == "") {
		return nil, ErrLifecycle
	}
	account, err := NewKeyPair()
	if err != nil {
		return nil, err
	}
	inbox, err := NewKeyPair()
	if err != nil {
		return nil, err
	}
	ref := SignerRef{Kind: SignerIdentity, ID: in.Account, Version: "1"}
	device, err := makeDeviceAdd(in.Org, in.Account, 1, nil, in.Device, ref, identity)
	if err != nil {
		return nil, err
	}
	slot, err := makeSlotAdd(in.Org, in.Account, 1, nil, Slot{ID: "keyring", Kind: string(SlotKeyring), PublicKey: in.SlotPublic}, ref, identity)
	if err != nil {
		return nil, err
	}
	aw, err := SealAccountToSlotV2(in.Org, in.Account, "keyring", SlotKeyring, in.SlotPublic, 1, account)
	if err != nil {
		return nil, err
	}
	awRecord, err := makeAccountWrapRec(in.Org, in.Account, "keyring", in.SlotPublic, 1, aw, ref, identity)
	if err != nil {
		return nil, err
	}
	inboxWrap, err := SealInboxKeyV2(in.Org, in.Account, 1, 1, account.PublicKey(), inbox)
	if err != nil {
		return nil, err
	}
	dh, sh := device.Hash(), slot.Hash()
	bundle, err := buildBundle(in.Org, in.Account, in.Email, 1, nil, 1, identity.Public().Bytes(), 1, account.PublicKey(), 1, inbox.PublicKey(), dh[:], sh[:], nil, ref, identity, nil, nil)
	if err != nil {
		return nil, err
	}
	pins, sealed, err := makeInitialPins(in.Org, in.Account, 1, account, in.ExistingOrgRoot, in.CalendarID, ref, identity)
	if err != nil {
		return nil, err
	}
	b := &WebEnrollment{Bundle: bundle.Encode(), Device: device.Encode(), Descriptor: slot.Encode(), Wrapped: in.Wrapped, AccountWrapRecord: awRecord.Encode(), AccountWrap: aw, InboxWrap: inboxWrap, Pins: pins.Encode(), PinsSealed: sealed}
	if in.CalendarID != "" {
		build := func(id, name string) (*WebEnrollmentCalendar, error) {
			cal, err := makeEnrollCalendar(in.Org, in.Account, id, 1, account.PublicKey(), bundle.Hash(), ref, identity)
			if err != nil {
				return nil, err
			}
			metadata, err := cal.Key.SealCalendarMeta(in.Org, name, "")
			if err != nil {
				return nil, err
			}
			return &WebEnrollmentCalendar{Create: cal.CreateRecord.Encode(), WrapRecord: cal.SelfWrapRecord.Encode(), WrappedSeed: cal.SelfWrapBytes, Metadata: metadata}, nil
		}
		if b.Calendar, err = build(in.CalendarID, "Calendar"); err != nil {
			return nil, err
		}
		if b.Tasks, err = build(in.TaskListID, "Tasks"); err != nil {
			return nil, err
		}
	}
	return b, nil
}
