package scrcpy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/adb"
)

// The stale-forward registry records the adb reverse tunnels MirrPane itself
// created (serial, local port and the scid remote socket). Start only ever
// removes forwards listed here, so a forward owned by a live scrcpy CLI
// session — or by another MirrPane instance still running — is never deleted.
// Records also carry the owning PID and creation time so a crashed session's
// leftover forward is cleaned up on the next Start, while a record whose PID
// was recycled is not mistaken for a live owner.
const (
	// forwardRegistryEnv overrides the registry file location (tests).
	forwardRegistryEnv = "MIRRPANE_SCRCPY_FORWARD_REGISTRY"
	// forwardRegistryFileName is the per-user registry under the cache dir.
	forwardRegistryFileName = "scrcpy-forwards.json"
	// forwardRegistryLockTimeout bounds waiting for the cross-process lock.
	// A contended lock must never hold a new session: after this the registry
	// update proceeds unlocked (a lost update only costs a later cleanup).
	forwardRegistryLockTimeout = 500 * time.Millisecond
	// forwardRegistryStaleLock is the age after which a leftover lock file is
	// assumed to belong to a crashed process and broken.
	forwardRegistryStaleLock = 5 * time.Second
	// forwardCleanupTimeout bounds the background stale-forward cleanup so its
	// goroutine and adb child always finish.
	forwardCleanupTimeout = 10 * time.Second
	// forwardRemoveTimeout bounds one `adb forward --remove` call.
	forwardRemoveTimeout = 3 * time.Second
)

type forwardRecord struct {
	Serial  string    `json:"serial"`
	Port    int       `json:"port"`
	Remote  string    `json:"remote,omitempty"`
	PID     int       `json:"pid"`
	Created time.Time `json:"created"`
}

type forwardRegistry struct {
	Version  int             `json:"version"`
	Forwards []forwardRecord `json:"forwards"`
}

type forwardKey struct {
	serial string
	port   int
	remote string
}

var (
	// forwardRegistryMu serialises registry access inside this process.
	forwardRegistryMu sync.Mutex
	// activeMu guards activeForwards, separately from forwardRegistryMu so
	// cleanup, which holds forwardRegistryMu, can test liveness without
	// re-entering the registry lock.
	activeMu sync.Mutex
	// activeForwards holds the records this process created and has not yet
	// removed. A record written by an earlier run that happened to share our
	// (reused) PID is not in this set and is therefore still stale.
	activeForwards = map[forwardKey]struct{}{}
)

// forwardRegistryPath returns the registry file, honouring the test override.
func forwardRegistryPath() string {
	if p := strings.TrimSpace(os.Getenv(forwardRegistryEnv)); p != "" {
		return p
	}
	dir, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "MirrPane", forwardRegistryFileName)
}

// loadForwardRegistry reads the registry, treating a missing or malformed file
// as empty and dropping records that could never name a forward. Best-effort:
// a corrupt registry must never block a session.
func loadForwardRegistry(path string) forwardRegistry {
	reg := forwardRegistry{Version: 1}
	data, err := os.ReadFile(path)
	if err != nil {
		return reg
	}
	var loaded forwardRegistry
	if err := json.Unmarshal(data, &loaded); err != nil {
		return reg
	}
	for _, rec := range loaded.Forwards {
		if rec.Serial == "" || rec.Port < 1 || rec.Port > 65535 {
			continue
		}
		reg.Forwards = append(reg.Forwards, rec)
	}
	return reg
}

// saveForwardRegistry atomically replaces the registry file.
func saveForwardRegistry(path string, reg forwardRegistry) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	reg.Version = 1
	data, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".scrcpy-forwards-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// lockForwardRegistryFile takes a best-effort cross-process lock beside the
