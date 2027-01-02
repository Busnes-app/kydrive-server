package vaultmobile

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
	"github.com/google/uuid"
)

const (
	writeAttempts      = 4
	uploadChunkBytes   = 8 << 20
	sealBufferBytes    = 64 << 10
	turnPollInterval   = 250 * time.Millisecond
	turnWaitLimit      = 30 * time.Second
	uploadResyncLimit  = 8
	vaultIntentHdr     = "KyDrive-Vault-Intent"
	vaultRevisionHdr   = "KyDrive-Vault-Revision"
	vaultCheckpointHdr = "KyDrive-Vault-Checkpoint"
)

var (
	errWriteReduced  = errors.New("Confirm this workspace before making changes")
	errWriteNotReady = errors.New("This encrypted workspace cannot be changed right now")
	errNameExists    = errors.New("An item with that name already exists here")
)

// UploadProgress receives progress while encrypting and uploading a file. Returning a non-nil error
// cancels the upload before it commits.
type UploadProgress interface {
	OnProgress(done, total int64) error
}

// ValidName reports whether name may be stored in an encrypted workspace.
func ValidName(name string) bool {
	return vaultclient.ValidName(name)
}

func (c *Client) uploadRequests() *client {
	r := c.requests()
	r.noDeadline = true
	return r
}

func parseAcks(acks []byte) ([]string, error) {
	var hashes []string
	if len(acks) > 0 && json.Unmarshal(acks, &hashes) != nil {
		return nil, errors.New("Invalid vault acknowledgements")
	}
	return hashes, nil
}

// CreateFolder creates a new live folder in the account's own encrypted workspace (My files) and
// returns a fresh confirmed CheckOwn result.
func (c *Client) CreateFolder(vaultID, parent, name string, acks []byte) (_ *Checked, err error) {
	defer caught(&err)
	hashes, err := parseAcks(acks)
	if err != nil || !vault.ID(vaultID) || (parent != "" && !vault.ID(parent)) || !vaultclient.ValidName(name) {
		return nil, errors.New("Invalid folder request")
	}
	item := uuid.NewString()
	return c.runWriteOp(vaultID, hashes, func(o *opened) (vaultclient.TreeChange, error) {
		if err := requireLiveFolder(o, parent); err != nil {
			return vaultclient.TreeChange{}, err
		}
		if hasLiveName(o, parent, name, "") {
			return vaultclient.TreeChange{}, errNameExists
		}
		return vaultclient.TreeChange{
			Action: vaultclient.Create,
			Kind:   vaultclient.FolderItem,
			Item:   item,
			Parent: parent,
			Name:   name,
		}, nil
	})
}

// RenameItem renames a live file or folder in the account's own encrypted workspace (My files).
func (c *Client) RenameItem(vaultID, item, name string, acks []byte) (_ *Checked, err error) {
	defer caught(&err)
	hashes, err := parseAcks(acks)
	if err != nil || !vault.ID(vaultID) || !vault.ID(item) || !vaultclient.ValidName(name) {
		return nil, errors.New("Invalid rename request")
	}
	return c.runWriteOp(vaultID, hashes, func(o *opened) (vaultclient.TreeChange, error) {
		it, ok := o.tree.Item(item)
		if !ok || it.State != "live" {
			return vaultclient.TreeChange{}, errors.New("Item not found")
		}
		if hasLiveName(o, it.Parent, name, item) {
			return vaultclient.TreeChange{}, errNameExists
		}
		return vaultclient.TreeChange{
			Action: vaultclient.Move,
			Kind:   it.Kind,
			Item:   item,
			Parent: it.Parent,
			Name:   name,
		}, nil
	})
}

