package airplayd

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// A stalled disk write on the recording worker must not stall the frame
// producer, the audio producer, the wall-clock tick or Status: those only
// enqueue work and read the queue counters.
func TestScreenRecorderWriteDoesNotBlockOnSlowDisk(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	r.workerHook = func(item recordWork) {
		if item.kind == recordWorkVideo {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	}
	if _, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid, withAudio: true}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	written := make(chan struct{})
	go func() {
		r.WriteVideo(fx.aus[0], true) // creates the worker and queues the IDR
		close(written)
	}()
	select {
	case <-written:
	case <-time.After(2 * time.Second):
		t.Fatal("WriteVideo blocked starting the recording worker")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the recording worker never reached the writer")
	}

	// The worker is stuck inside the first video write. Every producer-side
	// call must still return promptly.
	*clock = clock.Add(33 * time.Millisecond)
	fast := make(chan struct{})
	go func() {
		r.WriteVideo(fx.aus[1], true)
		*clock = clock.Add(20 * time.Millisecond)
		r.WriteAudio(make([]int16, 1920), 48000, 2)
		r.tick()
		if st := r.Status(); !st.Active || st.Bytes == 0 {
			t.Errorf("active status while the worker is stalled = %+v", st)
		}
		close(fast)
	}()
	select {
	case <-fast:
	case <-time.After(2 * time.Second):
		t.Fatal("producers or Status blocked behind the stalled recording worker")
	}
	close(release)
	r.waitRecording()
	if st := r.Status(); !st.Active || st.Note != "" {
		t.Fatalf("active status after the stall cleared = %+v", st)
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st := r.Status()
	if st.Active || st.Seq != 1 || st.Path == "" || st.Note != "" {
		t.Fatalf("finished status = %+v", st)
	}
	rec := parseRecordingFile(t, st.Path)
	var video, audio int
	for _, b := range rec.blocks {
		switch b.track {
		case 1:
			video++
		case 2:
			audio++
		}
	}
	if video != 2 || audio != 1 {
		t.Fatalf("blocks = %+v, want 2 video and 1 audio", rec.blocks)
	}
}

// When the disk cannot keep up with the bounded queue, the items that did not
// fit are counted and reported: in the active Status note and in the final
// note, never silently dropped.
func TestScreenRecorderSlowDiskOverflowIsReported(t *testing.T) {
	r, clock := newTestRecorder(t)
	r.queueMaxItems = 2
	fx := loadRecordFixture(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	r.workerHook = func(recordWork) {
		once.Do(func() {
			close(entered)
			<-release
		})
	}
	if _, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid, withAudio: true}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.WriteVideo(fx.aus[0], true)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the recording worker never reached the writer")
	}
	pcm := make([]int16, 1920)
	*clock = clock.Add(33 * time.Millisecond)
	r.WriteVideo(fx.aus[1], true) // queued (1)
	*clock = clock.Add(20 * time.Millisecond)
	r.WriteAudio(pcm, 48000, 2) // queued (2)
	*clock = clock.Add(20 * time.Millisecond)
	r.WriteVideo(fx.aus[2], true) // overflow: dropped
	*clock = clock.Add(20 * time.Millisecond)
	r.WriteAudio(pcm, 48000, 2) // overflow: dropped

	st := r.Status()
	if !st.Active || !strings.Contains(st.Note, "磁碟寫入速度不足") ||
		!strings.Contains(st.Note, "1 個視訊畫面") || !strings.Contains(st.Note, "1 個音訊區塊") {
		t.Fatalf("active status after overflow = %+v, want a warning naming 1 video and 1 audio item", st)
	}

	close(release)
	r.waitRecording()
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st = r.Status()
	if st.Active || st.Seq != 1 || st.Path == "" {
		t.Fatalf("finished status = %+v", st)
	}
	if !strings.Contains(st.Note, "磁碟寫入速度不足") {
		t.Fatalf("finished note lost the overflow warning: %q", st.Note)
	}
	rec := parseRecordingFile(t, st.Path)
	var video, audio int
	for _, b := range rec.blocks {
		switch b.track {
		case 1:
			video++
		case 2:
			audio++
		}
	}
	if video != 2 || audio != 1 {
		t.Fatalf("blocks = %+v, want the queued 2 video and 1 audio blocks", rec.blocks)
	}
}

// Stop finalizes the file on the recording worker without holding r.mu: while
// the close is stuck on a slow disk, Status and the producers still return,
// and a new Start waits for the old recording to finish flushing before arming.
func TestScreenRecorderStopRunsOffLock(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	closeEntered := make(chan struct{})
	closeRelease := make(chan struct{})
	r.closeHook = func() {
		close(closeEntered)
		<-closeRelease
	}
	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid, withAudio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.WriteVideo(fx.aus[0], true)
	r.waitRecording()
	*clock = clock.Add(33 * time.Millisecond)

	stopDone := make(chan error, 1)
	go func() { stopDone <- r.Stop() }()
	select {
	case <-closeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not reach the worker's file close")
	}

	// r.mu is free while the worker is blocked closing the file.
	fast := make(chan struct{})
	go func() {
		_ = r.Status()
		r.WriteAudio(make([]int16, 1920), 48000, 2)
		r.WriteVideo(fx.aus[1], true)
		_ = r.Status()
		close(fast)
	}()
	select {
	case <-fast:
	case <-time.After(2 * time.Second):
		t.Fatal("Status or a producer blocked while Stop was closing the file")
	}

	// A Start during the finalize waits for it instead of interleaving.
	started := make(chan error, 1)
	startPath := make(chan string, 1)
	go func() {
		p, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid})
		startPath <- p
		started <- err
	}()
	select {
	case err := <-started:
		t.Fatalf("Start returned while the previous recording was still finalizing: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(closeRelease)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after the close completed")
	}
	select {
	case err := <-started:
		if err != nil {
			t.Fatalf("Start after finalize: %v", err)
		}
		if p := <-startPath; p == "" || p == path {
			t.Fatalf("second recording path = %q, want a fresh file", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not proceed after the finalize completed")
	}
	r.StopAuto("")

	// The first recording's result was published with Seq 1 before the second
	// one was armed; the empty second recording advances it to 2.
	st := r.Status()
	if st.Active || st.Seq != 2 {
		t.Fatalf("status after both recordings = %+v, want Seq 2", st)
	}
}
