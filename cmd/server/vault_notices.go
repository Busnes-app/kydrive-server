package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The operator's restore notice tool (rollback protection spec §5.1), run after runbook step 3:
//
//	kydrive-server vault restore-notices list -out drafts.json   (on the restored deployment)
//	kydrive-server vault restore-notices sign -key-file K -in drafts.json -out signed.json
//	                                                             (on the offline signer)
//	kydrive-server vault restore-notices load -in signed.json    (on the restored deployment)
//
// list asks the feed witness about each fenced vault and drafts a notice for every vault the
// witness is ahead of, at the first epoch the witness does not know. sign needs only the
// offline key and prints the batch digest for the private ops log. load checks every notice
// against this deployment's trust before storing any.

const restoreNoticesUsage = "Usage: kydrive-server vault restore-notices list -out <drafts.json> | sign -key-file <key> -in <drafts.json> -out <signed.json> | load -in <signed.json>"

// maxNoticeBatch bounds a batch file.
const maxNoticeBatch = 16 << 20

func runVaultCommand(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) < 2 || args[0] != "restore-notices" {
		return errors.New(restoreNoticesUsage)
	}
	switch args[1] {
	case "list":
		fs := flag.NewFlagSet("restore-notices list", flag.ContinueOnError)
		path := fs.String("out", "", "file for the unsigned drafts")
		if err := fs.Parse(args[2:]); err != nil || *path == "" || fs.NArg() != 0 {
			return errors.New(restoreNoticesUsage)
		}
		cfg, st, err := openExisting(ctx)
		if err != nil {
			return err
		}
		defer st.Close()
		fenced, err := st.Drive().FencedVaultFeeds(ctx)
		if err != nil {
			return err
		}
		drafts, err := draftNotices(ctx, cfg, fenced, witnessGetter(cfg.Vault.WitnessURL), time.Now, out)
		if err != nil {
			return err
		}
		return writeBatch(*path, drafts)
	case "sign":
		fs := flag.NewFlagSet("restore-notices sign", flag.ContinueOnError)
		keyFile, from, to := fs.String("key-file", "", "offline restore signing key"), fs.String("in", "", "drafts"), fs.String("out", "", "signed batch")
		if err := fs.Parse(args[2:]); err != nil || *keyFile == "" || *from == "" || *to == "" || fs.NArg() != 0 {
			return errors.New(restoreNoticesUsage)
		}
		key, err := vault.ReadSigningKey(*keyFile)
		if err != nil {
			return fmt.Errorf("restore key: %w", err)
		}
		drafts, err := readBatch(*from)
		if err != nil {
			return err
		}
		signed, err := signNotices(key, drafts)
		if err != nil {
			return err
		}
		if err := writeBatch(*to, signed); err != nil {
			return err
		}
		digest, err := batchDigest(*to)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "Signed %d notices. Batch digest %s: record it in the ops log.\n", len(signed), digest)
		return err
	case "load":
		fs := flag.NewFlagSet("restore-notices load", flag.ContinueOnError)
		from := fs.String("in", "", "signed batch")
		if err := fs.Parse(args[2:]); err != nil || *from == "" || fs.NArg() != 0 {
			return errors.New(restoreNoticesUsage)
		}
		notices, err := readBatch(*from)
		if err != nil {
			return err
		}
		cfg, st, err := openExisting(ctx)
		if err != nil {
			return err
		}
		defer st.Close()
		if cfg.Vault.Witness == nil {
			return errors.New("vault keys are not configured")
		}
		n, err := st.Drive().LoadVaultNotices(ctx, notices, cfg.Vault.NoticeTrust(), cfg.Vault.Witness)
		if err != nil {
			return fmt.Errorf("batch refused, nothing loaded: %w", err)
		}
		_, err = fmt.Fprintf(out, "Loaded %d new notices of %d.\n", n, len(notices))
		return err
	}
	return errors.New(restoreNoticesUsage)
}

// witnessLookup returns a log's current checkpoint, or vault.ErrMissing for an unknown log.
type witnessLookup func(ctx context.Context, log string) (vault.Checkpoint, error)

func witnessGetter(origin string) witnessLookup {
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, log string) (vault.Checkpoint, error) {
		if origin == "" {
			return vault.Checkpoint{}, errors.New("KYDRIVE_VAULT_WITNESS_URL is not configured")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/v1/logs/"+log, nil)
		if err != nil {
			return vault.Checkpoint{}, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return vault.Checkpoint{}, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return vault.Checkpoint{}, vault.ErrMissing
		}
		if resp.StatusCode != http.StatusOK {
			return vault.Checkpoint{}, fmt.Errorf("witness answered %d", resp.StatusCode)
		}
		var cp vault.Checkpoint
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&cp)
		return cp, err
	}
}

