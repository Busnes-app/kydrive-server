package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/appversion"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/backup"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

func main() {
	if err := config.HostedCommand(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			if err := healthcheck(); err != nil {
				log.Fatal(err)
			}
			return
		case "apply-setup":
			if err := runInstaller(os.Args[2:]); err != nil {
				log.Fatal(err)
			}
			return
		case "accept-replica-config":
			if err := acceptReplicaConfig(context.Background(), os.Args[2:], os.Stdout); err != nil {
				log.Fatal(err)
			}
			return
		case "bulk-init":
			cfg, err := config.LoadExisting()
			if err != nil {
				log.Fatal(err)
			}
			if err = backup.InitBulkRepository(context.Background(), cfg.Database.DataDir, cfg.Security.EncryptionKey); err != nil {
				log.Fatal(err)
			}
			return
		case "bulk-restore":
			fs := flag.NewFlagSet("bulk-restore", flag.ExitOnError)
			opened := fs.String("opened", "", "verified capsule restore directory")
			repo := fs.String("repo", "", "restic repository (default: the one the capsule names, with its credentials)")
			to := fs.String("to", "", "nonexistent blobs destination")
			fs.Parse(os.Args[2:])
			// A multi-tenant capsule pins S3 versions: restore them in the bucket KYDRIVE_S3_*
			// names, not into a directory. A fresh recovery host has no deployment to load.
			if pinned, err := backup.Pinned(*opened); *opened != "" && err == nil && pinned {
				s3, err := config.HostedObjectStorage()
				var live *sql.DB
				if err == nil {
					live, err = restoreLedger(true)
				}
				if err == nil {
					err = backup.RestorePinned(context.Background(), *opened, s3.S3(), live, false)
					live.Close()
				}
				if err != nil {
					log.Fatal(err)
				}
				return
			}
			if *opened == "" || *to == "" {
				log.Fatal("bulk-restore requires -opened and -to")
			}
			repository := backup.Repository{URL: *repo}
			if *repo == "" {
				r, ok, err := backup.CapsuleRepository(*opened)
				if err != nil || !ok {
					log.Fatalf("bulk-restore: the capsule names no repository (sealed before it carried one); pass -repo: %v", err)
				}
				repository = r
			}
			if err := backup.RestoreBulk(context.Background(), *opened, repository, *to); err != nil {
				log.Fatal(err)
			}
			return
		case "init-admin":
			runInitAdmin(os.Args[2:])
			return
		case "set-directory-role":
			fs := flag.NewFlagSet("set-directory-role", flag.ExitOnError)
			subject := fs.String("subject", "", "exact KyIdentity OIDC subject / SCIM externalId")
			role := fs.String("role", "", "application role: admin or user")
			fs.Parse(os.Args[2:])
			cfg, err := config.LoadExisting()
			if err != nil {
				log.Fatal(err)
			}
			st, err := store.Open(context.Background(), cfg.Database, cfg.Security.EncryptionKey)
			if err != nil {
				log.Fatal(err)
			}
			defer st.Close()
			if err = st.Users().SetDirectoryRole(context.Background(), *subject, *role); err != nil {
				log.Fatal(err)
			}
			log.Printf("Directory application role set to %q; sessions revoked; sign in with KyIdentity again", *role)
			return
		case "storage-seq":
			if err := storageSeq(context.Background(), os.Args[2:], os.Stdout); err != nil {
				log.Fatal("storage-seq: ", err)
			}
			return
		case "missing-files":
			if err := missingFiles(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
				log.Fatal("missing-files: ", err)
			}
			return
		case "fence-restored-database":
			if err := fenceRestored(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
				log.Fatal("fence-restored-database: ", err)
			}
			return
		case "release-file-clean-up":
			if err := releaseFiles(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
				log.Fatal("release-file-clean-up: ", err)
			}
			return
		case "rename-local-admin":
			fs := flag.NewFlagSet("rename-local-admin", flag.ExitOnError)
			from := fs.String("from", "", "existing local administrator username")
			to := fs.String("to", "", "new local administrator username")
			fs.Parse(os.Args[2:])
			if err := auth.ValidateUsername(*from); err != nil {
				log.Fatal(err)
			}
			if err := auth.ValidateUsername(*to); err != nil {
				log.Fatal(err)
			}
			cfg, err := config.LoadExisting()
			if err != nil {
				log.Fatal(err)
			}
			st, err := store.Open(context.Background(), cfg.Database, cfg.Security.EncryptionKey)
			if err != nil {
				log.Fatal(err)
			}
			defer st.Close()
			if err = st.Users().RenameLocalAdmin(context.Background(), *from, *to); err != nil {
				log.Fatal(err)
			}
			log.Print("Local administrator renamed; identity and privileges preserved")
			return
		case "backup-drill":
			runBackupDrill(os.Args[2:])
			return
		case "export-capsule":
			runExportCapsule(os.Args[2:])
			return
		case "deposit":
			runDeposit()
			return
		case "restore":
			runRestore(os.Args[2:])
			return
		case "restore-reset":
			runRestoreReset(os.Args[2:])
			return
		case "vault":
			if err := runVaultCommand(context.Background(), os.Args[2:], os.Stdin, os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "migrate-postgres":
			if err := migratePostgres(context.Background(), os.Args[2:], os.Stdout); err != nil {
				log.Fatal("migrate-postgres: ", err)
			}
			return
		case "version":
			fmt.Println("kydrive-server v" + appversion.String() + " (KyDrive)")
			return
		}
	}

	runServer()
}

