package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// WitnessGetter reads a log's current checkpoint from the witness at origin (GET /v1/logs/{log}):
// ErrMissing for a log the witness does not know. It follows no redirect. The checkpoint is
// returned unverified; callers check it with the witness key.
func WitnessGetter(origin string) func(ctx context.Context, log string) (Checkpoint, error) {
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, log string) (Checkpoint, error) {
		if origin == "" {
			return Checkpoint{}, errors.New("KYDRIVE_VAULT_WITNESS_URL is not configured")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/v1/logs/"+log, nil)
		if err != nil {
			return Checkpoint{}, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return Checkpoint{}, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return Checkpoint{}, ErrMissing
		}
		if resp.StatusCode != http.StatusOK {
			return Checkpoint{}, fmt.Errorf("witness answered %d", resp.StatusCode)
		}
		var cp Checkpoint
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&cp)
		return cp, err
	}
}
