package execution

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const journalBytes = 8 * 1024 * 1024
const journalRecords = 128

// Only pre-mutation failures are safe to release without retaining ownership.
var errAllocationRejected = errors.New("allocation rejected")

type identity struct {
	Device uint64 `json:"dev"`
	Inode  uint64 `json:"ino"`
	UID    uint32 `json:"uid"`
}
type processIdentity struct {
	PID       int    `json:"pid"`
	BootID    string `json:"bootId"`
	StartTime uint64 `json:"startTime"`
	UID       uint32 `json:"uid"`
}
type resourceRecord struct {
	Version           int                 `json:"version"`
	ExecutionID       string              `json:"executionId"`
	AllocationID      string              `json:"allocationId"`
	Name              string              `json:"name"`
	Runtime           identity            `json:"runtime"`
	Directories       map[string]identity `json:"directories"`
	Owner             *processIdentity    `json:"owner,omitempty"`
	OwnerLaunchIntent bool                `json:"ownerLaunchIntent"`
	OwnerClean        bool                `json:"ownerClean"`
	Quarantined       bool                `json:"quarantined"`
}
type allocation struct {
	record                    resourceRecord
	root                      *os.Root
	workdir, staging, control string
}
type journal struct {
	mu             sync.Mutex
	state, runtime *os.Root
	lock           *os.File
	runtimeLock    *os.File
	statePath      string
	runtimePath    string
	runtimeID      identity
	records        map[string]resourceRecord
	poisoned       bool
}

