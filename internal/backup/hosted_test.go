package backup_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/kycalendar/internal/backup"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// noStore stands in for the store of a single-tenant payload test that reads its SQLite file directly.
type noStore struct{ store.Store }

func (noStore) Tenancy(context.Context) (store.Tenancy, error) { return store.Tenancy{}, nil }

// A multi-tenant server pins no key and makes no capsule of its database, whichever says it is one: its
// configuration, or the mode its database records. A stored pairing and a schedule that is due
// change nothing, and the refused run leaves no stamp. The single-tenant run is the control.
func TestMultiTenantRefusesEveryCapsule(t *testing.T) {
	for name, c := range map[string]struct {
		multi bool
		set   func(*testing.T, *config.Config, store.Store)
	}{
		"single-tenant": {false, func(*testing.T, *config.Config, store.Store) {}},
		"configured":    {true, func(_ *testing.T, cfg *config.Config, _ store.Store) { cfg.Tenancy.Multi = true }},
		"recorded": {true, func(t *testing.T, _ *config.Config, st store.Store) {
			if err := st.Settings().SetSetting(t.Context(), store.TenancySetting, "multi"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, st, rc, _ := pairedInstance(t)
			ctx := context.Background()
			settings := backup.Settings(ctx, st.Settings())
			if err := recoveryclient.SetInterval(settings, 3600); err != nil {
				t.Fatal(err)
			}
			const attempt = "backup_last_attempt"
			long := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
			if err := settings.Set(attempt, long); err != nil {
				t.Fatal(err)
			}
			if !dueNow(t, cfg, st) {
				t.Fatal("the stored schedule is not due")
			}
			c.set(t, cfg, st)
			dep := &storingDepositor{}
			_, err := backup.Run(ctx, cfg, rc, st, dep)
			_, collectErr := backup.Collect(ctx, cfg, st, "test")
			stamp, stampErr := settings.Get(attempt)
			if stampErr != nil {
				t.Fatal(stampErr)
			}
			copies, readErr := os.ReadDir(cfg.Backup.Dir)
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				t.Fatal(readErr)
			}
			if !c.multi {
				if err != nil || collectErr != nil || dep.deposits != 1 || stamp == long || len(copies) != 1 {
					t.Fatalf("run: %v, collect: %v, %d deposits, stamp %q, %d copies", err, collectErr, dep.deposits, stamp, len(copies))
				}
				return
			}
			pinErr := backup.PinRecoveryKey(ctx, cfg, st, newKey(t, 2, 3))
			if !errors.Is(pinErr, backup.ErrHosted) {
				t.Errorf("pin: %v, want ErrHosted", pinErr)
			}
			if !errors.Is(err, backup.ErrHosted) || !errors.Is(collectErr, backup.ErrHosted) {
				t.Fatalf("run: %v, collect: %v, want ErrHosted", err, collectErr)
			}
			if dep.deposits != 0 || stamp != long || len(copies) != 0 {
				t.Fatalf("%d deposits, stamp %q, %d copies after a refusal", dep.deposits, stamp, len(copies))
			}
		})
	}
}
