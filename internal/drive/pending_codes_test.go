package drive_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// approver is a signed-in browser: its session and the context the API gives its requests.
type approver struct {
	user, hash, sid string
	ctx             context.Context
}

// signIn inserts a live SSO session for user, logged in a minute ago.
func signIn(t *testing.T, d *drive.Store, user, sid string) approver {
	t.Helper()
	return signInAt(t, d, user, sid, time.Now().Add(-time.Minute))
}

func signInAt(t *testing.T, d *drive.Store, user, sid string, at time.Time) approver {
	t.Helper()
	hash := fmt.Sprintf("pending-%s-%d", user, signIns.Add(1))
	at = at.UTC()
	if err := drive.ExecSQL(context.Background(), d, `INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at,sso_sid) VALUES(?,?,'','',?,?,?)`, hash, user, at, at.Add(24*time.Hour), sid); err != nil {
		t.Fatal(err)
	}
	return approver{user, hash, sid, drive.WithLogin(context.Background(), drive.Login{TokenHash: hash, SSOSID: sid, At: at})}
}

func newSSOUser(t *testing.T, st store.Store, id, subject string) {
	t.Helper()
	u := &store.User{ID: id, Username: id, Email: id + "@local.test", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: subject}
	if err := st.Users().CreateUser(context.Background(), u); err != nil {
		t.Fatal(err)
	}
}

