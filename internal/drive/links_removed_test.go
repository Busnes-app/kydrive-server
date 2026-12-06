package drive_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// Organisation links are removed (whole-drive E2E 6). An opened, live link row left from
// before grants nothing: no read, no listing in Shared with me, and no handover successor.
func TestLeftoverOrganisationLinksGrantNothing(t *testing.T) {
	t.Parallel()
	st, w, blobs := fixture(t)
	d, ctx := st.Drive(), context.Background()
	managers(t, d, w)
	tr := layout(t, d, w, blobs)
	if err := drive.ExecSQL(ctx, d, `INSERT INTO drive_links(id,workspace,resource_kind,resource_id,role,scope,token_hash,expires,created_by,created) VALUES('old-org',?,'folder',?,'editor','org','h',0,'worker','now')`, w.ID, tr.a.ID); err != nil {
		t.Fatal(err)
	}
	if err := drive.ExecSQL(ctx, d, `INSERT INTO drive_link_users(link,user_id,opened) VALUES('old-org','stranger','now')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.File(ctx, "stranger", tr.inB.ID, 1); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("a leftover organisation link still reads: %v", err)
	}
	if shared, err := d.SharedWithMe(ctx, "stranger"); err != nil || len(shared) != 0 {
		t.Fatalf("a leftover organisation link is listed: %v %v", shared, err)
	}
}
