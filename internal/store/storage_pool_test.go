package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/testdb"
)

func poolWorld(t *testing.T, s *SQLStore) *quotaWorld {
	t.Helper()
	w := newQuotaWorld(t, s, `{}`, "alice", "bob", "default-carol")
	if err := s.Settings().SetSetting(context.Background(), TenancySetting, "multi"); err != nil {
		t.Fatal(err)
	}
	return w
}
func poolGrant(t *testing.T, s *SQLStore, ceiling int64) StorageReport {
	t.Helper()
	ctx := context.Background()
	r, err := s.BeginStorageReport(ctx, "org-a", ceiling)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyStorageGrant(ctx, "org-a", r.Seq, r.UsedBytes+ceiling, StorageGrantTTL); err != nil {
		t.Fatal(err)
	}
	return r
}

// smallFlight makes the flight reservation and shrink floor smaller than the test grants, so
// tests using 1000-byte synthetic grants can exercise flight and shrink thresholds.
func smallFlight(t *testing.T) {
	t.Helper()
	old := storageFlightBytes
	oldShrink := storageShrinkMinBytes
	storageFlightBytes = 300
	storageShrinkMinBytes = 250
	t.Cleanup(func() {
		storageFlightBytes = old
		storageShrinkMinBytes = oldShrink
	})
}

func poolSQL(t *testing.T, s *SQLStore, q string, args ...any) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), s.rebind(q), args...); err != nil {
		t.Fatal(err)
	}
}

// reportedAgo moves org-a's last answered report, and the grant it brought, into the past.
func reportedAgo(t *testing.T, s *SQLStore, seconds int64) {
	t.Helper()
	poolSQL(t, s, `UPDATE orgs SET pool_sent_at=`+s.dbNow()+`-?,pool_expires_at=`+s.dbNow()+`-?+900 WHERE id='org-a'`, seconds, seconds)
}

const day = 24 * 60 * 60 // written out: the limit must not move with its constant

func TestStoragePoolAdmission(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		// Before the first report, only the existing per-app limits apply for fifteen minutes.
		if err := w.put(s, "alice", "one", 100); err != nil {
			t.Fatal(err)
		}
		poolSQL(t, s, `UPDATE orgs SET pool_since=`+s.dbNow()+`-901 WHERE id='org-a'`)
		if err := w.put(s, "bob", "two", 100); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("expired initial grace: %v", err)
		}
		if err := w.put(s, "alice", "one", 50); err != nil {
			t.Fatalf("shrink without grant: %v", err)
		}
		r := poolGrant(t, s, 150) // 50 used plus 150 new bytes
		if err := w.put(s, "bob", "two", 150); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "bob", "three", 50); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("over ceiling: %v", err)
		}
		// Even a fresh per-app poll cannot extend an expired pool grant.
		poolSQL(t, s, `UPDATE orgs SET pool_expires_at=`+s.dbNow()+`-1 WHERE id='org-a'`)
		if err := s.ApplyStorageGrant(ctx, "org-a", r.Seq, 200, StorageGrantTTL); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "bob", "three", 50); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("replay renewed lease: %v", err)
		}
		if err := w.put(s, "bob", "two", 100); err != nil {
			t.Fatalf("expired grant blocked shrink: %v", err)
		}
		if err := s.Calendars().DeleteObject(ctx, w.cal["alice"], "one.ics", ""); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "default-carol", "unpooled", 5000); err != nil {
			t.Fatalf("default org pooled: %v", err)
		}
		// Single mode ignores even a zero/expired customer grant.
		if err := s.Settings().SetSetting(ctx, TenancySetting, "single"); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "alice", "single", 5000); err != nil {
			t.Fatalf("single mode changed: %v", err)
		}
	})
}

func TestStorageReportSnapshotIsFrozen(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		smallFlight(t)
		poolGrant(t, s, 1000)
		if err := w.put(s, "alice", "one", 100); err != nil {
			t.Fatal(err)
		}
		r, err := s.BeginStorageReport(ctx, "org-a", 2000)
		if err != nil {
			t.Fatal(err)
		}
		if r.Seq != 2 || r.UsedBytes != 100+300 {
			t.Fatalf("report: %+v", r)
		}
		// Growth fits the reported figure (usage plus flight); the old grant cannot fund more.
		if err := w.put(s, "bob", "two", 300); err != nil {
			t.Fatalf("growth within the report while pending: %v", err)
		}
		if err := w.put(s, "bob", "three", 100); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("spent old reservation while report pending: %v", err)
		}
		retry, err := s.BeginStorageReport(ctx, "org-a", 9999)
		if err != nil || !reflect.DeepEqual(r, retry) {
			t.Fatalf("retry altered report: %+v %v", retry, err)
		}
		if err := w.put(s, "alice", "one", 50); err != nil {
			t.Fatal(err)
		}
		// A slow answer's time starts at the request, not its receipt. Move the request clock
		// back without sleeping: the newly accepted grant must already be too old to spend.
		poolSQL(t, s, `UPDATE orgs SET pool_sent_at=`+s.dbNow()+`-? WHERE id='org-a'`, day+1)
		if err := s.ApplyStorageGrant(ctx, "org-a", r.Seq, 2100, 900); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "bob", "late", 100); !errors.Is(err, ErrStorageGrantUnanswered) {
			t.Fatalf("late response extended the grant: %v", err)
		}
		next := poolGrant(t, s, 500) // a grant too old to spend reserves no flight
		if next.Seq != 3 || next.UsedBytes != 50+300 {
			t.Fatalf("next: %+v", next)
		}
		if err := w.put(s, "bob", "two", 500); err != nil {
			t.Fatal(err)
		}
		// An old reply cannot shrink the newer grant or reopen an earlier request.
		if err := s.ApplyStorageGrant(ctx, "org-a", r.Seq, 100, 900); err != nil {
			t.Fatal(err)
		}
	})
}

func TestStorageStaleSequenceRequiresOperator(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		r, err := s.BeginStorageReport(ctx, "org-a", 1000)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.StaleStorageReport(ctx, "org-a", r.Seq, 40); err != nil {
			t.Fatal(err)
		}
		if err := s.StaleStorageReport(ctx, "org-a", r.Seq, 39); err != nil {
			t.Fatal(err)
		}
		if _, err := s.BeginStorageReport(ctx, "org-a", 1000); !errors.Is(err, ErrStorageSequence) {
			t.Fatalf("automatically advanced stale sequence: %v", err)
		}
		if err := s.ApplyStorageGrant(ctx, "org-a", r.Seq, 1000, 900); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "alice", "one", 100); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("stale answer granted growth: %v", err)
		}
		if err := s.AdvanceStorageSequence(ctx, "org-a", 39); !errors.Is(err, ErrStorageSequence) {
			t.Fatalf("advanced below remote sequence: %v", err)
		}
		if err := s.AdvanceStorageSequence(ctx, "org-a", 40); err != nil {
			t.Fatal(err)
		}
		next, err := s.BeginStorageReport(ctx, "org-a", 1000)
		if err != nil || next.Seq != 41 {
			t.Fatalf("operator recovery: %+v %v", next, err)
		}
		records, _, err := s.Audit().ListAuditRecords(ctx, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, a := range records {
			if a.Action == "platform.storage_sequence_advanced" && a.Resource == "org:org-a" {
				found = true
			}
		}
		if !found {
			t.Fatal("sequence recovery was not audited")
		}
	})
}

