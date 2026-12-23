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
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// suiteOrgsPoll is how often a multi-tenant KyIdentity's orgs are read. A suspension there stops
// KyDrive serving the org within one poll.
const suiteOrgsPoll = 60 * time.Second

// orgsAlertAfter is how long org polls may fail before each failure is logged as an alert
// (question 4). A day (drive.OrgsMaxAge) after the last good poll the orgs are held: every
// request for them is 503, and nobody is signed out.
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
			s.orgsTurn <- struct{}{}
			last := s.orgsOK
			<-s.orgsTurn
			if last.IsZero() {
				last = started
			}
			if failing := time.Since(last); failing > orgsAlertAfter {
				log.Printf("ALERT suite orgs: no successful poll for %s; orgs stop being served %s after the last one: %s", failing.Round(time.Second), drive.OrgsMaxAge, qmark.LogText(err))
			} else {
				log.Printf("suite orgs: %s", qmark.LogText(err)) // suitedir errors carry no secret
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
// removes the blobs they left. It runs after every org poll, failed ones included: PurgeOrgs
// retries a purged org's object cleanup. Neither deletes anything more once the last successful
// poll is older than drive.OrgsPurgeAge.
func (s *Server) purgeLifecycle(ctx context.Context) {
	d := s.store.Drive()
	for _, p := range []struct {
		what  string
		purge func(context.Context) ([]drive.OrgBlob, error)
	}{{"org purge", d.PurgeOrgs}, {"member erasure", d.EraseMembers}} {
		what := p.what
		blobs, err := p.purge(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("%s: %s", what, qmark.LogText(err))
		}
		if what == "member erasure" {
			continue // recorded; HideErasureBlobs removes them below
		}
		if err := drive.RemoveOrgBlobs(s.blobRoot(), blobs); err != nil {
			log.Printf("%s blob cleanup: %s", what, qmark.LogText(err))
		}
	}
	// Every pass, so a failed removal is retried; each erasure is dated once all its blobs are
	// confirmed gone.
	if err := d.HideErasureBlobs(ctx, s.blobRoot(), s.stagingRoot()); err != nil && ctx.Err() == nil {
		log.Printf("member erasure blob cleanup: %s", qmark.LogText(err))
	}
	// Publishes whose outcome is unknown: hidden once settled, rechecked, and an alert raised
	// if one turns current. Dates in their org wait for them.
	if err := d.ReconcileWrites(ctx); err != nil && ctx.Err() == nil {
		log.Printf("unresolved publish reconcile: %s", qmark.LogText(err))
	}
}

// pollOrgs applies KyIdentity's erasures, then the orgs changed since the last poll. A failed
// call changes nothing. Erasures come first, so a fresh org mirror means they are applied.
//
// The mirror is fresh only once the org feed is read to its head: the client cuts a long answer
// at its page cap, and what follows may be a pause. A routine poll of a live cell reads the
// erasures once, and the next poll goes on from there. A restored cell
// (drive.RestoreReplaySetting) replays both feeds to their head, and serves no customer org
// until it has. Progress is saved per batch.
func (s *Server) pollOrgs(ctx context.Context) error {
	client, ok := s.suiteClient()
	if !ok {
		return errNoSuite
	}
	select {
	case s.orgsTurn <- struct{}{}:
		defer func() { <-s.orgsTurn }()
	case <-ctx.Done():
		return ctx.Err()
	}
	d := s.store.Drive()
	holds, err := d.OrgHolds(ctx) // before anything is asked
	if err != nil {
		return err
	}
	started, replaying, err := d.RestoreReplay(ctx)
	if err != nil {
		return err
	}
	if err := s.applyErased(ctx, &client, replaying, started); err != nil {
		return err
	}
	erased, err := d.ErasureHolds(ctx) // before the orgs are asked for
	if err != nil {
		return err
	}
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
		if len(orgs) == 0 || next <= since || !replaying && next >= orgs[len(orgs)-1].Revision {
			// The feed's head: the mirror is fresh. A read that stopped at the client's page cap
			// returns one less than its last revision, so it is not taken for the head.
			notActive, err := d.ApplyOrgs(ctx, orgs, max(next, since))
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
		if replaying {
			replayProgress(started, "orgs", next)
		}
	}
	if err := d.ReleaseOrgs(ctx, append(holds, erased...)); err != nil {
		return err
	}
	s.orgsOK = time.Now()
	if replaying {
		log.Printf("restore replay: done after %s; customer orgs are served again", time.Since(started).Round(time.Second))
	}
	if staffNotActive {
		log.Printf("ALERT suite orgs: KyIdentity lists the staff org as not active; KyDrive keeps it active")
	}
	return nil
}

// replayAlertAfter is how long a restore's replay may run before each batch raises an alert.
const replayAlertAfter = 30 * time.Minute

// replayProgress logs a restore replay's progress through feed, alerting once it runs long.
func replayProgress(started time.Time, feed string, revision int64) {
	if took := time.Since(started); took > replayAlertAfter {
		log.Printf("ALERT restore replay: running for %s, %s through revision %d; customer orgs stay unserved until it reaches the head", took.Round(time.Second), feed, revision)
		return
	}
	log.Printf("restore replay: %s through revision %d", feed, revision)
}

// applyErased applies the erasures KyIdentity listed after the last read (all of them after a
// restore, which deletes store.ErasedSince): one read on a routine poll, every read to the
// feed's head while replaying, saving progress after each.
func (s *Server) applyErased(ctx context.Context, client *suitedir.Client, replaying bool, started time.Time) error {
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
		held := false
		for _, e := range subjects {
			err := s.store.Users().EraseDirectoryUser(ctx, e.Sub, e.OrgID, e.Revision)
			if errors.Is(err, drive.ErrRestoreFenced) {
				// A bulk restore holds the fence: the account is closed (and held closed) at once,
				// but the erasure stays with KyIdentity. Every account in the batch is closed.
				held = true
				continue
			}
			if errors.Is(err, store.ErrOtherOrg) {
				log.Printf("ALERT suite erased: an erasure at revision %d names an account in another org; not applied", e.Revision)
				continue
			}
			if err != nil {
				return err
			}
		}
		if held {
			// The cursor stays until the fence lifts, so the held erasures are read again. A
			// replay cannot finish past them, so its cell stays unserved.
			log.Printf("suite erased: a bulk restore holds the erasure fence; erasures wait")
			if replaying {
				return drive.ErrRestoreFenced
			}
			return nil
		}
		if err := s.store.Settings().SetSetting(ctx, store.ErasedSince, strconv.FormatInt(next, 10)); err != nil {
			return err
		}
		if !replaying {
			return nil // the next poll goes on from here
		}
		replayProgress(started, "erasures", next)
	}
}

// orgStanding is drive.OrgStanding, polling once for an org not yet registered (a sign-in can
// arrive before the poll that lists a new org).
func (s *Server) orgStanding(ctx context.Context, org string) error {
	known, err := s.store.Drive().OrgStanding(ctx, org)
	if known || !errors.Is(err, drive.ErrDenied) {
		return err
	}
	if err := s.pollOrgs(ctx); err != nil {
		log.Printf("suite orgs: %s", qmark.LogText(err))
	}
	_, err = s.store.Drive().OrgStanding(ctx, org)
	return err
}
