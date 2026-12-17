package api_test

import (
	"bytes"
	"encoding/json"
	"expvar"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// serveWitness serves the scene's current witness over HTTP as the self-check reads it, through
// intercept when it answers first (true).
func serveWitness(t *testing.T, v *uploadVault, intercept func(w http.ResponseWriter, r *http.Request) bool) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if intercept != nil && intercept(w, r) {
			return
		}
		v.witness.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	v.cfg.Vault.WitnessURL = srv.URL
}

func selfCheck(t *testing.T, v *uploadVault) drive.VaultSelfCheck {
	t.Helper()
	c, err := api.VaultSelfCheckPassForTest(v.srv, t.Context(), drive.VaultSelfCheck{})
	if err != nil {
		t.Fatal(err)
	}
	if c.CompletedMS == 0 {
		t.Fatal("the sweep did not complete")
	}
	return c
}

// signCheckpoint is a checkpoint the scene's witness key signs over any head, as a witness that
// misbehaves would.
func signCheckpoint(t *testing.T, v *uploadVault, head vault.Head, restoredMS int64) vault.Checkpoint {
	t.Helper()
	cp := vault.Checkpoint{Head: head, IssuedMS: time.Now().UnixMilli(), RestoredMS: restoredMS}
	msg, _ := json.Marshal(struct {
		Head       vault.Head `json:"head"`
		IssuedMS   int64      `json:"issued_ms"`
		RestoredMS int64      `json:"restored_ms,omitempty"`
	}{cp.Head, cp.IssuedMS, cp.RestoredMS})
	sig, err := v.witnessKey.Sign("kydrive-vault-checkpoint-v1", msg)
	if err != nil {
		t.Fatal(err)
	}
	cp.Signature = sig
	return cp
}

func answer(w http.ResponseWriter, cp vault.Checkpoint) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cp)
}

// TestVaultSelfCheckWitnessLag: a feed the witness has not been given yet (a missing current
// checkpoint) or holds only part of is not divergent; a witness head at a sequence KyDrive holds
// with another hash, or past KyDrive's head, is.
func TestVaultSelfCheckWitnessLag(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	f := uuid.NewString()
	v.create(vault.FileItem, f, "", "f", 204)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 1, v.seal([]byte("one")))
	earlier, _ := v.feedHead(v.ed)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 2, v.seal([]byte("two")))
	head, _ := v.feedHead(v.ed)
	var forged *vault.Checkpoint
	serveWitness(t, v, func(w http.ResponseWriter, r *http.Request) bool {
		if forged != nil && strings.HasSuffix(r.URL.Path, "/"+head.Log) {
			answer(w, *forged)
			return true
		}
		return false
	})
	if c := selfCheck(t, v); c.Vaults != 1 || c.Divergent != 0 || c.CheckErrors != 0 {
		t.Fatalf("unforwarded feed: %+v", c)
	}
	v.forwardFeed(v.ed, 0)
	if c := selfCheck(t, v); c.Vaults != 1 || c.Divergent != 0 || c.RestoreMarked != 0 {
		t.Fatalf("forwarded feed: %+v", c)
	}
	for name, tc := range map[string]struct {
		head      vault.Head
		divergent int64
	}{
		"behind, same link": {earlier, 0},
		"behind, a fork":    {vault.Head{Log: head.Log, Sequence: earlier.Sequence, Hash: vault.Digest([]byte("fork"))}, 1},
		"same, a fork":      {vault.Head{Log: head.Log, Sequence: head.Sequence, Hash: vault.Digest([]byte("fork"))}, 1},
		"ahead":             {vault.Head{Log: head.Log, Sequence: head.Sequence + 1, Hash: vault.Digest([]byte("ahead"))}, 1},
		"anchor":            {vault.FeedGenesis(v.receipts[0].Log, 0), 0},
	} {
		cp := signCheckpoint(t, v, tc.head, 0)
		forged = &cp
		if c := selfCheck(t, v); c.Divergent != tc.divergent || c.CheckErrors != 0 {
			t.Errorf("%s: %+v", name, c)
		}
	}
	// A checkpoint under another key does not verify: a check error, not a verdict.
	other := *forged
	other.Signature = append([]byte(nil), other.Signature...)
	other.Signature[0] ^= 1
	forged = &other
	if c := selfCheck(t, v); c.CheckErrors != 1 || c.Vaults != 0 {
		t.Fatalf("bad signature: %+v", c)
	}
}

