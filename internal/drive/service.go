package drive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ServiceTokenMaxTTL is the maximum lifetime of a workspace service token (90 days absolute).
const ServiceTokenMaxTTL = 90 * 24 * time.Hour

// ErrTokenExpired reports a service token whose 90-day lifetime ended. It wraps ErrDenied so
// callers that check ErrDenied still refuse it, while API auth can surface a visible reason.
var ErrTokenExpired = fmt.Errorf("%w: service token expired", ErrDenied)

type ServiceAccess struct {
	Workspace string
	Rank      int
	Token     string // the service token's ID
}

// ServiceTokenInfo is the public metadata of an unrevoked workspace service token.
type ServiceTokenInfo struct {
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Name      string `json:"name"`
	Role      string `json:"role"`
	Expires   int64  `json:"expires"`
	Expired   bool   `json:"expired"`
}

// provedToken starts the ID of a service token whose expiry runs from grantedAt. An ID without it
// is from an older release, which counted from this server's own clock.
const provedToken = "p-"

// ServiceTokenExpiry is the expiry of a service token made through ctx at now. It runs from
// grantedAt, so that a sign-out everywhere, early or late, finds the token by its expiry.
func ServiceTokenExpiry(ctx context.Context, now time.Time) int64 {
	return grantedAt(ctx, now).Add(ServiceTokenMaxTTL).Unix()
}

type serviceAccessKey struct{}

func WithServiceAccess(ctx context.Context, a ServiceAccess) context.Context {
	return context.WithValue(ctx, serviceAccessKey{}, a)
}
func (s *Store) CreateServiceToken(ctx context.Context, user, workspace, name, role, token string) (string, error) {
	if !ValidName(name) || Rank(role) < 1 || Rank(role) > 2 {
		return "", ErrInvalid
	}
	if narrowed(ctx) {
		return "", ErrDenied
	}
	id := provedToken + uuid.NewString()
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := s.liveLogin(ctx, tx); err != nil {
			return err
		}
		if err := authorize(ctx, tx, user, workspace, 3); err != nil {
			return err
		}
		now := s.nowTime().UTC()
		if err := signedOutEverywhere(ctx, tx, user, workspace, grantedAt(ctx, now)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO drive_service_tokens(id,user_id,workspace,name,role,token_hash,expires,org_id) VALUES(?,?,?,?,?,?,?,`+workspaceOrg("?")+`)`, id, user, workspace, name, role, tokenHash(token), ServiceTokenExpiry(ctx, now), workspace)
		if err != nil {
			return err
		}
		return event(ctx, tx, user, "service.token_created", id)
	})
	return id, err
}
func (s *Store) ServiceToken(ctx context.Context, token string) (string, ServiceAccess, error) {
	var user, role string
	var expires int64
	var a ServiceAccess
	err := s.db.QueryRowContext(ctx, `SELECT id,user_id,workspace,role,expires FROM drive_service_tokens WHERE token_hash=? AND revoked=false`, tokenHash(token)).Scan(&a.Token, &user, &a.Workspace, &role, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return "", a, ErrDenied
	}
	if err != nil {
		return "", a, err
	}
	a.Rank = Rank(role)
	if err = authorize(ctx, s.db, user, a.Workspace, a.Rank); err != nil {
		return "", a, err
	}
	if expires <= s.nowTime().UTC().Unix() {
		return "", ServiceAccess{}, ErrTokenExpired
	}
	return user, a, nil
}

// ServiceTokens lists unrevoked service tokens of workspace for a workspace manager, including
// expired ones so the UI can show why a token stopped working and offer a renew action.
func (s *Store) ServiceTokens(ctx context.Context, user, workspace string) ([]ServiceTokenInfo, error) {
	if narrowed(ctx) {
		return nil, ErrDenied
	}
	if err := authorize(ctx, s.db, user, workspace, 3); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,workspace,name,role,expires FROM drive_service_tokens WHERE workspace=? AND revoked=false AND org_id=`+workspaceOrg("?")+` ORDER BY expires,name,id`, workspace, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	nowUnix := s.nowTime().UTC().Unix()
	out := []ServiceTokenInfo{}
	for rows.Next() {
		var t ServiceTokenInfo
		if err := rows.Scan(&t.ID, &t.Workspace, &t.Name, &t.Role, &t.Expires); err != nil {
			return nil, err
		}
		t.Expired = t.Expires <= nowUnix
		out = append(out, t)
	}
	return out, rows.Err()
}

// RenewServiceToken atomically revokes an unrevoked token (active or expired) and mints a
// replacement with the same workspace, name and role capped at ServiceTokenMaxTTL (90 days).
func (s *Store) RenewServiceToken(ctx context.Context, user, id, newToken string) (ServiceTokenInfo, error) {
	if narrowed(ctx) {
		return ServiceTokenInfo{}, ErrDenied
	}
	var out ServiceTokenInfo
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		out = ServiceTokenInfo{}
		if err := s.liveLogin(ctx, tx); err != nil {
			return err
		}
		var workspace, name, role string
		if err := tx.QueryRowContext(ctx, `SELECT workspace,name,role FROM drive_service_tokens WHERE id=? AND revoked=false AND org_id=`+userOrg("?"), id, user).Scan(&workspace, &name, &role); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrInvalid
			}
			return err
		}
		if err := authorize(ctx, tx, user, workspace, 3); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE drive_service_tokens SET revoked=true WHERE id=? AND revoked=false AND org_id=`+userOrg("?"), id, user)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrInvalid
		}
		now := s.nowTime().UTC()
		if err := signedOutEverywhere(ctx, tx, user, workspace, grantedAt(ctx, now)); err != nil {
			return err
		}
		newID := provedToken + uuid.NewString()
		expires := ServiceTokenExpiry(ctx, now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_service_tokens(id,user_id,workspace,name,role,token_hash,expires,org_id) VALUES(?,?,?,?,?,?,?,`+workspaceOrg("?")+`)`, newID, user, workspace, name, role, tokenHash(newToken), expires, workspace); err != nil {
			return err
		}
		if err := event(ctx, tx, user, "service.token_renewed", newID+" replaced="+id); err != nil {
			return err
		}
		out = ServiceTokenInfo{ID: newID, Workspace: workspace, Name: name, Role: role, Expires: expires, Expired: false}
		return nil
	})
	return out, err
}

func (s *Store) RevokeServiceToken(ctx context.Context, user, id string) error {
	if narrowed(ctx) {
		return ErrDenied
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		// Only the caller's org: another org's token takes the missing one's path.
		var workspace string
		if err := tx.QueryRowContext(ctx, `SELECT workspace FROM drive_service_tokens WHERE id=? AND org_id=`+userOrg("?"), id, user).Scan(&workspace); err != nil {
			return ErrInvalid
		}
		if err := authorize(ctx, tx, user, workspace, 3); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE drive_service_tokens SET revoked=true WHERE id=? AND org_id=`+userOrg("?"), id, user)
		if err != nil {
			return err
		}
		return event(ctx, tx, user, "service.token_revoked", id)
	})
}
