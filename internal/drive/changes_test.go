package drive_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

type changeEnv struct {
	st       store.Store
	d        *drive.Store
	ctx      context.Context
	w, other string
	blobs    string
}

func newChangeEnv(t *testing.T) *changeEnv {
	t.Helper()
	st, w, blobs := fixture(t)
	e := &changeEnv{st: st, d: st.Drive(), ctx: context.Background(), w: w.ID, blobs: blobs}
	managers(t, e.d, w)
	other, err := e.d.CreateWorkspace(e.ctx, "admin", "Other", 100)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.d.Grant(e.ctx, "admin", other.ID, "team", "manager"); err != nil {
		t.Fatal(err)
	}
	e.other = other.ID
	return e
}

func (e *changeEnv) file(t *testing.T, name string) drive.File {
	t.Helper()
	f, err := e.d.Publish(e.ctx, "worker", drive.File{Workspace: e.w, Name: name}, blob(t, e.blobs, name), 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (e *changeEnv) folder(t *testing.T, workspace, user, name string) drive.Folder {
	t.Helper()
	f, err := e.d.AddFolder(e.ctx, user, workspace, "", name)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func lastChange(t *testing.T, d *drive.Store) int64 {
	t.Helper()
	n, err := drive.QueryInt(context.Background(), d, `SELECT COALESCE(MAX(seq),0) FROM drive_changes`)
	if err != nil {
		t.Fatal(err)
	}
	return int64(n)
}

func row(workspace, kind, item string) string { return workspace + " " + kind + " " + item }

// A mutator case sets up, then returns the mutation, which returns the rows it must write.
type mutatorCase struct {
	name string // Store method, optionally followed by "/variant"
	act  func(t *testing.T, e *changeEnv) func() ([]string, error)
}

var mutators = []mutatorCase{
	{"Publish", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		return func() ([]string, error) {
			f, err := e.d.Publish(e.ctx, "worker", drive.File{Workspace: e.w, Name: "a.txt"}, blob(t, e.blobs, "a"), 0)
			return []string{row(e.w, "file", f.ID)}, err
		}
	}},
	{"Publish/version", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		f := e.file(t, "a.txt")
		return func() ([]string, error) {
			_, err := e.d.Publish(e.ctx, "worker", f, blob(t, e.blobs, "b"), 1)
			return []string{row(e.w, "file", f.ID)}, err
		}
	}},
	{"RestoreVersion", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		f := e.file(t, "a.txt")
		if _, err := e.d.Publish(e.ctx, "worker", f, blob(t, e.blobs, "b"), 1); err != nil {
			t.Fatal(err)
		}
		return func() ([]string, error) {
			_, err := e.d.RestoreVersion(e.ctx, "worker", f.ID, 1, 2)
			return []string{row(e.w, "file", f.ID)}, err
		}
	}},
	{"CopyFile", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		f := e.file(t, "a.txt")
		return func() ([]string, error) {
			c, err := e.d.CopyFile(e.ctx, "worker", f.ID, drive.Location{Workspace: e.other, Name: "a.txt"})
			return []string{row(e.other, "file", c.ID)}, err
		}
	}},
	{"GuestUpload", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		in := e.folder(t, e.w, "worker", "Inbox")
		_, token, err := e.d.CreateGuestLink(e.ctx, "worker", "folder", in.ID, inDays(1), "", true, week)
		if err != nil {
			t.Fatal(err)
		}
		return func() ([]string, error) {
			f, err := e.d.GuestUpload(e.ctx, token, "", "x.txt", blob(t, e.blobs, "x"))
			return []string{row(e.w, "file", f.ID)}, err
		}
	}},
	{"CompleteUpload", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		staging := t.TempDir()
		u := startUpload(t, e.d, "worker", drive.UploadSession{Workspace: e.w, Name: "big.bin", Size: 3})
		if _, err := appendChunk(e.d, staging, "worker", u.ID, 0, "abc"); err != nil {
			t.Fatal(err)
		}
		return func() ([]string, error) {
			f, err := e.d.CompleteUpload(e.ctx, objects.DirTree(staging), objects.Dir(e.blobs), "worker", u.ID)
			return []string{row(e.w, "file", f.ID)}, err
		}
	}},
	{"TicketUpload", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		staging := t.TempDir()
		home, err := e.d.EnsurePersonalWorkspace(e.ctx, "worker")
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := e.d.IssueTicket(drive.WithPeer(e.ctx, livePeer), "worker", "mail.pdf", 3, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		tk, err := e.d.Ticket(e.ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		return func() ([]string, error) {
			_, f, _, err := e.d.TicketUpload(drive.WithPeer(e.ctx, livePeer), objects.DirTree(staging), objects.Dir(e.blobs), tk, 0, 3, strings.NewReader("abc"))
			if err != nil {
				return nil, err
			}
			return []string{row(home, "folder", f.Parent), row(home, "file", f.ID)}, nil
		}
	}},
	{"AddFolder", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		return func() ([]string, error) {
			f, err := e.d.AddFolder(e.ctx, "worker", e.w, "", "Docs")
			return []string{row(e.w, "folder", f.ID)}, err
		}
	}},
	{"MoveFile", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		f := e.file(t, "a.txt")
		return func() ([]string, error) {
			_, err := e.d.MoveFile(e.ctx, "worker", f.ID, 1, drive.Location{Workspace: e.w, Name: "b.txt"})
			return []string{row(e.w, "file", f.ID)}, err
		}
	}},
	{"MoveFile/cross-workspace", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		f := e.file(t, "a.txt")
		return func() ([]string, error) {
			_, err := e.d.MoveFile(e.ctx, "worker", f.ID, 1, drive.Location{Workspace: e.other, Name: "a.txt"})
			return []string{row(e.w, "file", f.ID), row(e.other, "file", f.ID)}, err
		}
	}},
	{"MoveFolder", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		f := e.folder(t, e.w, "worker", "Docs")
		return func() ([]string, error) {
			_, err := e.d.MoveFolder(e.ctx, "worker", f.ID, "", "Papers")
			return []string{row(e.w, "folder", f.ID)}, err
		}
	}},
	{"SetTrash", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		f := e.file(t, "a.txt")
		return func() ([]string, error) {
			return []string{row(e.w, "file", f.ID)}, e.d.SetTrash(e.ctx, "worker", f.ID, 1, true)
		}
	}},
	{"SetTrash/restore", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		f := e.file(t, "a.txt")
		if err := e.d.SetTrash(e.ctx, "worker", f.ID, 1, true); err != nil {
			t.Fatal(err)
		}
		return func() ([]string, error) {
			return []string{row(e.w, "file", f.ID)}, e.d.SetTrash(e.ctx, "worker", f.ID, 1, false)
		}
	}},
	{"SetFolderTrash", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		f := e.folder(t, e.w, "worker", "Docs")
		if _, err := e.d.Publish(e.ctx, "worker", drive.File{Workspace: e.w, Parent: f.ID, Name: "in.txt"}, blob(t, e.blobs, "in"), 0); err != nil {
			t.Fatal(err)
		}
		return func() ([]string, error) {
			return []string{row(e.w, "folder", f.ID)}, e.d.SetFolderTrash(e.ctx, "worker", f.ID, true)
		}
	}},
	{"SetFolderTrashSince", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		f := e.folder(t, e.w, "worker", "Docs")
		return func() ([]string, error) {
			return []string{row(e.w, "folder", f.ID)}, e.d.SetFolderTrashSince(e.ctx, "worker", f.ID, true, 1<<40)
		}
	}},
	{"SetFolderTrash/restore", func(t *testing.T, e *changeEnv) func() ([]string, error) {
		f := e.folder(t, e.w, "worker", "Docs")
		if err := e.d.SetFolderTrash(e.ctx, "worker", f.ID, true); err != nil {
			t.Fatal(err)
		}
		return func() ([]string, error) {
			return []string{row(e.w, "folder", f.ID)}, e.d.SetFolderTrash(e.ctx, "worker", f.ID, false)
		}
	}},
}