// shutdownTimeout drains in-flight HTTP requests. Short on purpose: it is spent before the
// backup wait below, and both must fit inside the deployment's stop_grace_period.
const shutdownTimeout = 5 * time.Second

// backupWaitTimeout bounds the wait for detached backup work. recoveryclient caps one deposit
// at 15 minutes (its uploadTimeout, for a container of at most capsule.MaxContainerBytes,
// 384 MiB); the extra two minutes cover sealing and the local copy either side of the upload.
// Collection (KY_BACKUP_COLLECT_TIMEOUT) is outside it: shutdown cancels a deposit still
// collecting, before anything has left the server.
// docker-compose.yml's stop_grace_period must exceed shutdownTimeout + backupWaitTimeout, and
// TestComposeGracePeriodCoversTheShutdownBudget holds the two in step.
const backupWaitTimeout = 17 * time.Minute

func runServer() {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}
	if cfg.Security.KeyInDataDir {
		log.Printf("[SECURITY] encryption key loaded from the data directory: a copy of the data directory can decrypt its files; move the key to KY_ENCRYPTION_KEY")
	}
	if cfg.Security.TLSPinProbe && cfg.Security.TLSCertFile == "" {
		log.Printf("[SECURITY] KYDRIVE_TLS_PIN_PROBE is on: app pin rollover signs whatever certificate a probe of KY_APP_URL reaches; set KYDRIVE_TLS_CERT_FILE instead unless the front has no certificate to mount (Cloudflare Tunnel)")
	}
	if cfg.Backup.AllowPrivateRecovery {
		log.Printf("[BACKUP] KY_BACKUP_ALLOW_PRIVATE_RECOVERY is on: RFC1918 and CGNAT destinations admitted; loopback, link-local and other reserved addresses remain refused (HTTPS still required)")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if cfg.Database.Driver == "sqlite" {
		lock, err := store.LockSQLite(cfg.Database.SQLitePath())
		if err != nil {
			log.Fatalf("SQLite database: %v", err)
		}
		defer lock.Close()
	}
	st, err := store.Open(ctx, cfg.Database, cfg.Security.EncryptionKey)
	if err != nil {
		log.Fatalf("Failed to initialize database (%s): %v", cfg.Database.Driver, err)
	}
	defer st.Close()
	if err := loadInstallerConfiguration(ctx, cfg, st); err != nil {
		log.Fatal("Installer configuration refused: ", err)
	}

	if _, err := replicaConfig(ctx, cfg, st, false); err != nil {
		log.Fatal("Replica configuration refused: ", err)
	}

	if err := bootstrapAdmin(ctx, cfg.Database.DataDir, st); err != nil {
		log.Fatal(err)
	}

	srv := api.NewServer(cfg, st)
	defer srv.Close()
	if err := srv.StorageConfigurationError(); err != nil {
		log.Fatalf("Object storage: %v", err)
	}
	if st.Drive() == nil {
		log.Fatal("KyDrive requires SQLite")
	}
	srv.StartKyPost(ctx)
	go srv.RunSpoolSweep(ctx)
	jobsDone := startJobs(ctx, st, srv.RunRetention, suiteGroupsJob(st, srv),
		srv.RunSuiteOrgs, srv.RunBlobSealing, func(ctx context.Context) { cleanExpiredLoop(ctx, st) },
		func(ctx context.Context) { backupLoop(ctx, cfg, st) }, srv.RunStoragePool, srv.RunVaultRestartReports, srv.RunVaultSelfCheck)
	retentionDone, suiteGroupsDone, suiteOrgsDone, sealingDone := jobsDone[0], jobsDone[1], jobsDone[2], jobsDone[3]
	cleanupDone, backupDone, storagePoolDone, restartReportsDone := jobsDone[4], jobsDone[5], jobsDone[6], jobsDone[7]
	selfCheckDone := jobsDone[8]

	addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
	httpServer := &http.Server{
		Addr:         addr,
		Handler:      srv,
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
		// Clients send a few KB of headers; the default 1 MB only feeds per-header work.
		MaxHeaderBytes: 64 << 10,
	}

	// Graceful shutdown channel
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	socket, err := config.InstallerSocket(cfg.Database.DataDir)
	if err != nil {
		log.Fatal(err)
	}
	closeSetup, err := applysetup.StartLocal(ctx, socket, srv.ApplyInstaller, func() {
		select {
		case stop <- syscall.SIGTERM:
		default:
		}
	})
	if err != nil {
		log.Fatal(err)
	}
	defer closeSetup()

	go func() {
		log.Printf("[KY-BASE] %s listening on http://%s (DB: %s)", cfg.Server.AppName, addr, cfg.Database.Driver)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server error: %v", err)
		}
	}()

	<-stop
	log.Println("[KY-BASE] Shutting down gracefully...")
	// /readyz turns 503 first, so a load balancer stops sending requests before they fail.
	srv.Drain()
	time.Sleep(api.ReadyDrain)
	if err := closeSetup(); err != nil {
		log.Print("Installer control shutdown failed")
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shutdownCancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("Shutdown error: %s", qmark.LogText(err))
		httpServer.Close()
	}
	cancel()
	srv.StopBackupCollection()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), backupWaitTimeout)
	defer waitCancel()
	waitForBackupWork(waitCtx, backupDone, srv.WaitDetached)
	select {
	case <-retentionDone:
	case <-waitCtx.Done():
		log.Print("Retention shutdown timed out")
	}
	select {
	case <-suiteGroupsDone:
	case <-waitCtx.Done():
		log.Print("Suite group shutdown timed out")
	}
	select {
	case <-suiteOrgsDone:
	case <-waitCtx.Done():
		log.Print("Suite org shutdown timed out")
	}
	select {
	case <-storagePoolDone:
	case <-waitCtx.Done():
		log.Print("Storage pool shutdown timed out")
	}
	select {
	case <-restartReportsDone:
	case <-waitCtx.Done():
		log.Print("Vault restart report shutdown timed out")
	}
	select {
	case <-selfCheckDone:
	case <-waitCtx.Done():
		log.Print("Vault self-check shutdown timed out")
	}
	select {
	case <-sealingDone:
	case <-waitCtx.Done():
		log.Print("Blob sealing shutdown timed out")
	}
	select {
	case <-cleanupDone:
	case <-waitCtx.Done():
		log.Print("Expired-row cleanup shutdown timed out")
	}
	log.Println("[KY-BASE] Server stopped")
}