// MoveItem moves a live file or folder to parent ("" is the root) in the account's own encrypted
// workspace (My files). When name is empty, the item's current decrypted name is preserved.
func (c *Client) MoveItem(vaultID, item, parent, name string, acks []byte) (_ *Checked, err error) {
	defer caught(&err)
	hashes, err := parseAcks(acks)
	if err != nil || !vault.ID(vaultID) || !vault.ID(item) || (parent != "" && !vault.ID(parent)) {
		return nil, errors.New("Invalid move request")
	}
	if name != "" && !vaultclient.ValidName(name) {
		return nil, errors.New("Invalid item name")
	}
	return c.runWriteOp(vaultID, hashes, func(o *opened) (vaultclient.TreeChange, error) {
		it, ok := o.tree.Item(item)
		if !ok || it.State != "live" {
			return vaultclient.TreeChange{}, errors.New("Item not found")
		}
		if err := requireLiveFolder(o, parent); err != nil {
			return vaultclient.TreeChange{}, err
		}
		targetName := name
		if targetName == "" {
			var err error
			targetName, err = o.session.OpenName(it)
			if err != nil || !vaultclient.ValidName(targetName) {
				return vaultclient.TreeChange{}, errors.New("Item name could not be read")
			}
		}
		if hasLiveName(o, parent, targetName, item) {
			return vaultclient.TreeChange{}, errNameExists
		}
		return vaultclient.TreeChange{
			Action: vaultclient.Move,
			Kind:   it.Kind,
			Item:   item,
			Parent: parent,
			Name:   targetName,
		}, nil
	})
}

// SetTrashed moves a live item to Trash (trashed=true) or restores a trashed item (trashed=false)
// in the account's own encrypted workspace (My files). Purge is never exposed on phones.
func (c *Client) SetTrashed(vaultID, item string, trashed bool, acks []byte) (_ *Checked, err error) {
	defer caught(&err)
	hashes, err := parseAcks(acks)
	if err != nil || !vault.ID(vaultID) || !vault.ID(item) {
		return nil, errors.New("Invalid trash request")
	}
	return c.runWriteOp(vaultID, hashes, func(o *opened) (vaultclient.TreeChange, error) {
		it, ok := o.tree.Item(item)
		if !ok {
			return vaultclient.TreeChange{}, errors.New("Item not found")
		}
		action := vaultclient.Trash
		if trashed {
			if it.State != "live" {
				return vaultclient.TreeChange{}, errors.New("Item is already in Trash")
			}
		} else {
			if it.State != "trashed" {
				return vaultclient.TreeChange{}, errors.New("Item is not in Trash")
			}
			action = vaultclient.Restore
		}
		return vaultclient.TreeChange{
			Action: action,
			Kind:   it.Kind,
			Item:   item,
		}, nil
	})
}

