package airplayd

import (
	"sync"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// liveAudioOp is one kind of ordered audio work.
type liveAudioOp uint8

const (
	// liveAudioOpen opens the AAC encoder ahead of the first picture (when a
	// consumer connects) without starting the timeline yet; done is closed when
	// the open attempt returns.
	liveAudioOpen liveAudioOp = iota
	// liveAudioReset closes any encoder and moves the timeline to target.
	liveAudioReset
	// liveAudioPrepare opens the encoder for a video stream at ts (or sets the
	// timeline origin when the encoder was opened ahead of time).
	liveAudioPrepare
	// liveAudioTick fills silence up to the picture clock's target sample.
	liveAudioTick
	// liveAudioPCM encodes real PCM (pcm) placed at target samples.
	liveAudioPCM
	// liveAudioOpening sends an AirPlay stream's opening keyframe burst: the
	// copies and the silence fill are ordered together so the audio sequence
	// header and first AAC frames stay interleaved with the copies (the probe
	// a player runs while connecting relies on that order).
	liveAudioOpening
	// liveAudioClose closes the encoder and ends the worker.
	liveAudioClose
)

// liveAudioItem is one queued audio timeline operation. gen invalidates work
// superseded by a reset or close; seq orders it against subscriber starts.
type liveAudioItem struct {
	op     liveAudioOp
	gen    uint64
	seq    uint64
	ts     int64
	target int64
	pcm    []int16
	done   chan struct{}
	// sample and cfg describe the opening keyframe burst.
	sample []byte
	cfg    *record.VideoConfig
}

// liveAudioWorker owns the live stream's AAC encoder, its sample timeline and
// the silence fill on one goroutine with a FIFO queue. Opening the encoder,
// encoding silence and encoding real PCM all used to run under liveOutput.mu on
// the frame sink and audio producer threads; now producers only enqueue
// timestamped work, and the worker sends the resulting FLV tags to
// subscribers in order (broadcastAudio takes o.mu only to queue tags).
type liveAudioWorker struct {
	o *liveOutput

	mu          sync.Mutex
	cond        *sync.Cond
	queue       []liveAudioItem
	queueBase   []liveAudioItem
	queuedBytes int
	dropped     uint64
	busy        bool
	closed      bool
	done        chan struct{}

	// Encoder and timeline state, owned by the worker goroutine.
	enc         liveAACEncoder
	padding     int64
	baseSamples int64
	next        int64
	started     bool
}

func newLiveAudioWorker(o *liveOutput) *liveAudioWorker {
	w := &liveAudioWorker{o: o, done: make(chan struct{})}
	w.cond = sync.NewCond(&w.mu)
	go w.run()
	return w
}

const (
	// liveAudioQueueMaxItems and liveAudioQueueMaxBytes bound the audio
	// worker's pending media queue so a stalled AAC encoder cannot accumulate
	// PCM indefinitely. Control operations (open, reset, prepare, close) are
	// never dropped so waiters cannot deadlock.
	liveAudioQueueMaxItems = 512
	liveAudioQueueMaxBytes = 16 << 20
	// liveAudioQueueKeepCap is the largest idle backing array retained once
	// the queue drains.
	liveAudioQueueKeepCap = 64
)

func (w *liveAudioWorker) appendQueueLocked(item liveAudioItem) {
	if len(w.queue) == 0 && len(w.queueBase) > 0 {
		w.queue = w.queueBase[:0]
	} else if len(w.queueBase) > 0 && len(w.queue) == cap(w.queue) && cap(w.queue) < cap(w.queueBase) {
		n := copy(w.queueBase, w.queue)
		clear(w.queueBase[n:])
		w.queue = w.queueBase[:n]
	}
	w.queue = append(w.queue, item)
	if cap(w.queue) > cap(w.queueBase) {
		w.queueBase = w.queue[:cap(w.queue)]
	}
}

func (w *liveAudioWorker) popQueueLocked() liveAudioItem {
	item := w.queue[0]
	var zero liveAudioItem
	w.queue[0] = zero
	w.queue = w.queue[1:]
	if len(w.queue) == 0 {
		if cap(w.queueBase) > liveAudioQueueKeepCap {
			w.queueBase = nil
			w.queue = nil
		} else if len(w.queueBase) > 0 {
			w.queue = w.queueBase[:0]
		}
		return item
	}
	if len(w.queueBase) >= 32 && cap(w.queue) <= cap(w.queueBase)/2 {
		n := copy(w.queueBase, w.queue)
		clear(w.queueBase[n:])
		w.queue = w.queueBase[:n]
	}
	return item
}

func liveAudioItemBytes(item liveAudioItem) int {
	return len(item.pcm)*2 + len(item.sample)
}

func isDroppableAudioOp(op liveAudioOp) bool {
	return op == liveAudioPCM || op == liveAudioTick
}

// enqueue appends one item; it never blocks on the encoder.
func (w *liveAudioWorker) enqueue(item liveAudioItem) {
	itemBytes := liveAudioItemBytes(item)
	w.mu.Lock()
	if !w.closed {
		if isDroppableAudioOp(item.op) &&
			(len(w.queue) >= liveAudioQueueMaxItems || (w.queuedBytes > 0 && w.queuedBytes+itemBytes > liveAudioQueueMaxBytes)) {
			w.dropped++
			w.mu.Unlock()
			return
		}
		w.appendQueueLocked(item)
		w.queuedBytes += itemBytes
		w.cond.Broadcast()
	}
	w.mu.Unlock()
}

// close stops the worker after it finishes the item in flight and closes the
// encoder. It waits for the worker goroutine to exit.
func (w *liveAudioWorker) close() {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		w.appendQueueLocked(liveAudioItem{op: liveAudioClose})
		w.cond.Broadcast()
	}
	w.mu.Unlock()
	<-w.done
}

