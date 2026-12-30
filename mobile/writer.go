package mobile

import (
	"bytes"
	"encoding/json"
	"errors"
	"time"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/google/uuid"
)

// ToSign is something the phone's own key signs in Android Keystore: Kotlin signs Message with
// SHA256withECDSA and hands the signature to Signed. It holds no secret.
type ToSign struct {
	message []byte
	signed  func(signature []byte) ([]byte, error)
}

// Message is what the key signs.
func (s *ToSign) Message() []byte { return bytes.Clone(s.message) }

// Signed is what goes to the server: a registration's body, or the value of a write's proof header.
func (s *ToSign) Signed(signature []byte) ([]byte, error) {
	return run([][]byte{signature}, func() ([]byte, error) {
		if s.signed == nil || len(signature) == 0 {
			return nil, errFailed
		}
		return s.signed(bytes.Clone(signature))
	})
}

// UnlockAccountForWriting is UnlockAccount, and vouches for the key this phone made for the sign-in with
// the payload's web signer: publicKey is an uncompressed P-256 point, binding the session's proof
// binding. Without a usable key the account opens all the same, and only WriterRegistration fails.
func UnlockAccountForWriting(served, payload []byte, binding string, publicKey []byte, nowMillis int64) (*Account, error) {
	return unlock(served, payload, func(core *clientcore.UnlockedAccount) *clientcore.WriterRegistration {
		if len(binding) > maxName || len(publicKey) > maxName {
			return nil
		}
		r, err := core.RegisterWriter(payload, binding, bytes.Clone(publicKey), time.UnixMilli(nowMillis))
		if err != nil {
			return nil
		}
		return r
	})
}

// WriterRegistration is the body of POST /api/e2ee/v1/accounts/me/phone-writer, once it is signed. The
// server takes it for a minute after nowMillis of the unlock.
func (a *Account) WriterRegistration() (*ToSign, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.core == nil || a.writer == nil {
		return nil, errFailed
	}
	return &ToSign{a.writer.ToSign(), a.writer.Signed}, nil
}

// WriteToSign makes the proof for one request (JSON, clientcore.NewWriteProof) with exactly this body.
// Every sending needs a new one.
func WriteToSign(request, body []byte, nowMillis int64) (*ToSign, error) {
	return runWithin(clientcore.MaxObjectInput, [][]byte{request, body}, func() (*ToSign, error) {
		w, err := clientcore.NewWriteProof(request, body, time.UnixMilli(nowMillis))
		if err != nil {
			return nil, err
		}
		return &ToSign{w.ToSign(), w.Signed}, nil
	})
}

// NewUID names a new entry. The app stores it with the text before it seals, so a retry names the same one.
func NewUID() string { return uuid.NewString() }

// LateParts is clientcore.LateParts: JSON in, a JSON list out, which goes into the item's "late". When it
// fails the entry must not be edited. It also fails for a Before that is there but damaged: what was late then
// is not known any more.
func LateParts(raw []byte) ([]byte, error) {
	return runWithin(clientcore.MaxObjectInput, [][]byte{raw}, func() ([]byte, error) {
		var in struct{ Before []byte }
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		if len(in.Before) > 0 {
			if _, err := contentkey.DecodePartsV2(in.Before); err != nil {
				return nil, err
			}
		}
		late, err := clientcore.LateParts(raw)
		if err != nil {
			return nil, err
		}
		return json.Marshal(append([]int{}, late...))
	})
}

// SealedEntry is an entry as the server stores it. It is ciphertext and readable skeleton: no secret.
type SealedEntry struct{ skeleton, sealed []byte }

// Skeleton is the part the server can read.
func (e *SealedEntry) Skeleton() []byte { return bytes.Clone(e.skeleton) }

// Sealed are the entry's sealed parts. No two sealings are the same, so these bytes name one attempt to save.
func (e *SealedEntry) Sealed() []byte { return bytes.Clone(e.sealed) }

// WriteRefusal is why this phone's key can't write here: "shared", "read-only", "due" or, for a closed
// handle, "failed". "" means it can.
func (c *Calendar) WriteRefusal() string {
	if _, err := write(c, nil, func(*clientcore.Collection) (*clientcore.SealedEntry, error) { return &clientcore.SealedEntry{}, nil }); err != nil {
		return err.Error()
	}
	return ""
}