// TestVaultSelfCheckPollFailure: a witness that does not answer is a check error, and the job
// alerts once errors persist over two sweeps.
func TestVaultSelfCheckPollFailure(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	serveWitness(t, v, func(w http.ResponseWriter, _ *http.Request) bool {
		http.Error(w, "witness unavailable", http.StatusServiceUnavailable)
		return true
	})
	first := selfCheck(t, v)
	if first.CheckErrors != 1 || first.Vaults != 0 || first.Divergent != 0 {
		t.Fatalf("poll failure: %+v", first)
	}
	v.cfg.Vault.WitnessURL = "http://127.0.0.1:1"
	if c, err := api.VaultSelfCheckPassForTest(v.srv, t.Context(), first); err != nil || c.CheckErrors != 1 {
		t.Fatalf("unreachable witness: %+v %v", c, err)
	}
}

// TestVaultSelfCheckRestore (§10 self-check): a vault restored behind the witness diverges until
// its restart; after it, the acknowledged loss agrees; a witness that knows the epoch after
// KyDrive's (KyDrive restored to E while the witness knows E+1), or that lost a past epoch's
// checkpoint, diverges. The database totals follow the restore's notice and report.
func TestVaultSelfCheckRestore(t *testing.T) {
	t.Parallel()
	s := newNoticeScene(t)
	v := s.uploadVault
	var hide string
	serveWitness(t, v, func(w http.ResponseWriter, r *http.Request) bool {
		if hide != "" && strings.HasSuffix(r.URL.Path, "/"+hide) {
			http.Error(w, "unknown log", http.StatusNotFound)
			return true
		}
		return false
	})
	if c := selfCheck(t, v); c.Divergent != 1 || c.Fenced != 1 || c.FencedStale != 0 || c.NoticesUnused != 0 {
		t.Fatalf("restored vault: %+v", c)
	}
	n := s.notice(nil)
	s.load(n)
	if c := selfCheck(t, v); c.NoticesUnused != 1 {
		t.Fatalf("loaded notice: %+v", c)
	}
	s.post(s.restart(s.lost.Head, 1, n.Digest()), s.fresh(), 204)
	c := selfCheck(t, v)
	if c.Divergent != 0 || c.Fenced != 0 || c.NoticesUnused != 0 || c.ReportsStuck != 0 || c.CheckErrors != 0 {
		t.Fatalf("after the restart: %+v", c)
	}

	// The witness forgot epoch 0, whose checkpoint the restart was accepted under.
	hide = s.lost.Head.Log
	if c := selfCheck(t, v); c.Divergent != 1 {
		t.Fatalf("missing past checkpoint: %+v", c)
	}
	hide = ""

	// Epoch 2 witnessed while KyDrive's feed is at epoch 1.
	membership := v.receipts[0].Log
	next := vault.FeedLog(membership, 2)
	anchor, err := vault.SignReceipt(v.publisher, next, vault.FeedAnchor(membership, 2))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.witness.Advance(t.Context(), next, []vault.Receipt{anchor}); err != nil {
		t.Fatal(err)
	}
	if c := selfCheck(t, v); c.Divergent != 1 {
		t.Fatalf("witness knows epoch E+1: %+v", c)
	}

	// The report waits past the alert age; a vault reaches the epoch alert; an intent is
	// cancelled.
	db := testdb.Open(t, v.cfg.Database)
	for _, q := range []string{
		`UPDATE drive_vault_restart_reports SET delivered_ms=0,time_ms=1`,
		`UPDATE drive_vault_feed SET epoch=32 WHERE kind='restart'`,
		`UPDATE drive_vaults SET feed_restored=1`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := v.st.Drive().CancelVaultIntent(t.Context(), "usr_upmgr", s.head0(), intentAt(t, s.head, time.Now()).ID); err != nil {
		t.Fatal(err)
	}
	if c := selfCheck(t, v); c.ReportsStuck != 1 || c.EpochsHigh != 1 || c.Fenced != 1 || c.FencedStale != 1 || c.IntentsCancelled != 1 {
		t.Fatalf("database totals: %+v", c)
	}
}

// TestVaultSelfCheckRestoreMarked: a witness restored with loss since the vault's state is an
// unexpected restore mark.
func TestVaultSelfCheckRestoreMarked(t *testing.T) {
	t.Parallel()
	s := newNoticeScene(t)
	v := s.uploadVault
	serveWitness(t, v, nil)
	if c := selfCheck(t, v); c.RestoreMarked != 0 {
		t.Fatalf("before the witness restore: %+v", c)
	}
	w, err := vault.InitializeRestoredWitness(t.Context(), filepath.Join(t.TempDir(), "witness.db"), witnessMarker(t), v.witnessKey, v.publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	v.witness = w
	if _, err := w.Advance(t.Context(), s.lost.Head.Log, s.receipts); err != nil {
		t.Fatal(err)
	}
	if c := selfCheck(t, v); c.RestoreMarked != 1 {
		t.Fatalf("after the witness restore: %+v", c)
	}
}

// TestVaultSelfCheckExportsOnlyTotals: nothing the job exports, its gauges or its log lines,
// names a vault, an org, a log or a head, and every gauge is one unlabelled integer. Not
// parallel: it captures the process log.
func TestVaultSelfCheckExportsOnlyTotals(t *testing.T) {
	s := newNoticeScene(t)
	v := s.uploadVault
	n := s.notice(nil)
	s.load(n)
	serveWitness(t, v, nil)
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	first := selfCheck(t, v)
	v.cfg.Vault.WitnessURL = "http://127.0.0.1:1"
	if _, err := api.VaultSelfCheckPassForTest(v.srv, t.Context(), drive.VaultSelfCheck{CheckErrors: 1}); err != nil {
		t.Fatal(err)
	}
	log.SetOutput(os.Stderr)
	if first.Divergent != 1 || first.Fenced != 1 || first.NoticesUnused != 1 {
		t.Fatalf("the scene did not produce alerts: %+v", first)
	}
	logged := out.String()
	for _, want := range []string{"[VAULT] self-check: vaults=", "[VAULT] ALERT self-check: 1 vaults diverge", "[VAULT] ALERT self-check: 1 vault checks failed"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log lacks %q:\n%s", want, logged)
		}
	}
	var gauges bytes.Buffer
	expvar.Do(func(kv expvar.KeyValue) {
		if !strings.HasPrefix(kv.Key, "kydrive_vault_") {
			return
		}
		if _, ok := kv.Value.(*expvar.Int); !ok {
			t.Errorf("%s is not one unlabelled integer: %T", kv.Key, kv.Value)
		}
		gauges.WriteString(kv.Key + "=" + kv.Value.String() + "\n")
	})
	for _, name := range []string{"kydrive_vault_witness_divergent", "kydrive_vault_witness_restore_marked", "kydrive_vault_witness_check_errors",
		"kydrive_vault_witness_sweep_completed_timestamp", "kydrive_vault_feeds_fenced", "kydrive_vault_notices_unused",
		"kydrive_vault_restart_reports_stuck", "kydrive_vault_intents_cancelled", "kydrive_vault_epochs_high"} {
		if expvar.Get(name) == nil {
			t.Errorf("gauge %s is not published", name)
		}
	}
	membership := v.receipts[0].Log
	secrets := map[string]string{
		"vault": s.head0(), "membership log": membership, "feed log": vault.FeedLog(membership, 0),
		"next feed log": vault.FeedLog(membership, 1), "restored head": s.head.Hash, "witness head": s.lost.Head.Hash,
		"notice": n.Digest(), "restore id": n.RestoreID, "witness origin": strings.TrimPrefix(v.cfg.Vault.WitnessURL, "http://"),
	}
	for what, value := range secrets {
		if strings.Contains(logged, value) || strings.Contains(gauges.String(), value) {
			t.Errorf("the %s (%s) left the self-check", what, value)
		}
	}
}
