//go:build windows

package audioout

import (
	"os"
	"testing"
	"time"
	"unsafe"
)

// Opt-in hardware smoke test. Submit silence to the shared default device;
// neither the running receiver nor system volume/settings are changed.
func TestWaveMapperResolvesEndpointID(t *testing.T) {
	if os.Getenv("MIRRPANE_AUDIO_DEVICE_TEST") != "1" || !Available() {
		t.Skip("requires the default wave output device")
	}
	id, err := defaultDeviceSignature()
	if err != nil || id == "" {
		t.Fatalf("default wave endpoint ID %q: %v", id, err)
	}
}

// waveOutGetDevCapsW fills the caller's buffer using WAVEOUTCAPSW's Win32
// layout, which is 84 bytes on both 32- and 64-bit Windows.
func TestWaveOutCapsLayout(t *testing.T) {
	if got := unsafe.Sizeof(waveOutCaps{}); got != 84 {
		t.Fatalf("sizeof(waveOutCaps) = %d, want 84", got)
	}
}

// OutputDevices lists the waveOut devices present on this machine.
func TestOutputDevicesListsPresentDevices(t *testing.T) {
	n, _, _ := procWaveOutGetNumDevs.Call()
	if n == 0 {
		t.Skip("no waveOut output devices")
	}
	devices, err := OutputDevices()
	if err != nil {
		t.Fatalf("OutputDevices: %v", err)
	}
	if len(devices) == 0 {
		t.Fatal("OutputDevices returned no devices while waveOutGetNumDevs reported", n)
	}
	seen := map[uint32]bool{}
	for _, d := range devices {
		if d.Name == "" {
			t.Errorf("device %d has an empty name", d.ID)
		}
		if d.ID >= uint32(n) {
			t.Errorf("device %q has id %d, want < %d", d.Name, d.ID, n)
		}
		if seen[d.ID] {
			t.Errorf("duplicate device id %d", d.ID)
		}
		seen[d.ID] = true
	}
	t.Logf("waveOut devices: %+v", devices)
}

// DefaultOutputDevice, when determinable, names a device in the present list.
func TestDefaultOutputDeviceIsListed(t *testing.T) {
	if n, _, _ := procWaveOutGetNumDevs.Call(); n == 0 {
		t.Skip("no waveOut output devices")
	}
	d, err := DefaultOutputDevice()
	if err != nil {
		t.Logf("default output device undetermined: %v", err)
		return
	}
	devices, err := OutputDevices()
	if err != nil {
		t.Fatal(err)
	}
	for _, present := range devices {
		if present.ID == d.ID {
			if present.Name != d.Name {
				t.Fatalf("default device %+v disagrees with listed %+v", d, present)
			}
			return
		}
	}
	t.Fatalf("default device %+v is not among present devices %+v", d, devices)
}

// Switching between the default mapper and a pinned device must never
// deadlock, and the player must come back with a live device shortly after.
func TestSetDeviceSwitchesPinnedAndDefault(t *testing.T) {
	if n, _, _ := procWaveOutGetNumDevs.Call(); n == 0 {
		t.Skip("no waveOut output devices")
	}
	devices, err := OutputDevices()
	if err != nil || len(devices) == 0 {
		t.Fatalf("OutputDevices: %v (%d devices)", err, len(devices))
	}
	p := NewReceiverPlayer("balanced")
	defer p.Close()

	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if ok() {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("%s: timed out (present=%v err=%v)", what, p.DevicePresent(), p.DeviceError())
	}
	waitFor("initial open", p.DevicePresent)

	// SetDevice must be callable from any goroutine and return promptly.
	switchTo := func(name string) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			p.SetDevice(name)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("SetDevice(%q) deadlocked", name)
		}
	}

	switchTo("")
	waitFor("default device", p.DevicePresent)
	if err := p.DeviceError(); err != nil {
		t.Fatalf("DeviceError after default switch: %v", err)
	}

	first := devices[0]
	switchTo(first.Name)
	waitFor("pinned device "+first.Name, func() bool {
		p.devMu.Lock()
		defer p.devMu.Unlock()
		return p.handle != 0 && p.devPinned && p.devID == uintptr(first.ID)
	})
	if err := p.DeviceError(); err != nil {
		t.Fatalf("DeviceError after pinning %q: %v", first.Name, err)
	}

	switchTo("")
	waitFor("back to default", func() bool {
		p.devMu.Lock()
		defer p.devMu.Unlock()
		return p.handle != 0 && !p.devPinned
	})
	if err := p.DeviceError(); err != nil {
		t.Fatalf("DeviceError after returning to default: %v", err)
	}
}

