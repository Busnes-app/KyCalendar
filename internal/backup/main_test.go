package backup_test

import (
	"os"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func TestMain(m *testing.M) {
	_ = os.Setenv("KY_PORT", "8080")
	_ = os.Setenv("KY_DB_DRIVER", "sqlite")
	code := m.Run()
	testdb.DropTemplate()
	os.Exit(code)
}
