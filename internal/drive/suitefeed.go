package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Busnes-app/ky-primitives/suitedir"
)

const suiteFeedSchema = `
CREATE TABLE drive_suite_feed (
 org_id TEXT NOT NULL, kyid TEXT NOT NULL, name TEXT NOT NULL, slug TEXT NOT NULL,
 state TEXT NOT NULL, pending BOOLEAN NOT NULL, PRIMARY KEY(org_id,kyid)
);
CREATE TABLE drive_suite_subjects (
 org_id TEXT NOT NULL, kyid TEXT NOT NULL, subject TEXT NOT NULL, PRIMARY KEY(org_id,kyid,subject),
 FOREIGN KEY(org_id,kyid) REFERENCES drive_suite_feed(org_id,kyid) ON DELETE CASCADE
);
CREATE INDEX drive_suite_subjects_subject ON drive_suite_subjects(subject);
CREATE TABLE drive_suite_foreign_orgs (org_id TEXT PRIMARY KEY NOT NULL);
DELETE FROM server_settings WHERE key='orgs_since' AND (SELECT value FROM server_settings WHERE key='tenancy_mode')='multi';`

const suiteFeedCursorKey = "suite_groups_cursor"

// ResetSuiteFeed discards staged data and its cursor when restoring Drive or changing cells.
func ResetSuiteFeed(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_suite_feed`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM server_settings WHERE key=?`, suiteFeedCursorKey)
	return err
}

func excludeSuiteOrg(ctx context.Context, tx *sql.Tx, org string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO drive_suite_foreign_orgs(org_id) VALUES(?) ON CONFLICT DO NOTHING`, org); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM drive_suite_feed WHERE org_id=?`, org)
	return err
}

type SuiteFeedCursor struct {
	Position, Generation string
}

func suiteFeedCursor(ctx context.Context, q queryer) (SuiteFeedCursor, error) {
	var raw string
	var cursor SuiteFeedCursor
	err := q.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key=?`, suiteFeedCursorKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return cursor, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &cursor)
	}
	return cursor, err
}

func (s *Store) SuiteFeedCursor(ctx context.Context) (SuiteFeedCursor, error) {
	return suiteFeedCursor(ctx, s.db)
}

// StageSuiteFeed commits the page and cursor together. The previous cursor fences a result
// from a replica that lost its election during the fetch.
func (s *Store) StageSuiteFeed(ctx context.Context, previous, next SuiteFeedCursor, groups []suitedir.GroupChange) error {
	if _, service := ctx.Value(serviceAccessKey{}).(ServiceAccess); !s.Multi() || narrowed(ctx) || service {
		return ErrDenied
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		stored, err := suiteFeedCursor(ctx, tx)
		if err != nil {
			return err
		}
		if stored != previous {
			return ErrConflict
		}
		if next.Generation != previous.Generation {
			// These staged grants describe a superseded directory, not explicit archives.
			if _, err := tx.ExecContext(ctx, `DELETE FROM drive_suite_feed`); err != nil {
				return err
			}
		}
		for _, g := range groups {
			if err := s.stageSuiteGroup(ctx, tx, g); err != nil {
				return fmt.Errorf("stage suite group %s: %w", g.ID, err)
			}
		}
		if next == previous {
			return nil
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, suiteFeedCursorKey, string(raw), now())
		return err
	})
}

func (s *Store) stageSuiteGroup(ctx context.Context, tx *sql.Tx, g suitedir.GroupChange) error {
	var excluded bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_suite_foreign_orgs WHERE org_id=?)
 OR EXISTS(SELECT 1 FROM drive_orgs o WHERE o.id=? AND (o.status='deleted' OR NOT (`+cellServing("o")+`)))`, g.OrgID, g.OrgID).Scan(&excluded)
	if err != nil || excluded {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO drive_suite_feed(org_id,kyid,name,slug,state,pending) VALUES(?,?,?,?,?,true)
 ON CONFLICT(org_id,kyid) DO UPDATE SET name=excluded.name,slug=excluded.slug,state=excluded.state,pending=true`, g.OrgID, g.ID, g.Name, g.Slug, g.State); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_suite_subjects WHERE org_id=? AND kyid=?`, g.OrgID, g.ID); err != nil {
		return err
	}
	for _, sub := range g.Members {
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_suite_subjects(org_id,kyid,subject)
 SELECT CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS TEXT) WHERE NOT EXISTS(SELECT 1 FROM drive_erasures WHERE subject=?) ON CONFLICT DO NOTHING`, g.OrgID, g.ID, sub, sub); err != nil {
			return err
		}
	}
	return nil
}

// ReconcileSuiteFeed applies eligible staged groups and consumes deferred memberships once
// their account exists. It runs only after a successful feed read to the tail.
func (s *Store) ReconcileSuiteFeed(ctx context.Context, cursor SuiteFeedCursor) error {
	if _, service := ctx.Value(serviceAccessKey{}).(ServiceAccess); !s.Multi() || narrowed(ctx) || service {
		return ErrDenied
	}
	rows, err := s.db.QueryContext(ctx, `SELECT f.org_id,f.kyid FROM drive_suite_feed f JOIN drive_orgs o ON o.id=f.org_id
 WHERE `+orgAwaitsGroups("o")+` AND (f.pending OR EXISTS(SELECT 1 FROM drive_suite_subjects p JOIN users u ON `+suiteSubjectAccount+`
 WHERE p.org_id=f.org_id AND p.kyid=f.kyid)) ORDER BY f.org_id,f.kyid`)
	if err != nil {
		return err
	}
	var work [][2]string
	for rows.Next() {
		var id [2]string
		if err := rows.Scan(&id[0], &id[1]); err != nil {
			rows.Close()
			return err
		}
		work = append(work, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, id := range work {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		org, kyid := id[0], id[1]
		groupCtx := WithOrg(ctx, org)
		if err := s.transaction(groupCtx, func(tx *sql.Tx) error {
			stored, err := suiteFeedCursor(groupCtx, tx)
			if err != nil || stored != cursor {
				return err
			}
			return s.reconcileSuiteFeedGroup(groupCtx, tx, org, kyid)
		}); err != nil {
			errs = append(errs, fmt.Errorf("suite group %s: %w", kyid, err))
		}
	}
	// After a restore an org is served from here on. One with a group that failed waits for the next pass.
	errs = append(errs, s.transaction(ctx, func(tx *sql.Tx) error {
		stored, err := suiteFeedCursor(ctx, tx)
		if err != nil || stored != cursor {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM server_settings WHERE key IN (SELECT '`+groupsUnreadKey+`'||o.id FROM drive_orgs o
 WHERE (o.status='deleted' OR `+orgAwaitsGroups("o")+`) AND NOT EXISTS(SELECT 1 FROM drive_suite_feed f WHERE f.org_id=o.id AND f.pending))`)
		return err
	}))
	return errors.Join(errs...)
}

