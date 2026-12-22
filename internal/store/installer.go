package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	return r, nil
}

// ErrInstallerRecord is an installer ownership record that cannot be read: dedicated-account
// separation fails closed on it. Any other InstallerAdministrator error is the store failing.
var ErrInstallerRecord = errors.New("invalid installer ownership record")

// InstallerRecordError is ErrInstallerRecord naming the server_settings key of the record to
// repair. It never carries the record's value.
type InstallerRecordError struct{ Key string }

func (e *InstallerRecordError) Error() string {
	return ErrInstallerRecord.Error() + " in server_settings key " + e.Key
}

func (e *InstallerRecordError) Is(target error) bool { return target == ErrInstallerRecord }

// installerAdminSQL is InstallerAdministrator as a boolean SQL expression of the user ID
// expression user, for Authenticate's one statement. It finds the account's record by its
// exact userId and role as json.Marshal writes installerIdentity: the role is the last field,
// and a quote inside another field is escaped, so no other field can hold this text.
func (s *SQLStore) installerAdminSQL(user string) string {
	needle := `'"userId":"' || ` + user + ` || '","role":"admin"}'`
	contains := `instr(value, ` + needle + `) > 0`
	if s.driver == "postgres" {
		contains = `strpos(value, ` + needle + `) > 0`
	}
	return `EXISTS(SELECT 1 FROM server_settings WHERE key LIKE 'installer.user.%' AND ` + contains + `)`
}

// installerUnreadableSQL is the first key of an installer record not in the shape json.Marshal
// writes installerIdentity in, or NULL: Authenticate fails closed on it as
// InstallerAdministrator does.
const installerUnreadableSQL = `(SELECT MIN(key) FROM server_settings WHERE key LIKE 'installer.user.%' AND value NOT LIKE '{"setupId":"%","issuer":"%","subject":"%","userId":"%","role":"%"}')`

// InstallerAdministrator marks only newly created, explicitly dedicated accounts.
// Existing accounts and their content are retained for an explicit migration.
func (s *SQLStore) InstallerAdministrator(ctx context.Context, id string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM server_settings WHERE key LIKE 'installer.user.%' ORDER BY key`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, raw string
		if err = rows.Scan(&key, &raw); err != nil {
			return false, err
		}
		var owned installerIdentity
		if json.Unmarshal([]byte(raw), &owned) != nil {
			return false, &InstallerRecordError{Key: key}
		}
		if owned.UserID == id && owned.Role == "admin" {
			return true, nil
		}
	}
	return false, rows.Err()
}
