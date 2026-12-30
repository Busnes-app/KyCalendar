package main

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/backup"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
	"github.com/Busnes-app/kycalendar/internal/testdb"
	"github.com/Busnes-app/kycalendar/internal/worker"
)

// A multi-tenant server with a stored pairing and a stored schedule runs past the scheduled
// time, and nothing is deposited. The single-tenant server on the same rows deposits: the stored
// schedule wins over an interval configured as 0.
func TestMultiTenantIgnoresAStoredPairingAndSchedule(t *testing.T) {
	for _, multi := range []bool{false, true} {
		cfg := serverConfig(t, testdb.Config(t))
		st := openStore(t, cfg)
		pairedBackup(t, cfg, st)
		cfg.Backup.DepositInterval = 0
		settings := backup.Settings(context.Background(), st.Settings())
		if err := recoveryclient.SetInterval(settings, 3600); err != nil {
			t.Fatal(err)
		}
		if err := settings.Set("backup_last_attempt", time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		cfg.Tenancy.Multi = multi
		deposits := new(atomic.Int32)
		jobs := scheduledJobs(cfg, st, &api.Server{}, countingDepositor{deposits}, 10*time.Millisecond)
		there := slices.ContainsFunc(jobs, func(j worker.Job) bool { return j.Name == "backup" })
		if there == multi {
			t.Errorf("multi=%t: the backup job is there: %t", multi, there)
		}
		// Many ticks past the due time for the one, up to the first deposit for the other.
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go backupLoop(ctx, cfg, st, countingDepositor{deposits}, 10*time.Millisecond, done)
		wait := 60 * time.Second
		if multi {
			wait = 2 * time.Second
		}
		for end := time.Now().Add(wait); deposits.Load() == 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		}
		cancel()
		<-done
		if got := deposits.Load(); (got == 0) != multi {
			t.Errorf("multi=%t: %d deposits", multi, got)
		}
	}
}

// The start of a multi-tenant server leaves a stored recovery key alone: no recovery.pub is made from it.
func TestMultiTenantStartIgnoresAStoredRecoveryKey(t *testing.T) {
	requirePostgres(t)
	t.Setenv("KY_ADMIN_PASSWORD", adminPassword)
	cfg := multiConfig(t, testdb.Config(t))
	st := openStore(t, cfg)
	cfg.Tenancy.Multi = false // the pairing is older than the refusal
	pairedBackup(t, cfg, st)
	cfg.Tenancy.Multi = true
	path := recoveryclient.RecoveryKeyPath(cfg.Database.DataDir)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := prepareStart(t.Context(), cfg, st); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the start wrote recovery.pub: %v", err)
	}
}

// Every one-shot backup command ends with the refusal on a multi-tenant server's database.
func TestMultiTenantRefusesTheBackupCommands(t *testing.T) {
	if command := os.Getenv("KY_TEST_BACKUP_COMMAND"); command != "" {
		os.Args = []string{"kycalendar", command}
		main()
		os.Exit(0)
	}
	dir := t.TempDir()
	t.Setenv("KY_DATA_DIR", dir)
	t.Setenv("KY_DB_DRIVER", "sqlite")
	t.Setenv("KY_APP_URL", "https://calendar.example")
	cfg, err := config.LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	pairedBackup(t, cfg, st)
	if err := st.Settings().SetSetting(t.Context(), store.TenancySetting, "multi"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"deposit", "export-capsule", "backup-drill"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMultiTenantRefusesTheBackupCommands$")
		cmd.Env, cmd.Dir = append(os.Environ(), "KY_TEST_BACKUP_COMMAND="+command), t.TempDir()
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), backup.ErrHosted.Error()) {
			t.Errorf("%s: %v\n%s", command, err, out)
		}
		if left, _ := os.ReadDir(cmd.Dir); len(left) != 0 {
			t.Errorf("%s left %v", command, left)
		}
	}
	if st, err = store.Open(t.Context(), cfg.Database); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Settings().GetSetting(t.Context(), "backup_last_run"); err == nil {
		t.Error("a refused command recorded a run")
	}
}
