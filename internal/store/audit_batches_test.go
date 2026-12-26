package store

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/testdb"
)

// A backlog of several batches goes in one run, also when the count is a whole number of batches, and a
// record inserted late with an old time goes with it.
func TestPruneAuditWorksInBatches(t *testing.T) {
	defer func(n int) { cleanUpBatch = n }(cleanUpBatch)
	cleanUpBatch = 2
	st, err := Open(t.Context(), testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	for _, old := range []int{4, 5} {
		for range old - 1 {
			if err := st.Audit().LogAudit(ctx, &AuditRecord{Action: "old", CreatedAt: now.Add(-25 * time.Hour)}); err != nil {
				t.Fatal(err)
			}
		}
		for action, at := range map[string]time.Time{"recent": now.Add(-23 * time.Hour), "old": now.Add(-48 * time.Hour)} {
			if err := st.Audit().LogAudit(ctx, &AuditRecord{Action: action, CreatedAt: at}); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.Audit().PruneAudit(ctx, now.Add(-24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		recs, _, err := st.Audit().ListAuditRecords(ctx, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if r.Action != "recent" {
				t.Fatalf("%d old records: one is left", old)
			}
		}
		if len(recs) != old-3 {
			t.Fatalf("%d recent records left, want %d", len(recs), old-3)
		}
	}
}
