package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/ky-primitives/recoverykey"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

var ipHashRe = regexp.MustCompile(`^iph_[0-9a-f]{16}$`)

type failingPairer struct {
	err error
}

func (f failingPairer) ClaimPairing(context.Context, string, string, string, string) (recoveryclient.PairingResult, error) {
	return recoveryclient.PairingResult{}, f.err
}

func (f failingPairer) Deposit(context.Context, string, string, []byte) (recoveryclient.Receipt, error) {
	return recoveryclient.Receipt{}, errors.New("not implemented")
}

func TestAuditRecordsOmitRawIPAndHashFailures(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	ctx := context.Background()

	const (
		rawIP1   = "198.51.100.42"
		rawIP2   = "203.0.113.77"
		rawUA    = "CanaryPrivacyUA/9.9"
		password = "SuperSecretPass123!"
	)

	hash := testPasswordHash(t, password)
	admin := &store.User{
		ID:           "usr_privacy_admin",
		Username:     "privacy_admin",
		Email:        "privacy_admin@example.invalid",
		DisplayName:  "Privacy Admin",
		PasswordHash: hash,
		Role:         "admin",
		Status:       "active",
		SSOProvider:  "local",
	}
	if err := st.Users().CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}

	// Sign in via HTTP so login audit and session persistence are both exercised.
	loginBody, _ := json.Marshal(map[string]string{"username": admin.Username, "password": password})
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(loginBody))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("User-Agent", rawUA)
	loginReq.RemoteAddr = rawIP1 + ":50001"
	lw := httptest.NewRecorder()
	srv.ServeHTTP(lw, loginReq)
	if lw.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", lw.Code, lw.Body.String())
	}
	cookie := sessionCookie(lw)
	if cookie == nil {
		t.Fatal("missing session cookie")
	}

	authedReq := func(method, path, body, ip string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", rawUA)
		req.RemoteAddr = ip + ":50002"
		req.AddCookie(cookie)
		api.SignCSRFForTest(srv, req)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}

	// Success admin actions: must persist ip_address == "".
	if w := authedReq(http.MethodPut, "/api/drive/guest-links-policy", `{"enabled":true,"max_days":14}`, rawIP1); w.Code != http.StatusOK {
		t.Fatalf("guest-links-policy: %d %s", w.Code, w.Body.String())
	}
	if w := authedReq(http.MethodPut, "/api/drive/device-policy", `{"wipe_default":true,"wipe_locked":false}`, rawIP1); w.Code != http.StatusOK {
		t.Fatalf("device-policy: %d %s", w.Code, w.Body.String())
	}
	if w := authedReq(http.MethodPut, "/api/drive/trash-retention", `{"trash_days":30}`, rawIP1); w.Code != http.StatusOK {
		t.Fatalf("trash-retention: %d %s", w.Code, w.Body.String())
	}
	if w := authedReq(http.MethodPost, "/api/auth/step-up", `{"password":"`+password+`"}`, rawIP1); w.Code != http.StatusOK {
		t.Fatalf("step-up: %d %s", w.Code, w.Body.String())
	}

	// Failure audit rows: pair-remote failing from rawIP1 twice and rawIP2 once.
	api.SetRecoveryClientForTest(srv, failingPairer{err: errors.New("claim refused")})
	pairBody := `{"recovery_url":"https://recovery.example.invalid","pairing_code":"123456"}`
	if w := authedReq(http.MethodPost, "/api/backup/pair-remote", pairBody, rawIP1); w.Code != http.StatusBadRequest {
		t.Fatalf("pair-remote fail 1: %d %s", w.Code, w.Body.String())
	}
	if w := authedReq(http.MethodPost, "/api/backup/pair-remote", pairBody, rawIP1); w.Code != http.StatusBadRequest {
		t.Fatalf("pair-remote fail 2: %d %s", w.Code, w.Body.String())
	}
	if w := authedReq(http.MethodPost, "/api/backup/pair-remote", pairBody, rawIP2); w.Code != http.StatusBadRequest {
		t.Fatalf("pair-remote fail 3: %d %s", w.Code, w.Body.String())
	}

	// Successful pair-remote must store ip_address == "".
	priv, err := recoverykey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	api.SetRecoveryClientForTest(srv, fakePairer{result: recoveryclient.PairingResult{
		APIToken: "tok-secret",
		Key:      recoveryclient.RecoveryKey{Public: priv.Public(), Threshold: 2, TotalShares: 3},
	}})
	if w := authedReq(http.MethodPost, "/api/backup/pair-remote", pairBody, rawIP1); w.Code != http.StatusOK {
		t.Fatalf("pair-remote ok: %d %s", w.Code, w.Body.String())
	}

	// Password change (success) must also store ip_address == "".
	changeBody, _ := json.Marshal(map[string]string{
		"current_password": password,
		"new_password":     "BrandNewSecretPass456!",
	})
	if w := authedReq(http.MethodPost, "/api/auth/change-password", string(changeBody), rawIP1); w.Code != http.StatusOK {
		t.Fatalf("change-password: %d %s", w.Code, w.Body.String())
	}

	records, _, err := st.Audit().ListAuditRecords(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}

	var failedHashes []string
	seenSuccess := map[string]bool{}
	for _, rec := range records {
		for _, canary := range []string{rawIP1, rawIP2, rawUA, admin.Username, admin.Email} {
			if strings.Contains(rec.IPAddress, canary) || strings.Contains(rec.Resource, canary) || strings.Contains(rec.Details, canary) {
				t.Errorf("audit record %q leaked canary %q: %+v", rec.Action, canary, rec)
			}
		}
		if rec.Action == "backup.pair_failed" {
			if !ipHashRe.MatchString(rec.IPAddress) {
				t.Errorf("failure audit %q ip_address=%q, want iph_<16 hex>", rec.Action, rec.IPAddress)
			}
			failedHashes = append(failedHashes, rec.IPAddress)
			continue
		}
		if rec.IPAddress != "" {
			t.Errorf("success audit %q persisted non-empty ip_address=%q", rec.Action, rec.IPAddress)
		}
		seenSuccess[rec.Action] = true
	}

	for _, action := range []string{
		"auth.login",
		"admin.guest_links",
		"admin.device_policy",
		"admin.trash_retention",
		"auth.step_up",
		"backup.paired",
		"auth.password_changed",
	} {
		if !seenSuccess[action] {
			t.Errorf("expected success audit %q to be recorded", action)
		}
	}
	if len(failedHashes) != 3 {
		t.Fatalf("got %d backup.pair_failed rows, want 3", len(failedHashes))
	}
	// ListAuditRecords is newest first: [rawIP2, rawIP1, rawIP1].
	if failedHashes[1] != failedHashes[2] {
		t.Errorf("same client IP hashed inconsistently within 24h window: %q vs %q", failedHashes[1], failedHashes[2])
	}
	if failedHashes[0] == failedHashes[1] {
		t.Errorf("distinct client IPs produced colliding hashes: %q", failedHashes[0])
	}
}

