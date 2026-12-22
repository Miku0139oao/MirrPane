//go:build windows

package audioout

import (
	"testing"
	"unsafe"
)

func TestPlayerRingCapsBacklog(t *testing.T) {
	p := &Player{
		bufs: make([]buffer, bufCount),
		ring: make([]int16, ringFrames*Channels),
		wake: make(chan struct{}, 1),
		done: make(chan struct{}),
	}

	// Simulate a burst larger than the balanced ring arriving at once.
	chunk := make([]int16, 522*Channels)
	for i := 0; i < 40; i++ {
		p.Write(chunk)
	}

	if got := p.queued / Channels; got > ringFrames {
		t.Fatalf("queued = %d frames, want <= %d", got, ringFrames)
	}
	if p.queued%Channels != 0 {
		t.Fatalf("queued = %d samples, not aligned to %d channels", p.queued, Channels)
	}
}

// TestTakePreservesContinuity verifies that partial remainders between AAC-ELD
// frames (522 frames) and device buffers (480 frames) stay in the ring instead
// of being zero-padded into audible clicks.
func TestTakePreservesContinuity(t *testing.T) {
	p := &Player{
		bufs: make([]buffer, bufCount),
		ring: make([]int16, ringFrames*Channels),
		wake: make(chan struct{}, 1),
		done: make(chan struct{}),
	}

	// Write two consecutive 522-frame packets with a ramp signal.
	var seq int16 = 1
	writePacket := func() {
		pkt := make([]int16, 522*Channels)
		for i := range pkt {
			pkt[i] = seq
			seq++
		}
		p.Write(pkt)
	}

	dst := make([]byte, bufFrames*BytesPerFr)
	out := unsafe.Slice((*int16)(unsafe.Pointer(&dst[0])), bufFrames*Channels)

	writePacket()
	if n := p.take(dst); n != bufFrames {
		t.Fatalf("first take = %d, want %d", n, bufFrames)
	}
	// Remainder is 42 frames: must NOT be emitted as a zero-padded buffer.
	if n := p.take(dst); n != 0 {
		t.Fatalf("partial remainder emitted %d frames, want 0", n)
	}

	writePacket()
	if n := p.take(dst); n != bufFrames {
		t.Fatalf("second take = %d, want %d", n, bufFrames)
	}
	// First sample of second buffer must continue immediately after first buffer.
	wantFirst := int16(bufFrames*Channels + 1)
	if out[0] != wantFirst {
		t.Fatalf("discontinuity across packet boundary: got %d, want %d", out[0], wantFirst)
	}
}

// TestVolumeChangeAppliesToQueuedRingSamples verifies that the ring stores
// unscaled PCM and that a gain change reaches audio that is already queued.
func TestVolumeChangeAppliesToQueuedRingSamples(t *testing.T) {
	p := newTestPlayer("balanced", &fakeDevice{})
	input := make([]int16, bufFrames*2*Channels)
	for i := range input {
		input[i] = 1000
	}
	p.Write(input)

	p.SetVolume(0.5) // the PCM was queued at full volume
	dst := make([]byte, bufFrames*BytesPerFr)
	if n := p.take(dst); n != bufFrames {
		t.Fatalf("take = %d, want %d", n, bufFrames)
	}
	out := unsafe.Slice((*int16)(unsafe.Pointer(&dst[0])), bufFrames*Channels)
	for i, s := range out {
		if s != 500 {
			t.Fatalf("sample %d = %d, want 500 after volume change", i, s)
		}
	}
}

