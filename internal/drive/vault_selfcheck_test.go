package drive_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// TestVaultSelfCheckBroadRestore (council #314 r2): a restore that fences more vaults than one
// sweep may probe whole windows for. Each sweep grants windows oldest probe first, so every fenced
// vault's window is probed within ceil(fenced/WindowsPerSweep) sweeps, including the last vault in
// ID order, whose witness knows E+2 while E+1 is absent. A sweep that did not probe every fenced
// vault's window is incomplete: its counts are recorded (the divergence pages) but not a completion.
// Probes are counted as sent: E+1 for every vault, the rest only for granted windows.
func TestVaultSelfCheckBroadRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d := st.Drive()
	db := testdb.Open(t, cfg)

	publisher, key := must(hybridsig.Generate()), must(hybridsig.Generate())
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	witness, err := vault.InitializeWitness(ctx, filepath.Join(t.TempDir(), "witness.db"), filepath.Join(dir, "marker"), key, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer witness.Close()

	const fenced, perSweep = 30, 10
	var lastLog string
	for i := range fenced {
		lastLog = vault.Digest(fmt.Appendf(nil, "membership %d", i))
		if _, err := db.ExecContext(ctx, `INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,feed_restored) VALUES(?,?,?,1,'h',?)`,
			drive.DefaultOrg, fmt.Sprintf("vault-%03d", i), lastLog, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	// The witness holds epoch 2 of the last vault in ID order: KyDrive was restored to epoch 0.
	later := vault.FeedLog(lastLog, 2)
	anchor := must(vault.SignReceipt(publisher, later, vault.FeedAnchor(lastLog, 2)))
	if _, err := witness.Advance(ctx, later, []vault.Receipt{anchor}); err != nil {
		t.Fatal(err)
	}
	in := drive.VaultSelfCheckInput{Fetch: witness.Current, Witness: key.Public(), WindowsPerSweep: perSweep}
	completed := func() (status string, completedMS, divergent int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT status,completed_ms,divergent FROM drive_vault_selfcheck WHERE id=1`).Scan(&status, &completedMS, &divergent); err != nil {
			t.Fatal(err)
		}
		return
	}
	found := false
	for sweep := 1; sweep <= fenced/perSweep; sweep++ {
		c, err := d.CheckVaultFeeds(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		// Each vault's current epoch, and E+1 for all; up to 63 more for each granted window,
		// fewer when the window finds the later epoch.
		if c.Status != drive.SelfCheckIncomplete || c.CompletedMS != 0 || c.CheckErrors != 0 ||
			c.Probes < 2*fenced+perSweep || c.Probes > 2*fenced+perSweep*(vault.MaxFeedEpochSkip-1) {
			t.Fatalf("sweep %d: %+v", sweep, c)
		}
		if err := d.RecordVaultSelfCheck(ctx, c); err != nil {
			t.Fatal(err)
		}
		status, completedMS, divergent := completed()
		if status != drive.SelfCheckIncomplete || completedMS != 0 || divergent != c.Divergent {
			t.Fatalf("sweep %d recorded %s, completed %d, divergent %d", sweep, status, completedMS, divergent)
		}
		found = found || c.Divergent == 1
		if sweep < fenced/perSweep && c.Divergent != 0 {
			t.Fatalf("sweep %d reached the last vault early: %+v", sweep, c)
		}
	}
	if !found {
		t.Fatal("the last fenced vault's E+2 was never probed")
	}
	// Enough windows for every fenced vault: the sweep is complete, and still finds it.
	in.WindowsPerSweep = fenced
	c, err := d.CheckVaultFeeds(ctx, in)
	if err != nil || c.Status != drive.SelfCheckOK || c.CompletedMS == 0 || c.Divergent != 1 {
		t.Fatalf("all windows granted: %+v %v", c, err)
	}
	if err := d.RecordVaultSelfCheck(ctx, c); err != nil {
		t.Fatal(err)
	}
	okMS := c.CompletedMS
	if status, completedMS, _ := completed(); status != drive.SelfCheckOK || completedMS != okMS {
		t.Fatalf("complete sweep recorded %s at %d", status, completedMS)
	}
	// An incomplete sweep after it keeps that completion time.
	in.WindowsPerSweep = 1
	c, err = d.CheckVaultFeeds(ctx, in)
	if err != nil || c.Status != drive.SelfCheckIncomplete {
		t.Fatalf("one window: %+v %v", c, err)
	}
	if err := d.RecordVaultSelfCheck(ctx, c); err != nil {
		t.Fatal(err)
	}
	if status, completedMS, _ := completed(); status != drive.SelfCheckIncomplete || completedMS != okMS {
		t.Fatalf("incomplete after complete recorded %s at %d", status, completedMS)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
