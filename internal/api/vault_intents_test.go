package api_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

func newIntent(t *testing.T, base vault.Head) drive.VaultIntent {
	t.Helper()
	return intentAt(t, base, time.Now())
}

// intentAt makes an intent as a device does: its creation time in Unix milliseconds as 12 hex
// digits, then 80 random bits.
func intentAt(t *testing.T, base vault.Head, at time.Time) drive.VaultIntent {
	t.Helper()
	random := make([]byte, 10)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("%012x", at.UnixMilli()) + hex.EncodeToString(random)
	if !drive.ValidIntentID(id) || !drive.IntentTime(id).Equal(time.UnixMilli(at.UnixMilli())) {
		t.Fatalf("intent ID %s", id)
	}
	return drive.VaultIntent{ID: id, Base: base}
}

// cancelIntent calls the cancel route and returns its answer.
func (v *uploadVault) cancelIntent(d *signer, id string, want int) drive.IntentOutcome {
	v.t.Helper()
	w := v.call(d, "POST", "/api/vaults/"+v.head.Vault+"/intents/"+id+"/cancel", nil, want)
	var out drive.IntentOutcome
	if want == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			v.t.Fatal(err)
		}
	}
	return out
}

// heldGate passes the first n bytes, then blocks until release is closed.
type heldGate struct {
	r       io.Reader
	n       int
	reached chan struct{}
	release chan struct{}
}

func (g *heldGate) Read(p []byte) (int, error) {
	if g.n == 0 {
		if g.reached != nil {
			close(g.reached)
			g.reached = nil
		}
		<-g.release
		return g.r.Read(p)
	}
	if len(p) > g.n {
		p = p[:g.n]
	}
	k, err := g.r.Read(p)
	g.n -= k
	return k, err
}

