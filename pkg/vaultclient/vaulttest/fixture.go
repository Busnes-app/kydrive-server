// Package vaulttest is the rollback-protection conformance suite (rollback protection spec §8,
// docs/superpowers/specs/2026-12-17-vault-rollback-protection-design.md). Generate builds
// table-driven scenarios with freshly signed fixtures. A scenario holds the device's stored
// state, what KyDrive, the witnesses and KyIdentity serve and answer at each step, and exactly
// what the device must show, store and send. A client passes when it reaches every Want through
// its real storage and request layer.
//
// Three adapters plug in:
//   - Device is the client under test. Each step is a new start of the app: only what the
//     client stored carries over. Reference is the pkg/vaultclient implementation.
//   - Storage is the durable key-value store under Reference: MemoryStorage here, browser
//     storage under WebAssembly, the OS keystore-backed database in a native client.
//   - Transport is the request layer. ServedTransport plays the servers from a step's fixture,
//     including KyIdentity's seen-heads PUT (If-Match, 412, lost responses) and the seen-heads
//     witness, which it signs for with the fixture's test witness key. A native client serves
//     the same fixture through its own HTTP stack.
//
// Fixtures carry feed witness checkpoints signed when Generate ran, and devices accept a
// checkpoint for vault.MaxCheckpointAge (5 minutes), so export them (cmd/vault-conformance)
// just before a run. They hold throwaway private keys: treat an export as test credentials.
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
	// The cancelled list is full; the intent stays and writes are held (ErrTooManyCancelled).
	// The vault is still read after publish before display.
	TooManyCancelled = "too_many_cancelled"
	// The record's evidence is full for the whole account (ErrAccountTooManyCancelled): held as
	// TooManyCancelled, but moving the files to a new vault does not help.
	AccountTooManyCancelled = "account_too_many_cancelled"
	// The record holds the vault (SeenSlot.Held: a device's cancellation met a cap) and this
	// device has no cap of its own: the held head is shown read-only and writes are held.
	VaultHeld = "vault_held"
	// The record holds the vault and the served feed is not its held head (ErrFeedPastHold):
	// nothing is shown or stored.
	PastHold = "past_hold"
	// The record already holds MaxSeenVaults vaults and not this one (ErrTooManyVaults): nothing
	// is shown or stored.
	TooManyVaults = "too_many_vaults"
	// KyIdentity refused an append with 409 seen_heads_full (its retained-bytes quota, live pins
	// or device rows). The intent and the cancelled list stay and writes are held. The head is
	// shown, read-only, only when the record already holds it; otherwise nothing is shown.
	RecordFull = "record_full"
	// KyIdentity's seen-heads reads name no cancellation reserve (an older KyIdentity, which
	// would refuse a reserve claim): a cancellation that meets a full record could then stay on
	// this device only, so no vault opens. Nothing is shown, stored or sent past the record read;
	// the administrator must update KyIdentity.
	ReserveMissing = "reserve_missing"
	// A stored write intent is damaged (ErrIntentDamaged).
	IntentDamaged = "intent_damaged"
	// The seen-heads record could not be checked (ErrSeenRefused).
	SeenRefused = "seen_refused"
	// The seen-heads witness names a later record head than KyIdentity served (ErrSeenBehind).
	SeenBehind = "seen_behind"
	// Only a checkpoint's date does not fit the device's clock (ErrClock): the user sets the
	// clock and tries again. Nothing is shown or stored.
	Clock = "clock"
	// The head could not be recorded for the account's other devices (§4.4): the record is
	// unavailable, the PUT failed, three 412s, or the witness never named the append.
	Unrecorded = "unrecorded"
	// A restart covers a floor of this device that it has not acknowledged (§5.2).
	AckRequired = "ack_required"
	// A restart would not cover a floor this device holds (ErrRestoreNotCovered).
	RestoreNotCovered = "restore_not_covered"
	// The restore notice does not verify or bind the restart (ErrRestoreNotice).
	RestoreNotice = "restore_notice"
	// The restart passes an epoch cap (ErrRestoreEpochCap).
	RestoreEpochCap = "restore_epoch_cap"
	// Any other refusal: a membership history, feed or checkpoint that does not verify.
	Refused = "refused"
)