// writeInitialAdminPassword stores a generated bootstrap password in a new 0600 file, so it never
// reaches a log. O_EXCL refuses to overwrite a file left by an earlier bootstrap.
// bootstrapAdmin creates the administrator of an empty database. Count and create are one locked
// transaction (CreateFirstUser), so of replicas starting together exactly one creates it. A
// multi-tenant server has no local accounts (KyIdentity decides who is an administrator): there it
// ends any it finds instead.
func bootstrapAdmin(ctx context.Context, dataDir string, st store.Store) error {
	if st.Drive() != nil && st.Drive().Multi() {
		if err := st.Users().EndLocalAccounts(ctx); err != nil {
			return fmt.Errorf("failed to end the local accounts: %w", err)
		}
		return nil
	}
	if count, err := st.Users().CountUsers(ctx); err != nil || count > 0 {
		if err != nil {
			return fmt.Errorf("failed to count users: %w", err)
		}
		return nil
	}
	adminPass := os.Getenv("KY_ADMIN_PASSWORD")
	initialFile := ""
	var err error
	if adminPass == "" {
		adminPass = crypto.RandomHex(12)
		if initialFile, err = writeInitialAdminPassword(dataDir, adminPass); err != nil {
			return fmt.Errorf("failed to record bootstrap admin password: %w", err)
		}
	}
	created := false
	hash, err := password.Hash(adminPass)
	if err == nil {
		created, err = st.Users().CreateFirstUser(ctx, &store.User{
			ID:                 fmt.Sprintf("usr_%s", crypto.RandomHex(12)),
			Username:           "admin",
			DisplayName:        "Administrator",
			PasswordHash:       hash,
			Role:               "admin",
			Status:             "active",
			SSOProvider:        "local",
			MustChangePassword: true,
		})
	}
	if !created && initialFile != "" {
		if rerr := os.Remove(initialFile); rerr != nil {
			log.Printf("[SECURITY] remove %s by hand: %s", initialFile, qmark.LogText(rerr))
		}
	}
	if err != nil {
		return fmt.Errorf("failed to create bootstrap admin: %w", err)
	}
	if created && initialFile != "" {
		log.Printf("[SECURITY] Initial bootstrap: created local admin account; its password is in %s (delete the file after first sign-in)", initialFile)
	}
	return nil
}

