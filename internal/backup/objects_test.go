package backup_test

import (
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/backup"
	"github.com/Busnes-app/kycalendar/internal/config"
)

// fakeS3 is a versioned bucket behind TLS: PUT, ListObjectsV2 and plain DELETE. failPut makes every PUT
// answer 500, refuse every request of a method with a status, and junk is a listing's body.
type fakeS3 struct {
	mu       sync.Mutex
	versions map[string][]fakeVersion // oldest first
	next     int
	failPut  bool
	refuse   map[string]int
	junk     string
}

type fakeVersion struct {
	id   string
	data []byte
}

func newFakeS3(t *testing.T) (*fakeS3, config.ObjectStorageConfig) {
	t.Helper()
	f := &fakeS3{versions: map[string][]fakeVersion{}}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	t.Cleanup(backup.SetObjectHTTPForTest(srv.Client()))
	return f, config.ObjectStorageConfig{Endpoint: srv.URL, Bucket: "cal", AccessKey: "ak", SecretKey: "sk", Prefix: "kycalendar"}
}

func etag(b []byte) string { return fmt.Sprintf("%q", fmt.Sprintf("%x", sha256.Sum256(b))) }

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/cal/")
	q := r.URL.Query()
	switch {
	case f.refuse[r.Method] != 0:
		w.WriteHeader(f.refuse[r.Method])
	case r.Method == http.MethodGet && f.junk != "":
		_, _ = io.WriteString(w, f.junk)
	case r.Method == http.MethodPut:
		if f.failPut {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.next++
		v := fakeVersion{id: strconv.Itoa(f.next), data: b}
		f.versions[key] = append(f.versions[key], v)
		w.Header().Set("ETag", etag(b))
		w.Header().Set("X-Amz-Version-Id", v.id)
	case r.Method == http.MethodDelete:
		// ponytail: a delete marker, kept as a missing key, as the restore marks need no more.
		delete(f.versions, key)
		w.WriteHeader(http.StatusNoContent)
	case q.Get("list-type") == "2":
		type object struct {
			Key  string
			Size int
			ETag string
		}
		var out struct {
			XMLName     xml.Name `xml:"ListBucketResult"`
			IsTruncated bool
			Contents    []object
		}
		for _, k := range f.keys(q.Get("prefix")) {
			v := f.versions[k][len(f.versions[k])-1]
			out.Contents = append(out.Contents, object{Key: k, Size: len(v.data), ETag: etag(v.data)})
		}
		_ = xml.NewEncoder(w).Encode(out)
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func (f *fakeS3) keys(prefix string) []string {
	var out []string
	for k := range f.versions {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// copies lists the latest bytes of every key under prefix, and how many versions each holds.
func (f *fakeS3) copies(prefix string) (map[string][]byte, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out, n := map[string][]byte{}, 0
	for _, k := range f.keys(prefix) {
		out[k] = f.versions[k][len(f.versions[k])-1].data
		n += len(f.versions[k])
	}
	return out, n
}
