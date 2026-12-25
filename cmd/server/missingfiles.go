package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
)

// lookupsAtOnce is how many objects missing-files asks for side by side.
const lookupsAtOnce = 32

// missingFiles lists everything the database says is stored and whose bytes are not there, or not all
// there, and counts what is stored and not in the database. It only reads, opens the database
// without migrating it, and is safe beside a running server.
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
	files, err := storedFiles(cfg)
	if err != nil {
		return err
	}
	line := func(s drive.Stored) string {
		age := "current"
		if !s.Current {
			age = "older"
		}
		return fmt.Sprintf("%s\t%s\trevision=%d\t%s\torg=%s\tsaved=%s\tobject=%s", s.Kind, s.ID, s.Revision, age, s.Org, s.Saved, files.where(s))
	}
	missing, damaged, unchecked := 0, 0, 0
	checked, err := drive.FindMissing(ctx, db, pg, time.Second/time.Duration(*rate), lookupsAtOnce, files.size,
		func(s drive.Stored, disk int64) {
			if disk == drive.NotStored {
				missing++
				fmt.Fprintln(stdout, "missing\t"+line(s))
				return
			}
			damaged++
			fmt.Fprintf(stdout, "wrong size\t%s\tbytes=%d\n", line(s), disk)
		},
		func(s drive.Stored, err error) {
			unchecked++
			fmt.Fprintf(stderr, "not checked\t%s\t%s\n", line(s), qmark.LogText(err))
		})
	fmt.Fprintf(stdout, "checked %d, missing %d, wrong size %d, not checked %d\n", checked, missing, damaged, unchecked)
	if err != nil {
		return fmt.Errorf("stopped early: %s", qmark.LogText(err))
	}
	if err := unnamedFiles(ctx, db, files, cfg.Database.StaffOrg, stdout); err != nil {
		return fmt.Errorf("the files that the database does not name could not be counted: %s", qmark.LogText(err))
	}
	if unchecked > 0 {
		return errors.New("some could not be checked; run it again")
	}
	return nil
}

// unnamedFiles counts, per organisation, the stored files that no row of the database names. A young
// one may belong to an upload that is still running (drive.OrphanGrace, as the hourly clean-up).
func unnamedFiles(ctx context.Context, db *sql.DB, files fileStorage, staff string, out io.Writer) error {
	type file struct {
		org, blob string
		size      int64
		modified  time.Time
	}
	type total struct {
		files, bytes int64
		newest       time.Time
	}
	orgs := map[string]*total{}
	young, stored := 0, 0
	recent := time.Now().Add(-drive.OrphanGrace())
	batch := make([]file, 0, 500)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		names := make([]string, len(batch))
		for i, f := range batch {
			names[i] = f.blob
		}
		var named map[string]bool
		if err := qmark.Retry(ctx, func() (err error) { named, err = drive.NamedBlobs(ctx, db, names); return err }); err != nil {
			return err
		}
		for _, f := range batch {
			switch {
			case named[f.blob]:
			case f.modified.After(recent):
				young++
			default:
				t := orgs[f.org]
				if t == nil {
					t = &total{}
					orgs[f.org] = t
				}
				t.files++
				t.bytes += f.size
				if f.modified.After(t.newest) {
					t.newest = f.modified
				}
			}
		}
		batch = batch[:0]
		return nil
	}
	var staffHome string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT home_region FROM drive_orgs WHERE id=?),'')`, staff).Scan(&staffHome); err != nil {
		return err
	}
	err := files.each(ctx, staffHome, func(org, blob string, size int64, modified time.Time) error {
		if _, err := drive.BlobPath("", blob); err != nil {
			return nil // a draft
		}
		stored++
		if batch = append(batch, file{org, blob, size, modified}); len(batch) == cap(batch) {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	if err != nil {
		return err
	}
	var all total
	for _, org := range slices.Sorted(maps.Keys(orgs)) {
		t := orgs[org]
		all.files += t.files
		all.bytes += t.bytes
		if org == "" { // single-tenant: the line below says it all
			continue
		}
		var known bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_orgs WHERE id=?)`, org).Scan(&known); err != nil {
			return err
		}
		unknown := ""
		if !known {
			unknown = "\tthe database does not know this organisation"
		}
		fmt.Fprintf(out, "not in the database\torg=%s\tfiles=%d\tbytes=%d\tnewest=%s%s\n", org, t.files, t.bytes, t.newest.UTC().Format(time.RFC3339), unknown)
	}
	fmt.Fprintf(out, "stored %d, not in the database %d (%d bytes), too new to say %d\n", stored, all.files, all.bytes, young)
	return nil
}

