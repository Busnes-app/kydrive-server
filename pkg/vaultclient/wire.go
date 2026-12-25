package vaultclient

import "github.com/Busnes-app/kydrive-server/internal/vault"

type (
	Binding    = vault.Binding
	Checkpoint = vault.Checkpoint
	Deletion   = vault.Deletion
	FeedEntry  = vault.FeedEntry
	// Kind is what a vault is for (HistoryInput.Kind, Session.CreateVault).
	Kind    = vault.Kind
	Head    = vault.Head
	Receipt = vault.Receipt
	Record  = vault.Record
	// RecoveryRecord is one signed link of an account's recovery chain.
	RecoveryRecord = vault.RecoveryRecord
	Revision       = vault.Revision
	State          = vault.State
	TreeHead       = vault.TreeHead
	TreeItem       = vault.TreeItem
)

// The kinds of vaults.
const (
	Workspace = vault.Workspace
	People    = vault.People
)

// Tree statement actions and item kinds.
const (
	Create     = vault.Create
	Move       = vault.Move
	Trash      = vault.Trash
	Restore    = vault.Restore
	Purge      = vault.Purge
	FileItem   = vault.FileItem
	FolderItem = vault.FolderItem
)

const MaxDocumentBytes = vault.MaxDocumentBytes

func ValidID(id string) bool     { return vault.ID(id) }
func ValidUserID(id string) bool { return vault.ValidUserID(id) }
