package api

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
)

const suiteGroupsPoll = 60 * time.Second

// Other suite calls share KyIdentity's directory budget.
const suiteGroupPageBudget = 30

// RunSuiteGroups reconciles KyIdentity's suite groups into workspaces every suiteGroupsPoll
// until ctx ends. cmd/server starts it.
func (s *Server) RunSuiteGroups(ctx context.Context) {
	tick := time.NewTicker(suiteGroupsPoll)
	defer tick.Stop()
	for {
		s.syncSuiteGroups(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Server) syncSuiteGroups(ctx context.Context) {
	client, ok := s.suiteClient()
	if !ok {
		return
	}
	if !s.multi() {
		s.syncOrgGroups(ctx, drive.DefaultOrg, func() ([]suitedir.Group, error) { return client.Groups(ctx) })
		return
	}
	if err := s.syncMultiSuiteGroups(ctx, &client); err != nil && ctx.Err() == nil {
		log.Printf("suite groups: %s", qmark.LogText(err))
	}
	if orgs, since, err := s.store.Drive().GroupsUnread(ctx); err == nil && orgs > 0 && time.Since(since) > replayAlertAfter {
		log.Printf("ALERT restore replay: %d organizations stay unserved, since %s, until their groups are read and applied", orgs, since.UTC().Format(time.RFC3339))
	}
}

func (s *Server) syncMultiSuiteGroups(ctx context.Context, client *suitedir.Client) error {
	d := s.store.Drive()
	cursor, err := d.SuiteFeedCursor(ctx)
	if err != nil {
		return err
	}
	for range suiteGroupPageBudget {
		page, err := client.GroupChanges(ctx, cursor.Position, cursor.Generation, 0)
		var reset *suitedir.ResyncError
		if errors.As(err, &reset) || err == nil && cursor.Position != "" && cursor.Generation != page.RestoreGeneration {
			next := drive.SuiteFeedCursor{Generation: page.RestoreGeneration}
			if reset != nil {
				next.Generation = reset.Generation
			}
			if err := d.StageSuiteFeed(ctx, cursor, next, nil); err != nil {
				return err
			}
			cursor = next
			continue
		}
		if err != nil {
			return err
		}
		next := drive.SuiteFeedCursor{Position: page.Position, Generation: page.RestoreGeneration}
		if err := d.StageSuiteFeed(ctx, cursor, next, page.Groups); err != nil {
			return err
		}
		cursor = next
		if !page.More {
			return d.ReconcileSuiteFeed(ctx, cursor)
		}
	}
	return nil
}

// syncOrgGroups reconciles the groups list returns into org.
func (s *Server) syncOrgGroups(ctx context.Context, org string, list func() ([]suitedir.Group, error)) {
	groups, err := list()
	if err != nil {
		// suitedir errors carry neither the secret nor any member subject.
		if ctx.Err() == nil {
			log.Printf("suite groups: org %s: %s", org, qmark.LogText(err))
		}
		return
	}
	r, err := s.store.Drive().ReconcileSuiteGroups(ctx, org, groups)
	if err != nil && ctx.Err() == nil {
		log.Printf("suite groups: org %s: %s", org, qmark.LogText(err)) // group and resource IDs only
	}
	if r != (drive.SuiteReport{}) {
		log.Printf("suite groups: org %s: created=%d renamed=%d restored=%d archived=%d members_changed=%d", org, r.Created, r.Renamed, r.Restored, r.Archived, r.MembersChanged)
	}
}
