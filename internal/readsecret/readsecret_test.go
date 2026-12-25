package readsecret

import (
	"io"
	"strings"
	"testing"
)

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// A piped recovery-code line longer than the limit is refused rather than buffered whole.
func TestReadLineRefusesOverlongInput(t *testing.T) {
	in := &countingReader{r: strings.NewReader(strings.Repeat("A", 1<<20) + "\n")}
	if _, err := readLine(in, "Recovery code"); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("readLine(1 MiB line) = %v, want a size error", err)
	}
	if in.n > 4096 {
		t.Fatalf("readLine read %d bytes of an overlong line before refusing it", in.n)
	}
	const code = "ABCDE-FGHIJ-KLMNO-PQRST-UVWXY-Z\n"
	if got, err := readLine(strings.NewReader(code + "trailing"), "Recovery code"); err != nil || got != code {
		t.Fatalf("readLine(code) = %q, %v", got, err)
	}
}
