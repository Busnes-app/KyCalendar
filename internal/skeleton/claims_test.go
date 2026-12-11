package skeleton

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The published claims register lists exactly the readable set the server enforces (EE3): a
// property the server accepts that the register omits makes the disclosure claim shorter than
// what is stored, and one the register adds that the server refuses is a false claim.
func TestClaimsRegisterListsTheWholeReadableSet(t *testing.T) {
	doc, err := os.ReadFile("../../docs/CLAIMS-REGISTER.md")
	if err != nil {
		t.Fatal(err)
	}
	s := string(doc)
	i, j := strings.Index(s, "<!-- readable-set:start -->"), strings.Index(s, "<!-- readable-set:end -->")
	if i < 0 || j < i {
		t.Fatal("docs/CLAIMS-REGISTER.md lost its readable-set markers")
	}
	listed := map[string][]string{}
	line := regexp.MustCompile("^- `([A-Z]+)`: (.+)$")
	for _, l := range strings.Split(s[i:j], "\n") {
		m := line.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		for _, p := range regexp.MustCompile("`([A-Z0-9-]+)`").FindAllStringSubmatch(m[2], -1) {
			listed[m[1]] = append(listed[m[1]], p[1])
		}
	}
	want := map[string][]string{}
	for comp, props := range readableV2 {
		for p := range props {
			want[comp] = append(want[comp], p)
		}
	}
	if len(listed) != len(want) {
		t.Fatalf("the register lists components %v, the server accepts %v", keys(listed), keys(want))
	}
	for comp, props := range want {
		slices.Sort(props)
		got := listed[comp]
		slices.Sort(got)
		if !slices.Equal(got, props) {
			t.Errorf("%s: the register lists %v, the server accepts %v", comp, got, props)
		}
	}
}

func keys(m map[string][]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
