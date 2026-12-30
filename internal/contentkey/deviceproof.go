package contentkey

import (
	"crypto/sha256"
	"strconv"
)

// DeviceProofLabel is signed by a verified device, once per request.
const DeviceProofLabel = "kycalendar/e2ee/v2/request"

// DeviceRequest is one request as a verified device signs it under the current session (EE13): all of it
// that decides what is stored.
type DeviceRequest struct {
	Org, Account, Device, Binding string
	Method, Path, Query           string // the decoded path and the raw query
	IfMatch, IfNoneMatch          string
	Body                          [sha256.Size]byte // SHA-256 of the body, an empty one too
	TS                            int64
	Nonce                         string
}

// Message is what the device's key signs under DeviceProofLabel.
func (r DeviceRequest) Message() []byte {
	return bindB([]byte(r.Org), []byte(r.Account), []byte(r.Device), []byte(r.Binding), []byte(r.Method), []byte(r.Path),
		[]byte(r.Query), []byte(r.IfMatch), []byte(r.IfNoneMatch), r.Body[:], []byte(strconv.FormatInt(r.TS, 10)), []byte(r.Nonce))
}
