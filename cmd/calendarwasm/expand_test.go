//go:build js && wasm

package main

import (
	"encoding/json"
	"strings"
	"syscall/js"
	"testing"
	"time"
)

func callExpand(t *testing.T, skel string, window string) js.Value {
	t.Helper()
	fn := exports()["expandSkeleton"].(js.Func)
	arg := func(s string) js.Value {
		v := js.Global().Get("Uint8Array").New(len(s))
		js.CopyBytesToJS(v, []byte(s))
		return v
	}
	return fn.Invoke(arg(skel), arg(window))
}

// The web views lay a sealed item out from its skeleton alone: the times come back, the sealed
// title never enters the call.
func TestExpandSkeletonExport(t *testing.T) {
	collection := itemSetup(t)
	item, err := writeItem(t, collection, personalItem{UID: "u1", Component: "VEVENT"},
		itemDraft{Title: "MARKER title", Start: "2026-12-20T10:00:00Z", End: "2026-12-20T10:30:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(item.Skeleton, "MARKER") {
		t.Fatal("title in the skeleton")
	}
	from := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC).UnixMilli()
	window := func(zone string, to int64) string {
		return `{"from_ms":` + itoa(from) + `,"to_ms":` + itoa(to) + `,"zone":"` + zone + `"}`
	}
	check := func(out string) {
		t.Helper()
		var occ []struct {
			UID     string `json:"uid"`
			StartMs int64  `json:"start_ms"`
			EndMs   int64  `json:"end_ms"`
		}
		if err := json.Unmarshal([]byte(out), &occ); err != nil || len(occ) != 1 || occ[0].UID != "u1" ||
			occ[0].StartMs != time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC).UnixMilli() || occ[0].EndMs-occ[0].StartMs != 30*60000 {
			t.Fatalf("occurrences %s %v", out, err)
		}
	}
	// Through the binding the page calls. UTC needs no zone lookup: under Node a named zone
	// inside a JS callback waits on Node's filesystem (a browser uses the embedded tzdata).
	out := callExpand(t, item.Skeleton, window("UTC", from+7*86400000))
	if out.Type() != js.TypeString {
		t.Fatalf("expand failed: %v", js.Global().Get("JSON").Call("stringify", out))
	}
	check(out.String())
	named, err := expandSkeleton([][]byte{[]byte(item.Skeleton), []byte(window("Europe/Berlin", from+7*86400000))})
	if err != nil {
		t.Fatal(err)
	}
	check(named.(string))
	if got := callExpand(t, item.Skeleton, `{`); got.Get("error").IsUndefined() {
		t.Error("bad window expanded")
	}
	for name, w := range map[string]string{
		"unknown zone": window("Mars/Olympus", from+1),
		"reversed":     window("UTC", from-1),
	} {
		if _, err := expandSkeleton([][]byte{[]byte(item.Skeleton), []byte(w)}); err == nil {
			t.Errorf("%s: expanded", name)
		}
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }
