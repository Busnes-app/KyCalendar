//go:build js && wasm

// Calendar's browser-only cryptography. No server package imports this command.
package main

import (
	"encoding/binary"
	"errors"
	"syscall/js"

	"github.com/Busnes-app/kycalendar/internal/clientbooking"
	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/clientitip"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

var errInput = errors.New("invalid Calendar operation input")

// accountInput bounds operations that carry the account's pin history and its contacts'
// public chains, which grow with every member shared to. Object operations keep
// clientcore.MaxInput.
var accountInput = clientcore.MaxAccountInput

// Each operation receives bounded Uint8Arrays. The caller owns the returned JS
// buffers. Drop the copies in Go once the underlying operation is finished.
func operation(arity int, apply func([][]byte) (any, error)) js.Func {
	return bounded(arity, clientcore.MaxInput, apply)
}

func accountOperation(arity int, apply func([][]byte) (any, error)) js.Func {
	return bounded(arity, accountInput, apply)
}

func bounded(arity, limit int, apply func([][]byte) (any, error)) js.Func {
	return js.FuncOf(func(_ js.Value, args []js.Value) (answer any) {
		// A panic would end the module until the page is loaded again.
		defer func() {
			if recover() != nil {
				answer = map[string]any{"error": "Calendar operation failed"}
			}
		}()
		if len(args) != arity {
			return map[string]any{"error": errInput.Error()}
		}
		in := make([][]byte, arity)
		defer func() {
			for _, b := range in {
				clear(b)
			}
		}()
		for i, arg := range args {
			if arg.Type() != js.TypeObject || !arg.InstanceOf(js.Global().Get("Uint8Array")) || arg.Length() > limit {
				return map[string]any{"error": errInput.Error()}
			}
			in[i] = make([]byte, arg.Length())
			js.CopyBytesToGo(in[i], arg)
		}
		result, err := apply(in)
		if err != nil {
			return map[string]any{"error": "Calendar operation failed"}
		}
		return result
	})
}

func copyOut(b []byte) js.Value {
	out := js.Global().Get("Uint8Array").New(len(b))
	js.CopyBytesToJS(out, b)
	return out
}

func generate(_ [][]byte) (any, error) {
	seed, public, err := clientcore.GenerateKeyPair()
	if err != nil {
		return nil, err
	}
	defer clear(seed)
	return map[string]any{"seed": copyOut(seed), "publicKey": copyOut(public)}, nil
}

func openHandoff(in [][]byte) (any, error) {
	plain, err := clientcore.OpenHandoff(in[0], in[1], in[2], in[3])
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	return copyOut(plain), nil
}

func splitObject(in [][]byte) (any, error) {
	skel, plain, err := clientcore.SplitObject(in[0])
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	return map[string]any{"skeleton": copyOut(skel), "base": copyOut(plain)}, nil
}

func safetyNumber(in [][]byte) (any, error) {
	if len(in[2]) != 8 {
		return nil, errInput
	}
	number, err := contentkey.IdentitySafetyNumber(string(in[0]), string(in[1]), binary.BigEndian.Uint64(in[2]), in[3])
	if err != nil {
		return nil, err
	}
	return copyOut(number[:]), nil
}

// exports is what the page sees as calendarWasm.
func exports() map[string]any {
	return map[string]any{
		"enrollmentIdentity":       operation(1, enrollmentIdentity),
		"enrollmentRequest":        operation(5, enrollmentRequest),
		"createPersonalCalendar":   operation(1, createPersonalCalendar),
		"readPersonalItem":         accountOperation(2, readPersonalItem),
		"lateParts":                accountOperation(1, lateParts),
		"writePersonalItem":        accountOperation(3, writePersonalItem),
		"newPersonalEvent":         accountOperation(3, newPersonalEvent),
		"editPersonalEvent":        accountOperation(3, editPersonalEvent),
		"deletePersonalOccurrence": accountOperation(3, deletePersonalOccurrence),
		"newPersonalTask":          accountOperation(3, newPersonalTask),
		"editPersonalTask":         accountOperation(3, editPersonalTask),
		"sealPersonalMetadata":     accountOperation(2, sealPersonalMetadata),
		"parseImport":              operation(3, parseImport),
		"exportBegin":              operation(0, exportBegin),
		"exportItem":               accountOperation(2, exportItem),
		"exportEnd":                operation(0, exportEnd),
		"sealImportedObject":       accountOperation(3, sealImportedObject),
		"personalMetadata":         accountOperation(1, personalMetadata),
		"shareCalendar":            accountOperation(1, shareCalendar),
		"changeAccess":             accountOperation(1, changeAccess),
		"calendarMembers":          accountOperation(1, calendarMembers),
		"writeProof":               accountOperation(2, writeProof),
		"sharedMetadata":           accountOperation(1, sharedMetadata),
		"chainOwner":               accountOperation(1, chainOwner),
		"grantHead":                accountOperation(1, grantHead),
		"newSharedOwner":           accountOperation(1, newSharedOwner),
		"grantTargets":             accountOperation(2, grantTargets),
		"loadPins":                 accountOperation(1, loadPins),
		"contactStatus":            accountOperation(1, contactStatus),
		"confirmContact":           accountOperation(1, confirmContact),
		"saveGuests":               accountOperation(3, saveGuests),
		"remindGuests":             accountOperation(3, remindGuests),
		"answerGuests":             accountOperation(3, answerGuests),
		"discardGuests":            accountOperation(3, discardGuests),
		"setGuestAnswer":           accountOperation(3, setGuestAnswer),
		"openInboxItem":            accountOperation(3, openInboxItem),
		"fileInboxItem":            accountOperation(3, fileInboxItem),
		"guestPeople":              accountOperation(3, guestPeople),
		"moveMark":                 accountOperation(3, moveMark),
		"unlockAccount":            accountOperation(2, unlockAccount),
		"wipeAccount":              operation(0, func(_ [][]byte) (any, error) { wipeAccount(); return true, nil }),
		"generate":                 operation(0, generate),
		"open":                     operation(4, openHandoff),
		"sealBase":                 operation(3, sealBase),
		"openBase":                 operation(3, openBase),
		"identitySafetyNumber":     operation(4, safetyNumber),
		"splitObject":              operation(1, splitObject),
		"expandSkeleton":           operation(2, expandSkeleton),
		"newMessageID":             operation(0, func(_ [][]byte) (any, error) { return clientitip.NewMessageID() }),
		"bookingPrepare":           operation(1, bookingPrepare),
		"bookingRemail":            operation(1, bookingRemail),
		"bookingAccessHash":        operation(1, func(in [][]byte) (any, error) { return clientbooking.AccessHash(string(in[0])), nil }),
	}
}

func main() {
	js.Global().Set("calendarWasm", exports())
	select {}
}
