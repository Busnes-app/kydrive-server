package vaultclient

import "github.com/Busnes-app/kydrive-server/internal/vault"

// Excludes reports whether no feed a device accepts after this one can hold e, so a write of e
// that KyDrive refused before commit needs no cancellation evidence (rollback spec §4.4,
// "Refused writes"). It holds when the verified, confirmed feed lacks e and e's place is taken:
// a tree statement's sequence is at or below the tree head (the chain moved past its Previous
// with another statement), or a version's number, or an S1 purge's, is at or below its file's
// newest. Every feed the device accepts later extends this one (its floors), so the place stays
// taken; only a covering restart the user acknowledged or an operator announced can rewind it
// (§5), the same residual as every lost write of the device. A restart, or anything else, is
// never excluded. The caller checks that this feed is the device's floor, not merely shown.
func (t *Tree) Excludes(e vault.FeedEntry) bool {
	if !t.confirmed || !e.Valid() || t.records[e.Record()] {
		return false
	}
	switch {
	case e.Op != nil && e.Op.Kind != "":
		return e.Op.Sequence >= 1 && e.Op.Sequence <= t.head.Sequence
	case e.Op != nil:
		return e.Op.Revision >= 1 && e.Op.Revision <= t.latest[e.Op.File]
	case e.Revision != nil:
		return e.Revision.Number >= 1 && e.Revision.Number <= t.latest[e.Revision.File]
	}
	return false
}
