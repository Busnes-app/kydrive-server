// Package vaulttest is the rollback-protection conformance suite (rollback protection spec §8,
// docs/superpowers/specs/2026-12-17-vault-rollback-protection-design.md). Generate builds
// table-driven scenarios with freshly signed fixtures; each is the device's stored state, what
// KyDrive, the witnesses and KyIdentity serve, and the outcome the reference client reaches. A
// client passes when it reaches the same outcome through its real storage and request layer.
//
// Three adapters plug in:
//   - Device is the client under test. Each step is a new start of the app: only what the
//     client stored carries over. Reference is the pkg/vaultclient implementation.
//   - Storage is the durable key-value store under Reference: MemoryStorage here, browser
//     storage under WebAssembly, the OS keystore-backed database in a native client.
//   - Transport is the request layer. Served answers from a scenario's fixture in memory; a
//     native client serves the same JSON through its own HTTP stack.
//
// Fixtures carry witness checkpoints signed when Generate ran, and devices accept a checkpoint
// for vault.MaxCheckpointAge (5 minutes), so export them (cmd/vault-conformance) just before a
// run.
package vaulttest

import (
	"encoding/base64"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// Outcome codes a step reports.
const (
	OK = "ok"
	// The feed is older than a floor (vaultclient.ErrFeedRolledBack).
	RolledBack = "rolled_back"
	// A floor names a held position with another hash, or two floors disagree (ErrFeedForked).
	Forked = "forked"
	// The feed witness names a newer head than the served feed (ErrFeedBehind).
	Behind = "behind"
	// The served feed holds a cancelled write (ErrFeedCancelledSaved).
	CancelledSaved = "cancelled_saved"
	// The stored cancelled list is damaged (ErrCancelledDamaged).
	CancelledDamaged = "cancelled_damaged"
	// The cancelled list is full; the intent stays and the vault is held (ErrTooManyCancelled).
	TooManyCancelled = "too_many_cancelled"
	// A stored write intent is damaged (ErrIntentDamaged).
	IntentDamaged = "intent_damaged"
	// The seen-heads record could not be checked (ErrSeenRefused).
	SeenRefused = "seen_refused"
	// The seen-heads witness names a later record head than KyIdentity served (ErrSeenBehind).
	SeenBehind = "seen_behind"
	// A restart would not cover a floor this device holds (ErrRestoreNotCovered).
	RestoreNotCovered = "restore_not_covered"
	// The restore notice does not verify or bind the restart (ErrRestoreNotice).
	RestoreNotice = "restore_notice"
	// The restart passes an epoch cap (ErrRestoreEpochCap).
	RestoreEpochCap = "restore_epoch_cap"
)

// Intent outcomes, per stored intent ID.
const (
	IntentKeep      = "keep"
	IntentPublish   = "publish"
	IntentCancelled = "cancelled"
)

// Step actions.
const (
	// ActionOpen opens the vault: membership history, seen-heads record (when served), feed,
	// then reconciliation of every stored intent.
	ActionOpen = "open"
	// ActionRestore is a manager's acceptance of a restored copy: SignFeedRestart with the
	// device's floors, the first epoch the witness does not know and the served notice.
	ActionRestore = "restore"
	// ActionIntentID makes a new intent ID at Step.NowMS.
	ActionIntentID = "intent_id"
)

// Secrets is an account identity's private material (vaultclient.Identity.Secrets), test keys
// only, for the client's keystore.
type Secrets struct {
	Recipient string `json:"recipient"`
	ML        []byte `json:"ml"`
	Ed        []byte `json:"ed"`
}

// Identity restores the identity.
func (s Secrets) Identity() (*vaultclient.Identity, error) {
	return vaultclient.RestoreIdentity(s.Recipient, s.ML, s.Ed)
}

// Config is what a device holds from its own configuration and keystore, never from a server.
type Config struct {
	Org      string                           `json:"org"`
	User     string                           `json:"user"`
	Identity Secrets                          `json:"identity"`
	Invite   vaultclient.Invitation           `json:"invite"`
	Keys     map[string]vaultclient.MemberKey `json:"keys"`
	// WitnessKey is the feed witness's public key, base64 (as HistoryInput.WitnessKey).
	WitnessKey string `json:"witness_key"`
	// SeenWitnessKey is the seen-heads witness's public key, base64.
	SeenWitnessKey string `json:"seen_witness_key"`
	// Deployment and NoticeKeys (base64) are the restore-notice trust (vault.NoticeTrust).
	Deployment string   `json:"deployment"`
	NoticeKeys []string `json:"notice_keys"`
}

// Trust parses the restore-notice trust.
func (c Config) Trust() (vault.NoticeTrust, error) {
	t := vault.NoticeTrust{Deployment: c.Deployment}
	for _, k := range c.NoticeKeys {
		pub, err := vault.ParsePublicKey(k)
		if err != nil {
			return vault.NoticeTrust{}, err
		}
		t.Keys = append(t.Keys, pub)
	}
	return t, nil
}

// State is one device's stored state for the scenario's vault: what survives a restart of the
// app. Text values are stored bytes exactly; a nil pointer is absent, "" is zero bytes.
type State struct {
	MembershipPin *vault.Head          `json:"membership_pin,omitempty"`
	FeedPin       *vault.Head          `json:"feed_pin,omitempty"`
	SeenPin       *vaultclient.SeenPin `json:"seen_pin,omitempty"`
	// Cancelled is the stored cancelled list (vaultclient.Cancelled.Encode), and
	// CancelledRecorded the count stored with the pins (Cancelled.Recorded).
	Cancelled         *string `json:"cancelled,omitempty"`
	CancelledRecorded int     `json:"cancelled_recorded"`
	// Intents are stored write intents by ID (vaultclient.WriteIntent.Encode), each under its
	// own key.
	Intents map[string]string `json:"intents,omitempty"`
}

// SeenServed is the account's seen-heads record as KyIdentity holds it, every log in full,
// and the seen-heads witness's checkpoint of the head log.
type SeenServed struct {
	Logs       []vaultclient.SeenLogLinks `json:"logs"`
	Checkpoint vault.Checkpoint           `json:"checkpoint"`
}

// Served is what the servers answer during one step.
type Served struct {
	Membership           []vault.Record    `json:"membership"`
	MembershipCheckpoint vault.Checkpoint  `json:"membership_checkpoint"`
	Feed                 []vault.FeedEntry `json:"feed"`
	// Checkpoints are the feed witness's checkpoints by log; a log not listed is one the
	// witness does not know (404).
	Checkpoints map[string]vault.Checkpoint `json:"checkpoints"`
	// Cancel is KyDrive's answer to POST /api/vaults/{id}/intents/{intent_id}/cancel by intent
	// ID: committed, cancelled or expired. Missing is no answer.
	Cancel map[string]string `json:"cancel,omitempty"`
	// Seen is the seen-heads record. Nil is no answer from KyIdentity or its witness: a device
	// holding a record pin then opens only at its own recorded head (§4.4); one without a pin
	// treats the record as absent (reduced assurance).
	Seen *SeenServed `json:"seen,omitempty"`
	// Notice is the operator's restore notice KyDrive serves for a restore step, or nil.
	Notice *vault.RestoreNotice `json:"notice,omitempty"`
}

// Want is the outcome a step must reach.
type Want struct {
	Code string `json:"code"`
	// Head is the confirmed feed head, for OK.
	Head *vault.Head `json:"head,omitempty"`
	// Reduced is reduced assurance (§4.5) on an OK open.
	Reduced bool `json:"reduced,omitempty"`
	// Intents are each stored intent's outcome on an open.
	Intents map[string]string `json:"intents,omitempty"`
	// Restart is the restart a restore step signs, without its signature.
	Restart *vault.FeedRestart `json:"restart,omitempty"`
	// Stored is the state after the step, when checked: the feed pin, the recorded count and
	// the intent IDs still stored (their text is not compared).
	Stored *State `json:"stored,omitempty"`
}

// Step is one start of the app.
type Step struct {
	Action string `json:"action"`
	Served Served `json:"served"`
	// NowMS is the time an intent_id step makes an ID at.
	NowMS int64 `json:"now_ms,omitempty"`
	Want  Want  `json:"want"`
}

// Scenario is one conformance case.
type Scenario struct {
	Name string `json:"name"`
	// Spec cites the case in the rollback protection spec.
	Spec   string `json:"spec"`
	Config Config `json:"config"`
	Stored State  `json:"stored"`
	Steps  []Step `json:"steps"`
}

// Fixtures are a whole export.
type Fixtures struct {
	Version   int        `json:"version"`
	CreatedMS int64      `json:"created_ms"`
	Scenarios []Scenario `json:"scenarios"`
}

// FixturesVersion is the export format's version.
const FixturesVersion = 1

func encodeKey(raw []byte) string { return base64.StdEncoding.EncodeToString(raw) }

func text(b []byte) *string {
	s := string(b)
	return &s
}