// TestTakeScalingMatchesFormerWriteTimeRounding pins the gain arithmetic to
// the formula Write used before scaling moved into take, including truncation
// toward zero for negative samples and the int16 extremes.
func TestTakeScalingMatchesFormerWriteTimeRounding(t *testing.T) {
	p := newTestPlayer("balanced", &fakeDevice{})
	samples := []int16{32767, -32768, 1000, -1000, 7, -7, 1, -1, 0}
	input := make([]int16, bufFrames*Channels)
	copy(input, samples)
	p.Write(input)
	p.SetVolume(0.333)
	gain := int32(1000) - p.attenMilli.Load()
	if gain != 333 {
		t.Fatalf("gain for volume 0.333 = %d, want 333", gain)
	}
	dst := make([]byte, bufFrames*BytesPerFr)
	if n := p.take(dst); n != bufFrames {
		t.Fatalf("take = %d, want %d", n, bufFrames)
	}
	out := unsafe.Slice((*int16)(unsafe.Pointer(&dst[0])), bufFrames*Channels)
	for i, s := range samples {
		want := int16((int32(s) * gain) / 1000)
		if out[i] != want {
			t.Fatalf("sample %d (%d) scaled to %d, want %d", i, s, out[i], want)
		}
	}
	for i := len(samples); i < len(out); i++ {
		if out[i] != 0 {
			t.Fatalf("zero sample %d scaled to %d, want 0", i, out[i])
		}
	}
}

// TestSetMutedClearsQueuedRingAndSilencesTake verifies that muting drops the
// queued PCM ring, that audio arriving while muted is consumed silently, and
// that unmuting restores later output at the current volume.
func TestSetMutedClearsQueuedRingAndSilencesTake(t *testing.T) {
	p := newTestPlayer("balanced", &fakeDevice{})
	tone := make([]int16, bufFrames*2*Channels)
	for i := range tone {
		tone[i] = 1234
	}
	p.Write(tone)
	p.SetMuted(true)
	if p.queued != 0 {
		t.Fatalf("SetMuted(true) kept %d queued samples", p.queued)
	}
	dst := make([]byte, bufFrames*BytesPerFr)
	if n := p.take(dst); n != 0 {
		t.Fatalf("take after mute = %d, want 0", n)
	}

	p.Write(tone)
	if n := p.take(dst); n != bufFrames {
		t.Fatalf("take while muted = %d, want %d", n, bufFrames)
	}
	out := unsafe.Slice((*int16)(unsafe.Pointer(&dst[0])), bufFrames*Channels)
	for i, s := range out {
		if s != 0 {
			t.Fatalf("sample %d = %d while muted, want 0", i, s)
		}
	}

	p.SetMuted(false)
	p.SetVolume(0.5)
	if n := p.take(dst); n != bufFrames {
		t.Fatalf("take after unmute = %d, want %d", n, bufFrames)
	}
	out = unsafe.Slice((*int16)(unsafe.Pointer(&dst[0])), bufFrames*Channels)
	for i, s := range out {
		if s != 617 {
			t.Fatalf("sample %d = %d after unmute, want 617", i, s)
		}
	}
}

func TestAudioProfileParams(t *testing.T) {
	cLow, rLow, tLow := profileParams("low")
	cBal, rBal, tBal := profileParams("balanced")
	cStb, rStb, tStb := profileParams("stable")
	if !(cLow <= cBal && cBal < cStb) || cLow < 5 {
		t.Fatalf("bufCount order invalid: low=%d bal=%d stable=%d", cLow, cBal, cStb)
	}
	if !(rLow < rBal && rBal < rStb) {
		t.Fatalf("ringFrames order invalid: low=%d bal=%d stable=%d", rLow, rBal, rStb)
	}
	if !(tLow < tBal && tBal < tStb) {
		t.Fatalf("trimTarget order invalid: low=%d bal=%d stable=%d", tLow, tBal, tStb)
	}
	for _, tc := range []struct {
		profile               string
		count, capacity, trim int
	}{
		{"low", 7, 250, 20},
		{"balanced", 8, 300, 30},
		{"stable", 10, 400, 40},
	} {
		count, capacity, trim := profileParams(tc.profile)
		if count != tc.count || capacity != SampleRate*tc.capacity/1000 || trim != SampleRate*tc.trim/1000 {
			t.Errorf("%s profile = (%d, %d, %d), want (%d, %d ms, %d ms)", tc.profile, count, capacity, trim, tc.count, tc.capacity, tc.trim)
		}
	}
}
