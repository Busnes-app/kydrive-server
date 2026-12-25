package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// errNotFenced is the report's end: a script that only looks must not go on as if it had fenced.
var errNotFenced = errors.New("report only; nothing was changed")

// bucketSample is how many stored objects the fence looks for: a database whose files are not in
// this bucket is not this cell's.
const bucketSample = 25

// fenceRestored makes a restored hosted database safe to serve, before any server runs on it: it
// ends every sign-in, device, token and link of the backup's time, closes each encrypted folder
// until a member's device has checked it, has KyIdentity's lists read again from the start and
// starts new report numbers, in one transaction. Without -confirm it only reports.
func fenceRestored(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("fence-restored-database", flag.ContinueOnError)
	fs.SetOutput(stderr)
	confirm := fs.String("confirm", "", "the cells this database serves (KY_CELLS); without it, only report")
	restore := fs.String("restore-id", "", "with -confirm: which restore this is, as the label of the backup")
	reason := fs.String("reason", "", "with -confirm: why, for the activity log")
	force := fs.Bool("without-evidence", false, "with -confirm: go on although nothing shows that this database was restored")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *confirm == "" && (*restore != "" || *reason != "" || *force) {
		return errors.New("fence-restored-database takes no arguments, or -confirm with -restore-id and -reason")
	}
	if *confirm != "" && (strings.TrimSpace(*restore) == "" || strings.TrimSpace(*reason) == "") {
		return errors.New("-confirm needs -restore-id and -reason")
	}
	cfg, err := config.LoadExisting()
	if err != nil {
		return err
	}
	return fenceOn(ctx, cfg, fenceRequest{*confirm, drive.RestoredFence{Restore: *restore, Reason: *reason}, *force}, stdout)
}

type fenceRequest struct {
	confirm string
	fence   drive.RestoredFence
	force   bool
}

func fenceOn(ctx context.Context, cfg *config.Config, in fenceRequest, out io.Writer) error {
	if cfg.Database.Tenancy != drive.TenancyMulti {
		return errors.New("only for a multi-tenant database; after a capsule restore run restore-reset")
	}
	app, err := nameOwnSessions()
	if err != nil {
		return err
	}
	r, groups, clocks, err := fenceReport(ctx, cfg, app, out)
	if err != nil {
		return err
	}
	if in.confirm == "" {
		return errNotFenced
	}
	cells := slices.Clone(cfg.Database.Cells)
	slices.Sort(cells)
	if in.confirm != strings.Join(cells, ",") {
		return fmt.Errorf("-confirm %s: this configuration serves %s", in.confirm, cmp.Or(strings.Join(cells, ","), "no cell"))
	}
	if !slices.Equal(r.Cells, cells) {
		return fmt.Errorf("the database served %s, this configuration %s: is it the right one?", cmp.Or(strings.Join(r.Cells, ","), "no cell"), in.confirm)
	}
	if r.Fence != nil && r.Fence.Restore == in.fence.Restore {
		if r.Used != nil {
			return usedSince(r.Fence, r.Used)
		}
		fmt.Fprintf(out, "Already done for %s on %s. Nothing was changed.\n", r.Fence.Restore, r.Fence.At.Format(time.RFC3339))
		return nil
	}
	if clocks != nil {
		return clocks
	}
	in.fence.Evidence = fmt.Sprintf("the witness is ahead of %d encrypted folders", len(groups.Ahead))
	if len(groups.Ahead) == 0 {
		if !in.force {
			if n := len(groups.Conflict); n > 0 {
				return fmt.Errorf("the witness has another history of %d encrypted folders. That can have other causes than a restore, so find out first. If you know that this database was restored, add -without-evidence", n)
			}
			return errors.New("nothing shows that this database was restored. If you know that it was, add -without-evidence")
		}
		in.fence.Evidence = "none; the operator went on without"
	}
	if err := inBucket(ctx, cfg); err != nil {
		return err
	}
	in.fence.At = time.Now().UTC()
	st, err := openAlone(ctx, cfg, app, out) // brings an older schema up to date
	if err != nil {
		return err
	}
	defer st.Close()
	report := fmt.Sprintf("ended=%q witness_ahead=%d witness_conflict=%d witness_unsure=%d folders=%d", strings.Join(r.Ends, ", "), len(groups.Ahead), len(groups.Conflict), len(groups.Unsure), r.Folders)
	done := false
	err = onceAlone(ctx, out, func() (err error) {
		done, err = st.FenceRestored(ctx, in.fence, report, app)
		return err
	})
	if errors.Is(err, drive.ErrFenceUsed) {
		return usedSince(&in.fence, err)
	}
	if errors.Is(err, store.ErrFenceSessions) {
		return stopServers(err)
	}
	if err != nil {
		return err
	}
	if !done {
		fmt.Fprintln(out, "Already done by another run. Nothing was changed.")
		return nil
	}
	fmt.Fprintln(out, "\nDone. Everyone signs in again and links their devices again. Each encrypted folder stays closed\nuntil the browser of one of its managers has opened it. Now run missing-files to the end, then start\nKyDrive. It serves customers once it has read KyIdentity's lists from the start. Then have KyIdentity\nsend KyDrive every account again (resync). Until then offline devices wait, and for up to a day so does\nthe erasure of somebody who shared files.\nFiles and folders shared with a person are shared as at the time of the backup again, also where that was\nwithdrawn or lowered since. Before you start KyDrive, tell the owners to check their shares and take back\nwhat they had changed (docs/RESTORE.md, \"What to tell the people\").\nFiles that were saved after the backup stay in storage until you run release-file-clean-up (step 7).")
	return nil
}

