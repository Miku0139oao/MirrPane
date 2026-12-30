package airplayd

import (
	"sync"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// liveVideoEncoder is the H.264 encoder the live stream drives;
// *decode.H264Encoder implements it and tests substitute a deterministic fake.
type liveVideoEncoder interface {
	// RequestKeyframe makes the next picture an IDR.
	RequestKeyframe()
	// Encode encodes one picture and returns the access units it produced.
	Encode(frame decode.SystemFrame, ptsMs int64) ([]decode.EncodedPacket, error)
	// Hardware reports whether this is the GPU's hardware encoder (one packet
	// per picture) rather than the software fallback with its lookahead.
	Hardware() bool
	// Close releases the encoder.
	Close()
}

// liveEncoder owns the live stream's Media Foundation H.264 encoder on its own
// goroutine. Encoding used to run on the frame sink's goroutine, where a 4K
// picture costs about 16 ms on top of decode, download and the UI conversion —
// more than the 29 ms frame period of a 34 fps landscape stream, so the whole
// pipeline fell behind and both the window and the stream lagged.
//
// Pictures are copied on submit and only the newest pending picture is kept:
// when the encoder falls behind, older pictures are skipped instead of forming
// a latency queue. Every input picture is encoded independently, so skipping
// one costs a little smoothness, never correctness.
type liveEncoder struct {
	raw liveVideoEncoder
	cfg *record.VideoConfig
	// deliver hands encoded packets back to the live output on the worker
	// goroutine; it is called before the worker reports itself idle. ts and
	// forced describe the picture that was encoded (forced: it was asked to be
	// a keyframe).
	deliver func(le *liveEncoder, ts int64, forced bool, packets []decode.EncodedPacket, err error)

	mu      sync.Mutex
	cond    *sync.Cond
	pending *encPicture
	busy    bool
	closed  bool
	free    []*encPicture
}

// encPicture is one picture handed to the encoder worker: a copy of the
// decoder's system-memory frame (its buffers are reused by the next access
// unit) and the timestamp it was captured at.
type encPicture struct {
	frame    decode.SystemFrame
	ts       int64
	forceKey bool
}

func newLiveEncoder(raw liveVideoEncoder, cfg *record.VideoConfig, deliver func(*liveEncoder, int64, bool, []decode.EncodedPacket, error)) *liveEncoder {
	le := &liveEncoder{raw: raw, cfg: cfg, deliver: deliver}
	le.cond = sync.NewCond(&le.mu)
	go le.loop()
	return le
}

// hardware reports whether the underlying encoder is the hardware encoder.
func (le *liveEncoder) hardware() bool {
	return le.raw.Hardware()
}

func (le *liveEncoder) loop() {
	for {
		le.mu.Lock()
		for le.pending == nil && !le.closed {
			le.cond.Wait()
		}
		if le.closed {
			le.mu.Unlock()
			break
		}
		p := le.pending
		le.pending = nil
		le.busy = true
		le.mu.Unlock()

		ts, forced := p.ts, p.forceKey
		if forced {
			le.raw.RequestKeyframe()
		}
		packets, err := le.raw.Encode(p.frame, ts)

		le.mu.Lock()
		le.recycleLocked(p)
		le.mu.Unlock()

		le.deliver(le, ts, forced, packets, err)

		le.mu.Lock()
		le.busy = false
		le.cond.Broadcast()
		le.mu.Unlock()
	}
	le.mu.Lock()
	le.pending = nil
	le.free = nil
	le.mu.Unlock()
	le.raw.Close()
}

// takePicture returns a reusable picture buffer for a copy made outside the
// encoder mutex. It returns nil once the encoder is closed.
func (le *liveEncoder) takePicture() *encPicture {
	le.mu.Lock()
	defer le.mu.Unlock()
	if le.closed {
		return nil
	}
	if n := len(le.free); n > 0 {
		p := le.free[n-1]
		le.free = le.free[:n-1]
		return p
	}
	return &encPicture{}
}

// discardPicture returns a picture buffer that was copied but never queued
// (the encoder was retired while the copy was in flight).
func (le *liveEncoder) discardPicture(p *encPicture) {
	if p == nil {
		return
	}
	le.mu.Lock()
	le.recycleLocked(p)
	le.mu.Unlock()
}

// enqueuePicture makes the copied picture p the next picture to encode,
// replacing a picture that is still waiting. A keyframe request on either
// picture is kept. A closed encoder drops the picture.
func (le *liveEncoder) enqueuePicture(p *encPicture, ts int64, forceKey bool) {
	le.mu.Lock()
	defer le.mu.Unlock()
	if le.closed {
		le.recycleLocked(p)
		return
	}
	if le.pending != nil {
		if le.pending.forceKey {
			forceKey = true
		}
		le.recycleLocked(le.pending)
		le.pending = nil
	}
	p.ts = ts
	p.forceKey = forceKey
	le.pending = p
	le.cond.Broadcast()
}

// submit queues a copy of frame as the picture to encode next, replacing a
// picture that is still waiting. The copy is made before the encoder mutex is
// taken, so the worker and the stop path never wait for it.
func (le *liveEncoder) submit(frame decode.SystemFrame, ts int64, forceKey bool) {
	p := le.takePicture()
	if p == nil {
		return
	}
	fillPicture(p, frame, ts, forceKey)
	le.enqueuePicture(p, ts, forceKey)
}

// fillPicture copies frame into p, reusing p's plane buffers, and stamps it
// with ts and forceKey. The decoder reuses its own buffers for the next access
// unit, so the copy is what makes a queued picture safe to encode later.
func fillPicture(p *encPicture, frame decode.SystemFrame, ts int64, forceKey bool) {
	p.ts = ts
	p.forceKey = forceKey
	p.frame.Width, p.frame.Height, p.frame.Format = frame.Width, frame.Height, frame.Format
	for i := range p.frame.Data {
		p.frame.LineSize[i] = frame.LineSize[i]
		src := frame.Data[i]
		if len(src) == 0 {
			p.frame.Data[i] = p.frame.Data[i][:0]
			continue
		}
		if cap(p.frame.Data[i]) < len(src) || (cap(p.frame.Data[i]) > len(src)*2 && cap(p.frame.Data[i]) > 1<<20) {
			p.frame.Data[i] = make([]byte, len(src))
		}
		p.frame.Data[i] = p.frame.Data[i][:len(src)]
		copy(p.frame.Data[i], src)
	}
}

// recycleLocked returns p's buffers to the pool, keeping at most two pictures
// (one waiting and one being encoded) worth of memory alive. The caller holds
// le.mu.
func (le *liveEncoder) recycleLocked(p *encPicture) {
	if len(le.free) >= 2 {
		return
	}
	le.free = append(le.free, p)
}

// stop detaches the worker: a picture still waiting is dropped, the picture
// being encoded finishes, and the worker closes the native encoder before it
// exits. It does not wait for the worker.
func (le *liveEncoder) stop() {
	le.mu.Lock()
	if !le.closed {
		le.closed = true
		if le.pending != nil {
			le.recycleLocked(le.pending)
			le.pending = nil
		}
		le.cond.Broadcast()
	}
	le.mu.Unlock()
}

// waitIdle blocks until no picture is waiting or being encoded. Tests use it
// to make the asynchronous encode deterministic; the frame path never waits.
func (le *liveEncoder) waitIdle() {
	le.mu.Lock()
	for !le.closed && (le.pending != nil || le.busy) {
		le.cond.Wait()
	}
	le.mu.Unlock()
}
