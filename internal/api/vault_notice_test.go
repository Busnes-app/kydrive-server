package api_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// noticeScene is a vault restored from a backup the witness is ahead of, with its membership
// replayed, ready for a restart, on a server that trusts one operator restore key.
type noticeScene struct {
	*uploadVault
	operator *hybridsig.PrivateKey
	head     vault.Head       // the restored feed's head
	lost     vault.Checkpoint // the witness's head of epoch 0
	receipts []vault.Receipt  // epoch 0's receipts before the restore
}

func newNoticeScene(t *testing.T) *noticeScene {
	t.Helper()
	s := &noticeScene{uploadVault: newUploadVault(t), operator: mustHybrid(t)}
	v := s.uploadVault
	v.cfg.Vault.Deployment = "krotri-staging"
	v.cfg.Vault.RestoreKeys = []*hybridsig.PublicKey{s.operator.Public()}
	f := uuid.NewString()
	v.create(vault.FileItem, f, "", "f", 204)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 1, v.seal([]byte("one")))
	db := testdb.Open(t, v.cfg.Database)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	tables := []string{"drive_vault_feed", "drive_vault_versions", "drive_vault_file_states", "drive_vault_nonces", "drive_vault_version_purges"}
	exec(`CREATE TABLE backup_drive_vaults AS SELECT * FROM drive_vaults WHERE id=?`, v.head.Vault)
	for _, table := range tables {
		exec(`CREATE TABLE backup_`+table+` AS SELECT * FROM `+table+` WHERE vault_id=?`, v.head.Vault)
	}
	backupTree := v.tree
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 2, v.seal([]byte("two")))
	v.create(vault.FolderItem, uuid.NewString(), "", "g", 204)
	v.forwardFeed(v.ed, 0)
	s.receipts = v.feedReceipts(v.ed, 0, 0, 200).Receipts
	for _, table := range tables {
		exec(`DELETE FROM `+table+` WHERE vault_id=?`, v.head.Vault)
		exec(`INSERT INTO ` + table + ` SELECT * FROM backup_` + table)
	}
	var feedSeq, feedHeadSeq, feedEpoch, feedLinkSeq, treeSeq int64
	var feedHeadHash, treeHash string
	if err := db.QueryRowContext(t.Context(), `SELECT feed_sequence,feed_head_seq,feed_epoch,feed_link_seq,feed_head_hash,tree_sequence,tree_hash FROM backup_drive_vaults`).Scan(&feedSeq, &feedHeadSeq, &feedEpoch, &feedLinkSeq, &feedHeadHash, &treeSeq, &treeHash); err != nil {
		t.Fatal(err)
	}
	resetAt := time.Now().Add(-time.Second).UnixMilli()
	exec(`UPDATE drive_vaults SET feed_sequence=?,feed_head_seq=?,feed_epoch=?,feed_link_seq=?,feed_head_hash=?,tree_sequence=?,tree_hash=?,restored=?,feed_restored=? WHERE id=?`, feedSeq, feedHeadSeq, feedEpoch, feedLinkSeq, feedHeadHash, treeSeq, treeHash, resetAt, resetAt, v.head.Vault)
	v.tree = backupTree
	fresh, err := v.witness.Current(t.Context(), v.receipts[0].Log)
	if err != nil {
		t.Fatal(err)
	}
	v.call(v.mgrA, "POST", "/api/vaults/"+v.head.Vault+"/replay", vaultJSON(vault.Replay{Checkpoint: fresh}), 200)
	v.cp = fresh
	s.head, _ = v.feedHead(v.ed)
	s.lost = v.forwardFeed(v.ed, 0)
	if s.lost.Head.Sequence <= s.head.Sequence {
		t.Fatalf("the witness is not ahead: %+v, restored %+v", s.lost.Head, s.head)
	}
	return s
}

// notice is the operator's notice for this restore, edited by change before it is signed.
func (s *noticeScene) notice(change func(*vault.RestoreNotice)) vault.RestoreNotice {
	s.t.Helper()
	n := vault.RestoreNotice{RestoreID: strings.ReplaceAll(uuid.NewString(), "-", ""), Deployment: "krotri-staging", Org: drive.DefaultOrg, Vault: s.head0(),
		From: s.head, Lost: s.lost.Head, Epoch: 1, Checkpoint: s.lost, ExpiresMS: s.lost.IssuedMS + vault.MaxNoticeLifetime.Milliseconds()}
	if change != nil {
		change(&n)
	}
	signed, err := n.Sign(s.operator)
	if err != nil {
		s.t.Fatal(err)
	}
	return signed
}