func writeInitialAdminPassword(dataDir, pass string) (string, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dataDir, "initial-admin-password")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err = f.WriteString(pass + "\n"); err != nil {
		f.Close()
		return "", err
	}
	return path, f.Close()
}

// cleanExpiredLoop deletes expired sessions and MFA challenges now and then hourly.
func cleanExpiredLoop(ctx context.Context, st store.Store) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if err := st.Sessions().CleanExpiredSessions(ctx); err != nil && ctx.Err() == nil {
			log.Printf("expired sessions cleanup: %s", qmark.LogText(err))
		}
		if err := st.Sessions().CleanExpiredMFAChallenges(ctx); err != nil && ctx.Err() == nil {
			log.Printf("expired MFA challenges cleanup: %s", qmark.LogText(err))
		}
		if sh := st.Shared(); sh != nil {
			if err := sh.Sweep(ctx); err != nil && ctx.Err() == nil {
				log.Printf("expired shared state cleanup: %s", qmark.LogText(err))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// waitForBackupWork blocks until the scheduler loop and every detached handler have finished,
// or until ctx expires. Backup work ignores cancellation once bytes are moving: the scheduler's
// run, and the pair, pin-key and deposit handlers, all detach from their caller. They are waited
// out before the store closes, or they write into a closed store -- a key pinned on disk with no
// row recording it, or a capsule at KyRecovery with no receipt this side.
//
// Both waits start before either blocks, and both are bounded by the one context rather than a
// timer channel: a timer channel delivers its value once, so whichever wait consumed it would
// leave the other unbounded -- exactly the stuck-deposit case this is written for. Starting them
// together matters as much: waited one after the other, a hung scheduled deposit spends the whole
// budget on its own and the handler wait is read only once the deadline has already passed,
// giving a live detached handler no time at all. Past the deadline the work is abandoned and said
// so; a SIGKILL would have been silent.
func waitForBackupWork(ctx context.Context, backupDone <-chan struct{}, waitDetached func()) {
	handlersDone := make(chan struct{})
	go func() { defer close(handlersDone); waitDetached() }()

	select {
	case <-backupDone:
	default:
		log.Println("[KY-BASE] waiting for the scheduled backup in flight...")
		select {
		case <-backupDone:
		case <-ctx.Done():
			log.Printf("[KY-BASE] abandoning a scheduled deposit still running after %s; its receipt may be unrecorded", backupWaitTimeout)
		}
	}
	select {
	case <-handlersDone:
	case <-ctx.Done():
		log.Printf("[KY-BASE] abandoning a detached backup handler still running after %s; its writes may be unrecorded", backupWaitTimeout)
	}
}

// runBackup seals one capsule and delivers it to every configured destination, for the CLI:
// it builds its own RunConfig because a one-shot failure is reported to the operator and ends.
func runBackup(ctx context.Context, cfg *config.Config, st store.Store) (recoveryclient.Result, error) {
	rc, err := backup.RunConfig(cfg, appversion.String())
	if err != nil {
		return recoveryclient.Result{}, err
	}
	client := recoveryclient.NewClient(recoveryclient.Options{AllowPrivate: cfg.Backup.AllowPrivateRecovery})
	var res recoveryclient.Result
	err = backup.OneRun(ctx, st, func(owned context.Context) error {
		res, err = recoveryclient.Run(ctx, rc, backup.Settings(ctx, st.Settings()),
			func() (recoveryclient.Payload, error) {
				return backup.Collect(owned, cfg, appversion.String(), backup.PurposeDeposit)
			}, client)
		return err
	})
	return res, err
}

// backupLoop polls the admin's schedule once a minute; a change in the UI needs no restart
// and a restart never loses its place, the last attempt is in the database. The wait and
// payload collection honour shutdown; sealing and upload do not, and done is closed only once
// the loop is between runs, so SIGTERM cannot land between KyRecovery storing a capsule and the receipt being written.
func backupLoop(ctx context.Context, cfg *config.Config, st store.Store) {
	if cfg.Database.Tenancy == drive.TenancyMulti {
		if left := backup.Configured(cfg, backup.Settings(ctx, st.Settings())); len(left) > 0 {
			log.Printf("[BACKUP] off on a multi-tenant server; ignored: %s", strings.Join(left, ", "))
		}
		return
	}
	// Built once: a deployment key that cannot seal is a configuration fault, not a run that
	// might succeed next minute. Run never gets far enough to stamp the attempt, so retrying
	// would log and audit a failure every tick forever.
	rc, err := backup.RunConfig(cfg, appversion.String())
	if err != nil {
		log.Printf("[BACKUP] scheduler disabled: %s", qmark.LogText(err))
		return
	}
	client := recoveryclient.NewClient(recoveryclient.Options{AllowPrivate: cfg.Backup.AllowPrivateRecovery})
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		next, on, err := recoveryclient.NextRun(cfg.Backup.DepositInterval, backup.Settings(ctx, st.Settings()))
		if err != nil {
			log.Printf("[BACKUP] schedule unreadable: %s", recoveryclient.AuditSafe(qmark.LogText(err)))
			continue
		}
		if !on || time.Now().Before(next) {
			continue
		}
		runCtx := context.WithoutCancel(ctx)
		err = backup.OneRun(ctx, st, func(owned context.Context) error {
			res, err := recoveryclient.Run(runCtx, rc, backup.Settings(runCtx, st.Settings()),
				func() (recoveryclient.Payload, error) {
					return backup.Collect(owned, cfg, appversion.String(), backup.PurposeDeposit)
				}, client)
			if errors.Is(err, recoveryclient.ErrNotPaired) || errors.Is(err, recoveryclient.ErrNoDestination) {
				return nil // never configured; nothing to report
			}
			recordRun(runCtx, st, "system", res, err)
			if err == nil {
				// Cancellable: restic leaves a repository consistent when killed mid-prune.
				pruneBulk(owned, runCtx, cfg, st)
				checkBulk(owned, runCtx, cfg, st)
			}
			return nil
		})
		if err != nil && ctx.Err() == nil {
			log.Printf("[BACKUP] scheduled run skipped: %s", recoveryclient.AuditSafe(qmark.LogText(err)))
		}
	}
}

// checkBulk reads back part of the bulk repository, at most weekly, and audits each run as system.
func checkBulk(ctx, runCtx context.Context, cfg *config.Config, st store.Store) {
	res, ran, err := backup.CheckBulkIfDue(ctx, cfg, backup.Settings(runCtx, st.Settings()), time.Now())
	if !ran {
		if err != nil {
			log.Printf("[BACKUP] bulk check skipped: %s", recoveryclient.AuditSafe(qmark.LogText(err)))
		}
		return
	}
	details := map[string]any{"outcome": "success"}
	if err != nil {
		details["outcome"], details["error"] = "failure", res.Error
		log.Printf("[BACKUP] bulk check: %s", res.Error)
	}
	if err := st.Audit().LogAudit(runCtx, &store.AuditRecord{UserID: "system", Action: "backup.bulk_check", Details: api.AuditDetails(details)}); err != nil {
		log.Printf("[BACKUP] audit backup.bulk_check not recorded: %s", qmark.LogText(err))
	}
}

// pruneBulk applies the admin's bulk retention, at most daily, and audits each run as system.
func pruneBulk(ctx, runCtx context.Context, cfg *config.Config, st store.Store) {
	res, ran, err := backup.PruneBulkIfDue(ctx, cfg, backup.Settings(runCtx, st.Settings()), time.Now())
	if !ran {
		if err != nil {
			log.Printf("[BACKUP] bulk prune skipped: %s", recoveryclient.AuditSafe(qmark.LogText(err)))
		}
		return
	}
	details := map[string]any{"outcome": "success", "forgotten": res.Forgotten}
	if err != nil {
		details["outcome"], details["error"] = "failure", qmark.LogText(err)
		log.Printf("[BACKUP] bulk prune: %s", recoveryclient.AuditSafe(qmark.LogText(err)))
	}
	if err := st.Audit().LogAudit(runCtx, &store.AuditRecord{UserID: "system", Action: "backup.bulk_prune", Details: api.AuditDetails(details)}); err != nil {
		log.Printf("[BACKUP] audit backup.bulk_prune not recorded: %s", qmark.LogText(err))
	}
}

// recordRun audits one run the same way the admin route does, under the actor that started it.
func recordRun(ctx context.Context, st store.Store, actor string, res recoveryclient.Result, err error) {
	action, outcome, details := recoveryclient.Outcome(res, err)
	details["outcome"] = outcome
	if aerr := st.Audit().LogAudit(ctx, &store.AuditRecord{UserID: actor, Action: action,
		Resource: res.Manifest.CapsuleID, Details: api.AuditDetails(details)}); aerr != nil {
		log.Printf("[BACKUP] audit %s not recorded: %s", action, qmark.LogText(aerr))
	}
	if err != nil {
		log.Printf("[BACKUP] %s: %s", actor, recoveryclient.AuditSafe(qmark.LogText(err)))
		return
	}
	log.Printf("[BACKUP] %s: capsule %s (%d bytes) local=%q deposited=%t", actor, res.Manifest.CapsuleID, res.SizeBytes, res.LocalPath, res.Receipt != nil)
}

// runDeposit seals and delivers one capsule now, for cron or an operator at a shell.
func runDeposit() {
	ctx := context.Background()
	cfg, st := mustOpenExisting(ctx)
	defer st.Close()

	res, err := runBackup(ctx, cfg, st)
	recordRun(ctx, st, "cli", res, err)
	if err != nil {
		log.Fatalf("Backup: %v", err)
	}
	if res.Receipt != nil {
		log.Printf("✓ Capsule %s deposited at %s; digest %s", res.Manifest.CapsuleID, res.Receipt.DepositedAt.Format(time.RFC3339), res.Receipt.Digest)
	}
}

func runInitAdmin(args []string) {
	fs := flag.NewFlagSet("init-admin", flag.ExitOnError)
	username := fs.String("username", "admin", "Admin username")
	passwordFlag := fs.String("password", "", "Admin password (minimum 12 characters)")
	_ = fs.Parse(args)

	if *passwordFlag == "" || len(*passwordFlag) < 12 {
		log.Fatal("Error: -password is required and must be at least 12 characters")
	}

	cfg, err := config.LoadFromEnv()
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Database, cfg.Security.EncryptionKey)
	if err != nil {
		log.Fatalf("DB error: %v", err)
	}
	defer st.Close()
	if st.Drive() != nil && st.Drive().Multi() {
		log.Fatal(store.ErrIdentityRoles)
	}

	hash, err := password.Hash(*passwordFlag)
	if err != nil {
		log.Fatalf("Password hashing error: %v", err)
	}

	existing, err := st.Users().GetUserByUsername(ctx, *username)
	if err == nil && existing != nil {
		if err := st.Users().ResetAdminPassword(ctx, existing.ID, hash); err != nil {
			log.Fatalf("Failed to update admin: %v", err)
		}
		log.Print("✓ Admin user password successfully reset")
		return
	}

	user := &store.User{
		ID:                 fmt.Sprintf("usr_%s", crypto.RandomHex(12)),
		Username:           *username,
		DisplayName:        "Administrator",
		PasswordHash:       hash,
		Role:               "admin",
		Status:             "active",
		SSOProvider:        "local",
		MustChangePassword: true,
	}

	if err := st.Users().CreateUser(ctx, user); err != nil {
		log.Fatalf("Failed to create admin: %v", err)
	}
	log.Print("✓ Admin user created successfully")
}