// heldWrite starts a single-request version PUT carrying intent whose body stops before its
// last bytes, past the device signature's buffered prefix and the write's preflight, so the
// write is held in the server before its commit. It returns once the server is reading the
// held body; closing release lets it finish, and done yields its response.
func (v *uploadVault) heldWrite(file string, number int64, intent drive.VaultIntent) (release chan struct{}, done chan *httptest.ResponseRecorder) {
	v.t.Helper()
	// More than the 1 MiB the device signature buffers before the handler runs.
	body := v.seal(bytes.Repeat([]byte("held version "), 1<<17))
	r := v.revision("usr_upmgr", v.mgrKey, file, number, vault.Digest(body), int64(len(body)))
	req := v.mgrA.request("PUT", "/api/vaults/"+r.Vault+"/files/"+file+"/versions/"+itoa(number), body,
		"KyDrive-Vault-Revision", header(r), "KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", header(intent))
	release, reached := make(chan struct{}), make(chan struct{})
	req.Body = io.NopCloser(&heldGate{r: bytes.NewReader(body), n: len(body) - 1024, reached: reached, release: release})
	done = make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- serve(v.srv, req) }()
	select {
	case <-reached:
	case w := <-done:
		v.t.Fatalf("held write finished early: %d %s", w.Code, w.Body)
	case <-time.After(30 * time.Second):
		v.t.Fatal("held write never reached its body")
	}
	return release, done
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// TestVaultWriteIntentDelayedCommit (rollback spec §10, server cases a and b): a device's write
// carries an intent on feed head B and is held in the server, its response lost. The device
// reloads and sees head B, so reconciliation keeps the intent and asks KyDrive to cancel it.
// (a) The cancel wins: KyDrive answers cancelled, every time, and the released write is
// refused in its commit. (b) The write commits first: the cancel answers committed with
// exactly the head H the device computes and the real witness accepts, so H can be published.
func TestVaultWriteIntentDelayedCommit(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*uploadVault, string, vault.Head) {
		v := newUploadVault(t)
		file := uuid.NewString()
		v.place(file)
		base := v.forwardFeed(v.ed, 0).Head
		if head, _ := v.feedHead(v.ed); head != base {
			t.Fatalf("feed head %+v, witness %+v", head, base)
		}
		return v, file, base
	}

	t.Run("a cancel before the commit refuses the write", func(t *testing.T) {
		t.Parallel()
		v, file, base := setup(t)
		intent := newIntent(t, base)
		release, done := v.heldWrite(file, 1, intent)
		// The device reloads: the feed and the witness still name B.
		if head, _ := v.feedHead(v.mgrB); head != base {
			t.Fatalf("held write moved the feed: %+v", head)
		}
		if out := v.cancelIntent(v.mgrB, intent.ID, 200); out.State != drive.IntentCancelled || out.Head != nil {
			t.Fatalf("cancel: %+v", out)
		}
		close(release)
		if w := <-done; w.Code != 409 {
			t.Fatalf("released write: %d %s", w.Code, w.Body)
		}
		if head, _ := v.feedHead(v.ed); head != base {
			t.Fatalf("refused write moved the feed: %+v", head)
		}
		if cp := v.forwardFeed(v.ed, 0); cp.Head != base {
			t.Fatalf("witness moved: %+v", cp.Head)
		}
		if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions WHERE file_id=?`, file); n != 0 {
			t.Fatalf("%d versions stored", n)
		}
		// Repeating the cancel gives the same answer; the intent stays unusable.
		if out := v.cancelIntent(v.mgrA, intent.ID, 200); out.State != drive.IntentCancelled {
			t.Fatalf("second cancel: %+v", out)
		}
		body := v.seal([]byte("again"))
		r := v.revision("usr_upmgr", v.mgrKey, file, 1, vault.Digest(body), int64(len(body)))
		v.call(v.mgrA, "PUT", "/api/vaults/"+r.Vault+"/files/"+file+"/versions/1", body, 409,
			"KyDrive-Vault-Revision", header(r), "KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", header(intent))
		// A tree statement or an upload completion carrying it is refused too.
		op := v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString())
		v.call(v.mgrA, "POST", "/api/vaults/"+op.Vault+"/items/"+op.File, vaultJSON(map[string]any{"op": op, "checkpoint": v.cp}), 409,
			"KyDrive-Vault-Intent", header(intent))
		u := v.open(v.mgrA, r, 201)
		v.chunk(v.mgrA, u.ID, 0, body, u.Size, 204)
		v.call(v.mgrA, "POST", "/api/vault-uploads/"+u.ID+"/complete", nil, 409,
			"KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", header(intent))
		// Its session went with it, before its room is needed again.
		if n := v.count(`SELECT COUNT(*) FROM drive_vault_uploads`); n != 0 {
			t.Fatalf("%d upload sessions left", n)
		}
		u = v.open(v.mgrA, r, 201)
		v.chunk(v.mgrA, u.ID, 0, body, u.Size, 204)
		// The same write under a new intent on B commits.
		fresh := newIntent(t, base)
		v.call(v.mgrA, "POST", "/api/vault-uploads/"+u.ID+"/complete", nil, 204,
			"KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", header(fresh))
		head, _ := v.feedHead(v.ed)
		if out := v.cancelIntent(v.mgrA, fresh.ID, 200); out.State != drive.IntentCommitted || out.Head == nil || *out.Head != head {
			t.Fatalf("cancel after commit: %+v, feed head %+v", out, head)
		}
	})

	t.Run("b a commit before the cancel is answered with its head", func(t *testing.T) {
		t.Parallel()
		v, file, base := setup(t)
		intent := newIntent(t, base)
		release, done := v.heldWrite(file, 1, intent)
		if head, _ := v.feedHead(v.mgrB); head != base {
			t.Fatalf("held write moved the feed: %+v", head)
		}
		close(release)
		<-done // its response is lost to the device
		out := v.cancelIntent(v.mgrB, intent.ID, 200)
		if out.State != drive.IntentCommitted || out.Head == nil {
			t.Fatalf("cancel: %+v", out)
		}
		h := *out.Head
		if head, _ := v.feedHead(v.ed); head != h || h.Sequence != base.Sequence+1 || h.Log != base.Log {
			t.Fatalf("committed %+v, feed head %+v, base %+v", h, head, base)
		}
		// The device publishes H: the real witness accepts exactly it.
		if cp := v.forwardFeed(v.ed, 0); cp.Head != h {
			t.Fatalf("witness %+v, committed %+v", cp.Head, h)
		}
		if again := v.cancelIntent(v.mgrA, intent.ID, 200); again.State != drive.IntentCommitted || *again.Head != h {
			t.Fatalf("second cancel: %+v", again)
		}
	})
}

// TestVaultWriteIntentRules: an intent commits only on its base head, once; a malformed one is
// refused; another account cannot read or settle it; outcomes are pruned after retention.
func TestVaultWriteIntentRules(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file := uuid.NewString()
	v.place(file)
	base, _ := v.feedHead(v.ed)
	bodies := map[int64][]byte{}
	put := func(number int64, intentHeader string, want int) {
		t.Helper()
		if bodies[number] == nil {
			bodies[number] = v.seal([]byte("v" + itoa(number)))
		}
		body := bodies[number]
		r := v.revision("usr_upmgr", v.mgrKey, file, number, vault.Digest(body), int64(len(body)))
		v.call(v.mgrA, "PUT", "/api/vaults/"+r.Vault+"/files/"+file+"/versions/"+itoa(number), body, want,
			"KyDrive-Vault-Revision", header(r), "KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", intentHeader)
	}
	// Malformed intents.
	bad := newIntent(t, base)
	bad.ID = "NOT-HEX"
	put(1, header(bad), 400)
	put(1, "%%%", 400)
	noBase := newIntent(t, vault.Head{})
	put(1, header(noBase), 400)
	v.cancelIntent(v.mgrA, "short", 400)

	// A stale base is a conflict, and records nothing.
	stale := newIntent(t, base)
	stale.Base.Sequence--
	put(1, header(stale), 409)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_intents`); n != 0 {
		t.Fatalf("%d intents recorded by a refused write", n)
	}
	// On its base it commits; a retry of the same write and intent is answered as before.
	first := newIntent(t, base)
	put(1, header(first), 204)
	put(1, header(first), 204)
	// The intent is spent: another write under it is refused even on the new head.
	head, _ := v.feedHead(v.ed)
	reused := first
	reused.Base = head
	put(2, header(reused), 409)
	// A tree statement on its base commits and records its head.
	tree := newIntent(t, head)
	op := v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString())
	v.call(v.mgrA, "POST", "/api/vaults/"+op.Vault+"/items/"+op.File, vaultJSON(map[string]any{"op": op, "checkpoint": v.cp}), 204,
		"KyDrive-Vault-Intent", header(tree))
	v.advance(op, 204)
	after, _ := v.feedHead(v.ed)
	if out := v.cancelIntent(v.mgrA, tree.ID, 200); out.State != drive.IntentCommitted || *out.Head != after {
		t.Fatalf("tree intent: %+v, head %+v", out, after)
	}
	// Another member neither reads nor settles it.
	v.cancelIntent(v.ed, first.ID, 404)
	v.cancelIntent(v.ed, tree.ID, 404)
	// The intent header is covered by the device signature: changing it after signing fails.
	body := v.seal([]byte("tampered"))
	r := v.revision("usr_upmgr", v.mgrKey, file, 2, vault.Digest(body), int64(len(body)))
	req := v.mgrA.request("PUT", "/api/vaults/"+r.Vault+"/files/"+file+"/versions/2", body,
		"KyDrive-Vault-Revision", header(r), "KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", header(newIntent(t, after)))
	req.Header.Del("KyDrive-Vault-Intent")
	if w := serve(v.srv, req); w.Code != 401 && w.Code != 403 {
		t.Fatalf("unsigned intent change: %d %s", w.Code, w.Body)
	}

	// Retention: outcomes go only once their IDs' time is past the retention.
	if err := v.st.Drive().PruneVaultIntents(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_intents`); n != 2 {
		t.Fatalf("%d intents after pruning nothing old", n)
	}
	if err := v.st.Drive().PruneVaultIntents(t.Context(), time.Now().Add(drive.VaultIntentRetention+time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_intents`); n != 0 {
		t.Fatalf("%d intents after pruning all", n)
	}
}

