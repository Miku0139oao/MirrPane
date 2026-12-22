//go:build windows

package audioout

import "testing"

func TestPinnedDeviceOpensByIDAndFallsBackWhenAbsent(t *testing.T) {
	ep := &endpoint{
		available: true,
		signature: "default-sig",
		devices: []OutputDevice{
			{Name: "Speakers", ID: 0},
			{Name: "Headphones", ID: 1},
		},
		idSigs: map[uintptr]string{0: "id-0", 1: "id-1"},
	}
	p := newSupervisedTestPlayer(ep)

	p.pumpStep()
	if len(ep.openIDs) != 1 || ep.openIDs[0] != waveMapper || p.devPinned {
		t.Fatalf("unpinned open = %v, pinned=%v; want waveMapper", ep.openIDs, p.devPinned)
	}

	// Selecting a present device opens it by waveOut index.
	p.SetDevice("Headphones")
	p.pumpStep()
	if len(ep.openIDs) != 2 || ep.openIDs[1] != 1 || !p.devPinned {
		t.Fatalf("pinned open ids = %v, devPinned=%v; want id 1", ep.openIDs, p.devPinned)
	}
	if p.devSignature != "id-1" {
		t.Fatalf("pinned signature = %q, want id-1", p.devSignature)
	}
	if !p.DevicePresent() || p.DeviceError() != nil {
		t.Fatalf("pinned device not open: present=%v err=%v", p.DevicePresent(), p.DeviceError())
	}

	// Selecting a device that is not present falls back to the system default.
	p.SetDevice("HDMI")
	p.pumpStep()
	if len(ep.openIDs) != 3 || ep.openIDs[2] != waveMapper || p.devPinned {
		t.Fatalf("absent pin open ids = %v, devPinned=%v; want waveMapper", ep.openIDs, p.devPinned)
	}
	if !p.DevicePresent() || p.devSignature != "default-sig" {
		t.Fatalf("fallback not open: present=%v sig=%q", p.DevicePresent(), p.devSignature)
	}

	// Clearing the pin returns to the default mapper.
	p.SetDevice("")
	p.pumpStep()
	if len(ep.openIDs) != 4 || ep.openIDs[3] != waveMapper || p.devPinned {
		t.Fatalf("cleared pin open ids = %v, devPinned=%v; want waveMapper", ep.openIDs, p.devPinned)
	}
}

func TestPinnedDeviceUnplugFallsBackAndReturns(t *testing.T) {
	ep := &endpoint{
		available: true,
		signature: "default-sig",
		devices: []OutputDevice{
			{Name: "Speakers", ID: 0},
			{Name: "Headphones", ID: 1},
		},
		idSigs: map[uintptr]string{0: "id-0", 1: "id-1"},
	}
	p := newSupervisedTestPlayer(ep)
	p.SetDevice("Headphones")
	p.pumpStep()
	if !p.DevicePresent() || !p.devPinned || ep.openIDs[len(ep.openIDs)-1] != 1 {
		t.Fatalf("pin not opened by id: ids=%v present=%v", ep.openIDs, p.DevicePresent())
	}

	// The pinned device is unplugged: the probe notices and falls back to the
	// system default instead of going silent.
	ep.devices = []OutputDevice{{Name: "Speakers", ID: 0}}
	ep.advance(endpointProbeInterval)
	p.pumpStep()
	if p.Stats().DeviceErrors != 1 || p.DevicePresent() {
		t.Fatalf("unplug not detected: stats=%+v present=%v", p.Stats(), p.DevicePresent())
	}
	if err := p.DeviceError(); err == nil {
		t.Fatal("DeviceError() nil after pinned device disappeared")
	}
	p.pumpStep()
	if !p.DevicePresent() || p.devPinned || ep.openIDs[len(ep.openIDs)-1] != waveMapper {
		t.Fatalf("fallback not opened: ids=%v pinned=%v present=%v", ep.openIDs, p.devPinned, p.DevicePresent())
	}
	if p.devSignature != "default-sig" {
		t.Fatalf("fallback signature = %q, want default-sig", p.devSignature)
	}

	// A default-endpoint change while on the fallback still triggers a reopen.
	ep.signature = "default-sig-2"
	ep.advance(endpointProbeInterval)
	p.pumpStep()
	if p.Stats().DeviceErrors != 2 || p.DevicePresent() {
		t.Fatalf("fallback default change not detected: stats=%+v", p.Stats())
	}
	p.pumpStep()
	if !p.DevicePresent() || p.devSignature != "default-sig-2" {
		t.Fatalf("fallback did not reopen: present=%v sig=%q", p.DevicePresent(), p.devSignature)
	}

	// The pinned device returns: the probe switches back to it by id.
	ep.devices = []OutputDevice{{Name: "Speakers", ID: 0}, {Name: "Headphones", ID: 1}}
	ep.advance(endpointProbeInterval)
	p.pumpStep()
	if p.DevicePresent() {
		t.Fatal("fallback device kept open after the pinned device returned")
	}
	p.pumpStep()
	if !p.DevicePresent() || !p.devPinned || ep.openIDs[len(ep.openIDs)-1] != 1 {
		t.Fatalf("pinned device not reopened: ids=%v pinned=%v present=%v", ep.openIDs, p.devPinned, p.DevicePresent())
	}
	if p.devSignature != "id-1" {
		t.Fatalf("returned pin signature = %q, want id-1", p.devSignature)
	}
	st := p.Stats()
	if st.DeviceErrors != 2 || st.DeviceReopens != 3 {
		t.Fatalf("return telemetry = %+v, want 2 errors and 3 reopens", st)
	}
}

