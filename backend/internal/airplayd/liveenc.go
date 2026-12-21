package airplayd

import (
	"sync"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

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
	raw *decode.H264Encoder
	cfg *record.VideoConfig
	// deliver hands encoded packets back to the live output on the worker
	// goroutine; it is called before the worker reports itself idle.
	deliver func(le *liveEncoder, packets []decode.EncodedPacket, err error)

	mu      sync.Mutex
	cond    *sync.Cond
	pending *encPicture
	busy    bool
	// keyInFlight reports that the picture being encoded was forced to be a
	// keyframe. A picture submitted while that IDR is still encoding follows
	// it directly and needs no keyframe of its own: forcing one would double
	// the periodic keyframe and the keyframe for a joining subscriber.
	keyInFlight bool
	closed      bool
	free        []*encPicture
}

// encPicture is one picture handed to the encoder worker: a copy of the
// decoder's system-memory frame (its buffers are reused by the next access
// unit) and the timestamp it was captured at.
type encPicture struct {
	frame    decode.SystemFrame
	ts       int64
	forceKey bool
}

func newLiveEncoder(raw *decode.H264Encoder, cfg *record.VideoConfig, deliver func(*liveEncoder, []decode.EncodedPacket, error)) *liveEncoder {
	le := &liveEncoder{raw: raw, cfg: cfg, deliver: deliver}
	le.cond = sync.NewCond(&le.mu)
	go le.loop()
	return le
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
		le.keyInFlight = p.forceKey
		le.mu.Unlock()

		if p.forceKey {
			le.raw.RequestKeyframe()
		}
		packets, err := le.raw.Encode(p.frame, p.ts)

		le.mu.Lock()
		le.recycleLocked(p)
		le.mu.Unlock()

		le.deliver(le, packets, err)

		le.mu.Lock()
		le.busy = false
		le.keyInFlight = false
		le.cond.Broadcast()
		le.mu.Unlock()
	}
	le.raw.Close()
}

// submit queues a copy of frame as the picture to encode next, replacing a
// picture that is still waiting. A keyframe request on either picture is kept.
func (le *liveEncoder) submit(frame decode.SystemFrame, ts int64, forceKey bool) {
	le.mu.Lock()
	defer le.mu.Unlock()
	if le.closed {
		return
	}
	if forceKey && le.keyInFlight {
		forceKey = false
	}
	var p *encPicture
	if n := len(le.free); n > 0 {
		p = le.free[n-1]
		le.free = le.free[:n-1]
	} else {
		p = &encPicture{}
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
	p.frame.Width, p.frame.Height, p.frame.Format = frame.Width, frame.Height, frame.Format
	for i := range p.frame.Data {
		p.frame.LineSize[i] = frame.LineSize[i]
		src := frame.Data[i]
		if len(src) == 0 {
			p.frame.Data[i] = p.frame.Data[i][:0]
			continue
		}
		if cap(p.frame.Data[i]) < len(src) {
			p.frame.Data[i] = make([]byte, len(src))
		}
		p.frame.Data[i] = p.frame.Data[i][:len(src)]
		copy(p.frame.Data[i], src)
	}
	le.pending = p
	le.cond.Broadcast()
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
