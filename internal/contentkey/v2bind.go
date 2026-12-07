package contentkey

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"strconv"
)

// Format v2's encoding (E2EE spec EE20): v1's bind over byte fields, plus decimal integers,
// yes/no flags and sorted lists. Every decoder is strict: one encoding per value, no trailing
// bytes, so a record's hash and signature cover exactly one meaning.

// ErrEncoding is every malformed v2 encoding: wrong arity, a bad integer, an unsorted or
// duplicated list, a field over its limit or trailing bytes.
var ErrEncoding = errors.New("contentkey: malformed v2 encoding")

// maxRecordBytes caps one encoded record before anything is allocated or verified. It is the
// spec's transport chunk cap (Signed records: "every transport chunk at 1 MiB").
const maxRecordBytes = 1 << 20

func bindB(fields ...[]byte) []byte {
	n := 0
	for _, f := range fields {
		n += 4 + len(f)
	}
	b := make([]byte, 0, n)
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

// unbind splits b into its fields. n < 0 accepts any count; otherwise exactly n.
func unbind(b []byte, n int) ([][]byte, error) {
	var out [][]byte
	for len(b) > 0 {
		if len(b) < 4 {
			return nil, ErrEncoding
		}
		l := binary.BigEndian.Uint32(b)
		if uint64(l) > uint64(len(b)-4) {
			return nil, ErrEncoding
		}
		out = append(out, b[4:4+l:4+l])
		b = b[4+l:]
		if n >= 0 && len(out) > n {
			return nil, ErrEncoding
		}
	}
	if n >= 0 && len(out) != n {
		return nil, ErrEncoding
	}
	return out, nil
}

func encInt(n uint64) []byte { return strconv.AppendUint(nil, n, 10) }

// decInt reads a decimal integer with no sign and no leading zeros, as v1 writes versions.
func decInt(b []byte) (uint64, error) {
	if len(b) == 0 || len(b) > 20 || (b[0] == '0' && len(b) > 1) {
		return 0, ErrEncoding
	}
	n, err := strconv.ParseUint(string(b), 10, 64)
	if err != nil {
		return 0, ErrEncoding
	}
	return n, nil
}

func encFlag(v bool) []byte {
	if v {
		return []byte("yes")
	}
	return []byte("no")
}

// encList is bind(count, each element), elements sorted bytewise; an empty list is bind("0").
// It refuses duplicates, which no decoder would accept back.
func encList(elems [][]byte) ([]byte, error) {
	s := slices.Clone(elems)
	slices.SortFunc(s, bytes.Compare)
	for i := 1; i < len(s); i++ {
		if bytes.Equal(s[i-1], s[i]) {
			return nil, ErrEncoding
		}
	}
	return bindB(append([][]byte{encInt(uint64(len(s)))}, s...)...), nil
}

// mustList is encList for lists the caller built from distinct elements.
func mustList(elems ...[]byte) []byte {
	b, err := encList(elems)
	if err != nil {
		panic(err)
	}
	return b
}

// decList reads a list whose elements are strictly increasing (sorted, no duplicates).
func decList(b []byte) ([][]byte, error) {
	f, err := unbind(b, -1)
	if err != nil || len(f) == 0 {
		return nil, ErrEncoding
	}
	n, err := decInt(f[0])
	if err != nil || n != uint64(len(f)-1) {
		return nil, ErrEncoding
	}
	el := f[1:]
	for i := 1; i < len(el); i++ {
		if bytes.Compare(el[i-1], el[i]) >= 0 {
			return nil, ErrEncoding
		}
	}
	return el, nil
}

// emptyList is bind("0"), every empty list field (Chain core item 1).
var emptyList = bindB([]byte("0"))

// ChainID names a chain: bind(kind, scope ID) (Chain core item 1).
func ChainID(kind, scopeID string) []byte { return bindB([]byte(kind), []byte(scopeID)) }

// DecodeChainID unpacks a ChainID encoded by ChainID, refusing unknown kinds or empty scopes.
func DecodeChainID(b []byte) (kind, scopeID string, err error) {
	f, err := unbind(b, 2)
	if err != nil || !slices.Contains(chainKinds, string(f[0])) || len(f[1]) == 0 {
		return "", "", ErrEncoding
	}
	return string(f[0]), string(f[1]), nil
}

var chainKinds = []string{"calendar", "group", "grant", "roster", "org-root", "bundle", "device", "slot", "pins"}

func validChainID(b []byte) bool {
	_, _, err := DecodeChainID(b)
	return err == nil
}

// Cutoff is one entry of an authority ending's cutoff list (Chain core item 4).
type Cutoff struct {
	ChainID []byte
	Head    [32]byte
	Current bool
}

func (c Cutoff) encode() []byte { return bindB(c.ChainID, c.Head[:], encFlag(c.Current)) }

// EncodeCutoffs is the sorted cutoff list field.
func EncodeCutoffs(cs ...Cutoff) ([]byte, error) {
	el := make([][]byte, len(cs))
	for i, c := range cs {
		el[i] = c.encode()
	}
	return encList(el)
}

// DecodeCutoffs reads a cutoff list field.
func DecodeCutoffs(b []byte) ([]Cutoff, error) {
	el, err := decList(b)
	if err != nil {
		return nil, err
	}
	out := make([]Cutoff, len(el))
	for i, e := range el {
		f, err := unbind(e, 3)
		if err != nil || !validChainID(f[0]) || len(f[1]) != 32 || !isFlag(f[2]) {
			return nil, ErrEncoding
		}
		out[i] = Cutoff{ChainID: f[0], Current: string(f[2]) == "yes"}
		copy(out[i].Head[:], f[1])
	}
	return out, nil
}

func isFlag(b []byte) bool { return string(b) == "yes" || string(b) == "no" }

// EncodeHashes is a sorted list of raw 32-byte hashes (previous hashes, evidence references).
func EncodeHashes(hs ...[32]byte) ([]byte, error) {
	el := make([][]byte, len(hs))
	for i := range hs {
		el[i] = hs[i][:]
	}
	return encList(el)
}

// DecodeHashes reads a sorted list of raw 32-byte hashes.
func DecodeHashes(b []byte) ([][32]byte, error) {
	el, err := decList(b)
	if err != nil {
		return nil, err
	}
	out := make([][32]byte, len(el))
	for i, e := range el {
		if len(e) != 32 {
			return nil, ErrEncoding
		}
		copy(out[i][:], e)
	}
	return out, nil
}
