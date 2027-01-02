package vaultmobile

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// maxRead bounds one File.Read.
const maxRead = 1 << 20

// Vault is a workspace as one check confirmed it. It never changes: a newer state is a new Vault.
type Vault struct {
	account *Account
	opened  atomic.Pointer[opened] // nil once the account closed
}

type opened struct {
	session *vaultclient.Session
	tree    *vaultclient.Tree
	members vault.Checkpoint
}

// begin is what the check opened, for one operation, which calls the account's end.
func (v *Vault) begin() (*opened, error) {
	if err := v.account.begin(); err != nil {
		return nil, err
	}
	o := v.opened.Load()
	if o == nil {
		v.account.end()
		return nil, errClosed
	}
	return o, nil
}

// Item is a file or folder in a list.
type Item struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Parent    string `json:"parent"`
	State     string `json:"state"`
	Latest    int64  `json:"latest"`
	Size      *int64 `json:"size,omitempty"` // plaintext bytes of the latest version, when there is one
	Name      string `json:"name"`
	NameError bool   `json:"name_error,omitempty"`
}

// Version is one stored version of a file.
type Version struct {
	Number int64 `json:"number"`
	Size   int64 `json:"size"` // plaintext bytes
}

// List is the JSON list of Item in a folder, "" for the top, by name.
func (v *Vault) List(parent string) (_ []byte, err error) {
	defer caught(&err)
	o, err := v.begin()
	if err != nil {
		return nil, err
	}
	defer v.account.end()
	items := []Item{}
	for _, it := range o.tree.Children(parent) {
		name, err := o.session.OpenName(it)
		e := Item{ID: it.ID, Kind: it.Kind, Parent: it.Parent, State: it.State, Latest: it.Latest, Name: name, NameError: err != nil}
		if r, ok := o.tree.Version(it.ID, it.Latest); ok {
			e.Size = new(vaultclient.PlainSize(r.Size))
		}
		items = append(items, e)
	}
	slices.SortFunc(items, func(a, b Item) int { return strings.Compare(a.Name+"\x00"+a.ID, b.Name+"\x00"+b.ID) })
	return json.Marshal(items)
}

// Versions is the JSON list of Version of a file, newest first.
func (v *Vault) Versions(file string) (_ []byte, err error) {
	defer caught(&err)
	o, err := v.begin()
	if err != nil {
		return nil, err
	}
	defer v.account.end()
	versions := []Version{}
	for _, r := range slices.Backward(o.tree.Versions(file)) {
		versions = append(versions, Version{r.Number, vaultclient.PlainSize(r.Size)})
	}
	return json.Marshal(versions)
}

// File is a checked encrypted file, open for reads at any position. Only its ciphertext is stored.
type File struct {
	account *Account
	mu      sync.RWMutex
	src     *os.File // nil once closed
	plain   io.ReaderAt
	size    int64
}

// OpenFile opens a downloaded version of a file: path holds its ciphertext, in the app's private
// storage, and manifest is the signed manifest the server sent with it. It reads the whole ciphertext once
// to check it (vaultclient.OpenRandom).
func (v *Vault) OpenFile(file string, number int64, manifest []byte, path string) (_ *File, err error) {
	defer caught(&err)
	o, err := v.begin()
	if err != nil {
		return nil, err
	}
	defer v.account.end()
	var m vault.Revision
	if json.Unmarshal(manifest, &m) != nil {
		return nil, errors.New("Invalid file revision")
	}
	src, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	plain, size, err := o.session.OpenRandom(o.tree, vaultclient.RevisionRead{File: file, Number: number, Manifest: m}, src)
	if err != nil {
		_ = src.Close()
		return nil, err
	}
	f := &File{account: v.account, src: src, plain: plain, size: size}
	if err := v.account.keep(f); err != nil {
		f.release()
		return nil, err
	}
	return f, nil
}

// Size is the file's plaintext size.
func (f *File) Size() int64 { return f.size }

// Read returns up to n plaintext bytes at off, at most 1 MiB, and nothing at the end. The app decides
// before each call whether access still stands.
func (f *File) Read(off, n int64) (_ []byte, err error) {
	defer caught(&err)
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.src == nil || f.account.closed.Load() {
		return nil, errClosed
	}
	if off < 0 || n < 0 {
		return nil, errors.New("Invalid read")
	}
	if off >= f.size {
		return nil, nil
	}
	buf := make([]byte, min(n, maxRead, f.size-off))
	if k, err := f.plain.ReadAt(buf, off); k != len(buf) {
		return nil, errors.Join(errors.New("The file could not be read"), err)
	}
	return buf, nil
}

// Close ends the file. A Read that is running finishes first. The account's note goes last, so that
// Account.Close waits for a file that is still closing.
func (f *File) Close() {
	f.release()
	f.account.drop(f)
}

func (f *File) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.src != nil {
		_ = f.src.Close()
		f.src, f.plain = nil, nil
	}
}