// openExisting opens a deployment for a CLI backup with the configuration the server runs
// with: the environment plus the installer configuration stored in its database, so a capsule
// carries installer-supplied secrets and the deposit uses the installer's backup directory.
func openExisting(ctx context.Context) (*config.Config, store.Store, error) {
	cfg, err := config.LoadExisting()
	if err != nil {
		return nil, nil, fmt.Errorf("load configuration: %w", err)
	}
	st, err := store.Open(ctx, cfg.Database, cfg.Security.EncryptionKey)
	if err != nil {
		return nil, nil, fmt.Errorf("open database: %w", err)
	}
	if err := loadInstallerConfiguration(ctx, cfg, st); err != nil {
		st.Close()
		return nil, nil, fmt.Errorf("installer configuration refused: %w", err)
	}
	return cfg, st, nil
}

func mustOpenExisting(ctx context.Context) (*config.Config, store.Store) {
	cfg, st, err := openExisting(ctx)
	if err != nil {
		log.Fatal(err)
	}
	return cfg, st
}

// collectFiles is what every CLI seal uses; the sealed-only members are safe here and nowhere else.
func collectFiles(ctx context.Context, cfg *config.Config, purpose backup.Purpose) recoveryclient.Payload {
	payload, err := backup.Collect(ctx, cfg, appversion.String(), purpose)
	if err != nil {
		log.Fatalf("Failed to collect backup files: %v", err)
	}
	return payload
}

