package drive_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/google/uuid"
)

// TestVaultFeedBackfill: schema 38 gives a vault's existing versions a feed a client can
// verify. Each file's revisions keep their order, a version S1 purged appears as its purge
// statement in its revision's place, membership heads never go back, and a file S1 purged
// whole is left out.
func TestVaultFeedBackfill(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	v, x, y, z := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	manifest := func(head int) string { return fmt.Sprintf(`{"head":{"sequence":%d}}`, head) }
	version := func(file string, revision, head int) {
		t.Helper()
		if _, err := o.db.Exec(`INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest) VALUES('org-a',?,?,?,?,'d',1,?)`,
			v, file, revision, uuid.NewString(), manifest(head)); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace) VALUES('org-a',?,?,3,'h',?)`, []any{v, uuid.NewString(), o.teamA.ID}},
		{`INSERT INTO drive_vault_version_purges(org_id,vault_id,file_id,revision,statement) VALUES('org-a',?,?,2,'{"purge":"x2"}'),('org-a',?,?,1,'{"purge":"z1"}')`, []any{v, x, v, z}},
		{`INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement) VALUES('org-a',?,?,'purged',0,'{}')`, []any{v, z}},
	} {
		if _, err := o.db.Exec(q.query, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	version(x, 3, 3)
	version(x, 1, 2)
	version(y, 1, 1)
	if err := drive.BackfillVaultFeed(o.ctx, o.d); err != nil {
		t.Fatal(err)
	}
	rows, err := o.db.Query(`SELECT seq,kind,body FROM drive_vault_feed WHERE vault_id=? ORDER BY seq`, v)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var seq int
		var kind, body string
		if err := rows.Scan(&seq, &kind, &body); err != nil {
			t.Fatal(err)
		}
		var m struct {
			Head  struct{ Sequence int } `json:"head"`
			Purge string                 `json:"purge"`
		}
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %d%s", seq, kind, m.Head.Sequence, m.Purge))
	}
	want := []string{"1 version 1", "2 version 2", "3 op 0x2", "4 version 3"}
	var feed int
	if err := o.db.QueryRow(`SELECT feed_sequence FROM drive_vaults WHERE id=?`, v).Scan(&feed); err != nil || !slices.Equal(got, want) || feed != 4 {
		t.Fatalf("feed %q (cursor %d), want %q", got, feed, want)
	}
}
