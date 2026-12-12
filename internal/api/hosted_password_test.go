package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

func TestHostedPasswordLoginIsStaffRecoveryOnly(t *testing.T) {
	m := setupMultiServer(t)
	const ip = "192.0.2.15"
	login := func(srv *api.Server, username string) string {
		t.Helper()
		w := postLogin(srv, ip, map[string]string{"username": username, "password": "SuperSecretPass123!"})
		if w.Code != http.StatusUnauthorized || len(w.Result().Cookies()) != 0 {
			t.Errorf("password login for %s: %d, want 401 without cookies", username, w.Code)
		}
		return w.Body.String()
	}
	unknown := login(m.srv, "no-such-user")
	if got := login(m.srv, "a1"); got != unknown {
		t.Errorf("customer refusal differs from unknown user: %q", got)
	}

	staff, err := m.st.Users().GetUserByID(t.Context(), "staff")
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []*store.User{
		{Username: "staff-member", Role: "user", SSOProvider: "local"},
		{Username: "staff-directory", Role: "admin", SSOProvider: "kysignon", SSOSubject: "directory-staff"},
	} {
		user.ID, user.Status, user.PasswordHash = user.Username, "active", staff.PasswordHash
		if err := m.st.Users().CreateUser(t.Context(), user); err != nil {
			t.Fatal(err)
		}
		if got := login(m.srv, user.Username); got != unknown {
			t.Errorf("%s refusal differs from unknown user: %q", user.Username, got)
		}
	}

	if n := m.count(t, `SELECT COUNT(*) FROM sessions`); n != len(m.session) {
		t.Fatalf("refused sign-ins added sessions: %d", n)
	}
	credentials := map[string]string{"username": "staff", "password": "SuperSecretPass123!"}
	w := postLogin(m.srv, ip, credentials)
	cookie := sessionCookie(w)
	if w.Code != http.StatusOK || cookie == nil {
		t.Fatalf("local staff recovery: %d without a usable session", w.Code)
	}
	requireStatus(t, do(t, m.srv, http.MethodGet, "/api/drive/status", cookie), http.StatusOK)
	r := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	r.AddCookie(cookie)
	if _, sess, err := auth.NewSessionManager(m.st, m.cfg.Security).AuthenticateRequest(r); err != nil || sess.StepUpAt.IsZero() {
		t.Fatal("staff recovery did not retain the password step-up proof", err)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM audit_records WHERE action='auth.break_glass_login' AND user_id='staff' AND org_id=? AND ip_address=''`, testStaffOrg); n != 1 {
		t.Fatalf("staff recovery audit records with empty ip_address: %d, want 1", n)
	}

	srv := api.NewServer(m.cfg, unavailableLoginAudit{m.st})
	t.Cleanup(srv.Close)
	before := m.count(t, `SELECT COUNT(*) FROM sessions`)
	w = postLogin(srv, ip, credentials)
	if w.Code != http.StatusInternalServerError || len(w.Result().Cookies()) != 0 {
		t.Fatalf("staff recovery without audit: %d, want 500 without cookies", w.Code)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM sessions`); n != before {
		t.Fatalf("staff recovery without audit added a session: %d to %d", before, n)
	}
}

func TestSingleTenantPasswordLoginKeepsOrdinaryAudit(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	if err := st.Users().CreateUser(t.Context(), &store.User{
		ID:           "usr_local-member",
		Username:     "local-member",
		PasswordHash: testPasswordHash(t, "SuperSecretPass123!"),
		Role:         "user",
		Status:       "active",
		SSOProvider:  "local",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	w := postLogin(srv, "192.0.2.16", map[string]string{"username": "local-member", "password": "SuperSecretPass123!"})
	if w.Code != http.StatusOK {
		t.Fatalf("single-tenant password login: %d %s", w.Code, w.Body.String())
	}
	records, _, err := st.Audit().ListAuditRecords(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Action != "auth.login" {
		t.Fatalf("single-tenant password login should still write only auth.login: %+v", records)
	}
}

type unavailableLoginAudit struct{ store.Store }

func (unavailableLoginAudit) Audit() store.AuditStore { return failedLoginAudit{} }

type failedLoginAudit struct{ store.AuditStore }

func (failedLoginAudit) LogAudit(context.Context, *store.AuditRecord) error {
	return errors.New("test audit unavailable")
}