// write is read for the sealing calls. They fail with one of the fixed words of clientcore.Refusal.
func write(c *Calendar, in [][]byte, op func(*clientcore.Collection) (*clientcore.SealedEntry, error)) (*SealedEntry, error) {
	why := clientcore.RefusedFailed
	out, err := read(c, in, func(core *clientcore.Collection) (*SealedEntry, error) {
		err := core.PhoneRefusal()
		if err == nil {
			var e *clientcore.SealedEntry
			if e, err = op(core); err == nil {
				return &SealedEntry{e.Skeleton, e.Sealed}, nil
			}
		}
		if errors.Is(err, clientcore.ErrDeleteWhole) {
			return nil, nil
		}
		errors.As(err, &why)
		return nil, err
	})
	if err != nil {
		return nil, why
	}
	return out, nil
}

// edit is write for a change to a served object (JSON, clientcore.PersonalItem). Its "late" must be there, also
// when LateParts found none: without it nobody checked, and that is not "nothing late".
func (c *Calendar) edit(served []byte, in [][]byte, op func(*clientcore.Collection, clientcore.PersonalItem) (*clientcore.SealedEntry, error)) (*SealedEntry, error) {
	return write(c, append(in, served), func(core *clientcore.Collection) (*clientcore.SealedEntry, error) {
		item, err := clientcore.ParseItem(served)
		if err != nil {
			return nil, err
		}
		if item.Late == nil {
			return nil, errFailed
		}
		if err := clientcore.PhoneEntryRefusal(item); err != nil {
			return nil, err
		}
		return op(core, item)
	})
}

// SealNewEvent builds an event named uid from the editor's fields (JSON, calendar.EventFields) and seals it.
func (c *Calendar) SealNewEvent(uid string, fields []byte, nowMillis int64) (*SealedEntry, error) {
	return write(c, [][]byte{[]byte(uid), fields}, func(core *clientcore.Collection) (*clientcore.SealedEntry, error) {
		return core.SealNewEvent(uid, fields, time.UnixMilli(nowMillis))
	})
}

// SealEditEvent applies the editor's edit (JSON, clientcore.EventEdit) to a served event.
func (c *Calendar) SealEditEvent(served, edit []byte, nowMillis int64) (*SealedEntry, error) {
	return c.edit(served, [][]byte{edit}, func(core *clientcore.Collection, item clientcore.PersonalItem) (*clientcore.SealedEntry, error) {
		return core.SealEditEvent(item, edit, time.UnixMilli(nowMillis))
	})
}

// SealDeleteOccurrence takes one occurrence out of a served event. A nil SealedEntry with no error means
// it was the last one: delete the whole entry.
func (c *Calendar) SealDeleteOccurrence(served []byte, recurrenceID string, nowMillis int64) (*SealedEntry, error) {
	return c.edit(served, [][]byte{[]byte(recurrenceID)}, func(core *clientcore.Collection, item clientcore.PersonalItem) (*clientcore.SealedEntry, error) {
		return core.SealDeleteOccurrence(item, recurrenceID, time.UnixMilli(nowMillis))
	})
}

// SealNewTask builds a task named uid from the editor's fields (JSON, tasks.Fields) and seals it.
func (c *Calendar) SealNewTask(uid string, fields []byte, nowMillis int64) (*SealedEntry, error) {
	return write(c, [][]byte{[]byte(uid), fields}, func(core *clientcore.Collection) (*clientcore.SealedEntry, error) {
		return core.SealNewTask(uid, fields, time.UnixMilli(nowMillis))
	})
}

// SealEditTask applies the editor's fields (JSON, tasks.Fields) to a served task for a viewer in zone.
func (c *Calendar) SealEditTask(served, fields []byte, zone string, nowMillis int64) (*SealedEntry, error) {
	return c.edit(served, [][]byte{fields, []byte(zone)}, func(core *clientcore.Collection, item clientcore.PersonalItem) (*clientcore.SealedEntry, error) {
		return core.SealEditTask(item, fields, zone, time.UnixMilli(nowMillis))
	})
}