// Intent outcomes, per stored intent ID.
const (
	IntentKeep = "keep"
	// IntentPublished: the record holds H and the intent was deleted.
	IntentPublished = "published"
	// IntentCancelled: H and its records joined the cancelled list and the intent was deleted.
	IntentCancelled = "cancelled"
	// IntentDead: the write named its place in the feed and isn't there (vaultclient.IntentDead). The
	// intent was deleted; it is kept aside while the server's word alone says so (State.Refused).
	IntentDead = "dead"
)

// Step actions.
const (
	// ActionOpen opens the vault: seen-heads record, membership history, feed, acknowledgement
	// of restarts, reconciliation of every stored intent, then publish before display.
	ActionOpen = "open"
	// ActionRestore is a manager's acceptance of a restored copy: SignFeedRestart with the
	// device's floors, the first epoch the witness does not know and the served notice.
	ActionRestore = "restore"
	// ActionIntentID makes a new intent ID at Step.NowMS.
	ActionIntentID = "intent_id"
	// ActionRecheck is the user's re-check after a refusal (KyIdentity #473 §7.5): the device
	// drops its record pin only, keeping its floors, cancelled lists and generation floor.
	ActionRecheck = "recheck"
)

// PUT outcomes KyIdentity's fake plays, in order, one per PUT; "ok" once the list runs out.
const (
	PutOK = "ok"
	// PutConflict: another device appends Concurrent's next entry first, so this PUT gets 412.
	PutConflict = "conflict"
	// PutLost: the entry is appended but the response is lost.
	PutLost = "lost"
	// PutDown: KyIdentity does not answer and appends nothing.
	PutDown = "down"
	// PutQuotaFull: KyIdentity answers 409 seen_heads_full and appends nothing, whatever
	// SeenServed.Quota holds.
	PutQuotaFull = "full"
	// PutAnchorOnly: of a write that starts a log, KyIdentity appends the anchor (sequence 1),
	// which the witness takes, and then does not answer, appending nothing more: the log holds its
	// anchor alone.
	PutAnchorOnly = "anchor_only"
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
	Org string `json:"org"`
	// User is the account; Device names this device in the record entries it writes.
	User     string  `json:"user"`
	Device   string  `json:"device"`
	Identity Secrets `json:"identity"`
	// Kind is what the device opens the vault as (HistoryInput.Kind), whatever a server serves.
	Kind   vaultclient.Kind                 `json:"kind"`
	Invite vaultclient.Invitation           `json:"invite"`
	Keys   map[string]vaultclient.MemberKey `json:"keys"`
	// Recovery are members' public recovery chains (HistoryInput.Recovery).
	Recovery map[string][]vaultclient.RecoveryRecord `json:"recovery,omitempty"`
	// WitnessKey is the feed witness's public key, base64 (as HistoryInput.WitnessKey).
	WitnessKey string `json:"witness_key"`
	// SeenWitnessKey is the seen-heads witness's public key, base64. Empty is the launch
	// configuration (no seen-heads witness, §4.2 launch read rule): the record is read live from
	// KyIdentity on every open and checked against the record pin only.
	SeenWitnessKey string `json:"seen_witness_key"`
	// Deployment and NoticeKeys (base64) are the restore-notice trust (vault.NoticeTrust).
	Deployment string   `json:"deployment"`
	NoticeKeys []string `json:"notice_keys"`
	// ReadOnly is a device that may not write (KyDrive's export-only sign-in): every check of an
	// open runs, but nothing is sent, so the head it shows is not recorded and never pinned.
	ReadOnly bool `json:"read_only,omitempty"`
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
	MembershipPin *vault.Head `json:"membership_pin,omitempty"`
	// FeedPin is the newest head this device recorded and showed (§4.4 step 4).
	FeedPin *vault.Head          `json:"feed_pin,omitempty"`
	SeenPin *vaultclient.SeenPin `json:"seen_pin,omitempty"`
	// SeenGeneration is the generation floor G (KyIdentity #473 §7.5): the highest record-key
	// generation a verified read served. A re-check keeps it.
	SeenGeneration int64 `json:"seen_generation,omitempty"`
	// Cancelled is the stored cancelled list (vaultclient.Cancelled.Encode), and
	// CancelledRecorded the count stored with the pins (Cancelled.Recorded).
	Cancelled         *string `json:"cancelled,omitempty"`
	CancelledRecorded int     `json:"cancelled_recorded"`
	// Intents are stored write intents by ID (vaultclient.WriteIntent.Encode), each under its
	// own key.
	Intents map[string]string `json:"intents,omitempty"`
	// Refused are the encoded intents of writes this device was told were not saved, while the
	// feed's head is still their base, oldest first: one of them could still come.
	Refused []string `json:"refused,omitempty"`
	// Acks are the restart link hashes this device's user chose to open (§5.2), sorted.
	Acks []string `json:"acks,omitempty"`
}