// noChange lists every exported Store method that writes no change row, and why. A new method
// fails TestEveryMutatorWritesAChange until it is classified here or added to mutators.
var noChange = map[string]string{
	"LoginTokens":                "read",
	"SetLoginTokens":             "a sign-in's KyIdentity tokens are not items",
	"RefreshLoginTokens":         "a sign-in's KyIdentity tokens are not items",
	"FirstPaymentsRead":          "read",
	"RecordFirstPayment":         "the org registry is not items",
	"RecordFirstPayments":        "the org registry is not items",
	"PublicSharing":              "read",
	"CreatePublicLink":           "public links hold ciphertext copies, never items",
	"PublicLinks":                "read",
	"PublicLinkUpload":           "read",
	"AppendPublicLink":           "stages a public link's ciphertext",
	"CompletePublicLink":         "public links hold ciphertext copies, never items",
	"RevokePublicLink":           "public links are not items",
	"AcknowledgeStrike":          "strikes are not items",
	"PublicLinkInfo":             "read",
	"OpenPublicLink":             "download counters only",
	"StaffPublicLink":            "read",
	"StaffPublicLinks":           "read",
	"Strikes":                    "read",
	"TakeDown":                   "public links are not items",
	"RecordStrike":               "public links, strikes and the account; never items",
	"RestoreStrike":              "public links and strikes are not items",
	"SweepPublicLinks":           "public links and staging only",
	"SetAdmission":               "completion limits, set before serving",
	"SetClock":                   "test clock hook, set before serving",
	"SetAfterRedeemHook":         "test hook, set before redeeming",
	"SetPauseHook":               "test hook, set before the call it pauses",
	"SetVaultMeter":              "vault metadata limits, set before serving",
	"ServiceTokens":              "read",
	"RenewServiceToken":          "credential",
	"RevokeSessionGrants":        "credential revocation on sign-out",
	"RevokeSSOSIDGrants":         "credential revocation on SSO back-channel logout",
	"RevokeSSOSubjectGrants":     "credential revocation on SSO subject back-channel logout",
	"RevokeLinkedDevices":        "credential revocation on a sign-out everywhere",
	"ReconcileLogoutFences":      "credential revocation from durable logout fences",
	"ConfigureCells":             "validated deployment serving state, not drive items",
	"ObjectPrefix":               "read; internal storage routing",
	"OrgHomeRegion":              "read",
	"SetObjectStorage":           "process-local cleanup adapter",
	"RecordPendingWrite":         "platform storage bookkeeping, no drive items",
	"ClearPendingWrite":          "platform storage bookkeeping, no drive items",
	"ReconcileWrites":            "platform storage bookkeeping, no drive items",
	"FenceWrites":                "request context only; writes nothing",
	"StoragePrefixes":            "read; internal maintenance registry",
	"ExportPrincipal":            "read",
	"PersonalExport":             "read; never creates a workspace",
	"AppendUpload":               "stages bytes; the item appears on CompleteUpload",
	"ApplyRetention":             "purges trashed items and old versions only (Decision 4)",
	"ActivePrincipal":            "read",
	"KeysFor":                    "read",
	"UserKeys":                   "read",
	"Multi":                      "read",
	"LocalOrg":                   "read",
	"OrgGroups":                  "read",
	"OrgSelectable":              "read",
	"Staff":                      "read",
	"StaffRead":                  "audit only",
	"UserOrg":                    "read",
	"OrgActive":                  "read",
	"OrgStanding":                "read",
	"Standing":                   "read",
	"OrgsSince":                  "read",
	"SuiteFeedCursor":            "directory cursor only",
	"StageSuiteFeed":             "directory staging only",
	"ReconcileSuiteFeed":         "same workspace and membership changes as ReconcileSuiteGroups",
	"ActiveOrgs":                 "the org registry is not items",
	"BeginReports":               "storage reports are not items",
	"ApplyReports":               "storage grants are not items",
	"StaleReports":               "read",
	"AdvanceReportSeqs":          "storage reports are not items",
	"AdvanceRestoredReports":     "storage reports are not items",
	"AdvanceReportSeq":           "storage reports are not items",
	"PurgeOrgs":                  "a deleted org's workspaces and change logs go whole; nobody is served",
	"EraseMembers":               "the member's My files and its change log go; items handed on write their changes (handOn)",
	"OrgPurgeStatus":             "reads only",
	"MemberErasureStatus":        "reads only",
	"HideErasureBlobs":           "hides erased members' blobs and dates the erasure; no item changes",
	"RecordOrphanSweep":          "records a sweep mark and dates erasures; no item changes",
	"ApplyOrgs":                  "the org registry is not items",
	"ApplyOrgPage":               "the org registry is not items",
	"RestoreReplay":              "read",
	"UnreadAccounts":             "read",
	"OrgHolds":                   "read",
	"OrgsRead":                   "read",
	"HoldOrg":                    "a hold on the org is not items",
	"ReleaseOrgs":                "a hold on the org is not items",
	"ApproveLink":                "device credential bookkeeping",
	"ApprovePhone":               "device credential bookkeeping",
	"Authorize":                  "read",
	"AuthorizeItem":              "read",
	"AuthorizeSharedManager":     "read",
	"CancelUpload":               "staging only",
	"Changes":                    "read",
	"Children":                   "read",
	"CreateGuestLink":            "links never change items (Decision 4)",
	"CreateServiceToken":         "credential",
	"CreateWorkspace":            "workspace lists carry access (Decision 1)",
	"DeleteWorkspace":            "an empty one takes its change log with it; a recoverable one only takes access away",
	"DeletedWorkspaces":          "read",
	"DeviceAuth":                 "credential check",
	"DeviceUser":                 "credential check",
	"Devices":                    "read",
	"EnsurePersonalWorkspace":    "workspace lists carry access (Decision 1)",
	"Events":                     "read",
	"ExpireUploads":              "staging only",
	"File":                       "read",
	"Files":                      "read",
	"FolderChildren":             "read",
	"FolderPath":                 "read",
	"Folders":                    "read",
	"Grant":                      "grants change access, not items (Decision 1)",
	"Grants":                     "read",
	"GuestFile":                  "read",
	"GuestLinks":                 "read",
	"GuestView":                  "read",
	"Lookup":                     "read",
	"People":                     "read",
	"PruneChanges":               "the change log itself",
	"PruneAudit":                 "audit records and events only; never items",
	"DropGoneKeys":               "account keys nobody needs any more; no workspace's files change",
	"PruneDevices":               "device credential bookkeeping",
	"PurgeFile":                  "trashed items only (Decision 4)",
	"PurgeFolder":                "trashed items only (Decision 4)",
	"PurgeDeletedWorkspaces":     "the whole workspace and its change log go; access was already gone",
	"PurgeVersion":               "non-current versions only; current state is unchanged",
	"Quota":                      "workspace setting",
	"PausedAccounts":             "read only",
	"ReconcileSuiteGroups":       "workspaces, grants and memberships only; never items (archive is DeleteWorkspace's recoverable path)",
	"RedeemLink":                 "device credential bookkeeping",
	"RedeemPhone":                "device credential bookkeeping",
	"RenewablePhone":             "device credential bookkeeping",
	"SignInPhone":                "device credential bookkeeping",
	"ClaimPhoneBinding":          "device credential bookkeeping",
	"RenameWorkspace":            "workspace setting",
	"RestoreWorkspace":           "workspace lists carry access (Decision 1); the feed resumes from its kept rows",
	"RevokeDevice":               "device credential bookkeeping",
	"WipeRevokedDevice":          "device credential bookkeeping",
	"PendingWipes":               "read",
	"RevokeLink":                 "links never change items (Decision 4)",
	"RevokeServiceToken":         "credential",
	"RevokeUserCredentials":      "credential",
	"RequireSignInAgain":         "credential",
	"EndUserAccess":              "credential",
	"AccessRead":                 "credential",
	"AccessConfirmed":            "credential",
	"Unread":                     "read in a transaction",
	"DropOldWipes":               "credential",
	"EraseUserAccess":            "credential",
	"KeepRemoval":                "account bookkeeping",
	"ForgetRemoval":              "account bookkeeping",
	"Removal":                    "read",
	"KeepFinalWipes":             "credential",
	"EndDeletedUser":             "credential",
	"SealLegacyBlobs":            "same bytes under a new blob ID; digest and revision unchanged",
	"UpgradeBlobs":               "same bytes and blob ID, new sealing format",
	"ServiceToken":               "read",
	"SetEditorsShare":            "workspace setting",
	"SetRetention":               "workspace setting",
	"Share":                      "shares only add access inside a readable workspace (Decision 1)",
	"SharedWithMe":               "read",
	"Snapshot":                   "read",
	"Shares":                     "read",
	"StartUpload":                "staging only",
	"IssueTicket":                "a ticket only",
	"Ticket":                     "read",
	"ExpireTickets":              "tickets only",
	"PeerSetting":                "read",
	"SetPeerSetting":             "user setting",
	"PeerFree":                   "read",
	"UnlinkDevice":               "device credential bookkeeping",
	"Unshare":                    "shares only add access inside a readable workspace (Decision 1)",
	"SweepOrphans":               "unreferenced blobs only",
	"Upload":                     "read",
	"Versions":                   "read",
	"Workspaces":                 "read",
	"ExportUntil":                "read",
	"VaultKeyPrints":             "read",
	"CheckVaultAccess":           "read",
	"CommitVaultRecord":          "the separate vault membership log",
	"ReplayVault":                "the separate vault membership log",
	"GiveVaultKeys":              "public vault keys only",
	"EnrollVaultKey":             "vault identity",
	"VaultRecords":               "read",
	"WriteVaultVersion":          "separate vault version catalogue",
	"ReadVaultVersion":           "read",
	"ReadReleasedVersion":        "read; ends a release that lost a condition",
	"UserVaultRelease":           "read; ends a release that lost a condition",
	"OtherVaultRelease":          "read",
	"StaffVaultReleases":         "read",
	"VaultReleaseSubject":        "read",
	"OpenVaultRelease":           "releases are not items",
	"RevokeVaultRelease":         "releases are not items",
	"DirectoryEndsRelease":       "releases are not items",
	"SweepVaultReleases":         "releases are not items",
	"BindVaultEditor":            "vault room catalogue",
	"VaultEditorBinding":         "read",
	"BindVaultWorkspace":         "vault metadata; the empty workspace has no change to record",
	"VaultWorkspaceMembers":      "read",
	"WorkspaceVault":             "read",
	"IsPersonalVault":            "read",
	"PersonalVaultUploadAllowed": "read",
	"CheckVaultRelay":            "read",
	"ReserveVaultHistory":        "vault room catalogue",
	"UnmeasuredVaultRooms":       "read",
	"RecordVaultHistory":         "vault room catalogue",
	"RetiredVaultRooms":          "read",
	"VaultRoomsRemoved":          "vault room catalogue",
	"ReadVaultCheckpoint":        "read",
	"WriteVaultCheckpoint":       "separate vault checkpoint catalogue",
	"VaultUserKey":               "read",
	"StartVaultUpload":           "separate vault upload sessions",
	"VaultUploadStatus":          "read",
	"AppendVaultUpload":          "separate vault upload sessions",
	"CompleteVaultUpload":        "separate vault version catalogue",
	"CancelVaultUpload":          "separate vault upload sessions",
	"ApplyVaultOp":               "separate vault catalogue; the vault's own signed feed carries it",
	"VaultDeletions":             "read",
	"VaultFeed":                  "read",
	"VaultFeedLinks":             "read",
	"ConfirmVaultFeed":           "separate vault catalogue; lifts the restore fence only",
	"RestartVaultFeed":           "separate vault catalogue; the vault's own signed feed carries it",
	"CancelVaultIntent":          "separate vault catalogue; records a write intent's outcome only",
	"PruneVaultIntents":          "write intent bookkeeping",
	"VaultTree":                  "read",
	"ApplyVaultRetention":        "separate vault catalogue",
	"PurgeUnplaced":              "separate vault catalogue",
	"VaultWitnessLog":            "read",
	"TakeVaultTurn":              "separate vault catalogue",
	"EndVaultTurn":               "separate vault catalogue",
	"VaultPurged":                "read",
	"VaultNotices":               "read",
	"FencedVaultFeeds":           "read",
	"PendingVaultRestartReports": "report outbox only",
	"VaultRestartReportBacklog":  "read",
	"CheckVaultFeeds":            "read (the divergence self-check)",
	"RecordVaultSelfCheck":       "self-check record only",
	"LoadVaultNotices":           "operator restore notices; no file or folder changes",
	"SettleVaultRestartReport":   "report outbox only",
	"CommitVaultRecovery":        "vault identity",
	"ResealVaultRecovery":        "vault identity",
	"MakePeopleFolder":           "separate vault membership catalogue",
	"PeopleFolders":              "read",
	"PeopleFolderMembers":        "read",
	"RenamePeopleFolder":         "separate vault catalogue; a people folder has no workspace",
	"LeavePeopleFolder":          "separate vault catalogue; a people folder has no workspace",
	"SetPeopleFolderDeleted":     "separate vault catalogue; a people folder has no workspace",
	"PurgePeopleFolders":         "separate vault catalogue; a people folder has no workspace",
	"VaultRecoveryCopy":          "read",
	"VaultRecoveryHistory":       "read",
}