func TestPinnedDeviceIgnoresDefaultEndpointChange(t *testing.T) {
	ep := &endpoint{
		available: true,
		signature: "default-sig",
		devices: []OutputDevice{
			{Name: "Speakers", ID: 0},
			{Name: "Headphones", ID: 1},
		},
		idSigs: map[uintptr]string{0: "id-0", 1: "id-1"},
	}
	p := newSupervisedTestPlayer(ep)
	p.SetDevice("Headphones")
	p.pumpStep()

	ep.signature = "other-default"
	ep.advance(endpointProbeInterval)
	p.pumpStep()
	if p.Stats().DeviceErrors != 0 || !p.DevicePresent() || ep.openCalls != 1 {
		t.Fatalf("pinned device reacted to default change: stats=%+v openCalls=%d", p.Stats(), ep.openCalls)
	}
}

func TestPinnedDeviceSignatureChangeReopens(t *testing.T) {
	ep := &endpoint{
		available: true,
		signature: "default-sig",
		devices: []OutputDevice{
			{Name: "Speakers", ID: 0},
			{Name: "Headphones", ID: 1},
		},
		idSigs: map[uintptr]string{0: "id-0", 1: "id-1"},
	}
	p := newSupervisedTestPlayer(ep)
	p.SetDevice("Headphones")
	p.pumpStep()

	// The same waveOut index now names a different endpoint.
	ep.idSigs[1] = "id-1-replaced"
	ep.advance(endpointProbeInterval)
	p.pumpStep()
	if p.Stats().DeviceErrors != 1 || p.DevicePresent() {
		t.Fatalf("pinned endpoint change not detected: stats=%+v present=%v", p.Stats(), p.DevicePresent())
	}
	p.pumpStep()
	if !p.DevicePresent() || p.devSignature != "id-1-replaced" || ep.openIDs[len(ep.openIDs)-1] != 1 {
		t.Fatalf("pinned endpoint did not reopen: ids=%v sig=%q", ep.openIDs, p.devSignature)
	}
}

func TestSetDeviceDropsQueuedAudioAndCancelsBackoff(t *testing.T) {
	ep := &endpoint{
		available: true,
		signature: "Speakers",
		devices: []OutputDevice{
			{Name: "Speakers", ID: 0},
			{Name: "Headphones", ID: 1},
		},
		idSigs: map[uintptr]string{0: "id-0", 1: "id-1"},
	}
	p := newSupervisedTestPlayer(ep)
	p.pumpStep()
	p.Write(silence(bufFrames * 3))
	pumpFor(p, ep, 3)

	// A rejected write starts a backoff.
	ep.failWrite = true
	p.Write(silence(bufFrames * 2))
	p.pumpStep()
	if p.DevicePresent() || p.reopenDelay == 0 {
		t.Fatalf("write failure did not schedule backoff: present=%v delay=%v", p.DevicePresent(), p.reopenDelay)
	}
	p.Write(silence(bufFrames * 2))

	// Selecting a device cancels the backoff and drops queued audio.
	p.SetDevice("Headphones")
	if p.DevicePresent() {
		t.Fatal("device still open after SetDevice")
	}
	p.mu.Lock()
	queued := p.queued
	p.mu.Unlock()
	if queued != 0 {
		t.Fatalf("SetDevice kept %d queued samples", queued)
	}
	ep.failWrite = false
	p.pumpStep() // no clock advance: the reopen must not wait for the old backoff
	if !p.DevicePresent() || !p.devPinned || ep.openIDs[len(ep.openIDs)-1] != 1 {
		t.Fatalf("SetDevice did not reopen immediately: present=%v ids=%v", p.DevicePresent(), ep.openIDs)
	}
	if p.reopenDelay != 0 {
		t.Fatalf("reopenDelay after SetDevice = %v, want 0", p.reopenDelay)
	}
}

func TestSetDeviceSameNameReopens(t *testing.T) {
	ep := &endpoint{
		available: true,
		signature: "default-sig",
		devices: []OutputDevice{
			{Name: "Speakers", ID: 0},
			{Name: "Headphones", ID: 1},
		},
		idSigs: map[uintptr]string{0: "id-0", 1: "id-1"},
	}
	p := newSupervisedTestPlayer(ep)
	p.SetDevice("Headphones")
	p.pumpStep()
	opens := ep.openCalls
	p.SetDevice("Headphones")
	if p.DevicePresent() {
		t.Fatal("device still open after SetDevice")
	}
	p.pumpStep()
	if ep.openCalls != opens+1 || !p.DevicePresent() || ep.openIDs[len(ep.openIDs)-1] != 1 {
		t.Fatalf("same-name SetDevice did not reopen: openCalls %d -> %d ids=%v", opens, ep.openCalls, ep.openIDs)
	}
}

func TestSetDeviceReopensOneShotPlayerInPlace(t *testing.T) {
	ep := &endpoint{
		available: true,
		signature: "default-sig",
		devices:   []OutputDevice{{Name: "Speakers", ID: 0}},
		idSigs:    map[uintptr]string{0: "id-0"},
	}
	p := newSupervisedTestPlayer(ep)
	p.supervisor = false
	p.devMu.Lock()
	err := p.openDeviceLocked()
	p.devMu.Unlock()
	if err != nil || !p.DevicePresent() {
		t.Fatalf("initial open: err=%v present=%v", err, p.DevicePresent())
	}
	p.SetDevice("Speakers")
	if !p.DevicePresent() || !p.devPinned || ep.openIDs[len(ep.openIDs)-1] != 0 {
		t.Fatalf("one-shot SetDevice did not reopen: present=%v ids=%v", p.DevicePresent(), ep.openIDs)
	}
}