// waitIdle blocks until nothing is queued or being encoded. Tests use it to
// observe the tags produced by a WriteAudio/WriteVideo; producers never wait.
func (w *liveAudioWorker) waitIdle() {
	w.mu.Lock()
	for !w.closed && (w.busy || len(w.queue) > 0) {
		w.cond.Wait()
	}
	w.mu.Unlock()
}

func (w *liveAudioWorker) run() {
	defer close(w.done)
	for {
		w.mu.Lock()
		for len(w.queue) == 0 && !w.closed {
			w.cond.Wait()
		}
		if len(w.queue) == 0 {
			w.mu.Unlock()
			break
		}
		item := w.popQueueLocked()
		w.queuedBytes -= liveAudioItemBytes(item)
		w.busy = true
		w.mu.Unlock()

		stop := w.process(item)

		w.mu.Lock()
		w.busy = false
		w.cond.Broadcast()
		w.mu.Unlock()
		if stop {
			break
		}
	}
	w.closeEncoder()
}

func (w *liveAudioWorker) closeEncoder() {
	if w.enc != nil {
		w.enc.Close()
		w.enc = nil
	}
}

// process runs one item. It returns true when the worker should stop.
func (w *liveAudioWorker) process(item liveAudioItem) bool {
	if item.op == liveAudioClose {
		w.closeEncoder()
		return true
	}
	if item.op == liveAudioOpen {
		// A consumer connected while the source was known: open the AAC
		// encoder ahead of the first picture so the opening burst can carry
		// the AudioSpecificConfig tag at once (the timeline origin is still
		// set by the first picture's prepare / first audio chunk).
		if w.enc == nil && w.current(item.gen) {
			w.open(item.gen)
		}
		if item.done != nil {
			close(item.done)
		}
		return false
	}
	if !w.current(item.gen) {
		return false // superseded by a reset or close
	}
	switch item.op {
	case liveAudioReset:
		w.resetLocal(item.target)
		w.syncResetState(item.gen)
	case liveAudioPrepare:
		w.prepare(item)
	case liveAudioTick:
		w.tick(item)
	case liveAudioPCM:
		w.pcm(item)
	case liveAudioOpening:
		w.opening(item)
	}
	return false
}

// current reports whether gen is still the stream's audio generation and the
// output is still open.
func (w *liveAudioWorker) current(gen uint64) bool {
	o := w.o
	o.mu.Lock()
	defer o.mu.Unlock()
	return !o.closed && gen == o.audioGen
}

// resetLocal closes the encoder and restarts the timeline at origin samples.
func (w *liveAudioWorker) resetLocal(origin int64) {
	w.closeEncoder()
	w.started = false
	w.next = origin
	w.baseSamples = 0
	w.padding = 0
}