func TestEveryMutatorWritesAChange(t *testing.T) {
	t.Parallel()
	covered := map[string]bool{}
	for _, c := range mutators {
		covered[strings.Split(c.name, "/")[0]] = true
		t.Run(c.name, func(t *testing.T) {
			e := newChangeEnv(t)
			mutate := c.act(t, e)
			mark := lastChange(t, e.d)
			want, err := mutate()
			if err != nil {
				t.Fatal(err)
			}
			got, err := drive.ChangesAfter(e.ctx, e.d, mark)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("rows %q, want %q", got, want)
			}
		})
	}
	store := reflect.TypeFor[*drive.Store]()
	for i := range store.NumMethod() {
		name := store.Method(i).Name
		if _, ok := noChange[name]; covered[name] == ok {
			t.Errorf("%s: classify it in exactly one of mutators and noChange", name)
		}
	}
}

// The change row commits with its mutation or not at all.
func TestRolledBackMutationLeavesNoChange(t *testing.T) {
	t.Parallel()
	e := newChangeEnv(t)
	if err := drive.ExecSQL(e.ctx, e.d, drive.RefuseSQL(e.d, "fail_events", "INSERT", "drive_events", "boom")); err != nil {
		t.Fatal(err)
	}
	mark := lastChange(t, e.d)
	if _, err := e.d.Publish(e.ctx, "worker", drive.File{Workspace: e.w, Name: "a.txt"}, blob(t, e.blobs, "a"), 0); err == nil {
		t.Fatal("publish succeeded without its event")
	}
	if got, err := drive.ChangesAfter(e.ctx, e.d, mark); err != nil || len(got) != 0 {
		t.Fatalf("rolled-back rows %q %v", got, err)
	}
}

