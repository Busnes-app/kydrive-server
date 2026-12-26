package vaulttest

import (
	"slices"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

// people adds the scenarios of a folder that people share with each other (vault.People): the same
// vault under another signature, which every client has to tell from a workspace's.
func (g *generator) people() error {
	w, err := newWorld(g.now, vault.People)
	if err != nil {
		return err
	}
	// Somebody was in it and left, so the folder has a new key.
	other, err := vaultclient.GenerateIdentity()
	if err != nil {
		return err
	}
	if err := w.admit("usr_other", other); err != nil {
		return err
	}
	if err := w.expel("usr_other"); err != nil {
		return err
	}
	e, err := w.change(w.tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: uuid.NewString(), Name: "Receipts"})
	if err != nil {
		return err
	}
	if err := w.push(e); err != nil {
		return err
	}
	head, served := w.headOf(w.entries), withSeen(w.honest(w.entries), w.noRecord())
	want := Want{Code: OK, Shown: &head, Recorded: &head, Stored: &State{MembershipPin: &w.membership, FeedPin: &head}, StoredSeenPinAtHead: true, Reduced: true, Appends: 1}
	g.add(Scenario{Name: "people/open-after-somebody-left", Spec: "docs/VAULT-INTEGRATION.md, People folders: a folder that people share opens for a member, with the key made when somebody left",
		Config: w.config(editorUser), Steps: g.open(served, want)})

	// The same change signed as a workspace's, which the witness takes too: it knows no kinds. The
	// folder is empty, as a file names the record it was written under and would be refused for that.
	secrets := w.secrets(managerUser)
	key, err := hybridsig.FromSeeds(secrets.ML, secrets.Ed)
	if err != nil {
		return err
	}
	mixed := *w
	mixed.records = slices.Clone(w.records)
	last := &mixed.records[len(mixed.records)-1]
	if *last, err = vault.Workspace.Sign(*last, key); err != nil {
		return err
	}
	mixed.membership = mixed.head()
	g.add(Scenario{Name: "people/record-signed-for-a-workspace", Spec: "docs/VAULT-INTEGRATION.md, People folders: every record is of the kind the founder signed",
		Config: w.config(editorUser), Steps: g.open(withSeen(mixed.honest(nil), w.noRecord()), refusal(Refused, nil))})
	return nil
}