func TestStorageRestoreRevokesLeaseAndPendingReply(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		poolGrant(t, s, 1000)
		if err := w.put(s, "alice", "one", 100); err != nil {
			t.Fatal(err)
		}
		pending, err := s.BeginStorageReport(ctx, "org-a", 2000)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ResetAfterRestore(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyStorageGrant(ctx, "org-a", pending.Seq, 2100, 900); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "bob", "two", 100); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("restored grant allowed growth: %v", err)
		}
		next, err := s.BeginStorageReport(ctx, "org-a", 1000)
		if err != nil || next.Seq != pending.Seq+1 || next.UsedBytes != 100 {
			t.Fatalf("restored pending report reused: %+v %v", next, err)
		}
		if err := w.put(s, "alice", "one", 50); err != nil {
			t.Fatalf("restore blocked shrinking: %v", err)
		}
	})
}

func TestStorageReportCountsQueueAndReservations(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		msg := &OutboxMessage{ID: "pool-msg", DedupeKey: "pool-msg", SenderID: "usr_alice", Method: "REQUEST", Recipient: "mailto:x@example.net", Body: make([]byte, 200)}
		if _, err := s.Calendars().PutObjectPlanned(ctx, object(w.cal["alice"], "one", 100), "", false, OwnerLimits{}, func([]byte) ([]byte, []*OutboxMessage, error) { return nil, []*OutboxMessage{msg}, nil }); err != nil {
			t.Fatal(err)
		}
		poolSQL(t, s, `INSERT INTO cancellation_reservations (calendar_id,name,sender_id,bytes) VALUES (?,'one.ics','usr_alice',300)`, w.cal["alice"])
		if err := w.put(s, "default-carol", "other-org", 5000); err != nil {
			t.Fatal(err)
		}
		r, err := s.BeginStorageReport(ctx, "org-a", 1000)
		if err != nil || r.UsedBytes != 600 {
			t.Fatalf("usage report: %+v %v", r, err)
		}
		// Noncustomer and single-mode requests never mint a grant/report sequence.
		for _, org := range []OrgID{DefaultOrg, "missing"} {
			if _, err := s.BeginStorageReport(ctx, org, 1); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s: %v", org, err)
			}
		}
		if err := s.Settings().SetSetting(ctx, StaffOrgSetting, "org-a"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.BeginStorageReport(ctx, "org-a", 1); !errors.Is(err, ErrNotFound) {
			t.Fatalf("staff report: %v", err)
		}
	})
}

// While KyIdentity can't be reached, an org grows up to its last ceiling for a day after the report
// it answered, and not past it: whether that grant only expired, or a renewal is out unanswered.
func TestStorageGrantOutlastsAnOutage(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		smallFlight(t)
		poolGrant(t, s, 1000)
		grows := func(what, name string, n int) {
			t.Helper()
			if err := w.put(s, "alice", name, n); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if err := s.Calendars().DeleteObject(ctx, w.cal["alice"], name+".ics", ""); err != nil {
				t.Fatalf("%s, delete: %v", what, err)
			}
		}
		full := func(what string, n int) {
			t.Helper()
			if err := w.put(s, "alice", "refused", n); !errors.Is(err, ErrQuotaExceeded) || errors.Is(err, ErrStorageGrantUnanswered) || errors.Is(err, ErrStorageGrantRefreshing) {
				t.Fatalf("%s: %v, want plain ErrQuotaExceeded", what, err)
			}
		}
		if err := w.put(s, "bob", "kept", 100); err != nil {
			t.Fatal(err)
		}

		reportedAgo(t, s, 23*60*60)
		grows("23 hours after the last answer", "one", 900)
		full("past the ceiling after 23 hours", 901)

		// A renewal goes out and is never answered. For its round trip growth stays within what it
		// reports, usage plus the flight; then the old ceiling counts again.
		r, err := s.BeginStorageReport(ctx, "org-a", 1000)
		if err != nil || r.UsedBytes != 100+300 {
			t.Fatalf("report in an outage: %+v %v", r, err)
		}
		if err := w.put(s, "alice", "two", 900); !errors.Is(err, ErrStorageGrantRefreshing) {
			t.Fatalf("growth past a report under way: %v", err)
		}
		grows("within a report under way", "two", 300)
		poolSQL(t, s, `UPDATE orgs SET pool_sent_at=pool_sent_at-31 WHERE id='org-a'`)
		grows("once the report went unanswered", "two", 900)
		full("past the ceiling with an unanswered report", 901)

		// A day after the last answer nothing grows; reading, shrinking and deleting go on.
		for _, age := range []int64{day, 25 * 60 * 60} {
			poolSQL(t, s, `UPDATE orgs SET pool_expires_at=`+s.dbNow()+`-?+900 WHERE id='org-a'`, age)
			if err := w.put(s, "alice", "three", 100); !errors.Is(err, ErrStorageGrantUnanswered) {
				t.Fatalf("growth %d s after the last answer: %v", age, err)
			}
		}
		if err := w.put(s, "bob", "kept", 50); err != nil {
			t.Fatalf("shrink after a day: %v", err)
		}
		if err := w.put(s, "bob", "kept", 50); err != nil {
			t.Fatalf("a change of the same size after a day: %v", err)
		}
		if _, err := s.Calendars().GetObject(ctx, w.cal["bob"], "kept.ics"); err != nil {
			t.Fatalf("read after a day: %v", err)
		}
		// Nor on an answer from the future, beyond the 5 minutes a clock may step back.
		for _, c := range []struct {
			ahead int64
			want  error
		}{{6 * 60, ErrStorageGrantUnanswered}, {4 * 60, nil}} {
			poolSQL(t, s, `UPDATE orgs SET pool_expires_at=`+s.dbNow()+`+?+900 WHERE id='org-a'`, c.ahead)
			if err := w.put(s, "alice", "ahead", 100); !errors.Is(err, c.want) {
				t.Fatalf("growth on an answer %d s ahead: %v, want %v", c.ahead, err, c.want)
			}
		}
		if err := s.Calendars().DeleteObject(ctx, w.cal["alice"], "ahead.ics", ""); err != nil {
			t.Fatal(err)
		}

		// The late answer is to an old snapshot: it counts, and a fresh report is due at once.
		poolSQL(t, s, `UPDATE orgs SET pool_refresh=FALSE WHERE id='org-a'`) // marked by the growth above
		if err := s.ApplyStorageGrant(ctx, "org-a", r.Seq, r.UsedBytes, StorageGrantTTL); err != nil {
			t.Fatal(err)
		}
		if due, err := s.StorageReportOrgs(ctx, true); err != nil || len(due) != 1 {
			t.Fatalf("a late answer left no report due: %+v %v", due, err)
		}
		full("past the late answer", 351)
		grows("up to the late answer", "four", 350)
		poolGrant(t, s, 1000)
		if due, err := s.StorageReportOrgs(ctx, true); err != nil || len(due) != 0 {
			t.Fatalf("an answer in time left a report due: %+v %v", due, err)
		}
	})
}

