package api

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// suiteGroupsPoll is how often KyIdentity's suite groups are read. A member removed there
// loses the workspace within one poll plus one reconcile pass (more polls past
// SuiteGroupsBudget orgs).
const suiteGroupsPoll = 60 * time.Second

// SuiteGroupsBudget bounds the per-org reads one multi-tenant pass makes, so KyIdentity's load
// stays flat as orgs grow: its suite bucket refills 2 a second for all of KyDrive's suite calls.
// Each pass resumes after the last org read (suiteGroupsAfter, kept across elected workers), so
// every org is read within ceil(orgs / SuiteGroupsBudget) passes.
// ponytail: KyIdentity has no bulk groups read yet; docs/SUITE.md has the one that replaces this.
const SuiteGroupsBudget = 30

// suiteGroupsAfter is the server_settings key holding the last org a pass read.
const suiteGroupsAfter = "suite_groups_after"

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

// syncSuiteGroups is one pass. Without KySignOn it does nothing. A multi-tenant install asks
// per active, enabled org, at most SuiteGroupsBudget of them in ID order after the last one
// read, wrapping round. A list that cannot be read changes nothing in its org, so a failed or
// refused call never archives anything; it is logged, and the org is asked again next round.
func (s *Server) syncSuiteGroups(ctx context.Context) {
	client, ok := s.suiteClient()
	if !ok {
		return
	}
	d := s.store.Drive()
	if !s.multi() {
		s.syncOrgGroups(ctx, drive.DefaultOrg, func() ([]suitedir.Group, error) { return client.Groups(ctx) })
		return
	}
	orgs, err := d.ActiveOrgs(ctx)
	if err != nil {
		log.Printf("suite groups: %v", err)
		return
	}
	settings := s.store.Settings()
	after, err := settings.GetSetting(ctx, suiteGroupsAfter)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		log.Printf("suite groups: %v", err)
		return
	}
	slices.Sort(orgs)
	i, found := slices.BinarySearch(orgs, after)
	if found {
		i++ // the first org after it
	}
	orgs = append(orgs[i:], orgs[:i]...)
	for _, org := range orgs[:min(len(orgs), SuiteGroupsBudget)] {
		if ctx.Err() != nil {
			return
		}
		s.syncOrgGroups(ctx, org, func() ([]suitedir.Group, error) { return client.OrgGroups(ctx, org) })
		if err := settings.SetSetting(ctx, suiteGroupsAfter, org); err != nil {
			if ctx.Err() == nil {
				log.Printf("suite groups: %v", err)
			}
			return
		}
	}
}

// syncOrgGroups reconciles the groups list returns into org.
func (s *Server) syncOrgGroups(ctx context.Context, org string, list func() ([]suitedir.Group, error)) {
	groups, err := list()
	if err != nil {
		// suitedir errors carry neither the secret nor any member subject.
		if ctx.Err() == nil {
			log.Printf("suite groups: org %s: %v", org, err)
		}
		return
	}
	r, err := s.store.Drive().ReconcileSuiteGroups(ctx, org, groups)
	if err != nil && ctx.Err() == nil {
		log.Printf("suite groups: org %s: %v", org, err) // group and resource IDs only
	}
	if r != (drive.SuiteReport{}) {
		log.Printf("suite groups: org %s: created=%d renamed=%d restored=%d archived=%d members_changed=%d", org, r.Created, r.Renamed, r.Restored, r.Archived, r.MembersChanged)
	}
}
