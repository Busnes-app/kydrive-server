package vault

import (
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// The feed log's encoding is a wire contract for every client (native apps re-implement or
// embed it): these vectors fix the anchors, each entry kind's record and full link hashes.
// Every value was computed independently in Python: SHA-256 of compact JSON with Go's field
// order, byte slices as standard base64, omitempty fields left out, and an anchor's record
// SHA-256(domain NUL membership NUL epoch).
func TestFeedLogVectors(t *testing.T) {
	membership := strings.Repeat("ab", 32)
	org, vaultID, file := "8f2c1a4e-5b6d-4e7f-8a9b-0c1d2e3f4a5b", "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d", "9e8d7c6b-5a4f-4e3d-8c2b-1a0f9e8d7c6b"
	head := Head{Log: membership, Sequence: 2, Hash: strings.Repeat("cd", 32)}
	doc := Document{Org: org, Vault: vaultID, File: file, Generation: 1, Head: head, Signer: "usr_a"}
	op := &Deletion{Document: doc, Action: Create, Nonce: strings.Repeat("01", 32), Kind: FileItem, Name: []byte("sealed"),
		Tag: strings.Repeat("ef", 32), Sequence: 1, Signature: []byte{1, 2, 3}}
	revision := &Revision{Document: doc, Number: 1, Digest: strings.Repeat("02", 32), Size: 10, Signature: []byte{4, 5}}
	restartDoc := doc
	restartDoc.File = vaultID
	restart := &FeedRestart{Document: restartDoc, From: Head{Log: FeedLog(membership, 0), Sequence: 3, Hash: strings.Repeat("03", 32)},
		Lost: Head{Log: FeedLog(membership, 0), Sequence: 5, Hash: strings.Repeat("04", 32)}, Epoch: 1, Signature: []byte{6}}

	for name, c := range map[string]struct{ got, want string }{
		"epoch 0 log":    {FeedLog(membership, 0), "b7abcf991cb4742e1320ee8761e04258c79609d4e0d808a9def847486b5cb5cc"},
		"epoch 1 log":    {FeedLog(membership, 1), "35df9fddccf636f03839fec271585f30d79fff621f5fa8495d452237c16824f7"},
		"op record":      {FeedEntry{Seq: 7, Op: op}.Record(), "4176217566f3fd4d6e5ad3edebc011768bff175b8ffb7fd8d9059d5fcb2a8cf9"},
		"version record": {FeedEntry{Seq: 8, Revision: revision}.Record(), "f0ec869d8676b5c8111cd4b82cf93ec16db1eb09ba90b25efcc26c9da31a306d"},
		"restart record": {FeedEntry{Seq: 9, Restart: restart}.Record(), "172668837661902be80cd210ed945926c06de01f1de9e8696506b68a296e5e05"},
	} {
		if c.got != c.want {
			t.Errorf("%s = %s, want %s", name, c.got, c.want)
		}
	}
	// The cursor is not part of the record.
	if (FeedEntry{Seq: 1, Op: op}).Record() != (FeedEntry{Seq: 2, Op: op}).Record() {
		t.Fatal("record depends on the server's cursor")
	}
	// A restart is link 2 of the next epoch; anything else extends the head.
	link, epoch := FeedLink(membership, 0, restart.From, FeedEntry{Restart: restart})
	if epoch != 1 || link.Sequence != 2 || link.Previous != FeedLog(membership, 1) || link.Hash() != "bbe365687360f0bd72df75e0069aac32f1fe285a57bcdfa0dfb38a47d8a70ffb" {
		t.Fatalf("restart link %+v in epoch %d", link, epoch)
	}
	link, epoch = FeedLink(membership, 1, restart.From, FeedEntry{Op: op})
	if epoch != 1 || link.Sequence != 4 || link.Previous != restart.From.Hash || link.Hash() != "2b9817ee908631375ec1da88f86ea8ad999f7336d8814d04306b62db147b5c88" {
		t.Fatalf("op link %+v in epoch %d", link, epoch)
	}
}

// A restart's signature covers every field, and its shape needs Lost past From in one log.
func TestFeedRestartSignature(t *testing.T) {
	key := must(hybridsig.Generate())
	membership := strings.Repeat("ab", 32)
	id := "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
	log := FeedLog(membership, 0)
	r := FeedRestart{Document: Document{Org: "8f2c1a4e-5b6d-4e7f-8a9b-0c1d2e3f4a5b", Vault: id, File: id, Generation: 1,
		Head: Head{Log: membership, Sequence: 1, Hash: membership}, Signer: "usr_a"},
		From: Head{Log: log, Sequence: 3, Hash: strings.Repeat("03", 32)}, Lost: Head{Log: log, Sequence: 5, Hash: strings.Repeat("04", 32)}, Epoch: 1}
	signed := must(r.Sign(key))
	if signed.Verify(key.Public()) != nil {
		t.Fatal("valid restart refused")
	}
	for name, change := range map[string]func(*FeedRestart){
		"from":        func(r *FeedRestart) { r.From.Sequence = 2 },
		"lost":        func(r *FeedRestart) { r.Lost.Hash = strings.Repeat("05", 32) },
		"vault":       func(r *FeedRestart) { r.File = "9e8d7c6b-5a4f-4e3d-8c2b-1a0f9e8d7c6b" },
		"lost before": func(r *FeedRestart) { r.Lost.Sequence = 3 },
		"other log":   func(r *FeedRestart) { r.Lost.Log = FeedLog(membership, 1) },
		"generation":  func(r *FeedRestart) { r.Generation = 2 },
		"epoch":       func(r *FeedRestart) { r.Epoch = 2 },
		"no epoch":    func(r *FeedRestart) { r.Epoch = 0 },
	} {
		bad := signed
		change(&bad)
		if bad.Verify(key.Public()) == nil {
			t.Errorf("%s changed and still verified", name)
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
