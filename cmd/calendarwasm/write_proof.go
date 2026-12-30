//go:build js && wasm

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

// writePaths are the hosted writes the page may have signed: a sealed object's PUT or DELETE, the PUT of
// one with guests, a calendar's sealed name, the DELETE of a message in the inbox, the account's keyring copy, and what is done with an
// outside calendar: subscribe, change its link, refresh and unsubscribe. Path is the decoded request path the server verifies.
var (
	objectPath       = regexp.MustCompile(`^/api/e2ee/v1/calendars/[^/?#]+/objects/[^/?#]+$`)
	guestsPath       = regexp.MustCompile(`^/api/e2ee/v1/calendars/[^/?#]+/objects/[^/?#]+/guests$`)
	inboxPath        = regexp.MustCompile(`^/api/e2ee/v1/accounts/me/inbox/[^/?#]+$`)
	metadataPath     = regexp.MustCompile(`^/api/e2ee/v1/calendars/[^/?#]+/metadata$`)
	subscriptionPath = regexp.MustCompile(`^/api/subscriptions/[^/?#]+$`)
	refreshPath      = regexp.MustCompile(`^/api/calendars/[^/?#]+/refresh$`)
	// deleteQuery is the one query such a write has: an object's DELETE names the parts version there.
	deleteQuery = regexp.MustCompile(`^expect_parts_version=[0-9]+$`)
)

// writeProof signs one whole write of writePaths for the session binding: its method, path,
// query and preconditions, and as the second argument its body.
func writeProof(in [][]byte) (any, error) {
	a := &activeAccount
	var req struct{ Method, Path, Query, IfMatch, IfNoneMatch, Binding string }
	if a.Account == "" || json.Unmarshal(in[0], &req) != nil {
		return nil, errInput
	}
	if b, err := hex.DecodeString(req.Binding); err != nil || len(b) != 32 {
		return nil, errInput
	}
	if req.Query != "" && (req.Method != "DELETE" || !objectPath.MatchString(req.Path) || !deleteQuery.MatchString(req.Query)) {
		return nil, errInput
	}
	switch {
	case (req.Method == "PUT" || req.Method == "DELETE") && objectPath.MatchString(req.Path):
	case req.Method == "PUT" && (metadataPath.MatchString(req.Path) || guestsPath.MatchString(req.Path)):
	case req.Method == "DELETE" && inboxPath.MatchString(req.Path):
	case req.Method == "PUT" && req.Path == "/api/e2ee/v1/accounts/me/keyring":
	case req.Method == "POST" && (req.Path == "/api/subscriptions" || refreshPath.MatchString(req.Path)):
	case (req.Method == "PATCH" || req.Method == "DELETE") && subscriptionPath.MatchString(req.Path):
	default:
		return nil, errInput
	}
	dev, err := a.device()
	if err != nil {
		return nil, err
	}
	return a.signRequest(dev, contentkey.DeviceRequest{Method: req.Method, Path: req.Path, Query: req.Query,
		IfMatch: req.IfMatch, IfNoneMatch: req.IfNoneMatch, Binding: req.Binding, Body: sha256.Sum256(in[1])})
}
