package airplayd

import (
	"bytes"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
)

// fakeRecordEncoder stands in for the Media Foundation encoder in the worker
// tests. started and proceed let a test keep the worker busy while more
// pictures are submitted.
type fakeRecordEncoder struct {
	mu       sync.Mutex
	encoded  []int64
	flushed  int
	closed   bool
	hardware bool
	err      error
	started  chan int64
	proceed  chan struct{}
}

func (f *fakeRecordEncoder) Encode(frame decode.SystemFrame, ptsMs int64) ([]decode.EncodedPacket, error) {
	if f.started != nil {
		f.started <- ptsMs
	}
	if f.proceed != nil {
		<-f.proceed
	}
	f.mu.Lock()
	f.encoded = append(f.encoded, ptsMs)
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// One IDR slice in Annex-B form; the marker byte lets a test tell pictures
	// apart in the written samples.
	return []decode.EncodedPacket{{PTS: ptsMs, Keyframe: true, Data: []byte{0, 0, 0, 1, 0x65, byte(ptsMs) | 1}}}, nil
}

func (f *fakeRecordEncoder) Flush() ([]decode.EncodedPacket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushed++
	return []decode.EncodedPacket{{PTS: int64(f.flushed) * 1000, Data: []byte{0, 0, 0, 1, 0x41, 0xEE}}}, nil
}

func (f *fakeRecordEncoder) Close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

func (f *fakeRecordEncoder) Hardware() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hardware
}

func TestRecordEncoderDrainsAndFlushes(t *testing.T) {
	raw := &fakeRecordEncoder{}
	var mu sync.Mutex
	var got []recordSample
	re := newRecordEncoder(raw, func(s []recordSample) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, s...)
		return nil
	}, nil)
	f := testSystemFrame(decode.PixelNV12, 4, 2, 0)
	re.submit(f, 0)
	re.submit(f, 33)
	if err := re.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	raw.mu.Lock()
	encoded := append([]int64(nil), raw.encoded...)
	flushed, closed := raw.flushed, raw.closed
	raw.mu.Unlock()
	if len(encoded) != 2 || encoded[0] != 0 || encoded[1] != 33 {
		t.Fatalf("encoded pictures = %v, want [0 33]", encoded)
	}
	if !closed || flushed != 1 {
		t.Fatalf("closed=%v flushed=%d, want true/1", closed, flushed)
	}
	// Two pictures plus the flush packet, in order, converted to AVC samples.
	if len(got) != 3 {
		t.Fatalf("written samples = %d, want 3: %+v", len(got), got)
	}
	if got[0].ts != 0 || !got[0].keyframe || got[1].ts != 33 || got[2].ts != 1000 || got[2].keyframe {
		t.Fatalf("samples = %+v", got)
	}
	// The sample is length-prefixed AVC: 4-byte length + NAL unit.
	if want := []byte{0, 0, 0, 2, 0x65, 0x01}; !bytes.Equal(got[0].data, want) {
		t.Fatalf("first sample = %x, want %x", got[0].data, want)
	}
}

func TestRecordEncoderDropsOldestWaitingWhenBehind(t *testing.T) {
	raw := &fakeRecordEncoder{started: make(chan int64, 8), proceed: make(chan struct{})}
	re := newRecordEncoder(raw, func([]recordSample) error { return nil }, nil)
	f := testSystemFrame(decode.PixelNV12, 4, 2, 0)
	re.submit(f, 0)
	if ts := <-raw.started; ts != 0 {
		t.Fatalf("first encoded picture = %d, want 0", ts)
	}
	// The worker is busy with picture 0; the queue holds two and drops the
	// oldest waiting picture (10) when 30 arrives.
	re.submit(f, 10)
	re.submit(f, 20)
	re.submit(f, 30)
	raw.proceed <- struct{}{}
	if ts := <-raw.started; ts != 20 {
		t.Fatalf("second encoded picture = %d, want 20", ts)
	}
	raw.proceed <- struct{}{}
	if ts := <-raw.started; ts != 30 {
		t.Fatalf("third encoded picture = %d, want 30", ts)
	}
	raw.proceed <- struct{}{}
	if err := re.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	raw.mu.Lock()
	encoded := append([]int64(nil), raw.encoded...)
	raw.mu.Unlock()
	want := []int64{0, 20, 30}
	if len(encoded) != len(want) {
		t.Fatalf("encoded pictures = %v, want %v", encoded, want)
	}
	for i := range want {
		if encoded[i] != want[i] {
			t.Fatalf("encoded pictures = %v, want %v", encoded, want)
		}
	}
}

func TestRecordEncoderErrorStopsAndNotifies(t *testing.T) {
	boom := errors.New("boom")
	raw := &fakeRecordEncoder{err: boom}
	errCh := make(chan error, 1)
	re := newRecordEncoder(raw, func([]recordSample) error { return nil }, func(err error) { errCh <- err })
	re.submit(testSystemFrame(decode.PixelNV12, 4, 2, 0), 0)
	select {
	case err := <-errCh:
		if !errors.Is(err, boom) {
			t.Fatalf("onError = %v, want %v", err, boom)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("onError was not called after an encode failure")
	}
	if err := re.finish(); !errors.Is(err, boom) {
		t.Fatalf("finish error = %v, want %v", err, boom)
	}
	raw.mu.Lock()
	closed := raw.closed
	raw.mu.Unlock()
	if !closed {
		t.Fatal("encoder was not closed after the failure")
	}
	// A picture submitted after the failure is ignored, not encoded.
	re.submit(testSystemFrame(decode.PixelNV12, 4, 2, 0), 5)
	raw.mu.Lock()
	n := len(raw.encoded)
	raw.mu.Unlock()
	if n != 1 {
		t.Fatalf("encoded %d pictures after failure, want 1", n)
	}
}

func TestRecordEncoderWriteErrorNotifies(t *testing.T) {
	disk := errors.New("disk full")
	raw := &fakeRecordEncoder{}
	errCh := make(chan error, 1)
	re := newRecordEncoder(raw, func([]recordSample) error { return disk }, func(err error) { errCh <- err })
	re.submit(testSystemFrame(decode.PixelNV12, 4, 2, 0), 0)
	select {
	case err := <-errCh:
		if !errors.Is(err, disk) {
			t.Fatalf("onError = %v, want %v", err, disk)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("onError was not called after a write failure")
	}
	if err := re.finish(); !errors.Is(err, disk) {
		t.Fatalf("finish error = %v, want %v", err, disk)
	}
	raw.mu.Lock()
	flushed := raw.flushed
	raw.mu.Unlock()
	if flushed != 0 {
		t.Fatalf("encoder flushed %d times after a write failure, want 0", flushed)
	}
}
