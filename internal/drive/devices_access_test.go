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
		"CopyFile", "EnsurePersonalWorkspace", "Events", "File", "Files", "FolderChildren", "FolderPath", "FolderTree", "Folders",
		"GuestLinks", "Grants", "Links", "Lookup", "MoveFile", "MoveFolder", "People", "Publish", "PurgeFile",
		"PurgeFolder", "PurgeVersion", "RestoreVersion", "Search", "SearchContent", "SearchFolder", "SearchFolderContent", "SetFolderTrash", "SetFolderTrashSince", "SetTrash", "SharedWithMe",
		"Shares", "Snapshot", "StartUpload", "UnlinkDevice", "Upload", "Versions", "Workspaces",
		// Device-only vault routes. Membership writes also verify the vault manager's signature.
		"CheckVaultAccess", "CommitVaultRecord", "EnrollVaultKey", "VaultRecords", "VaultUserKey",
		"CommitVaultRecovery", "VaultRecoveryCopy", "VaultRecoveryHistory",
		"WriteVaultVersion", "ReadVaultVersion", "BindVaultEditor", "VaultEditorBinding",
		"StartVaultUpload", "VaultUploadStatus", "AppendVaultUpload", "CompleteVaultUpload", "CancelVaultUpload",
		"DeleteVaultFile", "VaultDeletions",
	}
	// Creates or changes access, or mints a session or credential: ErrDenied for a device.
	deviceRefused = []string{
		"ApproveLink", "ApprovePhone", "AuthorizeSharedManager", "CreateAgentToken", "CreateAppPassword", "CreateGuestLink", "CreateLink",
		"CreateServiceToken", "CreateWorkspace", "DeleteWorkspace", "EditorSession", "Grant", "Handover", "OpenLink", "Quota",
		"RenameWorkspace", "RestoreWorkspace", "RevokeAppPassword", "RevokeDevice", "RevokeLink", "RevokeServiceToken", "SetAgentScope", "SetEditorsShare", "SetRetention",
		"SetPeerSetting", "Share", "Unshare", "RecordPicks", "SetPeerGuestSetting",
		"ViewCopy", "CloseViewCopy",
	}
	// Never reached with a device context: credential checks, editor and guest callbacks, the
	// operator CLI, session-only exports, admin-only listings and background workers.
	deviceUnreachable = []string{
		"ConfigureCells", "CheckVaultRelay", "ReadVaultCheckpoint", "WriteVaultCheckpoint", "ApplyVaultRetention",
		"ObjectPrefix", "OrgHomeRegion", "OrgKeys", "PublishSearch", "SearchDue", "SearchEnqueue", "SearchPointer", "SetOrgPurger", "StorageOrgs",
		"ExportPrincipal", "PersonalExport", "ActivePrincipal", "Multi", "KeysFor", "UserKeys", "OrgGroups", "OrgSelectable", "Staff", "StaffRead", "UserOrg", "OrgActive", "OrgsSince", "ApplyOrgs", "ActiveOrgs", "PurgeOrgs", "EraseMembers", "BeginReports", "ApplyReports", "StaleReports", "AdvanceReportSeq", "AgentTokenUser", "AppPasswordUser", "AppPasswords", "ApplyRetention", "CallbackActor", "CloseEditor", "Colleagues",
		"DeferRevocation", "DeletedWorkspaces", "DeviceUser", "Devices", "EditorDownload", "ExpireAgentTokens", "ExpireUploads", "GuestFile", "GuestUpload",
		"GuestView", "IndexChanges", "IndexFile", "IndexFiles", "Leavers", "MarkDropped", "OperatorHandover", "OperatorLeavers", "PendingRevocations",
		"PruneChanges", "PruneDevices", "PublishEditor", "PurgeDeletedWorkspaces", "RedeemLink", "RedeemPhone", "RevocationStatus", "RevokeSSOEditors", "RevokeUserCredentials", "RevokeUserEditors", "RevokeUserEditorsBefore", "SealLegacyBlobs", "UpgradeBlobs",
		"ReconcileSuiteGroups", "ServiceToken", "SweepOrphans",
		// KyPost's signed routes and ticket uploads.
		"ExpireTickets", "IssueTicket", "PeerFetch", "PeerFree", "PeerGuestLink", "PeerGuestSetting", "PeerSetting", "Ticket", "TicketUpload",
		"IssueViewTicket", "StoreViewCopy", "ViewTicket", "ExpireViewCopies", "ViewClosed", "ViewDownload", "PendingViewDrops", "MarkViewDropped",
	}
)