// openUnmigrated opens cfg's database as it is, on one connection; SQLite read-only.
func openUnmigrated(cfg *config.Config) (*sql.DB, error) { return openAsItIs(cfg, "ro") }

// openAsItIs opens the database without a store, which would migrate it. mode is SQLite's.
func openAsItIs(cfg *config.Config, mode string) (db *sql.DB, err error) {
	if cfg.Database.Driver != "sqlite" {
		db, err = qmark.Open(cfg.Database.DSN)
	} else {
		db, err = sql.Open("sqlite", (&url.URL{Scheme: "file", Path: cfg.Database.SQLitePath(), RawQuery: "mode=" + mode + "&_pragma=busy_timeout(5000)"}).String())
	}
	if err != nil {
		return nil, errors.New("cannot open the database") // its error can quote the DSN
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// openReadOnly is openUnmigrated with sessions that cannot write, one opened anew included.
func openReadOnly(cfg *config.Config) (*sql.DB, error) {
	if cfg.Database.Driver == "sqlite" {
		return openUnmigrated(cfg)
	}
	db, err := qmark.OpenReadOnly(cfg.Database.DSN)
	if err != nil {
		return nil, errors.New("cannot open the database") // its error can quote the DSN
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// fileStorage is where cfg's server keeps its files.
type fileStorage struct {
	// size is drive.FindMissing's question.
	size func(context.Context, drive.Stored) (int64, error)
	// where names a file's place.
	where func(drive.Stored) string
	// each calls fn for every stored file of this server. staffHome is the staff organisation's cell,
	// which this server need not serve to others.
	each func(ctx context.Context, staffHome string, fn eachFile) error
}

type eachFile func(org, blob string, size int64, modified time.Time) error

func storedFiles(cfg *config.Config) (fileStorage, error) {
	if !cfg.ObjectStorage.Configured() {
		where := func(s drive.Stored) string { return "blobs/" + s.Blob }
		return fileStorage{func(_ context.Context, s drive.Stored) (int64, error) {
			info, err := os.Stat(filepath.Join(cfg.Database.DataDir, where(s)))
			if err != nil {
				return 0, err
			}
			return info.Size(), nil
		}, where, func(_ context.Context, _ string, fn eachFile) error {
			entries, err := os.ReadDir(filepath.Join(cfg.Database.DataDir, "blobs"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			for _, e := range entries {
				info, err := e.Info()
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err == nil {
					err = fn("", e.Name(), info.Size(), info.ModTime())
				}
				if err != nil {
					return err
				}
			}
			return nil
		}}, nil
	}
	bucket, err := objects.NewBucket(cfg.ObjectStorage.S3(), os.TempDir()) // writes nothing
	if err != nil {
		return fileStorage{}, err
	}
	key := func(s drive.Stored) string { return fmt.Sprintf("cells/%s/orgs/%s/blobs/%s", s.Home, s.Org, s.Blob) }
	return fileStorage{func(ctx context.Context, s drive.Stored) (int64, error) { return bucket.Size(ctx, key(s)) },
		func(s drive.Stored) string { return cfg.ObjectStorage.S3().Prefix + "/" + key(s) },
		func(ctx context.Context, staffHome string, fn eachFile) error {
			var prefixes []string
			for _, cell := range cfg.Database.Cells {
				prefixes = append(prefixes, "cells/"+cell+"/orgs/")
			}
			if staffHome != "" && !slices.Contains(cfg.Database.Cells, staffHome) {
				prefixes = append(prefixes, "cells/"+staffHome+"/orgs/"+cfg.Database.StaffOrg+"/")
			}
			for _, prefix := range prefixes {
				if err := bucket.Sizes(ctx, prefix, func(key string, size int64, modified time.Time) error {
					part := strings.Split(key, "/") // cells/<cell>/orgs/<org>/blobs/<blob>
					if len(part) != 6 || part[4] != "blobs" {
						return nil // of an upload that is not finished
					}
					return fn(part[3], part[5], size, modified)
				}); err != nil {
					return err
				}
			}
			return nil
		}}, nil
}