func (s *noticeScene) head0() string { return s.uploadVault.head.Vault }

func (s *noticeScene) load(notices ...vault.RestoreNotice) {
	s.t.Helper()
	if _, err := s.st.Drive().LoadVaultNotices(s.t.Context(), notices, s.cfg.Vault.NoticeTrust(), s.cfg.Vault.Witness); err != nil {
		s.t.Fatal(err)
	}
}

func (s *noticeScene) restart(lost vault.Head, epoch int64, notice string) vault.FeedRestart {
	s.t.Helper()
	v := s.uploadVault
	r, err := vault.FeedRestart{Document: vault.Document{Org: drive.DefaultOrg, Vault: s.head0(), File: s.head0(),
		Generation: v.head.State.Generation, Head: v.cp.Head, Signer: "usr_upmgr"}, From: s.head, Lost: lost, Epoch: epoch, Notice: notice}.Sign(v.mgrKey)
	if err != nil {
		s.t.Fatal(err)
	}
	return r
}

func (s *noticeScene) post(r vault.FeedRestart, feed vault.Checkpoint, want int) {
	s.t.Helper()
	s.call(s.mgrA, "POST", "/api/vaults/"+s.head0()+"/feed/restart", vaultJSON(map[string]any{"restart": r, "checkpoint": s.cp, "feed_checkpoint": feed}), want)
}

func (s *noticeScene) fresh() vault.Checkpoint {
	s.t.Helper()
	cp, err := s.witness.Current(s.t.Context(), s.lost.Head.Log)
	if err != nil {
		s.t.Fatal(err)
	}
	return cp
}

// TestVaultRestartNotice (§10 restore, on the server): KyDrive stores an operator batch and
// serves it to members, and accepts a noticed restart only when the notice is exactly the
// restart's (vault, From, Lost, Epoch), unexpired by witness time, with the restart's fresh
// checkpoint carrying the embedded one's restored_ms. The accepted restart is queued for the
// fleet monitor's event log.
func TestVaultRestartNotice(t *testing.T) {
	t.Parallel()
	s := newNoticeScene(t)
	good := s.notice(nil)
	otherEpoch := s.notice(func(n *vault.RestoreNotice) { n.Epoch = 2 })
	expired := s.notice(func(n *vault.RestoreNotice) { n.ExpiresMS = n.Checkpoint.IssuedMS + 1 })
	// A notice signed by an unconfigured key, or for another deployment, is not loaded at all.
	for name, bad := range map[string]vault.RestoreNotice{
		"other key": func() vault.RestoreNotice {
			n, _ := s.notice(nil).Sign(mustHybrid(t))
			return n
		}(),
		"other deployment": s.notice(func(n *vault.RestoreNotice) { n.Deployment = "krotri-production" }),
		"unknown vault":    s.notice(func(n *vault.RestoreNotice) { n.Vault = uuid.NewString() }),
	} {
		if _, err := s.st.Drive().LoadVaultNotices(t.Context(), []vault.RestoreNotice{good, bad}, s.cfg.Vault.NoticeTrust(), s.cfg.Vault.Witness); err == nil {
			t.Errorf("%s: batch loaded", name)
		}
	}
	var page struct {
		Notices []vault.RestoreNotice `json:"notices"`
	}
	if err := json.Unmarshal(s.call(s.ed, "GET", "/api/vaults/"+s.head0()+"/notices", nil, 200).Body.Bytes(), &page); err != nil || len(page.Notices) != 0 {
		t.Fatalf("a refused batch left notices: %+v %v", page, err)
	}
	s.load(good, otherEpoch, expired)
	s.load(good) // the same notice again is no change
	if err := json.Unmarshal(s.call(s.ed, "GET", "/api/vaults/"+s.head0()+"/notices", nil, 200).Body.Bytes(), &page); err != nil || len(page.Notices) != 3 {
		t.Fatalf("notices served to a member: %d %v", len(page.Notices), err)
	}
	time.Sleep(5 * time.Millisecond) // the fresh checkpoint is issued after expired's expiry

	// Refused: a notice for another epoch, an expired one, a restart whose Lost is not the
	// notice's (with the witness's own head refused before the notice is even read).
	s.post(s.restart(s.lost.Head, 1, otherEpoch.Digest()), s.fresh(), 409)
	s.post(s.restart(s.lost.Head, 1, expired.Digest()), s.fresh(), 409)
	shorter := s.lost.Head
	shorter.Sequence--
	shorter.Hash = vault.Digest([]byte("shorter"))
	s.post(s.restart(shorter, 1, good.Digest()), s.fresh(), 409)

	// Another vault's notice is not this vault's.
	other := newNoticeScene(t)
	foreign := other.notice(nil)
	other.load(foreign)
	s.post(s.restart(s.lost.Head, 1, foreign.Digest()), s.fresh(), 409)

	s.post(s.restart(s.lost.Head, 1, good.Digest()), s.fresh(), 204)
	reports, err := s.st.Drive().PendingVaultRestartReports(t.Context(), 10)
	if err != nil || len(reports) != 1 || reports[0].Notice != good.Digest() || reports[0].Vault != s.head0() {
		t.Fatalf("restart reports %+v %v", reports, err)
	}
	after, _ := s.feedHead(s.ed)
	if reports[0].Link != after.Hash {
		t.Fatalf("report link %s, restart link %s", reports[0].Link, after.Hash)
	}
	// Single use: the same notice for a second restart is refused (its From is gone).
	s.post(s.restart(s.lost.Head, 1, good.Digest()), s.fresh(), 409)
}