// UploadFile encrypts sourcePath into tempPath in bounded memory, uploads it via a resumable
// ciphertext session, commits its signed manifest under a durable write intent, and (when
// replaceFile is empty) places the new file under parent with name. tempPath is always removed.
func (c *Client) UploadFile(vaultID, parent, name, replaceFile, sourcePath, tempPath string, progress UploadProgress, acks []byte) (_ *Checked, err error) {
	defer caught(&err)
	hashes, err := parseAcks(acks)
	if err != nil || !vault.ID(vaultID) || sourcePath == "" || tempPath == "" || sourcePath == tempPath {
		return nil, errors.New("Invalid upload request")
	}
	if replaceFile == "" {
		if (parent != "" && !vault.ID(parent)) || !vaultclient.ValidName(name) {
			return nil, errors.New("Invalid upload destination")
		}
	} else if !vault.ID(replaceFile) {
		return nil, errors.New("Invalid file ID")
	}
	st, err := os.Stat(sourcePath)
	if err != nil || !st.Mode().IsRegular() {
		return nil, errors.Join(errors.New("Source file could not be opened"), err)
	}
	plainSize := st.Size()
	if plainSize < 0 || plainSize > vault.MaxRevisionBytes {
		return nil, errors.New("File is too large for an encrypted workspace")
	}
	if err := c.account.begin(); err != nil {
		return nil, err
	}
	defer c.account.end()

	// Phase 1: confirm personal workspace, validate destination, and start streaming sealer.
	var fileID string
	var number int64
	var sealer *vaultclient.RevisionSealer
	checked, err := func() (*Checked, error) {
		c.account.ops.Lock()
		defer c.account.ops.Unlock()
		requests := c.requests()
		checked, v, err := c.checkWritableLocked(requests, vaultID, hashes)
		if err != nil || v == nil {
			return checked, err
		}
		o, err := v.begin()
		if err != nil {
			return nil, err
		}
		defer c.account.end()
		if replaceFile == "" {
			if err := requireLiveFolder(o, parent); err != nil {
				return nil, err
			}
			if hasLiveName(o, parent, name, "") {
				return nil, errNameExists
			}
			fileID, number = uuid.NewString(), 1
		} else {
			it, ok := o.tree.Item(replaceFile)
			if !ok || it.Kind != vault.FileItem || it.State != "live" {
				return nil, errors.New("File not found")
			}
			fileID, number = replaceFile, it.Latest+1
		}
		sealer, err = o.session.BeginSeal(vaultclient.RevisionInput{File: fileID, Number: number})
		return nil, err
	}()
	if err != nil || checked != nil {
		return checked, err
	}
	defer func() { _ = os.Remove(tempPath) }()

	// Phase 2: stream-encrypt into tempPath and upload in 8 MiB chunks without holding ops.Lock.
	totalProgress := max(plainSize, 1)
	sealShare := totalProgress / 2
	uploadShare := totalProgress - sealShare
	report := func(done int64) error {
		if c.account.closed.Load() {
			return errClosed
		}
		if progress != nil {
			return progress.OnProgress(min(done, totalProgress), totalProgress)
		}
		return nil
	}
	sealed, err := sealFileToTemp(sealer, sourcePath, tempPath, plainSize, func(read int64) error {
		if plainSize == 0 {
			return report(0)
		}
		return report((read * sealShare) / plainSize)
	})
	if err != nil {
		return nil, err
	}
	if err := report(sealShare); err != nil {
		return nil, err
	}

	up := c.uploadRequests()
	var session struct {
		ID       string `json:"id"`
		Received int64  `json:"received"`
	}
	startBody := map[string]any{
		"number": sealed.Manifest.Number,
		"size":   sealed.Manifest.Size,
		"digest": sealed.Manifest.Digest,
	}
	if err := up.callRetry("POST", "/api/vaults/"+vaultID+"/files/"+fileID+"/uploads", nil, startBody, &session, true); err != nil {
		if ended, endErr := c.endedOutcome(up); ended != nil || endErr != nil {
			return ended, endErr
		}
		return nil, err
	}
	if session.ID == "" {
		return nil, errAnswer
	}
	consumed := false
	defer func() {
		if !consumed && !c.account.closed.Load() {
			_, _ = up.send("DELETE", "/api/vault-uploads/"+session.ID, nil, nil)
		}
	}()

	if err := uploadTempChunks(up, session.ID, tempPath, sealed.Manifest.Size, func(sent int64) error {
		done := sealShare + (sent*uploadShare)/max(sealed.Manifest.Size, 1)
		if done >= totalProgress && totalProgress > 1 {
			done = totalProgress - 1
		}
		return report(done)
	}); err != nil {
		if ended, endErr := c.endedOutcome(up); ended != nil || endErr != nil {
			return ended, endErr
		}
		return nil, err
	}
	_ = os.Remove(tempPath)

	// Phase 3: take the vault turn, commit the signed revision with a durable write intent, and
	// place the new file in the same turn.
	c.account.ops.Lock()
	defer c.account.ops.Unlock()
	requests := c.requests()
	var final *Checked
	err = c.withTurnLocked(requests, vaultID, func(turnID string) error {
		var commitErr error
		final, commitErr = c.completeUploadInTurnLocked(requests, vaultID, fileID, session.ID, sealed.Manifest, hashes, &consumed)
		if commitErr != nil || final == nil || final.vault == nil {
			return commitErr
		}
		if replaceFile == "" {
			// Renew the turn before placing the new file if completion waited on a storage report.
			_, _ = requests.send("PUT", "/api/vaults/"+vaultID+"/turns/"+turnID, nil, []byte("{}"))
			final, commitErr = c.writeOpInTurnLocked(requests, vaultID, hashes, func(o *opened) (vaultclient.TreeChange, error) {
				if err := requireLiveFolder(o, parent); err != nil {
					return vaultclient.TreeChange{}, err
				}
				if hasLiveName(o, parent, name, "") {
					return vaultclient.TreeChange{}, errNameExists
				}
				return vaultclient.TreeChange{
					Action: vaultclient.Create,
					Kind:   vaultclient.FileItem,
					Item:   fileID,
					Parent: parent,
					Name:   name,
				}, nil
			})
		}
		return commitErr
	})
	if ended, endErr := c.endedOutcome(requests); ended != nil || endErr != nil {
		return ended, endErr
	}
	if err != nil {
		return nil, err
	}
	if progress != nil && final != nil && final.vault != nil {
		_ = progress.OnProgress(totalProgress, totalProgress)
	}
	return final, nil
}

