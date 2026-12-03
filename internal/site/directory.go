package site

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// directory keeps a store in a directory that several processes share. Only
// the physical cell uses it: its worker Jobs, observer and boot server are
// separate processes that meet in one directory, and its site-owner ledger
// and journal object name that directory. Each Device has its own
// directory, lock and state file.
type directory struct {
	root  string
	flock func(int, int) error
}

// OpenStore opens the physical cell's shared store, rooted at an existing,
// owner-only directory. Every other site uses NewStore.
func OpenStore(root string, now func() time.Time) (*Store, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("site: the store root must be an owner-only directory")
	}
	if now == nil {
		now = time.Now
	}
	return &Store{root: root, now: now, backing: &directory{root: root, flock: unix.Flock}}, nil
}

func OpenRetainedStore(root string, binding MemberBinding) (*Store, error) {
	store, err := OpenStore(root, nil)
	if err != nil {
		return nil, err
	}
	store.binding = &binding
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || binding.Device == "" || binding.UID == "" || binding.Cell == "" || binding.Project == "" {
		return nil, errors.New("site: retained Device required")
	}
	if _, _, err := store.Peek(binding.Device); err != nil {
		return nil, err
	}
	return store, nil
}

// deviceDir is the Device's directory in a shared store. Device names a
// Device as "<namespace>/<name>"; the directory is a digest so no name can
// escape root.
func (s *Store) deviceDir(device string) string {
	return (&directory{root: s.root}).deviceDir(device)
}

func (d *directory) deviceDir(device string) string {
	sum := sha256.Sum256([]byte(device))
	return filepath.Join(d.root, "devices", hex.EncodeToString(sum[:16]))
}

// change runs change under the Device's exclusive file lock and replaces
// its state file atomically.
func (d *directory) change(ctx context.Context, device string, binding *MemberBinding, change func(*deviceState) (bool, error)) error {
	dir := d.deviceDir(device)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "state.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := d.flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	state := &deviceState{}
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	switch {
	case os.IsNotExist(err) && binding == nil:
		state.Device = device
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(data, state); err != nil || state.Device != device || !validBinding(binding, state, data) {
			return errors.New("site: the Device's state file is unreadable; refusing to guess its fence")
		}
	}
	save, err := change(state)
	if err != nil || !save {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return writeAtomic(dir, "state.json", state)
}

func validBinding(binding *MemberBinding, state *deviceState, data []byte) bool {
	if binding == nil {
		return true
	}
	var counters struct{ Fence, Stopped *int64 }
	return json.Unmarshal(data, &counters) == nil && counters.Fence != nil && counters.Stopped != nil && state.Binding != nil && *state.Binding == *binding && state.Device == binding.Device && state.Fence >= 0 && state.Stopped >= 0 && state.Stopped <= state.Fence
}

func writeAtomic(dir, name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, name+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncPath(dir)
}

func syncPath(dir string) error {
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

// peek reads the state file without the Device's lock, for a reader on a
// read-only mount such as the boot server. Every write replaces the file
// atomically, so a reader sees one complete state or none.
func (d *directory) peek(device string, binding *MemberBinding) (*deviceState, error) {
	data, err := os.ReadFile(filepath.Join(d.deviceDir(device), "state.json"))
	if os.IsNotExist(err) && binding == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state deviceState
	if err := json.Unmarshal(data, &state); err != nil || state.Device != device || !validBinding(binding, &state, data) {
		return nil, errors.New("site: the Device's state is unreadable")
	}
	return &state, nil
}

// tryRunLock takes the Device's run lock file. A worker that dies releases
// it with its process.
func (d *directory) tryRunLock(device string) (*runLock, error) {
	dir := d.deviceDir(device)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, "run.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return &runLock{file: file}, nil
}

func (d *directory) putRecord(device, collection, name string, data []byte) error {
	dir := filepath.Join(d.deviceDir(device), collection)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, parent := range []string{d.root, d.deviceDir(device)} {
		if err := syncPath(parent); err != nil {
			return err
		}
	}
	return writeAtomic(dir, name+".json", json.RawMessage(data))
}

func (d *directory) replaceRecord(device, collection, name string, data []byte) error {
	dir := filepath.Join(d.deviceDir(device), collection)
	if _, err := os.Stat(filepath.Join(dir, name+".json")); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	return writeAtomic(dir, name+".json", json.RawMessage(data))
}

func (d *directory) deleteRecord(device, collection, name string) error {
	dir := filepath.Join(d.deviceDir(device), collection)
	err := os.Remove(filepath.Join(dir, name+".json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := syncPath(dir); !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (d *directory) record(device, collection, name string) ([]byte, bool, error) {
	data, err := os.ReadFile(filepath.Join(d.deviceDir(device), collection, name+".json"))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	return data, err == nil, err
}

func (d *directory) records(collection, only string) ([]Record, error) {
	dirs, err := filepath.Glob(filepath.Join(d.root, "devices", "*"))
	if err != nil {
		return nil, err
	}
	if only != "" {
		dirs = []string{d.deviceDir(only)}
	}
	var out []Record
	for _, dir := range dirs {
		state := deviceState{Device: only}
		if only == "" {
			data, err := os.ReadFile(filepath.Join(dir, "state.json"))
			if err != nil || json.Unmarshal(data, &state) != nil {
				continue
			}
		}
		paths, err := filepath.Glob(filepath.Join(dir, collection, "*.json"))
		if err != nil {
			return nil, err
		}
		slices.Sort(paths)
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			out = append(out, Record{Device: state.Device, Name: strings.TrimSuffix(filepath.Base(path), ".json"), Data: data})
		}
	}
	return out, nil
}

func (d *directory) resultDir(device string) string {
	return filepath.Join(d.deviceDir(device), "results")
}

func (d *directory) putResult(device, name string, data []byte) (bool, error) {
	dir := d.resultDir(device)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	file, err := os.CreateTemp(dir, "result.tmp-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		file.Close()
		return false, err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return false, err
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	// A hard link creates the name only if it is absent, with its whole
	// content, so a reader never sees a partial result.
	if err := os.Link(file.Name(), filepath.Join(dir, name+".json")); err != nil {
		if os.IsExist(err) {
			return true, nil
		}
		return false, err
	}
	return false, syncPath(dir)
}

func (d *directory) result(device, name string) ([]byte, bool, error) {
	data, err := os.ReadFile(filepath.Join(d.resultDir(device), name+".json"))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	return data, err == nil, err
}

func (d *directory) results() ([][]byte, error) {
	paths, err := filepath.Glob(filepath.Join(d.root, "devices", "*", "results", "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	var out [][]byte
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		out = append(out, data)
	}
	return out, nil
}

func (d *directory) forgetResult(device, name string) error {
	if err := os.Remove(filepath.Join(d.resultDir(device), name+".json")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