// open creates the AAC encoder for generation gen. On failure it turns the
// audio track off for the rest of the tap (as ensureAACLocked did). It runs on
// the worker goroutine, never under o.mu.
func (w *liveAudioWorker) open(gen uint64) bool {
	o := w.o
	o.mu.Lock()
	failed := o.aacFailed || !o.audioTrack
	o.mu.Unlock()
	if failed {
		return false
	}
	enc, err := o.newAAC()
	if err != nil {
		o.log.Printf("live: AAC encoder: %v", err)
		o.mu.Lock()
		if !o.closed && gen == o.audioGen {
			o.withAudio = false
			o.audioTrack = false
			o.aacFailed = true
			o.aac = nil
			o.audioASC = nil
		}
		o.mu.Unlock()
		return false
	}
	o.mu.Lock()
	if o.closed || gen != o.audioGen {
		o.mu.Unlock()
		enc.Close()
		return false
	}
	w.enc = enc
	w.padding = int64(enc.InitialPadding())
	w.baseSamples = w.next
	o.aac = enc
	o.audioPadding = w.padding
	o.audioBaseSamples = w.baseSamples
	o.audioNext = w.next
	o.audioStarted = w.started
	o.audioASC = append([]byte(nil), enc.ExtraData()...)
	o.mu.Unlock()
	return true
}

// syncState mirrors the worker's timeline fields for readers under o.mu.
func (w *liveAudioWorker) syncState(gen uint64) {
	o := w.o
	o.mu.Lock()
	if !o.closed && gen == o.audioGen && o.aac == w.enc {
		o.audioPadding = w.padding
		o.audioBaseSamples = w.baseSamples
		o.audioNext = w.next
		o.audioStarted = w.started
	}
	o.mu.Unlock()
}

// syncResetState clears the mirrored encoder fields for a reset that is still
// the current generation.
func (w *liveAudioWorker) syncResetState(gen uint64) {
	o := w.o
	o.mu.Lock()
	if gen == o.audioGen {
		o.aac = nil
		o.audioASC = nil
		o.audioStarted = false
		o.audioNext = w.next
		o.audioBaseSamples = 0
		o.audioPadding = 0
	}
	o.mu.Unlock()
}

// prepare is prepareAudioLocked: open the audio track for a video stream at
// the first keyframe's timestamp. If the encoder was already opened ahead of
// time by a consumer connecting, the first picture sets the timeline origin,
// exactly as opening the encoder at the keyframe did before.
func (w *liveAudioWorker) prepare(item liveAudioItem) {
	if w.enc == nil {
		target := item.ts * (48000 / 1000)
		if target > w.next {
			w.next = target
		}
		if !w.open(item.gen) {
			return
		}
		w.started = true
		w.syncState(item.gen)
		return
	}
	if w.started {
		return
	}
	target := item.ts * (48000 / 1000)
	if target > w.next {
		w.next = target
	}
	w.baseSamples = w.next
	w.started = true
	w.syncState(item.gen)
}

// tick is audioTickLocked's silence fill on the picture clock. The producer
// already checked the stream conditions and the real-audio hold window.
func (w *liveAudioWorker) tick(item liveAudioItem) {
	if w.enc == nil {
		if item.target > w.next {
			w.next = item.target
		}
		if !w.open(item.gen) {
			return
		}
		w.started = true
		w.syncState(item.gen)
	} else if !w.started {
		// The encoder was opened ahead of time; the picture sets the origin.
		if item.target > w.next {
			w.next = item.target
		}
		w.baseSamples = w.next
		w.started = true
		w.syncState(item.gen)
		return
	}
	target := item.target
	if target <= w.next {
		return
	}
	if target-w.next > liveAudioMaxGapSamples {
		// The picture clock jumped far ahead (a stalled source that resumed):
		// restart the timeline at the picture instead of encoding a burst.
		w.resetLocal(target)
		w.syncResetState(item.gen)
		if !w.open(item.gen) {
			return
		}
		w.started = true
		w.syncState(item.gen)
		return
	}
	w.fillSilence(item, target-w.next)
}

// pcm places a real audio chunk on the sample timeline: leading and
// inter-chunk gaps are filled with silence, a long pause restarts the timeline
// at the current position, and the chunk is encoded.
func (w *liveAudioWorker) pcm(item liveAudioItem) {
	if len(item.pcm) < 2 {
		return
	}
	target := item.target
	if target > w.next+liveAudioMaxGapSamples {
		w.resetLocal(target)
		w.syncResetState(item.gen)
		if !w.open(item.gen) {
			return
		}
		w.started = true
	} else if w.enc == nil {
		if !w.open(item.gen) {
			return
		}
	}
	if !w.started {
		w.started = true
		if target > w.next {
			if !w.fillSilence(item, target-w.next) {
				return
			}
		}
	} else if target > w.next+recordAudioGapSamples {
		if !w.fillSilence(item, target-w.next) {
			return
		}
	}
	if w.enc == nil || !w.current(item.gen) {
		return // the last subscriber was dropped while filling silence
	}
	w.next += int64(len(item.pcm) / 2)
	packets, err := w.enc.Encode(item.pcm)
	if err != nil {
		w.o.log.Printf("live: AAC encode: %v", err)
		return
	}
	w.syncState(item.gen)
	w.broadcast(item, packets)
}

