package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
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

// restartReportAlert is how long a report may stay undelivered before every pass logs the
// backlog, which the fleet monitor alerts on.
const restartReportAlert = 15 * time.Minute

// RunVaultRestartReports delivers restart reports while ctx lives, on an install with vault
// keys. Without KYDRIVE_VAULT_RESTART_REPORT_URL it warns at start and keeps reports queued;
// either way every pass logs an ALERT while a report is undelivered for over 15 minutes.
func (s *Server) RunVaultRestartReports(ctx context.Context) {
	if s.config.Vault.Publisher == nil {
		return
	}
	if s.config.Vault.RestartReportURL == "" {
		log.Print("[VAULT] WARNING: KYDRIVE_VAULT_RESTART_REPORT_URL is not set: vault restart reports are kept, not delivered")
	}
	tick := time.NewTicker(restartReportTick)
	defer tick.Stop()
	for {
		if err := s.restartReportPass(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[VAULT] restart report not delivered: %s", qmark.LogText(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// restartReportPass delivers what it can, then logs the backlog when its oldest report has
// waited past restartReportAlert.
func (s *Server) restartReportPass(ctx context.Context) error {
	var err error
	if s.config.Vault.RestartReportURL != "" {
		err = s.deliverRestartReports(ctx)
	}
	if n, oldest, berr := s.store.Drive().VaultRestartReportBacklog(ctx); berr == nil && n > 0 && time.Since(time.UnixMilli(oldest)) > restartReportAlert {
		log.Printf("[VAULT] ALERT %d vault restart reports undelivered, oldest %s", n, time.Since(time.UnixMilli(oldest)).Round(time.Second))
	}
	return err
}

// deliverRestartReports sends the pending reports oldest first and stops at the first failure,
// which keeps its row, is counted and is retried on the next pass.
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
	// The spec's four fields and org_tag: vault IDs are unique only within an org, so the tag
	// groups an org's reports without revealing its ID; the org stays an outbox key.
	body, _ := json.Marshal(map[string]any{"kind": "kydrive.vault.feed_restart", "report": map[string]any{
		"org_tag": RestartReportOrgTag(s.config.RestartReportOrgKey(), r.Org), "vault": r.Vault,
		"restart_link": r.Link, "notice": r.Notice, "time_ms": r.TimeMS}})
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

// RestartReportOrgTag is a report's org tag: HMAC-SHA256 of the org ID under the deployment's
// report key, truncated to 128 bits, as 32 lowercase hex digits.
func RestartReportOrgTag(key []byte, org string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(org))
	return hex.EncodeToString(m.Sum(nil)[:16])
}
