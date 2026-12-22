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
	"slices"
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
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", am, nil, nil, nil, nil)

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
	// The batch push fails as a whole, so the files fall back to one adb push
	// each and the per-file failure stays attributed to bad.bin.
	var batches [][]string
	oldMany := adbPushMany
	adbPushMany = func(ctx context.Context, client *adb.Client, serial string, locals []string, remoteDir string) error {
		batches = append(batches, append([]string(nil), locals...))
		return errors.New("adb push: device offline")
	}
	t.Cleanup(func() { adbPushMany = oldMany })

	body, _ := json.Marshal(map[string]any{"paths": []string{goodA, bad, sub, missing, goodB}})
	rec := pushAPIRequest(t, h, http.MethodPost, string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("push = %d: %s", rec.Code, rec.Body.String())
	}
	if len(batches) != 1 || !slices.Equal(batches[0], []string{goodA, bad, goodB}) {
		t.Fatalf("batch pushes = %v, want one batch of the three valid files", batches)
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
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", idle, nil, nil, nil, nil)
	if rec := pushAPIRequest(t, h, http.MethodPost, `{"paths":["C:\\a.txt"]}`); rec.Code != http.StatusConflict {
		t.Fatalf("push without a session = %d, want 409: %s", rec.Code, rec.Body.String())
	}

	am, _ := pushTestSession(t)
	h = apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", am, nil, nil, nil, nil)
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

// Several valid files travel in one batched adb push; while it runs the push
// progress is reported in /api/state and a second push is refused with 409.
func TestAndroidPushBatchesFilesAndReportsProgress(t *testing.T) {
	am, scanned := pushTestSession(t)
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", am, nil, nil, nil, nil)

	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b, c := write("a.txt"), write("b.txt"), write("c.txt")
	missing := filepath.Join(dir, "missing.txt")

	type batch struct {
		serial    string
		locals    []string
		remoteDir string
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var batches []batch
	oldMany := adbPushMany
	adbPushMany = func(ctx context.Context, client *adb.Client, serial string, locals []string, remoteDir string) error {
		batches = append(batches, batch{serial: serial, locals: append([]string(nil), locals...), remoteDir: remoteDir})
		close(entered)
		<-release
		return nil
	}
	t.Cleanup(func() { adbPushMany = oldMany })
	oldPush := adbPushFile
	adbPushFile = func(ctx context.Context, client *adb.Client, serial, local, remote string) error {
		t.Errorf("per-file push %s after a successful batch", local)
		return nil
	}
	t.Cleanup(func() { adbPushFile = oldPush })

	type outcome struct {
		res androidPushResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := am.PushFiles(context.Background(), []string{a, missing, b, c})
		done <- outcome{res, err}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the batch push never started")
	}
	// While the batch runs: the three valid files are counted (the missing
	// path was rejected before), nothing is done yet and the batch names what
	// is being sent.
	st := am.Status()
	if st.PushTotal != 3 || st.PushDone != 0 || st.PushCurrent != "3 個檔案" {
		t.Fatalf("progress while the batch runs = total %d done %d current %q, want 3/0/3 個檔案", st.PushTotal, st.PushDone, st.PushCurrent)
	}
	stateReq := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	stateReq.Host, stateReq.RemoteAddr = "127.0.0.1:54321", "127.0.0.1:1234"
	stateRec := httptest.NewRecorder()
	h.ServeHTTP(stateRec, stateReq)
	if !strings.Contains(stateRec.Body.String(), `"pushTotal":3`) || !strings.Contains(stateRec.Body.String(), `"pushCurrent":"3 個檔案"`) {
		t.Fatalf("/api/state lacks the push progress: %s", stateRec.Body.String())
	}

	// A second push while one is running is refused with a 409 and a message
	// the UI can show.
	body, _ := json.Marshal(map[string]any{"paths": []string{a}})
	if rec := pushAPIRequest(t, h, http.MethodPost, string(body)); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "正在傳送檔案") {
		t.Fatalf("concurrent push = %d %q, want 409 naming the running push", rec.Code, rec.Body.String())
	}

	close(release)
	out := <-done
	if out.err != nil {
		t.Fatalf("PushFiles: %v", out.err)
	}
	if !slices.Equal(out.res.Pushed, []string{"a.txt", "b.txt", "c.txt"}) || len(out.res.Failed) != 1 || out.res.Failed[0].Path != missing {
		t.Fatalf("result = %+v, want three pushed files and the missing one failed", out.res)
	}
	if len(batches) != 1 || batches[0].serial != "R58M12345" || batches[0].remoteDir != androidDownloadDir ||
		!slices.Equal(batches[0].locals, []string{a, b, c}) {
		t.Fatalf("batch = %+v, want one push of the three files to %s", batches, androidDownloadDir)
	}
	for _, want := range []string{"/sdcard/Download/a.txt", "/sdcard/Download/b.txt", "/sdcard/Download/c.txt"} {
		select {
		case got := <-scanned:
			if got != want {
				t.Fatalf("scan path = %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no SCAN_FILE message for %s", want)
		}
	}
	// The progress is cleared once the push finished.
	if st := am.Status(); st.PushTotal != 0 || st.PushDone != 0 || st.PushCurrent != "" {
		t.Fatalf("progress after completion = total %d done %d current %q, want cleared", st.PushTotal, st.PushDone, st.PushCurrent)
	}
}

// One dropped file goes straight to a per-file adb push (no batch), reports
// pushCurrent = its name with pushDone 0 then 1, and clears afterwards.
func TestAndroidPushSingleFileReportsProgress(t *testing.T) {
	am, scanned := pushTestSession(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldMany := adbPushMany
	adbPushMany = func(ctx context.Context, client *adb.Client, serial string, locals []string, remoteDir string) error {
		t.Errorf("batch push called for a single file: %v", locals)
		return nil
	}
	t.Cleanup(func() { adbPushMany = oldMany })
	var during apiAndroid
	oldPush := adbPushFile
	adbPushFile = func(ctx context.Context, client *adb.Client, serial, local, remote string) error {
		during = am.Status()
		return nil
	}
	t.Cleanup(func() { adbPushFile = oldPush })

	res, err := am.PushFiles(context.Background(), []string{p})
	if err != nil {
		t.Fatalf("PushFiles: %v", err)
	}
	if !slices.Equal(res.Pushed, []string{"note.txt"}) || len(res.Failed) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if during.PushTotal != 1 || during.PushDone != 0 || during.PushCurrent != "note.txt" {
		t.Fatalf("progress during the single push = total %d done %d current %q, want 1/0/note.txt", during.PushTotal, during.PushDone, during.PushCurrent)
	}
	if st := am.Status(); st.PushTotal != 0 || st.PushDone != 0 || st.PushCurrent != "" {
		t.Fatalf("progress after completion = %+v, want cleared", st)
	}
	select {
	case got := <-scanned:
		if got != "/sdcard/Download/note.txt" {
			t.Fatalf("scan path = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no SCAN_FILE message for note.txt")
	}
}

// When the batch fails, the files fall back to one adb push each and the
// progress advances per file.
func TestAndroidPushBatchFailureFallsBackPerFileWithProgress(t *testing.T) {
	am, _ := pushTestSession(t)
	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b := write("a.txt"), write("b.txt")
	oldMany := adbPushMany
	adbPushMany = func(ctx context.Context, client *adb.Client, serial string, locals []string, remoteDir string) error {
		return errors.New("batch refused")
	}
	t.Cleanup(func() { adbPushMany = oldMany })
	var seen []apiAndroid
	oldPush := adbPushFile
	adbPushFile = func(ctx context.Context, client *adb.Client, serial, local, remote string) error {
		seen = append(seen, am.Status())
		if filepath.Base(local) == "b.txt" {
			return errTestPush
		}
		return nil
	}
	t.Cleanup(func() { adbPushFile = oldPush })

	res, err := am.PushFiles(context.Background(), []string{a, b})
	if err != nil {
		t.Fatalf("PushFiles: %v", err)
	}
	if !slices.Equal(res.Pushed, []string{"a.txt"}) || len(res.Failed) != 1 || res.Failed[0].Path != b || res.Failed[0].Error == "" {
		t.Fatalf("result = %+v, want a.txt pushed and b.txt failed", res)
	}
	if len(seen) != 2 {
		t.Fatalf("per-file pushes = %d, want 2", len(seen))
	}
	if seen[0].PushTotal != 2 || seen[0].PushDone != 0 || seen[0].PushCurrent != "a.txt" {
		t.Fatalf("first per-file progress = total %d done %d current %q, want 2/0/a.txt", seen[0].PushTotal, seen[0].PushDone, seen[0].PushCurrent)
	}
	if seen[1].PushTotal != 2 || seen[1].PushDone != 1 || seen[1].PushCurrent != "b.txt" {
		t.Fatalf("second per-file progress = total %d done %d current %q, want 2/1/b.txt", seen[1].PushTotal, seen[1].PushDone, seen[1].PushCurrent)
	}
	if st := am.Status(); st.PushTotal != 0 || st.PushDone != 0 || st.PushCurrent != "" {
		t.Fatalf("progress after completion = %+v, want cleared", st)
	}
}