// The database's clock was two hours ahead when a grant was answered and the next report sent, and is
// then corrected. Both times now lie in the future: nothing grows on them, the open report stays
// narrow under a grant that does count, and the first report made after the correction restores growth.
func TestStorageClockCorrectedBackwards(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		smallFlight(t)
		poolGrant(t, s, 1000)
		open, err := s.BeginStorageReport(ctx, "org-a", 1000)
		if err != nil || open.UsedBytes != 300 {
			t.Fatalf("open report: %+v %v", open, err)
		}
		const ahead = 2 * 60 * 60
		poolSQL(t, s, `UPDATE orgs SET pool_sent_at=pool_sent_at+?,pool_expires_at=pool_expires_at+? WHERE id='org-a'`, ahead, ahead)
		if err := w.put(s, "alice", "one", 100); !errors.Is(err, ErrStorageGrantUnanswered) {
			t.Fatalf("growth on a grant two hours ahead: %v", err)
		}
		// Only the open report is ahead, by a little or by hours.
		for _, sent := range []int64{4 * 60, ahead} {
			poolSQL(t, s, `UPDATE orgs SET pool_sent_at=`+s.dbNow()+`+?,pool_expires_at=`+s.dbNow()+`+600 WHERE id='org-a'`, sent)
			if err := w.put(s, "alice", "one", 301); !errors.Is(err, ErrStorageGrantRefreshing) {
				t.Fatalf("growth past an open report %d s ahead: %v", sent, err)
			}
			if err := w.put(s, "alice", "one", 300); err != nil {
				t.Fatalf("growth within an open report %d s ahead: %v", sent, err)
			}
			if err := s.Calendars().DeleteObject(ctx, w.cal["alice"], "one.ics", ""); err != nil {
				t.Fatal(err)
			}
		}
		// Its answer carries its time, so it admits nothing either, and a new report is due.
		if err := s.ApplyStorageGrant(ctx, "org-a", open.Seq, 1000, StorageGrantTTL); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "alice", "one", 100); !errors.Is(err, ErrStorageGrantUnanswered) {
			t.Fatalf("growth on the answer to a report two hours ahead: %v", err)
		}
		if due, err := s.StorageReportOrgs(ctx, false); err != nil || len(due) != 1 {
			t.Fatalf("no report due after the correction: %+v %v", due, err)
		}
		poolGrant(t, s, 1000)
		if err := w.put(s, "alice", "one", 1000); err != nil {
			t.Fatalf("growth after the next answer: %v", err)
		}
	})
}

// A lower ceiling, no room at all, or a withdrawn grant that arrived just before the outage is what
// counts during it: the older, higher ceiling never comes back.
func TestStorageOutageKeepsTheLastAnswer(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		answer func(s *SQLStore, r StorageReport) error
		room   int // above the 100 bytes kept
	}{
		{"lower ceiling", func(s *SQLStore, r StorageReport) error {
			return s.ApplyStorageGrant(ctx, "org-a", r.Seq, r.UsedBytes+50, StorageGrantTTL)
		}, 350},
		{"no more room", func(s *SQLStore, r StorageReport) error {
			return s.ApplyStorageGrant(ctx, "org-a", r.Seq, r.UsedBytes, StorageGrantTTL)
		}, 300},
		{"withdrawn", func(s *SQLStore, r StorageReport) error {
			return s.ForgetStorageGrant(ctx, "org-a", r.Seq)
		}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachDialect(t, func(t *testing.T, s *SQLStore) {
				w := poolWorld(t, s)
				smallFlight(t)
				high := poolGrant(t, s, 1000)
				if err := w.put(s, "bob", "kept", 100); err != nil {
					t.Fatal(err)
				}
				r, err := s.BeginStorageReport(ctx, "org-a", 1000)
				if err != nil || r.UsedBytes != 100+300 {
					t.Fatalf("report: %+v %v", r, err)
				}
				if err := c.answer(s, r); err != nil {
					t.Fatal(err)
				}
				check := func(when string) {
					t.Helper()
					if err := w.put(s, "alice", "over", max(c.room+1, 100)); !errors.Is(err, ErrQuotaExceeded) || errors.Is(err, ErrStorageGrantUnanswered) {
						t.Fatalf("%s: growth past the last answer: %v", when, err)
					}
					if c.room == 0 {
						return
					}
					if err := w.put(s, "alice", "fits", c.room); err != nil {
						t.Fatalf("%s: growth up to the last answer: %v", when, err)
					}
					if err := s.Calendars().DeleteObject(ctx, w.cal["alice"], "fits.ics", ""); err != nil {
						t.Fatal(err)
					}
				}
				check("at once")
				reportedAgo(t, s, 23*60*60)
				check("23 hours on")
				// The older, higher answer again: it changes nothing.
				if err := s.ApplyStorageGrant(ctx, "org-a", high.Seq, 1000, StorageGrantTTL); err != nil {
					t.Fatal(err)
				}
				check("after a replay")
				if _, err := s.BeginStorageReport(ctx, "org-a", 1000); err != nil {
					t.Fatal(err)
				}
				poolSQL(t, s, `UPDATE orgs SET pool_sent_at=pool_sent_at-31 WHERE id='org-a'`)
				check("with an unanswered report")
			})
		})
	}
}