func TestSilentDeviceMaintainsSampleRate(t *testing.T) {
	if os.Getenv("MIRRPANE_AUDIO_DEVICE_TEST") != "1" {
		t.Skip("set MIRRPANE_AUDIO_DEVICE_TEST=1 to exercise the real waveOut device")
	}
	for _, profile := range []string{"low", "balanced", "stable"} {
		t.Run(profile, func(t *testing.T) {
			p, err := OpenWithProfile(profile)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			const duration = 5 * time.Second
			packet := make([]int16, bufFrames*Channels)
			start := time.Now()
			nextPacket := time.Duration(0)
			inputFrames := 0
			var steadyStart time.Time
			var steadyFrames uint32
			for time.Since(start) < duration {
				now := time.Since(start)
				for nextPacket <= now {
					p.Write(packet)
					inputFrames += bufFrames
					nextPacket += 10 * time.Millisecond
				}
				if now >= time.Second && steadyStart.IsZero() {
					steadyFrames = deviceSamplePosition(t, p)
					steadyStart = time.Now()
				}
				time.Sleep(3 * time.Millisecond)
			}
			played := deviceSamplePosition(t, p)
			steadyRate := float64(played-steadyFrames) / time.Since(steadyStart).Seconds()
			stats := p.Stats()
			t.Logf("elapsed=%v inputFrames=%d playedFrames=%d steadyRate=%.2f Hz stats=%+v", time.Since(start), inputFrames, played, steadyRate, stats)
			// Allow startup, the driver's reporting delay and buffers still in
			// flight, but not the old sustained ~12 kframes/s throughput deficit.
			if int(played) < inputFrames-SampleRate*150/1000 || int(played) > inputFrames || steadyRate < SampleRate*0.99 || steadyRate > SampleRate*1.01 {
				t.Fatalf("device failed to keep up: played=%d input=%d steadyRate=%.2f Hz", played, inputFrames, steadyRate)
			}
			if stats.TrimCount != 0 || stats.UnderrunCount != 0 || stats.HighWaterMs >= 100 {
				t.Fatalf("steady 48 kHz source caused a backlog or starvation: %+v", stats)
			}
		})
	}
}

func deviceSamplePosition(t *testing.T, p *Player) uint32 {
	t.Helper()
	p.devMu.Lock()
	defer p.devMu.Unlock()
	if p.handle == 0 {
		t.Fatal("output device is not open")
	}
	// MMTIME has a four-byte type and an eight-byte union. TIME_SAMPLES
	// measures device progress independently of our ring counters.
	position := struct {
		Kind, Frames uint32
		Padding      [4]byte
	}{Kind: 2}
	ret, _, _ := winmm.NewProc("waveOutGetPosition").Call(p.handle,
		uintptr(unsafe.Pointer(&position)), unsafe.Sizeof(position))
	if ret != 0 || position.Kind != 2 {
		t.Fatalf("waveOutGetPosition: result=%d format=%d", ret, position.Kind)
	}
	return position.Frames
}

// Opt-in check that Flush drops the previous session and the same device keeps
// playing. It only submits silence: no device, volume, or system setting is
// changed.
func TestSilentDeviceContinuesAfterFlush(t *testing.T) {
	if os.Getenv("MIRRPANE_AUDIO_DEVICE_TEST") != "1" {
		t.Skip("set MIRRPANE_AUDIO_DEVICE_TEST=1 to exercise the real waveOut device")
	}
	p, err := OpenWithProfile("balanced")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	packet := make([]int16, bufFrames*Channels)
	feed := func(d time.Duration) {
		start := time.Now()
		nextPacket := time.Duration(0)
		for time.Since(start) < d {
			now := time.Since(start)
			for nextPacket <= now {
				p.Write(packet)
				nextPacket += 10 * time.Millisecond
			}
			time.Sleep(3 * time.Millisecond)
		}
	}

	feed(400 * time.Millisecond)
	p.Flush()
	if p.Generation() != 1 {
		t.Fatalf("Generation = %d after Flush, want 1", p.Generation())
	}
	if !p.DevicePresent() {
		t.Fatal("device closed by Flush")
	}
	// waveOutReset restarts the device sample counter, so measure from here.
	base := deviceSamplePosition(t, p)
	feed(900 * time.Millisecond)
	after := deviceSamplePosition(t, p)
	played := after - base
	// Allow for the priming cushion and header turnaround, but require the
	// endpoint to have consumed most of the second session.
	if played < SampleRate*600/1000 {
		t.Fatalf("device advanced only %d frames after Flush, want ~%d", played, SampleRate*900/1000)
	}
	if !p.DevicePresent() || p.DeviceError() != nil {
		t.Fatalf("device lost across Flush: present=%v err=%v", p.DevicePresent(), p.DeviceError())
	}
}
