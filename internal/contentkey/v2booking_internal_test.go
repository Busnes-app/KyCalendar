package contentkey

import (
	"testing"

	"github.com/Busnes-app/ky-primitives/xwing"
)

// KyPost takes a payload only when the UID inside it is the booking's, not just the AAD's, and
// only with exactly four fields.
func TestBookingMailInnerUID(t *testing.T) {
	kp, err := NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	const org, uid = "org-a", "0123456789abcdef0123456789abcdef"
	pub, _ := parsePublicKey(kp.PublicKey())
	for name, pt := range map[string][]byte{
		"another UID inside": bindB(s2b("ffffffffffffffffffffffffffffffff"), s2b("n"), s2b(""), s2b("l")),
		"an extra field":     bindB(s2b(uid), s2b("n"), s2b(""), s2b("l"), s2b("extra")),
		"a missing field":    bindB(s2b(uid), s2b("n"), s2b("")),
	} {
		ct, err := xwing.Seal(pub, s2b(infoV2BookingMail), BookingMailAAD(org, uid), pt)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := OpenBookingMail(kp, org, uid, ct); err == nil {
			t.Errorf("payload with %s opened", name)
		}
	}
}
