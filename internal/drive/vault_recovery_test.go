package drive_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

func recoveryMust[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// DB-M2: the chain no longer ends at record 256. It ends only at MaxRecoveryChainBytes, and a
// member reads it in pages from its pin's era.
func TestRecoveryChainPastTheOldLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, id := range []string{"chainer", "reader"} {
		if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, Email: id + "@local.test", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
			t.Fatal(err)
		}
	}
	d := st.Drive()
	identity := recoveryMust(vaultclient.GenerateIdentity())
	if err := d.EnrollVaultKey(ctx, "chainer", drive.VaultKey(identity.PublicKey())); err != nil {
		t.Fatal(err)
	}
	recovery := []*vaultclient.RecoveryKey{recoveryMust(vaultclient.GenerateRecoveryKey()), recoveryMust(vaultclient.GenerateRecoveryKey())}
	commit := func(up vaultclient.RecoveryUpload, err error) error {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return d.CommitVaultRecovery(ctx, "chainer", drive.VaultRecovery{Record: up.Record, Copy: up.Copy})
	}
	head := recoveryMust(vaultclient.RegisterRecovery(drive.DefaultOrg, "chainer", identity, recovery[0]))
	if err := commit(head, nil); err != nil {
		t.Fatal(err)
	}
	const rotations = 300
	for i := range rotations {
		up := recoveryMust(vaultclient.RotateRecovery(head.Record, identity, recovery[i%2], recovery[(i+1)%2]))
		if err := commit(up, nil); err != nil {
			t.Fatalf("rotation %d: %v", i+1, err)
		}
		head = up
	}
	held := recovery[rotations%2]
	replacement := recoveryMust(vaultclient.GenerateIdentity())
	if err := commit(vaultclient.ReplaceIdentity(head.Record, held, replacement)); err != nil {
		t.Fatal(err)
	}

	// Whole chain, in pages.
	var chain []vault.RecoveryRecord
	for after, more := int64(0), true; more; after = chain[len(chain)-1].Sequence {
		var page []vault.RecoveryRecord
		page, more, err = d.VaultRecoveryHistory(ctx, "reader", "chainer", "", after)
		if err != nil || len(page) > drive.RecoveryPage {
			t.Fatalf("page after %d: %d records, %v", after, len(page), err)
		}
		chain = append(chain, page...)
	}
	if len(chain) != rotations+2 {
		t.Fatalf("chain has %d records, want %d", len(chain), rotations+2)
	}
	old := vaultclient.MemberPin{User: "chainer", Fingerprint: identity.PublicKey().Fingerprint()}
	if got, err := vaultclient.VerifyRecoveryChain(chain, old); err != nil || got.Fingerprint() != replacement.PublicKey().Fingerprint() {
		t.Fatalf("whole chain: %v", err)
	}
	// From the replacement's era: the one record holding it.
	fresh := vaultclient.MemberPin{User: "chainer", Fingerprint: replacement.PublicKey().Fingerprint()}
	era, more, err := d.VaultRecoveryHistory(ctx, "reader", "chainer", fresh.Fingerprint, 0)
	if err != nil || more || len(era) != 1 || era[0].Sequence != rotations+2 {
		t.Fatalf("era read: %d records, more %v, %v", len(era), more, err)
	}
	if _, err := vaultclient.VerifyRecoveryChain(era, fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := vaultclient.VerifyRecoveryChain(era, old); err == nil {
		t.Fatal("a read starting after the pin verified")
	}
	if _, _, err := d.VaultRecoveryHistory(ctx, "reader", "chainer", vault.Digest([]byte("no such key")), 0); !errors.Is(err, vault.ErrMissing) {
		t.Fatalf("unknown key: %v", err)
	}

	// Schema 40's fill gives existing rows exactly what a commit writes.
	db := testdb.Open(t, cfg)
	snapshot := func() map[int64]string {
		out := map[int64]string{}
		rows, err := db.QueryContext(ctx, `SELECT sequence,key_fingerprint||':'||CAST(chain_bytes AS TEXT) FROM drive_vault_recovery`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var seq int64
			var v string
			if err := rows.Scan(&seq, &v); err != nil {
				t.Fatal(err)
			}
			out[seq] = v
		}
		return out
	}
	committed := snapshot()
	if _, err := db.ExecContext(ctx, `UPDATE drive_vault_recovery SET key_fingerprint='',chain_bytes=0`); err != nil {
		t.Fatal(err)
	}
	if err := drive.FillRecoveryEras(ctx, d); err != nil {
		t.Fatal(err)
	}
	filled := snapshot()
	if len(filled) != len(committed) {
		t.Fatalf("fill: %d rows, want %d", len(filled), len(committed))
	}
	for seq, v := range committed {
		if filled[seq] != v {
			t.Fatalf("fill of record %d: %q, want %q", seq, filled[seq], v)
		}
	}

	// Real SQLite upgrades to 40 from 39 and from 38: the version dispatch, not a direct call,
	// must add the columns and fill rows that existed before them, and era reads must work.
	if cfg.Driver != "postgres" {
		rollback := map[int][]string{
			39: {`DROP INDEX drive_vault_recovery_keys`,
				`ALTER TABLE drive_vault_recovery DROP COLUMN key_fingerprint`,
				`ALTER TABLE drive_vault_recovery DROP COLUMN chain_bytes`},
			38: {`DROP TRIGGER IF EXISTS drive_vault_rooms_usage_ins`,
				`DROP TRIGGER IF EXISTS drive_vault_rooms_usage_del`,
				`DROP TRIGGER IF EXISTS drive_vault_rooms_usage_upd`,
				`DROP INDEX drive_vault_rooms_binding`,
				`ALTER TABLE drive_vault_rooms DROP COLUMN history_bytes`,
				`ALTER TABLE drive_vault_rooms DROP COLUMN history_pending`,
				`ALTER TABLE drive_vault_rooms DROP COLUMN history_pending_at`,
				`ALTER TABLE drive_vault_retired_rooms DROP COLUMN removed`},
		}
		for _, from := range []int{39, 38} {
			steps := rollback[39]
			if from == 38 {
				steps = append(append([]string{}, steps...), rollback[38]...)
			}
			for _, q := range append(steps, fmt.Sprintf(`DELETE FROM drive_schema WHERE version>%d`, from)) {
				if _, err := db.ExecContext(ctx, q); err != nil {
					t.Fatal(from, q, err)
				}
			}
			up, err := drive.OpenAt(ctx, db, testdb.Key, 40)
			if err != nil {
				t.Fatalf("upgrade from %d: %v", from, err)
			}
			upgraded := snapshot()
			for seq, v := range committed {
				if upgraded[seq] != v {
					t.Fatalf("upgrade from %d, record %d: %q, want %q", from, seq, upgraded[seq], v)
				}
			}
			got, _, err := up.VaultRecoveryHistory(ctx, "reader", "chainer", fresh.Fingerprint, 0)
			if err != nil || len(got) != len(era) {
				t.Fatalf("upgrade from %d: era read %d records, want %d (%v)", from, len(got), len(era), err)
			}
		}
	}

	// The cap: a commit that would pass MaxRecoveryChainBytes is refused, one under it is not.
	next := recoveryMust(vaultclient.RotateRecovery(era[0], replacement, held, recovery[(rotations+1)%2]))
	for _, c := range []struct {
		used int64
		want error
	}{{drive.MaxRecoveryChainBytes - 1000, vault.ErrConflict}, {drive.MaxRecoveryChainBytes - 64<<10, nil}} {
		if _, err := db.ExecContext(ctx, `UPDATE drive_vault_recovery SET chain_bytes=? WHERE user_id='chainer' AND sequence=?`, c.used, era[0].Sequence); err != nil {
			t.Fatal(err)
		}
		if err := commit(next, nil); !errors.Is(err, c.want) {
			t.Fatalf("commit with %d bytes used: %v, want %v", c.used, err, c.want)
		}
	}
}