func TestStaffReadAuditsRoutePatternNotRawPath(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)

	const canaryQuery = "canary_account_99"
	w := m.call("staff", "org-a", http.MethodGet, "/api/staff/public-links?account=a1&extra="+canaryQuery)
	if w.Code != http.StatusOK {
		t.Fatalf("staff public-links: %d %s", w.Code, w.Body.String())
	}
	w = m.call("staff", "org-a", http.MethodGet, "/api/drive/audit?cursor="+canaryQuery)
	if w.Code != http.StatusOK {
		t.Fatalf("staff audit: %d %s", w.Code, w.Body.String())
	}

	rows, err := m.db.Query(`SELECT resource FROM drive_events WHERE action='staff.read' AND org_id='org-a' ORDER BY created ASC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var res string
		if err := rows.Scan(&res); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(res, canaryQuery) {
			t.Errorf("staff.read resource leaked query value: %q", res)
		}
		got = append(got, res)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{"GET /api/staff/public-links", "GET /api/drive/audit"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("staff.read resources = %q, want %q", got, want)
	}
}

func TestSessionsOmitIPAndUserAgent(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	ctx := context.Background()

	user := &store.User{
		ID:          "usr_sess_privacy",
		Username:    "sess_privacy",
		Role:        "user",
		Status:      "active",
		SSOProvider: "kysignon",
		SSOSubject:  "sub_sess_privacy",
	}
	if err := st.Users().CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	sm := auth.NewSessionManager(st, cfg.Security)
	newReq := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
		r.RemoteAddr = "198.51.100.88:44321"
		r.Header.Set("X-Forwarded-For", "203.0.113.10")
		r.Header.Set("User-Agent", "CanaryBrowser/1.0")
		return r
	}

	for name, issue := range map[string]func() (string, error){
		"password": func() (string, error) {
			_, raw, err := sm.IssueSession(ctx, httptest.NewRecorder(), newReq(), user)
			return raw, err
		},
		"sso": func() (string, error) {
			_, raw, err := sm.IssueSSOSession(ctx, httptest.NewRecorder(), newReq(), user, "sid-1", time.Now().UTC())
			return raw, err
		},
		"export": func() (string, error) {
			_, raw, err := sm.IssueExportSession(ctx, httptest.NewRecorder(), newReq(), user, "sid-2", time.Now().UTC())
			return raw, err
		},
	} {
		raw, err := issue()
		if err != nil {
			t.Fatalf("%s session: %v", name, err)
		}
		got, err := st.Sessions().GetSession(ctx, crypto.SHA256Hex([]byte(raw)))
		if err != nil {
			t.Fatalf("%s GetSession: %v", name, err)
		}
		if got.IPAddress != "" || got.UserAgent != "" {
			t.Errorf("%s session persisted ip=%q ua=%q, want both empty", name, got.IPAddress, got.UserAgent)
		}
	}
}

// TestNoRawIPOrPIIInLogsAndAudits walks non-test Go source files across the repository and
// refuses regressions that persist raw client IPs, User-Agents, raw URL paths, or plaintext
// user identifiers into audit records, sessions, staff reads, or application logs.
func TestNoRawIPOrPIIInLogsAndAudits(t *testing.T) {
	t.Parallel()
	root := filepath.Clean(filepath.Join("..", ".."))
	fset := token.NewFileSet()

	forbiddenLogKeys := map[string]bool{
		"ip": true, "remote_ip": true, "client_ip": true, "user_agent": true,
		"email": true, "username": true, "sender": true, "recipient": true,
		"subject": true, "body": true, "snippet": true, "password": true,
		"secret": true, "token": true, "device_secret": true, "csrf_token": true,
	}
	forbiddenPIISelectors := map[string]bool{
		"Username": true, "DisplayName": true, "Email": true, "PreferredUsername": true,
		"UserAgent": true,
	}

	for _, dir := range []string{"cmd", "internal", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(fset, p, nil, 0)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			ast.Inspect(file, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CompositeLit:
					typeName := exprName(node.Type)
					if typeName == "AuditRecord" || strings.HasSuffix(typeName, ".AuditRecord") {
						for _, elt := range node.Elts {
							kv, ok := elt.(*ast.KeyValueExpr)
							if !ok {
								continue
							}
							key := exprName(kv.Key)
							if key == "IPAddress" && callsAny(kv.Value, "requestIP", "ClientIP") {
								t.Errorf("%s:%d: AuditRecord.IPAddress must never receive raw client IP", rel, fset.Position(kv.Pos()).Line)
							}
							if (key == "Resource" || key == "Details") && refsSelector(kv.Value, "Username", "DisplayName", "Email") {
								t.Errorf("%s:%d: AuditRecord.%s must use opaque IDs, not plaintext user PII", rel, fset.Position(kv.Pos()).Line, key)
							}
						}
					}
					if typeName == "Session" || strings.HasSuffix(typeName, ".Session") {
						for _, elt := range node.Elts {
							kv, ok := elt.(*ast.KeyValueExpr)
							if !ok {
								continue
							}
							key := exprName(kv.Key)
							if (key == "IPAddress" || key == "UserAgent") && !isEmptyStringLit(kv.Value) {
								t.Errorf("%s:%d: Session.%s must remain empty (Decision #2)", rel, fset.Position(kv.Pos()).Line, key)
							}
						}
					}
				case *ast.CallExpr:
					sel, ok := node.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					if sel.Sel.Name == "StaffRead" {
						for _, arg := range node.Args {
							if refsSelector(arg, "Path") && strings.Contains(exprName(arg), "URL") {
								t.Errorf("%s:%d: StaffRead must record route pattern, not raw URL.Path", rel, fset.Position(node.Pos()).Line)
							}
						}
					}
					pkg := exprName(sel.X)
					if pkg == "log" || pkg == "slog" || pkg == "logging" {
						for _, arg := range node.Args {
							if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
								if unq, err := strconv.Unquote(lit.Value); err == nil && forbiddenLogKeys[strings.ToLower(unq)] {
									t.Errorf("%s:%d: forbidden PII log key %q", rel, fset.Position(lit.Pos()).Line, unq)
								}
							}
							if callsAny(arg, "requestIP", "ClientIP", "UserAgent") {
								t.Errorf("%s:%d: log call must not emit raw client IP or User-Agent", rel, fset.Position(arg.Pos()).Line)
							}
							if refsAnySelector(arg, forbiddenPIISelectors) {
								t.Errorf("%s:%d: log call must not emit plaintext user PII", rel, fset.Position(arg.Pos()).Line)
							}
						}
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func exprName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprName(x.X) + "." + x.Sel.Name
	case *ast.StarExpr:
		return exprName(x.X)
	default:
		return ""
	}
}

func isEmptyStringLit(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.STRING && (lit.Value == `""` || lit.Value == "``")
}

func callsAny(e ast.Expr, names ...string) bool {
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			if want[fn.Name] {
				found = true
			}
		case *ast.SelectorExpr:
			if want[fn.Sel.Name] {
				found = true
			}
		}
		return !found
	})
	return found
}

func refsSelector(e ast.Expr, names ...string) bool {
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	return refsAnySelector(e, want)
}

func refsAnySelector(e ast.Expr, want map[string]bool) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found {
			return false
		}
		if sel, ok := n.(*ast.SelectorExpr); ok && want[sel.Sel.Name] {
			found = true
			return false
		}
		return true
	})
	return found
}