func openPrivateRoot(path string) (*os.Root, identity, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
		return nil, identity{}, os.ErrInvalid
	}
	var changedParents []string
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		if _, e := os.Lstat(p); e == nil {
			break
		} else if !os.IsNotExist(e) {
			return nil, identity{}, e
		}
		changedParents = append(changedParents, filepath.Dir(p))
	}
	if e := os.MkdirAll(path, 0700); e != nil {
		return nil, identity{}, e
	}
	info, e := os.Lstat(path)
	if e != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, identity{}, os.ErrPermission
	}
	id, e := fileIdentity(info)
	if e != nil || id.UID != uint32(os.Geteuid()) {
		return nil, identity{}, os.ErrPermission
	}
	root, e := os.OpenRoot(path)
	if e != nil {
		return nil, identity{}, e
	}
	actual, e := root.Stat(".")
	if e != nil || !os.SameFile(info, actual) {
		root.Close()
		return nil, identity{}, os.ErrPermission
	}
	// Pre-provisioned parents may grant traversal but not directory-read access.
	if e = rootSync(root); e == nil {
		for _, parent := range changedParents {
			f, err := os.Open(parent)
			if err != nil {
				e = err
				break
			}
			e = f.Sync()
			closeErr := f.Close()
			if e == nil {
				e = closeErr
			}
			if e != nil {
				break
			}
		}
	}
	if e != nil {
		root.Close()
		return nil, identity{}, e
	}
	return root, id, nil
}
func openJournal(statePath, runtimePath string) (*journal, error) {
	state, _, e := openPrivateRoot(statePath)
	if e != nil {
		return nil, e
	}
	if e = durableState(state); e != nil {
		state.Close()
		return nil, e
	}
	lock, e := state.OpenFile("lock", os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		state.Close()
		return nil, e
	}
	if e = lockExclusive(lock); e != nil {
		lock.Close()
		state.Close()
		return nil, e
	}
	runtime, id, e := openPrivateRoot(runtimePath)
	if e != nil {
		lock.Close()
		state.Close()
		return nil, e
	}
	var realPaths []string
	for _, entry := range []struct {
		path string
		root *os.Root
	}{{statePath, state}, {runtimePath, runtime}} {
		real, err := filepath.EvalSymlinks(entry.path)
		if err == nil {
			var named, pinned os.FileInfo
			named, err = os.Stat(real)
			if err == nil {
				pinned, err = entry.root.Stat(".")
				if err == nil && !os.SameFile(named, pinned) {
					err = os.ErrPermission
				}
			}
		}
		if err != nil {
			runtime.Close()
			lock.Close()
			state.Close()
			return nil, err
		}
		realPaths = append(realPaths, real)
	}
	realState, realRuntime := realPaths[0], realPaths[1]
	if inside(realState, realRuntime) || inside(realRuntime, realState) {
		runtime.Close()
		lock.Close()
		state.Close()
		return nil, os.ErrInvalid
	}
	runtimeLock, e := runtime.OpenFile("lock", os.O_CREATE|os.O_RDWR, 0600)
	if e == nil {
		e = lockExclusive(runtimeLock)
	}
	if e != nil {
		if runtimeLock != nil {
			runtimeLock.Close()
		}
		runtime.Close()
		lock.Close()
		state.Close()
		return nil, e
	}
	j := &journal{state: state, runtime: runtime, lock: lock, runtimeLock: runtimeLock, statePath: realState, runtimePath: realRuntime, runtimeID: id, records: map[string]resourceRecord{}}
	if e = j.recover(); e != nil {
		j.close()
		return nil, e
	}
	return j, nil
}
func rootSync(root *os.Root) error {
	f, e := root.Open(".")
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
func writePrivate(root *os.Root, name string, data []byte) error {
	f, e := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(data)
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e == nil {
		e = closeErr
	}
	return e
}
func (j *journal) persist(r resourceRecord, initial bool) error {
	data, e := json.Marshal(r)
	if e != nil {
		return e
	}
	name := r.ExecutionID + ".json"
	if initial {
		e = writePrivate(j.state, name, data)
	} else {
		temp := "update-" + rand.Text()
		e = writePrivate(j.state, temp, data)
		if e == nil {
			e = j.state.Rename(temp, name)
		}
		if e != nil {
			_ = j.state.Remove(temp)
		}
	}
	if e == nil {
		e = rootSync(j.state)
	}
	if e != nil {
		j.poisoned = true
		return e
	}
	j.records[r.ExecutionID] = r
	return nil
}
func (j *journal) budget() error {
	if j.poisoned || len(j.records) >= journalRecords {
		return errors.New("journal unavailable")
	}
	f, e := j.state.Open(".")
	if e != nil {
		return e
	}
	entries, e := f.Readdirnames(journalRecords + 4)
	f.Close()
	if e != nil && e != io.EOF {
		return e
	}
	if len(entries) > journalRecords+2 {
		return errors.New("journal full")
	}
	var size int64
	for _, entry := range entries {
		info, e := j.state.Lstat(entry)
		if e != nil {
			return e
		}
		size += info.Size()
	}
	if size >= journalBytes {
		return errors.New("journal full")
	}
	return diskBudget(j.state)
}
func (j *journal) allocate(id string) (*allocation, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if e := j.budget(); e != nil {
		return nil, errors.Join(errAllocationRejected, e)
	}
	r := resourceRecord{Version: 1, ExecutionID: id, AllocationID: rand.Text(), Name: rand.Text(), Runtime: j.runtimeID, Directories: map[string]identity{}}
	// The durable intent exists before even the first mkdir. Unidentified objects
	// left by a crash are quarantined, never guessed from a name prefix.
	if e := j.persist(r, true); e != nil {
		return nil, e
	}
	if e := j.runtime.Mkdir(r.Name, 0700); e != nil {
		return nil, e
	}
	if e := rootSync(j.runtime); e != nil {
		return nil, e
	}
	root, e := j.runtime.OpenRoot(r.Name)
	if e != nil {
		return nil, e
	}
	a := &allocation{record: r, root: root, workdir: filepath.Join(j.runtimePath, r.Name, "workdir"), staging: filepath.Join(j.runtimePath, r.Name, "staging"), control: filepath.Join(j.runtimePath, r.Name, "control")}
	failed := true
	defer func() {
		if failed {
			root.Close()
		}
	}()
	info, e := root.Stat(".")
	if e != nil {
		return nil, e
	}
	r.Directories["."], e = fileIdentity(info)
	if e != nil {
		return nil, e
	}
	if e = j.persist(r, false); e != nil {
		return nil, e
	}
	for _, name := range []string{"workdir", "staging", "control"} {
		if e = root.Mkdir(name, 0700); e != nil {
			return nil, e
		}
		if e = rootSync(root); e != nil {
			return nil, e
		}
		info, e = root.Stat(name)
		if e != nil {
			return nil, e
		}
		r.Directories[name], e = fileIdentity(info)
		if e != nil {
			return nil, e
		}
		if e = j.persist(r, false); e != nil {
			return nil, e
		}
	}
	a.record = r
	failed = false
	return a, nil
}
func (j *journal) launchIntent(a *allocation) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	r := j.records[a.record.ExecutionID]
	r.OwnerLaunchIntent = true
	err := j.persist(r, false)
	a.record = r
	return err
}
func (j *journal) owner(a *allocation, p processIdentity) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	r := j.records[a.record.ExecutionID]
	r.Owner = &p
	e := j.persist(r, false)
	a.record = r
	return e
}
func (j *journal) markClean(a *allocation) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	r := j.records[a.record.ExecutionID]
	r.OwnerClean = true
	e := j.persist(r, false)
	a.record = r
	return e
}
func (j *journal) quarantine(a *allocation) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, ok := j.records[a.record.ExecutionID]
	if ok {
		r.Quarantined = true
		_ = j.persist(r, false)
	}
}
func sameIdentity(root *os.Root, name string, id identity) bool {
	info, e := root.Lstat(name)
	if e != nil || !info.IsDir() {
		return false
	}
	actual, e := fileIdentity(info)
	return e == nil && actual == id
}
func (j *journal) clean(a *allocation, deadline time.Time) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, ok := j.records[a.record.ExecutionID]
	if !ok {
		return os.ErrNotExist
	}
	if (r.Owner != nil || r.OwnerLaunchIntent) && !r.OwnerClean {
		return errors.New("owner cleanup unconfirmed")
	}
	if r.Runtime != j.runtimeID || !sameIdentity(j.runtime, r.Name, r.Directories["."]) {
		return errors.New("allocation identity changed")
	}
	if time.Now().After(deadline) {
		return errors.New("cleanup deadline")
	}
	// OpenRoot pins the verified directory. Recursive deletion is FD-anchored,
	// bounded, never follows symlinks, and never scans sibling/prefix paths.
	for _, name := range []string{"workdir", "staging", "control"} {
		id, registered := r.Directories[name]
		if !registered {
			if _, e := a.root.Lstat(name); !os.IsNotExist(e) {
				return errors.New("unregistered directory")
			}
			continue
		}
		if _, e := a.root.Lstat(name); os.IsNotExist(e) {
			continue
		}
		if !sameIdentity(a.root, name, id) {
			return errors.New("directory identity changed")
		}
		child, e := a.root.OpenRoot(name)
		if e != nil {
			return e
		}
		info, e := child.Stat(".")
		actual, _ := fileIdentity(info)
		if e != nil || actual != id {
			child.Close()
			return os.ErrPermission
		}
		e = removeContents(child, deadline, 0)
		child.Close()
		if e != nil {
			return e
		}
		if !sameIdentity(a.root, name, id) {
			return os.ErrPermission
		}
		if e = a.root.Remove(name); e != nil {
			return e
		}
	}
	if e := rootSync(a.root); e != nil {
		return e
	}
	if !sameIdentity(j.runtime, r.Name, r.Directories["."]) {
		return os.ErrPermission
	}
	if e := j.runtime.Remove(r.Name); e != nil {
		return e
	}
	if e := rootSync(j.runtime); e != nil {
		return e
	}
	if e := j.state.Remove(r.ExecutionID + ".json"); e != nil {
		return e
	}
	if e := rootSync(j.state); e != nil {
		j.poisoned = true
		return e
	}
	delete(j.records, r.ExecutionID)
	return nil
}

