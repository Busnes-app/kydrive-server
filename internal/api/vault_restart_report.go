package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// Restart reports (rollback protection spec §5.2): each accepted feed restart waits in KyDrive's
// outbox until the fleet monitor's append-only event log takes it. The log is an operator trail
// outside KyDrive's restore set, never an authority for accepting a restart. A failed delivery is
// retried each tick and logged, which the fleet monitor alerts on.

const (
	restartReportTick  = time.Minute
	restartReportBatch = 32
)

// restartReportClient follows no redirect: reports reach only the configured URL.
var restartReportClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// RunVaultRestartReports delivers queued restart reports while ctx lives. Without a configured
// URL it does nothing and reports stay queued.
func (s *Server) RunVaultRestartReports(ctx context.Context) {
	if s.config.Vault.RestartReportURL == "" {
		return
	}
	tick := time.NewTicker(restartReportTick)
	defer tick.Stop()
	for {
		if err := s.deliverRestartReports(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[VAULT] restart report not delivered: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// deliverRestartReports sends the pending reports oldest first and stops at the first failure,
// which is counted and retried on the next tick.
func (s *Server) deliverRestartReports(ctx context.Context) error {
	d := s.store.Drive()
	pending, err := d.PendingVaultRestartReports(ctx, restartReportBatch)
	if err != nil {
		return err
	}
	for _, r := range pending {
		sendErr := s.sendRestartReport(ctx, r)
		if err := d.SettleVaultRestartReport(ctx, r, sendErr == nil); err != nil {
			return err
		}
		if sendErr != nil {
			return fmt.Errorf("%w (%d queued)", sendErr, len(pending))
		}
	}
	return nil
}

func (s *Server) sendRestartReport(ctx context.Context, r drive.VaultRestartReport) error {
	body, _ := json.Marshal(map[string]any{"kind": "kydrive.vault.feed_restart", "report": r})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.config.Vault.RestartReportURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.config.Vault.RestartReportToken != "" {
		req.Header.Set("Authorization", "Bearer "+s.config.Vault.RestartReportToken)
	}
	resp, err := restartReportClient.Do(req)
	if err != nil {
		return fmt.Errorf("event log unreachable")
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("event log answered %d", resp.StatusCode)
	}
	return nil
}
