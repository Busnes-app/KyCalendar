package contentkey

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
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
// key ID) and the encoded kypost-key and kypost-arrival-key records they signed. A cell without
// arrival keys proves no arriving mail.
type KyPostPinCell struct {
	ReleaseKeys map[string][]byte `json:"release_keys"`
	SendingKeys [][]byte          `json:"sending_keys"`
	ArrivalKeys [][]byte          `json:"arrival_keys,omitempty"`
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
		p.cells[cell] = kypostPin{release: c.ReleaseKeys, keys: c.SendingKeys, arrivals: c.ArrivalKeys}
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

// The mail contract's own version (KyPost's docs/calendar-sealed-send-v2.md, sections 2 and 4.5).
const (
	kypostContract  = "2"
	infoKyPostMail  = "kycalendar/e2ee/v3/kypost-mail"
	infoKyPostInbox = "kycalendar/e2ee/v3/kypost-inbound"
)

// What the organizer's browser showed for a recipient, bound into the payload: a message sealed as
// one is never sent as the other.
const (
	ClassOutside = "outside" // ordinary, readable mail
	ClassKrotri  = "krotri"  // a guest in another Krotri organization
)

// KyPost's sizes: larger payloads are refused before anything is saved.
const (
	MaxKyPostObject = 40960
	MaxKyPostSealed = 45056
)

// KyPostMail is the AAD of an external iMIP message sealed to KyPost's sending key (EE10): KyPost
// sends it only for this sender, to this recipient, once per message ID.
type KyPostMail struct {
	Cell, Org, SenderAccount string
	Sender, Recipient        string // addr-specs, lower case, no mailto:
	Class                    string // ClassOutside; ClassKrotri once guests there exist
	Method, MessageID        string
	KeyVersion               uint64
	Expires                  uint64 // Unix seconds, at most KyPostMailTTL after sealing
}

// KyPostMailTTL is how long KyCalendar keeps a sealed payload and KyPost accepts it (KyPost's
// docs/calendar-sealed-send-v2.md, section 2): after Expires both sides delete it.
const KyPostMailTTL = 24 * time.Hour

// AAD is bind("2", cell, org_id, sender account, from, recipient, class, method, message ID, key
// version, expires), as KyPost's contract fixes it.
func (m KyPostMail) AAD() []byte {
	return bindB(s2b(kypostContract), s2b(m.Cell), s2b(m.Org), s2b(m.SenderAccount), s2b(m.Sender), s2b(m.Recipient),
		s2b(m.Class), s2b(m.Method), s2b(m.MessageID), encInt(m.KeyVersion), encInt(m.Expires))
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
// Expires no more than KyPostMailTTL ahead. changed says that the recipient was invited before and
// is told so; it is sealed, so no server on the way learns or alters it.
func SealKyPostMail(m KyPostMail, key KyPostKey, imip []byte, changed bool) (KyPostMail, []byte, error) {
	record := ""
	if changed {
		record = "changed"
	}
	if m.Cell == "" || m.Org == "" || m.SenderAccount == "" || !kypostAddr(m.Sender) || !kypostAddr(m.Recipient) ||
		(m.Method != "REQUEST" && m.Method != "CANCEL" && m.Method != "REPLY") || !ValidKyPostMessageID(m.MessageID) ||
		m.Expires == 0 || key.Version == 0 ||
		m.Class != ClassOutside || (changed && m.Method != "REQUEST") || len(imip) > MaxKyPostObject {
		return m, nil, ErrTrust
	}
	pub, err := parsePublicKey(key.PublicKey)
	if err != nil {
		return m, nil, err
	}
	m.KeyVersion = key.Version
	ct, err := xwing.Seal(pub, s2b(infoKyPostMail), m.AAD(), bindB(imip, s2b(record)))
	return m, ct, err
}

// How far KyPost checked who sent an arriving message (its contract, section 4.2b). None of them
// proves the person, only their provider.
const (
	ProofSender       = "sender"        // the From domain signed the mail and what it is made of
	ProofSenderPartly = "sender_partly" // the From domain signed only some of that
	ProofProvider     = "provider"      // only the provider's own domain signed it
)

// KyPostInbound is the fields KyPost binds to a calendar message that arrived by mail and that it
// sealed at its edge to the recipient's calendar inbox key.
type KyPostInbound struct {
	Cell, Org, Account    string
	From, Method, EventID string
	InboxKeyVersion       uint64
	InboxKeyHash, Proof   string // KyPostKeyHash of the key sealed to; one of the proofs above
}

// AAD is bind("2", cell, org_id, account, from, method, event ID, inbox key version, inbox key hash,
// proof).
func (in KyPostInbound) AAD() []byte {
	return bindB(s2b(kypostContract), s2b(in.Cell), s2b(in.Org), s2b(in.Account), s2b(in.From), s2b(in.Method),
		s2b(in.EventID), encInt(in.InboxKeyVersion), s2b(in.InboxKeyHash), s2b(in.Proof))
}

// KyPostKeyHash is how KyPost and KyCalendar name an inbox public key to each other.
func KyPostKeyHash(inboxPublic []byte) string {
	h := sha256.Sum256(inboxPublic)
	return hex.EncodeToString(h[:])
}

// SealKyPostInbound is KyPost's side of section 4b, here for tests and vectors.
func SealKyPostInbound(inboxPublic []byte, in KyPostInbound, object []byte) ([]byte, error) {
	pub, err := parsePublicKey(inboxPublic)
	if err != nil {
		return nil, err
	}
	return xwing.Seal(pub, s2b(infoKyPostInbox), in.AAD(), object)
}

// OpenKyPostInbound opens a sealed inbound invitation with the account's inbox key. The object
// came from outside by mail: it is untrusted (EE8), whatever it says.
func OpenKyPostInbound(inbox *KeyPair, in KyPostInbound, sealed []byte) ([]byte, error) {
	if inbox == nil {
		return nil, ErrTrust
	}
	return xwing.Open(inbox.priv, s2b(infoKyPostInbox), in.AAD(), sealed)
}