// Bound memory, nesting and elapsed cleanup work even for a workload-created
// tree with millions of entries. Kernel I/O may still stall; the adapter's
// independent deadline then retains the admission instead of spawning retries.
func removeContents(root *os.Root, deadline time.Time, depth int) error {
	if depth > 256 || !time.Now().Before(deadline) {
		return errors.New("cleanup deadline")
	}
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		entries, readErr := f.Readdirnames(128)
		for _, entry := range entries {
			if !time.Now().Before(deadline) {
				return errors.New("cleanup deadline")
			}
			info, err := root.Lstat(entry)
			if err != nil {
				return err
			}
			if info.IsDir() {
				id, err := fileIdentity(info)
				if err != nil {
					return err
				}
				child, err := root.OpenRoot(entry)
				if err != nil {
					return err
				}
				pinned, err := child.Stat(".")
				actual, _ := fileIdentity(pinned)
				if err != nil || id != actual {
					child.Close()
					return os.ErrPermission
				}
				err = removeContents(child, deadline, depth+1)
				child.Close()
				if err != nil {
					return err
				}
				if !sameIdentity(root, entry, id) {
					return os.ErrPermission
				}
			}
			if err := root.Remove(entry); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			return rootSync(root)
		}
		if readErr != nil {
			return readErr
		}
	}
}
func (j *journal) recover() error {
	f, e := j.state.Open(".")
	if e != nil {
		return e
	}
	entries, e := f.Readdirnames(journalRecords + 4)
	f.Close()
	if e != nil && e != io.EOF {
		return e
	}
	if len(entries) > journalRecords+2 {
		return errors.New("journal full")
	}
	for _, entry := range entries {
		if entry == "lock" {
			continue
		}
		if !strings.HasSuffix(entry, ".json") {
			j.poisoned = true
			continue
		}
		file, e := j.state.Open(entry)
		if e != nil {
			return e
		}
		info, e := file.Stat()
		if e != nil {
			file.Close()
			return e
		}
		id, e := fileIdentity(info)
		if e != nil || info.Mode().Perm() != 0600 || !info.Mode().IsRegular() || id.UID != uint32(os.Geteuid()) {
			file.Close()
			return os.ErrPermission
		}
		data, e := io.ReadAll(io.LimitReader(file, 16385))
		file.Close()
		if e != nil || len(data) > 16384 {
			return errors.New("invalid journal")
		}
		var r resourceRecord
		if json.Unmarshal(data, &r) != nil || r.Version != 1 || uuid.Validate(r.ExecutionID) != nil || entry != r.ExecutionID+".json" || r.Name == "" || filepath.Base(r.Name) != r.Name || r.Name == "." || r.Name == ".." || filepath.IsAbs(r.Name) || r.AllocationID == "" {
			return errors.New("invalid journal")
		}
		j.records[r.ExecutionID] = r
	}
	runtimeFile, e := j.runtime.Open(".")
	if e != nil {
		return e
	}
	runtimeEntries, e := runtimeFile.Readdirnames(journalRecords + 2)
	runtimeFile.Close()
	if e != nil && e != io.EOF {
		return e
	}
	known := make(map[string]bool, len(j.records))
	for _, r := range j.records {
		known[r.Name] = true
	}
	for _, entry := range runtimeEntries {
		if entry != "lock" && !known[entry] {
			j.poisoned = true
		}
	}
	for _, r := range j.records {
		if r.Quarantined || r.Runtime != j.runtimeID {
			continue
		}
		if _, e := j.runtime.Lstat(r.Name); os.IsNotExist(e) {
			// A missing allocation is safe only before owner launch or after durable CLEAN.
			if (r.Owner == nil && !r.OwnerLaunchIntent) || r.OwnerClean {
				if e = j.state.Remove(r.ExecutionID + ".json"); e != nil {
					return e
				}
				delete(j.records, r.ExecutionID)
			}
			continue
		}
		if r.OwnerLaunchIntent && r.Owner == nil && !r.OwnerClean {
			r.Quarantined = true
			_ = j.persist(r, false)
			continue
		}
		if r.Owner != nil {
			if !r.OwnerClean || !ownerGone(*r.Owner) {
				r.Quarantined = true
				_ = j.persist(r, false)
				continue
			}
		}
		root, e := j.runtime.OpenRoot(r.Name)
		if e != nil {
			continue
		}
		a := &allocation{record: r, root: root}
		e = j.clean(a, time.Now().Add(CleanupSeconds*time.Second))
		root.Close()
		if e != nil {
			r.Quarantined = true
			_ = j.persist(r, false)
		}
	}
	return rootSync(j.state)
}
func (j *journal) residueCount() int { j.mu.Lock(); defer j.mu.Unlock(); return len(j.records) }
func (j *journal) health() (records int, poisoned bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.records), j.poisoned
}

// rootsMatch checks that managed owners will see the same roots by name as
// the dispatcher has pinned. It does not recover or disturb active records.
func (j *journal) rootsMatch() bool {
	for _, entry := range []struct {
		path string
		root *os.Root
	}{{j.statePath, j.state}, {j.runtimePath, j.runtime}} {
		named, err := os.Stat(entry.path)
		if err != nil {
			return false
		}
		pinned, err := entry.root.Stat(".")
		if err != nil || !os.SameFile(named, pinned) {
			return false
		}
	}
	return true
}
func (j *journal) close() {
	if j.runtimeLock != nil {
		j.runtimeLock.Close()
	}
	if j.runtime != nil {
		j.runtime.Close()
	}
	if j.lock != nil {
		j.lock.Close()
	}
	if j.state != nil {
		j.state.Close()
	}
}