// Two replicas share the last ceiling and its age: together they don't pass it, and neither counts
// a day of its own.
func TestStorageOutageOnTwoReplicas(t *testing.T) {
	ctx := context.Background()
	dsn := pgTarget(t)
	replicas := make([]*SQLStore, 2)
	for i := range replicas {
		st, err := openPostgres(ctx, dsn, 4, 4, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		replicas[i] = st.(*SQLStore)
	}
	w := poolWorld(t, replicas[0])
	poolGrant(t, replicas[0], 1000)
	// One replica's renewal goes unanswered; the other sees the same report.
	if _, err := replicas[0].BeginStorageReport(ctx, "org-a", 1000); err != nil {
		t.Fatal(err)
	}
	reportedAgo(t, replicas[0], 23*60*60)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() {
			errs[i] = w.put(replicas[i%2], []string{"alice", "bob"}[i%2], fmt.Sprint("write", i), 200)
		})
	}
	wg.Wait()
	passed := 0
	for _, err := range errs {
		if err == nil {
			passed++
		} else if !errors.Is(err, ErrQuotaExceeded) {
			t.Fatal(err)
		}
	}
	if passed != 5 {
		t.Fatalf("%d writes of 200 bytes fit a ceiling of 1000: %v", passed, errs)
	}
	reportedAgo(t, replicas[1], 25*60*60)
	for i, s := range replicas {
		if err := w.put(s, "alice", "late", 100); !errors.Is(err, ErrStorageGrantUnanswered) {
			t.Fatalf("replica %d after 25 hours: %v", i, err)
		}
	}
}

func TestStoragePoolTwoReplicasShareLastBytes(t *testing.T) {
	ctx := context.Background()
	dsn := pgTarget(t)
	replicas := make([]*SQLStore, 2)
	for i := range replicas {
		st, err := openPostgres(ctx, dsn, 4, 4, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		replicas[i] = st.(*SQLStore)
	}
	w := poolWorld(t, replicas[0])
	poolGrant(t, replicas[0], 100)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, name := range []string{"alice", "bob"} {
		wg.Add(1)
		go func(i int, name string) { defer wg.Done(); errs[i] = w.put(replicas[i], name, "last", 100) }(i, name)
	}
	wg.Wait()
	passed := 0
	for _, err := range errs {
		if err == nil {
			passed++
		} else if !errors.Is(err, ErrQuotaExceeded) {
			t.Fatal(err)
		}
	}
	if passed != 1 {
		t.Fatalf("two independent connections spent one grant: %v", errs)
	}
	// Another replica must retry the one shared outstanding sequence, not make its own.
	r, err := replicas[0].BeginStorageReport(ctx, "org-a", 100)
	if err != nil {
		t.Fatal(err)
	}
	other, err := replicas[1].BeginStorageReport(ctx, "org-a", 500)
	if err != nil || other != r {
		t.Fatalf("replica snapshot: %+v %+v %v", r, other, err)
	}
}

func TestStorageReportEligibility(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := t.Context()
		poolWorld(t, s)
		if err := s.ServeCells([]string{"us-test-1"}); err != nil {
			t.Fatal(err)
		}
		now := s.dbNow()
		type timing int
		const (
			idle timing = iota
			regular
			early
		)
		for _, tc := range []struct {
			name, set string
			due       timing
		}{
			{"healthy", "", idle},
			{"just sent", "pool_sent_at=" + now, idle},
			{"initial or revoked", "pool_ceiling=NULL", regular},
			{"approaching expiry", "pool_expires_at=" + now + "+90", regular},
			{"expired", "pool_expires_at=" + now + "-1", regular},
			{"not yet reconciling", "pool_sent_at=" + now + "-590", idle}, // the clock runs on until the query
			{"reconciliation", "pool_sent_at=" + now + "-600", regular},
			{"clock moved back", "pool_sent_at=" + now + "+60", regular},
			{"partial grant", "pool_ceiling=pool_ceiling-1", regular},
			{"adaptive demand", "pool_report_want=pool_report_want+1,pool_ceiling=pool_ceiling+1", regular},
			{"suspended", "status='suspended'", regular},
			{"disabled", "enabled=FALSE", regular},
			{"changed", "pool_refresh=TRUE", early},
			{"ambiguous", "pool_inflight=TRUE", early},
			{"fenced", "pool_inflight=TRUE,pool_stale_seq=8", idle},
			{"deleted", "status='deleted',pool_refresh=TRUE", idle},
			{"foreign cell", "home_region='us-test-2',pool_refresh=TRUE", idle},
		} {
			t.Run(tc.name, func(t *testing.T) {
				poolSQL(t, s, `UPDATE orgs SET status='active',enabled=TRUE,home_region='us-test-1',pool_seq=1,
 pool_report_used=500,pool_report_want=?,pool_ceiling=?,pool_sent_at=`+now+`-30,pool_expires_at=`+now+`+870,
 pool_refresh=FALSE,pool_inflight=FALSE,pool_stale_seq=0 WHERE id='org-a'`, baseStorageDemand, baseStorageDemand+500)
				if tc.set != "" {
					poolSQL(t, s, "UPDATE orgs SET "+tc.set+" WHERE id='org-a'")
				}
				for _, fast := range []bool{false, true} {
					got, err := s.StorageReportOrgs(ctx, fast)
					wantDue := tc.due == early || (tc.due == regular && !fast)
					if err != nil || (len(got) == 1) != wantDue || len(got) > 1 {
						t.Fatalf("early=%t: due=%+v err=%v, want report=%t", fast, got, err, wantDue)
					}
					if wantDue {
						want := baseStorageDemand
						if tc.name == "suspended" || tc.name == "disabled" {
							want = 0
						}
						if got[0] != (StorageDemand{Org: "org-a", WantBytes: want}) {
							t.Fatalf("wrong report demand: %+v, want %d", got, want)
						}
					}
				}
				if tc.name == "foreign cell" || tc.name == "deleted" {
					if _, err := s.BeginStorageReport(ctx, "org-a", baseStorageDemand); !errors.Is(err, ErrNotFound) {
						t.Fatalf("began report for excluded org: %v", err)
					}
				}
			})
		}
	})
}

func TestStorageReportAfterMirrorRevision(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := t.Context()
		poolWorld(t, s)
		o := MirroredOrg{ID: "org-a", Revision: 1, Status: "active", Enabled: true, Quotas: `{}`}
		if err := s.ApplyOrgs(ctx, "org-staff", []MirroredOrg{o}, 1); err != nil {
			t.Fatal(err)
		}
		poolGrant(t, s, baseStorageDemand)
		for _, rev := range []int64{1, 2} {
			o.Revision = rev
			if err := s.ApplyOrgs(ctx, "org-staff", []MirroredOrg{o}, rev); err != nil {
				t.Fatal(err)
			}
			got, err := s.StorageReportOrgs(ctx, true)
			if err != nil || (rev == 1 && len(got) != 0) || (rev == 2 && !reflect.DeepEqual(got, []StorageDemand{{"org-a", baseStorageDemand}})) {
				t.Fatalf("revision %d: due=%+v err=%v", rev, got, err)
			}
		}
	})
}