// SeenServed is the account's seen-heads record as KyIdentity holds it and the seen-heads
// witness's state. ServedTransport plays both through a step, appending what the device PUTs.
type SeenServed struct {
	// Logs are what KyIdentity still holds, oldest first; each log's ID is in LogIDs. A log
	// may start after its first entry when earlier ones were compacted. Empty: no record yet.
	Logs   []vaultclient.SeenLogLinks `json:"logs"`
	LogIDs []string                   `json:"log_ids"`
	// Witness are the heads the seen-heads witness holds, one per log it knows.
	Witness []vault.Head `json:"witness"`
	// RestoredMS is the witness's restore stamp on every checkpoint it signs.
	RestoredMS int64 `json:"restored_ms,omitempty"`
	// WitnessML and WitnessEd are the test witness's private seeds, for the fake to sign
	// checkpoints with.
	WitnessML []byte `json:"witness_ml"`
	WitnessEd []byte `json:"witness_ed"`
	// Put scripts KyIdentity's answers to the device's PUTs (PutOK, PutConflict, ...).
	Put []string `json:"put,omitempty"`
	// Concurrent are other devices' entries, appended one per PutConflict.
	Concurrent []vaultclient.SeenWrite `json:"concurrent,omitempty"`
	// Stalled: the witness does not advance past the heads in Witness.
	Stalled bool `json:"stalled,omitempty"`
	// Quota is KyIdentity's per-account retention quota, or nil for none.
	Quota *SeenQuota `json:"quota,omitempty"`
	// NoReserve is a KyIdentity without the cancellation reserve: its reads name no reserve
	// tiers, and it refuses a claim (400) and appends nothing.
	NoReserve bool `json:"no_reserve,omitempty"`
	// FromPrevious: KyIdentity and the witness hold what they held after the scenario's last
	// step that served a record, the other device's appends included; Logs, LogIDs and Witness
	// are empty. The other fields apply as written, but Compacted and NewLogRequired carry over.
	FromPrevious bool `json:"from_previous,omitempty"`
	// Compacted are logs KyIdentity keeps a row for but no entries, each by its index and last
	// entry, oldest first and before Logs: after a reset or a discard every log is compacted
	// (KyIdentity #473 §7.3). Reading one answers 410 with the head and the key (S1).
	Compacted []vaultclient.SeenPin `json:"compacted,omitempty"`
	// Fingerprint, Generation and NewLogRequired are KyIdentity's record_key.
	Fingerprint    string `json:"fingerprint,omitempty"`
	Generation     int64  `json:"generation,omitempty"`
	NewLogRequired bool   `json:"new_log_required,omitempty"`
}

// SeenQuota is KyIdentity's retained-bytes quota for the account (KyIdentity docs/SEEN-HEADS.md,
// limits). Every entry counts as its sealed base64 text and its receipt's, as KyIdentity #473
// counts them. An append is refused with 409 seen_heads_full, and nothing is appended, when the
// bytes retained after it and its compaction would pass Bytes.
type SeenQuota struct {
	Bytes int64 `json:"bytes"`
	// Pinned are the bytes of earlier logs, no longer served, that a live device pin still keeps:
	// compaction deletes only logs before the earliest live pin's, so they stay retained until
	// that device moves its pin or is unlinked (by itself, or after 90 days idle).
	Pinned int64 `json:"pinned"`
	// Reserve and HoldReserve are KyIdentity's cancellation reserve past Bytes (SeenReserveBytes
	// and SeenHoldReserveBytes). An append claiming ReserveEvidence is accepted while the
	// retained bytes after it stay within Bytes + Reserve, one claiming ReserveHold within
	// Bytes + Reserve + HoldReserve; neither is refused for the org or instance budgets, or for
	// KyIdentity's live-pin and device-row limits, which no append is counted against. Both zero
	// is a reserve already spent: a claim is refused as full (409) like an ordinary append.
	Reserve     int64 `json:"reserve,omitempty"`
	HoldReserve int64 `json:"hold_reserve,omitempty"`
}

