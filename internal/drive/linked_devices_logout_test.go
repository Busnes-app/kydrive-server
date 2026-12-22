package drive_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// Signing out everywhere disconnects the computers and phones the account linked before it,
// without a wipe, and its pending links. What was linked later, a browser's own device, a wipe
// already queued and other accounts are left alone, and a token acts once.
func TestEndLinkedDevices(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	newSSOUser(t, st, "ann", "sub-ann")
	newSSOUser(t, st, "bob", "sub-bob")
	ann, bob := signIn(t, d, "ann", "sid-ann"), signIn(t, d, "bob", "sid-bob")
	link := func(a approver, grant string) string {
		t.Helper()
		token, _, err := redeemFor(t, d, a, grant)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	laptop, phone, bobs := link(ann, "desktop"), link(ann, "phone"), link(bob, "desktop")
	queued := link(ann, "desktop")
	id := ""
	if _, err := d.DeviceUser(ctx, queued, func(got string, _ *drive.DeviceKey) error { id = got; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := d.RevokeDevice(ctx, "ann", id, false, true); err != nil {
		t.Fatal(err)
	}
	vault := drive.WithVaultBrowserDevice(ctx)
	code, err := d.ApproveLink(ann.ctx, "ann", "Browser", drive.VaultBrowserPlatform, challengeOf(verifier), "")
	if err != nil {
		t.Fatal(err)
	}
	browser, _, err := d.RedeemLink(vault, code, verifier, devKey)
	if err != nil {
		t.Fatal(err)
	}
	pending := approveFor(t, d, ann, "phone")
	cutoff := time.Now()
	later := link(ann, "desktop")

	token := store.LogoutToken{JTI: "everywhere", Expires: time.Now().Add(time.Minute)}
	if other, err := st.Sessions().EndLinkedDevices(ctx, "kysignon", "sub-ann", "", cutoff, token); err != nil || other != 0 {
		t.Fatalf("%d %v", other, err)
	}
	revoked := func(what, token string, want drive.ErrDeviceRevoked) {
		t.Helper()
		var got drive.ErrDeviceRevoked
		if _, err := d.DeviceUser(ctx, token, anyKey); !errors.As(err, &got) || got != want {
			t.Fatalf("%s: %v %+v, want %+v", what, err, got, want)
		}
	}
	works := func(what string, ctx context.Context, token, user string) {
		t.Helper()
		if got, err := d.DeviceUser(ctx, token, anyKey); err != nil || got != user {
			t.Fatalf("%s: %q %v", what, got, err)
		}
	}
	revoked("laptop", laptop, drive.ErrDeviceRevoked{})
	revoked("phone", phone, drive.ErrDeviceRevoked{})
	revoked("the device awaiting its wipe", queued, drive.ErrDeviceRevoked{WipePending: true})
	works("a device linked later", ctx, later, "ann")
	works("the browser's own device", vault, browser, "ann")
	works("another account's device", ctx, bobs, "bob")
	if _, _, err := spend(d, "phone", pending); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("a pending link code survived: %v", err)
	}
	if n, err := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM drive_events WHERE user_id='ann' AND action='device.revoked' AND resource LIKE '% wipe=false'`); err != nil || n != 2 {
		t.Fatalf("%d revocation events, want 2: %v", n, err)
	}
	if n, err := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM sessions WHERE user_id='ann'`); err != nil || n != 1 {
		t.Fatalf("a logout of devices left %d sessions, want 1: %v", n, err)
	}
	// Delivered again, even as if for a later time, it changes nothing.
	if _, err := st.Sessions().EndLinkedDevices(ctx, "kysignon", "sub-ann", "", time.Now().Add(time.Hour), token); !errors.Is(err, store.ErrLogoutTokenSpent) {
		t.Fatalf("a replay was not recognised: %v", err)
	}
	works("a device linked later, after a replay", ctx, later, "ann")
	// The owner links the same computer again.
	works("a device linked again", ctx, link(ann, "desktop"), "ann")
}
