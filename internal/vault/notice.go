package vault

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// Restore notices (rollback protection spec §5.1). After KyDrive is restored from a backup, the
// operator signs one notice per fenced vault on an offline signer. A notice names the exact
// loss a manager may accept through the routine path: the restored feed head From, the head
// Lost the feed witness held, the restart Epoch and the witness checkpoint Lost was read from.
// A FeedRestart v2 carries the notice's digest, so one notice backs one restart of one vault:
// another head, vault or epoch fails the equality checks.

const (
	restoreNoticeDomain = "kydrive-restore-notice-v1"
	// MaxNoticeLifetime bounds a notice: it expires at most this long after its checkpoint.
	MaxNoticeLifetime = 7 * 24 * time.Hour
	// MaxNoticeKeys is how many operator keys a configuration may list (one rotation).
	MaxNoticeKeys = 2
)

// RestoreNotice is the operator's signed statement that a vault's feed was restored with a
// known loss.
type RestoreNotice struct {
	// RestoreID is unique per notice: 128 random bits as 32 lowercase hex digits.
	RestoreID  string `json:"restore_id"`
	Deployment string `json:"deployment"`
	// Org is the vault's organization: vault IDs are unique only within one.
	Org   string `json:"org"`
	Vault string `json:"vault"`
	From  Head   `json:"from"`
	Lost  Head   `json:"lost"`
	Epoch int64  `json:"epoch"`
	// Checkpoint is the feed witness checkpoint Lost was read from.
	Checkpoint Checkpoint `json:"checkpoint"`
	ExpiresMS  int64      `json:"expires_ms"`
	Signature  []byte     `json:"signature"`
}

// NoticeTrust is what a verifier takes from its own configuration, never from KyDrive: the
// deployment ID and the operator's public restore keys (at most MaxNoticeKeys).
type NoticeTrust struct {
	Deployment string
	Keys       []*hybridsig.PublicKey
}

func (n RestoreNotice) unsigned() []byte {
	n.Signature = nil
	data, _ := json.Marshal(n)
	return data
}

// Digest names the signed notice, signature included: a FeedRestart's Notice.
func (n RestoreNotice) Digest() string {
	data, _ := json.Marshal(n)
	return Digest(data)
}

func (n RestoreNotice) Sign(key *hybridsig.PrivateKey) (RestoreNotice, error) {
	var err error
	n.Signature, err = key.Sign(restoreNoticeDomain, n.unsigned())
	return n, err
}

// ValidDeployment admits a deployment ID from the clients' configuration.
func ValidDeployment(s string) bool {
	return s != "" && len(s) <= 128 && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.' || r == ':')
	}) == -1
}

func validRestoreID(s string) bool {
	raw, err := hex.DecodeString(s)
	return err == nil && len(raw) == 16 && strings.ToLower(s) == s
}

// Valid checks the notice's shape: the loss is a restart's (FeedRestart.Valid), the embedded
// checkpoint names Lost, and the notice expires after the checkpoint and within
// MaxNoticeLifetime of it.
func (n RestoreNotice) Valid() bool {
	issued := n.Checkpoint.IssuedMS
	return validRestoreID(n.RestoreID) && ValidDeployment(n.Deployment) && ID(n.Org) && ID(n.Vault) && validLoss(n.From, n.Lost, n.Epoch) &&
		n.Epoch < MaxFeedEpochs && n.Checkpoint.Head == n.Lost && issued > 0 &&
		n.ExpiresMS > issued && n.ExpiresMS <= issued+MaxNoticeLifetime.Milliseconds()
}

// VerifyIssued checks what holds for the notice's whole life: its shape, an operator key in
// trust signed it for trust's deployment, and the feed witness once named Lost in the embedded
// checkpoint (signature and head only; its age is checked against a fresh checkpoint).
func (n RestoreNotice) VerifyIssued(trust NoticeTrust, witness *hybridsig.PublicKey) error {
	if !n.Valid() || n.Deployment != trust.Deployment || len(trust.Keys) == 0 || len(trust.Keys) > MaxNoticeKeys ||
		VerifyHistoricalCheckpoint(witness, n.Checkpoint, n.Lost) != nil {
		return ErrInvalid
	}
	for _, key := range trust.Keys {
		if key != nil && key.Verify(restoreNoticeDomain, n.unsigned(), n.Signature) == nil {
			return nil
		}
	}
	return ErrInvalid
}

// VerifyFresh checks the notice against a fresh feed witness checkpoint (VerifyCheckpoint's
// age limit, against now): it names exactly Lost, carries the same RestoredMS as the embedded
// checkpoint, was issued no earlier than it and before the notice expires, and now is before
// the notice expires too (a checkpoint stays fresh for minutes after it was issued).
func (n RestoreNotice) VerifyFresh(fresh Checkpoint, witness *hybridsig.PublicKey, now time.Time) error {
	if VerifyCheckpoint(witness, fresh, n.Lost, now) != nil || fresh.RestoredMS != n.Checkpoint.RestoredMS ||
		fresh.IssuedMS < n.Checkpoint.IssuedMS || fresh.IssuedMS >= n.ExpiresMS || now.UnixMilli() >= n.ExpiresMS {
		return ErrInvalid
	}
	return nil
}

// Binds reports whether r is the restart n backs: the same org, vault, From, Lost and Epoch, and
// r.Notice is n's digest.
func (n RestoreNotice) Binds(r FeedRestart) bool {
	return r.Org == n.Org && r.Vault == n.Vault && r.File == n.Vault && r.From == n.From && r.Lost == n.Lost &&
		r.Epoch == n.Epoch && r.Notice == n.Digest()
}

// VerifyRestoreNotice is the acceptance check a manager's device and KyDrive both run before a
// restart citing n: n verifies as issued, binds r exactly, and a fresh checkpoint confirms it.
func VerifyRestoreNotice(n RestoreNotice, r FeedRestart, trust NoticeTrust, witness *hybridsig.PublicKey, fresh Checkpoint, now time.Time) error {
	if n.VerifyIssued(trust, witness) != nil || !n.Binds(r) || n.VerifyFresh(fresh, witness, now) != nil {
		return ErrInvalid
	}
	return nil
}
