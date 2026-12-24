package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// runRemoveGroupCalendars reports the group calendars an earlier version made on a multi-tenant
// server, and with -confirm deletes the empty ones.
func runRemoveGroupCalendars(args []string) error {
	fs := flag.NewFlagSet("remove-group-calendars", flag.ContinueOnError)
	confirm := fs.Bool("confirm", false, "delete the empty ones; without it nothing is changed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New("usage: kycalendar remove-group-calendars [-confirm]")
	}
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer st.Close()
	return removeGroupCalendars(ctx, st, *confirm, os.Stdout)
}

// removeGroupCalendars prints IDs and counts, never a name.
func removeGroupCalendars(ctx context.Context, st store.Store, confirm bool, out io.Writer) error {
	ten, err := st.Tenancy(ctx)
	if err != nil {
		return err
	}
	if !ten.Multi {
		return errors.New("a single-tenant server keeps its group calendars; nothing to remove")
	}
	cals, err := st.ListGroupCalendars(ctx, ten.Staff)
	if err != nil {
		return err
	}
	removable, deleted, kept := 0, 0, 0
	for _, c := range cals {
		if !c.Removable() {
			kept++
			fmt.Fprintf(out, "kept       org=%s calendar=%s %s\n", c.Org, c.ID, keptFor(c))
			continue
		}
		removable++
		if !confirm {
			fmt.Fprintf(out, "removable  org=%s calendar=%s\n", c.Org, c.ID)
			continue
		}
		ok, err := st.DeleteEmptyGroupCalendar(ctx, ten.Staff, c.ID)
		if err != nil {
			return fmt.Errorf("calendar %s: %w (%d deleted; run it again)", c.ID, err, deleted)
		}
		if !ok {
			kept++
			fmt.Fprintf(out, "kept       org=%s calendar=%s changed since it was listed\n", c.Org, c.ID)
			continue
		}
		deleted++
		fmt.Fprintf(out, "deleted    org=%s calendar=%s\n", c.Org, c.ID)
	}
	if !confirm {
		fmt.Fprintf(out, "%d group calendars: %d removable, %d kept. Nothing was changed; -confirm deletes the removable ones.\n", len(cals), removable, kept)
		return nil
	}
	fmt.Fprintf(out, "%d group calendars: %d deleted, %d kept.\n", len(cals), deleted, kept)
	return nil
}

func keptFor(c store.GroupCalendar) string {
	var why []string
	if c.Staff {
		why = append(why, "not a customer organization")
	}
	if c.Events > 0 {
		why = append(why, fmt.Sprintf("events=%d", c.Events))
	}
	if c.Sealed {
		why = append(why, "sealed name")
	}
	if c.Keyed {
		why = append(why, "has a key")
	}
	return strings.Join(why, ", ")
}
