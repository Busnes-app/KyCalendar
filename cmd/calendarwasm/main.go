//go:build js && wasm

// Calendar's browser-only cryptography. No server package imports this command.
package main

import (
	// Booking pages turn named zones into times in the browser, which has no zoneinfo files.
	"encoding/binary"
	"errors"
	"syscall/js"
	_ "time/tzdata"

	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/clientbooking"
	"github.com/Busnes-app/kycalendar/internal/clientitip"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
)

var errInput = errors.New("invalid Calendar operation input")

// accountInput bounds operations that carry the account's pin history and its contacts'
// public chains, which grow with every member shared to. Object operations keep
// calendar.MaxObjectSize.
var accountInput = 32 << 20

// Each operation receives bounded Uint8Arrays. The caller owns the returned JS
// buffers. Drop the copies in Go once the underlying operation is finished.
func operation(arity int, apply func([][]byte) (any, error)) js.Func {
	return bounded(arity, calendar.MaxObjectSize, apply)
}

func accountOperation(arity int, apply func([][]byte) (any, error)) js.Func {
	return bounded(arity, accountInput, apply)
}

func bounded(arity, limit int, apply func([][]byte) (any, error)) js.Func {
	return js.FuncOf(func(_ js.Value, args []js.Value) any {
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
	key, err := contentkey.NewKeyPair()
	if err != nil {
		return nil, err
	}
	seed := key.Seed()
	defer clear(seed)
	return map[string]any{"seed": copyOut(seed), "publicKey": copyOut(key.PublicKey())}, nil
}

func openHandoff(in [][]byte) (any, error) {
	key, err := xwing.FromSeed(in[0])
	if err != nil {
		return nil, err
	}
	plain, err := xwing.Open(key, in[1], in[2], in[3])
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	return copyOut(plain), nil
}

func splitObject(in [][]byte) (any, error) {
	skel, base, err := skeleton.SplitV2(in[0], skeleton.Holder)
	if err != nil {
		return nil, err
	}
	plain, err := skeleton.EncodeBase(base, calendar.MaxObjectSize)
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
		"enrollmentIdentity":     operation(1, enrollmentIdentity),
		"enrollmentRequest":      operation(5, enrollmentRequest),
		"createPersonalCalendar": operation(1, createPersonalCalendar),
		"readPersonalItem":       accountOperation(2, readPersonalItem),
		"writePersonalItem":      accountOperation(3, writePersonalItem),
		"personalMetadata":       accountOperation(1, personalMetadata),
		"shareCalendar":          accountOperation(1, shareCalendar),
		"grantTargets":           accountOperation(1, grantTargets),
		"loadPins":               accountOperation(1, loadPins),
		"unlockAccount":          accountOperation(2, unlockAccount),
		"wipeAccount":            operation(0, func(_ [][]byte) (any, error) { wipeAccount(); return true, nil }),
		"generate":               operation(0, generate),
		"open":                   operation(4, openHandoff),
		"sealBase":               operation(3, sealBase),
		"openBase":               operation(3, openBase),
		"identitySafetyNumber":   operation(4, safetyNumber),
		"splitObject":            operation(1, splitObject),
		"newMessageID":           operation(0, func(_ [][]byte) (any, error) { return clientitip.NewMessageID() }),
		"bookingPrepare":         operation(1, bookingPrepare),
		"bookingRemail":          operation(1, bookingRemail),
		"bookingAccessHash":      operation(1, func(in [][]byte) (any, error) { return clientbooking.AccessHash(string(in[0])), nil }),
	}
}

func main() {
	js.Global().Set("calendarWasm", exports())
	select {}
}