// Only the newest row keeps a keyring envelope: a rotation takes the older ciphertext with it.
func TestRecoveryKeyringEnvelopeLivesOnTheNewestRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Users().CreateUser(ctx, &store.User{ID: "enveloped", Username: "enveloped", Email: "e@local.test", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	d := st.Drive()
	identity := recoveryMust(vaultclient.GenerateIdentity())
	if err := d.EnrollVaultKey(ctx, "enveloped", drive.VaultKey(identity.PublicKey())); err != nil {
		t.Fatal(err)
	}
	first, second := recoveryMust(vaultclient.GenerateRecoveryKey()), recoveryMust(vaultclient.GenerateRecoveryKey())
	envelope := append([]byte{1}, make([]byte, 40)...)
	up := recoveryMust(vaultclient.RegisterRecovery(drive.DefaultOrg, "enveloped", identity, first))
	if err := d.CommitVaultRecovery(ctx, "enveloped", drive.VaultRecovery{Record: up.Record, Copy: up.Copy, Envelope: envelope}); err != nil {
		t.Fatal(err)
	}
	// A reseal replaces the envelope and nothing beside it.
	resealed := append([]byte{1}, bytes.Repeat([]byte{7}, 50)...)
	head := up.Record.Hash()
	for what, tc := range map[string]struct {
		user, head string
		envelope   []byte
		want       error
	}{
		"no envelope":         {"enveloped", head, nil, vault.ErrInvalid},
		"not an envelope":     {"enveloped", head, make([]byte, 40), vault.ErrInvalid},
		"another record":      {"enveloped", strings.Repeat("0", 64), resealed, vault.ErrConflict},
		"nobody's account":    {"nobody", head, resealed, vault.ErrDenied},
		"the newest envelope": {"enveloped", head, resealed, nil},
	} {
		if err := d.ResealVaultRecovery(ctx, tc.user, tc.head, tc.envelope); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", what, err, tc.want)
		}
	}
	got, err := d.VaultRecoveryCopy(ctx, "enveloped")
	if err != nil || !bytes.Equal(got.Envelope, resealed) || !bytes.Equal(got.Copy, up.Copy) || got.Record.Hash() != head {
		t.Fatalf("after the reseal: %+v, %v", got, err)
	}
	rotated := recoveryMust(vaultclient.RotateRecovery(up.Record, identity, first, second))
	if err := d.CommitVaultRecovery(ctx, "enveloped", drive.VaultRecovery{Record: rotated.Record, Copy: rotated.Copy}); err != nil {
		t.Fatal(err)
	}
	// That rotation left no envelope: a reseal is no way to add one.
	if err := d.ResealVaultRecovery(ctx, "enveloped", rotated.Record.Hash(), resealed); !errors.Is(err, vault.ErrConflict) {
		t.Fatalf("an envelope where there was none: %v", err)
	}
	if err := d.ResealVaultRecovery(ctx, "enveloped", head, resealed); !errors.Is(err, vault.ErrConflict) {
		t.Fatalf("an envelope of the older recovery identity: %v", err)
	}
	var kept int
	if err := testdb.Open(t, cfg).QueryRow(`SELECT COUNT(*) FROM drive_vault_recovery WHERE keyring_envelope<>''`).Scan(&kept); err != nil || kept != 0 {
		t.Fatalf("%d envelopes survive the rotation (%v)", kept, err)
	}
}