// A pending device code of any platform dies with the sign-in that approved it, however that
// sign-in ends, while a computer or phone already linked stays.
func TestPendingCodesDieWithTheApprovingSignIn(t *testing.T) {
	t.Parallel()
	fence := time.Now().Add(store.SSOLogoutFence)
	logouts := map[string]func(t *testing.T, st store.Store, a approver){
		"sign-out": func(t *testing.T, st store.Store, a approver) {
			if err := st.Sessions().EndSession(context.Background(), a.hash); err != nil {
				t.Fatal(err)
			}
		},
		"sid back-channel logout": func(t *testing.T, st store.Store, a approver) {
			if _, err := st.Sessions().EndSSOSession(context.Background(), a.sid, "", fence, store.LogoutToken{}); err != nil {
				t.Fatal(err)
			}
		},
		"subject back-channel logout": func(t *testing.T, st store.Store, a approver) {
			if err := st.Sessions().EndSSOSubject(context.Background(), "kysignon", "sub-"+a.user, time.Now(), fence, store.LogoutToken{}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for kind, logout := range logouts {
		for _, grant := range []string{"desktop", "phone"} {
			t.Run(kind+"/"+grant, func(t *testing.T) {
				t.Parallel()
				st, _, _ := fixture(t)
				d, ctx := st.Drive(), context.Background()
				user := strings.NewReplacer(" ", "-", "/", "-").Replace(kind + grant)
				newSSOUser(t, st, user, "sub-"+user)
				a := signIn(t, d, user, "sid-"+user)

				// A computer linked before the logout keeps working after it.
				linked, _, err := redeemFor(t, d, a, "desktop")
				if err != nil {
					t.Fatal(err)
				}
				code := approveFor(t, d, a, grant)
				logout(t, st, a)
				if n, err := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM drive_device_codes WHERE user_id=?`, user); err != nil || n != 0 {
					t.Fatalf("pending codes left after %s: %d %v", kind, n, err)
				}
				if _, _, err := spend(d, grant, code); !errors.Is(err, drive.ErrDenied) {
					t.Fatalf("%s code redeemed after %s: %v", grant, kind, err)
				}
				if got, err := d.DeviceUser(ctx, linked, anyKey); err != nil || got != user {
					t.Fatalf("native device linked before %s: %q %v", kind, got, err)
				}
				if n := len(mustDevices(t, d, user)); n != 1 {
					t.Fatalf("devices after refused %s code: %d, want 1", grant, n)
				}
			})
		}
	}
}

func approveFor(t *testing.T, d *drive.Store, a approver, grant string) string {
	t.Helper()
	var code string
	var err error
	if grant == "phone" {
		code, err = d.ApprovePhone(a.ctx, a.user)
	} else {
		code, err = d.ApproveLink(a.ctx, a.user, "Laptop", "linux", challengeOf(verifier), "http://127.0.0.1:8080/cb")
	}
	if err != nil {
		t.Fatalf("approve %s: %v", grant, err)
	}
	return code
}

func spend(d *drive.Store, grant, code string) (string, string, error) {
	if grant == "phone" {
		return d.RedeemPhone(context.Background(), code, "Pixel", "android", devKey)
	}
	return d.RedeemLink(context.Background(), code, verifier, devKey)
}

func redeemFor(t *testing.T, d *drive.Store, a approver, grant string) (string, string, error) {
	t.Helper()
	return spend(d, grant, approveFor(t, d, a, grant))
}

// A code whose approving session is gone, expired or fenced is refused even if the logout
// never reached it, and a code redeems while the session lives.
func TestPendingCodeNeedsALiveApprovingSession(t *testing.T) {
	t.Parallel()
	far := time.Now().UTC().Add(100 * 24 * time.Hour)
	exec := func(q string, args ...any) func(context.Context, *drive.Store, approver) error {
		return func(ctx context.Context, d *drive.Store, a approver) error {
			return drive.ExecSQL(ctx, d, q, append(args, a.hash)...)
		}
	}
	fenceOf := func(q string, args func(a approver) []any) func(context.Context, *drive.Store, approver) error {
		return func(ctx context.Context, d *drive.Store, a approver) error {
			return drive.ExecSQL(ctx, d, q, args(a)...)
		}
	}
	for name, end := range map[string]func(context.Context, *drive.Store, approver) error{
		"session deleted":     exec(`DELETE FROM sessions WHERE token_hash=?`),
		"session expired":     exec(`UPDATE sessions SET expires_at=? WHERE token_hash=?`, time.Now().UTC().Add(-time.Hour)),
		"sign-out fence":      fenceOf(`INSERT INTO session_logouts(token_hash,expires_at) VALUES(?,?)`, func(a approver) []any { return []any{a.hash, far} }),
		"sid fence":           fenceOf(`INSERT INTO sso_logouts(sid,org_id,expires_at) VALUES(?,'',?)`, func(a approver) []any { return []any{a.sid, far} }),
		"subject fence":       fenceOf(`INSERT INTO sso_subject_logouts(provider,subject,cutoff,expires_at) VALUES('kysignon',?,?,?)`, func(a approver) []any { return []any{"sub-" + a.user, far, far} }),
		"control, still live": nil,
	} {
		for _, grant := range []string{"desktop", "phone"} {
			t.Run(name+"/"+grant, func(t *testing.T) {
				t.Parallel()
				st, _, _ := fixture(t)
				d, ctx := st.Drive(), context.Background()
				user := strings.NewReplacer(" ", "-", ",", "").Replace(name + grant)
				newSSOUser(t, st, user, "sub-"+user)
				a := signIn(t, d, user, "sid-"+user)
				code := approveFor(t, d, a, grant)
				if end != nil {
					if err := end(ctx, d, a); err != nil {
						t.Fatal(err)
					}
				}
				token, got, err := spend(d, grant, code)
				if end == nil {
					if err != nil || got != user || token == "" {
						t.Fatalf("code of a live sign-in: %v", err)
					}
					return
				}
				if !errors.Is(err, drive.ErrDenied) {
					t.Fatalf("%s: code redeemed: %v", name, err)
				}
				if n := len(mustDevices(t, d, user)); n != 0 {
					t.Fatalf("%s: %d devices linked", name, n)
				}
			})
		}
	}
}

// No device code is issued without a sign-in to bind it to.
func TestDeviceCodeNeedsASignIn(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	if _, err := d.ApprovePhone(ctx, "worker"); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("phone code without a sign-in: %v", err)
	}
	for _, c := range []struct{ platform, redirect string }{{"linux", "http://127.0.0.1:8080/cb"}, {drive.VaultBrowserPlatform, ""}} {
		if _, err := d.ApproveLink(ctx, "worker", "Laptop", c.platform, challengeOf(verifier), c.redirect); !errors.Is(err, drive.ErrDenied) {
			t.Fatalf("%s code without a sign-in: %v", c.platform, err)
		}
	}
	// A sign-in that ended before the approval is no sign-in either.
	a := signIn(t, d, "worker", "")
	if err := drive.ExecSQL(ctx, d, `DELETE FROM sessions WHERE token_hash=?`, a.hash); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ApprovePhone(a.ctx, "worker"); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("phone code from an ended sign-in: %v", err)
	}
	if n, err := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM drive_device_codes`); err != nil || n != 0 {
		t.Fatalf("codes stored: %d %v", n, err)
	}
}

// A logout reconciles only its own session, sid or subject. Rows stranded under other, expired
// fences wait for the prune, which ends them in bounded batches before it drops the fences.
func TestLogoutTouchesOnlyMatchingRows(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	newSSOUser(t, st, "out", "sub-out")
	newSSOUser(t, st, "bystander", "sub-bystander")
	out := signIn(t, d, "out", "sid-out")
	by := signIn(t, d, "bystander", "sid-bystander")
	vault := drive.WithVaultBrowserDevice(ctx)

	// The bystander has a pending code and a vault browser, and a stranded one: its fence
	// expired but the logout that wrote it never revoked them.
	approveFor(t, d, by, "phone")
	approveBrowser := func(a approver) string {
		code, err := d.ApproveLink(a.ctx, a.user, "Browser", drive.VaultBrowserPlatform, challengeOf(verifier), "")
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := d.RedeemLink(vault, code, verifier, devKey)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	byBrowser := approveBrowser(by)
	outBrowser := approveBrowser(out)
	past := time.Now().UTC().Add(-time.Hour)
	if err := drive.ExecSQL(ctx, d, `INSERT INTO session_logouts(token_hash,expires_at) VALUES(?,?)`, by.hash, past); err != nil {
		t.Fatal(err)
	}
	if err := drive.ExecSQL(ctx, d, `INSERT INTO sso_logouts(sid,org_id,expires_at) VALUES(?,'',?)`, by.sid, past); err != nil {
		t.Fatal(err)
	}
	if err := drive.ExecSQL(ctx, d, `INSERT INTO sso_subject_logouts(provider,subject,cutoff,expires_at) VALUES('kysignon','sub-bystander',?,?)`, time.Now().UTC().Add(time.Hour), past); err != nil {
		t.Fatal(err)
	}
	count := func(q string, args ...any) int {
		t.Helper()
		n, err := drive.QueryInt(ctx, d, q, args...)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	bystanderCodes := count(`SELECT COUNT(*) FROM drive_device_codes WHERE user_id='bystander'`)
	fences := func() int {
		return count(`SELECT (SELECT COUNT(*) FROM session_logouts)+(SELECT COUNT(*) FROM sso_logouts)+(SELECT COUNT(*) FROM sso_subject_logouts)`)
	}

	if err := st.Sessions().EndSession(ctx, out.hash); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DeviceUser(vault, outBrowser, anyKey); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("the signed-out browser still works: %v", err)
	}
	if n := count(`SELECT COUNT(*) FROM drive_devices WHERE user_id='bystander' AND revoked_at=0`); n != 1 {
		t.Fatalf("a logout revoked the bystander's devices: %d live, want 1", n)
	}
	if n := count(`SELECT COUNT(*) FROM drive_device_codes WHERE user_id='bystander'`); n != bystanderCodes {
		t.Fatalf("a logout deleted the bystander's codes: %d left of %d", n, bystanderCodes)
	}
	if n := count(`SELECT COUNT(*) FROM drive_device_codes WHERE user_id='out'`); n != 0 {
		t.Fatalf("the logout left %d of its own codes", n)
	}
	if n := fences(); n != 4 {
		t.Fatalf("a logout pruned expired fences of others: %d fences, want the 3 expired and its own", n)
	}
	if _, err := d.DeviceUser(vault, byBrowser, anyKey); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("a stranded browser behind an expired fence works again: %v", err)
	}

	if err := d.PruneDevices(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT COUNT(*) FROM drive_devices WHERE user_id='bystander' AND revoked_at=0`); n != 0 {
		t.Fatalf("prune left %d stranded devices", n)
	}
	if n := count(`SELECT COUNT(*) FROM drive_device_codes WHERE user_id='bystander'`); n != 0 {
		t.Fatalf("prune left %d stranded codes", n)
	}
	if n := count(`SELECT COUNT(*) FROM sessions WHERE user_id='bystander'`); n != 0 {
		t.Fatalf("prune left %d sessions the expired fences covered", n)
	}
	if n := fences(); n != 1 {
		t.Fatalf("prune left %d fences, want only the live sign-out fence", n)
	}
}

// One prune transaction reconciles at most FenceBatch fences of a kind and says when more wait.
func TestPruneReconcilesFencesInBoundedBatches(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	extra := 5
	past := time.Now().UTC().Add(-time.Hour)
	for i := range drive.FenceBatch + extra {
		if err := drive.ExecSQL(ctx, d, `INSERT INTO session_logouts(token_hash,expires_at) VALUES(?,?)`, fmt.Sprintf("old-%04d", i), past); err != nil {
			t.Fatal(err)
		}
	}
	left := func() int {
		n, err := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM session_logouts`)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	more, err := drive.ReconcileOnce(ctx, d, time.Now())
	if err != nil || !more || left() != extra {
		t.Fatalf("first batch: more=%t left=%d err=%v, want more with %d left", more, left(), err, extra)
	}
	more, err = drive.ReconcileOnce(ctx, d, time.Now())
	if err != nil || more || left() != 0 {
		t.Fatalf("second batch: more=%t left=%d err=%v, want done", more, left(), err)
	}
}

// Every statement a logout or the prune runs finds its rows by index, never by scanning a
// table that grows with users or devices.
func TestLogoutStatementsUseIndexes(t *testing.T) {
	t.Parallel()
	testdb.SQLiteOnly(t, "reads SQLite's query plan")
	st, _, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	for name, q := range drive.LogoutStatements {
		args := make([]any, strings.Count(q, "?"))
		for i := range args {
			args[i] = "x"
		}
		plan, err := drive.Plan(ctx, d, q, args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, step := range plan {
			// Only the table a statement scans in full is a problem; "SCAN" of an index or a
			// subquery's single row is not. Every table here is probed by key.
			if strings.HasPrefix(step, "SCAN ") && !strings.Contains(step, "USING") {
				t.Errorf("%s scans: %s\nplan: %q", name, step, plan)
			}
		}
	}
}