func TestStorageHalfGrantAndShrinkRequestEarlyRefresh(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		poolGrant(t, s, 1000)
		if err := w.put(s, "alice", "one", 400); err != nil {
			t.Fatal(err)
		}
		due, err := s.StorageReportOrgs(ctx, true)
		if err != nil || len(due) != 0 {
			t.Fatalf("early below half: %+v %v", due, err)
		}
		if err := w.put(s, "alice", "one", 500); err != nil {
			t.Fatal(err)
		}
		due, err = s.StorageReportOrgs(ctx, true)
		if err != nil || len(due) != 1 || due[0].Org != "org-a" {
			t.Fatalf("half grant not signalled: %+v %v", due, err)
		}
		r, err := s.BeginStorageReport(ctx, "org-a", 100)
		if err != nil {
			t.Fatal(err)
		}
		// Recent 500-byte growth asks for twice that rate, rather than the tiny base demand.
		if r.WantBytes != 1000 {
			t.Fatalf("request not adaptive: %+v", r)
		}
		if err := s.ApplyStorageGrant(ctx, "org-a", r.Seq, r.UsedBytes+1000, 900); err != nil {
			t.Fatal(err)
		}
		due, err = s.StorageReportOrgs(ctx, true)
		if err != nil || len(due) != 0 {
			t.Fatalf("applied request still due: %+v %v", due, err)
		}
		// A tiny shrink below the material threshold (max(grant/4, 4 MiB)) must not trigger a refresh storm.
		if err := w.put(s, "alice", "one", 499); err != nil {
			t.Fatal(err)
		}
		due, err = s.StorageReportOrgs(ctx, true)
		if err != nil || len(due) != 0 {
			t.Fatalf("1-byte shrink should not trigger pool_refresh: %+v %v", due, err)
		}
		// With the floor lowered for this 1000-byte test grant (reported = r.UsedBytes), shrinking
		// less than max((grant+3)/4, storageShrinkMinBytes) stays quiet while a material shrink signals refresh.
		oldShrinkMin := storageShrinkMinBytes
		storageShrinkMinBytes = r.UsedBytes - 350
		t.Cleanup(func() { storageShrinkMinBytes = oldShrinkMin })
		if err := w.put(s, "alice", "one", 400); err != nil {
			t.Fatal(err)
		}
		due, err = s.StorageReportOrgs(ctx, true)
		if err != nil || len(due) != 0 {
			t.Fatalf("sub-threshold shrink triggered pool_refresh: %+v %v", due, err)
		}
		if err := w.put(s, "alice", "one", 300); err != nil {
			t.Fatal(err)
		}
		due, err = s.StorageReportOrgs(ctx, true)
		if err != nil || len(due) != 1 {
			t.Fatalf("material shrink not due: %+v %v", due, err)
		}
	})
}

// Early renewal must not relax #208's first-report admission rule on an outage.
func TestStorageFirstReportStillFencesGrowth(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		if _, err := s.BeginStorageReport(ctx, "org-a", 1000); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "alice", "first", 100); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("outstanding first report allowed growth: %v", err)
		}
	})
}

func TestStorageRefreshKeepsChangesDuringReport(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		smallFlight(t)
		poolGrant(t, s, 1000)
		if err := w.put(s, "alice", "one", 400); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "alice", "one", 1100); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("over-grant write: %v", err)
		}
		if due, err := s.StorageReportOrgs(ctx, true); err != nil || len(due) != 0 {
			t.Fatalf("refused growth committed a signal: %+v %v", due, err)
		}
		r, err := s.BeginStorageReport(ctx, "org-a", 1000)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "alice", "one", 300); err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyStorageGrant(ctx, "org-a", r.Seq, r.UsedBytes+1000, 900); err != nil {
			t.Fatal(err)
		}
		if due, err := s.StorageReportOrgs(ctx, true); err != nil || len(due) != 1 {
			t.Fatalf("response lost a concurrent shrink: %+v %v", due, err)
		}
		next, err := s.BeginStorageReport(ctx, "org-a", 1000)
		if err != nil || next.UsedBytes != 300+storageFlightBytes {
			t.Fatalf("next report missed committed usage: %+v %v", next, err)
		}
	})
}

func TestStorageErasureRequestsEarlyRefresh(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		smallFlight(t)
		poolGrant(t, s, 1000)
		if err := w.put(s, "alice", "one", 400); err != nil {
			t.Fatal(err)
		}
		if err := s.Users().DeleteUser(ctx, "usr_alice"); err != nil {
			t.Fatal(err)
		}
		if due, err := s.StorageReportOrgs(ctx, true); err != nil || len(due) != 1 || due[0].Org != "org-a" {
			t.Fatalf("erasure not signalled: %+v %v", due, err)
		}
		r, err := s.BeginStorageReport(ctx, "org-a", 1000)
		if err != nil || r.UsedBytes != storageFlightBytes {
			t.Fatalf("report retained erased bytes: %+v %v", r, err)
		}
	})
}