func sealFileToTemp(sealer *vaultclient.RevisionSealer, sourcePath, tempPath string, plainSize int64, onRead func(int64) error) (vaultclient.SealedRevision, error) {
	defer sealer.Close()
	src, err := os.Open(sourcePath)
	if err != nil {
		return vaultclient.SealedRevision{}, err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(tempPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return vaultclient.SealedRevision{}, err
	}
	closeDst := func() error {
		if dst == nil {
			return nil
		}
		f := dst
		dst = nil
		return f.Close()
	}
	defer func() { _ = closeDst() }()

	buf := make([]byte, sealBufferBytes)
	var readTotal int64
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			readTotal += int64(n)
			if readTotal > plainSize {
				return vaultclient.SealedRevision{}, errors.New("File changed while preparing upload")
			}
			chunk, err := sealer.Write(buf[:n])
			if err != nil {
				return vaultclient.SealedRevision{}, err
			}
			if len(chunk) > 0 {
				if _, err := dst.Write(chunk); err != nil {
					return vaultclient.SealedRevision{}, err
				}
			}
			if err := onRead(readTotal); err != nil {
				return vaultclient.SealedRevision{}, err
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return vaultclient.SealedRevision{}, rerr
		}
	}
	if readTotal != plainSize {
		return vaultclient.SealedRevision{}, errors.New("File changed while preparing upload")
	}
	sealed, err := sealer.End()
	if err != nil {
		return vaultclient.SealedRevision{}, err
	}
	if len(sealed.Body) > 0 {
		if _, err := dst.Write(sealed.Body); err != nil {
			return vaultclient.SealedRevision{}, err
		}
	}
	if err := closeDst(); err != nil {
		return vaultclient.SealedRevision{}, err
	}
	sealed.Body = nil
	return sealed, nil
}

