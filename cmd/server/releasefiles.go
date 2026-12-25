package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// errNotReleased is the report's end, as errNotFenced is the fence's.
var errNotReleased = errors.New("report only; nothing was changed")

type releaseRequest struct{ confirm, restore, reason string }

// releaseFiles lets the hourly clean-up delete the files that no row names again, after a restore
// held it (drive.ErrFilesHeld). It can run beside servers. Without -confirm it only reports.
func releaseFiles(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var in releaseRequest
	fs := flag.NewFlagSet("release-file-clean-up", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&in.confirm, "confirm", "", "the cells this database serves (KY_CELLS); without it, only report")
	fs.StringVar(&in.restore, "restore-id", "", "with -confirm: the restore that holds the clean-up, as fence-restored-database was given it")
	fs.StringVar(&in.reason, "reason", "", "with -confirm: why these files are not needed, for the activity log")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || in.confirm == "" && (in.restore != "" || in.reason != "") {
		return errors.New("release-file-clean-up takes no arguments, or -confirm with -restore-id and -reason")
	}
	if in.confirm != "" && (strings.TrimSpace(in.restore) == "" || strings.TrimSpace(in.reason) == "") {
		return errors.New("-confirm needs -restore-id and -reason")
	}
	cfg, err := config.LoadExisting()
	if err != nil {
		return err
	}
	return releaseFilesOn(ctx, cfg, in, stdout)
}

func releaseFilesOn(ctx context.Context, cfg *config.Config, in releaseRequest, out io.Writer) error {
	if cfg.Database.Tenancy != drive.TenancyMulti {
		return errors.New("only for a multi-tenant database; no other restore holds the clean-up")
	}
	db, err := openAsItIs(cfg, "rw")
	if err != nil {
		return err
	}
	defer db.Close()
	h, err := drive.ReadHeldFiles(ctx, db)
	if err != nil {
		return err
	}
	served := cmp.Or(strings.Join(h.Cells, ","), "no cell")
	fmt.Fprintf(out, "Cells: %s\n", served)
	if h.Held {
		fmt.Fprintf(out, "Clean-up of files held since the restore: %s\n", h.Restore)
	}
	if h.Fence != nil {
		fmt.Fprintf(out, "Last fenced: %s, for %s\n", h.Fence.At.Format(time.RFC3339), h.Fence.Restore)
	}
	if in.confirm == "" {
		if err := h.Refusal(h.Restore); err != nil {
			return err
		}
		return errNotReleased
	}
	cells := slices.Clone(cfg.Database.Cells)
	slices.Sort(cells)
	if in.confirm != strings.Join(cells, ",") {
		return fmt.Errorf("-confirm %s: this configuration serves %s", in.confirm, cmp.Or(strings.Join(cells, ","), "no cell"))
	}
	if !slices.Equal(h.Cells, cells) {
		return fmt.Errorf("the database served %s, this configuration %s: is it the right one?", served, in.confirm)
	}
	if err := drive.ReleaseFiles(ctx, db, in.restore, in.reason); err != nil {
		return err
	}
	fmt.Fprintln(out, "Released. Within an hour a server deletes the files that the database does not name.")
	return nil
}