func TestStorageGrantRefreshingError(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		smallFlight(t)

		// First report (no grant ceiling yet): must fail immediately as plain ErrQuotaExceeded, not refreshing.
		r1, err := s.BeginStorageReport(ctx, "org-a", 1000)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "alice", "first", 100); !errors.Is(err, ErrQuotaExceeded) || errors.Is(err, ErrStorageGrantRefreshing) {
			t.Fatalf("first report inflight: want plain ErrQuotaExceeded, got %v", err)
		}
		if err := s.ApplyStorageGrant(ctx, "org-a", r1.Seq, 1000, StorageGrantTTL); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "alice", "one", 100); err != nil {
			t.Fatal(err)
		}

		// Not inflight, write exceeds ceiling: plain ErrQuotaExceeded.
		if err := w.put(s, "bob", "too-big", 950); !errors.Is(err, ErrQuotaExceeded) || errors.Is(err, ErrStorageGrantRefreshing) {
			t.Fatalf("over ceiling when not inflight: want plain ErrQuotaExceeded, got %v", err)
		}

		// Start renewal report: pool_inflight=TRUE with unexpired ceiling 1000, used 100, reported 400.
		r2, err := s.BeginStorageReport(ctx, "org-a", 2000)
		if err != nil {
			t.Fatal(err)
		}

		// Write fits the reported figure (100+100 <= 400): admitted while the grant renews.
		if err := w.put(s, "bob", "fits", 100); err != nil {
			t.Fatalf("inflight write within the report: %v", err)
		}
		// Past the report but under the unexpired ceiling (200+300 <= 1000): ErrStorageGrantRefreshing (which wraps ErrQuotaExceeded).
		err = w.put(s, "bob", "past-report", 300)
		if !errors.Is(err, ErrStorageGrantRefreshing) || !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("inflight write under ceiling: want ErrStorageGrantRefreshing wrapping ErrQuotaExceeded, got %v", err)
		}

		// Write exceeds unexpired ceiling (100+950 > 1000): plain ErrQuotaExceeded, NOT refreshing.
		if err := w.put(s, "bob", "over-ceiling", 950); !errors.Is(err, ErrQuotaExceeded) || errors.Is(err, ErrStorageGrantRefreshing) {
			t.Fatalf("inflight write over ceiling: want plain ErrQuotaExceeded, got %v", err)
		}

		// Write fits under ceiling but exceeds per-owner MaxBytes: plain ErrQuotaExceeded, NOT refreshing.
		_, err = s.Calendars().PutObject(ctx, &CalendarObject{
			CalendarID: w.cal["bob"], Name: "over-owner.ics", Component: "VEVENT", UID: "over-owner",
			Data: make([]byte, 100),
		}, "", true, OwnerLimits{MaxBytes: 50})
		if !errors.Is(err, ErrQuotaExceeded) || errors.Is(err, ErrStorageGrantRefreshing) {
			t.Fatalf("inflight write over owner MaxBytes: want plain ErrQuotaExceeded, got %v", err)
		}

		// Write fits under ceiling but exceeds org static max_bytes: plain ErrQuotaExceeded, NOT refreshing.
		poolSQL(t, s, `UPDATE orgs SET quotas_json='{"max_bytes":150}' WHERE id='org-a'`)
		if err := w.put(s, "bob", "over-static", 100); !errors.Is(err, ErrQuotaExceeded) || errors.Is(err, ErrStorageGrantRefreshing) {
			t.Fatalf("inflight write over static max_bytes: want plain ErrQuotaExceeded, got %v", err)
		}
		poolSQL(t, s, `UPDATE orgs SET quotas_json='{}' WHERE id='org-a'`)

		// A grant a day old while inflight: not refreshing, unanswered.
		poolSQL(t, s, `UPDATE orgs SET pool_expires_at=`+s.dbNow()+`-?+900 WHERE id='org-a'`, day)
		if err := w.put(s, "bob", "expired", 100); !errors.Is(err, ErrStorageGrantUnanswered) || errors.Is(err, ErrStorageGrantRefreshing) {
			t.Fatalf("inflight write with a day-old grant: want ErrStorageGrantUnanswered, got %v", err)
		}
		poolSQL(t, s, `UPDATE orgs SET pool_expires_at=`+s.dbNow()+`+900 WHERE id='org-a'`)

		// Stale-fenced report while inflight (needs operator recovery): plain ErrQuotaExceeded, NOT refreshing.
		if err := s.StaleStorageReport(ctx, "org-a", r2.Seq, 99); err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "bob", "stale", 100); !errors.Is(err, ErrQuotaExceeded) || errors.Is(err, ErrStorageGrantRefreshing) || errors.Is(err, ErrStorageGrantUnanswered) {
			t.Fatalf("inflight write with stale sequence: want plain ErrQuotaExceeded, got %v", err)
		}
	})
}

func TestRetryStorageRefresh(t *testing.T) {
	// Transient refresh succeeds once cleared.
	calls := 0
	err := RetryStorageRefresh(context.Background(), func() error {
		calls++
		if calls < 3 {
			return ErrStorageGrantRefreshing
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("transient retry: err=%v calls=%d", err, calls)
	}

	// Plain ErrQuotaExceeded returns immediately without retrying.
	calls = 0
	start := time.Now()
	err = RetryStorageRefresh(context.Background(), func() error {
		calls++
		return ErrQuotaExceeded
	})
	if !errors.Is(err, ErrQuotaExceeded) || calls != 1 || time.Since(start) > 20*time.Millisecond {
		t.Fatalf("plain quota error retried: err=%v calls=%d elapsed=%v", err, calls, time.Since(start))
	}

	// Context cancellation stops waiting promptly.
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	calls = 0
	start = time.Now()
	err = RetryStorageRefresh(ctx, func() error {
		calls++
		return ErrStorageGrantRefreshing
	})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 250*time.Millisecond {
		t.Fatalf("context cancel: err=%v calls=%d elapsed=%v", err, calls, time.Since(start))
	}
}

// A hosted org saves up to its storage pool: multi mode sets no install per-owner byte cap
// (config: KY_CALENDAR_MAX_BYTES_PER_USER defaults to 0), so one person fills past the
// single-tenant 16 MiB default and stops only at the pool. The org's own max_bytes_per_user
// still applies with no install cap.
func TestHostedOrgSavesUpToItsPool(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		hosted := OwnerLimits{MaxObjects: 20000} // config.LoadFromEnv in multi mode
		const size = 1<<20 - 4096
		pool := int64(20 << 20)
		poolGrant(t, s, pool)
		put := func(owner, name string) error {
			_, err := s.Calendars().PutObject(ctx, object(w.cal[owner], name, size), "", false, hosted)
			return err
		}
		poolSQL(t, s, `UPDATE orgs SET quotas_json='{"max_bytes_per_user":1000}' WHERE id='org-a'`)
		if err := put("bob", "own-cap"); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("the org's max_bytes_per_user with no install cap: %v", err)
		}
		poolSQL(t, s, `UPDATE orgs SET quotas_json='{}' WHERE id='org-a'`)
		n := 0
		for ; int64(n+1)*size <= pool; n++ {
			if err := put("alice", fmt.Sprintf("e%d", n)); err != nil {
				t.Fatalf("save %d (%d bytes stored) under a %d-byte pool: %v", n, int64(n)*size, pool, err)
			}
		}
		if int64(n)*size <= 16<<20 {
			t.Fatalf("only %d saves fit", n)
		}
		if err := put("bob", "over"); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("past the pool: %v", err)
		}
	})
}

