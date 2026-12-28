//go:build js && wasm

package main

import (
	"encoding/json"
	"time"
	// The browser has no zoneinfo files: the calendar views and booking pages read named zones
	// from this embedded copy (TestWasmEmbedsTimeZoneData, and a Chromium test in Adelaide).
	_ "time/tzdata"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
)

// expandSkeleton lays out a readable skeleton's occurrences for the web views (clientcore.ExpandSkeleton).
// It reads no key and no content: in[0] is the skeleton, in[1] the window and the viewer's zone.
func expandSkeleton(in [][]byte) (any, error) {
	var w struct {
		From int64  `json:"from_ms"`
		To   int64  `json:"to_ms"`
		Zone string `json:"zone"`
	}
	if json.Unmarshal(in[1], &w) != nil {
		return nil, errInput
	}
	out, err := clientcore.ExpandSkeleton(in[0], time.UnixMilli(w.From), time.UnixMilli(w.To), w.Zone, "")
	if err != nil {
		return nil, err
	}
	return string(out), nil
}