func uploadTempChunks(up *client, sid, tempPath string, total int64, onSent func(int64) error) error {
	f, err := os.Open(tempPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	var offset int64
	resyncs := 0
	buf := make([]byte, min(uploadChunkBytes, max(total, 1)))
	for offset < total {
		if up.closed() {
			return errClosed
		}
		n := min(int64(len(buf)), total-offset)
		chunk := buf[:n]
		if _, err := f.ReadAt(chunk, offset); err != nil {
			return err
		}
		headers := map[string]string{
			"Content-Type":  "application/octet-stream",
			"Content-Range": fmt.Sprintf("bytes %d-%d/%d", offset, offset+n-1, total),
		}
		_, err := up.sendRetry("PUT", "/api/vault-uploads/"+sid, headers, chunk, true)
		if isStatus(err, http.StatusConflict) && resyncs < uploadResyncLimit {
			resyncs++
			var status struct {
				Received int64 `json:"received"`
			}
			if serr := up.callRetry("GET", "/api/vault-uploads/"+sid, nil, nil, &status, true); serr != nil {
				return serr
			}
			if status.Received < 0 || status.Received > total {
				return errAnswer
			}
			offset = status.Received
			continue
		}
		if err != nil {
			return err
		}
		offset += n
		if err := onSent(offset); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) runWriteOp(vaultID string, hashes []string, makeChange func(*opened) (vaultclient.TreeChange, error)) (*Checked, error) {
	if err := c.account.begin(); err != nil {
		return nil, err
	}
	defer c.account.end()
	c.account.ops.Lock()
	defer c.account.ops.Unlock()
	requests := c.requests()
	var checked *Checked
	err := c.withTurnLocked(requests, vaultID, func(string) error {
		var werr error
		checked, werr = c.writeOpInTurnLocked(requests, vaultID, hashes, makeChange)
		return werr
	})
	if ended, endErr := c.endedOutcome(requests); ended != nil || endErr != nil {
		return ended, endErr
	}
	if err != nil {
		return nil, err
	}
	return checked, nil
}

func (c *Client) writeOpInTurnLocked(requests *client, vaultID string, hashes []string, makeChange func(*opened) (vaultclient.TreeChange, error)) (*Checked, error) {
	for attempt := 0; attempt < writeAttempts; attempt++ {
		checked, v, err := c.checkWritableLocked(requests, vaultID, hashes)
		if err != nil || v == nil {
			return checked, err
		}
		var op vault.Deletion
		var cp vault.Checkpoint
		var intentHdr string
		err = func() error {
			o, err := v.begin()
			if err != nil {
				return err
			}
			defer c.account.end()
			change, err := makeChange(o)
			if err != nil {
				return err
			}
			if change.Action == vaultclient.Purge {
				return errors.New("Permanent deletion is not supported on phones")
			}
			op, err = o.session.SignTreeChange(o.tree, change)
			if err != nil {
				return err
			}
			_, intentHdr, err = c.saveIntentLocked(vaultID, o, vault.FeedEntry{Op: &op})
			cp = o.members
			return err
		}()
		if err != nil {
			return nil, err
		}
		body := map[string]any{"op": op, "checkpoint": cp}
		err = requests.callRetry("POST", "/api/vaults/"+vaultID+"/items/"+op.File, map[string]string{vaultIntentHdr: intentHdr}, body, nil, true)
		if requests.ended != nil {
			return nil, nil
		}
		if err == nil {
			fresh, freshErr := c.finalizeCheckLocked(requests, vaultID, hashes)
			if freshErr != nil || fresh == nil || fresh.vault == nil {
				return fresh, freshErr
			}
			if !vaultHoldsOp(fresh.vault, op) {
				return nil, errors.New("The change did not appear in the verified workspace")
			}
			return fresh, nil
		}
		// Settle the stored intent and check whether the write actually landed before retrying or failing.
		fresh, freshErr := c.finalizeCheckLocked(requests, vaultID, hashes)
		if requests.ended != nil {
			return nil, nil
		}
		if freshErr == nil && fresh != nil && fresh.vault != nil && vaultHoldsOp(fresh.vault, op) {
			return fresh, nil
		}
		if isStatus(err, http.StatusConflict) {
			continue
		}
		return nil, err
	}
	return nil, errors.New("The workspace kept changing; try again")
}

func (c *Client) completeUploadInTurnLocked(requests *client, vaultID, fileID, sid string, draft vault.Revision, hashes []string, consumed *bool) (*Checked, error) {
	for attempt := 0; attempt < writeAttempts; attempt++ {
		checked, v, err := c.checkWritableLocked(requests, vaultID, hashes)
		if err != nil || v == nil {
			return checked, err
		}
		var revHdr, cpHdr, intentHdr string
		var intent vaultclient.WriteIntent
		alreadyPresent := false
		err = func() error {
			o, err := v.begin()
			if err != nil {
				return err
			}
			defer c.account.end()
			if existing, ok := o.tree.Version(fileID, draft.Number); ok && existing.Digest == draft.Digest && existing.Size == draft.Size {
				alreadyPresent = true
				return nil
			}
			signed, err := o.session.SignRevision(o.tree, draft)
			if err != nil {
				return err
			}
			intent, intentHdr, err = c.saveIntentLocked(vaultID, o, vault.FeedEntry{Revision: &signed})
			if err != nil {
				return err
			}
			revJSON, err := json.Marshal(signed)
			if err != nil {
				return err
			}
			cpJSON, err := json.Marshal(o.members)
			if err != nil {
				return err
			}
			revHdr = base64.RawURLEncoding.EncodeToString(revJSON)
			cpHdr = base64.RawURLEncoding.EncodeToString(cpJSON)
			return nil
		}()
		if err != nil {
			return nil, err
		}
		if alreadyPresent {
			*consumed = true
			return checked, nil
		}
		headers := map[string]string{
			vaultRevisionHdr:   revHdr,
			vaultCheckpointHdr: cpHdr,
			vaultIntentHdr:     intentHdr,
		}
		_, err = requests.sendRetry("POST", "/api/vault-uploads/"+sid+"/complete", headers, nil, true)
		if requests.ended != nil {
			return nil, nil
		}
		if err == nil {
			fresh, freshErr := c.finalizeCheckLocked(requests, vaultID, hashes)
			if freshErr != nil || fresh == nil || fresh.vault == nil {
				return fresh, freshErr
			}
			if !vaultHoldsHead(fresh.vault, intent.Head) {
				return nil, errors.New("The uploaded file did not appear in the verified workspace")
			}
			*consumed = true
			return fresh, nil
		}
		fresh, freshErr := c.finalizeCheckLocked(requests, vaultID, hashes)
		if requests.ended != nil {
			return nil, nil
		}
		if freshErr == nil && fresh != nil && fresh.vault != nil && vaultHoldsHead(fresh.vault, intent.Head) {
			*consumed = true
			return fresh, nil
		}
		if isStatus(err, http.StatusConflict) {
			continue
		}
		return nil, err
	}
	return nil, errors.New("The workspace kept changing; try again")
}

func (c *Client) withTurnLocked(requests *client, vaultID string, fn func(turnID string) error) error {
	turnID := uuid.NewString()
	path := "/api/vaults/" + vaultID + "/turns/" + turnID
	deadline := c.now().Add(turnWaitLimit)
	took := false
	defer func() {
		if took && !c.account.closed.Load() && requests.ended == nil {
			_, _ = requests.send("DELETE", path, nil, nil)
		}
	}()
	for {
		var turn struct {
			Yours bool `json:"yours"`
			Ahead int  `json:"ahead"`
		}
		if err := requests.callRetry("PUT", path, nil, struct{}{}, &turn, true); err != nil {
			if requests.ended != nil {
				return nil
			}
			return err
		}
		took = true
		if turn.Yours {
			return fn(turnID)
		}
		if !c.now().Before(deadline) {
			return errors.New("Another change is still in progress; try again")
		}
		c.sleep(turnPollInterval)
		if c.account.closed.Load() {
			return errClosed
		}
	}
}

func (c *Client) checkWritableLocked(requests *client, vaultID string, hashes []string) (*Checked, *Vault, error) {
	checked, err := c.finalizeCheckLocked(requests, vaultID, hashes)
	if err != nil || checked == nil || checked.vault == nil {
		return checked, nil, err
	}
	if checked.outcome.Reduced {
		return nil, nil, errWriteReduced
	}
	if checked.outcome.Held || checked.outcome.Code != vaulttest.OK {
		return nil, nil, errWriteNotReady
	}
	return checked, checked.vault, nil
}

func (c *Client) finalizeCheckLocked(requests *client, vaultID string, hashes []string) (*Checked, error) {
	out, v, err := c.settled(requests, vaultID, vault.Workspace, true, hashes)
	if c.account.closed.Load() {
		return nil, errClosed
	}
	if err != nil {
		for _, r := range refusals {
			if errors.Is(err, r.err) {
				out, v, err = Outcome{Result: vaulttest.Result{Code: r.code}}, nil, nil
				break
			}
		}
	}
	if e := requests.ended; e != nil && (err != nil || e.outranks(out.Code)) {
		return c.endedOutcome(requests)
	}
	if err != nil {
		return nil, err
	}
	return requests.checked(out, v)
}

func (c *Client) endedOutcome(requests *client) (*Checked, error) {
	e := requests.ended
	if e == nil {
		return nil, nil
	}
	ended := Outcome{Result: vaulttest.Result{Code: e.Code}}
	if e.Code == codeDeviceRevoked {
		ok, wipe, err := requests.revoked()
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("KyDrive's answers about this phone's link differ")
		}
		ended.Wipe = wipe
	}
	return &Checked{outcome: ended}, nil
}

func (c *Client) saveIntentLocked(vaultID string, o *opened, e vault.FeedEntry) (vaultclient.WriteIntent, string, error) {
	if !o.tree.Confirmed() || !e.Valid() {
		return vaultclient.WriteIntent{}, "", errWriteNotReady
	}
	membership, ok := o.session.Head()
	if !ok {
		return vaultclient.WriteIntent{}, "", errWriteNotReady
	}
	prefix := "kydrive-vault-intent:" + c.account.id.User + ":" + vaultID + ":"
	held, err := c.account.floors.Keys(prefix)
	if err != nil {
		return vaultclient.WriteIntent{}, "", err
	}
	if len(held) != 0 {
		return vaultclient.WriteIntent{}, "", errors.New("An earlier change is still being checked. Try again shortly.")
	}
	base, err := o.session.FeedHead(o.tree)
	if err != nil {
		return vaultclient.WriteIntent{}, "", err
	}
	if e.After() != base.Hash {
		return vaultclient.WriteIntent{}, "", errors.New("The change was signed for another place in the vault feed")
	}
	item := ""
	if e.Op != nil {
		item = e.Op.File
	} else {
		item = e.Revision.File
	}
	link, epoch := vault.FeedLink(membership.Log, o.tree.Epoch(), base, e)
	id, err := vaultclient.NewIntentID(c.now())
	if err != nil {
		return vaultclient.WriteIntent{}, "", err
	}
	intent := vaultclient.WriteIntent{
		ID:      id,
		Vault:   vaultID,
		Item:    item,
		Base:    base,
		Records: []string{e.Record()},
		Head:    vault.Head{Log: vault.FeedLog(membership.Log, epoch), Sequence: link.Sequence, Hash: link.Hash()},
	}
	if err := c.account.floors.Update(map[string][]byte{prefix + id: intent.Encode()}, nil); err != nil {
		return vaultclient.WriteIntent{}, "", err
	}
	hdr, err := json.Marshal(map[string]any{"id": id, "base": base})
	if err != nil {
		return vaultclient.WriteIntent{}, "", err
	}
	return intent, base64.RawURLEncoding.EncodeToString(hdr), nil
}

func requireLiveFolder(o *opened, parent string) error {
	if parent == "" {
		return nil
	}
	it, ok := o.tree.Item(parent)
	if !ok || it.Kind != vault.FolderItem || it.State != "live" {
		return errors.New("Folder not found")
	}
	return nil
}

func hasLiveName(o *opened, parent, name, except string) bool {
	for _, child := range o.tree.Children(parent) {
		if child.ID == except || child.State != "live" {
			continue
		}
		if decoded, err := o.session.OpenName(child); err == nil && decoded == name {
			return true
		}
	}
	return false
}

func vaultHoldsOp(v *Vault, op vault.Deletion) bool {
	o, err := v.begin()
	if err != nil {
		return false
	}
	defer v.account.end()
	return o.tree.HoldsOp(op)
}

func vaultHoldsHead(v *Vault, head vault.Head) bool {
	o, err := v.begin()
	if err != nil {
		return false
	}
	defer v.account.end()
	return o.tree.Holds(head)
}
