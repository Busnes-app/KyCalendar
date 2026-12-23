package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"

	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// runAdvanceStorageSequence is the explicit restore recovery required by KyIdentity's
// storage contract. Pollers never adopt a remotely returned sequence automatically.
func runAdvanceStorageSequence(args []string) error {
	fs := flag.NewFlagSet("advance-storage-sequence", flag.ContinueOnError)
	org := fs.String("org", "", "customer org ID (with -past)")
	past := fs.Int64("past", -1, "KyIdentity's latest reported sequence (with -org)")
	all := fs.Bool("all", false, "every customer org, past the current time in milliseconds; stop every old replica first")
	if err := fs.Parse(args); err != nil {
		return err
	}
	one := *org != "" && *past >= 0 && *past != math.MaxInt64
	if *all && (*org != "" || *past != -1) || !*all && !one || fs.NArg() != 0 {
		return errors.New("usage: kycalendar advance-storage-sequence -org <id> -past <remote-sequence>\n   or: kycalendar advance-storage-sequence -all   (after a restore, with every old replica stopped)")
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
	if *all {
		n, err := st.AdvanceAllStorageSequences(ctx)
		if err != nil {
			return fmt.Errorf("%w (%d organizations done; run it again)", err, n)
		}
		if n == 0 {
			return errors.New("this database has no customer organization; is it the restored one?")
		}
		fmt.Printf("Storage sequences of %d organizations advanced; the next successful reports must grant new capacity.\n", n)
		return nil
	}
	if err := st.AdvanceStorageSequence(ctx, store.OrgID(*org), *past); err != nil {
		return err
	}
	fmt.Printf("Storage sequence for %s advanced past %d; the next successful report must grant new capacity.\n", *org, *past)
	return nil
}