// A write that lands while the grant renews passes when it fits the old grant, and stays within
// what the report told KyIdentity: even an answer granting no new headroom leaves the org within
// its ceiling. A lost answer keeps that cap until the old grant expires, then growth is refused.
func TestStorageRenewalAdmitsGrowthWithinReport(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		poolGrant(t, s, 1000)
		if err := w.put(s, "alice", "one", 100); err != nil {
			t.Fatal(err)
		}
		r, err := s.BeginStorageReport(ctx, "org-a", 1000)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.put(s, "bob", "in-flight", 900); err != nil {
			t.Fatalf("a write within the old grant was refused while it renewed: %v", err)
		}
		if r.UsedBytes != 1000 { // usage plus the old grant's remaining 900, under the flight cap
			t.Fatalf("report: %+v", r)
		}
		if err := w.put(s, "bob", "past", 100); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("growth past the reported figure: %v", err)
		}
		// The answer is lost for a day: growth is refused, shrinking is not.
		poolSQL(t, s, `UPDATE orgs SET pool_expires_at=`+s.dbNow()+`-?+900 WHERE id='org-a'`, day)
		if err := w.put(s, "bob", "in-flight", 800); err != nil {
			t.Fatalf("shrink after expiry: %v", err)
		}
		if err := w.put(s, "bob", "after-expiry", 100); !errors.Is(err, ErrStorageGrantUnanswered) {
			t.Fatalf("a day-old grant whose renewal failed admitted growth: %v", err)
		}
		poolSQL(t, s, `UPDATE orgs SET pool_expires_at=`+s.dbNow()+`+900 WHERE id='org-a'`)
		if err := w.put(s, "bob", "in-flight", 900); err != nil {
			t.Fatal(err)
		}
		// KyIdentity grants nothing new: ceiling = used_bytes.
		if err := s.ApplyStorageGrant(ctx, "org-a", r.Seq, r.UsedBytes, StorageGrantTTL); err != nil {
			t.Fatal(err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		used, err := s.calendars.orgUsed(ctx, tx, "org-a")
		_ = tx.Rollback()
		if err != nil || used > r.UsedBytes {
			t.Fatalf("after a zero-headroom answer used=%d ceiling=%d: %v", used, r.UsedBytes, err)
		}
		if err := w.put(s, "bob", "more", 100); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("growth past a zero-headroom grant: %v", err)
		}
	})
}

// The batched reporter does per org what BeginStorageReport and ApplyStorageGrant do, across
// more orgs than one transaction takes: an org refused (stale sequence, invalid answer) keeps
// its state and never holds back the others.
func TestStorageReportsInBatches(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		poolWorld(t, s)
		var orgs []MirroredOrg
		var due []StorageDemand
		for i := range 2*storageChunk + 10 {
			id := OrgID(fmt.Sprintf("org-b%02d", i))
			orgs = append(orgs, MirroredOrg{ID: id, Status: "active", Revision: 1, Enabled: true, Quotas: `{}`})
			due = append(due, StorageDemand{Org: id, WantBytes: 1000})
		}
		if err := s.ApplyOrgs(ctx, "org-staff", orgs, 2); err != nil {
			t.Fatal(err)
		}
		stale, bad := due[7].Org, due[storageChunk+3].Org
		r, err := s.BeginStorageReport(ctx, stale, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.StaleStorageReport(ctx, stale, r.Seq, r.Seq); err != nil {
			t.Fatal(err)
		}
		begun, err := s.BeginStorageReports(ctx, append(due, StorageDemand{Org: "org-gone", WantBytes: 1000}))
		if err != nil {
			t.Fatal(err)
		}
		var grants []StorageGrant
		for _, b := range begun {
			switch b.Report.Org {
			case stale:
				if !errors.Is(b.Err, ErrStorageSequence) {
					t.Fatalf("stale org: %v", b.Err)
				}
			case "org-gone":
				if !errors.Is(b.Err, ErrNotFound) {
					t.Fatalf("unknown org: %v", b.Err)
				}
			default:
				if b.Err != nil || b.Report.Seq != 1 || b.Report.WantBytes != 1000 {
					t.Fatalf("org %s: %+v %v", b.Report.Org, b.Report, b.Err)
				}
				ceiling := b.Report.UsedBytes + 1000
				if b.Report.Org == bad {
					ceiling = b.Report.UsedBytes + 5000 // more than was asked for
				}
				grants = append(grants, StorageGrant{Org: b.Report.Org, Seq: b.Report.Seq, Ceiling: ceiling, TTL: StorageGrantTTL})
			}
		}
		if len(grants) != len(due)-1 {
			t.Fatalf("%d reports begun, want %d", len(grants), len(due)-1)
		}
		if err := s.ApplyStorageGrants(ctx, grants); !errors.Is(err, ErrStorageGrant) {
			t.Fatalf("an invalid answer in the batch: %v", err)
		}
		for _, d := range due {
			var applied int64
			var inflight bool
			if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT pool_applied_seq, pool_inflight FROM orgs WHERE id = ?`), d.Org).Scan(&applied, &inflight); err != nil {
				t.Fatal(err)
			}
			switch d.Org {
			case stale:
				if applied != 0 || !inflight {
					t.Fatalf("stale org changed: applied %d inflight %t", applied, inflight)
				}
			case bad:
				if applied != 0 || !inflight {
					t.Fatalf("an invalid answer was applied: applied %d inflight %t", applied, inflight)
				}
			default:
				if applied != 1 || inflight {
					t.Fatalf("org %s: applied %d inflight %t", d.Org, applied, inflight)
				}
			}
		}
	})
}

// A batched report waits for each org's write lock, as BeginStorageReport does: a write
// holding it is in the snapshot or after it, never beside it.
func TestStorageReportsTakeEachOrgsLock(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		if s.driver != "postgres" {
			t.Skip("SQLite's single connection already serializes transactions")
		}
		ctx := context.Background()
		poolWorld(t, s)
		tx, err := s.lockedTx(ctx, orgLockKey("org-a"))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			// org-a's key sorts last: the batch takes every org's lock, not only the first.
			_, err := s.BeginStorageReports(ctx, []StorageDemand{{Org: "org-a", WantBytes: 1000}, {Org: "org-0", WantBytes: 1000}, {Org: "org-1", WantBytes: 1000}})
			done <- err
		}()
		select {
		case err := <-done:
			t.Fatalf("the batch did not wait for the org's write lock: %v", err)
		case <-time.After(500 * time.Millisecond):
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// countingConnector counts the statements sent through it.
type countingConnector struct {
	d   driver.Driver
	dsn string
	n   *atomic.Int64
}

func (c countingConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.d.Open(c.dsn)
	return countingConn{conn, c.n}, err
}

func (c countingConnector) Driver() driver.Driver { return c.d }

// countingConn exposes only Prepare for statements, so database/sql sends every one through it.
type countingConn struct {
	driver.Conn
	n *atomic.Int64
}

func (c countingConn) Prepare(q string) (driver.Stmt, error) {
	c.n.Add(1)
	return c.Conn.Prepare(q)
}

func (c countingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

// Reports and grants cost a fixed number of statements per chunk of orgs, not per org: two full
// chunks cost twice what one org does.
func TestStorageReportStatementsGrowWithChunksNotOrgs(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "x.db")
	testdb.SeedSQLite(t, path)
	st, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := st.(*SQLStore)
	poolWorld(t, s)
	var orgs []MirroredOrg
	var due []StorageDemand
	for i := range 2*storageChunk + 1 {
		id := OrgID(fmt.Sprintf("org-s%02d", i))
		orgs = append(orgs, MirroredOrg{ID: id, Status: "active", Revision: 1, Enabled: true, Quotas: `{}`})
		due = append(due, StorageDemand{Org: id, WantBytes: 1000})
	}
	if err := s.ApplyOrgs(ctx, "org-staff", orgs, 2); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int64
	counted := sql.OpenDB(countingConnector{d: s.db.Driver(), dsn: path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)", n: &n})
	counted.SetMaxOpenConns(1)
	defer counted.Close()
	orig := s.db
	s.db = counted
	defer func() { s.db = orig }()

	statements := func(f func() error) int64 {
		t.Helper()
		n.Store(0)
		if err := f(); err != nil {
			t.Fatal(err)
		}
		return n.Load()
	}
	var begun []StorageBegun
	begin := func(due []StorageDemand) func() error {
		return func() error {
			var err error
			begun, err = s.BeginStorageReports(ctx, due)
			for _, b := range begun {
				if err == nil && (b.Err != nil || b.Report.Seq != 1) {
					err = fmt.Errorf("org %s: %+v %v", b.Report.Org, b.Report, b.Err)
				}
			}
			return err
		}
	}
	apply := func() error {
		var grants []StorageGrant
		for _, b := range begun {
			grants = append(grants, StorageGrant{Org: b.Report.Org, Seq: b.Report.Seq, Ceiling: b.Report.UsedBytes + 1000, TTL: StorageGrantTTL})
		}
		return s.ApplyStorageGrants(ctx, grants)
	}
	oneBegin := statements(begin(due[:1]))
	oneApply := statements(apply)
	chunksBegin := statements(begin(due[1:]))
	chunksApply := statements(apply)
	if oneBegin == 0 || chunksBegin != 2*oneBegin || chunksApply != 2*oneApply {
		t.Fatalf("statements: report %d for one org, %d for two chunks; grant %d for one org, %d for two chunks", oneBegin, chunksBegin, oneApply, chunksApply)
	}
	var applied int
	if err := orig.QueryRowContext(ctx, `SELECT COUNT(*) FROM orgs WHERE pool_applied_seq = 1 AND NOT pool_inflight`).Scan(&applied); err != nil || applied != len(due) {
		t.Fatalf("%d grants applied, want %d (%v)", applied, len(due), err)
	}
}

func TestAdvanceAllStorageSequences(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		poolGrant(t, s, 1000)
		const far = int64(1) << 52
		for _, org := range []OrgID{"org-ahead", "org-fenced", "org-staff"} {
			poolSQL(t, s, `INSERT INTO orgs (id,status) VALUES (?,'active')`, org)
			poolSQL(t, s, `INSERT INTO org_usage_buckets (org_id,bucket,bytes) VALUES (?,0,0)`, org)
		}
		poolSQL(t, s, `UPDATE orgs SET pool_seq=? WHERE id='org-ahead'`, far)
		poolSQL(t, s, `UPDATE orgs SET pool_seq=3,pool_inflight=TRUE,pool_stale_seq=? WHERE id='org-fenced'`, far+5)
		if err := s.Settings().SetSetting(ctx, StaffOrgSetting, "org-staff"); err != nil {
			t.Fatal(err)
		}

		before := time.Now().UnixMilli()
		n, err := s.AdvanceAllStorageSequences(ctx)
		if err != nil || n != 3 {
			t.Fatalf("advanced %d orgs: %v", n, err)
		}
		if err := w.put(s, "alice", "one", 100); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("the old grant is still spent: %v", err)
		}
		next := map[OrgID]int64{}
		for _, org := range []OrgID{"org-a", "org-ahead", "org-fenced"} {
			r, err := s.BeginStorageReport(ctx, org, 1000)
			if err != nil {
				t.Fatalf("%s: %v", org, err)
			}
			next[org] = r.Seq
		}
		if next["org-ahead"] != far+1 || next["org-fenced"] != far+6 {
			t.Errorf("an org's own larger number is not kept: %v", next)
		}
		if a := next["org-a"]; a < before-1000 || a > time.Now().UnixMilli()+1000 {
			t.Errorf("org-a reports as %d, want about %d", a, before)
		}
		for _, org := range []OrgID{DefaultOrg, "org-staff"} {
			var seq int64
			if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT pool_seq FROM orgs WHERE id=?`), org).Scan(&seq); err != nil || seq != 0 {
				t.Errorf("%s, which has no pool: %d %v", org, seq, err)
			}
		}
		records, _, err := s.Audit().ListAuditRecords(ctx, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		audited := 0
		for _, a := range records {
			if a.Action == "platform.storage_sequence_advanced" {
				audited++
			}
		}
		if audited != 3 {
			t.Errorf("%d orgs audited, want 3", audited)
		}

		if err := s.Settings().SetSetting(ctx, TenancySetting, "single"); err != nil {
			t.Fatal(err)
		}
		if n, err := s.AdvanceAllStorageSequences(ctx); err != nil || n != 0 {
			t.Errorf("single mode: %d orgs, %v", n, err)
		}
	})
}