// draftNotices drafts a notice for each fenced vault that lost something the feed witness
// holds: later heads of its current epoch, or whole later epochs (a backup from before a
// restart), or both. The notice's epoch is the first the witness does not know. A witness head
// at the same sequence with another hash, or behind KyDrive's, is a divergence: it is reported
// and gets no notice. A vault the witness agrees with in full needs none (a member confirms it).
func draftNotices(ctx context.Context, cfg *config.Config, fenced []drive.FencedVaultFeed, witness witnessLookup, clock func() time.Time, out io.Writer) ([]vault.RestoreNotice, error) {
	if cfg.Vault.Witness == nil || cfg.Vault.Deployment == "" {
		return nil, errors.New("vault keys, KYDRIVE_VAULT_DEPLOYMENT and KYDRIVE_VAULT_RESTORE_KEYS are required")
	}
	drafts := []vault.RestoreNotice{}
	for _, f := range fenced {
		cp, err := witness(ctx, f.Head.Log)
		if err != nil {
			return nil, fmt.Errorf("vault %s: witness: %w", f.Vault, err)
		}
		if vault.VerifyCheckpoint(cfg.Vault.Witness, cp, cp.Head, clock()) != nil || cp.Head.Log != f.Head.Log {
			return nil, fmt.Errorf("vault %s: the witness checkpoint did not verify", f.Vault)
		}
		switch {
		case cp.Head.Sequence < f.Head.Sequence:
			fmt.Fprintf(out, "%s: DIVERGED: the witness is behind KyDrive (sequence %d, KyDrive %d); no notice. Investigate before any restart.\n", f.Vault, cp.Head.Sequence, f.Head.Sequence)
			continue
		case cp.Head.Sequence == f.Head.Sequence && cp.Head.Hash != f.Head.Hash:
			fmt.Fprintf(out, "%s: DIVERGED: the witness holds another head at sequence %d; no notice. Investigate before any restart.\n", f.Vault, cp.Head.Sequence)
			continue
		}
		// The first epoch the witness does not know; a known later epoch means whole epochs
		// were lost even when the current one matches.
		epoch := int64(-1)
		for e := f.Epoch + 1; e <= f.Epoch+vault.MaxFeedEpochSkip && e < vault.MaxFeedEpochs; e++ {
			if _, err := witness(ctx, vault.FeedLog(f.Membership, e)); errors.Is(err, vault.ErrMissing) {
				epoch = e
				break
			} else if err != nil {
				return nil, fmt.Errorf("vault %s: witness: %w", f.Vault, err)
			}
		}
		// No free epoch within the limits means the witness knows them all: whole epochs were
		// lost, whatever the current one shows.
		if epoch < 0 {
			fmt.Fprintf(out, "%s: no epoch is free within the limits; reseed it as a new vault.\n", f.Vault)
			continue
		}
		lostEpochs := epoch > f.Epoch+1
		if cp.Head == f.Head && !lostEpochs {
			fmt.Fprintf(out, "%s: the witness agrees with KyDrive (sequence %d) and knows no later epoch; no notice. A manager confirms the restored copy.\n", f.Vault, f.Head.Sequence)
			continue
		}
		id := make([]byte, 16)
		if _, err := rand.Read(id); err != nil {
			return nil, err
		}
		n := vault.RestoreNotice{RestoreID: hex.EncodeToString(id), Deployment: cfg.Vault.Deployment, Org: f.Org, Vault: f.Vault, From: f.Head, Lost: cp.Head,
			Epoch: epoch, Checkpoint: cp, ExpiresMS: cp.IssuedMS + vault.MaxNoticeLifetime.Milliseconds()}
		if !n.Valid() {
			return nil, fmt.Errorf("vault %s: the drafted notice is not valid", f.Vault)
		}
		lost := fmt.Sprintf("sequences %d-%d of epoch %d", f.Head.Sequence+1, cp.Head.Sequence, f.Epoch)
		if cp.Head == f.Head {
			lost = fmt.Sprintf("nothing of epoch %d", f.Epoch)
		}
		if lostEpochs {
			lost += fmt.Sprintf(" and epochs %d-%d whole (a restart after the backup)", f.Epoch+1, epoch-1)
		}
		fmt.Fprintf(out, "%s: lost %s; restart into epoch %d; notice %s.\n", f.Vault, lost, epoch, n.RestoreID)
		drafts = append(drafts, n)
	}
	return drafts, nil
}

// signNotices signs every draft, refusing a draft that is not a valid notice or already signed.
func signNotices(key *hybridsig.PrivateKey, drafts []vault.RestoreNotice) ([]vault.RestoreNotice, error) {
	out := make([]vault.RestoreNotice, 0, len(drafts))
	for _, d := range drafts {
		if !d.Valid() || len(d.Signature) != 0 {
			return nil, fmt.Errorf("draft %s is not a valid unsigned notice", d.RestoreID)
		}
		signed, err := d.Sign(key)
		if err != nil {
			return nil, err
		}
		out = append(out, signed)
	}
	return out, nil
}

func readBatch(path string) ([]vault.RestoreNotice, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var notices []vault.RestoreNotice
	if err := vault.Decode(io.LimitReader(f, maxNoticeBatch), &notices); err != nil {
		return nil, fmt.Errorf("%s: not a notice batch", path)
	}
	return notices, nil
}

func writeBatch(path string, notices []vault.RestoreNotice) error {
	data, err := json.MarshalIndent(notices, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}

func batchDigest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
