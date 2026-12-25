package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/kycalendar/internal/backup"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// restoreMarks is where the marks are kept (backup.NewRestoreMarks); tests change it.
var restoreMarks = func(objects config.ObjectStorageConfig) (store.RestoreMarks, error) {
	return backup.NewRestoreMarks(objects)
}

// openDatabase opens the configured database. In multi-tenant mode it refuses one that was restored and
// not fenced (store.OpenGuarded).
func openDatabase(ctx context.Context, cfg *config.Config) (store.Store, error) {
	if !cfg.Tenancy.Multi {
		return store.Open(ctx, cfg.Database)
	}
	marks, err := restoreMarks(cfg.ObjectStorage)
	if err != nil {
		return nil, err
	}
	return store.OpenGuarded(ctx, cfg.Database, marks, cfg.Tenancy.Cells[0])
}

const fenceUsage = `usage: kycalendar fence-restored-database
   or: kycalendar fence-restored-database -confirm <cells> -restore-id <name> -reason <text>`

// errNotFenced ends a report: a script that only looks must not go on as if it had fenced.
var errNotFenced = errors.New("report only; nothing was changed")

// runFenceRestored makes a multi-tenant database that PostgreSQL's own backup brought back safe to
// serve (store.FenceRestored). Without -confirm it only reports.
func runFenceRestored(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("fence-restored-database", flag.ContinueOnError)
	confirm := fs.String("confirm", "", "the cells this deployment serves, as KY_CELLS lists them; without it nothing is changed")
	restore := fs.String("restore-id", "", "with -confirm: which restore this is, such as the backup's label")
	reason := fs.String("reason", "", "with -confirm: why, for the audit log")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 || *confirm == "" && (*restore != "" || *reason != "") {
		return errors.New(fenceUsage)
	}
	var f *store.RestoredFence
	if *confirm != "" {
		f = &store.RestoredFence{}
		var err error
		if f.Restore, err = store.FenceName(*restore); err != nil {
			return fmt.Errorf("-restore-id: %w", err)
		}
		if f.Reason, err = store.FenceName(*reason); err != nil {
			return fmt.Errorf("-reason: %w", err)
		}
	}
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return err
	}
	return fenceRestored(context.Background(), cfg, *confirm, f, out)
}

// fenceWait is how long the command waits for others to leave the database, fenceLook how often it
// looks: PgBouncer keeps the connections of stopped servers, and its own from this command's sign-in, for a
// while (server_idle_timeout). Tests change them.
var fenceWait, fenceLook = 2 * time.Minute, 2 * time.Second

// fenceRestored reports, and with f fences the database for it.
func fenceRestored(ctx context.Context, cfg *config.Config, confirm string, f *store.RestoredFence, out io.Writer) error {
	if !cfg.Tenancy.Multi {
		return errors.New("only for a multi-tenant install; a self-hosted server restores with: kycalendar restore")
	}
	cells := cfg.Tenancy.Cells
	if f != nil && !sameCells(confirm, cells) {
		return fmt.Errorf("-confirm %s: this configuration serves %s", confirm, strings.Join(cells, ","))
	}
	marks, err := restoreMarks(cfg.ObjectStorage)
	if err != nil {
		return err
	}
	application := "kycalendar-fence-" + crypto.RandomHex(8)
	r, err := store.ReadRestored(ctx, cfg.Database, marks, cells[0], application)
	if err != nil {
		return err
	}
	printRestored(out, r)
	if err := fenceable(cfg, r); err != nil {
		return err
	}
	if f == nil {
		return errNotFenced
	}
	var start time.Time // of the wait; there is one before the schema is brought up to date and one after it
	said := ""
	done, err := store.FenceRestored(ctx, cfg.Database, marks, cells[0], application, *f, func(others string) error {
		if others == "" {
			start = time.Time{}
			return nil
		}
		if start.IsZero() {
			start = time.Now()
		} else if time.Since(start) >= fenceWait {
			return fmt.Errorf("%w: %s. Stop every KyCalendar server and whatever else uses it, then run this again", store.ErrOthersConnected, others)
		}
		if others != said {
			said = others
			fmt.Fprintf(out, "Waiting up to %s for others to leave the database: %s\n", fenceWait, others)
		}
		time.Sleep(fenceLook)
		return nil
	})
	switch {
	case errors.Is(err, store.ErrFenceUsed):
		return fmt.Errorf("%w. If it was restored again since, give this restore a -restore-id of its own. If not, there is nothing to do", err)
	case err != nil:
		return err
	}
	if !done {
		fmt.Fprintf(out, "\nAlready fenced for %s. Nothing was changed.\n", f.Restore)
		return nil
	}
	fmt.Fprint(out, "\nDone. "+fenceDone)
	return nil
}

