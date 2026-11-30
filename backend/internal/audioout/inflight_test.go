//go:build windows

package audioout

import (
	"testing"
	"time"
)

func TestInitialInFlightPerProfile(t *testing.T) {
	for _, tc := range []struct {
		profile string
		want    int
	}{
		{"low", lowStartInFlight},
		{"balanced", bufCount},
		{"stable", 10},
	} {
		p := newTestPlayer(tc.profile, &fakeDevice{})
		if got := p.Stats().MaxInFlight; got != tc.want {
			t.Errorf("%s MaxInFlight = %d, want %d", tc.profile, got, tc.want)
		}
	}
	if lowStartInFlight >= 7 {
		t.Fatalf("lowStartInFlight = %d must stay below the full low pool (7)", lowStartInFlight)
	}
}

func TestLowProfileQueueStaysWithinCap(t *testing.T) {
	dev := &fakeDevice{}
	p := newTestPlayer("low", dev)
	var phase float64

	// 120 ms of audio: far more than the 40 ms cap.
	p.Write(makeToneFrames(SampleRate*120/1000, &phase))
	p.pumpStep()
	dev.advanceTo(startupCushion)
	p.pumpStep()

	maxQueued := 0
	const tick = 3 * time.Millisecond
	for now := startupCushion + tick; now <= 60*time.Millisecond; now += tick {
		dev.advanceTo(now)
		p.pumpStep()
		if q := len(dev.queue); q > maxQueued {
			maxQueued = q
			if q > lowStartInFlight {
				t.Fatalf("t=%v: device queue depth %d exceeds cap %d", now, q, lowStartInFlight)
			}
		}
	}
	if maxQueued == 0 {
		t.Fatal("device queue never filled")
	}
	if got := p.Stats().MaxInFlight; got != lowStartInFlight {
		t.Fatalf("MaxInFlight = %d, want %d", got, lowStartInFlight)
	}
}

func TestLowProfileDeepensAfterUnderruns(t *testing.T) {
	dev := &fakeDevice{}
	p := newTestPlayer("low", dev)
	var phase float64

	p.Write(makeToneFrames(bufFrames*2, &phase))
	p.pumpStep()
	dev.advanceTo(startupCushion)
	p.pumpStep()
	if !p.playing {
		t.Fatal("expected player to enter playing state")
	}

	// Drain without further writes: one genuine mid-play underrun.
	for now := startupCushion + 3*time.Millisecond; now <= 100*time.Millisecond; now += 3 * time.Millisecond {
		dev.advanceTo(now)
		p.pumpStep()
	}
	if st := p.Stats(); st.UnderrunCount != 1 {
		t.Fatalf("UnderrunCount = %d, want 1", st.UnderrunCount)
	}
	if got := p.Stats().MaxInFlight; got != lowStartInFlight+1 {
		t.Fatalf("after first underrun MaxInFlight = %d, want %d", got, lowStartInFlight+1)
	}

	// A second gap deepens once more.
	p.Write(makeToneFrames(bufFrames*2, &phase))
	p.pumpStep()
	for now := 103 * time.Millisecond; now <= 200*time.Millisecond; now += 3 * time.Millisecond {
		dev.advanceTo(now)
		p.pumpStep()
	}
	if st := p.Stats(); st.UnderrunCount != 2 || st.MaxInFlight != lowStartInFlight+2 {
		t.Fatalf("after second underrun underruns=%d MaxInFlight=%d, want 2 and %d",
			st.UnderrunCount, st.MaxInFlight, lowStartInFlight+2)
	}

	// The other profiles keep their full pool: deepening is low-profile-only.
	pb := newTestPlayer("balanced", &fakeDevice{})
	if got := pb.Stats().MaxInFlight; got != bufCount {
		t.Fatalf("balanced MaxInFlight = %d, want %d", got, bufCount)
	}
}

