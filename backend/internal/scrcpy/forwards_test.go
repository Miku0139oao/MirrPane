package scrcpy

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/adb"
)

func useForwardRegistry(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scrcpy-forwards.json")
	t.Setenv(forwardRegistryEnv, path)
	// Isolate the process-wide active set from records earlier tests created.
	activeMu.Lock()
	activeForwards = map[forwardKey]struct{}{}
	activeMu.Unlock()
	t.Cleanup(func() {
		activeMu.Lock()
		activeForwards = map[forwardKey]struct{}{}
		activeMu.Unlock()
	})
	return path
}

func TestForwardRegistryRoundTrip(t *testing.T) {
	path := useForwardRegistry(t)

	registerForward("SER1", 40001, "localabstract:scrcpy_aaaaaaaa")
	registerForward("SER1", 40002, "localabstract:scrcpy_bbbbbbbb")
	// Registering the same tunnel again does not duplicate its record.
	registerForward("SER1", 40001, "localabstract:scrcpy_aaaaaaaa")

	reg := loadForwardRegistry(path)
	if len(reg.Forwards) != 2 {
		t.Fatalf("registry has %d records, want 2: %+v", len(reg.Forwards), reg.Forwards)
	}
	byPort := map[int]forwardRecord{}
	for _, rec := range reg.Forwards {
		byPort[rec.Port] = rec
	}
	rec := byPort[40001]
	if rec.Serial != "SER1" || rec.Remote != "localabstract:scrcpy_aaaaaaaa" || rec.PID != os.Getpid() || rec.Created.IsZero() {
		t.Fatalf("record = %+v, want serial/remote/pid/created filled", rec)
	}

	unregisterForward("SER1", 40001, "localabstract:scrcpy_aaaaaaaa")
	reg = loadForwardRegistry(path)
	if len(reg.Forwards) != 1 || reg.Forwards[0].Port != 40002 {
		t.Fatalf("after unregister = %+v, want only port 40002", reg.Forwards)
	}

	// A malformed registry is treated as empty and the next write repairs it.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if reg := loadForwardRegistry(path); len(reg.Forwards) != 0 {
		t.Fatalf("corrupt registry loaded %+v, want empty", reg.Forwards)
	}
	registerForward("SER2", 40003, "localabstract:scrcpy_cccccccc")
	if reg := loadForwardRegistry(path); len(reg.Forwards) != 1 || reg.Forwards[0].Serial != "SER2" {
		t.Fatalf("registry after repair = %+v", reg.Forwards)
	}

	// Records that could never name a valid forward are dropped on load.
	raw, _ := json.Marshal(forwardRegistry{Forwards: []forwardRecord{
		{Serial: "", Port: 1, PID: 1},
		{Serial: "SER", Port: 0, PID: 1},
		{Serial: "SER", Port: 70000, PID: 1},
		{Serial: "SER", Port: 40010, Remote: "localabstract:scrcpy_dddddddd", PID: 1},
	}})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if reg := loadForwardRegistry(path); len(reg.Forwards) != 1 || reg.Forwards[0].Port != 40010 {
		t.Fatalf("invalid records not filtered: %+v", reg.Forwards)
	}

	unregisterForward("SER2", 40003, "localabstract:scrcpy_cccccccc")
}

// cleanupStaleForwards must remove only forwards MirrPane recorded creating on
// this serial whose owning process is gone. Live sessions, records for other
// serials, reused ports and unregistered (for example scrcpy CLI) forwards are
// left alone.
func TestCleanupStaleForwardsRemovesOnlyDeadOwnedForwards(t *testing.T) {
	path := useForwardRegistry(t)

	// One dead record for this serial that still exists in adb's forward list.
	dead := forwardRecord{Serial: "SER", Port: 40001, Remote: "localabstract:scrcpy_dead1", PID: 0}
	// One record created by this process and still active.
	registerForward("SER", 40002, "localabstract:scrcpy_live")
	// A record whose port now carries a different remote: another session
	// reused the port, so the record must be forgotten without removing it.
	reused := forwardRecord{Serial: "SER", Port: 40003, Remote: "localabstract:scrcpy_gone", PID: 0}
	// A record whose forward vanished from adb's list: forgotten, never removed.
	vanished := forwardRecord{Serial: "SER", Port: 40004, Remote: "localabstract:scrcpy_vanished", PID: 0}
	// A stale record for another serial: must be preserved for that serial.
	otherSerial := forwardRecord{Serial: "OTHER", Port: 40005, Remote: "localabstract:scrcpy_other", PID: 0}
	// The forward this Start just created, even if a stale record somehow
	// names the same remote socket: never removed.
	activeRemote := "localabstract:scrcpy_new"
	justCreated := forwardRecord{Serial: "SER", Port: 40006, Remote: activeRemote, PID: 0}

	if err := saveForwardRegistry(path, forwardRegistry{Forwards: []forwardRecord{
		dead, reused, vanished, otherSerial, justCreated,
		{Serial: "SER", Port: 40002, Remote: "localabstract:scrcpy_live", PID: os.Getpid()},
	}}); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	client, _, removedFile := newScrcpyMockADB(t, 45678)
	entries := []adb.ForwardEntry{
		{Serial: "SER", Local: "tcp:40001", Remote: "localabstract:scrcpy_dead1"},
		{Serial: "SER", Local: "tcp:40002", Remote: "localabstract:scrcpy_live"},
		{Serial: "SER", Local: "tcp:40003", Remote: "localabstract:scrcpy_foreign"},
		{Serial: "SER", Local: "tcp:40006", Remote: activeRemote},
		{Serial: "SER", Local: "tcp:40007", Remote: "localabstract:scrcpy_unregistered"},
		{Serial: "OTHER", Local: "tcp:40005", Remote: "localabstract:scrcpy_other"},
	}

	cleanupStaleForwards(context.Background(), client, "SER", activeRemote, entries)

	removedRaw, _ := os.ReadFile(removedFile)
	removed := strings.TrimSpace(string(removedRaw))
	if removed == "" {
		t.Fatal("no forward was removed; the dead owned forward should be")
	}
	lines := strings.Split(removed, "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "-s SER forward --remove tcp:40001") {
		t.Fatalf("removed forwards = %q, want only tcp:40001", lines)
	}

	reg := loadForwardRegistry(path)
	got := map[int]forwardRecord{}
	for _, rec := range reg.Forwards {
		got[rec.Port] = rec
	}
	if _, ok := got[40001]; ok {
		t.Error("dead record still in registry")
	}
	if rec, ok := got[40002]; !ok || rec.Remote != "localabstract:scrcpy_live" {
		t.Errorf("live own record missing: %+v", reg.Forwards)
	}
	if _, ok := got[40003]; ok {
		t.Error("reused-port record was not pruned")
	}
	if _, ok := got[40004]; ok {
		t.Error("vanished-forward record was not pruned")
	}
	if rec, ok := got[40005]; !ok || rec.Serial != "OTHER" {
		t.Errorf("other serial's record was dropped: %+v", reg.Forwards)
	}
	if rec, ok := got[40006]; !ok || rec.Remote != activeRemote {
		t.Errorf("active session's record was dropped: %+v", reg.Forwards)
	}
	unregisterForward("SER", 40002, "localabstract:scrcpy_live")
}

