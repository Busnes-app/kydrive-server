package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// storageSeq lists the orgs whose storage reports KyIdentity answered stale (after a restore),
// or, with -org and -past, moves one org's report sequence to past, at least the sequence
// KyIdentity holds, so its next report applies (KyIdentity "After a restore"). -all moves every
// org past any number KyIdentity can hold; no other server may run meanwhile.
func storageSeq(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("storage-seq", flag.ContinueOnError)
	org := fs.String("org", "", "org ID to advance (omit to list stale orgs)")
	past := fs.Int64("past", 0, "new report sequence, at least the one KyIdentity holds")
	all := fs.Bool("all", false, "after a restore, with every server stopped: advance every org")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (*org == "") != (*past == 0) || *all && *org != "" {
		return errors.New("storage-seq takes no arguments, -all, or -org with -past")
	}
	cfg, err := config.LoadExisting()
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.Database, cfg.Security.EncryptionKey)
	if err != nil {
		return err
	}
	defer st.Close()
	return storageSeqOn(ctx, st, *org, *past, *all, stdout)
}

func storageSeqOn(ctx context.Context, st store.Store, org string, past int64, all bool, stdout io.Writer) error {
	d := st.Drive()
	if d == nil || !d.Multi() {
		return errors.New("storage reports exist only on a multi-tenant install")
	}
	if all {
		n, err := d.AdvanceReportSeqs(ctx)
		if err == nil {
			fmt.Fprintf(stdout, "%d orgs report from a new sequence; their grants are asked for again\n", n)
		}
		return err
	}
	if org == "" {
		stale, err := d.StaleReports(ctx)
		for _, r := range stale {
			fmt.Fprintf(stdout, "%s\tsequence %d\tKyIdentity holds %d\n", r.Org, r.Seq, r.Stale)
		}
		return err
	}
	if err := d.AdvanceReportSeq(ctx, org, past); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Org %s reports from sequence %d; its grant is asked for again\n", org, past)
	return nil
}