func TestLowProfileDecaysAfterQuietPlayback(t *testing.T) {
	dev := &fakeDevice{}
	p := newTestPlayer("low", dev)
	var phase float64

	// Deepen to the full pool through two producer-side underruns.
	p.Write(makeToneFrames(bufFrames*2, &phase))
	p.pumpStep()
	dev.advanceTo(startupCushion)
	p.pumpStep()
	for now := startupCushion + 3*time.Millisecond; now <= 100*time.Millisecond; now += 3 * time.Millisecond {
		dev.advanceTo(now)
		p.pumpStep()
	}
	p.Write(makeToneFrames(bufFrames*2, &phase))
	p.pumpStep()
	for now := 103 * time.Millisecond; now <= 200*time.Millisecond; now += 3 * time.Millisecond {
		dev.advanceTo(now)
		p.pumpStep()
	}
	if got := p.Stats().MaxInFlight; got != len(p.bufs) {
		t.Fatalf("MaxInFlight = %d, want the full pool (%d)", got, len(p.bufs))
	}

	// Healthy playback: producer keeps up, headers return on time. The first
	// rate window settles during the refill transient (no deepen possible at
	// the full pool, no decay); each following window with an aged deepen
	// relaxes one step.
	nextPacket := 200 * time.Millisecond
	runHealthy := func(from, to time.Duration) {
		for now := from; now <= to; now += 3 * time.Millisecond {
			dev.advanceTo(now)
			for nextPacket <= now {
				p.Write(makeToneFrames(bufFrames, &phase))
				nextPacket += 10 * time.Millisecond
			}
			p.pumpStep()
		}
	}
	runHealthy(200*time.Millisecond, 1600*time.Millisecond)

	p.lastDeepen = p.clockNow().Add(-deepenDecayWindow - time.Second)
	runHealthy(1600*time.Millisecond, 2800*time.Millisecond)
	if got := p.Stats().MaxInFlight; got != len(p.bufs)-1 {
		t.Fatalf("MaxInFlight after one quiet window = %d, want %d", got, len(p.bufs)-1)
	}

	p.lastDeepen = p.clockNow().Add(-deepenDecayWindow - time.Second)
	runHealthy(2800*time.Millisecond, 4000*time.Millisecond)
	st := p.Stats()
	if st.MaxInFlight != lowStartInFlight {
		t.Fatalf("MaxInFlight after decay = %d, want %d", st.MaxInFlight, lowStartInFlight)
	}
	if st.UnderrunCount != 2 {
		t.Fatalf("UnderrunCount = %d, want 2 (no new gaps during decay)", st.UnderrunCount)
	}
}

func TestFlushRestoresBaseInFlight(t *testing.T) {
	dev := &fakeDevice{}
	p := newTestPlayer("low", dev)
	var phase float64

	p.Write(makeToneFrames(bufFrames*2, &phase))
	p.pumpStep()
	dev.advanceTo(startupCushion)
	p.pumpStep()
	for now := startupCushion + 3*time.Millisecond; now <= 100*time.Millisecond; now += 3 * time.Millisecond {
		dev.advanceTo(now)
		p.pumpStep()
	}
	if got := p.Stats().MaxInFlight; got != lowStartInFlight+1 {
		t.Fatalf("MaxInFlight after underrun = %d, want %d", got, lowStartInFlight+1)
	}
	p.Flush()
	if got := p.Stats().MaxInFlight; got != lowStartInFlight {
		t.Fatalf("MaxInFlight after Flush = %d, want %d", got, lowStartInFlight)
	}
}

// TestNewPlayerInitializesShallowLowQueue pins the production constructor:
// newTestPlayer mirrors this wiring by hand, so without this test a deleted
// or mis-wired Store in newPlayer would silently restore the eager full-pool
// fill.
func TestNewPlayerInitializesShallowLowQueue(t *testing.T) {
	p := newPlayer("low", false)
	defer p.endTimerPeriod()
	if got := p.Stats().MaxInFlight; got != lowStartInFlight {
		t.Fatalf("newPlayer(low) MaxInFlight = %d, want %d", got, lowStartInFlight)
	}
	pb := newPlayer("balanced", false)
	defer pb.endTimerPeriod()
	if got := pb.Stats().MaxInFlight; got != bufCount {
		t.Fatalf("newPlayer(balanced) MaxInFlight = %d, want %d", got, bufCount)
	}
}
