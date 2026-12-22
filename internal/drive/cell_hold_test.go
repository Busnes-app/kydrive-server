package drive_test

import (
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

func holdOn(t *testing.T, o *orgs) {
	t.Helper()
	o.exec(t, `UPDATE server_settings SET value='1' WHERE key=?`, drive.OrgsFreshUntil)
}

func holdOff(t *testing.T, o *orgs) {
	t.Helper()
	o.exec(t, `UPDATE server_settings SET value='99999999999' WHERE key=?`, drive.OrgsFreshUntil)
}

// During a hold only a link that would work without it is unavailable (ErrHeld); every other
// link answers as it does without a hold, so a hold tells a recipient nothing more.
func TestPublicLinksDuringACellHold(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	for _, org := range []string{"org-a", "org-b"} {
		noErr(t, "payment", o.d.RecordFirstPayment(o.ctx, org, time.Now().Add(-8*24*time.Hour).Unix()))
	}
	o.exec(t, `UPDATE users SET status='active' WHERE id='a-gone'`) // multiTenant leaves it inactive
	e := newPublicEnv(t, o.d)
	live := e.link("a1", "live", 7, 100)
	links := map[string]string{
		"revoked":                e.link("a1", "revoked", 7, 100).ID,
		"expired":                e.link("a1", "expired", 7, 100).ID,
		"used up":                e.link("a1", "used up", 7, 1).ID,
		"released":               e.link("a1", "released", 7, 100).ID,
		"over the monthly bytes": e.link("a2", "over", 7, 100).ID,
		"inactive owner":         e.link("a-gone", "inactive", 7, 100).ID,
		"suspended org":          e.link("b1", "suspended", 7, 100).ID,
		"unknown":                "AAAAAAAAAAAAAAAAAAAAAA",
	}
	unfinished, err := o.d.CreatePublicLink(o.ctx, "a1", 5, 7, 100, 1<<20)
	noErr(t, "unfinished", err)
	links["unfinished"] = unfinished.ID
	noErr(t, "revoke", o.d.RevokePublicLink(o.ctx, "a1", links["revoked"]))
	o.exec(t, `UPDATE drive_public_links SET expires=? WHERE id=?`, time.Now().Unix()-1, links["expired"])
	if _, err := e.download(links["used up"]); err != nil {
		t.Fatal(err)
	}
	o.exec(t, `UPDATE drive_public_links SET released=1 WHERE id=?`, links["released"])
	o.exec(t, `INSERT INTO drive_public_link_usage(org_id,owner,month,bytes) VALUES('org-a','a2',?,?)`, time.Now().UTC().Format("2006-01"), drive.PublicMonthlyBytes)
	o.exec(t, `UPDATE users SET status='inactive' WHERE id='a-gone'`)
	o.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-b'`)
	answers := func(when string, liveWant error) {
		t.Helper()
		want := map[string]error{live.ID: liveWant}
		for _, id := range links {
			want[id] = drive.ErrNotFound
		}
		name := map[string]string{live.ID: "live"}
		for what, id := range links {
			name[id] = what
		}
		for id, w := range want {
			if _, _, err := o.d.PublicLinkInfo(o.ctx, id); !errors.Is(err, w) {
				t.Errorf("%s, %s, info: %v, want %v", when, name[id], err, w)
			}
			if _, err := e.download(id); !errors.Is(err, w) {
				t.Errorf("%s, %s, download: %v, want %v", when, name[id], err, w)
			}
		}
	}
	answers("before", nil)
	holdOn(t, o)
	answers("during a hold", drive.ErrHeld)
	holdOff(t, o)
	answers("after", nil)
}

// A hold that begins between a download's read of the link and the transaction that counts it
// is still a hold: unavailable, nothing counted, and the link works once it ends.
func TestPublicDownloadWhenAHoldBegins(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	noErr(t, "payment", o.d.RecordFirstPayment(o.ctx, "org-a", time.Now().Add(-8*24*time.Hour).Unix()))
	e := newPublicEnv(t, o.d)
	l := e.link("a1", "ciphertext", 7, 100)
	drive.SetPauseForTest(o.d, func(at string) {
		if at == "public-open" {
			holdOn(t, o)
		}
	})
	if _, err := e.download(l.ID); !errors.Is(err, drive.ErrHeld) {
		t.Fatalf("a hold that began mid-download: %v, want ErrHeld", err)
	}
	if n := o.count(t, `SELECT downloads FROM drive_public_links WHERE id=?`, l.ID); n != 0 {
		t.Fatalf("the held download was counted: %d", n)
	}
	drive.SetPauseForTest(o.d, nil)
	holdOff(t, o)
	if got, err := e.download(l.ID); err != nil || got != "ciphertext" {
		t.Fatalf("after the hold: %q %v", got, err)
	}
}

// A hold that ends between a list's read and the read of the hold is still the hold the list
// was read under: ErrHeld, never a successful empty list. PostgreSQL: SQLite's one test
// connection is held by the snapshot.
func TestListsWhenAHoldEnds(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL: the pause writes from a second connection inside the snapshot")
	}
	o := multiTenant(t)
	holdOn(t, o)
	drive.SetPauseForTest(o.d, func(at string) {
		if at == "shared" || at == "people" {
			holdOff(t, o)
		}
	})
	if got, err := o.d.SharedWithMe(o.ctx, "a2"); !errors.Is(err, drive.ErrHeld) {
		t.Fatalf("shared with me: %v %v, want ErrHeld", got, err)
	}
	holdOn(t, o)
	if got, err := o.d.People(o.ctx, "a1", "person"); !errors.Is(err, drive.ErrHeld) {
		t.Fatalf("people: %v %v, want ErrHeld", got, err)
	}
	drive.SetPauseForTest(o.d, nil)
	holdOff(t, o)
	if got, err := o.d.People(o.ctx, "a1", "person"); err != nil || len(got) == 0 {
		t.Fatalf("people once fresh: %v %v", got, err)
	}
}
