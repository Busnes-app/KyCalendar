package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/Busnes-app/kycalendar/internal/api"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// runPurgeOrg deletes a stale org's data after staff confirmed in KyIdentity that the org is
// gone (tenancy spec, Lifecycle, Restore). A poll never purges an org on absence alone.
func runPurgeOrg(args []string) error {
	fs := flag.NewFlagSet("purge-org", flag.ContinueOnError)
	org := fs.String("org", "", "ID of the stale or deleted org to purge (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org == "" || fs.NArg() > 0 {
		return errors.New("usage: kycalendar purge-org -org <id>")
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
	if err := loadInstallerConfiguration(ctx, cfg, st); err != nil {
		return err
	}
	srv := api.NewServer(cfg, st)
	defer srv.StopDetached()
	phonesErase, err := purgeOrg(ctx, st, store.OrgID(*org), srv.ConfirmDeletion, srv.ResolveKyMessagesOnce, srv.PurgeDeletedOrg)
	if err != nil {
		return err
	}
	log.Printf("✓ org %s purged; its row stays as a tombstone. %s", *org, purgedPhones(phonesErase))
	return nil
}

// purgedPhones says what the purged org's phones hear from now on.
func purgedPhones(erase bool) string {
	if erase {
		return "KyIdentity reported it deleted, so its people's phones are told to erase their copy"
	}
	return "KyIdentity has not reported it deleted, so its people's phones are only signed out and keep their copy"
}

// purgeOrg tombstones org if it is stale or deleted and confirm agrees, then closes its video meetings and purges
// it through the same api.PurgeDeletedOrg path the scheduled org-purge worker uses.
// Multi-tenant installs only. phonesErase is read once the purge is over: KyIdentity may report the
// org deleted while it runs, and the worker may finish it first.
func purgeOrg(ctx context.Context, st store.Store, org store.OrgID, confirm func(context.Context, store.OrgID) error, resolve func(context.Context), purge func(context.Context, store.OrgID) error) (phonesErase bool, err error) {
	ten, err := st.Tenancy(ctx)
	if err != nil {
		return false, err
	}
	if !ten.Multi {
		return false, errors.New("a single-tenant install has one org; nothing to purge")
	}
	if err := confirm(ctx, org); err != nil {
		return false, err
	}
	if err := st.TombstoneOrg(ctx, ten.Staff, org); err != nil {
		return false, err
	}
	if resolve != nil {
		unclosed, err := st.Calendars().UnclosedOrgMeetings(ctx, org)
		if err != nil {
			return false, err
		}
		if len(unclosed) > 0 {
			resolveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			resolve(resolveCtx)
			cancel()
		}
	}
	if err := purge(ctx, org); err != nil {
		return false, err
	}
	if phonesErase, err = st.PurgedPhonesErase(ctx, org); err != nil {
		return false, fmt.Errorf("org %s is purged, but what its people's phones are told could not be read, run the command again: %w", org, err)
	}
	return phonesErase, nil
}
