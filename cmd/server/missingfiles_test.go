package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	iofs "io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// The command names a file whose bytes are gone, or not all there, by its ID, beside a running server,
// and counts the stored files that the database doesn't name.
func TestMissingFilesCommand(t *testing.T) {
	singleTenantOnly(t)
	ctx := context.Background()
	data := t.TempDir()
	t.Setenv("KY_DATA_DIR", data)
	t.Setenv("KY_APP_URL", "https://drive.example.test")
	t.Setenv("KY_SCIM_TOKEN", "private-scim-token")
	cfg, err := config.LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, cfg.Database, cfg.Security.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	user := &store.User{Username: "one", DisplayName: "One", Role: "admin", Status: "active"}
	if err := st.Users().CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	d := st.Drive()
	w, err := d.EnsurePersonalWorkspace(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	k, err := d.KeysFor(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	blobs := filepath.Join(cfg.Database.DataDir, "blobs")
	var files []drive.File
	for _, name := range []string{"kept-name", "lost-name"} {
		v, err := drive.WriteBlob(objects.Dir(blobs), k, strings.NewReader(name), 100)
		if err != nil {
			t.Fatal(err)
		}
		f, err := d.Publish(ctx, user.ID, drive.File{Workspace: w, Name: name}, v, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	run := func() string {
		t.Helper()
		var out, errs strings.Builder
		if err := missingFiles(ctx, []string{"-rate", "1000"}, &out, &errs); err != nil || errs.Len() != 0 {
			t.Fatalf("%v %s", err, errs.String())
		}
		return out.String()
	}
	if got := run(); got != "checked 2, missing 0, wrong size 0, not checked 0\nstored 2, not in the database 0 (0 bytes), too new to say 0\n" {
		t.Fatal(got)
	}
	cut := filepath.Join(blobs, files[1].Blob)
	info, err := os.Stat(cut)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(cut, info.Size()-1); err != nil {
		t.Fatal(err)
	}
	got := run()
	if !strings.HasPrefix(got, "wrong size\tfile\t"+files[1].ID+"\trevision=1\tcurrent\t") || !strings.Contains(got, fmt.Sprintf("\tbytes=%d\nchecked 2, missing 0, wrong size 1, not checked 0\n", info.Size()-1)) {
		t.Fatal(got)
	}
	if err := os.Remove(cut); err != nil {
		t.Fatal(err)
	}
	// A copy of the storage has files that the database, restored from before them, does not name.
	old := time.Now().Add(-2 * drive.OrphanGrace())
	for i, size := range []int{10, 20, 40} {
		name := filepath.Join(blobs, fmt.Sprintf("00000000-0000-4000-8000-%012d", i))
		if err := os.WriteFile(name, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			if err := os.Chtimes(name, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	got = run()
	if !strings.HasPrefix(got, "missing\tfile\t"+files[1].ID+"\trevision=1\tcurrent\t") ||
		!strings.HasSuffix(got, "\nchecked 2, missing 1, wrong size 0, not checked 0\nstored 4, not in the database 2 (30 bytes), too new to say 1\n") ||
		strings.Contains(got, files[0].ID) || strings.Contains(got, "-name") {
		t.Fatal(got)
	}
	if err := missingFiles(ctx, []string{"-rate", "0"}, os.Stdout, os.Stderr); err == nil {
		t.Error("rate 0 accepted")
	}
}

// On a hosted install it asks for the object under the org's own prefix, with a HEAD only, and lists
// what is stored under this server's cells and the staff organisation.
func TestMissingFilesLooksInTheOrgsPrefix(t *testing.T) {
	const org, staff = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	const want = "/drive/kydrive/cells/eu-1/orgs/" + org + "/blobs/here"
	keys := map[string]int{
		"kydrive/cells/eu-1/orgs/" + org + "/blobs/here":            7,
		"kydrive/cells/eu-1/orgs/" + org + "/uploads/x/0":           8,
		"kydrive/cells/eu-9/orgs/" + staff + "/blobs/theirs":        9,
		"kydrive/cells/eu-9/orgs/" + org + "/blobs/another-cells":   10,
		"kydrive/cells/eu-1/orgs-old/" + org + "/blobs/not-an-org1": 11,
	}
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated>`)
			for _, k := range slices.Sorted(maps.Keys(keys)) {
				if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
					fmt.Fprintf(w, `<Contents><Key>%s</Key><Size>%d</Size><LastModified>2026-12-01T00:00:00Z</LastModified></Contents>`, k, keys[k])
				}
			}
			fmt.Fprint(w, `</ListBucketResult>`)
		case r.Method != http.MethodHead:
			t.Errorf("%s %s", r.Method, r.URL.Path)
		case r.URL.Path == want:
			w.Header().Set("Content-Length", "7")
		case strings.HasSuffix(r.URL.Path, "/broken"):
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s3.Close()
	cfg := &config.Config{Database: config.DatabaseConfig{Cells: []string{"eu-1"}, StaffOrg: staff},
		ObjectStorage: config.ObjectStorageConfig{Endpoint: s3.URL, Region: "eu", Bucket: "drive", AccessKey: "id", SecretKey: "secret", PathStyle: true, Prefix: "kydrive"}}
	files, err := storedFiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for blob, want := range map[string]struct {
		size         int64
		gone, failed bool
	}{"here": {size: 7}, "gone": {gone: true, failed: true}, "broken": {failed: true}} {
		size, err := files.size(t.Context(), drive.Stored{Home: "eu-1", Org: org, Blob: blob})
		if size != want.size || (err != nil) != want.failed || errors.Is(err, iofs.ErrNotExist) != want.gone {
			t.Errorf("%s: %d %v", blob, size, err)
		}
	}
	if got := files.where(drive.Stored{Home: "eu-1", Org: org, Blob: "here"}); "/drive/"+got != want {
		t.Error(got)
	}
	for home, want := range map[string]string{"eu-9": org + "/here 7," + staff + "/theirs 9,", "eu-1": org + "/here 7,", "": org + "/here 7,"} {
		got := ""
		if err := files.each(t.Context(), home, func(org, blob string, size int64, modified time.Time) error {
			got += fmt.Sprintf("%s/%s %d,", org, blob, size)
			if modified.Year() != 2026 {
				t.Error(modified)
			}
			return nil
		}); err != nil || got != want {
			t.Errorf("staff home %q: %q, want %q, %v", home, got, want, err)
		}
	}
}

// Files that the database does not name are counted for each organisation, and one it does not know is
// said to be unknown.
func TestUnnamedFilesByOrganisation(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const live = `CREATE TABLE drive_orgs(id TEXT,home_region TEXT); INSERT INTO drive_orgs VALUES('org-a','eu-1'),('staff','eu-9');
CREATE TABLE drive_versions(blob TEXT); CREATE TABLE drive_vault_versions(blob TEXT); CREATE TABLE drive_public_links(blob TEXT,released INTEGER);
CREATE TABLE drive_vault_editor_blobs(checkpoint_object TEXT,checkpoint_digest TEXT,checkpoint_until INTEGER);`
	if _, err := db.Exec(live); err != nil {
		t.Fatal(err)
	}
	blob := func(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }
	if _, err := db.Exec(`INSERT INTO drive_versions VALUES(?)`, blob(0)); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	files := fileStorage{each: func(_ context.Context, home string, fn eachFile) error {
		if home != "eu-9" {
			t.Error(home)
		}
		for n := range 1201 { // more than two batches; every one but the first is not named
			if err := fn("org-a", blob(n), 2, old.Add(time.Duration(n)*time.Second)); err != nil {
				return err
			}
		}
		return errors.Join(fn("org-a", "a draft", 5, old), fn("org-b", blob(9000), 3, old), fn("org-b", blob(9001), 3, time.Now()))
	}}
	var out strings.Builder
	if err := unnamedFiles(t.Context(), db, files, "staff", &out); err != nil {
		t.Fatal(err)
	}
	want := "not in the database\torg=org-a\tfiles=1200\tbytes=2400\tnewest=2026-12-01T10:20:00Z\n" +
		"not in the database\torg=org-b\tfiles=1\tbytes=3\tnewest=2026-12-01T10:00:00Z\tthe database does not know this organisation\n" +
		"stored 1203, not in the database 1201 (2403 bytes), too new to say 1\n"
	if out.String() != want {
		t.Fatalf("%s\nwant\n%s", out.String(), want)
	}
}
