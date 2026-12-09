package contentkey

import (
	"errors"
	"unicode/utf8"
)

// Sealed calendar metadata (E2EE spec EE3): a client-created calendar's name and description are
// one calendar-level part, a KCP2 list holding a single base under a calendar key version, with
// an empty object UID in its AAD. The plaintext is bind(name, description).

// Limits on a calendar's sealed name and description, and on the encoded list a server accepts.
const (
	MaxCalendarName        = 255
	MaxCalendarDescription = 4096
	MaxCalendarMeta        = 8 << 10
)

// SealCalendarMeta seals name and description as c's calendar-level part in org.
func (c *CalendarKey) SealCalendarMeta(org, name, description string) ([]byte, error) {
	if !utf8.ValidString(name) || !utf8.ValidString(description) || len(name) > MaxCalendarName || len(description) > MaxCalendarDescription {
		return nil, errors.New("contentkey: calendar name or description too long or not UTF-8")
	}
	p, err := c.SealV2(org, PartV2{Kind: PartBase, Seq: 1, Provenance: "client"}, "", bindB(s2b(name), s2b(description)))
	if err != nil {
		return nil, err
	}
	return EncodePartsV2([]PartV2{p})
}

// OpenCalendarMeta opens a calendar-level part c sealed in org.
func (c *CalendarKey) OpenCalendarMeta(org string, sealed []byte) (name, description string, err error) {
	p, ok := calendarMetaPart(sealed)
	if !ok {
		return "", "", ErrOpen
	}
	pt, err := c.OpenV2(org, p, "", nil)
	if err != nil {
		return "", "", ErrOpen
	}
	f, err := unbind(pt, 2)
	if err != nil {
		return "", "", ErrOpen
	}
	return string(f[0]), string(f[1]), nil
}

// CalendarMetaVersion is the calendar key version sealed metadata names, for a server that can't
// open it: ok is false for anything but one calendar-key base part within MaxCalendarMeta.
func CalendarMetaVersion(sealed []byte) (version uint64, ok bool) {
	p, ok := calendarMetaPart(sealed)
	return p.KeyVersion, ok
}

func calendarMetaPart(sealed []byte) (PartV2, bool) {
	if len(sealed) > MaxCalendarMeta {
		return PartV2{}, false
	}
	parts, err := DecodePartsV2(sealed)
	if err != nil || len(parts) != 1 {
		return PartV2{}, false
	}
	p := parts[0]
	if p.Kind != PartBase || p.Ref != RefCalendar || p.KeyVersion == 0 || p.KeepAlarms || p.Provenance != "client" {
		return PartV2{}, false
	}
	return p, true
}
