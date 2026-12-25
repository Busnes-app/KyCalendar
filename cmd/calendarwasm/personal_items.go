//go:build js && wasm

package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/clientcore"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/skeleton"
	"github.com/emersion/go-ical"
)

type itemDraft struct {
	Title, Notes, Start, End string
}

// escapedLen is a text value's size as an edit patch carries it: iCalendar-escaped, where
// comma, semicolon, backslash and newline each take two bytes.
func escapedLen(text string) int {
	p := ical.NewProp(ical.PropDescription)
	p.SetText(text)
	return len(p.Value)
}

func personalInputs(in [][]byte) (*clientcore.Collection, personalItem, error) {
	return activeAccount.ItemInputs(in[0], in[1])
}

func readPersonalItem(in [][]byte) (any, error) {
	view, err := activeAccount.ReadPersonalItem(in[0], in[1])
	if err != nil {
		return nil, err
	}
	return view, nil
}

// lateParts is clientcore.LateParts for the page.
func lateParts(in [][]byte) (any, error) {
	late, err := clientcore.LateParts(in[0])
	if err != nil {
		return nil, err
	}
	out := make([]any, len(late))
	for i, place := range late {
		out[i] = place
	}
	return out, nil
}

func newPersonalItem(item personalItem, draft itemDraft) (string, []byte, error) {
	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropVersion, "2.0")
	cal.Props.SetText(ical.PropProductID, "-//KyCalendar//Calendar//EN")
	c := ical.NewComponent(item.Component)
	c.Props.SetText(ical.PropUID, item.UID)
	c.Props.SetDateTime(ical.PropDateTimeStamp, time.Now().UTC())
	c.Props.SetText(ical.PropSummary, draft.Title)
	c.Props.SetText(ical.PropDescription, draft.Notes)
	if item.Component == ical.CompEvent {
		start, err := time.Parse(time.RFC3339, draft.Start)
		end, endErr := time.Parse(time.RFC3339, draft.End)
		if err != nil || endErr != nil || !end.After(start) {
			return "", nil, errInput
		}
		c.Props.SetDateTime(ical.PropDateTimeStart, start.UTC())
		c.Props.SetDateTime(ical.PropDateTimeEnd, end.UTC())
	} else if draft.Start != "" {
		due, err := time.Parse(time.DateOnly, draft.Start)
		if err != nil {
			return "", nil, err
		}
		c.Props.SetDate(ical.PropDue, due)
	}
	cal.Children = append(cal.Children, c)
	var b bytes.Buffer
	if err := ical.NewEncoder(&b).Encode(cal); err != nil {
		return "", nil, err
	}
	sk, base, err := skeleton.SplitV2(b.Bytes(), skeleton.Holder)
	if err != nil {
		return "", nil, err
	}
	plain, err := skeleton.EncodeBase(base, 0)
	return string(sk), plain, err
}

func writePersonalItem(in [][]byte) (any, error) {
	collection, item, err := personalInputs(in)
	if err != nil {
		return nil, err
	}
	var draft itemDraft
	if !collection.Writable() {
		return nil, errInput
	}
	if json.Unmarshal(in[2], &draft) != nil || strings.TrimSpace(draft.Title) == "" || strings.ContainsAny(draft.Title+draft.Notes, "\r\x00") ||
		// An edit travels as a patch, whose values are bounded; refuse at create too so every item stays editable.
		escapedLen(draft.Title) > skeleton.MaxPatchValue || escapedLen(draft.Notes) > skeleton.MaxPatchValue {
		return nil, errInput
	}
	var plain []byte
	part := contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Provenance: "client"}
	if len(item.Sealed) == 0 && item.Skeleton == "" {
		item.Skeleton, plain, err = newPersonalItem(item, draft)
	} else {
		opened, err := collection.OpenItem(item)
		if err != nil {
			return nil, err
		}
		defer opened.Clear()
		if !opened.HolderOnly() {
			return nil, errInput
		}
		var ops []skeleton.Op
		for _, v := range []struct{ name, text string }{{ical.PropSummary, draft.Title}, {ical.PropDescription, draft.Notes}} {
			prop := ical.NewProp(v.name)
			prop.SetText(v.text)
			ops = append(ops, skeleton.Op{Op: "set", Component: item.Component, Property: v.name, Values: []skeleton.PropValue{{Value: prop.Value}}})
		}
		part.Seq = opened.LastSeq + 1
		if part.Seq == 0 {
			return nil, errInput
		}
		patch, err := skeleton.EncodePatchV2(ops)
		if err != nil {
			return nil, err
		}
		defer clear(patch)
		layers := append(opened.Layers, skeleton.LayerV2{Layer: skeleton.Layer{Seq: part.Seq, Plaintext: patch}, Source: skeleton.Holder})
		sk, folded, merged, err := skeleton.FoldV2([]byte(item.Skeleton), layers, nil, 0)
		if err != nil || len(merged.Flags) != 0 {
			return nil, errInput
		}
		clear(merged.ICal)
		item.Skeleton, plain = string(sk), folded
	}
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	part, err = collection.Key.SealV2(collection.Org, part, item.UID, plain)
	if err != nil {
		return nil, err
	}
	wire, err := contentkey.EncodePartsV2([]contentkey.PartV2{part})
	if err != nil {
		return nil, err
	}
	return map[string]any{"skeleton": item.Skeleton, "sealed": copyOut(wire)}, nil
}
