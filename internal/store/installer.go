package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
)

const InstallerConfigKey = "installer.config"

type installerIdentity struct {
	SetupID string `json:"setupId"`
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
	UserID  string `json:"userId"`
	Role    string `json:"role"`
}

// ApplyInstaller commits accounts, ownership and audits together. It never adopts
// another account, changes credentials or takes ownership of pre-existing settings.
func (s *SQLStore) ApplyInstaller(ctx context.Context, b applysetup.Common, check bool) (applysetup.Report, error) {
	r := applysetup.NewReport(b)
	if err := b.Validate("kydrive", "/api/sso/kysignon/callback"); err != nil {
		return r, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return r, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	setting := func(key string) (string, error) {
		var value string
		err := tx.QueryRowContext(ctx, s.rebind(`SELECT value FROM server_settings WHERE key=?`), key).Scan(&value)
		return value, err
	}
	put := func(key, value, action, resource string) error {
		if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?)`), key, value, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.auditSQL(), "", action, resource, b.SetupID, "installer-local", now)
		return err
	}
	// Configuration records hold target-side file references, never credentials.
	configBundle := applysetup.Common{Schema: b.Schema, Service: b.Service, SetupID: b.SetupID, SSO: b.SSO, Backup: b.Backup}
	if b.SSO != nil || b.Backup != nil {
		raw, err := json.Marshal(configBundle)
		if err != nil {
			return r, err
		}
		existing, err := setting(InstallerConfigKey)
		obj := applysetup.Object{Kind: "configuration", Name: "runtime"}
		switch {
		case err == nil:
			if existing != string(raw) {
				return r, errors.New("installer configuration ownership or values conflict")
			}
			r.Present = append(r.Present, obj)
		case errors.Is(err, sql.ErrNoRows):
			if check {
				return r, errors.New("installer configuration is absent")
			}
			if err = put(InstallerConfigKey, string(raw), "installer.configuration_created", b.Service); err != nil {
				return r, err
			}
			r.Created = append(r.Created, obj)
		default:
			return r, err
		}
	}
	for i, list := range [][]applysetup.Identity{b.Admins, b.Everyday} {
		role := "user"
		if i == 0 {
			role = "admin"
		}
		for _, identity := range list {
			hash := sha256.Sum256([]byte(identity.Issuer + "\x00" + identity.Subject))
			key := "installer.user." + hex.EncodeToString(hash[:])
			existing, err := setting(key)
			obj := applysetup.Object{Kind: "identity", Name: identity.Username}
			if err == nil {
				var owned installerIdentity
				if json.Unmarshal([]byte(existing), &owned) != nil || owned.SetupID != b.SetupID || owned.Issuer != identity.Issuer || owned.Subject != identity.Subject || owned.Role != role {
					return r, errors.New("installer identity ownership conflicts")
				}
				var provider, subject, name, currentRole, status string
				if err = tx.QueryRowContext(ctx, s.rebind(`SELECT sso_provider,sso_subject,username,role,status FROM users WHERE id=?`), owned.UserID).Scan(&provider, &subject, &name, &currentRole, &status); err != nil {
					return r, err
				}
				if provider != "scim" || subject != identity.Subject || name != identity.Username || currentRole != role || status != "active" {
					return r, errors.New("installer identity drift requires explicit operator resolution")
				}
				obj.ID = owned.UserID
				r.Present = append(r.Present, obj)
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return r, err
			}
			if check {
				return r, errors.New("installer identity is absent")
			}
			var count int
			if err = tx.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM users WHERE lower(username)=lower(?) OR (sso_subject<>'' AND sso_subject=?)`), identity.Username, identity.Subject).Scan(&count); err != nil {
				return r, err
			}
			if count != 0 {
				return r, errors.New("installer refuses to adopt an existing identity")
			}
			id := "usr_" + hex.EncodeToString(hash[:12])
			if _, err = tx.ExecContext(ctx, s.rebind(`INSERT INTO users(id,username,email,display_name,role,status,sso_provider,sso_subject,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`), id, identity.Username, identity.Email, identity.Username, role, "active", "scim", identity.Subject, now, now); err != nil {
				return r, err
			}
			owned, err := json.Marshal(installerIdentity{b.SetupID, identity.Issuer, identity.Subject, id, role})
			if err != nil {
				return r, err
			}
			if err = put(key, string(owned), "installer.identity_created", id); err != nil {
				return r, err
			}
			obj.ID = id
			r.Created = append(r.Created, obj)
		}
	}
	if check {
		return r, nil
	}
	if err = tx.Commit(); err != nil {
		return r, err
	}
	s.installer.forget()
	return r, nil
}

// InstallerCacheTTL is the longest InstallerAdministrator answers from an earlier read of the
// installer records. A dedicated account is created by ApplyInstaller in the transaction that
// records it, and its record is never changed or deleted (a restore replaces the database
// offline, so the process starts again), so the one answer that can be stale is "not
// dedicated" for an account another process's ApplyInstaller created in the last TTL. This
// process's own ApplyInstaller drops the cache when it commits.
const InstallerCacheTTL = 10 * time.Second

// installerAdmins caches the installer-created administrator IDs for InstallerCacheTTL.
type installerAdmins struct {
	mu    sync.Mutex
	ids   map[string]bool // nil: not read
	until time.Time
}

func (c *installerAdmins) forget() {
	c.mu.Lock()
	c.ids = nil
	c.mu.Unlock()
}

// InstallerAdministrator marks only newly created, explicitly dedicated accounts.
// Existing accounts and their content are retained for an explicit migration.
func (s *SQLStore) InstallerAdministrator(ctx context.Context, id string) (bool, error) {
	c := &s.installer
	c.mu.Lock() // one reader refreshes; the rest wait for its answer instead of a connection each
	defer c.mu.Unlock()
	now := s.now()
	if c.ids == nil || !now.Before(c.until) {
		ids, err := s.installerAdministrators(ctx)
		if err != nil {
			return false, err
		}
		c.ids, c.until = ids, now.Add(InstallerCacheTTL)
	}
	return c.ids[id], nil
}

// installerAdministrators reads the IDs of every installer-created administrator.
func (s *SQLStore) installerAdministrators(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT value FROM server_settings WHERE key LIKE 'installer.user.%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var owned installerIdentity
		if json.Unmarshal([]byte(raw), &owned) != nil {
			return nil, fmt.Errorf("invalid installer ownership record")
		}
		if owned.Role == "admin" {
			ids[owned.UserID] = true
		}
	}
	return ids, rows.Err()
}