func TestDeviceMethodTableCoversTheStore(t *testing.T) {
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
	orgLink, linkToken, err := d.CreateLink(ctx, "worker", "file", f.ID, "reader", 0)
	if err != nil {
		t.Fatal(err)
	}
	pw, _, err := d.CreateAppPassword(ctx, "worker", "Laptop")
	if err != nil {
		t.Fatal(err)
	}
	agent, _, err := d.CreateAgentToken(ctx, "worker", "Agent", drive.ScopeMCPRead, "", "")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := d.CreateServiceToken(ctx, "worker", w.ID, "Robot", "reader", "svc-device-access-test")
	if err != nil {
		t.Fatal(err)
	}
	link(t, d, "worker")
	dev := mustDevices(t, d, "worker")[0].ID
	week := time.Now().Add(7 * 24 * time.Hour).Unix()

	spare := ""
	calls := map[string]func(context.Context) error{
		"EditorSession": func(c context.Context) error { _, err := d.EditorSession(c, "worker", f.ID); return err },
		"ViewCopy": func(c context.Context) error {
			_, err := d.ViewCopy(c, "stranger", storeView(t, d, drive.WithPeer(ctx, livePeer), "stranger", root).ID)
			return err
		},
		"CloseViewCopy": func(c context.Context) error {
			_, err := d.CloseViewCopy(c, "stranger", storeView(t, d, drive.WithPeer(ctx, livePeer), "stranger", root).ID)
			return err
		},
		"Share": func(c context.Context) error {
			_, err := d.Share(c, "worker", "file", f.ID, "group", "team", "reader")
			return err
		},
		"Unshare": func(c context.Context) error { return d.Unshare(c, "worker", share.ID) },
		"CreateLink": func(c context.Context) error {
			_, _, err := d.CreateLink(c, "worker", "file", f.ID, "editor", 0)
			return err
		},
		"OpenLink":   func(c context.Context) error { _, err := d.OpenLink(c, "stranger", linkToken); return err },
		"RevokeLink": func(c context.Context) error { return d.RevokeLink(c, "worker", orgLink.ID) },
		"CreateGuestLink": func(c context.Context) error {
			_, _, err := d.CreateGuestLink(c, "worker", "file", f.ID, week, "", false, 30*24*time.Hour)
			return err
		},
		"SetEditorsShare":        func(c context.Context) error { return d.SetEditorsShare(c, "worker", w.ID, true) },
		"Grant":                  func(c context.Context) error { return d.Grant(c, "worker", w.ID, "team", "manager") },
		"AuthorizeSharedManager": func(c context.Context) error { return d.AuthorizeSharedManager(c, "worker", w.ID) },
		"CreateAppPassword": func(c context.Context) error {
			_, _, err := d.CreateAppPassword(c, "worker", "Phone")
			return err
		},
		"RevokeAppPassword": func(c context.Context) error { return d.RevokeAppPassword(c, "worker", pw.ID) },
		"CreateAgentToken": func(c context.Context) error {
			_, _, err := d.CreateAgentToken(c, "worker", "Agent 2", drive.ScopeMCPWrite, w.ID, "")
			return err
		},
		"SetAgentScope": func(c context.Context) error { return d.SetAgentScope(c, "worker", agent.ID, drive.ScopeMCPWrite) },
		"CreateServiceToken": func(c context.Context) error {
			_, err := d.CreateServiceToken(c, "worker", w.ID, "Robot 2", "reader", "svc-device-access-test-2")
			return err
		},
		"RevokeServiceToken": func(c context.Context) error { return d.RevokeServiceToken(c, "worker", svc) },
		"RevokeDevice":       func(c context.Context) error { return d.RevokeDevice(c, "worker", dev, false) },
		"ApproveLink": func(c context.Context) error {
			_, err := d.ApproveLink(c, "worker", "Laptop", "linux", challengeOf(verifier), "http://127.0.0.1:8080/cb")
			return err
		},
		"ApprovePhone":    func(c context.Context) error { _, err := d.ApprovePhone(c, "worker"); return err },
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
		"SetPeerSetting":      func(c context.Context) error { return d.SetPeerSetting(c, "worker", false) },
		"SetRetention":        func(c context.Context) error { return d.SetRetention(c, "admin", w.ID, 30, 0) },
		"RecordPicks":         func(c context.Context) error { return d.RecordPicks(c, "worker", []string{f.ID}) },
		"SetPeerGuestSetting": func(c context.Context) error { return d.SetPeerGuestSetting(c, "worker", true) },
		// Handover needs a leaver; the device refusal comes first, so no success case.
		"Handover": nil,
	}
	for _, name := range deviceRefused {
		call, ok := calls[name]
		if !ok {
			t.Errorf("%s has no refusal case", name)
			continue
		}
		if call == nil {
			if _, err := d.Handover(device, "admin", w.ID, drive.Target{Workspace: w.ID}); !errors.Is(err, drive.ErrDenied) {
				t.Errorf("Handover by a device: %v", err)
			}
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
