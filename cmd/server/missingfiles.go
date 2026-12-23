package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
)

// missingFiles lists everything the database says is stored and whose bytes are not there. It
// only reads, opens the database without migrating it, and is safe beside a running server.
func missingFiles(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("missing-files", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rate := fs.Int("rate", 20, "most objects to look up per second, 1 to 1000")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *rate < 1 || *rate > 1000 {
		return errors.New("missing-files takes only -rate, 1 to 1000")
	}
	cfg, err := config.LoadExisting()
	if err != nil {
		return err
	}
	pg := cfg.Database.Driver != "sqlite"
	db, err := openUnmigrated(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	has, where, err := storedLookup(cfg)
	if err != nil {
		return err
	}
	line := func(s drive.Stored) string {
		age := "current"
		if !s.Current {
			age = "older"
		}
		return fmt.Sprintf("%s\t%s\trevision=%d\t%s\torg=%s\tsaved=%s\tobject=%s", s.Kind, s.ID, s.Revision, age, s.Org, s.Saved, where(s))
	}
	missing, unchecked := 0, 0
	checked, err := drive.FindMissing(ctx, db, pg, time.Second/time.Duration(*rate), has,
		func(s drive.Stored) { missing++; fmt.Fprintln(stdout, "missing\t"+line(s)) },
		func(s drive.Stored, err error) {
			unchecked++
			fmt.Fprintf(stderr, "not checked\t%s\t%s\n", line(s), qmark.LogText(err))
		})
	fmt.Fprintf(stdout, "checked %d, missing %d, not checked %d\n", checked, missing, unchecked)
	if err != nil {
		return fmt.Errorf("stopped early: %s", qmark.LogText(err))
	}
	if unchecked > 0 {
		return errors.New("some could not be checked; run it again")
	}
	return nil
}

// openUnmigrated opens cfg's database as it is, on one connection; SQLite read-only.
func openUnmigrated(cfg *config.Config) (db *sql.DB, err error) {
	if cfg.Database.Driver != "sqlite" {
		db, err = qmark.Open(cfg.Database.DSN)
	} else {
		db, err = sql.Open("sqlite", (&url.URL{Scheme: "file", Path: cfg.Database.SQLitePath(), RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}).String())
	}
	if err != nil {
		return nil, errors.New("cannot open the database") // its error can quote the DSN
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// openReadOnly is openUnmigrated on a session that cannot write.
func openReadOnly(ctx context.Context, cfg *config.Config) (*sql.DB, error) {
	db, err := openUnmigrated(cfg)
	if err != nil || cfg.Database.Driver == "sqlite" {
		return db, err
	}
	db.SetConnMaxLifetime(0) // the one connection stays, and with it the setting
	db.SetConnMaxIdleTime(0)
	if _, err := db.ExecContext(ctx, `SET default_transaction_read_only=on`); err != nil {
		return nil, errors.Join(errors.New("cannot open the database: "+qmark.LogText(err)), db.Close())
	}
	return db, nil
}

// storedLookup looks one object up where cfg's server keeps it, and names that place.
func storedLookup(cfg *config.Config) (has func(context.Context, drive.Stored) (bool, error), where func(drive.Stored) string, err error) {
	if !cfg.ObjectStorage.Configured() {
		where = func(s drive.Stored) string { return "blobs/" + s.Blob }
		return func(_ context.Context, s drive.Stored) (bool, error) {
			_, err := os.Stat(filepath.Join(cfg.Database.DataDir, where(s)))
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return err == nil, err
		}, where, nil
	}
	bucket, err := objects.NewBucket(cfg.ObjectStorage.S3(), os.TempDir()) // writes nothing
	if err != nil {
		return nil, nil, err
	}
	key := func(s drive.Stored) string { return fmt.Sprintf("cells/%s/orgs/%s/blobs/%s", s.Home, s.Org, s.Blob) }
	where = func(s drive.Stored) string { return cfg.ObjectStorage.S3().Prefix + "/" + key(s) }
	return func(ctx context.Context, s drive.Stored) (bool, error) { return bucket.Has(ctx, key(s)) }, where, nil
}
