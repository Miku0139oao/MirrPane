package airplayd

import (
	"sync"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// recordVideoEncoder is the H.264 encoder a re-encoding recording drives;
// *decode.H264Encoder implements it and tests substitute a deterministic fake.
type recordVideoEncoder interface {
	// Encode encodes one picture and returns the access units it produced.
	Encode(frame decode.SystemFrame, ptsMs int64) ([]decode.EncodedPacket, error)
	// Flush returns the access units still buffered inside the encoder.
	Flush() ([]decode.EncodedPacket, error)
	// Hardware reports whether this is the GPU's hardware encoder rather than
	// the software fallback; only a hardware encoder is kept warm.
	Hardware() bool
	// Close releases the encoder.
	Close()
}

// recordSample is one encoder access unit converted to the length-prefixed AVC
// form the Matroska writer stores, ready to be written under the writer lock.
type recordSample struct {
	ts       int64
	keyframe bool
	data     []byte
}

// convertRecordPackets turns encoder packets (Annex-B access units) into
// samples; units without picture data are dropped.
func convertRecordPackets(packets []decode.EncodedPacket) []recordSample {
	var out []recordSample
	for _, p := range packets {
		sample, key, picture := record.AVCCSample(record.SplitAnnexB(p.Data))
		if !picture || len(sample) == 0 {
			continue
		}
		out = append(out, recordSample{ts: p.PTS, keyframe: key || p.Keyframe, data: sample})
	}
	return out
}

// recordQueueDepth is how many decoded pictures may wait behind the picture
// being encoded. Encoding a 4K picture takes about 16 ms against a 29 ms frame
// period, so the queue normally stays empty; it absorbs short stalls without
// letting a slow encoder build a latency backlog or unbounded memory.
const recordQueueDepth = 2

// recordEncoder owns a recording's H.264 encoder on its own goroutine.
// Encoding used to run synchronously on the frame sink's goroutine, where a 4K
// picture's ~16 ms on top of decode, download, the UI conversion and the live
// stream left the pipeline no slack. Pictures are copied on submit and queued
// in a small FIFO; when the encoder falls behind, the oldest waiting picture
// is dropped so the recording stays with real time. finish drains what is
// queued, flushes the encoder and closes it.
type recordEncoder struct {
	raw recordVideoEncoder
	// write stores converted samples in the recording file. It runs on the
	// worker goroutine and must be safe to call without the recorder's mutex.
	write func([]recordSample) error
	// onError is called (on its own goroutine) when encoding or writing fails
	// outside a finish, so an idle recorder still ends promptly.
	onError func(error)

	mu     sync.Mutex
	cond   *sync.Cond
	queue  []*encPicture
	busy   bool
	closed bool
	free   []*encPicture
	err    error
	done   chan struct{}
}

func newRecordEncoder(raw recordVideoEncoder, write func([]recordSample) error, onError func(error)) *recordEncoder {
	re := &recordEncoder{raw: raw, write: write, onError: onError, done: make(chan struct{})}
	re.cond = sync.NewCond(&re.mu)
	go re.loop()
	return re
}

func (re *recordEncoder) loop() {
	var err error
	for err == nil {
		re.mu.Lock()
		for len(re.queue) == 0 && !re.closed {
			re.cond.Wait()
		}
		if len(re.queue) == 0 {
			re.mu.Unlock()
			break
		}
		p := re.queue[0]
		re.queue = re.queue[1:]
		re.busy = true
		re.mu.Unlock()

		packets, encErr := re.raw.Encode(p.frame, p.ts)
		if encErr == nil {
			encErr = re.write(convertRecordPackets(packets))
		}

		re.mu.Lock()
		re.recycleLocked(p)
		re.busy = false
		re.cond.Broadcast()
		re.mu.Unlock()
		if encErr != nil {
			err = encErr
		}
	}
	if err == nil {
		packets, flushErr := re.raw.Flush()
		if flushErr != nil {
			err = flushErr
		} else if werr := re.write(convertRecordPackets(packets)); werr != nil {
			err = werr
		}
	}
	re.raw.Close()
	re.mu.Lock()
	for _, p := range re.queue {
		re.recycleLocked(p)
	}
	re.queue = nil
	re.err = err
	re.mu.Unlock()
	if err != nil && re.onError != nil {
		go re.onError(err)
	}
	close(re.done)
}

// takePicture returns a reusable picture buffer for a copy made outside the
// encoder mutex. It returns nil once the encoder is closed.
func (re *recordEncoder) takePicture() *encPicture {
	re.mu.Lock()
	defer re.mu.Unlock()
	if re.closed {
		return nil
	}
	if n := len(re.free); n > 0 {
		p := re.free[n-1]
		re.free = re.free[:n-1]
		return p
	}
	return &encPicture{}
}

// discardPicture returns a picture buffer that was copied but never queued
// (the encoder was retired or the recording stopped during the copy).
func (re *recordEncoder) discardPicture(p *encPicture) {
	if p == nil {
		return
	}
	re.mu.Lock()
	re.recycleLocked(p)
	re.mu.Unlock()
}

// enqueuePicture queues a picture whose planes were already copied into p. A
// picture that arrives while the queue is full displaces the oldest waiting
// one; the picture being encoded is never displaced. A closed encoder drops
// the picture.
func (re *recordEncoder) enqueuePicture(p *encPicture, ts int64) {
	re.mu.Lock()
	defer re.mu.Unlock()
	if re.closed {
		re.recycleLocked(p)
		return
	}
	p.ts = ts
	p.forceKey = false
	if len(re.queue) >= recordQueueDepth {
		re.recycleLocked(re.queue[0])
		copy(re.queue, re.queue[1:])
		re.queue = re.queue[:len(re.queue)-1]
	}
	re.queue = append(re.queue, p)
	re.cond.Broadcast()
}

// submit queues a copy of frame as the next picture to encode. The copy is
// made before the queue mutex is taken, so the worker and the stop path never
// wait for it.
func (re *recordEncoder) submit(frame decode.SystemFrame, ts int64) {
	p := re.takePicture()
	if p == nil {
		return
	}
	fillPicture(p, frame, ts, false)
	re.enqueuePicture(p, ts)
}

// recycleLocked returns p's buffers to the pool, keeping at most two pictures
// (one waiting and one being encoded) worth of memory alive. The caller holds
// re.mu.
func (re *recordEncoder) recycleLocked(p *encPicture) {
	if len(re.free) >= 2 {
		return
	}
	re.free = append(re.free, p)
}

// finish stops accepting pictures, waits for the queued pictures to be
// encoded and written, flushes the encoder (writing its remaining packets)
// and closes it. It returns the first encode or write error.
func (re *recordEncoder) finish() error {
	re.mu.Lock()
	if !re.closed {
		re.closed = true
		re.cond.Broadcast()
	}
	re.mu.Unlock()
	<-re.done
	return re.err
}

// waitIdle blocks until no picture is waiting or being encoded. Tests use it
// to make the asynchronous encode deterministic; the frame path never waits.
func (re *recordEncoder) waitIdle() {
	re.mu.Lock()
	for !re.closed && (len(re.queue) > 0 || re.busy) {
		re.cond.Wait()
	}
	re.mu.Unlock()
}