const fenceDone = `KyCalendar may start on this database now. Everybody signs in again. It serves an organization
once it has read KyIdentity's lists from the start, which takes about a minute.
What the fence can't know, because the backup doesn't: whatever was taken away after the backup is
there again. That is sharing that was stopped, devices and keys that were removed, and deleted events.
Tell the organizations the time of the backup, so that they check these (docs/RESTORE.md).
`

func sameCells(confirm string, cells []string) bool {
	given := strings.Split(confirm, ",")
	for i := range given {
		given[i] = strings.TrimSpace(given[i])
	}
	return slices.Equal(slices.Sorted(slices.Values(given)), slices.Sorted(slices.Values(cells)))
}

func printRestored(out io.Writer, r store.RestoredReport) {
	fmt.Fprintf(out, "Cell: %s\nSchema: %d (this version: %d)\nNewest audit entry: %s\nCustomer organizations: %d\nWould end: %s\n",
		r.Tenancy.Cell, r.Schema, r.Known, r.LastEvent, r.Customers, strings.Join(r.Ends, ", "))
	at := func(mark int64) string {
		if mark == 0 {
			return "none"
		}
		return time.Unix(mark, 0).UTC().Format(time.RFC3339)
	}
	fmt.Fprintf(out, "Restore mark of the database: %s\nRestore mark of the object storage: %s\n", at(r.Mark), at(r.Bucket))
	if r.Missing {
		fmt.Fprintln(out, "The object storage has no mark of this database: it is the wrong bucket or prefix (KYCALENDAR_S3_*), or the mark was deleted. Look at that first. A fence writes a new one.")
	} else if r.Behind() {
		fmt.Fprintln(out, "The database is behind: it was restored, and changes after its mark are missing.")
	} else {
		fmt.Fprintf(out, "The marks don't show a restore. One that went back less than about %s doesn't show.\n", store.RestoreMarkInterval+time.Minute)
	}
	if r.Last != nil {
		fmt.Fprintf(out, "Last fenced: %s, for %s\n", r.Last.At.Format(time.RFC3339), r.Last.Restore)
	}
	if r.Others != "" {
		fmt.Fprintf(out, "Connected: %s\n", r.Others)
	}
}

// fenceable refuses what a server start would refuse too late: the fence deletes the record that a
// wrong key or another deployment is found by.
func fenceable(cfg *config.Config, r store.RestoredReport) error {
	if r.Schema > r.Known {
		return fmt.Errorf("the database has schema %d and this version knows %d: use the version that served it, or a newer one", r.Schema, r.Known)
	}
	ten := cfg.Tenancy
	if !r.Tenancy.Multi || r.Tenancy.Staff != store.OrgID(ten.StaffOrg) || !slices.Contains(ten.Cells, r.Tenancy.Cell) {
		return errors.New("this database belongs to another deployment: its mode, staff organization or cell differ from this configuration")
	}
	if r.ReplicaConfig == "" {
		return nil
	}
	var stored map[string]string
	if err := json.Unmarshal([]byte(r.ReplicaConfig), &stored); err != nil {
		return fmt.Errorf("the database's replica configuration is unreadable: %w", err)
	}
	if slices.Contains(config.DiffFingerprint(stored, config.ReplicaFingerprint(cfg)), config.EncryptionKeyField) {
		return errors.New("KY_ENCRYPTION_KEY differs from the key this database was used with")
	}
	return nil
}

// stopWhenRestored ends the process once st finds that its database was restored: nothing may be
// answered from it, not even the requests under way.
func stopWhenRestored(st store.Store, exit func(int)) {
	<-st.RestoreRefused()
	fmt.Fprintln(os.Stderr, "stopping:", st.RestoreRefusal())
	exit(1)
}
