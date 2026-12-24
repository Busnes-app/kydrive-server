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
	time.Sleep(time.Until(cutoff.Truncate(time.Second).Add(time.Second))) // approvals keep whole seconds
	annAgain := signInAt(t, d, "ann", "sid-again", cutoff.Add(time.Second))
	later := link(annAgain, "desktop")

	token := store.LogoutToken{JTI: "everywhere", Expires: time.Now().Add(time.Minute)}
	if other, err := st.Sessions().EndLinkedDevices(ctx, "kysignon", "sub-ann", "", cutoff, drive.LinksRevoked, token); err != nil || other != 0 {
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
	if n, err := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM sessions WHERE user_id='ann'`); err != nil || n != 2 {
		t.Fatalf("a logout of devices left %d sessions, want 2: %v", n, err)
	}
	// Delivered again, even as if for a later time, it changes nothing.
	if _, err := st.Sessions().EndLinkedDevices(ctx, "kysignon", "sub-ann", "", time.Now().Add(time.Hour), drive.LinksRevoked, token); !errors.Is(err, store.ErrLogoutTokenSpent) {
		t.Fatalf("a replay was not recognised: %v", err)
	}
	works("a device linked later, after a replay", ctx, later, "ann")
	// The owner links the same computer again.
	works("a device linked again", ctx, link(annAgain, "desktop"), "ann")
}

// The approval decides, not the redemption. A code approved before the sign-out and spent after
// it, while its notice is still on the way, links a device that the late notice disconnects; one
// still waiting is deleted. What was approved after the sign-out stays, spent or waiting.
func TestLateDeviceLogoutGoesByApproval(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	newSSOUser(t, st, "ann", "sub-ann")
	ann, grants := signIn(t, d, "ann", "sid-ann"), []string{"desktop", "phone"}
	approve := func(ann approver) (spent, waiting []string) {
		for _, grant := range grants {
			spent, waiting = append(spent, approveFor(t, d, ann, grant)), append(waiting, approveFor(t, d, ann, grant))
		}
		return spent, waiting
	}
	nextSecond := func() time.Time {
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
		return time.Now().Truncate(time.Second)
	}
	redeem := func(codes []string) (tokens []string) {
		t.Helper()
		for i, grant := range grants {
			token, _, err := spend(d, grant, codes[i])
			if err != nil {
				t.Fatalf("%s: %v", grant, err)
			}
			tokens = append(tokens, token)
		}
		return tokens
	}
	spentBefore, waitingBefore := approve(ann)
	cutoff := nextSecond() // the sign-out
	spentAfter, waitingAfter := approve(signInAt(t, d, "ann", "sid-again", cutoff))
	nextSecond()
	before, after := redeem(spentBefore), redeem(spentAfter)

	token := store.LogoutToken{JTI: "late", Expires: time.Now().Add(time.Minute)}
	if _, err := st.Sessions().EndLinkedDevices(ctx, "kysignon", "sub-ann", "", cutoff, drive.LinksRevoked, token); err != nil {
		t.Fatal(err)
	}
	for i, grant := range grants {
		var revoked drive.ErrDeviceRevoked
		if _, err := d.DeviceUser(ctx, before[i], anyKey); !errors.As(err, &revoked) {
			t.Fatalf("a %s approved before the sign-out is still connected: %v", grant, err)
		}
		if _, err := d.DeviceUser(ctx, after[i], anyKey); err != nil {
			t.Fatalf("a %s approved after the sign-out was disconnected: %v", grant, err)
		}
		if _, _, err := spend(d, grant, waitingBefore[i]); !errors.Is(err, drive.ErrDenied) {
			t.Fatalf("a waiting %s code from before the sign-out survived: %v", grant, err)
		}
	}
	redeem(waitingAfter)
}

// A vault browser follows the sign-in it was approved in: a later step-up does not carry it past
// a logout that ends that sign-in.
func TestVaultBrowserCountsFromItsSignIn(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	newSSOUser(t, st, "ann", "sub-ann")
	now := time.Now()
	ann := signInAt(t, d, "ann", "sid-ann", now.Add(-time.Hour))
	login := drive.WithLogin(ctx, drive.Login{TokenHash: ann.hash, SSOSID: ann.sid, At: now.Add(-time.Hour), Proved: now})
	code, err := d.ApproveLink(login, "ann", "Browser", drive.VaultBrowserPlatform, challengeOf(verifier), "")
	if err != nil {
		t.Fatal(err)
	}
	vault := drive.WithVaultBrowserDevice(ctx)
	if _, _, err = d.RedeemLink(vault, code, verifier, devKey); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().EndSSOSubject(ctx, "kysignon", "sub-ann", now.Add(-time.Minute), now.Add(store.SSOLogoutFence), store.LogoutToken{}); err != nil {
		t.Fatal(err)
	}
	if n, err := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM drive_devices WHERE user_id='ann' AND revoked_at=0`); err != nil || n != 0 {
		t.Fatalf("%d vault browser(s) outlived their sign-in: %v", n, err)
	}
}
