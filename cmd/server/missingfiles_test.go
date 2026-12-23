package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// The command names a file whose bytes are gone by its ID, beside a running server.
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
	if got := run(); got != "checked 2, missing 0, not checked 0\n" {
		t.Fatal(got)
	}
	if err := os.Remove(filepath.Join(blobs, files[1].Blob)); err != nil {
		t.Fatal(err)
	}
	got := run()
	if !strings.HasPrefix(got, "missing\tfile\t"+files[1].ID+"\trevision=1\tcurrent\t") || !strings.HasSuffix(got, "\nchecked 2, missing 1, not checked 0\n") ||
		strings.Contains(got, files[0].ID) || strings.Contains(got, "-name") {
		t.Fatal(got)
	}
	if err := missingFiles(ctx, []string{"-rate", "0"}, os.Stdout, os.Stderr); err == nil {
		t.Error("rate 0 accepted")
	}
}

// On a hosted install it asks for the object under the org's own prefix, with a HEAD only.
func TestMissingFilesLooksInTheOrgsPrefix(t *testing.T) {
	const want = "/drive/kydrive/cells/eu-1/orgs/11111111-1111-4111-8111-111111111111/blobs/here"
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodHead:
			t.Errorf("%s %s", r.Method, r.URL.Path)
		case r.URL.Path == want:
		case strings.HasSuffix(r.URL.Path, "/broken"):
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s3.Close()
	cfg := &config.Config{ObjectStorage: config.ObjectStorageConfig{Endpoint: s3.URL, Region: "eu", Bucket: "drive", AccessKey: "id", SecretKey: "secret", PathStyle: true, Prefix: "kydrive"}}
	has, where, err := storedLookup(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for blob, want := range map[string]struct{ found, failed bool }{"here": {true, false}, "gone": {false, false}, "broken": {false, true}} {
		s := drive.Stored{Home: "eu-1", Org: "11111111-1111-4111-8111-111111111111", Blob: blob}
		if ok, err := has(context.Background(), s); ok != want.found || (err != nil) != want.failed {
			t.Errorf("%s: %v %v", blob, ok, err)
		}
	}
	if got := where(drive.Stored{Home: "eu-1", Org: "11111111-1111-4111-8111-111111111111", Blob: "here"}); "/drive/"+got != want {
		t.Error(got)
	}
}
