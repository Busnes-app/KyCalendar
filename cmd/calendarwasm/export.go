//go:build js && wasm

package main

import (
	"bytes"
	"errors"

	"github.com/Busnes-app/kycalendar/internal/calexport"
)

// exporting is the calendar file being written: one at a time, from exportBegin to exportEnd. It
// holds time zone definitions, never an item. The page serialises its exports. A failure of the file
// itself drops it; an item that doesn't open is the page's to list, and the file goes on.
var exporting *calexport.Merger

func exportBegin([][]byte) (any, error) {
	exporting = calexport.NewMerger(calexport.DefaultMaxTimezones)
	return true, nil
}

// exportItem opens one item (snapshot, item) and returns its bytes of the calendar file. An item
// the file can't take comes back whole with merged false, to be saved as a file of its own.
func exportItem(in [][]byte) (any, error) {
	if exporting == nil {
		return nil, errInput
	}
	collection, item, err := activeAccount.ItemInputs(in[0], in[1])
	if err != nil {
		return nil, err
	}
	plain, err := collection.ExportItem(item)
	if err != nil {
		return nil, err
	}
	if plain == nil { // a mark: no event
		return map[string]any{"ics": copyOut(nil), "merged": true}, nil
	}
	defer clear(plain)
	var b bytes.Buffer
	defer func() { clear(b.Bytes()) }()
	if err := exporting.Add(plain, &b); errors.Is(err, calexport.ErrWrite) {
		exporting = nil
		return nil, err
	} else if err != nil {
		alone := calexport.Alone(plain)
		defer clear(alone)
		return map[string]any{"ics": copyOut(alone), "merged": false}, nil
	}
	return map[string]any{"ics": copyOut(b.Bytes()), "merged": true}, nil
}

func exportEnd([][]byte) (any, error) {
	if exporting == nil {
		return nil, errInput
	}
	var b bytes.Buffer
	err := exporting.Close(&b)
	exporting = nil
	return copyOut(b.Bytes()), err
}
