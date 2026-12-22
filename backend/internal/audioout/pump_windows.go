//go:build windows

package audioout

import (
	"errors"
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// pump keeps the device fed and supervises it. It is the only goroutine that
// touches the headers after they are queued, so no locking is needed around
// them beyond devMu against Flush/Close.
func (p *Player) pump() {
	defer func() {
		p.devMu.Lock()
		if p.hasDeviceLocked() {
			p.closeDeviceLocked()
		}
		p.devMu.Unlock()
		p.endTimerPeriod()
		close(p.pumpDone)
	}()
	restoreThread := elevatePumpThread()
	defer restoreThread()

	p.mu.Lock()
	haveStopEvent := p.doneEvent != 0
	p.mu.Unlock()

	var ticker *time.Ticker
	if !haveStopEvent {
		ticker = time.NewTicker(pumpTick)
		defer ticker.Stop()
	}

	for {
		p.mu.Lock()
		doneEvent, wakeEvent := p.doneEvent, p.wakeEvent
		p.mu.Unlock()

		if doneEvent != 0 {
			handles := make([]windows.Handle, 0, 3)
			handles = append(handles, doneEvent)
			if wakeEvent != 0 {
				handles = append(handles, wakeEvent)
			}
			// Busy while audio is playing, priming or waiting in the ring, or
			// the open device cannot signal completions: the short tick drives
			// the queue and the 1 ms timer resolution stays raised. When idle
			// the pump sleeps until a write, a device event or the idle tick.
			p.devMu.Lock()
			busy := p.playing || !p.primingUntil.IsZero() ||
				(p.hasDeviceLocked() && (p.devEvent == 0 || p.inFlightBuffersLocked() > 0))
			if p.devEvent != 0 {
				handles = append(handles, p.devEvent)
			}
			p.devMu.Unlock()
			if !busy {
				busy = p.hasAtLeast(1)
			}
			p.updateTimerResolution(busy)
			timeout := uint32(pumpTick / time.Millisecond)
			if !busy {
				timeout = uint32(idlePumpTick / time.Millisecond)
			}
			ev, _ := windows.WaitForMultipleObjects(handles, false, timeout)
			if ev == windows.WAIT_OBJECT_0 {
				return
			}
			if ev == windows.WAIT_FAILED {
				time.Sleep(pumpTick)
			}
		} else {
			p.updateTimerResolution(true)
			select {
			case <-p.done:
				return
			case <-p.wake:
			case <-ticker.C:
			}
		}
		p.pumpStep()
	}
}

// idlePumpTick is the pump's wait timeout when nothing is playing or queued;
// wakeEvent and the device event still wake it immediately.
const idlePumpTick = 100 * time.Millisecond

// inFlightBuffersLocked counts the device buffers still playing. The caller
// holds devMu.
func (p *Player) inFlightBuffersLocked() int {
	n := 0
	for i := range p.bufs {
		if p.bufs[i].inFlight {
			n++
		}
	}
	return n
}

// pumpStep reclaims finished device buffers, supervises the endpoint, and
// queues any ready audio.
func (p *Player) pumpStep() {
	p.devMu.Lock()
	defer p.devMu.Unlock()
	if p.isClosed() {
		return
	}
	now := p.clockNow()

	if !p.hasDeviceLocked() {
		p.playing = false
		p.primingUntil = time.Time{}
		p.maybeReopenLocked(now)
		return
	}

	// Reclaim finished buffers and count how many are still playing.
	inFlight := 0
	progressed := false
	for i := range p.bufs {
		b := &p.bufs[i]
		if b.inFlight {
			if b.hdr.Flags&whdrDone != 0 {
				b.inFlight = false
				progressed = true
				p.rateFrames += int(b.hdr.BytesRecorded) / BytesPerFr
			} else {
				inFlight++
			}
		}
	}
	if progressed {
		p.lastProgress = now
	}

	limit := p.inFlightCap()
	// A device that returns headers slower than realtime playback (long
	// turnaround under heavy GPU/CPU load, or a wedged driver) keeps the
	// shallow queue permanently short of audio: playback gaps repeat and the
	// ring grows without bound. Completions per second are wall-clock
	// measurable, so settle a window, then deepen one step when the device
	// ran slower than realtime, or step back down when playback has stayed
	// clean for a full decay window. The estimator runs while the cap can
	// still move in either direction.
	if cap := int(p.maxInFlight.Load()); p.playing && p.baseInFlight > 0 && cap > 0 &&
		(cap < len(p.bufs) || cap > p.baseInFlight) {
		if p.rateStart.IsZero() {
			p.rateStart = now
			p.rateFrames = 0
		} else if win := now.Sub(p.rateStart); win >= deviceRateWindow {
			if rate := float64(p.rateFrames) / win.Seconds(); rate < float64(SampleRate)*deviceRateFloor && cap < len(p.bufs) {
				p.deepenQueue(now)
			} else if cap > p.baseInFlight && now.Sub(p.lastDeepen) >= deepenDecayWindow {
				p.maxInFlight.Store(int32(cap - 1))
				p.lastDeepen = now
			}
			p.rateStart = now
			p.rateFrames = 0
		}
	} else {
		p.rateStart = time.Time{}
		p.rateFrames = 0
	}

	if p.supervisor {
		// A header that never comes back means the endpoint stopped consuming:
		// it was unplugged, disabled, or the driver wedged. Reset before the
		// ring can overflow forever with inaudible audio.
		if inFlight > 0 && !p.lastProgress.IsZero() && now.Sub(p.lastProgress) > stallTimeout {
			p.deviceErrors.Add(1)
			p.lastDevErr = errors.New("audioout: output device stalled")
			p.restartLocked(now, false)
			return
		}
		// Windows does not migrate an open waveOut handle when the default
		// endpoint changes; the old device keeps playing. Compare the open
		// endpoint's current identity with the one captured at open. While
		// audio is being fed the probe runs on the playing cadence so a
		// default switch is followed within a few hundred milliseconds; an
		// idle player keeps the slower cadence.
		if p.probeDev != nil || p.probeID != nil {
			interval := endpointProbeInterval
			if p.playing || inFlight > 0 || p.hasAtLeast(1) {
				interval = endpointProbePlayingInterval
			}
			if p.nextProbe.After(now.Add(interval)) {
				// Playback just started: pull the idle probe schedule forward.
				p.nextProbe = now.Add(interval)
			}
			if !now.Before(p.nextProbe) {
				p.nextProbe = now.Add(interval)
				if p.probeEndpointLocked(now) {
					return
				}
			}
		}
	}

	// When playback is idle (at startup or after a pause), wait for two device
	// buffers of data (20 ms) AND the startupCushion time cushion before
	// submitting the first buffers. A whole burst may arrive at once: starting
	// it immediately would exhaust the last full device buffer before the next
	// burst arrives.
	if inFlight == 0 && !p.hasAtLeast(bufFrames*2) {
		p.primingUntil = time.Time{}
		if p.playing {
			p.playing = false
			p.underrunCount.Add(1)
			p.deepenQueue(now)
		}
		return
	}
	if inFlight == 0 && !p.playing {
		now := p.clockNow()
		if p.primingUntil.IsZero() {
			p.primingUntil = now.Add(startupCushion)
		}
		if now.Before(p.primingUntil) {
			return
		}
		p.primingUntil = time.Time{}
	}

	wasIdle := inFlight == 0
	submitted := 0
	for i := range p.bufs {
		b := &p.bufs[i]
		if b.inFlight {
			continue
		}
		if inFlight+submitted >= limit {
			// The profile's queue cap is reached: leave the rest of the data
			// in the ring so it is heard sooner instead of sitting in the
			// driver. Finished buffers wake the pump again.
			break
		}
		n := p.take(b.data)
		if n == 0 {
			break
		}
		b.hdr.BufferLength = uint32(n * BytesPerFr)
		b.hdr.BytesRecorded = uint32(n * BytesPerFr)
		// A finished buffer is rewritten in place: the header stays prepared
		// for the life of the player, only the done flag is cleared.
		b.hdr.Flags &^= whdrDone

		var err error
		if p.submitBuf != nil {
			err = p.submitBuf(b, n)
		} else {
			ret, _, _ := procWaveOutWrite.Call(p.handle,
				uintptr(unsafe.Pointer(&b.hdr)), unsafe.Sizeof(wavehdr{}))
			if ret != 0 {
				err = fmt.Errorf("audioout: waveOutWrite: %d", ret)
			}
		}
		if err != nil {
			// Only a header the driver accepted may be marked in flight. A
			// rejected one never completes, and treating it as playing would
			// exhaust the device queue and silence the receiver until restart.
			p.deviceErrors.Add(1)
			p.lastDevErr = err
			p.restartLocked(now, false)
			return
		}
		b.inFlight = true
		submitted++
		p.playing = true
	}
	if wasIdle && submitted > 0 {
		p.lastProgress = now
	}
}

// take copies one full buffer of audio, or returns 0 when fewer than one full
// buffer is queued. Leaving partial remainders in the ring (instead of padding
// them with zero silence) keeps the waveform continuous across AAC packet
// boundaries (~522 frames vs 480-frame device buffers).
//
// The ring holds unscaled PCM; mute and volume are applied to the finished
// buffer here so a change reaches audio that was already queued.
//
// When backlog correction is active (after sustained highWater occupancy), it
// gently consumes up to 0.5% extra frames via linear interpolation until
// post-take occupancy returns to trimTarget.
func (p *Player) take(dst []byte) int {
	want := len(dst) / BytesPerFr
	if want == 0 {
		return 0
	}

	p.mu.Lock()
	if p.closed || p.queued/Channels < want {
		p.mu.Unlock()
		return 0
	}
	muted := p.muted.Load()
	gain := int32(1000) - p.attenMilli.Load()

	queuedFrames := p.queued / Channels
	target := p.effectiveTrimTarget()
	if queuedFrames-want > p.effectiveHighWater() {
		now := p.clockNow()
		if p.aboveHighWaterSince.IsZero() {
			p.aboveHighWaterSince = now
		} else if now.Sub(p.aboveHighWaterSince) >= backlogWindow {
			p.trimActive = true
		}
	} else {
		p.aboveHighWaterSince = time.Time{}
	}
	rate := 1.0
	if p.trimActive {
		postTake := queuedFrames - want
		if postTake <= target {
			p.trimActive = false
			p.trimCounted = false
		} else {
			extra := float64(want) * 0.005
			excess := float64(postTake-target) - p.driftPhase
			if extra > excess {
				extra = excess
			}
			if extra > 0 {
				rate += extra / float64(want)
			}
		}
	}

	out := unsafe.Slice((*int16)(unsafe.Pointer(&dst[0])), want*Channels)
	total := p.driftPhase + float64(want)*rate
	consumed := int(total)
	interpolate := rate > 1 || p.driftPhase > 0
	last := p.driftPhase + float64(want-1)*rate
	if interpolate && int(last)+1 >= queuedFrames {
		// Without the interpolation neighbour, preserve all available full
		// frames by copying straight. Never read an unwritten ring slot.
		interpolate = false
	}
	if !interpolate {
		samples := want * Channels
		ringLen := len(p.ring)
		first := min(samples, ringLen-p.r)
		copy(out[:first], p.ring[p.r:p.r+first])
		if first < samples {
			copy(out[first:], p.ring[:samples-first])
		}
		p.r = (p.r + samples) % ringLen
		p.queued -= samples
		p.driftPhase = 0
	} else {
		ringLen := len(p.ring)
		for i := 0; i < want; i++ {
			pos := p.driftPhase + float64(i)*rate
			j := int(pos)
			f := pos - float64(j)
			for c := 0; c < Channels; c++ {
				s0 := float64(p.ring[(p.r+j*Channels+c)%ringLen])
				s1 := float64(p.ring[(p.r+(j+1)*Channels+c)%ringLen])
				out[i*Channels+c] = int16(s0 + (s1-s0)*f)
			}
		}
		samples := consumed * Channels
		p.r = (p.r + samples) % ringLen
		p.queued -= samples
		p.driftPhase = total - float64(consumed)
		if rate > 1 && !p.trimCounted {
			p.driftCount.Add(1)
			p.trimCounted = true
		}
	}
	// Scale the finished buffer with the gain in effect now. The arithmetic
	// matches the former Write-time scaling, including truncation toward zero,
	// and the gain==1000 fast path skips the multiply entirely.
	switch {
	case muted || gain <= 0:
		clear(out)
	case gain < 1000:
		for i, s := range out {
			out[i] = int16((int32(s) * gain) / 1000)
		}
	}
	if p.queued/Channels <= target {
		p.trimActive = false
		p.trimCounted = false
	}
	p.mu.Unlock()
	return want
}

// inFlightCap returns the current device-queue cap in buffers.
func (p *Player) inFlightCap() int {
	if n := int(p.maxInFlight.Load()); n > 0 {
		return n
	}
	return len(p.bufs)
}

// deepenQueue grows the in-flight cap by one buffer after evidence that this
// machine needs a deeper queue, up to the full pool. One step per event keeps
// a single transient blip from jumping straight to full latency; the decay
// window (and Flush) step it back down once playback is clean again.
func (p *Player) deepenQueue(now time.Time) {
	if n := int(p.maxInFlight.Load()); n > 0 && n < len(p.bufs) {
		p.maxInFlight.Store(int32(n + 1))
		p.lastDeepen = now
	}
}

// hasAtLeast reports whether at least n frames are queued.
func (p *Player) hasAtLeast(n int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.queued >= n*Channels
}
