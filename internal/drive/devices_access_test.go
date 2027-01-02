package drive_test

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// Devices sync files. The legacy device path cannot change access or mint credentials.
// The signed-device vault API can change vault membership with a separate manager signature.
// Every exported Store method belongs to one list.
var (
	// Reads, content changes and the device's own unlink.
	deviceAllowed = []string{
		"AddFolder", "AppendUpload", "Authorize", "AuthorizeItem", "CancelUpload", "Changes", "Children", "CompleteUpload",
		"CopyFile", "EnsurePersonalWorkspace", "Events", "File", "Files", "FolderChildren", "FolderPath", "Folders",
		"GuestLinks", "Grants", "Lookup", "MoveFile", "MoveFolder", "People", "Publish", "PurgeFile",
		"PurgeFolder", "PurgeVersion", "RestoreVersion", "SetFolderTrash", "SetFolderTrashSince", "SetTrash", "SharedWithMe",
		"Shares", "Snapshot", "StartUpload", "UnlinkDevice", "Upload", "Versions", "Workspaces",
		// Device-only vault routes. Membership writes also verify the vault manager's signature.
		"CheckVaultAccess", "CommitVaultRecord", "EnrollVaultKey", "VaultRecords", "VaultUserKey", "VaultKeyPrints", "ReplayVault", "GiveVaultKeys",
		"CommitVaultRecovery", "ResealVaultRecovery", "VaultRecoveryCopy", "VaultRecoveryHistory",
		"WriteVaultVersion", "ReadVaultVersion", "ReadReleasedVersion", "UserVaultRelease", "OtherVaultRelease", "BindVaultEditor", "VaultEditorBinding",
		"BindVaultWorkspace", "VaultWorkspaceMembers", "WorkspaceVault", "IsPersonalVault", "PersonalVaultUploadAllowed",
		"MakePeopleFolder", "PeopleFolders", "PeopleFolderMembers", "RenamePeopleFolder", "LeavePeopleFolder", "SetPeopleFolderDeleted",
		"StartVaultUpload", "VaultUploadStatus", "AppendVaultUpload", "CompleteVaultUpload", "CancelVaultUpload",
		"ApplyVaultOp", "VaultDeletions", "VaultFeed", "VaultTree", "VaultFeedLinks", "RestartVaultFeed", "ConfirmVaultFeed",
		"CancelVaultIntent", "VaultNotices",
		// The seen-heads relay: the linked sign-in's KyIdentity tokens, which never reach the device.
		"LoginTokens", "SetLoginTokens", "RefreshLoginTokens",
	}
	// Creates or changes access, or mints a session or credential: ErrDenied for a device.
	deviceRefused = []string{
		"ApproveLink", "ApprovePhone", "AuthorizeSharedManager", "CreateGuestLink", "CreatePublicLink", "CreateServiceToken", "CreateWorkspace", "DeleteWorkspace", "Grant", "Quota",
		"RenameWorkspace", "RenewServiceToken", "RestoreWorkspace", "RevokeDevice", "WipeRevokedDevice", "RevokeLink", "RevokeServiceToken", "ServiceTokens", "SetEditorsShare", "SetRetention",
		"SetPeerSetting", "Share", "Unshare"}
	// Never reached with a device context: credential checks, editor and guest callbacks, the
	// operator CLI, session-only exports, admin-only listings and background workers.
	deviceUnreachable = []string{
		"ConfigureCells", "SetAdmission", "SetClock", "SetAfterRedeemHook", "SetPauseHook", "SetVaultMeter", "CheckVaultRelay", "ReserveVaultHistory", "UnmeasuredVaultRooms", "RecordVaultHistory", "RetiredVaultRooms", "VaultRoomsRemoved", "ReadVaultCheckpoint", "WriteVaultCheckpoint", "ApplyVaultRetention", "PurgePeopleFolders", "PurgeUnplaced", "VaultWitnessLog", "TakeVaultTurn", "EndVaultTurn", "VaultPurged",
		"LoadVaultNotices", "FencedVaultFeeds", "PendingVaultRestartReports", "SettleVaultRestartReport", "VaultRestartReportBacklog", "CheckVaultFeeds", "RecordVaultSelfCheck", // operator CLI, the report job and the self-check
		"ObjectPrefix", "OrgHomeRegion", "SetObjectStorage", "StoragePrefixes", "FenceWrites", "RecordPendingWrite", "ClearPendingWrite", "ReconcileWrites",
		"ExportPrincipal", "ExportUntil", "PersonalExport", "ActivePrincipal", "Multi", "LocalOrg", "KeysFor", "UserKeys", "OrgGroups", "OrgSelectable", "Staff", "StaffRead", "UserOrg", "OrgActive", "OrgStanding", "Standing", "OrgsSince", "ApplyOrgs", "ApplyOrgPage", "RestoreReplay", "UnreadAccounts", "HoldOrg", "OrgHolds", "OrgsRead", "ReleaseOrgs", "SuiteFeedCursor", "StageSuiteFeed", "ReconcileSuiteFeed", "ActiveOrgs", "PurgeOrgs", "EraseMembers", "OrgPurgeStatus", "MemberErasureStatus", "HideErasureBlobs", "RecordOrphanSweep", "BeginReports", "ApplyReports", "StaleReports", "AdvanceReportSeq", "AdvanceReportSeqs", "AdvanceRestoredReports", "ApplyRetention", "DeletedWorkspaces", "DeviceAuth", "DeviceUser", "Devices", "PendingWipes", "ExpireUploads", "GuestFile", "GuestUpload",
		"GuestView", "PruneAudit", "PruneChanges", "PruneDevices", "PruneVaultIntents", "PurgeDeletedWorkspaces", "DropGoneKeys", "ReconcileLogoutFences", "RedeemLink", "RedeemPhone", "SignInPhone", "RenewablePhone", "ClaimPhoneBinding", "RevokeSSOSIDGrants", "RevokeSSOSubjectGrants", "RevokeLinkedDevices", "RevokeSessionGrants", "RevokeUserCredentials", "RequireSignInAgain", "EndUserAccess", "AccessRead", "AccessConfirmed", "Unread", "DropOldWipes", "EraseUserAccess", "KeepFinalWipes", "EndDeletedUser", "KeepRemoval", "ForgetRemoval", "Removal", "SealLegacyBlobs", "UpgradeBlobs",
		"PausedAccounts", "ReconcileSuiteGroups", "ServiceToken", "SweepOrphans",
		// Public links: browser-session, anonymous, staff and retention routes only; creating one
		// is refused above.
		"AcknowledgeStrike", "AppendPublicLink", "CompletePublicLink", "OpenPublicLink", "PublicLinkInfo", "PublicLinkUpload", "PublicLinks", "PublicSharing", "FirstPaymentsRead", "RecordFirstPayment", "RecordFirstPayments", "RecordStrike", "RestoreStrike", "OpenVaultRelease", "RevokeVaultRelease", "StaffVaultReleases", "VaultReleaseSubject", "SweepVaultReleases", "DirectoryEndsRelease", "RevokePublicLink", "StaffPublicLink", "StaffPublicLinks", "Strikes", "SweepPublicLinks", "TakeDown",
		// KyPost's signed routes and ticket uploads.
		"ExpireTickets", "IssueTicket", "PeerFree", "PeerSetting", "Ticket", "TicketUpload",
	}
)

