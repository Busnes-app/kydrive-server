package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/Busnes-app/kydrive-server/internal/store"
)

// releaseFiles lets the hourly clean-up delete the files that no row names again, after a restore
// held it (drive.ErrFilesHeld). It can run beside servers.
func releaseFiles(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("release-file-clean-up", flag.ContinueOnError)
	fs.SetOutput(stderr)
	restore := fs.String("restore-id", "", "the restore that holds the clean-up, as fence-restored-database was given it")
	reason := fs.String("reason", "", "why these files are not needed, for the activity log")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || strings.TrimSpace(*restore) == "" || strings.TrimSpace(*reason) == "" {
		return errors.New("release-file-clean-up needs -restore-id and -reason, and nothing else")
	}
	_, st, err := openExisting(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	return releaseFilesOn(ctx, st, *restore, *reason, stdout)
}

func releaseFilesOn(ctx context.Context, st store.Store, restore, reason string, stdout io.Writer) error {
	if err := st.Drive().ReleaseFiles(ctx, restore, reason); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "Released. Within an hour a server deletes the files that the database does not name.")
	return nil
}