// TestVaultWriteIntentSurvivesPrune (council round 1): pruning an outcome never lets the write
// it settled commit. A write's intent must be younger than the write window, which the
// outcome retention outlasts, so a pruned tombstone's intent is already too old to commit. A
// cancel of an unknown intent older than the retention answers expired and records nothing.
func TestVaultWriteIntentSurvivesPrune(t *testing.T) {
	t.Parallel()
	if drive.VaultIntentRetention <= drive.VaultIntentWriteWindow+10*time.Minute {
		t.Fatalf("retention %v must outlive the write window %v", drive.VaultIntentRetention, drive.VaultIntentWriteWindow)
	}
	v := newUploadVault(t)
	file := uuid.NewString()
	v.place(file)
	base, _ := v.feedHead(v.ed)
	body := v.seal([]byte("late"))
	put := func(in drive.VaultIntent, want int) {
		t.Helper()
		r := v.revision("usr_upmgr", v.mgrKey, file, 1, vault.Digest(body), int64(len(body)))
		v.call(v.mgrA, "PUT", "/api/vaults/"+r.Vault+"/files/"+file+"/versions/1", body, want,
			"KyDrive-Vault-Revision", header(r), "KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", header(in))
	}
	now := time.Now()
	// An intent past the write window, cancelled: refused while its tombstone is kept, and
	// still refused after the tombstone is pruned, with the feed still at its base.
	late := intentAt(t, base, now.Add(-drive.VaultIntentWriteWindow-time.Hour))
	if out := v.cancelIntent(v.mgrA, late.ID, 200); out.State != drive.IntentCancelled {
		t.Fatalf("cancel: %+v", out)
	}
	put(late, 409)
	db := testdb.Open(t, v.cfg.Database)
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_vault_intents SET intent_ms=intent_ms-? WHERE intent_id=?`,
		(drive.VaultIntentRetention + time.Hour).Milliseconds(), late.ID); err != nil {
		t.Fatal(err)
	}
	if err := v.st.Drive().PruneVaultIntents(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_intents WHERE intent_id=?`, late.ID); n != 0 {
		t.Fatalf("tombstone not pruned: %d", n)
	}
	if head, _ := v.feedHead(v.ed); head != base {
		t.Fatalf("feed moved: %+v", head)
	}
	put(late, 409)
	for _, path := range []string{"items", "upload"} {
		switch path {
		case "items":
			op := v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString())
			v.call(v.mgrA, "POST", "/api/vaults/"+op.Vault+"/items/"+op.File, vaultJSON(map[string]any{"op": op, "checkpoint": v.cp}), 409,
				"KyDrive-Vault-Intent", header(late))
		case "upload":
			r := v.revision("usr_upmgr", v.mgrKey, file, 1, vault.Digest(body), int64(len(body)))
			u := v.open(v.mgrA, r, 201)
			v.chunk(v.mgrA, u.ID, 0, body, u.Size, 204)
			v.call(v.mgrA, "POST", "/api/vault-uploads/"+u.ID+"/complete", nil, 409,
				"KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", header(late))
			v.call(v.mgrA, "DELETE", "/api/vault-uploads/"+u.ID, nil, 404) // the refusal ended it
		}
	}
	// Its cancel is still answered truthfully: younger than the retention, it never committed.
	if out := v.cancelIntent(v.mgrA, late.ID, 200); out.State != drive.IntentCancelled {
		t.Fatalf("cancel after prune: %+v", out)
	}

	// An unknown intent older than the retention: expired, nothing recorded, write refused.
	old := intentAt(t, base, now.Add(-drive.VaultIntentRetention-time.Hour))
	for range 2 {
		if out := v.cancelIntent(v.mgrA, old.ID, 200); out.State != drive.IntentExpired || out.Head != nil {
			t.Fatalf("cancel of an expired intent: %+v", out)
		}
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_intents WHERE intent_id=?`, old.ID); n != 0 {
		t.Fatalf("expired intent recorded: %d", n)
	}
	put(old, 409)

	// An intent dated past the clock skew is invalid for writes and cancels.
	future := intentAt(t, base, now.Add(10*time.Minute))
	put(future, 400)
	v.cancelIntent(v.mgrA, future.ID, 400)

	// Inside the window, on its base, it commits.
	recent := intentAt(t, base, now.Add(-drive.VaultIntentWriteWindow+time.Hour))
	put(recent, 204)
	head, _ := v.feedHead(v.ed)
	if out := v.cancelIntent(v.mgrA, recent.ID, 200); out.State != drive.IntentCommitted || *out.Head != head {
		t.Fatalf("recent intent: %+v, head %+v", out, head)
	}
	// Its retry, after the window, is still answered from the committed outcome.
	put(recent, 204)
}

// TestVaultWriteIntentFutureIDAtTheRetentionBoundary (council round 2): an ID dated up to the
// clock skew ahead commits, and its committed outcome is never pruned while a cancel would
// still call the ID young. Past the old commit-time cutoff the cancel still answers committed;
// once the outcome may go, it answers expired. It never answers cancelled for it.
func TestVaultWriteIntentFutureIDAtTheRetentionBoundary(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file := uuid.NewString()
	v.place(file)
	base, _ := v.feedHead(v.ed)
	committedAt := time.Now()
	intent := intentAt(t, base, committedAt.Add(5*time.Minute-time.Second))
	body := v.seal([]byte("future"))
	r := v.revision("usr_upmgr", v.mgrKey, file, 1, vault.Digest(body), int64(len(body)))
	v.call(v.mgrA, "PUT", "/api/vaults/"+r.Vault+"/files/"+file+"/versions/1", body, 204,
		"KyDrive-Vault-Revision", header(r), "KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", header(intent))
	head, _ := v.feedHead(v.ed)

	d := v.st.Drive()
	defer d.SetClock(nil)
	idTime := drive.IntentTime(intent.ID)
	for _, step := range []struct {
		name string
		at   time.Time
		want string
	}{
		{"just past the commit-time cutoff", committedAt.Add(drive.VaultIntentRetention + 2*time.Second), drive.IntentCommitted},
		{"the last moment the ID is young", idTime.Add(drive.VaultIntentRetention), drive.IntentCommitted},
		{"the ID just past the retention", idTime.Add(drive.VaultIntentRetention + time.Second), drive.IntentCommitted},
		{"within the prune margin", idTime.Add(drive.VaultIntentRetention + 9*time.Minute), drive.IntentCommitted},
		{"after the outcome may go", idTime.Add(drive.VaultIntentRetention + 11*time.Minute), drive.IntentExpired},
	} {
		at := step.at
		d.SetClock(func() time.Time { return at })
		if err := d.PruneVaultIntents(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		out, err := d.CancelVaultIntent(t.Context(), "usr_upmgr", v.head.Vault, intent.ID)
		if err != nil || out.State != step.want {
			t.Fatalf("%s: %+v, %v; want %s", step.name, out, err, step.want)
		}
		if out.State == drive.IntentCommitted && *out.Head != head {
			t.Fatalf("%s: head %+v, want %+v", step.name, *out.Head, head)
		}
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_intents WHERE intent_id=?`, intent.ID); n != 0 {
		t.Fatalf("expired cancel recorded %d rows", n)
	}
}