const suiteSubjectAccount = `u.sso_subject=p.subject AND u.sso_provider IN ('kysignon','scim')`

func (s *Store) reconcileSuiteFeedGroup(ctx context.Context, tx *sql.Tx, org, kyid string) error {
	g := suitedir.Group{ID: kyid}
	var pending bool
	err := tx.QueryRowContext(ctx, `SELECT f.name,f.slug,f.state,f.pending FROM drive_suite_feed f JOIN drive_orgs o ON o.id=f.org_id
 WHERE f.org_id=? AND f.kyid=? AND `+orgAwaitsGroups("o"), org, kyid).Scan(&g.Name, &g.Slug, &g.State, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var grp, workspace, owner, deleted string
	err = tx.QueryRowContext(ctx, `SELECT s.grp,w.id,w.org_id,w.deleted_at FROM drive_suite_groups s JOIN drive_workspaces w ON w.id=s.workspace WHERE s.kyid=?`, kyid).Scan(&grp, &workspace, &owner, &deleted)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if owner != "" && owner != org {
		if err := event(ctx, tx, "system", "tenancy.org_mismatch", "entry=suite_group kyid="+kyid); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM drive_suite_feed WHERE org_id=? AND kyid=?`, org, kyid)
		return err
	}
	g.Members, err = column(ctx, tx, `SELECT p.subject FROM drive_suite_subjects p WHERE p.org_id=? AND p.kyid=?
 AND EXISTS(SELECT 1 FROM users u WHERE `+suiteSubjectAccount+`) ORDER BY p.subject`, org, kyid)
	if err != nil {
		return err
	}
	if pending {
		if err := s.reconcileSuiteGroup(ctx, tx, org, g, &SuiteReport{}); err != nil {
			return err
		}
	} else if owner == org && deleted == "" {
		resource := fmt.Sprintf("%s group=%s kyid=%s", workspace, grp, kyid)
		members, err := suiteMembers(ctx, tx, org, resource, g.Members)
		if err != nil {
			return err
		}
		var added int64
		for _, id := range members {
			r, err := tx.ExecContext(ctx, `INSERT INTO group_members(group_id,user_id) VALUES(?,?) ON CONFLICT DO NOTHING`, grp, id)
			if err != nil {
				return err
			}
			n, err := r.RowsAffected()
			if err != nil {
				return err
			}
			added += n
		}
		if added > 0 {
			if err := event(ctx, tx, "system", "suite_group.members_changed", fmt.Sprintf("%s added=%d removed=0", resource, added)); err != nil {
				return err
			}
		}
	} else {
		return nil
	}
	// Keep only subjects that have never resolved to a local account. In particular, replaying
	// an unchanged entry must not re-add an account that was deactivated or removed locally.
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_suite_subjects AS p WHERE org_id=? AND kyid=?
 AND EXISTS(SELECT 1 FROM users u WHERE `+suiteSubjectAccount+`)`, org, kyid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_suite_feed AS f WHERE org_id=? AND kyid=?
 AND NOT EXISTS(SELECT 1 FROM drive_suite_subjects p WHERE p.org_id=f.org_id AND p.kyid=f.kyid)`, org, kyid); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE drive_suite_feed SET pending=false WHERE org_id=? AND kyid=?`, org, kyid)
	return err
}
