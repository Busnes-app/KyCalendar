package web

import (
	"io/fs"
	"net/http/httptest"
	"strings"
	"testing"
)

// The entry document names the current hashed bundles, so browsers must revalidate it: a tab
// opened after an upgrade then loads the new build. Hashed assets keep their caching, and a
// stricter header set before this handler stays.
func TestEntryDocumentRevalidatesAndAssetsKeepCaching(t *testing.T) {
	asset := ""
	_ = fs.WalkDir(distFS, distDir+"/assets", func(path string, d fs.DirEntry, err error) error {
		if err == nil && asset == "" && strings.HasSuffix(path, ".js") {
			asset = strings.TrimPrefix(path, distDir)
		}
		return nil
	})
	if asset == "" {
		t.Skip("web/dist is not built")
	}
	get := func(path, preset string) string {
		rec := httptest.NewRecorder()
		if preset != "" {
			rec.Header().Set("Cache-Control", preset)
		}
		Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: status %d", path, rec.Code)
		}
		return rec.Header().Get("Cache-Control")
	}
	paths := []string{"/", "/settings/appearance"}
	pages, _ := fs.Glob(distFS, distDir+"/*.html")
	for _, page := range pages {
		if page != distDir+"/index.html" { // index.html redirects to "/"
			paths = append(paths, strings.TrimPrefix(page, distDir))
		}
	}
	for _, path := range paths {
		if got := get(path, ""); got != "no-cache" {
			t.Errorf("%s: Cache-Control %q, want no-cache", path, got)
		}
	}
	if got := get(asset, ""); got != "" {
		t.Errorf("%s: Cache-Control %q, want none (unchanged)", asset, got)
	}
	if got := get("/g/shared-link", "no-store"); got != "no-store" {
		t.Errorf("a stricter Cache-Control was replaced: %q", got)
	}
}

// servedBrand checks that the served page title and install name are the build's brand and
// never the other one (embed_public.go: Ky; embed_hosted.go: Krotri).
func servedBrand(t *testing.T, want, foreign string) {
	t.Helper()
	for path, mark := range map[string]string{"/": "<title>" + want + "</title>", "/manifest.json": `"name": "` + want + `"`} {
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		body := rec.Body.String()
		if !strings.Contains(body, mark) || strings.Contains(body, foreign) {
			t.Errorf("%s: want %q and no %q, got:\n%s", path, mark, foreign, body)
		}
	}
}
