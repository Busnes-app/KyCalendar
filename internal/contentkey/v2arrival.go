package contentkey

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// KyPost's receiving process signs each calendar part it seals (its docs/calendar-sealed-send-v2.md,
// section 4), with a key that a release pins and that does nothing else. A part's proof counts only
// under that signature.

const (
	labelKyPostArrival = "kycalendar/e2ee/v3/kypost-arrival"
	kypostArrival      = "1" // the signed message's own version
)

// KyPostArrivalGrace is how long after a key's end a signature it made still counts: a part waits up to
// 30 days in KyPost and 90 in the inbox. A pin file keeps the key's record until then.
const KyPostArrivalGrace = 120 * 24 * time.Hour

// KyPostArrivalKey is a pinned key that KyPost signs arriving parts with. Times are Unix seconds.
type KyPostArrivalKey struct {
	Version             uint64
	PublicKey           []byte
	NotBefore, NotAfter uint64
}

// KyPostArrival is what KyPost signs once, right after it sealed a part.
type KyPostArrival struct {
	KyPostInbound
	KeyVersion uint64
	Mailbox    string // the main address, small letters, of the mailbox the copy is for
	ArrivedAt  uint64 // Unix seconds
}

// Message is bind("1", signing key version, cell, org_id, account, mailbox, from, method, event ID,
// proof, arrived at, inbox key version, inbox key hash, SHA-256 of the sealed bytes in hex).
func (a KyPostArrival) Message(sealed []byte) []byte {
	h := sha256.Sum256(sealed)
	return bindB(s2b(kypostArrival), encInt(a.KeyVersion), s2b(a.Cell), s2b(a.Org), s2b(a.Account), s2b(a.Mailbox), s2b(a.From),
		s2b(a.Method), s2b(a.EventID), s2b(a.Proof), encInt(a.ArrivedAt), encInt(a.InboxKeyVersion), s2b(a.InboxKeyHash),
		s2b(hex.EncodeToString(h[:])))
}

// SignKyPostArrival is KyPost's side, here for tests and the shared examples.
func SignKyPostArrival(key *hybridsig.PrivateKey, a KyPostArrival, sealed []byte) ([]byte, error) {
	return key.Sign(labelKyPostArrival, a.Message(sealed))
}

// ArrivalKeys returns every arrival key of cell that one of its release keys signed, oldest first,
// whatever its times. Two records for one version are both dropped.
func (p *KyPostPins) ArrivalKeys(cell string) []KyPostArrivalKey {
	if p == nil {
		return nil
	}
	c := p.cells[cell]
	var out []KyPostArrivalKey
	seen := map[uint64]int{}
	for _, b := range c.arrivals {
		r, err := releasedRecord(TypeKyPostArrivalKey, cell, c.release, b)
		if err != nil {
			continue
		}
		k := KyPostArrivalKey{r.FieldInt("key version"), r.Field("public key"), r.FieldInt("not-before"), r.FieldInt("not-after")}
		seen[k.Version]++
		out = append(out, k)
	}
	out = slices.DeleteFunc(out, func(k KyPostArrivalKey) bool { return seen[k.Version] > 1 })
	slices.SortFunc(out, func(a, b KyPostArrivalKey) int { return cmp.Compare(a.Version, b.Version) })
	return out
}

// VerifyArrival reports whether KyPost signed this arrival of sealed: with a key pinned for the cell
// that was valid when it arrived and ended less than KyPostArrivalGrace ago. The caller sets Mailbox to
// the account's own address, so a part for another mailbox fails too. There is one answer for every
// failure: a server that wanted to hide one would leave the signature out.
func (p *KyPostPins) VerifyArrival(a KyPostArrival, sealed, signature []byte, now time.Time) bool {
	for _, k := range p.ArrivalKeys(a.Cell) {
		if k.Version != a.KeyVersion {
			continue
		}
		pub, err := hybridsig.ParsePublicKey(k.PublicKey)
		return err == nil && k.NotBefore <= a.ArrivedAt && a.ArrivedAt < k.NotAfter && !k.Expired(now) &&
			pub.Verify(labelKyPostArrival, a.Message(sealed), signature) == nil
	}
	return false
}

// Expired reports whether nothing the key signed counts any more, so its record can go.
func (k KyPostArrivalKey) Expired(now time.Time) bool {
	return now.Unix() < 0 || uint64(now.Unix()) >= k.NotAfter+uint64(KyPostArrivalGrace/time.Second)
}

// Matches reports whether priv is the key's secret half.
func (k KyPostArrivalKey) Matches(priv *hybridsig.PrivateKey) bool {
	return bytes.Equal(priv.Public().Bytes(), k.PublicKey)
}
