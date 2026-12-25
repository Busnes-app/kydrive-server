package vaultclient

import (
	"errors"
	"slices"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Thinning automatic exports, retention option (a) (design spec, "Automatic revisions and
// thinning"). The server never decides what to thin: a manager's client plans it from the
// verified feed and signs one purge per revision, which the server applies like any purge.

// Thinning keeps every revision from the last Recent and the newest automatic revision of each
// older UTC day. Manual saves and a file's current revision are never thinned.
type Thinning struct{ Recent time.Duration }

// DefaultThinning is option (a), the owner's choice: the last hour plus one a day.
var DefaultThinning = Thinning{Recent: time.Hour}

const dayMS = int64(24 * time.Hour / time.Millisecond)

// Versions returns the verified, unpurged revisions of a file in order, signatures dropped.
func (t *Tree) Versions(file string) []vault.Revision {
	if it := t.items[file]; it != nil && it.State == "purged" {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(t.versions[file]), func(r vault.Revision) bool { return t.purged[file][r.Number] })
}

// ThinPlan returns, in order, the revision numbers of one file that p thins at now.
func ThinPlan(versions []vault.Revision, now time.Time, p Thinning) []int64 {
	var current int64
	for _, r := range versions {
		current = max(current, r.Number)
	}
	old := func(r vault.Revision) bool {
		return r.Auto && r.TimeMS > 0 && r.Number != current && now.Sub(time.UnixMilli(r.TimeMS)) >= p.Recent
	}
	newest := map[int64]int64{} // UTC day to its newest old automatic revision
	for _, r := range versions {
		if old(r) {
			newest[r.TimeMS/dayMS] = max(newest[r.TimeMS/dayMS], r.Number)
		}
	}
	var plan []int64
	for _, r := range versions {
		if old(r) && newest[r.TimeMS/dayMS] != r.Number {
			plan = append(plan, r.Number)
		}
	}
	slices.Sort(plan)
	return plan
}

// ThinPurges signs a manager's purge for each revision in plan, chained in order on the tree
// and feed heads. It refuses a revision that is not an automatic, unpurged, non-current revision of the
// verified tree. Post them in order; on a conflict, read the feed and plan again.
func (b *Session) ThinPurges(t *Tree, file string, plan []int64) ([]vault.Deletion, error) {
	auto := map[int64]bool{}
	for _, r := range t.Versions(file) {
		auto[r.Number] = r.Auto && r.Number != t.latest[file]
	}
	feed, err := b.FeedHead(t)
	if err != nil {
		return nil, err
	}
	head, out := t.head, []vault.Deletion{}
	for _, n := range plan {
		if !auto[n] {
			return nil, errors.New("Only older automatic revisions are thinned")
		}
		auto[n] = false
		op, err := b.signTreeChange(t, TreeChange{Action: Purge, Kind: FileItem, Item: file, Revision: n}, head, feed)
		if err != nil {
			return nil, err
		}
		link, _ := vault.FeedLink(b.active.head.Log, t.epoch, feed, vault.FeedEntry{Op: &op})
		feed.Sequence, feed.Hash = link.Sequence, link.Hash()
		head, out = vault.TreeHead{Sequence: op.Sequence, Hash: op.Hash()}, append(out, op)
	}
	return out, nil
}

// ExportNeeded is the export timer's skip check (D7): it reports whether body differs from the
// document's last export or save, given that one's digest ("" for none), and returns body's
// digest to keep once the export succeeds. It is a plaintext digest: keep it on the device and
// never send or log it.
func ExportNeeded(last string, body []byte) (digest string, needed bool) {
	digest = vault.Digest(body)
	return digest, digest != last
}
