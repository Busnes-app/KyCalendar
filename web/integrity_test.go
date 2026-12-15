package web

import (
	"crypto/sha512"
	"encoding/base64"
	"io/fs"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// Check the actual embedded bytes on both sides of the build tag. This also
// catches a new, unpinned chunk even if the entry HTML never points at it.
func TestEmbeddedAssetIntegrity(t *testing.T) {
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		Handler().ServeHTTP(response, httptest.NewRequest("GET", path, nil))
		return response
	}
	html := get("/").Body.String()
	worker := get("/sw.js")
	assets := func(glob string) []string {
		t.Helper()
		files, err := fs.Glob(distFS, distDir+"/assets/"+glob)
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	wasm := assets("*.wasm")
	for _, path := range []string{"/", "/book/fixture"} {
		h := get(path).Header()
		if (h.Get("Integrity-Policy") == "blocked-destinations=(script)") != hostedAssets ||
			strings.Contains(h.Get("Content-Security-Policy"), "'wasm-unsafe-eval'") != hostedAssets ||
			strings.Contains(h.Get("Content-Security-Policy"), "worker-src 'none'") != hostedAssets {
			t.Fatalf("wrong build policy at %s", path)
		}
	}
	if !hostedAssets {
		if worker.Code != 200 || !strings.Contains(worker.Body.String(), "self.clients.claim()") || len(wasm) != 0 {
			t.Fatal("unexpected public PWA assets")
		}
		return
	}
	if worker.Code != 404 || worker.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("hosted sw.js must return a non-cacheable 404")
	}
	js, css := assets("*.js"), assets("*.css")
	if len(js) != 1 || len(css) == 0 || len(wasm) != 1 {
		t.Fatal("expected one hosted script, its styles and one Wasm module")
	}
	hash := func(name string) string {
		t.Helper()
		b, err := fs.ReadFile(distFS, name)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha512.Sum384(b)
		return "sha384-" + base64.StdEncoding.EncodeToString(sum[:])
	}
	for _, file := range append(js, css...) {
		path := strings.TrimPrefix(file, distDir)
		tag := regexp.MustCompile(`<(?:script|link)\b[^>]*(?:src|href)="` + regexp.QuoteMeta(path) + `"[^>]*>`).FindString(html)
		if !strings.Contains(tag, `integrity="`+hash(file)+`"`) || !strings.Contains(tag, `crossorigin="anonymous"`) {
			t.Fatalf("invalid integrity attributes for %s", path)
		}
	}
	entry := get(strings.TrimPrefix(js[0], distDir)).Body.String()
	if !strings.Contains(entry, hash(wasm[0])) || strings.Contains(entry, `.register("/sw.js")`) {
		t.Fatal("missing Wasm pin or hosted worker registration")
	}
}