func TestDeviceMethodTableCoversTheStore(t *testing.T) {
	t.Parallel()
	seen := map[string]int{}
	for _, list := range [][]string{deviceAllowed, deviceRefused, deviceUnreachable} {
		for _, m := range list {
			seen[m]++
		}
	}
	st := reflect.TypeOf(&drive.Store{})
	for i := range st.NumMethod() {
		name := st.Method(i).Name
		if seen[name] != 1 {
			t.Errorf("%s is in %d device lists; classify it in exactly one", name, seen[name])
		}
		delete(seen, name)
	}
	for name := range seen {
		t.Errorf("%s is listed but is not a Store method", name)
	}
}

// Each refused method fails for a device with arguments that succeed without one.
func TestDeviceCannotCreateAccess(t *testing.T) {
	t.Parallel()
	st, w, root := fixture(t)
	d, ctx := st.Drive(), context.Background()
	device := drive.WithDevice(ctx)
	if err := d.Grant(ctx, "admin", w.ID, "team", "manager"); err != nil {
		t.Fatal(err)
	}
	f, err := d.Publish(ctx, "worker", drive.File{Workspace: w.ID, Name: "plan.docx"}, blob(t, root, "x"), 0)
	if err != nil {
		t.Fatal(err)
	}
	share, err := d.Share(ctx, "worker", "file", f.ID, "user", "stranger", "reader")
	if err != nil {
		t.Fatal(err)
	}
	week := time.Now().Add(7 * 24 * time.Hour).Unix()
	guestLink, _, err := d.CreateGuestLink(ctx, "worker", "file", f.ID, week, "", false, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := d.CreateServiceToken(ctx, "worker", w.ID, "Robot", "reader", "svc-device-access-test")
	if err != nil {
		t.Fatal(err)
	}
	svcRenew, err := d.CreateServiceToken(ctx, "worker", w.ID, "Robot Renew", "reader", "svc-device-renew-test")
	if err != nil {
		t.Fatal(err)
	}
	link(t, d, "worker")
	dev := mustDevices(t, d, "worker")[0].ID

	spare := ""
	calls := map[string]func(context.Context) error{
		"Share": func(c context.Context) error {
			_, err := d.Share(c, "worker", "file", f.ID, "group", "team", "reader")
			return err
		},
		"Unshare":    func(c context.Context) error { return d.Unshare(c, "worker", share.ID) },
		"RevokeLink": func(c context.Context) error { return d.RevokeLink(c, "worker", guestLink.ID) },
		"CreatePublicLink": func(c context.Context) error {
			_, err := d.CreatePublicLink(c, "worker", 5, 7, 100, 1<<20)
			return err
		},
		"CreateGuestLink": func(c context.Context) error {
			_, _, err := d.CreateGuestLink(c, "worker", "file", f.ID, week, "", false, 30*24*time.Hour)
			return err
		},
		"SetEditorsShare":        func(c context.Context) error { return d.SetEditorsShare(c, "worker", w.ID, true) },
		"Grant":                  func(c context.Context) error { return d.Grant(c, "worker", w.ID, "team", "manager") },
		"AuthorizeSharedManager": func(c context.Context) error { return d.AuthorizeSharedManager(c, "worker", w.ID) },
		"CreateServiceToken": func(c context.Context) error {
			_, err := d.CreateServiceToken(c, "worker", w.ID, "Robot 2", "reader", "svc-device-access-test-2")
			return err
		},
		"ServiceTokens": func(c context.Context) error {
			_, err := d.ServiceTokens(c, "worker", w.ID)
			return err
		},
		"RenewServiceToken": func(c context.Context) error {
			_, err := d.RenewServiceToken(c, "worker", svcRenew, "svc-device-renewed-"+strconv.FormatBool(c == device))
			return err
		},
		"RevokeServiceToken": func(c context.Context) error { return d.RevokeServiceToken(c, "worker", svc) },
		"RevokeDevice":       func(c context.Context) error { return d.RevokeDevice(c, "worker", dev, false, true) },
		"WipeRevokedDevice":  func(c context.Context) error { return d.WipeRevokedDevice(c, "worker", dev) },
		"ApproveLink": func(c context.Context) error {
			_, err := d.ApproveLink(signedInAs(t, d, c, "worker"), "worker", "Laptop", "linux", challengeOf(verifier), "http://127.0.0.1:8080/cb")
			return err
		},
		"ApprovePhone": func(c context.Context) error {
			_, err := d.ApprovePhone(signedInAs(t, d, c, "worker"), "worker")
			return err
		},
		"CreateWorkspace": func(c context.Context) error { _, err := d.CreateWorkspace(c, "admin", "Second", 10); return err },
		"Quota":           func(c context.Context) error { return d.Quota(c, "admin", w.ID, 200) },
		"RenameWorkspace": func(c context.Context) error { return d.RenameWorkspace(c, "admin", w.ID, "Renamed") },
		"DeleteWorkspace": func(c context.Context) error {
			if spare == "" {
				x, err := d.CreateWorkspace(ctx, "admin", "Spare", 10)
				if err != nil {
					return err
				}
				spare = x.ID
			}
			return deleteEmpty(d, c, "admin", spare)
		},
		"RestoreWorkspace": func(c context.Context) error {
			x, err := d.CreateWorkspace(ctx, "admin", "Deleted "+strconv.FormatBool(c == device), 10)
			if err == nil {
				err = d.Grant(ctx, "admin", x.ID, "team", "manager")
			}
			if err == nil {
				_, err = d.AddFolder(ctx, "worker", x.ID, "", "kept")
			}
			if err == nil {
				_, err = d.DeleteWorkspace(ctx, "admin", x.ID, x.Name)
			}
			if err != nil {
				return err
			}
			return d.RestoreWorkspace(c, "admin", x.ID)
		},
		"SetPeerSetting": func(c context.Context) error { return d.SetPeerSetting(c, "worker", false) },
		"SetRetention":   func(c context.Context) error { return d.SetRetention(c, "admin", w.ID, 30, 0) },
	}
	for _, name := range deviceRefused {
		call, ok := calls[name]
		if !ok {
			t.Errorf("%s has no refusal case", name)
			continue
		}
		if err := call(device); !errors.Is(err, drive.ErrDenied) {
			t.Errorf("%s by a device: %v", name, err)
		}
		if err := call(ctx); err != nil {
			t.Errorf("%s without a device: %v", name, err)
		}
	}
}
