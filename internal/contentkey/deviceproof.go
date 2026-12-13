package contentkey

import "strconv"

const DeviceProofLabel = "kycalendar/e2ee/v2/dpop"

// DeviceProofMessage binds the device, HTTP operation and current session under EE13.
func DeviceProofMessage(org, account, device, method, path, binding string, ts int64, nonce string) []byte {
	return bindB([]byte(org), []byte(account), []byte(device), []byte(method), []byte(path),
		[]byte(binding), []byte(strconv.FormatInt(ts, 10)), []byte(nonce))
}
