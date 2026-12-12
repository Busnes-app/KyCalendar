//go:build js && wasm

package main

import (
	"encoding/json"

	"github.com/Busnes-app/kycalendar/internal/contentkey"
)

type objectScope struct {
	Org, Calendar, UID string
	Version            uint32
	Sequence           uint64 `json:"sequence,string"`
}

func scopedKey(seed, scope []byte) (*contentkey.CalendarKey, objectScope, error) {
	var s objectScope
	if err := json.Unmarshal(scope, &s); err != nil || s.Org == "" || s.Calendar == "" || s.UID == "" || s.Version == 0 {
		return nil, s, errInput
	}
	key, err := contentkey.CalendarKeyFromSeed(s.Calendar, s.Version, seed)
	return key, s, err
}

// The base comes from splitObject. These operations cover a holder's own base.
// Shared objects, workers and signed inbox parts require their own verification.
func sealBase(in [][]byte) (any, error) {
	key, scope, err := scopedKey(in[0], in[1])
	if err != nil {
		return nil, err
	}
	part, err := key.SealV2(scope.Org, contentkey.PartV2{Kind: contentkey.PartBase, Seq: scope.Sequence, Provenance: "client"}, scope.UID, in[2])
	if err != nil {
		return nil, err
	}
	encoded, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	if err != nil {
		return nil, err
	}
	return copyOut(encoded), nil
}

func openBase(in [][]byte) (any, error) {
	key, scope, err := scopedKey(in[0], in[1])
	if err != nil {
		return nil, err
	}
	parts, err := contentkey.DecodePartsV2(in[2])
	if err != nil || len(parts) != 1 {
		return nil, errInput
	}
	p := parts[0]
	if p.Kind != contentkey.PartBase || p.Ref != contentkey.RefCalendar || p.Seq != scope.Sequence || p.Provenance != "client" {
		return nil, errInput
	}
	plain, err := key.OpenV2(scope.Org, p, scope.UID, nil)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	return copyOut(plain), nil
}
