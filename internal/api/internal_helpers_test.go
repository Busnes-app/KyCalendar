package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func davInternalServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	t.Setenv("KY_DATA_DIR", t.TempDir())
	cfg, _ := config.LoadFromEnv()
	cfg.SCIM = config.SCIMConfig{Enabled: true, BearerToken: "test-scim-bearer-token-of-32-chars"}
	db := testdb.Migrated(t)
	db.DataDir = cfg.Database.DataDir
	cfg.Database = db
	if db.Driver == "sqlite" {
		testdb.SeedSQLite(t, db.DSN) // the migrations once per process, not per test
	}
	st, err := store.Open(context.Background(), cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := NewServer(cfg, st)
	t.Cleanup(s.Close)
	return s, s
}

func auditCount(t *testing.T, s *Server) int {
	t.Helper()
	_, total, err := s.store.Audit().ListAuditRecords(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	return total
}