// The fresh checkpoint must carry the notice's restored_ms, and a restart differing from its
// notice only in Lost is refused, both against a witness that was itself restored.
func TestVaultRestartNoticeRestoredWitness(t *testing.T) {
	t.Parallel()
	s := newNoticeScene(t)
	before := s.notice(nil) // issued against the witness before its own restore
	// The witness is replaced from a lossy restore: same keys, restored_ms stamped, and it is
	// given the receipts it lost back, so its head is Lost again.
	w, err := vault.InitializeRestoredWitness(t.Context(), filepath.Join(t.TempDir(), "witness.db"), witnessMarker(t), s.witnessKey, s.publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	s.witness = w
	if _, err := w.Advance(t.Context(), s.lost.Head.Log, s.receipts); err != nil {
		t.Fatal(err)
	}
	fresh := s.fresh()
	if fresh.Head != s.lost.Head || fresh.RestoredMS == 0 {
		t.Fatalf("restored witness %+v", fresh)
	}
	s.lost = fresh
	after := s.notice(nil) // issued against the restored witness
	s.load(before, after)
	s.post(s.restart(s.lost.Head, 1, before.Digest()), fresh, 409) // restored_ms differs
	past := vault.Head{Log: s.lost.Head.Log, Sequence: s.lost.Head.Sequence + 1, Hash: vault.Digest([]byte("past"))}
	s.post(s.restart(past, 1, after.Digest()), fresh, 409) // only Lost differs
	s.post(s.restart(s.lost.Head, 1, after.Digest()), fresh, 204)
}

// A server with no restore key accepts no notice, only the discard restart, which may skip
// epochs to pass a manager's later-epoch floor.
func TestVaultRestartWithoutNoticeTrust(t *testing.T) {
	t.Parallel()
	s := newNoticeScene(t)
	n := s.notice(nil)
	s.load(n)
	s.cfg.Vault.Deployment, s.cfg.Vault.RestoreKeys = "", nil
	if _, err := s.st.Drive().LoadVaultNotices(t.Context(), []vault.RestoreNotice{n}, s.cfg.Vault.NoticeTrust(), s.cfg.Vault.Witness); err == nil {
		t.Fatal("notices loaded without a restore key")
	}
	s.post(s.restart(s.lost.Head, 1, n.Digest()), s.fresh(), 409)
	s.post(s.restart(s.lost.Head, 3, vault.NoNotice), s.fresh(), 204)
	if _, epoch := s.feedHead(s.ed); epoch != 3 {
		t.Fatalf("epoch %d after a restart past a later-epoch floor", epoch)
	}
}

// The event log is advisory: a restart is accepted with its report queued in the same
// transaction, whether or not the log answers. A failed delivery keeps the row, counts the
// attempt and is retried on the next pass; the backlog shows it until then. A report whose row a
// restore lost, or whose delivery it forgot, while the restart stays, is sent again.
func TestVaultRestartReportDelivery(t *testing.T) {
	t.Parallel()
	s := newNoticeScene(t)
	var mu sync.Mutex
	var got []map[string]any
	fail := true
	events := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer report-token" || fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(events.Close)
	reports := func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
	s.cfg.Vault.RestartReportURL, s.cfg.Vault.RestartReportToken = events.URL, "report-token"
	s.post(s.restart(s.lost.Head, 1, vault.NoNotice), s.fresh(), 204) // accepted though the log is down
	if page := s.feedPage(s.ed); page.Restored {
		t.Fatal("the restart left the feed fenced")
	}
	db := testdb.Open(t, s.cfg.Database)
	attempts := func() int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT attempts FROM drive_vault_restart_reports WHERE vault_id=?`, s.head0()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for pass := 1; pass <= 2; pass++ {
		if err := api.DeliverRestartReportsForTest(s.srv, t.Context()); err == nil {
			t.Fatalf("pass %d: a refused delivery reported success", pass)
		}
		if n, _, err := s.st.Drive().VaultRestartReportBacklog(t.Context()); err != nil || n != 1 || attempts() != pass {
			t.Fatalf("pass %d: backlog %d, attempts %d, %v", pass, n, attempts(), err)
		}
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	if err := api.DeliverRestartReportsForTest(s.srv, t.Context()); err != nil {
		t.Fatal(err)
	}
	first := reports()
	if len(first) != 1 || first[0]["kind"] != "kydrive.vault.feed_restart" {
		t.Fatalf("reports after the retry: %+v", first)
	}
	report, _ := first[0]["report"].(map[string]any)
	after, _ := s.feedHead(s.ed)
	if len(report) != 5 || report["org_tag"] != api.RestartReportOrgTag(s.cfg.RestartReportOrgKey(), drive.DefaultOrg) || report["vault"] != s.head0() ||
		report["notice"] != vault.NoNotice || report["restart_link"] != after.Hash || report["time_ms"] == nil {
		t.Fatalf("report %+v (restart link %s)", report, after.Hash)
	}
	if n, _, err := s.st.Drive().VaultRestartReportBacklog(t.Context()); err != nil || n != 0 {
		t.Fatalf("backlog after delivery: %d %v", n, err)
	}

	// The restart stays but a restore lost its report row, or forgot its delivery: each pass
	// reconciles with the feed and sends it again.
	for i, q := range []string{
		`DELETE FROM drive_vault_restart_reports WHERE vault_id=?`,
		`UPDATE drive_vault_restart_reports SET delivered_ms=0 WHERE vault_id=?`,
	} {
		if _, err := db.ExecContext(t.Context(), q, s.head0()); err != nil {
			t.Fatal(err)
		}
		if err := api.DeliverRestartReportsForTest(s.srv, t.Context()); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		all := reports()
		last, _ := all[len(all)-1]["report"].(map[string]any)
		if len(all) != i+2 || last["restart_link"] != report["restart_link"] {
			t.Fatalf("%s: %d reports, last %+v", q, len(all), last)
		}
	}
}

// Without a report URL the restart is accepted and its report stays queued.
func TestVaultRestartReportQueuedWithoutURL(t *testing.T) {
	t.Parallel()
	s := newNoticeScene(t)
	s.post(s.restart(s.lost.Head, 1, vault.NoNotice), s.fresh(), 204)
	if n, _, err := s.st.Drive().VaultRestartReportBacklog(t.Context()); err != nil || n != 1 {
		t.Fatalf("backlog %d %v", n, err)
	}
}

// Notices are bounded by the unused, unexpired ones only: expired unused notices are dropped
// when a batch loads, so a vault takes notices well past the 32-epoch alert over its life; a
// used notice is kept for devices that check its restart later.
func TestVaultNoticesPastThePendingBound(t *testing.T) {
	t.Parallel()
	s := newNoticeScene(t)
	used := s.notice(nil)
	s.load(used)
	s.post(s.restart(s.lost.Head, 1, used.Digest()), s.fresh(), 204)
	for i := range 40 {
		s.load(s.notice(func(n *vault.RestoreNotice) { n.Epoch = int64(2 + i); n.ExpiresMS = n.Checkpoint.IssuedMS + 1 })) // already expired
	}
	for i := range drive.MaxPendingVaultNotices {
		s.load(s.notice(func(n *vault.RestoreNotice) { n.Epoch = int64(2 + i) }))
	}
	if _, err := s.st.Drive().LoadVaultNotices(t.Context(), []vault.RestoreNotice{s.notice(func(n *vault.RestoreNotice) { n.Epoch = 40 })}, s.cfg.Vault.NoticeTrust(), s.cfg.Vault.Witness); err == nil {
		t.Fatal("a notice past the pending bound loaded")
	}
	var page struct {
		Notices []vault.RestoreNotice `json:"notices"`
	}
	if err := json.Unmarshal(s.call(s.ed, "GET", "/api/vaults/"+s.head0()+"/notices", nil, 200).Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	usedServed := false
	for _, n := range page.Notices {
		usedServed = usedServed || n.Digest() == used.Digest()
	}
	if len(page.Notices) != drive.MaxPendingVaultNotices+1 || !usedServed {
		t.Fatalf("%d notices served, the used one %v", len(page.Notices), usedServed)
	}
}

// Vault IDs are unique only within an org: a notice loads only for the vault of the org it
// names, and a restart cites only its own org's notice. Another org's vault with the same ID
// cannot take it.
func TestVaultNoticeBoundToOrg(t *testing.T) {
	t.Parallel()
	s := newNoticeScene(t)
	db := testdb.Open(t, s.cfg.Database)
	otherOrg := uuid.NewString()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO drive_orgs(id,status) VALUES(?,'active')`, otherOrg); err != nil {
		t.Fatalf("a second org: %v", err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES(?,?,?,1,'h')`, otherOrg, s.head0(), vault.Digest([]byte("other"))); err != nil {
		t.Fatalf("a second org's vault with the same ID: %v", err)
	}
	foreign := s.notice(func(n *vault.RestoreNotice) { n.Org = otherOrg })
	s.load(foreign) // stored under the other org's vault, the one it names
	missing := s.notice(func(n *vault.RestoreNotice) { n.Org = uuid.NewString() })
	if _, err := s.st.Drive().LoadVaultNotices(t.Context(), []vault.RestoreNotice{missing}, s.cfg.Vault.NoticeTrust(), s.cfg.Vault.Witness); !errors.Is(err, vault.ErrMissing) {
		t.Fatalf("a notice for an org without that vault: %v", err)
	}
	var page struct {
		Notices []vault.RestoreNotice `json:"notices"`
	}
	if err := json.Unmarshal(s.call(s.ed, "GET", "/api/vaults/"+s.head0()+"/notices", nil, 200).Body.Bytes(), &page); err != nil || len(page.Notices) != 0 {
		t.Fatalf("the other org's notice served to this vault: %d %v", len(page.Notices), err)
	}
	s.post(s.restart(s.lost.Head, 1, foreign.Digest()), s.fresh(), 409)
	own := s.notice(nil)
	s.load(own)
	s.post(s.restart(s.lost.Head, 1, own.Digest()), s.fresh(), 204)
}

// Vault IDs are unique only within an org: two orgs' restarts of vaults with the same ID reach
// the event log with different org tags, and neither carries an org ID.
func TestVaultRestartReportOrgTag(t *testing.T) {
	t.Parallel()
	s := newNoticeScene(t)
	var mu sync.Mutex
	var got []map[string]any
	events := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		got = append(got, body["report"].(map[string]any))
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(events.Close)
	s.cfg.Vault.RestartReportURL = events.URL
	s.post(s.restart(s.lost.Head, 1, vault.NoNotice), s.fresh(), 204)
	db := testdb.Open(t, s.cfg.Database)
	otherOrg := uuid.NewString()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO drive_orgs(id,status) VALUES(?,'active')`, []any{otherOrg}},
		{`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES(?,?,?,1,'h')`, []any{otherOrg, s.head0(), vault.Digest([]byte("other"))}},
		{`INSERT INTO drive_vault_restart_reports(org_id,vault_id,epoch,link,notice,time_ms) VALUES(?,?,1,?,?,1)`, []any{otherOrg, s.head0(), vault.Digest([]byte("other restart")), vault.NoNotice}},
	} {
		if _, err := db.ExecContext(t.Context(), q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	if err := api.DeliverRestartReportsForTest(s.srv, t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0]["vault"] != got[1]["vault"] {
		t.Fatalf("reports %+v", got)
	}
	tags := map[any]bool{got[0]["org_tag"]: true, got[1]["org_tag"]: true}
	key := s.cfg.RestartReportOrgKey()
	if len(tags) != 2 || !tags[api.RestartReportOrgTag(key, drive.DefaultOrg)] || !tags[api.RestartReportOrgTag(key, otherOrg)] {
		t.Fatalf("org tags %v", tags)
	}
	for _, r := range got {
		tag, _ := r["org_tag"].(string)
		if len(tag) != 32 || strings.Contains(tag, otherOrg) || strings.Contains(tag, drive.DefaultOrg) {
			t.Fatalf("org tag %q", tag)
		}
		if _, ok := r["org"]; ok {
			t.Fatal("a report carries the org ID")
		}
	}
}