// registry file. The returned function releases it. When the lock cannot be
// acquired before the timeout the caller proceeds unlocked rather than delay a
// new session.
func lockForwardRegistryFile(lockPath string) func() {
	_ = os.MkdirAll(filepath.Dir(lockPath), 0o755)
	deadline := time.Now().Add(forwardRegistryLockTimeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > forwardRegistryStaleLock {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return func() {}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// withForwardRegistry runs fn under the in-process mutex and the best-effort
// file lock, passing it the registry path.
func withForwardRegistry(fn func(path string)) {
	forwardRegistryMu.Lock()
	defer forwardRegistryMu.Unlock()
	path := forwardRegistryPath()
	unlock := lockForwardRegistryFile(path + ".lock")
	defer unlock()
	fn(path)
}

// registerForward records a forward this process just created. Failures are
// deliberately ignored: the session continues without cleanup bookkeeping
// rather than failing over a cache-directory problem.
func registerForward(serial string, port int, remote string) {
	if serial == "" || port <= 0 {
		return
	}
	key := forwardKey{serial: serial, port: port, remote: remote}
	activeMu.Lock()
	activeForwards[key] = struct{}{}
	activeMu.Unlock()

	withForwardRegistry(func(path string) {
		reg := loadForwardRegistry(path)
		kept := reg.Forwards[:0]
		for _, rec := range reg.Forwards {
			if rec.Serial == serial && rec.Port == port && rec.Remote == remote {
				continue
			}
			kept = append(kept, rec)
		}
		reg.Forwards = append(kept, forwardRecord{
			Serial:  serial,
			Port:    port,
			Remote:  remote,
			PID:     os.Getpid(),
			Created: time.Now().UTC(),
		})
		_ = saveForwardRegistry(path, reg)
	})
}

// deactivateForward marks this process's record as no longer owned by a live
// session without touching the persisted registry. It is used when removing
// the forward failed: the record stays so a later Start retries the cleanup,
// but the current process must not keep treating it as live.
func deactivateForward(serial string, port int, remote string) {
	activeMu.Lock()
	for k := range activeForwards {
		if k.serial == serial && k.port == port && (remote == "" || k.remote == remote) {
			delete(activeForwards, k)
		}
	}
	activeMu.Unlock()
}

// unregisterForward forgets a forward record. remote may be empty to forget
// every record for serial/port.
func unregisterForward(serial string, port int, remote string) {
	deactivateForward(serial, port, remote)

	withForwardRegistry(func(path string) {
		reg := loadForwardRegistry(path)
		kept := reg.Forwards[:0]
		changed := false
		for _, rec := range reg.Forwards {
			if rec.Serial == serial && rec.Port == port && (remote == "" || rec.Remote == remote) {
				changed = true
				continue
			}
			kept = append(kept, rec)
		}
		if changed {
			reg.Forwards = kept
			_ = saveForwardRegistry(path, reg)
		}
	})
}

// forwardRecordLive reports whether rec belongs to a session that is still
// running: this process's active session, or another live process.
func forwardRecordLive(rec forwardRecord) bool {
	if rec.PID == os.Getpid() {
		activeMu.Lock()
		_, ok := activeForwards[forwardKey{serial: rec.Serial, port: rec.Port, remote: rec.Remote}]
		activeMu.Unlock()
		return ok
	}
	return processAlive(rec.PID, rec.Created)
}

type staleForward struct {
	rec   forwardRecord
	local string
}

// cleanupStaleForwards removes forwards this app recorded creating on serial
// that are no longer owned by a live session, using the forward list snapshot
// entries taken by Start. It never touches:
//   - forwards absent from the registry (another scrcpy CLI's or tool's),
//   - the forward this Start just created (activeRemote),
//   - forwards whose registered port now carries a different remote socket
//     (the port was reused by another tool after an adb server restart),
//   - records whose owning process is still alive.
//
// Records whose forward vanished or was replaced are pruned. Removal is
// best-effort: a failing `forward --remove` keeps its record so a later Start
// retries, and errors are never surfaced to the new session.
func cleanupStaleForwards(ctx context.Context, client *adb.Client, serial, activeRemote string, entries []adb.ForwardEntry) {
	if client == nil || serial == "" {
		return
	}

	type entryKey struct{ serial, local string }
	listed := make(map[entryKey]string, len(entries))
	for _, e := range entries {
		if e.Serial != serial {
			continue
		}
		listed[entryKey{e.Serial, e.Local}] = e.Remote
	}

	var stale []staleForward
	withForwardRegistry(func(path string) {
		reg := loadForwardRegistry(path)
		kept := make([]forwardRecord, 0, len(reg.Forwards))
		changed := false
		for _, rec := range reg.Forwards {
			if rec.Serial != serial {
				kept = append(kept, rec)
				continue
			}
			if activeRemote != "" && rec.Remote == activeRemote {
				// This Start's own tunnel — never touch it.
				kept = append(kept, rec)
				continue
			}
			if forwardRecordLive(rec) {
				// Another live session owns this record. The entries snapshot was
				// taken concurrently with session starts, so a live owner's new
				// forward may simply be missing from it; keep the record.
				kept = append(kept, rec)
				continue
			}
			local := "tcp:" + strconv.Itoa(rec.Port)
			remote, ok := listed[entryKey{rec.Serial, local}]
			if !ok {
				// The forward is gone (adb server restarted, entry removed
				// externally): forget the record.
				changed = true
				continue
			}
			if rec.Remote != "" && remote != rec.Remote {
				// The port now belongs to a different forward.
				changed = true
				continue
			}
			stale = append(stale, staleForward{rec: rec, local: local})
		}
		if changed {
			reg.Forwards = kept
			_ = saveForwardRegistry(path, reg)
		}
	})

	for _, s := range stale {
		if ctx.Err() != nil {
			return
		}
		rmCtx, cancel := context.WithTimeout(ctx, forwardRemoveTimeout)
		err := client.ForwardRemove(rmCtx, s.rec.Serial, s.local)
		cancel()
		if err == nil || isForwardNotFound(err) {
			unregisterForward(s.rec.Serial, s.rec.Port, s.rec.Remote)
		}
	}
}

// isForwardNotFound reports adb's "listener 'tcp:N' not found" answer to
// `adb forward --remove`, which means the tunnel is already gone.
func isForwardNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "no such")
}

// startStaleForwardCleanup kicks the registry-driven cleanup in the background
// so it never delays or fails a new session.
func startStaleForwardCleanup(client *adb.Client, serial, activeRemote string, entries []adb.ForwardEntry) {
	if client == nil || serial == "" {
		return
	}
	snapshot := append([]adb.ForwardEntry(nil), entries...)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), forwardCleanupTimeout)
		defer cancel()
		cleanupStaleForwards(ctx, client, serial, activeRemote, snapshot)
	}()
}
