package contentkey

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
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

// kypostPinJSON is the pin file: per cell, the offline release-signing public keys (hybridsig
// encoding, by release key ID) and the encoded kypost-key records they signed.
type kypostPinJSON struct {
	Format string `json:"format"`
	Cells  map[string]struct {
		ReleaseKeys map[string][]byte `json:"release_keys"`
		SendingKeys [][]byte          `json:"sending_keys"`
	} `json:"cells"`
}

// KyPostPins is a release's pinned KyPost material, one entry per cell.
type KyPostPins struct{ cells map[string]kypostPin }

// ErrKyPostPins is a pin file that isn't in KyPostPinFormat.
var ErrKyPostPins = errors.New("contentkey: malformed KyPost pin file")

// ParseKyPostPins reads a release pin file. Only a release's own file is ever parsed: never
// bytes a server returned. Each release key must parse; records are checked when used.
func ParseKyPostPins(file []byte) (*KyPostPins, error) {
	var f kypostPinJSON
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
	Sender, Recipient        string // addr-specs, lower case
	Method, MessageID        string
	KeyVersion               uint64
}

// AAD is bind(cell, org_id, sender account, sender, recipient, method, message ID, key version).
func (m KyPostMail) AAD() []byte {
	return bindB(s2b(m.Cell), s2b(m.Org), s2b(m.SenderAccount), s2b(m.Sender), s2b(m.Recipient), s2b(m.Method),
		s2b(m.MessageID), encInt(m.KeyVersion))
}

// SealKyPostMail seals an iMIP message to a pinned sending key, setting m's key version. The
// caller takes key from KyPostPins.SendingKeys, never from a server.
func SealKyPostMail(m KyPostMail, key KyPostKey, imip []byte) (KyPostMail, []byte, error) {
	if m.Cell == "" || m.Org == "" || m.SenderAccount == "" || m.Sender == "" || m.Recipient == "" ||
		m.Method == "" || m.MessageID == "" || key.Version == 0 {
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