// The largest subscribed calendar a hosted server takes fits in the room one renewal brings, with 15 MiB
// to spare for what the org writes meanwhile. Above that it could be refused as full every time.
func TestTheLargestSubscriptionFitsAfterARenewal(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		w := poolWorld(t, s)
		poolGrant(t, s, 1000)
		if err := w.put(s, "alice", "one", 1000); err != nil {
			t.Fatal(err)
		}
		f := &Calendar{ID: "cal_feed", OwnerKind: "user", OwnerID: "usr_bob", Slug: "feed", Name: "F"}
		if err := s.Calendars().CreateSubscribedCalendar(ctx, f, &Subscription{URLSealed: "x", URLHost: "example.net"}, 0, 0); err != nil {
			t.Fatal(err)
		}
		refresh := func() error {
			var objs []*CalendarObject
			for i := range MaxSealedSubscription >> 20 {
				objs = append(objs, object("", fmt.Sprint("f", i), 1<<20))
			}
			return s.Calendars().ReplaceSubscriptionObjects(ctx, f.OwnerID, f.ID, objs, OwnerLimits{}, "", nil)
		}
		if err := refresh(); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("a full grant: %v, want it refused", err)
		}
		due, err := s.StorageReportOrgs(ctx, false)
		if err != nil || len(due) != 1 {
			t.Fatalf("due reports: %+v %v", due, err)
		}
		r, err := s.BeginStorageReport(ctx, due[0].Org, due[0].WantBytes)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyStorageGrant(ctx, due[0].Org, r.Seq, r.UsedBytes+r.WantBytes, StorageGrantTTL); err != nil {
			t.Fatal(err)
		}
		for i := range 15 {
			if _, err := s.Calendars().PutObject(ctx, object(w.cal["alice"], fmt.Sprint("more", i), 1<<20-4096), "", false, OwnerLimits{}); err != nil {
				t.Fatal(err)
			}
		}
		if err := refresh(); err != nil {
			t.Fatalf("after the renewal: %v", err)
		}
	})
}