func TestChangeSeqIncreasesAcrossConcurrentMutations(t *testing.T) {
	t.Parallel()
	e := newChangeEnv(t)
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		v := blob(t, e.blobs, fmt.Sprint(i))
		wg.Go(func() {
			_, err := e.d.Publish(e.ctx, "worker", drive.File{Workspace: e.w, Name: fmt.Sprintf("%d.txt", i)}, v, 0)
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if testdb.Postgres() {
		return // no insertion order to compare; TestChangeCursorMissesNoConcurrentCommit covers it
	}
	seqs, err := drive.ChangeSeqs(e.ctx, e.d)
	if err != nil || len(seqs) != n {
		t.Fatalf("seqs %v %v", seqs, err)
	}
	for i := 1; i < n; i++ {
		if seqs[i] <= seqs[i-1] {
			t.Fatalf("seq not strictly increasing in commit order: %v", seqs)
		}
	}
}

// A cursor read while mutations commit never passes a row that commits after the read.
func TestChangeCursorMissesNoConcurrentCommit(t *testing.T) {
	t.Parallel()
	e := newChangeEnv(t)
	_, cursor, _, err := e.d.Changes(e.ctx, "worker", e.w, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	read := func() error {
		for {
			cs, next, more, err := e.d.Changes(e.ctx, "worker", e.w, cursor, 50)
			if err != nil {
				return err
			}
			for _, c := range cs {
				seen[c.ID] = true
			}
			if cursor = next; !more {
				return nil
			}
		}
	}
	const n = 40
	ids := make(chan string, n)
	var wg sync.WaitGroup
	for i := range n {
		v := blob(t, e.blobs, fmt.Sprint(i))
		wg.Go(func() {
			f, err := e.d.Publish(e.ctx, "worker", drive.File{Workspace: e.w, Name: fmt.Sprintf("%d.txt", i)}, v, 0)
			if err != nil {
				t.Error(err)
			}
			ids <- f.ID
		})
	}
	reading := make(chan error)
	go func() {
		for len(ids) < n {
			if err := read(); err != nil {
				reading <- err
				return
			}
		}
		reading <- nil
	}()
	wg.Wait()
	if err := <-reading; err != nil {
		t.Fatal(err)
	}
	if err := read(); err != nil {
		t.Fatal(err)
	}
	close(ids)
	for id := range ids {
		if !seen[id] {
			t.Fatalf("cursor passed file %s's change", id)
		}
	}
}

// On PostgreSQL a change row takes its seq only once the workspace's earlier change rows have
// committed, so a cursor read in between cannot pass one. Another workspace's row goes ahead.
func TestChangeRowsCommitInSeqOrder(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("SQLite has one writer")
	}
	e := newChangeEnv(t)
	db := drive.DB(e.d)
	insert := `INSERT INTO drive_changes(workspace,kind,item,created,org_id) SELECT id,'file',?,0,org_id FROM drive_workspaces WHERE id=? RETURNING seq`
	a, err := db.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Rollback()
	var seqA, seqC int64
	if err = a.QueryRowContext(e.ctx, insert, "a", e.w).Scan(&seqA); err != nil {
		t.Fatal(err)
	}
	b := make(chan int64, 1)
	go func() {
		var seq int64
		if err := db.QueryRowContext(e.ctx, insert, "b", e.w).Scan(&seq); err != nil {
			t.Error(err)
		}
		b <- seq
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		// The waiter on this workspace's key only: pg_locks is the whole server's, and other
		// packages' tests take advisory locks too. A bigint key is classid (high) and objid (low).
		waiting, err := drive.QueryInt(e.ctx, e.d, `SELECT COUNT(*) FROM pg_locks, (SELECT hashtextextended('kydrive changes '||?,0) AS k) q WHERE locktype='advisory' AND NOT granted AND objsubid=1 AND classid::bigint=((q.k>>32)&4294967295) AND objid::bigint=(q.k&4294967295)`, e.w)
		if err != nil {
			t.Fatal(err)
		}
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a second change row in the workspace did not wait for the first")
		}
	}
	if err = db.QueryRowContext(e.ctx, insert, "c", e.other).Scan(&seqC); err != nil {
		t.Fatal(err)
	}
	if err = a.Commit(); err != nil {
		t.Fatal(err)
	}
	if seqB := <-b; seqA >= seqC || seqC >= seqB {
		t.Fatalf("seqs a %d, c %d, b %d: b took its seq before a committed", seqA, seqC, seqB)
	}
}

// On PostgreSQL, Changes and Snapshot run in REPEATABLE READ READ ONLY (readTransaction).
// With two overlapping writers on the same workspace, drive_changes_in_order serializes
// seq assignment through commit, so a reader polling between their commits advances only
// to the first commit's seq and receives the second commit on the next poll without skipping.
func TestReadTransactionCursorNeverSkipsOverlappingWriters(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL REPEATABLE READ READ ONLY cursor test")
	}
	e := newChangeEnv(t)
	f1, err := e.d.Publish(e.ctx, "worker", drive.File{Workspace: e.w, Name: "overlap-1.txt"}, blob(t, e.blobs, "one"), 0)
	if err != nil {
		t.Fatal(err)
	}
	f2, err := e.d.Publish(e.ctx, "worker", drive.File{Workspace: e.w, Name: "overlap-2.txt"}, blob(t, e.blobs, "two"), 0)
	if err != nil {
		t.Fatal(err)
	}
	_, cursor, more, err := e.d.Changes(e.ctx, "worker", e.w, 0, 100)
	if err != nil || more || cursor == 0 {
		t.Fatalf("baseline Changes: cursor=%d more=%v err=%v", cursor, more, err)
	}

	db := drive.DB(e.d)
	trashSQL := `UPDATE drive_files SET trashed=true WHERE id=? AND workspace=?`
	insertSQL := `INSERT INTO drive_changes(workspace,kind,item,created,org_id) SELECT id,'file',?,0,org_id FROM drive_workspaces WHERE id=? RETURNING seq`

	// Writer A modifies f1 and takes seqA under workspace e.w's advisory lock,
	// then holds its transaction open while Writer B overlaps on the same workspace.
	txA, err := db.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer txA.Rollback()
	if _, err := txA.ExecContext(e.ctx, trashSQL, f1.ID, e.w); err != nil {
		t.Fatal(err)
	}
	var seqA int64
	if err := txA.QueryRowContext(e.ctx, insertSQL, f1.ID, e.w).Scan(&seqA); err != nil {
		t.Fatal(err)
	}

	// Writer B modifies f2 and attempts its drive_changes insert; drive_changes_in_order
	// must block B until A commits, then B holds its transaction open at allowBCommit so
	// the reader can poll strictly between A's commit and B's commit.
	seqBCh := make(chan int64, 1)
	allowBCommit := make(chan struct{})
	bDone := make(chan error, 1)
	go func() {
		txB, err := db.BeginTx(e.ctx, nil)
		if err != nil {
			bDone <- err
			return
		}
		defer txB.Rollback()
		if _, err := txB.ExecContext(e.ctx, trashSQL, f2.ID, e.w); err != nil {
			bDone <- err
			return
		}
		var seqB int64
		if err := txB.QueryRowContext(e.ctx, insertSQL, f2.ID, e.w).Scan(&seqB); err != nil {
			bDone <- err
			return
		}
		seqBCh <- seqB
		<-allowBCommit
		bDone <- txB.Commit()
	}()
	bWaited := false
	defer func() {
		select {
		case <-allowBCommit:
		default:
			close(allowBCommit)
		}
		if !bWaited {
			<-bDone
		}
	}()

	// Wait until Writer B is blocked on workspace e.w's advisory lock.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		waiting, err := drive.QueryInt(e.ctx, e.d, `SELECT COUNT(*) FROM pg_locks, (SELECT hashtextextended('kydrive changes '||?,0) AS k) q WHERE locktype='advisory' AND NOT granted AND objsubid=1 AND classid::bigint=((q.k>>32)&4294967295) AND objid::bigint=(q.k&4294967295)`, e.w)
		if err != nil {
			t.Fatal(err)
		}
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("writer B did not block on workspace advisory lock while writer A was uncommitted")
		}
	}

	// Poll 1 (neither A nor B committed): Changes and Snapshot stay at baseline cursor.
	cs1, next1, more1, err := e.d.Changes(e.ctx, "worker", e.w, cursor, 100)
	if err != nil || len(cs1) != 0 || next1 != cursor || more1 {
		t.Fatalf("poll before A commit: cs=%+v next=%d more=%v err=%v (want empty at %d)", cs1, next1, more1, err, cursor)
	}
	_, snapFiles1, snapHead1, _, err := e.d.Snapshot(e.ctx, "worker", e.w, "", 100)
	if err != nil || snapHead1 != cursor || len(snapFiles1) != 2 {
		t.Fatalf("snapshot before A commit: head=%d files=%d err=%v (want head=%d files=2)", snapHead1, len(snapFiles1), err, cursor)
	}

	// Commit A. Writer B unblocks, takes seqB > seqA, and pauses before committing.
	if err := txA.Commit(); err != nil {
		t.Fatal(err)
	}
	var seqB int64
	select {
	case seqB = <-seqBCh:
	case err := <-bDone:
		bWaited = true
		t.Fatalf("writer B exited before taking seqB: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for writer B to acquire seqB after A committed")
	}
	if seqB <= seqA {
		t.Fatalf("seqB=%d <= seqA=%d: writer B must take a strictly higher seq after A commits", seqB, seqA)
	}

	// Poll 2 (strictly between A's commit and B's commit): reader sees A (seqA) only,
	// advances cursor to seqA, and Snapshot reports head=seqA with f2 still live.
	cs2, next2, more2, err := e.d.Changes(e.ctx, "worker", e.w, next1, 100)
	if err != nil || more2 || next2 != seqA || len(cs2) != 1 || cs2[0].ID != f1.ID || !cs2[0].Removed {
		t.Fatalf("poll between commits: cs=%+v next=%d more=%v err=%v (want only removed %s at seq %d)", cs2, next2, more2, err, f1.ID, seqA)
	}
	_, snapFiles2, snapHead2, _, err := e.d.Snapshot(e.ctx, "worker", e.w, "", 100)
	if err != nil || snapHead2 != seqA || len(snapFiles2) != 1 || snapFiles2[0].ID != f2.ID {
		t.Fatalf("snapshot between commits: head=%d files=%+v err=%v (want head=%d with only %s live)", snapHead2, snapFiles2, err, seqA, f2.ID)
	}

	// Commit B, then poll from both the Changes cursor and the Snapshot head.
	close(allowBCommit)
	bWaited = true
	if err := <-bDone; err != nil {
		t.Fatalf("writer B commit: %v", err)
	}
	cs3, next3, more3, err := e.d.Changes(e.ctx, "worker", e.w, next2, 100)
	if err != nil || more3 || next3 != seqB || len(cs3) != 1 || cs3[0].ID != f2.ID || !cs3[0].Removed {
		t.Fatalf("poll after B commit: cs=%+v next=%d more=%v err=%v (want only removed %s at seq %d)", cs3, next3, more3, err, f2.ID, seqB)
	}
	csSnap, nextSnap, moreSnap, err := e.d.Changes(e.ctx, "worker", e.w, snapHead2, 100)
	if err != nil || moreSnap || nextSnap != seqB || len(csSnap) != 1 || csSnap[0].ID != f2.ID || !csSnap[0].Removed {
		t.Fatalf("changes after mid-commit snapshot: cs=%+v next=%d more=%v err=%v (want only removed %s at seq %d)", csSnap, nextSnap, moreSnap, err, f2.ID, seqB)
	}
}

