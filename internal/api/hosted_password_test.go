package api_test

import (
	"net/http"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/store"
)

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