func runBackupDrill(args []string) {
	ctx := context.Background()
	cfg, st := mustOpenExisting(ctx)
	defer st.Close()

	payload := collectFiles(ctx, cfg, backup.PurposeDrill)
	result, err := backup.RunDrill(ctx, cfg, payload)
	if err != nil {
		log.Fatalf("Drill execution error: %v", err)
	}

	fmt.Printf("\n=== Feature 0: KyBackup Restore Drill Summary ===\n")
	fmt.Printf("Status:   %s\n", map[bool]string{true: "PASSED (OK)", false: "FAILED"}[result.Passed])
	fmt.Printf("Duration: %d ms\n", result.DurationMs)
	for _, check := range result.Checks {
		status := "✓"
		if !check.Passed {
			status = "✗"
		}
		fmt.Printf("  [%s] %s: %s\n", status, check.Name, check.Message)
	}
	fmt.Println("==================================================")
	if !result.Passed {
		st.Close()
		os.Exit(1) // automation must not read a failed drill as success
	}
}

func runExportCapsule(args []string) {
	fs := flag.NewFlagSet("export-capsule", flag.ExitOnError)
	out := fs.String("out", "", "output path (default <capsule-id>.kycap in the current directory)")
	_ = fs.Parse(args)

	ctx := context.Background()
	cfg, st := mustOpenExisting(ctx)
	defer st.Close()

	key, err := recoveryclient.LoadRecoveryKey(cfg.Database.DataDir, backup.Settings(ctx, st.Settings()))
	if err != nil {
		log.Fatalf("Recovery key: %v", err)
	}
	raw, m, err := recoveryclient.Seal(collectFiles(ctx, cfg, backup.PurposeExport), key)
	if err != nil {
		log.Fatalf("Seal: %v", err)
	}
	path := *out
	if path == "" {
		path = recoveryclient.FilenameSafe(m.CapsuleID) + ".kycap"
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		log.Fatalf("Write: %v", err)
	}
	log.Printf("✓ Capsule %s sealed to recovery key %s, written to %s (%d bytes)", m.CapsuleID, m.RecoveryKeyID, path, len(raw))
}