// The first registration enrols the account key it names: the server holds both or neither, also
// when it is cut off between the two. A key enrolled before by an older client still registers.
func TestRegisteringRecoveryEnrolsTheKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, id := range []string{"once", "older", "reader"} {
		if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, Email: id + "@local.test", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
			t.Fatal(err)
		}
	}
	d, db := st.Drive(), testdb.Open(t, cfg)
	identity, other := recoveryMust(vaultclient.GenerateIdentity()), recoveryMust(vaultclient.GenerateIdentity())
	first, second := recoveryMust(vaultclient.GenerateRecoveryKey()), recoveryMust(vaultclient.GenerateRecoveryKey())
	commit := func(user string, up vaultclient.RecoveryUpload) error {
		return d.CommitVaultRecovery(ctx, user, drive.VaultRecovery{Record: up.Record, Copy: up.Copy})
	}
	holds := func(user string, key *vaultclient.Identity, events string) {
		t.Helper()
		got, err := d.VaultUserKey(ctx, "reader", user)
		_, cerr := d.VaultRecoveryCopy(ctx, user)
		var log string
		for _, e := range strs(t, db, `SELECT action FROM drive_events WHERE user_id=? ORDER BY action`, user) {
			log += e + " "
		}
		if key == nil {
			if !errors.Is(err, vault.ErrMissing) || !errors.Is(cerr, vault.ErrMissing) || log != "" {
				t.Fatalf("%s: want nothing, key %v, recovery %v, events %q", user, err, cerr, log)
			}
			return
		}
		if err != nil || cerr != nil || got.Fingerprint() != key.PublicKey().Fingerprint() || log != events {
			t.Fatalf("%s: key %v, recovery %v, events %q", user, err, cerr, log)
		}
	}
	up := recoveryMust(vaultclient.RegisterRecovery(drive.DefaultOrg, "once", identity, first))

	// Only a registration enrols, and only one that its own keys signed.
	replaced := recoveryMust(vaultclient.ReplaceIdentity(up.Record, first, other))
	if err := commit("once", replaced); !errors.Is(err, vault.ErrMissing) {
		t.Fatalf("a replacement without a key: %v", err)
	}
	forged := up
	forged.Record.Key = vault.Key(other.PublicKey())
	if err := commit("once", forged); !errors.Is(err, vault.ErrInvalid) {
		t.Fatalf("a registration the key did not sign: %v", err)
	}
	if err := commit("reader", up); !errors.Is(err, vault.ErrDenied) {
		t.Fatalf("another account's registration: %v", err)
	}
	holds("once", nil, "")

	// The key's row is written, then the recovery row fails.
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`ALTER TABLE drive_vault_recovery RENAME COLUMN chain_bytes TO cut`)
	if err := commit("once", up); err == nil {
		t.Fatal("committed without the recovery row")
	}
	exec(`ALTER TABLE drive_vault_recovery RENAME COLUMN cut TO chain_bytes`)
	holds("once", nil, "")

	const both = "vault.key_enrolled vault.recovery_register "
	for range 2 { // and an exact retry
		if err := commit("once", up); err != nil {
			t.Fatal(err)
		}
		holds("once", identity, both)
	}
	// Another browser that set up at the same time: refused, nothing changes.
	if err := commit("once", recoveryMust(vaultclient.RegisterRecovery(drive.DefaultOrg, "once", other, second))); !errors.Is(err, vault.ErrConflict) {
		t.Fatalf("a second first setup: %v", err)
	}
	if err := d.EnrollVaultKey(ctx, "once", drive.VaultKey(identity.PublicKey())); err != nil {
		t.Fatalf("an older client's enrolment after it: %v", err)
	}
	holds("once", identity, both)

	// An older client enrols first and registers after.
	if err := d.EnrollVaultKey(ctx, "older", drive.VaultKey(identity.PublicKey())); err != nil {
		t.Fatal(err)
	}
	if err := commit("older", recoveryMust(vaultclient.RegisterRecovery(drive.DefaultOrg, "older", other, second))); !errors.Is(err, vault.ErrConflict) {
		t.Fatalf("a registration of another key: %v", err)
	}
	if err := commit("older", recoveryMust(vaultclient.RegisterRecovery(drive.DefaultOrg, "older", identity, first))); err != nil {
		t.Fatal(err)
	}
	holds("older", identity, both)
}