// nameOwnSessions names this command's connections, which tells them from anybody else's
// (pg_stat_activity).
func nameOwnSessions() (string, error) {
	app := "kydrive-fence-" + uuid.NewString()
	return app, os.Setenv("PGAPPNAME", app)
}

// ownSessionsNamed refuses a database address that names its sessions itself.
func ownSessionsNamed(ctx context.Context, db *sql.DB, app string) error {
	if !qmark.Is(db) {
		return nil
	}
	var name string
	if err := db.QueryRowContext(ctx, `SELECT current_setting('application_name')`).Scan(&name); err != nil {
		return err
	}
	if name != app {
		return errors.New("remove application_name from the database address: this command tells its own connections by that name")
	}
	return nil
}

// openAlone is store.OpenAlone once everybody else has left the database.
func openAlone(ctx context.Context, cfg *config.Config, app string, out io.Writer) (st store.Store, err error) {
	err = onceAlone(ctx, out, func() (err error) {
		st, err = store.OpenAlone(ctx, cfg.Database, cfg.Security.EncryptionKey, app)
		return err
	})
	if errors.Is(err, store.ErrFenceSessions) {
		return nil, stopServers(err)
	}
	return st, err
}

// aloneWait is how long the fence waits for others to leave the database, aloneEvery how often it
// looks; tests change them. A connection pool (PgBouncer) keeps the connections of stopped servers
// open for a while, and those that this command itself has closed too, without their name.
var aloneWait, aloneEvery = 2 * time.Minute, 2 * time.Second

// aloneStep runs after each refusal; tests change it.
var aloneStep = func() {}

// onceAlone does step again while others are connected to the database, and says so once.
func onceAlone(ctx context.Context, out io.Writer, step func() error) error {
	for start := time.Now(); ; {
		err := step()
		if !errors.Is(err, store.ErrFenceSessions) || time.Since(start) >= aloneWait {
			return err
		}
		if out != nil {
			fmt.Fprintf(out, "Waiting up to %s: %v\n", aloneWait, err)
			out = nil
		}
		aloneStep()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(aloneEvery):
		}
	}
}

func stopServers(err error) error {
	return fmt.Errorf("%w. Stop every KyDrive server and end whatever else is connected to it (docs/RESTORE.md), then run this again", err)
}

func usedSince(f *drive.RestoredFence, err error) error {
	return fmt.Errorf("%w. If it was restored again since, give this restore a -restore-id of its own instead of %q. If not, it is fenced and there is nothing to do", err, f.Restore)
}

// maxFenceSkew is drive.MaxFenceSkew; tests change it, as the database's clock is the machine's.
var maxFenceSkew = drive.MaxFenceSkew

// clocksApart is an error if the clocks a fence goes by are not close to this computer's.
func clocksApart(database time.Duration, witness *time.Duration) error {
	apart := func(what string, d time.Duration) error {
		if d.Abs() <= maxFenceSkew {
			return nil
		}
		way := "ahead of"
		if d < 0 {
			way = "behind"
		}
		return fmt.Errorf("the clock of the %s is %s %s this computer's: set the clocks right first", what, d.Abs().Round(time.Millisecond), way)
	}
	err := apart("database", database)
	if witness != nil {
		err = errors.Join(err, apart("witness", *witness))
	}
	return err
}

