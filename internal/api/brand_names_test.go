package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

func TestWriteUnavailableUsesFlavourBrand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		multi bool
		want  string
	}{
		{name: "single-tenant", multi: false, want: "KyDrive"},
		{name: "multi-tenant", multi: true, want: "Krotri Drive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dbCfg := config.DatabaseConfig{DSN: filepath.Join(dir, "drive.db"), DataDir: dir}
			if tc.multi {
				dbCfg.Tenancy = drive.TenancyMulti
				dbCfg.StaffOrg = "5ea1f000-0000-4000-8000-000000000001"
				dbCfg.Cells = []string{"c1"}
			}
			st, err := store.Open(context.Background(), dbCfg, bytes.Repeat([]byte{1}, 32))
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })
			s := &Server{config: &config.Config{}, store: st}

			rr := httptest.NewRecorder()
			s.writeUnavailable(rr, drive.ErrOrgNotActive)
			if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), tc.want+" is not active for your organization") {
				t.Fatalf("orgNotActive = %d %s, want %q", rr.Code, rr.Body.String(), tc.want)
			}

			rr = httptest.NewRecorder()
			s.writeUnavailable(rr, errors.New("db down"))
			if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "KyDrive is temporarily unavailable; try again") {
				t.Fatalf("unavailable = %d %s, want exact client-matched unavailable text", rr.Code, rr.Body.String())
			}
		})
	}
}
