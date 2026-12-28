package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
func (s *Server) RunSuiteOrgs(ctx context.Context) { s.runSuiteOrgs(ctx, suiteOrgsPoll) }

// runSuiteOrgs polls at every interval. Each poll wakes the clean-up of what was deleted, which runs
// beside the polls, one pass at a time: however slow the storage is, no poll waits for it. It returns
// once the clean-up has stopped too, so the next elected replica never runs beside this one.
func (s *Server) runSuiteOrgs(ctx context.Context, every time.Duration) {
	if !s.multi() {
		return
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	started := time.Now()
	var payments, unread, late time.Time
	var cleaned atomic.Int64 // when a clean-up pass last ended without an error, Unix ms
	cleaned.Store(s.now().UnixMilli())
	wake := make(chan struct{}, 1)
	var cleanUp sync.WaitGroup
	defer cleanUp.Wait()
	cleanUp.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
			if s.purgeLifecycle(ctx) {
				cleaned.Store(s.now().UnixMilli())
			}
		}
	})
	for {
		s.orgsPass(ctx, started, &payments)
		s.alertUnread(ctx, &unread)
		s.alertCleanUp(time.UnixMilli(cleaned.Load()), &late)
		select {
		case wake <- struct{}{}:
		default: // a pass is still running, and another already waits
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// alertUnread says, once an hour, that accounts still wait for KyIdentity's word after a restore: nothing
// but its resync, which an operator starts, brings it. last is when it said so.
func (s *Server) alertUnread(ctx context.Context, last *time.Time) {
	n, since, err := s.store.Drive().UnreadAccounts(ctx)
	now := s.now()
	if err != nil || n == 0 || now.Sub(since) < drive.UnreadAlertAfter || now.Sub(*last) < time.Hour {
		return
	}
	*last = now
	log.Printf("ALERT restore: KyIdentity has not sent %d accounts since the restore at %s; their devices wait. Resync the directory there (docs/RESTORE.md, step 6)", n, since.UTC().Format(time.RFC3339))
}

// cleanUpLate is how long the clean-up may go without a pass that ended without an error.
const cleanUpLate = time.Hour

// alertCleanUp says, once an hour, that no clean-up pass ended without an error since cleaned: it
// fails or hangs, which a fresh poll would otherwise hide. last is when it said so.
func (s *Server) alertCleanUp(cleaned time.Time, last *time.Time) {
	now := s.now()
	if now.Sub(cleaned) < cleanUpLate || now.Sub(*last) < time.Hour {
		return
	}
	*last = now
	log.Printf("ALERT clean-up: no pass over deleted organizations and erased members ended without an error for %s; it goes on trying", now.Sub(cleaned).Round(time.Minute))
}

// orgsPass is one poll by the worker, which runs since started, then the first payments: payments is
// when it last asked for all of them.
func (s *Server) orgsPass(ctx context.Context, started time.Time, payments *time.Time) {
	if err := s.pollOrgs(ctx); err == nil {
		if time.Since(*payments) > firstPaymentsRetry {
			*payments = time.Now()
			if err := s.readFirstPayments(ctx); err != nil && ctx.Err() == nil {
				log.Printf("suite orgs: first payments: %s", qmark.LogText(err))
			}
		}
	} else if ctx.Err() == nil {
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
}

var errNoSuite = errors.New("KySignOn is not configured")

// purgeLifecycle purges the orgs recorded deleted and carries out recorded erasures, then
// removes the blobs they left. An org poll wakes it, a failed one too: PurgeOrgs
// retries a purged org's object cleanup. Neither deletes anything more once the last successful
// poll is older than drive.OrgsPurgeAge. It reports whether the whole pass went without an error.
func (s *Server) purgeLifecycle(ctx context.Context) (ok bool) {
	d := s.store.Drive()
	ok = true
	for _, p := range []struct {
		what  string
		purge func(context.Context) ([]drive.OrgBlob, error)
	}{{"org purge", d.PurgeOrgs}, {"member erasure", d.EraseMembers}} {
		what := p.what
		blobs, err := p.purge(ctx)
		ok = ok && err == nil
		if err != nil && ctx.Err() == nil {
			log.Printf("%s: %s", what, qmark.LogText(err))
		}
		if what == "member erasure" {
			continue // recorded; HideErasureBlobs removes them below
		}
		if err := drive.RemoveOrgBlobs(s.blobRoot(), blobs); err != nil {
			ok = false
			log.Printf("%s blob cleanup: %s", what, qmark.LogText(err))
		}
	}
	// Every pass, so a failed removal is retried; each erasure is dated once all its blobs are
	// confirmed gone.
	if err := d.HideErasureBlobs(ctx, s.blobRoot(), s.stagingRoot()); err != nil {
		ok = false
		if ctx.Err() == nil {
			log.Printf("member erasure blob cleanup: %s", qmark.LogText(err))
		}
	}
	// Publishes whose outcome is unknown: hidden once settled, rechecked, and an alert raised
	// if one turns current. Dates in their org wait for them.
	if err := d.ReconcileWrites(ctx); err != nil {
		ok = false
		if ctx.Err() == nil {
			log.Printf("unresolved publish reconcile: %s", qmark.LogText(err))
		}
	}
	return ok && ctx.Err() == nil
}

// pollOrgs applies KyIdentity's erasures, then the orgs changed since the last poll. A failed
// call changes nothing. Erasures come first, so a fresh org mirror means they are applied.
//
// The mirror is fresh only once the org feed is read to its head: the client cuts a long answer
// at its page cap, and what follows may be a pause. A routine poll of a live cell reads the
// erasures once, and the next poll goes on from there. A restored cell
// (drive.RestoreReplaySetting) replays both feeds to their head, and serves no customer org
// until it has. Progress is saved per batch.
func (s *Server) pollOrgs(ctx context.Context) error { return s.pollOrgsAfter(ctx, time.Time{}) }

// pollOrgsAfter is pollOrgs, unless another poll that began after asked has succeeded by its turn.
func (s *Server) pollOrgsAfter(ctx context.Context, asked time.Time) error {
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
	if !asked.IsZero() && s.orgsBegan.After(asked) {
		return nil
	}
	began := time.Now()
	dates := newOrgDates()
	client.HTTP = &http.Client{Timeout: 10 * time.Second, Transport: dates}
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
		if len(orgs) == 0 || next <= since || !replaying && atHead(orgs, since, next) {
			// The feed's head: the mirror is fresh.
			notActive, err := d.ApplyOrgs(ctx, orgs, max(next, since), drive.OrgDates(dates))
			if err != nil {
				return err
			}
			staffNotActive = staffNotActive || notActive
			break
		}
		notActive, err := d.ApplyOrgPage(ctx, orgs, next, drive.OrgDates(dates))
		if err != nil {
			return err
		}
		staffNotActive = staffNotActive || notActive
		if replaying {
			replayProgress(started, "orgs", next)
		}
	}
	if err := d.ReleaseOrgs(ctx, holds); err != nil {
		return err
	}
	s.orgsOK, s.orgsBegan = time.Now(), began
	if replaying {
		log.Printf("restore replay: done after %s; customer orgs are served again", time.Since(started).Round(time.Second))
	}
	if staffNotActive {
		log.Printf("ALERT suite orgs: KyIdentity lists the staff org as not active; KyDrive keeps it active")
	}
	return nil
}

// firstPaymentsRetry is how long readFirstPayments waits before it asks again.
const firstPaymentsRetry = time.Hour

// readFirstPayments reads the whole org list once per install, beside the poll, for payments made
// before both servers knew the fields: the poll's position is past them. It changes nothing but the
// payments, so nobody waits for it. It counts as done once KyIdentity told every org's state
// (drive.RecordFirstPayments).
func (s *Server) readFirstPayments(ctx context.Context) error {
	client, ok := s.suiteClient()
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, suiteOrgsPoll) // the next poll must not wait for it
	defer cancel()
	d := s.store.Drive()
	if done, err := d.FirstPaymentsRead(ctx); done || err != nil {
		return err
	}
	dates := newOrgDates()
	client.HTTP = &http.Client{Timeout: 10 * time.Second, Transport: dates}
	var ids []string
	for since := int64(0); ; {
		orgs, next, err := client.Orgs(ctx, since)
		if err != nil {
			return err
		}
		for _, o := range orgs {
			ids = append(ids, o.ID)
		}
		if atHead(orgs, since, next) {
			return d.RecordFirstPayments(ctx, ids, dates.Paid)
		}
		since = next
	}
}

// atHead reports whether a read of the org list after since reached its end. One that stopped at
// the client's page cap returns one less than its last revision.
func atHead(orgs []suitedir.Org, since, next int64) bool {
	return len(orgs) == 0 || next <= since || next >= orgs[len(orgs)-1].Revision
}

// orgDates collects, from the org lists passing through it, what suitedir.Org drops; once it has the
// fields, this goes. Paid is the first payment of each org that KyIdentity tells the state of, 0 for one
// that has not paid: external_send and external_send_since beside the org's status, never its quotas,
// which org administrators can edit. Deleted is delete_after, when an org is deleted whose members may
// export until then.
type orgDates drive.OrgDates

func newOrgDates() orgDates {
	return orgDates{Paid: drive.FirstPayments{}, Deleted: map[string]int64{}}
}

// maxOrgsBody is suitedir's bound for one page, which it checks on what this passes on.
const maxOrgsBody = 4 << 20

func (d orgDates) RoundTrip(r *http.Request) (*http.Response, error) {
	w, err := http.DefaultTransport.RoundTrip(r)
	if err != nil || w.StatusCode != http.StatusOK || !strings.HasSuffix(r.URL.Path, "/api/suite/orgs") {
		return w, err
	}
	raw, err := io.ReadAll(io.LimitReader(w.Body, maxOrgsBody+1))
	_ = w.Body.Close()
	if err != nil {
		return nil, err
	}
	w.Body = io.NopCloser(bytes.NewReader(raw))
	var page struct {
		Orgs []struct {
			ID    string `json:"id"`
			State string `json:"external_send"`
			Since int64  `json:"external_send_since"`
			Until int64  `json:"delete_after"`
		} `json:"orgs"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		// suitedir refuses what isn't a list. A field of the wrong kind leaves its org unpaid, or
		// without a date, and the others as they are.
		log.Printf("ALERT suite orgs: a date in the list can't be read: %s", qmark.LogText(err))
	}
	for _, o := range page.Orgs {
		if o.Until > 0 {
			d.Deleted[o.ID] = o.Until
		}
		switch {
		case (o.State == "ramp" || o.State == "plan") && o.Since > 0:
			d.Paid[o.ID] = o.Since
		case o.State != "":
			d.Paid[o.ID] = 0
		}
	}
	return w, nil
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