// fillSilence feeds n samples of digital silence to the encoder in 100 ms
// chunks, broadcasting each chunk's packets in order. It stops (returning
// false) when a reset, close or the last subscriber's departure invalidated
// the encoder mid-fill.
func (w *liveAudioWorker) fillSilence(item liveAudioItem, n int64) bool {
	const chunk = 4800 // 100 ms; must match len(liveSilencePCM)/2
	for n > 0 {
		if w.enc == nil || !w.current(item.gen) {
			return false
		}
		c := min(n, int64(chunk))
		w.next += c
		packets, err := w.enc.Encode(liveSilencePCM[:c*2])
		if err != nil {
			w.o.log.Printf("live: AAC encode: %v", err)
			return false
		}
		w.syncState(item.gen)
		w.broadcast(item, packets)
		n -= c
	}
	return true
}

// opening handles an AirPlay stream's opening keyframe burst on the worker:
// it prepares the encoder at the picture timestamp and pre-encodes the
// silence fill the burst's picture-clock ticks would trigger, all outside
// o.mu, then hands the prepared packets to sendOpening, which queues the
// copies and audio tags in the same interleaving the synchronous path used.
func (w *liveAudioWorker) opening(item liveAudioItem) {
	if item.cfg == nil || len(item.cfg.AvcC) == 0 || len(item.sample) == 0 {
		return
	}
	o := w.o
	w.prepare(liveAudioItem{op: liveAudioPrepare, gen: item.gen, ts: item.ts})
	var asc []byte
	if w.enc != nil {
		asc = append([]byte(nil), w.enc.ExtraData()...)
	}
	o.mu.Lock()
	silenceAllowed := (o.lastAudioAt.IsZero() || o.now().Sub(o.lastAudioAt) >= liveAudioHold) &&
		o.audioTrack && o.source != "" && !o.audioOnly
	o.mu.Unlock()
	steps := make(map[int][]decode.EncodedPacket)
	var finalPackets []decode.EncodedPacket
	lastTS := item.ts + liveOpeningCopies - 1
	if w.enc != nil && silenceAllowed {
		for i := 0; i < liveOpeningCopies; i++ {
			if i%4 != 0 {
				continue
			}
			if pkts := w.openingTickPackets(item.gen, item.ts+int64(i), silenceAllowed); len(pkts) > 0 {
				steps[i] = pkts
			}
		}
		finalPackets = w.openingTickPackets(item.gen, lastTS, silenceAllowed)
		w.syncState(item.gen)
	}
	base, padding := w.baseSamples, w.padding
	o.sendOpening(item.gen, item.seq, item.ts, item.sample, item.cfg, asc, base, padding, steps, finalPackets)
}

// openingTickPackets is the audio worker's silence fill for one opening-burst
// picture tick, returning the encoded packets instead of queueing tags (the
// caller emits them in order under o.mu).
func (w *liveAudioWorker) openingTickPackets(gen uint64, ts int64, allowed bool) []decode.EncodedPacket {
	if !allowed || w.enc == nil || !w.current(gen) {
		return nil
	}
	target := ts * (48000 / 1000)
	if target <= w.next {
		return nil
	}
	if target-w.next > liveAudioMaxGapSamples {
		w.resetLocal(target)
		w.syncResetState(gen)
		if !w.open(gen) {
			return nil
		}
		w.started = true
		w.syncState(gen)
		return nil
	}
	const chunk = 4800 // 100 ms; must match len(liveSilencePCM)/2
	var out []decode.EncodedPacket
	for n := target - w.next; n > 0; {
		if w.enc == nil || !w.current(gen) {
			break
		}
		c := min(n, int64(chunk))
		w.next += c
		packets, err := w.enc.Encode(liveSilencePCM[:c*2])
		if err != nil {
			w.o.log.Printf("live: AAC encode: %v", err)
			break
		}
		out = append(out, packets...)
		n -= c
	}
	return out
}

// broadcast hands AAC packets to the output, which builds the FLV tags and
// queues them for the subscribers that had already started when this item was
// enqueued. It runs after the encode, outside any lock the encoder needs.
func (w *liveAudioWorker) broadcast(item liveAudioItem, packets []decode.EncodedPacket) {
	if w.enc == nil || len(packets) == 0 {
		return
	}
	asc := w.enc.ExtraData()
	w.o.broadcastAudio(item.gen, item.seq, asc, w.baseSamples, w.padding, packets)
}
