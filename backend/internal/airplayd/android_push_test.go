package airplayd

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/adb"
	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/scrcpy"
)

var errTestPush = errors.New("adb push: device offline")

// pushTestSession builds a live-looking manager whose control socket records
// SCAN_FILE messages (type 22) sent by PushFiles.
func pushTestSession(t *testing.T) (*androidManager, chan string) {
	t.Helper()
	am := newAndroidManager(log.New(io.Discard, "", 0), nil, newRuntimeState(), nil, nil, nil, nil)
	am.client = &adb.Client{Path: "adb"}
	vClient, vServer := net.Pipe()
	cClient, cServer := net.Pipe()
	sess := scrcpy.NewSessionWithConns(vClient, cClient, scrcpy.Info{
		DeviceName: "TestDevice", Codec: "h264", Width: 1080, Height: 1920,
	})
	t.Cleanup(func() {
		_ = sess.Close()
		_ = vServer.Close()
		_ = cServer.Close()
	})
	am.mu.Lock()
	am.phase = androidLive
	am.sess = sess
	am.serial = "R58M12345"
	am.mu.Unlock()

	scanned := make(chan string, 16)
	go func() {
		for {
			var head [1]byte
			if _, err := io.ReadFull(cServer, head[:]); err != nil {
				return
			}
			if head[0] != 22 {
				return
			}
			var lenBuf [4]byte
			if _, err := io.ReadFull(cServer, lenBuf[:]); err != nil {
				return
			}
			path := make([]byte, binary.BigEndian.Uint32(lenBuf[:]))
			if _, err := io.ReadFull(cServer, path); err != nil {
				return
			}
			scanned <- string(path)
		}
	}()
	return am, scanned
}

func pushAPIRequest(t *testing.T, h http.Handler, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/api/android/push", strings.NewReader(body))
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAndroidPushAPIPushesFilesAndScans(t *testing.T) {
	am, scanned := pushTestSession(t)
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", am, nil, nil, nil)

	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	goodA, goodB := write("photo.jpg"), write("note.txt")
	bad := write("bad.bin")
	sub := filepath.Join(dir, "folder")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing.txt")

	var pushed []string
	oldPush := adbPushFile
	adbPushFile = func(ctx context.Context, client *adb.Client, serial, local, remote string) error {
		pushed = append(pushed, serial+"|"+local+"|"+remote)
		if filepath.Base(local) == "bad.bin" {
			return errTestPush
		}
		return nil
	}
	t.Cleanup(func() { adbPushFile = oldPush })

	body, _ := json.Marshal(map[string]any{"paths": []string{goodA, bad, sub, missing, goodB}})
	rec := pushAPIRequest(t, h, http.MethodPost, string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("push = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK     bool     `json:"ok"`
		Pushed []string `json:"pushed"`
		Failed []struct {
			Path  string `json:"path"`
			Error string `json:"error"`
		} `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v (%s)", err, rec.Body.String())
	}
	if !resp.OK || len(resp.Pushed) != 2 || resp.Pushed[0] != "photo.jpg" || resp.Pushed[1] != "note.txt" {
		t.Fatalf("pushed = %v, want photo.jpg and note.txt", resp.Pushed)
	}
	if len(resp.Failed) != 3 {
		t.Fatalf("failed = %+v, want 3 entries (bad, folder, missing)", resp.Failed)
	}
	for _, f := range resp.Failed {
		if f.Error == "" {
			t.Fatalf("failure without a reason: %+v", f)
		}
	}
	if len(pushed) != 3 {
		t.Fatalf("adb push calls = %v, want 3 (folder and missing never reach adb)", pushed)
	}
	wantPushed := "R58M12345|" + goodA + "|/sdcard/Download/photo.jpg"
	if pushed[0] != wantPushed {
		t.Fatalf("first push = %q, want %q", pushed[0], wantPushed)
	}
	if !strings.HasSuffix(pushed[1], "|"+filepath.Join(dir, "bad.bin")+"|/sdcard/Download/bad.bin") {
		t.Fatalf("second push = %q", pushed[1])
	}

	// Each pushed file gets a SCAN_FILE control message so it appears in the
	// gallery and file apps.
	for _, want := range []string{"/sdcard/Download/photo.jpg", "/sdcard/Download/note.txt"} {
		select {
		case got := <-scanned:
			if got != want {
				t.Fatalf("scan path = %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no SCAN_FILE message for %s", want)
		}
	}
}

func TestAndroidPushAPIRejectsBadRequests(t *testing.T) {
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}

	// No session: a valid request is a conflict, not a crash.
	idle := newAndroidManager(log.New(io.Discard, "", 0), nil, newRuntimeState(), nil, nil, nil, nil)
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", idle, nil, nil, nil)
	if rec := pushAPIRequest(t, h, http.MethodPost, `{"paths":["C:\\a.txt"]}`); rec.Code != http.StatusConflict {
		t.Fatalf("push without a session = %d, want 409: %s", rec.Code, rec.Body.String())
	}

	am, _ := pushTestSession(t)
	h = apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", am, nil, nil, nil)
	if rec := pushAPIRequest(t, h, http.MethodGet, ``); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET push = %d, want 405", rec.Code)
	}
	if rec := pushAPIRequest(t, h, http.MethodPost, `{"paths":[]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty paths = %d, want 400", rec.Code)
	}
	if rec := pushAPIRequest(t, h, http.MethodPost, `{"paths":["a"],"extra":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d, want 400", rec.Code)
	}
	if rec := pushAPIRequest(t, h, http.MethodPost, `not json`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json = %d, want 400", rec.Code)
	}
	paths := make([]string, maxAndroidPushFiles+1)
	for i := range paths {
		paths[i] = `C:\x.txt`
	}
	over, _ := json.Marshal(map[string]any{"paths": paths})
	if rec := pushAPIRequest(t, h, http.MethodPost, string(over)); rec.Code != http.StatusBadRequest {
		t.Fatalf("too many paths = %d, want 400", rec.Code)
	}
}