// KyIdentity's cancellation reserve (docs/VAULT-INTEGRATION.md, "A full record"). A device spends
// it only to record a cancellation KyIdentity refused for space. The evidence tier is 4 MiB:
// nine entries at KyDrive's largest buckets (455,752 bytes each). The hold tier is kept for one entry that holds every
// vault, after which no cancellation needs space: two entries (a rollover and the next log's
// first) of KyIdentity's largest sealed entry, 2 MiB, with an 8 KiB margin each for the receipt.
const (
	SeenReserveBytes     = 4 << 20
	SeenHoldReserveBytes = 2 * (2<<20 + 8<<10)
)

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
	// Seen is the seen-heads record and its witness. Nil: neither answers (an outage).
	Seen *SeenServed `json:"seen,omitempty"`
	// Notice is the operator's restore notice KyDrive serves for a restore step, or nil.
	Notice *vault.RestoreNotice `json:"notice,omitempty"`
}

// Want is exactly what a step must reach. Every field is compared.
type Want struct {
	Code string `json:"code"`
	// Shown is the feed head the device shows; nil when it shows nothing.
	Shown *vault.Head `json:"shown,omitempty"`
	// Reduced is reduced assurance (§4.5), offered with Open and Cancel.
	Reduced bool `json:"reduced,omitempty"`
	// NotRecorded: the shown head is the device's own write, not yet recorded for its other
	// devices (§4.4's one exception); it is not pinned.
	NotRecorded bool `json:"not_recorded,omitempty"`
	// Held: writes wait, because an intent is still stored.
	Held bool `json:"held,omitempty"`
	// Intents are each stored intent's outcome on an open.
	Intents map[string]string `json:"intents,omitempty"`
	// Late is the item of a write in State.Refused that the feed holds after all. It is shown, and
	// the user is told.
	Late string `json:"late,omitempty"`
	// Ack is the link hash of the restart the device asks its user to acknowledge.
	Ack string `json:"ack,omitempty"`
	// Restart is the restart a restore step signs; its signature must verify as the next entry
	// of the served feed.
	Restart *vault.FeedRestart `json:"restart,omitempty"`
	// Recorded is the feed head the record's head entry holds for the vault after the step, and
	// Appends how many entries the device appended; both are checked on KyIdentity's state
	// whenever the step serves a record.
	Recorded *vault.Head `json:"recorded,omitempty"`
	Appends  int         `json:"appends"`
	// Reserved are the KyIdentity reserve tiers the appended entries claimed, in order, ordinary
	// appends left out (ReserveEvidence, ReserveHold); empty when none did.
	Reserved []string `json:"reserved,omitempty"`
	// Stored is the whole state after the step; nil means unchanged. With StoredSeenPinAtHead,
	// Stored.SeenPin is ignored and the stored record pin must be KyIdentity's head after the
	// step (its hash depends on the device's own signature).
	Stored              *State `json:"stored,omitempty"`
	StoredSeenPinAtHead bool   `json:"stored_seen_pin_at_head,omitempty"`
}

// Step is one start of the app.
type Step struct {
	Action string `json:"action"`
	Served Served `json:"served"`
	// Acknowledge: the user chooses "Open the restored copy" if the device asks.
	Acknowledge bool `json:"acknowledge,omitempty"`
	// NowMS is the time an intent_id step makes an ID at.
	NowMS int64 `json:"now_ms,omitempty"`
	// Device is the device that starts: 0 is Scenario.Config's, 1 is Second's. Want.Stored is
	// that device's state.
	Device int  `json:"device,omitempty"`
	Want   Want `json:"want"`
}

// Scenario is one conformance case.
type Scenario struct {
	Name string `json:"name"`
	// Spec cites the case in the rollback protection spec.
	Spec   string `json:"spec"`
	Config Config `json:"config"`
	Stored State  `json:"stored"`
	// Second is another device of the same account, with its own Config.Device and stored
	// state, for the cross-device cases; nil for one device.
	Second *Peer  `json:"second,omitempty"`
	Steps  []Step `json:"steps"`
}

// Peer is a second device's configuration and stored state.
type Peer struct {
	Config Config `json:"config"`
	Stored State  `json:"stored"`
}

// Fixtures are a whole export.
type Fixtures struct {
	Version   int        `json:"version"`
	CreatedMS int64      `json:"created_ms"`
	Scenarios []Scenario `json:"scenarios"`
}

// FixturesVersion is the export format's version.
const FixturesVersion = 4

func encodeKey(raw []byte) string { return base64.StdEncoding.EncodeToString(raw) }

func text(b []byte) *string {
	s := string(b)
	return &s
}