// Store transactions on PostgreSQL are serializable, the guarantee SQLite's one writer gives.
func TestTransactionsAreSerializable(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("SQLite has one writer")
	}
	e := newChangeEnv(t)
	if level, err := drive.TxIsolation(e.ctx, e.d); err != nil || level != "serializable" {
		t.Fatalf("isolation %q, %v", level, err)
	}
}

// Pruning drops old rows but keeps each workspace's newest, so an idle workspace's cursor lives.
func TestPruneChangesKeepsNewestPerWorkspace(t *testing.T) {
	t.Parallel()
	e := newChangeEnv(t)
	a := e.file(t, "a.txt")
	b := e.file(t, "b.txt")
	idle := e.folder(t, e.other, "worker", "Idle")
	if err := drive.ExecSQL(e.ctx, e.d, `UPDATE drive_changes SET created=0`); err != nil {
		t.Fatal(err)
	}
	fresh := e.file(t, "fresh.txt")
	if err := e.d.PruneChanges(e.ctx, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := drive.ChangesAfter(e.ctx, e.d, 0)
	want := []string{row(e.other, "folder", idle.ID), row(e.w, "file", fresh.ID)}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("after prune %q %v, want %q (dropped %s, %s)", got, err, want, a.ID, b.ID)
	}
}

