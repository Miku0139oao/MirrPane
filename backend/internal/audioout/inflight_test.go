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
