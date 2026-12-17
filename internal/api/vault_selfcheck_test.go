package api_test

import (
	"bytes"
	"encoding/json"
	"hash/fnv"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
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

// offWindow is a sweep number whose rotation does not probe this unfenced vault's whole window;
// onWindow, one that does.
func offWindow(vaultID string) uint64 { return onWindow(vaultID) + 1 }

func onWindow(vaultID string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(drive.DefaultOrg + "\x00" + vaultID))
	return h.Sum64() % 144
}

// sweepAt runs one pass numbered sweep and requires it to complete.
func sweepAt(t *testing.T, v *uploadVault, sweep uint64) drive.VaultSelfCheck {
	t.Helper()
	c := api.VaultSelfCheckPassForTest(v.srv, t.Context(), sweep, drive.VaultSelfCheck{})
	if c.Status != drive.SelfCheckOK || c.CompletedMS == 0 {
		t.Fatalf("the sweep did not complete: %+v", c)
	}
	return c
}

// selfCheck runs a sweep that does not probe the vault's whole future window unless it is fenced.
func selfCheck(t *testing.T, v *uploadVault) drive.VaultSelfCheck {
	t.Helper()
	return sweepAt(t, v, offWindow(v.head.Vault))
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

// witnessEpoch makes the witness know the vault's feed epoch e (its anchor), as a restart into e
// that KyDrive no longer holds left it.
func witnessEpoch(t *testing.T, v *uploadVault, e int64) {
	t.Helper()
	membership := v.receipts[0].Log
	log := vault.FeedLog(membership, e)
	anchor, err := vault.SignReceipt(v.publisher, log, vault.FeedAnchor(membership, e))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.witness.Advance(t.Context(), log, []vault.Receipt{anchor}); err != nil {
		t.Fatal(err)
	}
}

// selfCheckRow is the recorded sweep: status, completed_ms and divergent.
func selfCheckRow(t *testing.T, v *uploadVault) (status string, completed, divergent int64) {
	t.Helper()
	db := testdb.Open(t, v.cfg.Database)
	if err := db.QueryRowContext(t.Context(), `SELECT status,completed_ms,divergent FROM drive_vault_selfcheck WHERE id=1`).Scan(&status, &completed, &divergent); err != nil {
		t.Fatal(err)
	}
	return status, completed, divergent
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
	if c := selfCheck(t, v); c.Divergent != 0 || c.CheckErrors != 0 {
		t.Fatalf("unforwarded feed: %+v", c)
	}
	v.forwardFeed(v.ed, 0)
	if c := sweepAt(t, v, onWindow(v.head.Vault)); c.Divergent != 0 || c.RestoreMarked != 0 {
		t.Fatalf("forwarded feed, whole window probed: %+v", c)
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
	// A checkpoint whose signature does not verify is a check error, not a verdict.
	other := *forged
	other.Signature = append([]byte(nil), other.Signature...)
	other.Signature[0] ^= 1
	forged = &other
	if c := selfCheck(t, v); c.CheckErrors != 1 || c.Divergent != 0 {
		t.Fatalf("bad signature: %+v", c)
	}
}

// TestVaultSelfCheckSkippedEpochs (council #314 r1): KyDrive restored to epoch E after the witness
// saw a restart from E straight to E+2 (E+1 skipped as lost whole), with E's checkpoint unchanged,
// diverges as soon as the window is probed: every sweep for a fenced vault, and on the rotation
// for any other. A budget too small for the window defers it and says so.
func TestVaultSelfCheckSkippedEpochs(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	f := uuid.NewString()
	v.create(vault.FileItem, f, "", "f", 204)
	serveWitness(t, v, nil)
	v.forwardFeed(v.ed, 0)
	witnessEpoch(t, v, 2)
	if c := selfCheck(t, v); c.Divergent != 0 {
		t.Fatalf("E+2 is outside this sweep's probes, E+1 is absent: %+v", c)
	}
	if c := sweepAt(t, v, onWindow(v.head.Vault)); c.Divergent != 1 {
		t.Fatalf("rotation sweep, witness knows E+2: %+v", c)
	}
	d := v.st.Drive()
	c, err := d.CheckVaultFeeds(t.Context(), drive.VaultSelfCheckInput{Fetch: vault.WitnessGetter(v.cfg.Vault.WitnessURL, nil, 5*time.Second),
		Witness: v.cfg.Vault.Witness, Sweep: onWindow(v.head.Vault), WindowBudget: 10})
	if err != nil || c.Divergent != 0 || !c.WindowsDeferred {
		t.Fatalf("a budget below the window defers it: %+v %v", c, err)
	}
	// A restore reset fences the feed: its window is probed on every sweep.
	db := testdb.Open(t, v.cfg.Database)
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_vaults SET feed_restored=? WHERE id=?`, time.Now().UnixMilli(), v.head.Vault); err != nil {
		t.Fatal(err)
	}
	if c := selfCheck(t, v); c.Divergent != 1 {
		t.Fatalf("fenced vault, any sweep: %+v", c)
	}
	// The last epoch a restart from E may name, E+64, is inside the window; E+65 is not.
	w := newUploadVault(t)
	w.create(vault.FileItem, uuid.NewString(), "", "f", 204)
	serveWitness(t, w, nil)
	witnessEpoch(t, w, vault.MaxFeedEpochSkip)
	if c := sweepAt(t, w, onWindow(w.head.Vault)); c.Divergent != 1 {
		t.Fatalf("witness knows E+64: %+v", c)
	}
}

// TestVaultSelfCheckPollFailure: a witness that does not answer is a check error, and errors on
// two sweeps running alert.
func TestVaultSelfCheckPollFailure(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	serveWitness(t, v, func(w http.ResponseWriter, _ *http.Request) bool {
		http.Error(w, "witness unavailable", http.StatusServiceUnavailable)
		return true
	})
	first := selfCheck(t, v)
	if first.CheckErrors != 1 || first.Divergent != 0 {
		t.Fatalf("poll failure: %+v", first)
	}
	v.cfg.Vault.WitnessURL = "http://127.0.0.1:1"
	if c := api.VaultSelfCheckPassForTest(v.srv, t.Context(), 0, first); c.Status != drive.SelfCheckOK || c.CheckErrors != 1 {
		t.Fatalf("unreachable witness: %+v", c)
	}
}

// TestVaultSelfCheckRestore (§10 self-check): a vault restored behind the witness diverges until
// its restart; after it, the acknowledged loss agrees; a witness that knows the epoch after
// KyDrive's (KyDrive restored to E while the witness knows E+1), or that lost a past epoch's
// checkpoint, diverges. The operator signals follow the feed's fence and epochs.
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
	if c := selfCheck(t, v); c.Divergent != 1 || c.FencedStale {
		t.Fatalf("restored vault: %+v", c)
	}
	n := s.notice(nil)
	s.load(n)
	s.post(s.restart(s.lost.Head, 1, n.Digest()), s.fresh(), 204)
	if c := sweepAt(t, v, onWindow(s.head0())); c.Divergent != 0 || c.CheckErrors != 0 || c.EpochsHigh {
		t.Fatalf("after the restart: %+v", c)
	}

	// The witness forgot epoch 0, whose checkpoint the restart was accepted under.
	hide = s.lost.Head.Log
	if c := selfCheck(t, v); c.Divergent != 1 {
		t.Fatalf("missing past checkpoint: %+v", c)
	}
	hide = ""

	// Epoch 2 witnessed while KyDrive's feed is at epoch 1.
	witnessEpoch(t, v, 2)
	if c := selfCheck(t, v); c.Divergent != 1 {
		t.Fatalf("witness knows epoch E+1: %+v", c)
	}

	// A feed fenced for over a day, and a vault at the epoch alert.
	db := testdb.Open(t, v.cfg.Database)
	for _, q := range []string{
		`UPDATE drive_vault_feed SET epoch=32 WHERE kind='restart'`,
		`UPDATE drive_vaults SET feed_restored=1`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if c := selfCheck(t, v); !c.EpochsHigh || !c.FencedStale {
		t.Fatalf("operator signals: %+v", c)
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

// TestVaultSelfCheckRecorded: a completed sweep moves the recorded completion time and counts; a
// pass without a witness URL records not_checked and a sweep past its deadline (a witness that
// holds the connection open) records timeout, neither moving the completion time, so the
// monitor's stale-sweep alert fires.
func TestVaultSelfCheckRecorded(t *testing.T) {
	v := newUploadVault(t)
	v.create(vault.FileItem, uuid.NewString(), "", "f", 204)
	hold := false
	serveWitness(t, v, func(w http.ResponseWriter, r *http.Request) bool {
		if hold {
			<-r.Context().Done()
			return true
		}
		return false
	})
	first := selfCheck(t, v)
	status, completed, _ := selfCheckRow(t, v)
	if status != drive.SelfCheckOK || completed != first.CompletedMS {
		t.Fatalf("completed sweep recorded as %s at %d, want %d", status, completed, first.CompletedMS)
	}

	url := v.cfg.Vault.WitnessURL
	v.cfg.Vault.WitnessURL = ""
	if c := api.VaultSelfCheckPassForTest(v.srv, t.Context(), 0, first); c.Status != drive.SelfCheckNotChecked || c.Divergent != 0 {
		t.Fatalf("no witness URL: %+v", c)
	}
	if status, got, _ := selfCheckRow(t, v); status != drive.SelfCheckNotChecked || got != completed {
		t.Fatalf("no witness URL recorded as %s, completion %d (was %d)", status, got, completed)
	}

	v.cfg.Vault.WitnessURL, hold = url, true
	undo := api.SetVaultSelfCheckDeadlineForTest(300 * time.Millisecond)
	defer undo()
	start := time.Now()
	c := api.VaultSelfCheckPassForTest(v.srv, t.Context(), 0, first)
	if c.Status != drive.SelfCheckTimeout || c.Duration < 300*time.Millisecond || time.Since(start) > 10*time.Second {
		t.Fatalf("held witness: %+v after %s", c, time.Since(start))
	}
	if status, got, _ := selfCheckRow(t, v); status != drive.SelfCheckTimeout || got != completed {
		t.Fatalf("timeout recorded as %s, completion %d (was %d)", status, got, completed)
	}
}

// TestVaultSelfCheckExportsOnlyTotals: the job's log lines carry only the four approved values
// (and the sweep's duration) and count-free ALERT lines; nothing names a vault, an org, a log or a
// head. Not parallel: it captures the process log.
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
	url := v.cfg.Vault.WitnessURL
	v.cfg.Vault.WitnessURL = "http://127.0.0.1:1"
	api.VaultSelfCheckPassForTest(v.srv, t.Context(), 0, drive.VaultSelfCheck{CheckErrors: 1})
	v.cfg.Vault.WitnessURL = ""
	api.VaultSelfCheckPassForTest(v.srv, t.Context(), 0, drive.VaultSelfCheck{})
	log.SetOutput(os.Stderr)
	if first.Divergent != 1 {
		t.Fatalf("the scene did not diverge: %+v", first)
	}
	logged := out.String()
	for _, want := range []string{"[VAULT] self-check: ok in ", "divergent=1 restore_marked=0 check_errors=0",
		"[VAULT] ALERT self-check: vaults diverge", "[VAULT] ALERT self-check: vault checks failed on two sweeps running",
		"[VAULT] ALERT self-check: not checked: KYDRIVE_VAULT_WITNESS_URL is not set"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log lacks %q:\n%s", want, logged)
		}
	}
	summary := regexp.MustCompile(`^\[VAULT\] self-check: ok in [0-9.]+[µnm]?s: divergent=\d+ restore_marked=\d+ check_errors=\d+$`)
	for _, line := range strings.Split(strings.TrimSpace(logged), "\n") {
		line = regexp.MustCompile(`^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d `).ReplaceAllString(line, "")
		switch {
		case !strings.Contains(line, "self-check"):
		case strings.HasPrefix(line, "[VAULT] ALERT self-check: "):
			if regexp.MustCompile(`self-check: \d`).MatchString(line) {
				t.Errorf("an ALERT line carries a count: %q", line)
			}
		case !summary.MatchString(line):
			t.Errorf("a self-check line outside the contract: %q", line)
		}
	}
	membership := v.receipts[0].Log
	secrets := map[string]string{
		"vault": s.head0(), "membership log": membership, "feed log": vault.FeedLog(membership, 0),
		"next feed log": vault.FeedLog(membership, 1), "restored head": s.head.Hash, "witness head": s.lost.Head.Hash,
		"notice": n.Digest(), "restore id": n.RestoreID, "witness origin": strings.TrimPrefix(url, "http://"),
	}
	for what, value := range secrets {
		if strings.Contains(logged, value) {
			t.Errorf("the %s (%s) left the self-check", what, value)
		}
	}
}