// A record this process created but deactivated (its forward removal failed)
// is no longer considered live by a later cleanup in the same process.
func TestDeactivatedForwardIsTreatedAsStale(t *testing.T) {
	path := useForwardRegistry(t)
	registerForward("SER", 41000, "localabstract:scrcpy_deactivated")
	deactivateForward("SER", 41000, "localabstract:scrcpy_deactivated")

	client, _, removedFile := newScrcpyMockADB(t, 45678)
	entries := []adb.ForwardEntry{{Serial: "SER", Local: "tcp:41000", Remote: "localabstract:scrcpy_deactivated"}}
	cleanupStaleForwards(context.Background(), client, "SER", "localabstract:scrcpy_active", entries)

	raw, _ := os.ReadFile(removedFile)
	if !strings.Contains(string(raw), "-s SER forward --remove tcp:41000") {
		t.Fatalf("deactivated forward was not removed: %q", string(raw))
	}
	for _, rec := range loadForwardRegistry(path).Forwards {
		if rec.Port == 41000 {
			t.Fatalf("deactivated record still in registry: %+v", rec)
		}
	}
}

// Starting a session cleans up a stale MirrPane forward recorded by a dead
// process, in the background, without touching an unregistered foreign scrcpy
// forward. The new forward is registered on Start and forgotten on Close.
func TestStartCleansRecordedStaleForwardInBackground(t *testing.T) {
	path := useForwardRegistry(t)

	stale := forwardRecord{Serial: "MOCK123", Port: 45679, Remote: "localabstract:scrcpy_oldstale", PID: 0}
	if err := saveForwardRegistry(path, forwardRegistry{Forwards: []forwardRecord{stale}}); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	port := startMockServer(t, false, func(vConn, aConn, cConn net.Conn) {
		var buf [1]byte
		_, _ = cConn.Read(buf[:])
	})
	client, _, removedFile := newScrcpyMockADB(t, port)
	t.Setenv("MOCK_SCRCPY_FORWARD_LIST", strings.Join([]string{
		"MOCK123 tcp:45679 localabstract:scrcpy_oldstale",
		"MOCK123 tcp:45680 localabstract:scrcpy_foreigncli",
	}, "\n")+"\n")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, err := Start(ctx, client, Options{Serial: "MOCK123"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// The new forward is recorded under this process.
	reg := loadForwardRegistry(path)
	var foundNew bool
	for _, rec := range reg.Forwards {
		if rec.Serial == "MOCK123" && rec.Port == port && strings.HasPrefix(rec.Remote, "localabstract:"+socketPrefix) {
			foundNew = true
		}
	}
	if !foundNew {
		t.Fatalf("new forward tcp:%d not registered: %+v", port, reg.Forwards)
	}

	// The stale forward is removed asynchronously; the foreign one never is.
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, _ := os.ReadFile(removedFile)
		if strings.Contains(string(raw), "tcp:45679") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stale forward tcp:45679 was not removed; removed file: %q", string(raw))
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Give a racing removal of the foreign forward time to show up.
	time.Sleep(100 * time.Millisecond)
	raw, _ := os.ReadFile(removedFile)
	if strings.Contains(string(raw), "tcp:45680") {
		t.Fatalf("foreign scrcpy forward was removed: %q", string(raw))
	}

	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reg = loadForwardRegistry(path)
	for _, rec := range reg.Forwards {
		if rec.Port == port && rec.Serial == "MOCK123" {
			t.Fatalf("Close left the session's forward record behind: %+v", reg.Forwards)
		}
	}
	raw, _ = os.ReadFile(removedFile)
	if !strings.Contains(string(raw), "tcp:"+strconv.Itoa(port)) {
		t.Fatalf("Close did not remove tcp:%d: %q", port, string(raw))
	}
}