func changes(t *testing.T, e *changeEnv, workspace string, after int64) ([]drive.Change, int64) {
	t.Helper()
	cs, next, more, err := e.d.Changes(e.ctx, "worker", workspace, after, 1000)
	if err != nil || more {
		t.Fatalf("changes after %d: more=%v %v", after, more, err)
	}
	return cs, next
}

// Each changed item comes back once, as it is now.
func TestChangesReturnCurrentState(t *testing.T) {
	t.Parallel()
	e := newChangeEnv(t)
	f := e.file(t, "a.txt")
	f, err := e.d.Publish(e.ctx, "worker", f, blob(t, e.blobs, "two"), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.d.MoveFile(e.ctx, "worker", f.ID, 2, drive.Location{Workspace: e.w, Name: "b.txt"}); err != nil {
		t.Fatal(err)
	}
	dir := e.folder(t, e.w, "worker", "Docs")
	cs, next := changes(t, e, e.w, 0)
	if len(cs) != 2 || cs[0].Kind != "file" || cs[0].File == nil || cs[0].File.Name != "b.txt" || cs[0].File.Revision != 2 || cs[1].Folder == nil || cs[1].Folder.Name != "Docs" {
		t.Fatalf("changes %+v", cs)
	}
	if again, n := changes(t, e, e.w, next); len(again) != 0 || n != next {
		t.Fatalf("after next %+v %d", again, n)
	}

	// A file moved out is removed here and live there; a restored folder is live again.
	if _, err = e.d.MoveFile(e.ctx, "worker", f.ID, 2, drive.Location{Workspace: e.other, Name: "b.txt"}); err != nil {
		t.Fatal(err)
	}
	if err = e.d.SetFolderTrash(e.ctx, "worker", dir.ID, true); err != nil {
		t.Fatal(err)
	}
	cs, next = changes(t, e, e.w, next)
	if len(cs) != 2 || !cs[0].Removed || cs[0].ID != f.ID || cs[0].File != nil || !cs[1].Removed || cs[1].ID != dir.ID {
		t.Fatalf("removals %+v", cs)
	}
	if there, _ := changes(t, e, e.other, 0); len(there) != 1 || there[0].File == nil || there[0].File.Workspace != e.other {
		t.Fatalf("destination %+v", there)
	}
	if err = e.d.SetFolderTrash(e.ctx, "worker", dir.ID, false); err != nil {
		t.Fatal(err)
	}
	if cs, _ = changes(t, e, e.w, next); len(cs) != 1 || cs[0].Removed || cs[0].Folder == nil || cs[0].Folder.Name != "Docs" {
		t.Fatalf("restore %+v", cs)
	}
}

func TestChangesPage(t *testing.T) {
	t.Parallel()
	e := newChangeEnv(t)
	for i := range 3 {
		e.file(t, fmt.Sprintf("%d.txt", i))
	}
	cs, next, more, err := e.d.Changes(e.ctx, "worker", e.w, 0, 2)
	if err != nil || len(cs) != 2 || !more {
		t.Fatalf("first page %d more=%v %v", len(cs), more, err)
	}
	if cs, _, more, err = e.d.Changes(e.ctx, "worker", e.w, next, 2); err != nil || len(cs) != 1 || more {
		t.Fatalf("last page %d more=%v %v", len(cs), more, err)
	}
	if _, _, _, err = e.d.Changes(e.ctx, "worker", e.w, 0, 0); !errors.Is(err, drive.ErrInvalid) {
		t.Fatalf("limit 0: %v", err)
	}
}

// A cursor that missed pruned rows is gone; a head cursor, an idle workspace's and a new
// workspace's are not.
func TestChangesGone(t *testing.T) {
	t.Parallel()
	e := newChangeEnv(t)
	e.file(t, "a.txt")
	e.file(t, "b.txt")
	e.folder(t, e.other, "worker", "Idle")
	fresh, err := e.d.CreateWorkspace(e.ctx, "admin", "Fresh", 100)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.d.Grant(e.ctx, "admin", fresh.ID, "team", "editor"); err != nil {
		t.Fatal(err)
	}
	_, idleHead := changes(t, e, e.other, 0)
	_, head := changes(t, e, e.w, 0)
	if err = drive.ExecSQL(e.ctx, e.d, `UPDATE drive_changes SET created=0`); err != nil {
		t.Fatal(err)
	}
	if err = e.d.PruneChanges(e.ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = e.d.Changes(e.ctx, "worker", e.w, 0, 10); !errors.Is(err, drive.ErrGone) {
		t.Fatalf("pruned cursor: %v", err)
	}
	changes(t, e, e.w, head)
	changes(t, e, e.other, idleHead)
	if _, err = e.d.AddFolder(e.ctx, "worker", fresh.ID, "", "New"); err != nil {
		t.Fatal(err)
	}
	if cs, _ := changes(t, e, fresh.ID, 0); len(cs) != 1 {
		t.Fatalf("new workspace %+v", cs)
	}
}

// A client that pages a snapshot while others write, then follows changes from the first
// page's head, ends with exactly the workspace's live items.
func TestSnapshotThenChangesMissesNothing(t *testing.T) {
	t.Parallel()
	e := newChangeEnv(t)
	for _, w := range []string{e.w, e.other} {
		if err := e.d.Quota(e.ctx, "admin", w, 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	type item struct{ name, parent string }
	var seeds []drive.File
	var bodies []drive.Version
	for i := range 12 {
		seeds = append(seeds, e.file(t, fmt.Sprintf("seed-%d.txt", i)))
		bodies = append(bodies, blob(t, e.blobs, fmt.Sprint("new ", i)))
	}
	dir := e.folder(t, e.w, "worker", "Docs")
	// Two writes land after every page: creations, moves within and out, and trash, on items
	// the snapshot has and has not reached yet.
	write := func(i int) {
		f := seeds[i]
		var err error
		switch i % 4 {
		case 0:
			_, err = e.d.Publish(e.ctx, "worker", drive.File{Workspace: e.w, Parent: dir.ID, Name: fmt.Sprintf("new-%d.txt", i)}, bodies[i], 0)
		case 1:
			_, err = e.d.MoveFile(e.ctx, "worker", f.ID, 1, drive.Location{Workspace: e.w, Parent: dir.ID, Name: fmt.Sprintf("moved-%d.txt", i)})
		case 2:
			err = e.d.SetTrash(e.ctx, "worker", f.ID, 1, true)
		case 3:
			_, err = e.d.MoveFile(e.ctx, "worker", f.ID, 1, drive.Location{Workspace: e.other, Name: f.Name})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	local := map[string]item{}
	var head int64
	after, written := "", 0
	for page := 0; ; page++ {
		folders, files, h, next, err := e.d.Snapshot(e.ctx, "worker", e.w, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		if page == 0 {
			head = h
		}
		for _, f := range folders {
			local["folder "+f.ID] = item{f.Name, f.Parent}
		}
		for _, f := range files {
			local["file "+f.ID] = item{f.Name, f.Parent}
		}
		if next == "" {
			break
		}
		after = next
		for ; written < len(seeds) && written < 2*(page+1); written++ {
			write(written)
		}
	}
	if written < 8 {
		t.Fatalf("only %d writes landed between pages", written)
	}
	for ; written < len(seeds); written++ {
		write(written)
	}
	for more := true; more; {
		var cs []drive.Change
		var err error
		if cs, head, more, err = e.d.Changes(e.ctx, "worker", e.w, head, 3); err != nil {
			t.Fatal(err)
		}
		for _, c := range cs {
			switch {
			case c.Removed:
				delete(local, c.Kind+" "+c.ID)
			case c.File != nil:
				local["file "+c.ID] = item{c.File.Name, c.File.Parent}
			default:
				local["folder "+c.ID] = item{c.Folder.Name, c.Folder.Parent}
			}
		}
	}
	want := map[string]item{}
	folders, _ := e.d.Folders(e.ctx, "worker", e.w, false)
	for _, f := range folders {
		want["folder "+f.ID] = item{f.Name, f.Parent}
	}
	files, _ := e.d.Files(e.ctx, "worker", e.w, false)
	for _, f := range files {
		want["file "+f.ID] = item{f.Name, f.Parent}
	}
	// Docs, 3 untouched seeds, 3 moved in, 3 new.
	if len(want) != 10 || !reflect.DeepEqual(local, want) {
		t.Fatalf("client has %v\nworkspace has %v", local, want)
	}
}
