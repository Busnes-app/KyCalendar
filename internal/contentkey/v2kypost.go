package contentkey

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"
)

// KyPost's pinned keys and sealed external mail (E2EE spec EE10, Launch trust).

// kypostPinFile is the release's pin file. The repository holds no production key: a release
// replaces this file with the owner's ceremony output and rebuilds, with no code change. Until
// Krotri Verify ships, the web bundle that carries it is only as trustworthy as the server that
// serves the bundle (the spec's Launch trust claim).
//
//go:embed kypost-pins.json
var kypostPinFile []byte

// KyPostPinFormat names the pin file's format.
const KyPostPinFormat = "kycalendar-kypost-pins/1"

// KyPostPinFile is the pin file as written by kycalendar-kypost-keys, one entry per cell.
type KyPostPinFile struct {
	Format string                   `json:"format"`
	Cells  map[string]KyPostPinCell `json:"cells"`
}

// KyPostPinCell is a cell's offline release-signing public keys (hybridsig encoding, by release
// key ID) and the encoded kypost-key records they signed.
type KyPostPinCell struct {
	ReleaseKeys map[string][]byte `json:"release_keys"`
	SendingKeys [][]byte          `json:"sending_keys"`
}

// KyPostPins is a release's pinned KyPost material, one entry per cell.
type KyPostPins struct{ cells map[string]kypostPin }

// ErrKyPostPins is a pin file that isn't in KyPostPinFormat.
var ErrKyPostPins = errors.New("contentkey: malformed KyPost pin file")

// ParseKyPostPins reads a release pin file. Only a release's own file is ever parsed: never
// bytes a server returned. Each release key must parse; records are checked when used.
func ParseKyPostPins(file []byte) (*KyPostPins, error) {
	var f KyPostPinFile
	dec := json.NewDecoder(bytes.NewReader(file))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil || dec.More() || f.Format != KyPostPinFormat {
		return nil, ErrKyPostPins
	}
	p := &KyPostPins{cells: map[string]kypostPin{}}
	for cell, c := range f.Cells {
		if cell == "" || len(c.ReleaseKeys) == 0 {
			return nil, ErrKyPostPins
		}
		for id, k := range c.ReleaseKeys {
			if _, err := hybridsig.ParsePublicKey(k); id == "" || err != nil {
				return nil, ErrKyPostPins
			}
		}
		p.cells[cell] = kypostPin{release: c.ReleaseKeys, keys: c.SendingKeys}
	}
	return p, nil
}

// releaseKyPostPins is the build's pin set. A malformed file pins nothing, so no external mail
// can be sealed (fail closed); TestV2KyPostPinFile keeps the committed file well-formed.
func releaseKyPostPins() *KyPostPins {
	p, err := ParseKyPostPins(kypostPinFile)
	if err != nil {
		return &KyPostPins{}
	}
	return p
}

// ReleaseKyPostPins is the build's pin set (kypost-pins.json).
func ReleaseKyPostPins() *KyPostPins { return kypostPins }

// SendingKeys returns cell's sending keys valid at now, signed by one of cell's release keys,
// newest version first. A release carries the current and the next key with overlapping
// validity, so a client one release behind still sends.
func (p *KyPostPins) SendingKeys(cell string, now time.Time) []KyPostKey {
	if p == nil {
		return nil
	}
	c := p.cells[cell]
	return verifyKyPostKeys(cell, c.release, c.keys, now)
}

const infoV2KyPostMail = "kycalendar/e2ee/v2/kypost-mail"

// KyPostMail is the AAD of an external iMIP message sealed to KyPost's sending key (EE10): KyPost
// sends it only for this sender, to this recipient, once per message ID.
type KyPostMail struct {
	Cell, Org, SenderAccount string
	Sender, Recipient        string // addr-specs, lower case, no mailto:
	Method, MessageID        string
	KeyVersion               uint64
	Expires                  uint64 // Unix seconds, at most KyPostMailTTL after sealing
}

// KyPostMailTTL is how long KyCalendar keeps a sealed payload and KyPost accepts it (KyPost's
// docs/calendar-sealed-send.md, section 3): after Expires both sides delete it.
const KyPostMailTTL = 24 * time.Hour

// AAD is bind(cell, org_id, sender account, from, recipient, method, message ID, key version,
// expires), as KyPost's contract fixes it.
func (m KyPostMail) AAD() []byte {
	return bindB(s2b(m.Cell), s2b(m.Org), s2b(m.SenderAccount), s2b(m.Sender), s2b(m.Recipient), s2b(m.Method),
		s2b(m.MessageID), encInt(m.KeyVersion), encInt(m.Expires))
}

// ValidKyPostMessageID reports whether id is a contract message ID: 22 to 64 characters of
// base64url without padding (16 or more random bytes).
func ValidKyPostMessageID(id string) bool {
	if len(id) < 22 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func kypostAddr(a string) bool {
	return a != "" && a == strings.ToLower(a) && !strings.HasPrefix(a, "mailto:") && strings.Count(a, "@") == 1
}

// SealKyPostMail seals one recipient's iCalendar object to a pinned sending key, setting m's key
// version. The caller takes key from KyPostPins.SendingKeys, never from a server, and sets
// Expires no more than KyPostMailTTL ahead.
func SealKyPostMail(m KyPostMail, key KyPostKey, imip []byte) (KyPostMail, []byte, error) {
	if m.Cell == "" || m.Org == "" || m.SenderAccount == "" || !kypostAddr(m.Sender) || !kypostAddr(m.Recipient) ||
		(m.Method != "REQUEST" && m.Method != "CANCEL" && m.Method != "REPLY") || !ValidKyPostMessageID(m.MessageID) ||
		m.Expires == 0 || key.Version == 0 {
		return m, nil, ErrTrust
	}
	pub, err := parsePublicKey(key.PublicKey)
	if err != nil {
		return m, nil, err
	}
	m.KeyVersion = key.Version
	ct, err := xwing.Seal(pub, s2b(infoV2KyPostMail), m.AAD(), imip)
	return m, ct, err
}

// infoV2KyPostInbound labels an invitation KyPost received by mail and sealed at its edge to the
// recipient's calendar inbox key (KyPost's contract, section 4b).
const infoV2KyPostInbound = "kycalendar/e2ee/v2/kypost-inbound"

// KyPostInbound is the fields KyPost binds to a sealed inbound invitation.
type KyPostInbound struct {
	Cell, Org, Account string
	From, EventID      string
	InboxKeyVersion    uint64
}

// AAD is bind(cell, org_id, account, from, event ID, inbox key version).
func (in KyPostInbound) AAD() []byte {
	return bindB(s2b(in.Cell), s2b(in.Org), s2b(in.Account), s2b(in.From), s2b(in.EventID), encInt(in.InboxKeyVersion))
}

// SealKyPostInbound is KyPost's side of section 4b, here for tests and vectors.
func SealKyPostInbound(inboxPublic []byte, in KyPostInbound, object []byte) ([]byte, error) {
	pub, err := parsePublicKey(inboxPublic)
	if err != nil {
		return nil, err
	}
	return xwing.Seal(pub, s2b(infoV2KyPostInbound), in.AAD(), object)
}

// OpenKyPostInbound opens a sealed inbound invitation with the account's inbox key. The object
// came from outside by mail: it is untrusted (EE8), whatever it says.
func OpenKyPostInbound(inbox *KeyPair, in KyPostInbound, sealed []byte) ([]byte, error) {
	if inbox == nil {
		return nil, ErrTrust
	}
	return xwing.Open(inbox.priv, s2b(infoV2KyPostInbound), in.AAD(), sealed)
}
