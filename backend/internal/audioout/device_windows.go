//go:build windows

package audioout

import (
	"errors"
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DevicePresent reports whether an output device is currently open.
func (p *Player) DevicePresent() bool {
	p.devMu.Lock()
	defer p.devMu.Unlock()
	return p.hasDeviceLocked()
}

// DeviceError returns the last endpoint fault (rejected write, stalled device,
// or changed default endpoint), or nil after the latest successful open.
func (p *Player) DeviceError() error {
	p.devMu.Lock()
	defer p.devMu.Unlock()
	return p.lastDevErr
}

// Generation counts Flush calls. The parent can use it to correlate a new media
// session with the queue that was dropped for it.

// hasDeviceLocked reports whether a device is available to submit to. Caller
// must hold devMu. An injected submit path only counts for the pre-supervisor
// tests that model a device without a handle.
func (p *Player) hasDeviceLocked() bool {
	return p.handle != 0 || (p.submitBuf != nil && !p.supervisor)
}

// openDeviceLocked opens the pinned device when it is present, otherwise
// WAVE_MAPPER, and prepares every header. Caller holds devMu and guarantees no
// pump step is in progress.
func (p *Player) openDeviceLocked() error {
	if p.openDev != nil {
		id, pinned := p.resolveDeviceLocked()
		if err := p.openDev(id); err != nil {
			return err
		}
		p.devID = id
		p.devPinned = pinned
		if p.devSignature == "" {
			if sig, err := p.probeSignatureLocked(); err == nil {
				p.devSignature = sig
			}
		}
		return nil
	}
	if p.availDev != nil && !p.availDev() {
		return errNoOutputDevice
	}
	id, pinned := p.resolveDeviceLocked()

	format := waveformatex{
		FormatTag:      waveFormatPCM,
		Channels:       Channels,
		SamplesPerSec:  SampleRate,
		AvgBytesPerSec: SampleRate * BytesPerFr,
		BlockAlign:     BytesPerFr,
		BitsPerSample:  16,
	}
	// The completion event is created once and kept for the player's
	// lifetime: SetDevice may close the device while the pump is waiting on
	// it, and closing a handle another thread is waiting on is undefined. It
	// is reset for each open and closed only in closeEventHandles, after the
	// pump has exited.
	if p.devEvent == 0 {
		event, err := windows.CreateEvent(nil, 0, 0, nil)
		if err != nil {
			return fmt.Errorf("audioout: CreateEvent(dev): %w", err)
		}
		p.devEvent = event
	} else if err := windows.ResetEvent(p.devEvent); err != nil {
		return fmt.Errorf("audioout: ResetEvent(dev): %w", err)
	}
	var handle uintptr
	ret, _, _ := procWaveOutOpen.Call(
		uintptr(unsafe.Pointer(&handle)),
		id,
		uintptr(unsafe.Pointer(&format)),
		uintptr(p.devEvent), 0, callbackEvent)
	if ret != 0 {
		return fmt.Errorf("audioout: waveOutOpen: %d", ret)
	}
	for i := range p.bufs {
		b := &p.bufs[i]
		b.prepared = false
		b.inFlight = false
		b.hdr.Flags = 0
		b.hdr.BufferLength = uint32(len(b.data))
		b.hdr.BytesRecorded = 0
		ret, _, _ := procWaveOutPrepare.Call(handle,
			uintptr(unsafe.Pointer(&b.hdr)), unsafe.Sizeof(wavehdr{}))
		if ret != 0 {
			for j := 0; j < i; j++ {
				procWaveOutUnprepare.Call(handle,
					uintptr(unsafe.Pointer(&p.bufs[j].hdr)), unsafe.Sizeof(wavehdr{}))
				p.bufs[j].prepared = false
			}
			procWaveOutClose.Call(handle)
			return fmt.Errorf("audioout: waveOutPrepareHeader: %d", ret)
		}
		b.prepared = true
	}
	p.handle = handle
	p.devID = id
	p.devPinned = pinned
	p.devSignature, _ = p.probeSignatureLocked()
	return nil
}

// resolveDeviceLocked chooses the waveOut device to open: the pinned device
// when it is currently present, otherwise WAVE_MAPPER so a missing pin never
// silences audio. Caller holds devMu.
func (p *Player) resolveDeviceLocked() (id uintptr, pinned bool) {
	if devID, ok := p.pinnedDeviceIDLocked(); ok {
		return uintptr(devID), true
	}
	return waveMapper, false
}

// pinnedDeviceIDLocked looks up the selected device among the devices present
// right now. Caller holds devMu.
func (p *Player) pinnedDeviceIDLocked() (uint32, bool) {
	if p.pinned == "" || p.listDev == nil {
		return 0, false
	}
	devices, err := p.listDev()
	if err != nil {
		return 0, false
	}
	for _, d := range devices {
		if d.Name == p.pinned {
			return d.ID, true
		}
	}
	return 0, false
}

// probeSignatureLocked queries the endpoint identity of the device that was
// just opened: the pinned device's own instance ID, or the mapper's preferred
// endpoint for the system default. Caller holds devMu.
func (p *Player) probeSignatureLocked() (string, error) {
	if p.devPinned {
		if p.probeID == nil {
			return "", nil
		}
		return p.probeID(p.devID)
	}
	if p.probeDev == nil {
		return "", nil
	}
	return p.probeDev()
}

// SetDevice pins output to the named device, or restores the system default
// when name is empty. It is safe to call from any goroutine: an open device is
// closed, queued audio is dropped, and the new device opens immediately (the
// pump reopens a supervised player on its next step).
func (p *Player) SetDevice(name string) {
	p.devMu.Lock()
	defer p.devMu.Unlock()
	if p.isClosed() {
		return
	}
	p.pinned = name
	now := p.clockNow()
	if !p.hasDeviceLocked() && !p.supervisor {
		return
	}
	p.restartLocked(now, true)
	if p.supervisor {
		p.wakePump()
		return
	}
	// A one-shot player has no pump to reopen the device.
	if err := p.openDeviceLocked(); err != nil {
		p.lastDevErr = err
		return
	}
	p.lastDevErr = nil
	p.nextProbe = now.Add(endpointProbeInterval)
	p.openedBefore = true
}

// probeEndpointLocked compares the open endpoint's identity with the device it
// is expected to be and restarts it when they diverge. Caller holds devMu.
func (p *Player) probeEndpointLocked(now time.Time) bool {
	if p.devPinned {
		// A device opened by waveOut index can be removed or its index reused:
		// confirm the pin still resolves to the opened index, then compare the
		// instance ID of that index with the one captured at open.
		if p.listDev != nil {
			id, ok := p.pinnedDeviceIDLocked()
			if !ok || uintptr(id) != p.devID {
				p.deviceErrors.Add(1)
				p.lastDevErr = errors.New("audioout: pinned output endpoint changed")
				p.restartLocked(now, true)
				return true
			}
		}
		if p.probeID != nil {
			sig, err := p.probeID(p.devID)
			if err == nil && sig != "" && p.devSignature != "" && sig != p.devSignature {
				p.deviceErrors.Add(1)
				p.lastDevErr = errors.New("audioout: pinned output endpoint changed")
				p.restartLocked(now, true)
				return true
			}
			if err == nil && sig != "" {
				p.devSignature = sig
			}
		}
		return false
	}
	// Windows does not migrate an open waveOut handle when the default
	// endpoint changes; the old device keeps playing. Compare the mapper's
	// current identity with the one captured at open.
	if p.probeDev != nil {
		sig, err := p.probeDev()
		if errors.Is(err, errNoOutputDevice) || (err == nil && sig != "" && p.devSignature != "" && sig != p.devSignature) {
			p.deviceErrors.Add(1)
			p.lastDevErr = errors.New("audioout: default output endpoint changed")
			p.restartLocked(now, true)
			return true
		}
		if err == nil {
			p.devSignature = sig
		}
	}
	// The pinned device was absent at open and the system default is playing
	// instead; switch to the pin as soon as it reappears.
	if p.pinned != "" && p.listDev != nil {
		if _, ok := p.pinnedDeviceIDLocked(); ok {
			p.restartLocked(now, true)
			return true
		}
	}
	return false
}

// closeDeviceLocked stops and releases the current device. Caller holds devMu.
// The completion event is player-owned (see openDeviceLocked) and stays open;
// it is reset here so a signal left by waveOutReset cannot keep waking the
// pump while no device is open, and again on the next open.
func (p *Player) closeDeviceLocked() {
	if p.openDev != nil {
		if p.closeDev != nil {
			p.closeDev()
		}
		for i := range p.bufs {
			p.bufs[i].inFlight = false
			p.bufs[i].prepared = false
			p.bufs[i].hdr.Flags = 0
		}
		p.handle = 0
		p.devSignature = ""
		p.devID = 0
		p.devPinned = false
		return
	}
	if p.handle != 0 {
		procWaveOutReset.Call(p.handle)
		for i := range p.bufs {
			if p.bufs[i].prepared {
				procWaveOutUnprepare.Call(p.handle,
					uintptr(unsafe.Pointer(&p.bufs[i].hdr)), unsafe.Sizeof(wavehdr{}))
				p.bufs[i].prepared = false
			}
			p.bufs[i].inFlight = false
		}
		procWaveOutClose.Call(p.handle)
		p.handle = 0
	}
	if p.devEvent != 0 {
		_ = windows.ResetEvent(p.devEvent)
	}
	p.devSignature = ""
	p.devID = 0
	p.devPinned = false
}

// resetDeviceLocked stops playback and reclaims every queued header. Caller
// holds devMu; after this returns no stale completion can be attributed to old
// audio because the in-flight flags are gone and each header's done bit is
// cleared again right before its next write.
func (p *Player) resetDeviceLocked() {
	if p.resetDev != nil {
		p.resetDev()
	} else if p.handle != 0 {
		procWaveOutReset.Call(p.handle)
	}
	for i := range p.bufs {
		p.bufs[i].inFlight = false
		p.bufs[i].hdr.Flags &^= whdrDone
	}
	if p.devEvent != 0 {
		_ = windows.ResetEvent(p.devEvent)
	}
}

// bumpReopenDelay doubles the retry interval up to the cap.
func (p *Player) bumpReopenDelay() {
	if p.reopenDelay < reopenMinDelay {
		p.reopenDelay = reopenMinDelay
		return
	}
	p.reopenDelay *= 2
	if p.reopenDelay > reopenMaxDelay {
		p.reopenDelay = reopenMaxDelay
	}
}

// restartLocked drops the failed device and schedules a reopen. Caller holds
// devMu. When immediate is true the default endpoint just changed, so the retry
// happens on the next pump step instead of after a backoff.
func (p *Player) restartLocked(now time.Time, immediate bool) {
	p.closeDeviceLocked()
	p.dropQueued()
	p.playing = false
	p.primingUntil = time.Time{}
	p.lastProgress = time.Time{}
	if immediate {
		p.reopenDelay = 0
		p.reopenAt = now
		return
	}
	p.bumpReopenDelay()
	p.reopenAt = now.Add(p.reopenDelay)
}

// maybeReopenLocked opens a device again once the backoff expires. Caller holds
// devMu and no device is currently open.
func (p *Player) maybeReopenLocked(now time.Time) {
	if !p.supervisor || p.hasDeviceLocked() {
		return
	}
	if now.Before(p.reopenAt) {
		return
	}
	if p.availDev != nil && !p.availDev() {
		// No endpoint at all: checking again is cheap, opening is not. Keep the
		// retry cadence capped so a later plugin is still picked up.
		p.reopenAt = now.Add(reopenMaxDelay)
		return
	}
	if err := p.openDeviceLocked(); err != nil {
		p.lastDevErr = err
		p.bumpReopenDelay()
		p.reopenAt = now.Add(p.reopenDelay)
		return
	}
	p.lastDevErr = nil
	p.reopenDelay = 0
	if p.openedBefore {
		p.deviceReopens.Add(1)
	}
	p.openedBefore = true
	p.playing = false
	p.primingUntil = time.Time{}
	p.lastProgress = time.Time{}
	p.nextProbe = now.Add(endpointProbeInterval)
	// Audio queued while the device was gone is stale by the time it returns;
	// start the new endpoint with fresh packets instead of replaying it.
	p.dropQueued()
}
