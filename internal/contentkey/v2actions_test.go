package contentkey

import (
	"slices"
	"testing"
)

// filler is a valid non-empty value of fd's kind.
func filler(t *testing.T, fd field) []byte {
	switch fd.kind {
	case kID, kOptID:
		return s("x")
	case kInt, kOptInt:
		return u(1)
	case kHash, kOptHash:
		return hb(hashOf("z"))
	case kFlag:
		return s("yes")
	case kEnum:
		return s(fd.enum[0])
	case kSignKey:
		return devKey(t, "d1").Public().Bytes()
	case kKEMKey:
		return kemPub(t, 9)
	case kCutoffs:
		return cutoffs(Cutoff{ChainID("bundle", tAccount), hashOf("b"), true})
	case kStrings:
		return mustList(s("example.com"))
	case kHashes:
		return prev(hashOf("p"))
	case kList:
		el := make([][]byte, len(fd.tuple))
		for i, tf := range fd.tuple {
			el[i] = filler(t, tf)
		}
		return mustList(bindB(el...))
	}
	t.Fatalf("no filler for %v", fd)
	return nil
}

func emptyOf(fd field) []byte {
	if isEmpty(fd, emptyList) && (fd.kind == kHashes || fd.kind == kCutoffs || fd.kind == kList || fd.kind == kStrings) {
		return emptyList
	}
	return nil
}

// canonical builds the canonical record for one action-table row: base fields filled, the
// row's required fields filled, everything else empty.
func canonical(t *testing.T, typ, action string) [][]byte {
	rule := recordRules[typ]
	row := rule.actions[action]
	merge := action == "re-anchor"
	out := make([][]byte, len(rule.fields))
	for i, fd := range rule.fields {
		switch {
		case fd.name == actionField(typ):
			out[i] = s(action)
		case fd.name == sequenceField[typ]:
			out[i] = u(1)
			if merge {
				out[i] = u(3)
			}
		case fd.kind == kHashes:
			out[i] = emptyList
			if merge {
				out[i] = prev(hashOf("p"), hashOf("q"))
			}
		case fd.kind == kID || fd.kind == kInt:
			out[i] = filler(t, fd)
		case slices.Contains(row.req, fd.name):
			out[i] = filler(t, fd)
		default:
			out[i] = emptyOf(fd)
		}
	}
	return out
}

// Action fields: a canonical vector for every row of Signed records' action-field table, and
// a record that fills a field its row leaves empty, or empties one it fills, is refused (P1).
func TestV2ActionFieldTable(t *testing.T) {
	rows := 0
	for _, typ := range slices.Sorted(func(yield func(string) bool) {
		for k := range recordRules {
			if !yield(k) {
				return
			}
		}
	}) {
		rule := recordRules[typ]
		for action, row := range rule.actions {
			rows++
			base := canonical(t, typ, action)
			if typ == TypeGrant && action == "grant" {
				base[slices.IndexFunc(rule.fields, func(fd field) bool { return fd.name == "target kind" })] = s("group")
				base[slices.IndexFunc(rule.fields, func(fd field) bool { return fd.name == "group roster head hash" })] = hb(hashOf("r"))
			}
			if _, err := NewRecord(typ, tOrg, base...); err != nil {
				t.Errorf("%s %s: canonical record refused: %v", typ, action, err)
				continue
			}
			for i, fd := range rule.fields {
				if fd.kind == kID || fd.kind == kInt || fd.kind == kHashes || fd.name == actionField(typ) || slices.Contains(row.opt, fd.name) {
					continue
				}
				m := slices.Clone(base)
				if slices.Contains(row.req, fd.name) {
					m[i] = emptyOf(fd)
				} else if isEmpty(fd, m[i]) {
					m[i] = filler(t, fd)
				} else {
					continue // filled by a type rule (a group grant's roster head)
				}
				if _, err := NewRecord(typ, tOrg, m...); err == nil {
					t.Errorf("%s %s: changing %s is still valid", typ, action, fd.name)
				}
			}
		}
	}
	if rows != 3+3+7+3+3 {
		t.Fatalf("checked %d action rows", rows)
	}
	// Every chain reason has a canonical record; a resolve alone has several parents.
	for _, reason := range enumReason {
		parents := emptyList
		seq := u(1)
		if reason == "resolve" {
			parents, seq = prev(hashOf("p"), hashOf("q")), u(3)
		}
		_, err := NewRecord(TypeChain, tOrg, s("group"), s("grp_1"), seq, u(1), parents, s(reason), kemPub(t, 2),
			mustList(tuple(s("account"), s(tAccount), hb(hashOf("B")), s("no"))), emptyList, nil, hb(hashOf("r")))
		if err != nil {
			t.Errorf("chain %s: %v", reason, err)
		}
	}
	if _, err := NewRecord(TypeChain, tOrg, s("group"), s("grp_1"), u(1), u(1), emptyList, s("create"), kemPub(t, 2),
		mustList(tuple(s("account"), s(tAccount), hb(hashOf("B")), s("no"))), emptyList, hb(hashOf("g")), nil); err == nil {
		t.Error("a group chain record naming a grant head is valid")
	}
}
