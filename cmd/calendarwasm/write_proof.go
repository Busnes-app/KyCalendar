//go:build js && wasm

package main

import (
	"encoding/hex"
	"encoding/json"
	"regexp"
)

// writePaths are the hosted writes the page may have signed: a sealed object's PUT or DELETE, the PUT of
// one with guests, and a calendar's sealed name. Path is the decoded request path the server verifies.
var (
	objectPath   = regexp.MustCompile(`^/api/e2ee/v1/calendars/[^/?#]+/objects/[^/?#]+$`)
	guestsPath   = regexp.MustCompile(`^/api/e2ee/v1/calendars/[^/?#]+/objects/[^/?#]+/guests$`)
	metadataPath = regexp.MustCompile(`^/api/e2ee/v1/calendars/[^/?#]+/metadata$`)
)

// writeProof signs the method and path of one sealed object or metadata write for the session
// binding. The request body is not signed.
func writeProof(in [][]byte) (any, error) {
	a := &activeAccount
	var req struct{ Method, Path, Binding string }
	if a.Account == "" || json.Unmarshal(in[0], &req) != nil {
		return nil, errInput
	}
	if b, err := hex.DecodeString(req.Binding); err != nil || len(b) != 32 {
		return nil, errInput
	}
	switch {
	case (req.Method == "PUT" || req.Method == "DELETE") && objectPath.MatchString(req.Path):
	case req.Method == "PUT" && (metadataPath.MatchString(req.Path) || guestsPath.MatchString(req.Path)):
	default:
		return nil, errInput
	}
	dev, err := a.device()
	if err != nil {
		return nil, err
	}
	return a.signRequest(dev, req.Method, req.Path, req.Binding)
}
