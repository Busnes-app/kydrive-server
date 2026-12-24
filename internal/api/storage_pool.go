package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
)

// reportableOrg is the org ID form POST /api/suite/storage accepts. KyIdentity's org IDs
// always are; any other registry row would poison its batch.
var reportableOrg = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// storagePoolTick is how often due and unanswered storage reports are sent; every
// storageFullEvery ticks (about 60 s) every org is checked for changed usage and renewal.
const (
	storagePoolTick  = 10 * time.Second
	storageFullEvery = 6
)

// storageGrantPending is the text for err, an ErrPoolRefreshing. Desktop and Android know the second
// one word for word: after it they only send the completion again.
func storageGrantPending(w http.ResponseWriter, err error) string {
	w.Header().Set("Retry-After", strconv.Itoa(int(storagePoolTick/time.Second)))
	if errors.Is(err, drive.ErrPoolPending) {
		return "Storage for your organization is being set up; try again in a few seconds"
	}
	return "Storage grant is being refreshed; try again shortly"
}

// RunStoragePool reports each org's drive bytes to KyIdentity and records its grant
// (POST /api/suite/storage, tenancy design "Quotas") until ctx ends. cmd/server runs it on the
// elected worker; a single-tenant install has no pool.
func (s *Server) RunStoragePool(ctx context.Context) {
	if !s.multi() {
		return
	}
	tick := time.NewTicker(storagePoolTick)
	defer tick.Stop()
	for i := 0; ; i++ {
		if err := s.reportStorage(ctx, i%storageFullEvery == 0); err != nil && ctx.Err() == nil {
			log.Printf("storage pool: %s", qmark.LogText(err)) // suitedir errors carry no secret
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// reportStorage sends the frozen reports in batches and applies each answer. A failed request
// changes nothing: its reports stay unanswered and are sent again unchanged. It ends the pass,
// and the next pass begins after that batch, so neither an outage nor a batch KyIdentity keeps
// refusing holds up the orgs past it. full begins a check of every org at the first one, unless
// one is under way; the check goes on over as many passes as it takes to reach the last org.
func (s *Server) reportStorage(ctx context.Context, full bool) error {
	client, ok := s.suiteClient()
	if !ok {
		return errNoSuite
	}
	d := s.store.Drive()
	var errs []error
	after := ""
	if from := s.reportFrom.Load(); from != nil {
		after = *from
	}
	if full && !s.reportFull.Swap(true) {
		after = ""
	}
	full = s.reportFull.Load()
	stopAt := func(next string) {
		s.reportFrom.Store(&next)
		if next == "" { // every org tried
			s.reportFull.Store(false)
		}
	}
	for {
		reports, next, err := d.BeginReports(ctx, full, after)
		if err != nil {
			errs = append(errs, err) // some orgs failed; the frozen reports still go
		}
		batch := make([]suitedir.StorageReport, 0, len(reports))
		for _, r := range reports {
			if !reportableOrg.MatchString(r.OrgID) { // KyIdentity refuses a whole batch for one
				errs = append(errs, fmt.Errorf("org %s: not a lowercase UUID; not reported", r.OrgID))
				continue
			}
			batch = append(batch, r.StorageReport)
		}
		if len(batch) > 0 {
			results, err := client.ReportStorage(ctx, batch)
			if err != nil {
				stopAt(next)
				return errors.Join(append(errs, err)...)
			}
			stale, err := d.ApplyReports(ctx, results)
			for _, org := range stale {
				log.Printf("ALERT storage pool: KyIdentity holds a newer report sequence for org %s; it keeps its grant until expiry and is not reported again until kydrive-server storage-seq advances it", org)
			}
			if err != nil {
				stopAt(next)
				return errors.Join(append(errs, err)...)
			}
		}
		if next == "" || len(reports) < 500 {
			// Every org tried, or the call stopped at its page cap: the next pass begins after
			// the last org it tried, so the orgs past it get their turn.
			stopAt(next)
			return errors.Join(errs...)
		}
		after = next
	}
}