// fenceReport prints what a fence would do, on a session that cannot write. clocks is clocksApart.
func fenceReport(ctx context.Context, cfg *config.Config, app string, out io.Writer) (r drive.RestoredReport, g drive.WitnessGroups, clocks, err error) {
	db, err := openReadOnly(cfg)
	if err != nil {
		return r, g, clocks, err
	}
	defer db.Close()
	if err := ownSessionsNamed(ctx, db, app); err != nil {
		return r, g, clocks, err
	}
	if err := drive.CheckRestored(ctx, db, cfg.Security.EncryptionKey, drive.Tenancy{Mode: cfg.Database.Tenancy, StaffOrg: cfg.Database.StaffOrg}); err != nil {
		return r, g, clocks, err
	}
	have, known, err := drive.SchemaVersions(ctx, db)
	if err != nil {
		return r, g, clocks, err
	}
	if have > known {
		return r, g, clocks, fmt.Errorf("the database has schema %d and this release knows %d: use the release that served it, or a newer one", have, known)
	}
	if r, err = drive.ReadRestoredReport(ctx, db); err != nil {
		return r, g, clocks, err
	}
	fmt.Fprintf(out, "Cells: %s\nSchema: %d (this release: %d)\nNewest activity: %s\nCustomers: %d\n", strings.Join(r.Cells, ","), r.Schema, r.Known, r.LastEvent, r.Customers)
	if r.Fence != nil {
		fmt.Fprintf(out, "Last fenced: %s, for %s\n", r.Fence.At.Format(time.RFC3339), r.Fence.Restore)
		if r.Used != nil {
			fmt.Fprintf(out, "Since then: %v\n", r.Used)
		}
	}
	fmt.Fprintf(out, "Would end: %s\nWould close: %d encrypted folders\n", strings.Join(r.Ends, ", "), r.Folders)
	switch {
	case r.Folders == 0:
	case cfg.Vault.Witness == nil || cfg.Vault.WitnessURL == "":
		fmt.Fprintln(out, "The witness was not asked: it is not configured.")
	case have < known:
		fmt.Fprintln(out, "The witness was not asked: the database has an older schema.")
	default:
		g, err = drive.CompareWithWitness(ctx, db, drive.VaultSelfCheckInput{
			Fetch: vault.WitnessGetter(cfg.Vault.WitnessURL, cfg.Vault.WitnessPins, 5*time.Second), Witness: cfg.Vault.Witness})
		if err != nil {
			return r, g, clocks, err
		}
		fmt.Fprintf(out, "The witness agrees with %d folders, is ahead of %d, has another history of %d and gave no usable answer for %d.\n", g.Agree, len(g.Ahead), len(g.Conflict), len(g.Unsure))
		for _, f := range g.Ahead {
			fmt.Fprintln(out, "ahead\t"+f)
		}
		for _, f := range g.Conflict {
			fmt.Fprintln(out, "conflict\t"+f)
		}
		for _, f := range g.Unsure {
			fmt.Fprintln(out, "no answer\t"+f)
		}
	}
	database, err := drive.DatabaseSkew(ctx, db)
	if err != nil {
		return r, g, clocks, err
	}
	if clocks = clocksApart(database, g.Clock); clocks != nil {
		fmt.Fprintf(out, "Clocks: %v\n", clocks)
	}
	return r, g, clocks, nil
}

// inBucket refuses a database none of whose stored files is where this configuration keeps them.
// Some may be missing: they were purged since the backup (missing-files lists them).
func inBucket(ctx context.Context, cfg *config.Config) error {
	db, err := openReadOnly(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	files, err := storedFiles(cfg)
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	asked, found := 0, 0
	var failed error
	_, err = drive.FindMissing(ctx, db, cfg.Database.Driver != "sqlite", time.Millisecond, 1, func(ctx context.Context, s drive.Stored) (int64, error) {
		disk, err := files.size(ctx, s)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = err
			stop()
			return 0, err
		}
		if asked++; err == nil {
			found++
		}
		if asked == bucketSample {
			stop()
		}
		return disk, err
	}, func(drive.Stored, int64) {}, func(drive.Stored, error) {})
	switch {
	case failed != nil:
		return errors.New("cannot look into the file storage: " + qmark.LogText(failed))
	case err != nil && !errors.Is(err, context.Canceled):
		return err
	case asked > 0 && found == 0:
		return fmt.Errorf("none of %d files of this database is in this file storage: they don't belong together", asked)
	}
	return nil
}
