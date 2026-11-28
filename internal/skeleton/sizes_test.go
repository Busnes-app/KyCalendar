package skeleton

import "testing"

// Derive gives every corpus object's merged size: exactly with records, through the fast path
// and the slow one (two bases, alarms from the older), and never less without them.
func TestDeriveIsTheMergedSize(t *testing.T) {
	for name, raw := range corpus(t) {
		skel, err := Split(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		shape, err := Measure(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		rec := &Record{Base: shape}
		cases := []struct {
			layers []Layer
			parts  []Part
		}{
			{[]Layer{{Base: true, Seq: 1, Plaintext: raw}}, []Part{{Base: true, Seq: 1, Record: rec}}},
			{[]Layer{{Base: true, Seq: 1, Plaintext: raw}, {Base: true, KeepAlarms: true, Seq: 2, Plaintext: raw}},
				[]Part{{Base: true, Seq: 1, Record: rec}, {Base: true, KeepAlarms: true, Seq: 2, Record: rec}}},
		}
		for i, c := range cases {
			merged, err := Merge(skel, c.layers)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got, err := Derive(skel, c.parts)
			if err != nil || !got.Exact || got.Plain != int64(len(merged)) {
				t.Fatalf("%s case %d: derived %+v (%v), merged %d bytes", name, i, got, err, len(merged))
			}
			for j := range c.parts {
				c.parts[j].Record, c.parts[j].Sealed = nil, int64(len(raw))
			}
			if got, err := Derive(skel, c.parts); err != nil || got.Exact || got.Plain < int64(len(merged)) {
				t.Fatalf("%s case %d unrecorded: derived %+v (%v), merged %d bytes", name, i, got, err, len(merged))
			}
		}
	}
}
