package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// suiteOrgsPoll is how often a multi-tenant KyIdentity's orgs are read. A suspension there stops
// KyDrive serving the org within one poll.
const suiteOrgsPoll = 60 * time.Second

// orgsAlertAfter is how long org polls may fail before each failure is logged as an alert
// (question 4). drive.OrgsMaxAge later stops serving the orgs.
const orgsAlertAfter = 10 * time.Minute

// suiteClient is KyIdentity's suite directory, or false without KySignOn.
func (s *Server) suiteClient() (suitedir.Client, bool) {
	sso := s.config.SSO
	if !sso.Enabled || sso.KySignOnIssuer == "" || sso.KySignOnClientID == "" || sso.KySignOnSecret == "" {
		return suitedir.Client{}, false
	}
	return suitedir.Client{Issuer: sso.KySignOnIssuer, ClientID: sso.KySignOnClientID, ClientSecret: sso.KySignOnSecret}, true
}

// multi reports whether this install is multi-tenant.
func (s *Server) multi() bool {
	d := s.store.Drive()
	return d != nil && d.Multi()
}

// RunSuiteOrgs mirrors KyIdentity's orgs into the registry every suiteOrgsPoll until ctx ends.
// cmd/server starts it; a single-tenant install has no orgs to read.
func (s *Server) RunSuiteOrgs(ctx context.Context) {
	if !s.multi() {
		return
	}
	tick := time.NewTicker(suiteOrgsPoll)
	defer tick.Stop()
	started := time.Now()
	for {
		if err := s.pollOrgs(ctx); err != nil && ctx.Err() == nil {
			s.orgsMu.Lock()
			last := s.orgsOK
			s.orgsMu.Unlock()
			if last.IsZero() {
				last = started
			}
			if failing := time.Since(last); failing > orgsAlertAfter {
				log.Printf("ALERT suite orgs: no successful poll for %s; orgs stop being served %s after the last one: %v", failing.Round(time.Second), drive.OrgsMaxAge, err)
			} else {
				log.Printf("suite orgs: %v", err) // suitedir errors carry no secret
			}
		}
		s.purgeLifecycle(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

var errNoSuite = errors.New("KySignOn is not configured")

// purgeLifecycle purges the orgs recorded deleted and carries out recorded erasures, then
// removes the blobs they left. It runs after every org poll, failed ones included, since both
// act on what the registry already holds. PurgeOrgs retries a purged org's object cleanup.
func (s *Server) purgeLifecycle(ctx context.Context) {
	d := s.store.Drive()
	for _, p := range []struct {
		what  string
		purge func(context.Context) ([]drive.OrgBlob, error)
	}{{"org purge", d.PurgeOrgs}, {"member erasure", d.EraseMembers}} {
		what := p.what
		blobs, err := p.purge(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("%s: %v", what, err)
		}
		if what == "member erasure" {
			continue // recorded; HideErasureBlobs removes them below
		}
		if err := drive.RemoveOrgBlobs(s.blobRoot(), blobs); err != nil {
			log.Printf("%s blob cleanup: %v", what, err)
		}
	}
	// Every pass, so a failed removal is retried; each erasure is dated once all its blobs are
	// confirmed gone.
	if err := d.HideErasureBlobs(ctx, s.blobRoot(), s.stagingRoot()); err != nil && ctx.Err() == nil {
		log.Printf("member erasure blob cleanup: %v", err)
	}
	// Publishes whose outcome is unknown: hidden once settled, rechecked, and an alert raised
	// if one turns current. Dates in their org wait for them.
	if err := d.ReconcileWrites(ctx); err != nil && ctx.Err() == nil {
		log.Printf("unresolved publish reconcile: %v", err)
	}
}

// pollOrgs applies KyIdentity's erasures, then the orgs changed since the last poll. A failed
// call changes nothing. Erasures come first, so a fresh org mirror means they are applied.
// Both feeds are read until a read returns nothing new (the client stops at a page cap and
// returns its progress), each page saved as it is applied, and only then is the org mirror
// made fresh: a restored cell, which reads both from the start, serves no customer org until
// it has replayed every erasure and org deletion.
func (s *Server) pollOrgs(ctx context.Context) error {
	client, ok := s.suiteClient()
	if !ok {
		return errNoSuite
	}
	s.orgsMu.Lock()
	defer s.orgsMu.Unlock()
	if err := s.applyErased(ctx, &client); err != nil {
		return err
	}
	d := s.store.Drive()
	var staffNotActive bool
	for {
		since, err := d.OrgsSince(ctx)
		if err != nil {
			return err
		}
		orgs, next, err := client.Orgs(ctx, since)
		if err != nil {
			return err
		}
		if len(orgs) == 0 || next <= since {
			// The head: the mirror is complete, and fresh.
			notActive, err := d.ApplyOrgs(ctx, nil, since)
			if err != nil {
				return err
			}
			staffNotActive = staffNotActive || notActive
			break
		}
		notActive, err := d.ApplyOrgPage(ctx, orgs, next)
		if err != nil {
			return err
		}
		staffNotActive = staffNotActive || notActive
	}
	s.orgsOK = time.Now()
	if staffNotActive {
		log.Printf("ALERT suite orgs: KyIdentity lists the staff org as not active; KyDrive keeps it active")
	}
	return nil
}

// applyErased applies the erasures KyIdentity listed after the last read (all of them after a
// restore, which deletes store.ErasedSince).
func (s *Server) applyErased(ctx context.Context, client *suitedir.Client) error {
	for {
		since := int64(0)
		v, err := s.store.Settings().GetSetting(ctx, store.ErasedSince)
		switch {
		case err == nil:
			if since, err = strconv.ParseInt(v, 10, 64); err != nil {
				return fmt.Errorf("%s: %w", store.ErasedSince, err)
			}
		case !errors.Is(err, store.ErrNotFound):
			return err
		}
		subjects, next, err := client.Erased(ctx, since)
		if err != nil {
			return err
		}
		if len(subjects) == 0 || next <= since {
			return nil // the head
		}
		for _, e := range subjects {
			err := s.store.Users().EraseDirectoryUser(ctx, e.Sub, e.OrgID, e.Revision)
			if errors.Is(err, drive.ErrRestoreFenced) {
				// A bulk restore holds the fence: the account is closed, and the erasure stays with
				// KyIdentity (the cursor does not move) until the restore lapses or is imported.
				log.Printf("suite erased: a bulk restore holds the erasure fence; erasures wait")
				return nil
			}
			if errors.Is(err, store.ErrOtherOrg) {
				log.Printf("ALERT suite erased: an erasure at revision %d names an account in another org; not applied", e.Revision)
				continue
			}
			if err != nil {
				return err
			}
		}
		if err := s.store.Settings().SetSetting(ctx, store.ErasedSince, strconv.FormatInt(next, 10)); err != nil {
			return err
		}
	}
}

// orgActive reports whether org is registered, active and enabled, polling once for an org not
// yet registered (a sign-in can arrive before the poll that lists a new org).
func (s *Server) orgActive(ctx context.Context, org string) (bool, error) {
	d := s.store.Drive()
	known, active, err := d.OrgActive(ctx, org)
	if err != nil || known {
		return active, err
	}
	if err := s.pollOrgs(ctx); err != nil {
		log.Printf("suite orgs: %v", err)
	}
	_, active, err = d.OrgActive(ctx, org)
	return active, err
}