// restore is the product-side half of the ceremony, owned by the lib: k custodian shares
// combined, used once, dropped; a capsule from another service refused before the key is
// touched; the authenticated manifest printed for comparison with KyRecovery's record.
// Restored access grants are then invalidated before this command returns success.
func restore(capsulePath, targetDir, expectService string, shares []string, stdout io.Writer) error {
	if err := checkRestorePath(targetDir); err != nil {
		return err
	}
	if err := recoveryclient.Restore(capsulePath, targetDir, expectService, shares, stdout); err != nil {
		return err
	}
	if err := resetRestored(context.Background(), filepath.Join(targetDir, "data")); err != nil {
		return fmt.Errorf("%w: %w", errResetFailed, err)
	}
	return nil
}

// stdinIsTerminal reports whether a human is typing, so a pipeline gets no stray prompt.
func stdinIsTerminal() bool {
	st, err := os.Stdin.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func runRestore(args []string) {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	capsulePath := fs.String("capsule", "", "path to the .kycap file")
	target := fs.String("to", "", "empty directory to restore into")
	service := fs.String("service", "", "expected service name (default: $KY_APP_NAME)")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "Usage: kydrive-server restore -capsule <file.kycap> -to <dir> [-service <name>]\n\n"+
			"Custodian shares are read from stdin, one ky2-... share per line, and never from\n"+
			"the command line: argv is world-readable and lands in shell history.\n\n")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if *capsulePath == "" || *target == "" {
		fs.Usage()
		os.Exit(2)
	}
	if *service == "" {
		// Not config.LoadFromEnv: it mints <DataDir>/encryption.key as a side effect, and a
		// recovery host has no business growing a key of its own mid-ceremony.
		*service = os.Getenv("KY_APP_NAME")
	}
	if *service == "" {
		*service = config.DefaultAppName
	}
	if *service == "" {
		log.Fatal("Error: -service is required when KY_APP_NAME is not set")
	}

	if stdinIsTerminal() {
		fmt.Fprintln(os.Stderr, "Paste custodian shares, one per line, then Ctrl-D:")
	}
	shares, err := recoveryclient.ReadShares(os.Stdin)
	if err != nil {
		log.Fatalf("Reading shares: %v", err)
	}
	if len(shares) == 0 {
		log.Fatal("Error: no custodian shares on stdin")
	}
	if err := restore(*capsulePath, *target, *service, shares, os.Stdout); err != nil {
		if errors.Is(err, errResetFailed) {
			log.Fatalf("%v\nDo not start the server on %s. Finish with: kydrive-server restore-reset -to %s", err, *target, *target)
		}
		log.Fatalf("Restore failed: %v", err)
	}
	fmt.Println(resetDone)
}
