package airplayd

import (
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
)

// blockingLiveAAC is a fake AAC encoder whose first Encode call blocks until
// released, so tests can keep the audio worker busy while exercising the
// producer threads.
type blockingLiveAAC struct {
	inner   *fakeLiveAAC
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingLiveAAC) Encode(pcm []int16) ([]decode.EncodedPacket, error) {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	return b.inner.Encode(pcm)
}

func (b *blockingLiveAAC) Flush() ([]decode.EncodedPacket, error) { return b.inner.Flush() }
func (b *blockingLiveAAC) ExtraData() []byte                      { return b.inner.ExtraData() }
func (b *blockingLiveAAC) FrameSize() int                         { return b.inner.FrameSize() }
func (b *blockingLiveAAC) InitialPadding() int                    { return b.inner.InitialPadding() }
func (b *blockingLiveAAC) Close()                                 { b.inner.Close() }

// Opening the AAC encoder runs on the audio worker, outside o.mu: while a
// consumer connects and the encoder open is slow, the output's lock and its
// other readers stay responsive.
func TestLiveOutputAACOpenRunsOffLock(t *testing.T) {
	live := newLiveOutput(discardLogger())
	clock := &liveClock{t: time.Unix(1700000000, 0)}
	live.now = clock.now
	t.Cleanup(live.Close)
	openEntered := make(chan struct{})
	openRelease := make(chan struct{})
	var once sync.Once
	live.newAAC = func() (liveAACEncoder, error) {
		once.Do(func() {
			close(openEntered)
			<-openRelease
		})
		return newFakeLiveAAC(), nil
	}
	live.SetSource(recordSourceAirPlay, true, true)
	added := make(chan *liveSubscriber, 1)
	go func() {
		if sub, ok := live.addSub(); ok {
			added <- sub
		}
	}()
	select {
	case <-openEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("connecting did not start the AAC encoder open on the audio worker")
	}
	fast := make(chan struct{})
	go func() {
		live.Clients()
		live.SetMaxSubs(4)
		live.headerFlags()
		close(fast)
	}()
	select {
	case <-fast:
	case <-time.After(2 * time.Second):
		t.Fatal("o.mu was held while the AAC encoder was opening")
	}
	close(openRelease)
	var sub *liveSubscriber
	select {
	case sub = <-added:
	case <-time.After(2 * time.Second):
		t.Fatal("addSub did not return after the AAC encoder open finished")
	}
	live.WriteAudio(make([]int16, 4800*2), 48000, 2)
	live.waitAudio()
	expectMetadata(t, takeLiveTag(t, sub), false, true)
	expectAudioConfig(t, takeLiveTag(t, sub), newFakeLiveAAC().asc, 0)
	for i, ts := range []uint32{0, 21, 42, 64} {
		expectAudioTag(t, takeLiveTag(t, sub), ts, i)
	}
}

// AAC encoding runs on the ordered audio worker, off the audio producer
// thread and outside o.mu: while an encode is blocked, WriteAudio, WriteVideo
// and readers still return, and the queued chunks are encoded in order once
// the worker resumes.
func TestLiveOutputAACEncodeRunsOffProducerAndLock(t *testing.T) {
	live := newLiveOutput(discardLogger())
	clock := &liveClock{t: time.Unix(1700000000, 0)}
	live.now = clock.now
	t.Cleanup(live.Close)
	entered := make(chan struct{})
	release := make(chan struct{})
	live.newAAC = func() (liveAACEncoder, error) {
		return &blockingLiveAAC{inner: newFakeLiveAAC(), entered: entered, release: release}, nil
	}
	live.SetSource(recordSourceAirPlay, true, true)
	sub, _ := live.addSub()
	live.WriteAudio(make([]int16, 4800*2), 48000, 2) // 100 ms: 4 frames
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the audio worker never reached the AAC encoder")
	}
	fast := make(chan struct{})
	go func() {
		live.WriteAudio(make([]int16, 1024*2), 48000, 2) // queued behind the blocked encode
		live.WriteVideo(nil, false)
		live.Clients()
		live.headerFlags()
		close(fast)
	}()
	select {
	case <-fast:
	case <-time.After(2 * time.Second):
		t.Fatal("a producer or reader blocked behind an AAC encode")
	}
	close(release)
	live.waitAudio()
	expectMetadata(t, takeLiveTag(t, sub), false, true)
	expectAudioConfig(t, takeLiveTag(t, sub), newFakeLiveAAC().asc, 0)
	for i, ts := range []uint32{0, 21, 42, 64, 85} {
		expectAudioTag(t, takeLiveTag(t, sub), ts, i)
	}
	expectNoLiveTag(t, sub)
}

