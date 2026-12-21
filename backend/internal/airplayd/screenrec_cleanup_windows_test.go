//go:build windows

package airplayd

import (
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// TestScreenRecorderMP4RemovesLockedMKVAfterRelease guards the cleanup of the
// Matroska work file when another program (a player, Explorer's preview pane)
// still has it open as the MP4 conversion finishes: the MP4 is published at
// once, the locked work file stays for now, and it disappears as soon as the
// other program closes it.
func TestScreenRecorderMP4RemovesLockedMKVAfterRelease(t *testing.T) {
	r, clock := newTestRecorder(t)
	r.workFileRetryEvery = 20 * time.Millisecond
	r.workFileRetryFor = 5 * time.Second
	fx := loadRecordFixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		close(started)
		<-release
		return record.Stats{Bytes: 4096, DurationMs: 150, Blocks: 7}, nil
	}
	path, err := r.Start(recordOptions{source: recordSourceAirPlay, withAudio: true, format: recordFormatMP4})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	mkvPath := strings.TrimSuffix(path, ".mp4") + ".mkv"
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(33 * time.Millisecond)

	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	<-started

	// The capture is closed now; hold the MKV open without delete sharing, as
	// Windows players do.
	name, err := windows.UTF16PtrFromString(mkvPath)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("locking the Matroska work file: %v", err)
	}
	locked := true
	t.Cleanup(func() {
		if locked {
			_ = windows.CloseHandle(handle)
		}
	})

	close(release)
	st := waitNotConverting(t, r)
	if st.Active || st.Converting || st.Seq != 1 || st.Path != path || st.Bytes != 4096 || st.Note != "" {
		t.Fatalf("settled status = %+v, want the MP4 with no note", st)
	}
	// The work file is still held open, so it stays for now.
	if _, err := os.Stat(mkvPath); err != nil {
		t.Fatalf("locked work file vanished before release: %v", err)
	}

	// Releasing the lock lets the background retry remove the work file.
	if err := windows.CloseHandle(handle); err != nil {
		t.Fatalf("releasing the Matroska work file: %v", err)
	}
	locked = false
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := os.Stat(mkvPath)
		if os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("work file was not removed after release: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.cleanupWG.Wait()
	r.Close()
}

// TestScreenRecorderMP4CleanupGivesUpOnPermanentlyLockedMKV guards the retry
// bound: a work file held open longer than the retry window is left in place
// and the recorder stops trying.
func TestScreenRecorderMP4CleanupGivesUpOnPermanentlyLockedMKV(t *testing.T) {
	r, clock := newTestRecorder(t)
	r.workFileRetryEvery = 10 * time.Millisecond
	r.workFileRetryFor = 60 * time.Millisecond
	fx := loadRecordFixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		close(started)
		<-release
		return record.Stats{Bytes: 4096, DurationMs: 150, Blocks: 7}, nil
	}
	path, err := r.Start(recordOptions{source: recordSourceAirPlay, withAudio: true, format: recordFormatMP4})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	mkvPath := strings.TrimSuffix(path, ".mp4") + ".mkv"
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(33 * time.Millisecond)

	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	<-started
	name, err := windows.UTF16PtrFromString(mkvPath)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("locking the Matroska work file: %v", err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(handle) })
	close(release)

	st := waitNotConverting(t, r)
	if st.Path != path || st.Seq != 1 {
		t.Fatalf("settled status = %+v, want the MP4", st)
	}
	// The retry window elapses and the goroutine gives up.
	done := make(chan struct{})
	go func() {
		r.cleanupWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("work file cleanup did not give up within its retry window")
	}
	if _, err := os.Stat(mkvPath); err != nil {
		t.Fatalf("locked work file removed while held open: %v", err)
	}
}
