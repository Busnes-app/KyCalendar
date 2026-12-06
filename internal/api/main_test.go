package api_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Busnes-app/ky-primitives/keyfile"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "kycalendar-api-test-*")
	if err != nil {
		panic(err)
	}
	if _, err := keyfile.LoadOrCreate(filepath.Join(dir, "encryption.key"), 32); err != nil {
		panic(err)
	}
	_ = os.Setenv("KY_DATA_DIR", dir)
	_ = os.Setenv("KY_SESSION_SECRET", testSessionSecret)
	code := m.Run()
	testdb.DropTemplate()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