// Audio work enqueued before a subscriber started must not reach it: a
// consumer that joins mid-stream receives its opening picture first, and only
// audio generated from work enqueued after its start.
func TestLiveOutputLateSubscriberSkipsPreStartAudio(t *testing.T) {
	live := newLiveOutput(discardLogger())
	clock := &liveClock{t: time.Unix(1700000000, 0)}
	live.now = clock.now
	t.Cleanup(live.Close)
	entered := make(chan struct{})
	release := make(chan struct{})
	live.newAAC = func() (liveAACEncoder, error) {
		return &blockingLiveAAC{inner: newFakeLiveAAC(), entered: entered, release: release}, nil
	}
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAndroid, false, true)
	first, _ := live.addSub()
	live.WriteVideo(fx.aus[0], true) // IDR at 0 ms starts the first subscriber
	live.waitAudio()
	takeLiveTag(t, first) // metadata
	takeLiveTag(t, first) // video config
	takeLiveTag(t, first) // keyframe

	// 50 ms later a P frame ticks 2400 samples of silence; the first encode
	// blocks on the worker while a second consumer connects.
	clock.advance(50 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the audio worker never reached the AAC encoder")
	}
	late, _ := live.addSub()
	close(release)
	live.waitAudio()
	// The first consumer received its video tag and then the audio tags.
	expectVideoTag(t, takeLiveTag(t, first), 50, false)

	// A keyframe at 66 ms starts the late consumer: metadata, sequence header
	// and keyframe come first, with no pre-join audio tag before them.
	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[0], true)
	live.waitAudio()
	expectMetadata(t, takeLiveTag(t, late), true, true)
	cfgTag := takeLiveTag(t, late)
	if cfgTag.typ != 9 || cfgTag.data[1] != 0 {
		t.Fatalf("late consumer did not start with the AVC sequence header: % x", cfgTag.data[:5])
	}
	expectVideoTag(t, takeLiveTag(t, late), 66, true)
	// Audio generated from the keyframe's tick (enqueued after the late
	// consumer started) follows its picture.
	expectAudioConfig(t, takeLiveTag(t, late), newFakeLiveAAC().asc, 42)
}

func TestLiveAudioWorkerQueueBoundedPreservesControl(t *testing.T) {
	live := newLiveOutput(discardLogger())
	t.Cleanup(live.Close)
	w := live.audioW
	// Pause the worker by holding its mutex indirectly via a blocking encoder.
	entered := make(chan struct{})
	release := make(chan struct{})
	live.newAAC = func() (liveAACEncoder, error) {
		return &blockingLiveAAC{inner: newFakeLiveAAC(), entered: entered, release: release}, nil
	}
	live.SetSource(recordSourceAirPlay, true, true)
	live.mu.Lock()
	gen := live.audioGen
	live.mu.Unlock()
	w.enqueue(liveAudioItem{op: liveAudioPCM, gen: gen, pcm: make([]int16, 4800*2)})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not enter encoder")
	}
	for range liveAudioQueueMaxItems + 50 {
		w.enqueue(liveAudioItem{op: liveAudioPCM, gen: gen, pcm: make([]int16, 1024*2)})
	}
	w.mu.Lock()
	qlen := len(w.queue)
	dropped := w.dropped
	w.mu.Unlock()
	if qlen != liveAudioQueueMaxItems || dropped == 0 {
		t.Fatalf("queue=%d dropped=%d, want cap=%d and dropped>0", qlen, dropped, liveAudioQueueMaxItems)
	}
	// Control item must still be accepted even when media queue is full.
	done := make(chan struct{})
	w.enqueue(liveAudioItem{op: liveAudioOpen, gen: gen, done: done})
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("control item was dropped or deadlocked on a full audio queue")
	}
}
